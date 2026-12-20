package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"tinyserve/internal/docker"
	"tinyserve/internal/generate"
	"tinyserve/internal/state"
)

const maintenancePath = "/maintenance/keinemagie"

type maintenanceRequest struct {
	Action    string `json:"action"`
	Window    string `json:"window"`
	Challenge string `json:"challenge"`
}

func (h *Handler) bearerOK(r *http.Request, want string) bool {
	auth := r.Header.Get("Authorization")
	key := strings.TrimPrefix(auth, "Bearer ")
	if e := h.BrewEpoch; e != nil {
		secret, ok := strings.CutPrefix(key, e.Identity+".")
		if !ok || len(secret) < 32 {
			return false
		}
	}
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
	if len(r.Header.Values("Authorization")) != 1 || key == auth || len(key) < 32 || strings.ContainsAny(key, " \t\n\r") || subtle.ConstantTimeCompare([]byte(hash), []byte(want)) != 1 {
		return false
	}
	return true
}

// A jobs-only database cannot prove that maintenance history never existed.
func (files firstFiles) initMaintenance(db *sql.DB, anchor string, epoch *BrewEpoch) error {
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if (version == 4) != (epoch != nil) {
		return errors.New("ledger enrollment mismatch")
	}
	switch version {
	case 1, 2, 3, 4:
	default:
		return errors.New("unsupported maintenance ledger")
	}
	// A separate data-dir anchor distinguishes lost/replaced ledgers from
	// first enable. Incomplete provisioning also fails closed.
	var identity string
	if err := db.QueryRow(`SELECT identity FROM maintenance WHERE slot=1`).Scan(&identity); err != nil || !digestRE.MatchString(identity) || (epoch != nil && identity != epoch.Identity) {
		return errors.New("invalid ledger identity")
	}
	if b, err := os.ReadFile(anchor); err != nil || string(b) != identity {
		return errors.New("ledger anchor mismatch")
	}
	if version < 2 {
		if _, err := db.Exec(`BEGIN IMMEDIATE;
 ALTER TABLE maintenance ADD COLUMN first_id TEXT NOT NULL DEFAULT '';
 ALTER TABLE maintenance ADD COLUMN floor TEXT NOT NULL DEFAULT '';
 ALTER TABLE maintenance ADD COLUMN session TEXT NOT NULL DEFAULT '';
 ALTER TABLE maintenance ADD COLUMN incident TEXT NOT NULL DEFAULT '';
 ALTER TABLE maintenance ADD COLUMN phase TEXT NOT NULL DEFAULT '';
 CREATE TABLE first_incidents(id TEXT PRIMARY KEY NOT NULL);
 PRAGMA user_version=2;
 COMMIT;`); err != nil {
			return err
		}
	}
	if version < 3 {
		// Never backfill an already-started first window from newly supplied files.
		var started bool
		if err := db.QueryRow(`SELECT first_id<>'' OR floor<>'' OR phase<>'' FROM maintenance WHERE slot=1`).Scan(&started); err != nil || started {
			return errors.New("unbound legacy first window")
		}
		if _, err := db.Exec(`BEGIN IMMEDIATE;
 ALTER TABLE maintenance ADD COLUMN publication TEXT NOT NULL DEFAULT '';
 PRAGMA user_version=3;
 COMMIT;`); err != nil {
			return err
		}
	}
	_, err := files.readWindow(db, anchor)
	return err
}

func (files firstFiles) checkBrewReturn(db *sql.DB) error {
	var first, phase, active string
	if err := db.QueryRow(`SELECT first_id,phase,active FROM maintenance WHERE slot=1`).Scan(&first, &phase, &active); err != nil {
		return err
	}
	// Do not recover or dispatch as the GUI job during a system handover.
	// A later unrelated maintenance hold still reopens normally.
	if first == "" {
		dir := files.dir
		if dir == "" {
			dir = firstDir
		}
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			return errors.New("pending first installation")
		}
		return nil
	}
	if active == first || phase != "confirmed" {
		return errors.New("first authority reconciliation required")
	}
	return nil
}

