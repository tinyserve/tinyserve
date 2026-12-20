package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Zero value is the installed authority. No environment or wire overrides.
type firstFiles struct {
	dir   string
	owner uint32
}

func (s firstFiles) read(name string) []byte {
	dir := s.dir
	if dir == "" {
		dir = firstDir
	}
	for path := dir; ; path = filepath.Dir(path) {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 || info.Sys().(*syscall.Stat_t).Uid != s.owner {
			return nil
		}
		if path == "/" || s.dir != "" {
			break
		}
	}
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxMessage {
		return nil
	}
	st := info.Sys().(*syscall.Stat_t)
	if st.Uid != s.owner || st.Nlink != 1 || info.Mode()&(0022|os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		return nil
	}
	if (name == "first-policy2.json" || name == "first-publication.json") && info.Mode() != 0444 {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxMessage+1))
	if err != nil || int64(len(raw)) != info.Size() {
		return nil
	}
	after, err := os.Lstat(path)
	if err != nil ||
		!os.SameFile(info, after) ||
		info.Mode() != after.Mode() ||
		info.ModTime() != after.ModTime() ||
		after.Size() != info.Size() ||
		after.Sys().(*syscall.Stat_t).Nlink != 1 ||
		after.Sys().(*syscall.Stat_t).Uid != s.owner {
		return nil
	}
	return raw
}

// Alphabetical tags reproduce the Python compact(asdict(publication)) digest.
type firstPublication struct {
	Artifact      string `json:"artifact"`
	Attempt       int64  `json:"ci_attempt"`
	Run           int64  `json:"ci_run"`
	Helper        string `json:"helper_image"`
	History       string `json:"history"`
	Image         string `json:"image"`
	ImageID       string `json:"image_id"`
	Protocol      string `json:"protocol"`
	ReceiptDigest string `json:"receipt_digest"`
	ReceiptID     int64  `json:"receipt_id"`
	Source        string `json:"sha"`
	Validator     string `json:"validator"`
}

type firstInstallation struct {
	target      publicationRequest
	publication string
	validator   string
	id          string
}

// Decode a nested policy without accepting duplicate or case-folded keys.
func policyFields(raw []byte) map[string]json.RawMessage {
	if !json.Valid(raw) {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if tok, _ := d.Token(); tok != json.Delim('{') {
		return nil
	}
	fields := map[string]json.RawMessage{}
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		var value json.RawMessage
		if err != nil || !ok || fields[name] != nil || d.Decode(&value) != nil {
			return nil
		}
		fields[name] = value
	}
	return fields
}

func (s firstFiles) load() (firstInstallation, error) {
	invalid := fmt.Errorf("invalid first installation or commitment")
	var p firstPublication
	if !exactObject(s.read("first-publication.json"), &p) {
		return firstInstallation{}, invalid
	}
	target := publicationRequest{
		Repository: "ptmt/KeineMagie", Workflow: "Build server docker image",
		Source: p.Source, Image: p.Image, Run: p.Run, Attempt: p.Attempt,
		Service: "keinemagie", Protocol: "managedCompose-v2",
	}
	const prior = "2e132740446101887897eccc36d14d3750afd8cb"
	if !target.valid() ||
		p.Protocol != "restart-1" ||
		p.Source == prior ||
		p.Source == "590c1eb3b5eae6245520541e09097f122f1cf623" ||
		p.Image != "ghcr.io/ptmt/diktat-server@"+p.ImageID ||
		p.ReceiptID <= 0 ||
		!digestRE.MatchString(p.Validator) ||
		!digestRE.MatchString(p.Artifact) ||
		!digestRE.MatchString(p.History) ||
		!prefixedDigest(p.Helper, "python@sha256:") ||
		!prefixedDigest(p.ReceiptDigest, "sha256:") {
		return firstInstallation{}, invalid
	}
	canonical, _ := json.Marshal(p)
	hash := firstHash(canonical)
	fields := policyFields(s.read("first-policy2.json"))
	adapter := policyFields(fields["adapter"])
	var denied, predecessor, publication string
	if len(fields) != 4 ||
		json.Unmarshal(fields["denied"], &denied) != nil ||
		!digestRE.MatchString(denied) ||
		denied == p.Validator ||
		json.Unmarshal(fields["predecessor"], &predecessor) != nil ||
		predecessor != prior ||
		json.Unmarshal(fields["publication_sha256"], &publication) != nil ||
		publication != hash ||
		len(adapter) != 5 {
		return firstInstallation{}, invalid
	}
	var r firstRecord
	r.Service = target.Service
	r.Policy = map[string]string{"protocol": "first-policy2-restart-1", "source": p.Source, "image": p.ImageID, "only": p.Validator, "predecessor": prior, "denied": denied}
	if json.Unmarshal(fields["adapter"], &r.Adapter) != nil ||
		!digests(r.Adapter, "policy2_admin.py", "policy2_first.py", "release_admission.py", "release_window.py", "first_host.py") {
		return firstInstallation{}, invalid
	}
	raw := s.read("first.json")
	var commitment struct {
		Binding firstBinding `json:"binding"`
	}
	if json.Unmarshal(raw, &commitment) != nil || !commitment.Binding.valid() {
		return firstInstallation{}, invalid
	}
	r.Binding = commitment.Binding
	if !bytes.Equal(raw, r.commitment()) {
		return firstInstallation{}, invalid
	}
	return firstInstallation{target, hash, p.Validator, firstHash(raw)}, nil
}

func prefixedDigest(value, prefix string) bool {
	digest, ok := strings.CutPrefix(value, prefix)
	return ok && digestRE.MatchString(digest)
}

// CheckFirstInstallation is shared by the offline installer and launch guard.
func CheckFirstInstallation() error { _, err := (firstFiles{}).load(); return err }

func (s firstFiles) verify(id, publication, floor string) (firstInstallation, error) {
	pins, err := s.load()
	if err != nil || pins.id != id || pins.publication != publication || (floor != "" && pins.validator != floor) {
		return firstInstallation{}, fmt.Errorf("first installation drift")
	}
	return pins, nil
}
