package api

import (
	"bytes"
	"context"
	"crypto/sha256"

	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

const protectedPath = "/webhook/deploy/keinemagie"
const maxMessage = 8192

var digestRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
var sourceRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

type publicationRequest struct {
	Repository string `json:"repository"`
	Workflow   string `json:"workflow"`
	Source     string `json:"source_sha"`
	Image      string `json:"image"`
	Run        int64  `json:"run_id"`
	Attempt    int64  `json:"run_attempt"`
	Service    string `json:"service"`
	Protocol   string `json:"protocol"`
}
type deliveryResult struct {
	publicationRequest
	State      string `json:"state"`
	Generation string `json:"generation_sha256,omitempty"`
}

func validPublicationImage(image string) bool {
	const prefix = "ghcr.io/ptmt/diktat-server@sha256:"
	return strings.HasPrefix(image, prefix) && digestRE.MatchString(strings.TrimPrefix(image, prefix))
}
func (p publicationRequest) valid() bool {
	return p.Repository == "ptmt/KeineMagie" && p.Workflow == "Build server docker image" && sourceRE.MatchString(p.Source) && validPublicationImage(p.Image) && p.Run > 0 && p.Attempt > 0 && p.Service == "keinemagie" && p.Protocol == "managedCompose-v2"
}

// All wire objects are flat. Require the exact case-sensitive key set, even
// for fields that encoding/json normally matches case-insensitively.
func exactObject(raw []byte, target any) bool {
	if json.Unmarshal(raw, target) != nil {
		return false
	}
	canonical, err := json.Marshal(target)
	if err != nil {
		return false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(canonical, &fields) != nil {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return false
		}
		name, ok := key.(string)
		if !ok || fields[name] == nil {
			return false
		}
		delete(fields, name)
		if _, err := dec.Token(); err != nil {
			return false
		}
	}
	return len(fields) == 0
}

type adapter struct{ path, pin, tokenHash string }

func (a adapter) pinned(dst io.Writer) bool {
	f, err := os.Lstat(a.path)
	if err != nil || !f.Mode().IsRegular() || f.Mode().Perm()&0022 != 0 || f.Mode().Perm()&0111 == 0 {
		return false
	}
	file, err := os.Open(a.path)
	if err != nil {
		return false
	}
	defer file.Close()
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(hash, dst), file)
	return err == nil && fmt.Sprintf("%x", hash.Sum(nil)) == a.pin
}

type boundedOutput struct {
	buf      bytes.Buffer
	overflow bool
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > maxMessage {
		b.overflow = true
		return len(p), nil
	}
	return b.buf.Write(p)
}
func (a adapter) invoke(p publicationRequest, root string, first *firstInstallation) deliveryResult {
	unknown := deliveryResult{publicationRequest: p, State: "uncertain"}
	// Never re-open the configured pathname for execution after hashing it.
	// Stage only the exact verified bytes in the private queue directory.
	file, err := os.CreateTemp(root, "adapter-")
	if err != nil {
		return unknown
	}
	defer os.Remove(file.Name())
	ok := p.valid() && a.pinned(file) && file.Chmod(0500) == nil
	if file.Close() != nil || !ok {
		return unknown
	}
	raw, _ := json.Marshal(p)
	if first != nil {
		// Old adapters reject this envelope rather than treating it as ordinary work.
		raw, _ = json.Marshal(map[string]any{"protocol": "km-descendant-v1", "first": first.target, "validator": first.validator, "candidate": p})
	}
	cmd := exec.Command(file.Name())
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	cmd.Stdin = bytes.NewReader(append(raw, '\n'))
	var out boundedOutput
	cmd.Stdout = &out
	var res deliveryResult
	if cmd.Run() != nil || out.overflow {
		return unknown
	}
	// The recurring host emits this sole bare outcome after authenticating
	// the busy refusal and durably disarming. It can never indicate success.
	var refusal struct {
		State string `json:"state"`
	}
	if exactObject(out.buf.Bytes(), &refusal) && refusal.State == "deferred" {
		return deliveryResult{publicationRequest: p, State: "busy"}
	}
	if !exactObject(out.buf.Bytes(), &res) || res.publicationRequest != p {
		return unknown
	}
	switch res.State {
	case "verified":
		if digestRE.MatchString(res.Generation) {
			return res
		}
	case "busy", "stale", "rejected":
		if res.Generation == "" {
			return res
		}
	}
	return unknown
}
func (h *Handler) RegisterProtected(ctx context.Context, m *http.ServeMux, dir string) (func(), error) {
	return h.StartProtected(ctx, m, dir, nil)
}