type windowReader interface{ QueryRow(string, ...any) *sql.Row }

func (q *protectedQueue) currentWindow(db windowReader) (string, error) {
	if q.epoch != nil {
		if err := q.epoch.Verify(); err != nil {
			return "", err
		}
	}
	root, err := os.Lstat(q.root)
	if err != nil || !os.SameFile(root, q.rootInfo) || root.Mode().Perm()&0077 != 0 {
		return "", errors.New("protected directory changed")
	}
	ledger, err := os.Lstat(filepath.Join(q.root, "queue.db"))
	if err != nil || !os.SameFile(ledger, q.ledgerInfo) {
		return "", errors.New("protected ledger changed")
	}
	if q.standalone != nil {
		return "", q.standalone.verify(q.root, db)
	}
	return q.files.readWindow(db, q.root+".identity")
}

func (files firstFiles) readWindow(db windowReader, anchor string) (string, error) {
	var id, identity, floor, first, phase, publication string
	var known bool
	err := db.QueryRow(`SELECT active,identity,floor,first_id,phase,publication, EXISTS(SELECT 1 FROM used_windows WHERE id=active) FROM maintenance WHERE slot=1`).Scan(&id, &identity, &floor, &first, &phase, &publication, &known)
	if err != nil {
		return "", err
	}
	switch phase {
	case "":
		if first != "" || floor != "" || publication != "" {
			return "", errors.New("invalid initial state")
		}
	case "held", "checked", "committed", "confirmed":
		if _, err := files.verify(first, publication, floor); err != nil || (floor == "" && (phase == "confirmed" || phase == "committed")) {
			return "", errors.New("invalid first policy")
		}
	default:
		return "", errors.New("invalid first phase")
	}
	if id != "" && (!digestRE.MatchString(id) || !known) {
		return "", errors.New("invalid maintenance window")
	}
	info, err := os.Lstat(anchor)
	if err != nil || !info.Mode().IsRegular() || info.Size() != 64 {
		return "", errors.New("missing or invalid ledger anchor")
	}
	raw, err := os.ReadFile(anchor)
	if err != nil || string(raw) != identity {
		return "", errors.New("protected ledger identity changed")
	}
	return id, nil
}

func (h *Handler) maintenance(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.adminHash == "" || h.queue == nil {
		w.WriteHeader(404)
		return
	}
	if !h.bearerOK(r, h.adminHash) {
		w.WriteHeader(403)
		return
	}
	var req maintenanceRequest
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxMessage))
	if err != nil || r.Method != "POST" || r.URL.RequestURI() != maintenancePath || len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Type") != "application/json" || len(r.Header.Values("Content-Encoding")) != 0 || !exactObject(raw, &req) || !digestRE.MatchString(req.Window) || !digestRE.MatchString(req.Challenge) {
		w.WriteHeader(400)
		return
	}
	// Same lock order as dispatch completion. Never hold either during HTTP I/O.
	h.lifecycleMu.Lock()
	code := h.queue.transition(req)
	h.lifecycleMu.Unlock()
	if code != 200 {
		w.WriteHeader(code)
		return
	}
	state := "held"
	if req.Action == "reconcile" {
		state = "reconciled"
	}
	writeJSON(w, struct {
		maintenanceRequest
		State string `json:"state"`
	}{req, state})
}

func (q *protectedQueue) transition(req maintenanceRequest) int {
	return q.maintenanceTransition(req, nil)
}

