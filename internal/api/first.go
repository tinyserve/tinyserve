package api

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"syscall"
	"time"
)

// Sorted fields reproduce compact(..., sort_keys=True). Round-trip comparison
// rejects duplicate, missing, case-folded and extra keys at every level.
type firstBinding struct {
	Consent string            `json:"consent"`
	Current map[string]string `json:"current"`
	Expires int64             `json:"expires"`
	Report  string            `json:"report"`
	Review  string            `json:"review"`
	Subject string            `json:"subject"`
}

func (b firstBinding) valid() bool {
	return b.Expires > 0 && digests(b.Current, "inventory", "writers", "constraints", "process") && digestRE.MatchString(b.Consent) && digestRE.MatchString(b.Report) && digestRE.MatchString(b.Subject) && digestRE.MatchString(b.Review)
}

type firstRecord struct {
	Adapter  map[string]string `json:"adapter"`
	Binding  firstBinding      `json:"binding"`
	Incident *string           `json:"incident"`
	Policy   map[string]string `json:"policy"`
	Service  string            `json:"service"`
	Session  string            `json:"session"`
}
type firstRequest struct {
	pins      firstInstallation
	Nonce     string      `json:"nonce"`
	Operation string      `json:"operation"`
	Record    firstRecord `json:"record"`
}

func firstHash(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }

func digests(m map[string]string, keys ...string) bool {
	if len(m) != len(keys) {
		return false
	}
	for _, k := range keys {
		if !digestRE.MatchString(m[k]) {
			return false
		}
	}
	return true
}

func (r firstRecord) commitment() []byte {
	record := map[string]any{"adapter": r.Adapter, "binding": r.Binding, "policy": r.Policy, "service": r.Service}
	if r.Incident != nil {
		record["incident"] = *r.Incident
	}
	raw, _ := json.Marshal(record)
	return raw
}

func (req *firstRequest) trusted(raw []byte, files firstFiles) string {
	r := req.Record
	canonical, _ := json.Marshal(req)
	if !digestRE.MatchString(req.Nonce) || !digestRE.MatchString(r.Session) || !bytes.Equal(raw, canonical) {
		return ""
	}
	if r.Incident != nil {
		if !digestRE.MatchString(*r.Incident) || !bytes.Equal(files.read("recovery.json"), r.commitment()) {
			return ""
		}
		r.Incident = nil
	}
	pins, err := files.load()
	if err != nil || firstHash(r.commitment()) != pins.id {
		return ""
	}
	req.pins = pins
	return pins.id
}

// The original commitment identifies the maintenance window even on recovery.
func (req firstRequest) advance(tx *sql.Tx, id string) bool {
	var first, floor, session, incident, phase, publication string
	if tx.QueryRow(`SELECT first_id,floor,session,incident,phase,publication FROM maintenance WHERE slot=1`).Scan(&first, &floor, &session, &incident, &phase, &publication) != nil || time.Now().Unix() >= req.Record.Binding.Expires {
		return false
	}
	r := req.Record
	inc := ""
	if r.Incident != nil {
		inc = *r.Incident
	}
	if id != req.pins.id || (first != "" && publication != req.pins.publication) {
		return false
	}
	switch req.Operation {
	case "acquire":
		if first != "" || inc != "" || floor != "" {
			return false
		}
		first = id
		phase = "held"
	case "recover-held":
		if first != id || floor != req.pins.validator || inc == "" || session == r.Session {
			return false
		}
		if _, err := tx.Exec(`INSERT INTO first_incidents VALUES(?)`, inc); err != nil {
			return false
		}
		phase = "held"
	default:
		if first != id || session != r.Session || inc != incident {
			return false
		}
		switch req.Operation {
		case "check":
			if phase != "held" {
				return false
			}
			phase = "checked"
		case "commit-target-only":
			if inc != "" || phase != "checked" || floor != "" {
				return false
			}
			floor = req.pins.validator
			// Reject old work atomically without consuming the pinned run's key.
			target, _ := json.Marshal(req.pins.target)
			var version int
			if tx.QueryRow("PRAGMA user_version").Scan(&version) != nil {
				return false
			}
			if version == 4 {
				var epoch string
				if tx.QueryRow("SELECT identity FROM maintenance WHERE slot=1").Scan(&epoch) != nil {
					return false
				}
				target = append([]byte(epoch+":"), target...)
			}
			if _, err := tx.Exec(`UPDATE jobs SET state='rejected' WHERE state IN ('busy','queued') AND payload<>?`, string(target)); err != nil {
				return false
			}
			phase = "committed"
		case "readback":
			if floor != req.pins.validator || (inc == "" && phase != "committed") || (inc != "" && phase != "checked") {
				return false
			}
			phase = "confirmed"
		default:
			return false
		}
	}
	_, err := tx.Exec(`UPDATE maintenance SET publication=?,first_id=?,floor=?,session=?,incident=?,phase=? WHERE slot=1`, req.pins.publication, first, floor, r.Session, inc, phase)
	return err == nil
}