// StartProtected owns the ledger before optional startup mutations, worker
// dispatch and serving. Even a disabled adapter must honor an existing hold.
func (h *Handler) StartProtected(ctx context.Context, m *http.ServeMux, dir string, startup func(held bool) error) (func(), error) {
	present, err := StandalonePresent(dir)
	if err != nil {
		return nil, err
	}
	if present && (h.BrewEpoch != nil || standaloneEnvironment(dir) != nil) {
		return nil, errStandalone
	}
	a := adapter{os.Getenv("TINYSERVE_KM_ADAPTER"), os.Getenv("TINYSERVE_KM_ADAPTER_SHA256"), os.Getenv("TINYSERVE_KM_TOKEN_SHA256")}
	admin := os.Getenv("TINYSERVE_KM_MAINTENANCE_SHA256")
	if e := h.BrewEpoch; e != nil {
		if admin != "" || a != (adapter{}) {
			return nil, fmt.Errorf("conflicting brew credentials")
		}
		a = adapter{e.AdapterPath, e.AdapterSHA256, e.TokenSHA256}
		admin = e.MaintenanceSHA256
	}
	if admin != "" && (!digestRE.MatchString(admin) || admin == a.tokenHash) {
		return nil, fmt.Errorf("invalid maintenance credential configuration")
	}
	if a != (adapter{}) && (!filepath.IsAbs(a.path) || !digestRE.MatchString(a.tokenHash) || !digestRE.MatchString(a.pin) || !a.pinned(io.Discard)) {
		return nil, fmt.Errorf("invalid protected adapter configuration")
	}
	// Plain Homebrew installations have no protected delivery ledger. Never
	// initialize one implicitly or ignore an incomplete protected install.
	if !present && h.BrewEpoch == nil && a == (adapter{}) && admin == "" && os.Getenv("TINYSERVE_KM_FIRST_AUTHORITY") == "" {
		install := h.firstFiles.dir
		if install == "" {
			install = firstDir
		}
		root := filepath.Join(dir, "protected-keinemagie")
		absent := func(path string) bool { _, err := os.Lstat(path); return os.IsNotExist(err) }
		if absent(root) && absent(root+".identity") && absent(install) {
			if startup != nil {
				if err := startup(false); err != nil {
					return nil, err
				}
			}
			return func() {}, nil
		}
	}
	// The system job owns the same queue, but only the ordinary Brew job
	// runs recurring deliveries. Keep status and maintenance available.
	firstOnly := h.BrewEpoch != nil && os.Getenv("TINYSERVE_KM_FIRST_AUTHORITY") == "1"
	q, stop, err := h.firstFiles.openDeliveryQueue(dir, h.BrewEpoch, present)
	if err != nil {
		return nil, err
	}
	if q.standalone != nil {
		a = q.standalone.config.adapter()
	}
	restricted, err := q.restricted()
	if err == nil && startup != nil {
		err = startup(restricted)
	}
	if err != nil {
		stop()
		return nil, err
	}
	h.queue, h.adminHash = q, admin
	if a == (adapter{}) {
		return stop, nil
	}
	handle := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !h.bearerOK(r, a.tokenHash) {
			w.WriteHeader(403)
			return
		}
		if r.Method != "POST" || (r.URL.RequestURI() != protectedPath && r.URL.RequestURI() != protectedPath+"/status") || len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Type") != "application/json" || len(r.Header.Values("Content-Encoding")) != 0 {
			w.WriteHeader(400)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxMessage))
		var p publicationRequest
		if err != nil || !exactObject(raw, &p) || !p.valid() {
			w.WriteHeader(400)
			return
		}
		if firstOnly && r.URL.Path == protectedPath {
			w.WriteHeader(http.StatusLocked)
			return
		}
		q.serve(w, r, p, r.URL.Path == protectedPath)
	}
	m.HandleFunc(protectedPath, handle)
	m.HandleFunc(protectedPath+"/status", handle)
	if firstOnly {
		return stop, nil
	}
	return q.start(ctx, h, a, stop), nil
}