func (q *protectedQueue) maintenanceTransition(req maintenanceRequest, first *firstRequest) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failed {
		return 503
	}
	tx, err := q.db.Begin()
	if err != nil {
		return 503
	}
	defer tx.Rollback()
	active, err := q.currentWindow(tx)
	if err != nil {
		return 503
	}
	var unsafe bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM jobs WHERE state IN ('running','uncertain'))`).Scan(&unsafe); err != nil {
		return 503
	}
	if unsafe {
		return 409
	}
	next := req.Window
	switch req.Action {
	case "acquire":
		if active != "" {
			return 409
		}
		result, err := tx.Exec(`INSERT INTO used_windows(id) VALUES(?) ON CONFLICT(id) DO NOTHING`, req.Window)
		if err != nil {
			return 503
		}
		n, err := result.RowsAffected()
		if err != nil {
			return 503
		}
		if n != 1 {
			return 409
		}
	case "check", "reconcile":
		if active != req.Window {
			return 409
		}
		if req.Action == "check" {
			if first == nil {
				return 200
			}
		} else {
			// Reconciliation cannot stand in for first-authority readback.
			if q.epoch != nil {
				var incomplete bool
				if err := tx.QueryRow(`SELECT first_id<>'' AND phase<>'confirmed' FROM maintenance WHERE slot=1`).Scan(&incomplete); err != nil {
					return 503
				}
				if incomplete {
					return 409
				}
			}
			next = ""
		}
	default:
		return 400
	}
	if first != nil && !first.advance(tx, req.Window) {
		return 409
	}
	if _, err = tx.Exec(`UPDATE maintenance SET active=? WHERE slot=1`, next); err != nil {
		return 503
	}
	if tx.Commit() != nil {
		return 503
	}
	if got, err := q.currentWindow(q.db); err != nil || got != next {
		return 503
	}
	q.notify()
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return 200
}

// Admission and the entire mutation share lifecycleMu with maintenance
// transitions. Production starts the ledger before serving any listener.
func (h *Handler) beginMutation(w http.ResponseWriter) (held, ok bool) {
	h.lifecycleMu.Lock()
	if h.queue == nil {
		return false, true
	}
	restricted, err := h.queue.restricted()
	if err != nil {
		h.lifecycleMu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
		return false, false
	}
	return restricted, true
}

func (h *Handler) beginGlobalMutation(w http.ResponseWriter) bool {
	held, ok := h.beginMutation(w)
	if held {
		h.lifecycleMu.Unlock()
		w.WriteHeader(http.StatusLocked)
		return false
	}
	return ok
}

// Registry edits do not go through Up. Check both the old and proposed
// service (including disabled entries) against the same resolved Compose and
// live Docker identities before changing state, DNS or volume directories.
func (h *Handler) denyRegistryMutation(ctx context.Context, w http.ResponseWriter, st state.State, index int, candidate state.Service) bool {
	for _, svc := range st.Services {
		if !docker.ProtectedService(generate.ComposeServiceName(svc.Name)) {
			continue
		}
		if svc.ID != "" && svc.ID == candidate.ID {
			w.WriteHeader(http.StatusLocked)
			return true
		}
		for _, host := range svc.Hostnames {
			for _, alias := range candidate.Hostnames {
				if strings.EqualFold(strings.TrimSuffix(host, "."), strings.TrimSuffix(alias, ".")) {
					w.WriteHeader(http.StatusLocked)
					return true
				}
			}
		}
	}
	st.Services = append([]state.Service(nil), st.Services...)
	candidate.Enabled = true
	if index < 0 {
		st.Services = append(st.Services, candidate)
	} else {
		st.Services[index] = candidate
	}
	for i, svc := range st.Services {
		if docker.ProtectedService(generate.ComposeServiceName(svc.Name)) {
			st.Services[i].Enabled = true
		}
	}
	out, err := generate.GenerateBaseFiles(ctx, st, h.GeneratedRoot)
	if err == nil {
		defer os.RemoveAll(out.StagingDir)
		err = docker.NewRunner(out.StagingDir).CheckService(ctx, generate.ComposeServiceName(candidate.Name))
	}
	if errors.Is(err, docker.ErrProtectedTarget) {
		w.WriteHeader(http.StatusLocked)
		return true
	}
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	}
	return false
}