// A reconciled window is not a policy reset. Keep the same scoped
// registry/rollback checks, but allow the pinned publication through.
func (q *protectedQueue) restricted() (bool, error) {
	active, err := q.currentWindow(q.db)
	if err != nil || active != "" {
		return true, err
	}
	return q.floorBlocks(publicationRequest{})
}

// Caller has validated the current window and holds lifecycleMu or q.mu.
func (q *protectedQueue) floorBlocks(p publicationRequest) (bool, error) {
	blocked, _, err := q.admitPublication(p)
	return blocked, err
}

// A fresh epoch never installs the first writer. Once confirmed and reconciled,
// only the sealed recurring adapter may evaluate descendants of that writer.
func (q *protectedQueue) admitPublication(p publicationRequest) (bool, *firstInstallation, error) {
	if s := q.standalone; s != nil {
		// A baseline is an exclusion, not a first publication or a success receipt.
		// Ancestry and the current standalone writer are verified by the pinned adapter.
		return !p.valid() || p.Source == s.config.Source || p.Image == s.config.Image, nil, nil
	}
	var floor, id, publication, phase string
	if err := q.db.QueryRow(`SELECT floor,first_id,publication,phase FROM maintenance WHERE slot=1`).Scan(&floor, &id, &publication, &phase); err != nil {
		return true, nil, err
	}
	if floor == "" {
		return q.epoch != nil, nil, nil
	}
	pins, err := q.files.verify(id, publication, floor)
	if err != nil {
		return true, nil, err
	}
	if q.epoch == nil {
		return p != pins.target, nil, nil
	}
	if phase != "confirmed" || !p.valid() || p.Source == pins.target.Source || p.Image == pins.target.Image || p.Run == pins.target.Run {
		return true, nil, nil
	}
	return false, &pins, nil
}

const firstDir = "/Library/Keinemagie"
const firstPath = firstDir + "/first-authority.sock"

func protectedEndpoint() bool {
	for _, dir := range []string{"/", "/Library", firstDir} {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 || info.Sys().(*syscall.Stat_t).Uid != 0 {
			return false
		}
	}
	info, err := os.Lstat(firstPath)
	return err == nil && info.Mode()&os.ModeSocket != 0 && info.Sys().(*syscall.Stat_t).Uid == 0
}

// StartFirstAuthority accepts only the system-provisioned launchd socket.
// This process runs as the trusted home administrator, not as root.
func (h *Handler) StartFirstAuthority(ln *net.UnixListener) (func(), error) {
	if h.queue == nil || os.Geteuid() == 0 || ln.Addr().String() != firstPath || !protectedEndpoint() {
		return nil, fmt.Errorf("untrusted first authority endpoint")
	}
	return h.serveFirst(ln, uint32(os.Geteuid())), nil
}

func (h *Handler) serveFirst(ln *net.UnixListener, peer uint32) func() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.AcceptUnix()
			if err != nil {
				return
			}
			h.firstExchange(c, peer)
			c.Close()
		}
	}()
	return func() { ln.Close(); <-done }
}

func (h *Handler) firstExchange(c *net.UnixConn, peer uint32) {
	if !firstPeer(c, peer) || (h.queue.files.dir == "" && !protectedEndpoint()) {
		return
	}
	c.SetDeadline(time.Now().Add(5 * time.Second))
	line, err := bufio.NewReaderSize(c, maxMessage).ReadSlice('\n')
	if err != nil {
		return
	}
	raw := line[:len(line)-1]
	var req firstRequest
	if json.Unmarshal(raw, &req) != nil {
		return
	}
	h.lifecycleMu.Lock()
	id := req.trusted(raw, h.queue.files)
	action := "check"
	if req.Operation == "acquire" {
		action = "acquire"
	}
	ok := id != "" && h.queue.maintenanceTransition(maintenanceRequest{Action: action, Window: id, Challenge: req.Nonce}, &req) == 200
	h.lifecycleMu.Unlock()
	if ok {
		fmt.Fprintf(c, `{"authorized":true,"request_sha256":"%s"}`+"\n", firstHash(raw))
	}
}
