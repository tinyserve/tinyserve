package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
)

func TestEpochRejectsOldJobsAndCredentials(t *testing.T) {
	dir := t.TempDir()
	if err := InitializeBrewEpoch(dir, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(dir + "/protected-keinemagie.identity")
	id := string(raw)
	path := dir + "/adapter"
	script := "#!/bin/sh\nexit 1\n"
	if err := os.WriteFile(path, []byte(script), 0500); err != nil {
		t.Fatal(err)
	}
	var lost atomic.Bool
	e := &BrewEpoch{Identity: id, Verify: func() error {
		if lost.Load() {
			return errors.New("lost seal")
		}
		return nil
	}, AdapterPath: path, AdapterSHA256: sum(script), TokenSHA256: sum(token), MaintenanceSHA256: sum("other")}
	h := &Handler{BrewEpoch: e}
	mux := http.NewServeMux()
	stop, err := h.RegisterProtected(context.Background(), mux, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if got := post(mux, route+"/status", publication, token).Code; got != 403 {
		t.Fatalf("legacy bearer: %d", got)
	}
	stop()
	e.TokenSHA256 = sum(id + "." + token)
	mux = http.NewServeMux()
	stop, err = h.RegisterProtected(context.Background(), mux, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if got := post(mux, route+"/status", publication, id+"."+token).Code; got != 404 {
		t.Fatalf("fresh bearer: %d", got)
	}
	// A previous build submitted again with the new credential is not fresh.
	if got := post(mux, route, publication, id+"."+token).Code; got != 423 {
		t.Fatalf("historical resubmission: %d", got)
	}
	lost.Store(true)
	if got := post(mux, route+"/status", publication, id+"."+token).Code; got != 503 {
		t.Fatalf("unsealed receipt status: %d", got)
	}
	lost.Store(false)
	stop()
	q, closeQ, err := (firstFiles{}).openBoundQueue(dir, e)
	if err != nil {
		t.Fatal(err)
	}
	defer closeQ()
	var pub publicationRequest
	if json.Unmarshal([]byte(publication), &pub) != nil {
		t.Fatal("fixture")
	}
	if _, code, _ := q.lookup(pub, true); code != 423 {
		t.Fatal(code)
	}
	// Model a pending retry surviving an upgrade from the unfenced worker.
	payload, _ := json.Marshal(pub)
	if _, err = q.db.Exec(`INSERT INTO jobs(run,attempt,payload,state) VALUES(?,?,?,'busy')`, pub.Run, pub.Attempt, id+":"+string(payload)); err != nil {
		t.Fatal(err)
	}
	if _, err = q.step(context.Background(), h, adapter{}); err != nil {
		t.Fatal(err)
	}
	var retired string
	if err = q.db.QueryRow("SELECT state FROM jobs").Scan(&retired); err != nil || retired != "rejected" {
		t.Fatal(retired, err)
	}
	closeQ()
	db, err := sql.Open("sqlite", dir+"/protected-keinemagie/queue.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var stored string
	if err = db.QueryRow("SELECT payload FROM jobs").Scan(&stored); err != nil || !strings.HasPrefix(stored, id+":") {
		t.Fatal("unbound job", err)
	}
	if _, err = db.Exec("UPDATE jobs SET state='running',payload=?", publication); err != nil {
		t.Fatal(err)
	}
	if _, stop, err := (firstFiles{}).openBoundQueue(dir, e); err == nil {
		stop()
		t.Fatal("adopted old job")
	}
	var state string
	if err = db.QueryRow("SELECT state FROM jobs").Scan(&state); err != nil || state != "running" {
		t.Fatal("old job changed")
	}
}
func TestEpochRequiresConfirmedReconciliation(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := InitializeBrewEpoch(dir, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	identity, err := os.ReadFile("protected-keinemagie.identity")
	if err != nil {
		t.Fatal(err)
	}
	e := &BrewEpoch{Identity: string(identity), Verify: func() error { return nil }}
	files := firstFiles{dir, uint32(os.Geteuid())}
	fixturePins(t, 76543)
	c := fixtureCommitment()
	expected, _ := json.Marshal(c)
	if err := os.WriteFile("first.json", expected, 0600); err != nil {
		t.Fatal(err)
	}
	c["session"] = sum("first-session")
	c["incident"] = nil
	t.Setenv("TINYSERVE_KM_FIRST_AUTHORITY", "")
	if _, closeEarly, err := files.openBoundQueue(dir, e); err == nil {
		closeEarly()
		t.Fatal("ordinary Brew startup before first installation")
	}
	t.Setenv("TINYSERVE_KM_FIRST_AUTHORITY", "1")
	q, stop, err := files.openBoundQueue(dir, e)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	pins, err := files.load()
	if err != nil {
		t.Fatal(err)
	}
	next := pins.target
	next.Source = strings.Repeat("c", 40)
	next.Run++
	next.Image = "ghcr.io/ptmt/diktat-server@sha256:" + sum("new")
	reconcile := maintenanceRequest{Action: "reconcile", Window: pins.id, Challenge: sum("release")}
	for _, op := range []string{"acquire", "check", "commit-target-only", "readback"} {
		raw, _ := json.Marshal(map[string]any{"operation": op, "record": c, "nonce": sum(op)})
		var req firstRequest
		if json.Unmarshal(raw, &req) != nil || req.trusted(raw, files) != pins.id {
			t.Fatal(op)
		}
		action := "check"
		if op == "acquire" {
			action = op
		}
		if code := q.maintenanceTransition(maintenanceRequest{Action: action, Window: pins.id}, &req); code != 200 {
			t.Fatal(op, code)
		}
		if _, code, _ := q.lookup(next, true); code != 423 {
			t.Fatal(op, code)
		}
		if op != "readback" && q.transition(reconcile) != 409 {
			t.Fatal("premature reconciliation", op)
		}
	}
	if q.transition(reconcile) != 200 {
		t.Fatal("reconcile")
	}
	stop()
	t.Setenv("TINYSERVE_KM_FIRST_AUTHORITY", "")
	q, stop, err = files.openBoundQueue(dir, e)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if _, code, _ := q.lookup(pins.target, true); code != 423 {
		t.Fatal("already deployed", code)
	}
	if _, code, _ := q.lookup(next, true); code != 202 {
		t.Fatal("candidate", code)
	}
	script := "#!/bin/sh\ncat > \"${0%/*}/observed\"\nprintf '%s\\n' '{\"state\":\"deferred\"}'\n"
	if err := os.WriteFile("adapter", []byte(script), 0500); err != nil {
		t.Fatal(err)
	}
	if more, err := q.step(context.Background(), &Handler{}, adapter{path: dir + "/adapter", pin: sum(script)}); err != nil || !more {
		t.Fatal(more, err)
	}
	raw, err := os.ReadFile(q.root + "/observed")
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Protocol         string
		First, Candidate publicationRequest
		Validator        string
	}
	if json.Unmarshal(raw, &wire) != nil || wire.Protocol != "km-descendant-v1" || wire.First != pins.target || wire.Validator != pins.validator || wire.Candidate != next {
		t.Fatal(string(raw))
	}
	if ops := os.Getenv("KM_OPS"); ops != "" {
		// Feed the actual staged adapter input to the matching installed parser.
		cmd := exec.Command("python3", "-IB", "-c", `import sys
sys.path.insert(0,sys.argv[1])
import recurring_host as h
wire=h.parse_wire(sys.stdin.buffer.read())
assert wire['first']['source_sha']==sys.argv[2] and wire['candidate']['source_sha']==sys.argv[3]`, ops, pins.target.Source, next.Source)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir}
		cmd.Stdin = strings.NewReader(string(raw))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("epoch adapter: %v: %s", err, out)
		}
	}
}

func TestEpochRequiresIndependentAnchor(t *testing.T) {
	dir := t.TempDir()
	if err := InitializeBrewEpoch(dir, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, stop, err := openQueue(dir); err == nil {
		stop()
		t.Fatal("legacy downgrade")
	}
	raw, err := os.ReadFile(dir + "/protected-keinemagie.identity")
	if err != nil {
		t.Fatal(err)
	}
	valid := true
	e := &BrewEpoch{Identity: string(raw), Verify: func() error {
		if !valid {
			return errors.New("lost seal")
		}
		return nil
	}}
	h := &Handler{BrewEpoch: e}
	stop, err := h.RegisterProtected(context.Background(), http.NewServeMux(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	valid = false
	if _, err := h.queue.restricted(); err == nil {
		t.Fatal("lost seal ignored")
	}
	stop()
	valid = true
	e.Identity = strings.Repeat("a", 64)
	if _, err := h.RegisterProtected(context.Background(), http.NewServeMux(), dir); err == nil {
		t.Fatal("wrong epoch")
	}
}

func TestBrewFirstClient(t *testing.T) {
	ops := os.Getenv("KM_OPS")
	if ops == "" {
		t.Skip("set KM_OPS to KeineMagie df546b6 ops directory")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	if err := InitializeBrewEpoch(dir, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("protected-keinemagie.identity")
	if err != nil {
		t.Fatal(err)
	}
	id := string(raw)
	ci, maintenance := id+"."+token, id+"."+admin
	fixturePins(t, 76543)
	files := firstFiles{dir, uint32(os.Geteuid())}
	c := fixtureCommitment()
	initial, _ := json.Marshal(c)
	if err := os.WriteFile("first.json", initial, 0600); err != nil {
		t.Fatal(err)
	}
	pins, err := files.load()
	if err != nil {
		t.Fatal(err)
	}
	target, _ := json.Marshal(pins.target)
	next := pins.target
	next.Source = strings.Repeat("c", 40)
	next.Run++
	next.Image = "ghcr.io/ptmt/diktat-server@sha256:" + sum("new")
	candidate, _ := json.Marshal(next)
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	quotedOps, _ := json.Marshal(ops)
	script := "#!" + python + ` -IB
import sys,json
sys.path.insert(0,` + string(quotedOps) + `)
import recurring_host as h
wire=h.parse_wire(sys.stdin.buffer.read())
assert wire["first"]==` + string(target) + ` and wire["candidate"]==` + string(candidate) + `
print(json.dumps(dict(wire["candidate"],state="verified",generation_sha256="` + sum("generation") + `")))
`
	if err := os.WriteFile("adapter", []byte(script), 0500); err != nil {
		t.Fatal(err)
	}
	var lost atomic.Bool
	e := &BrewEpoch{Identity: id, Verify: func() error {
		if lost.Load() {
			return errors.New("seal drift")
		}
		return nil
	}, AdapterPath: dir + "/adapter", AdapterSHA256: sum(script), TokenSHA256: sum(ci), MaintenanceSHA256: sum(maintenance)}
	start := func(first bool) (*Handler, *http.ServeMux, *http.ServeMux, func(), error) {
		flag := ""
		if first {
			flag = "1"
		}
		t.Setenv("TINYSERVE_KM_FIRST_AUTHORITY", flag)
		h, _, _ := lifecycleHandler(t)
		h.firstFiles = files
		h.BrewEpoch = e
		local, hook := http.NewServeMux(), http.NewServeMux()
		h.RegisterRoutes(local, nil)
		stop, err := h.StartProtected(context.Background(), hook, dir, nil)
		return h, local, hook, stop, err
	}
	if _, _, _, stop, err := start(false); err == nil {
		stop()
		t.Fatal("Brew resumed before first acquisition")
	}
	for _, stage := range []string{"first", "recover"} {
		if stage == "recover" {
			if _, _, _, stop, err := start(false); err == nil {
				stop()
				t.Fatal("premature return to Brew")
			}
			c["incident"] = strings.Repeat("e", 64)
			recovery, _ := json.Marshal(c)
			if err := os.WriteFile("recovery.json", recovery, 0600); err != nil {
				t.Fatal(err)
			}
		}
		h, local, hook, stop, err := start(true)
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		if _, otherStop, err := files.openBoundQueue(dir, e); err == nil {
			otherStop()
			t.Fatal("parallel owner")
		}
		if got := post(hook, route, publication, ci).Code; got != 423 {
			t.Fatal("system job dispatched before handback", got)
		}
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: "first.sock", Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		closeServer := h.serveFirst(ln, uint32(os.Geteuid()))
		cmd := exec.Command("python3", "-IB", "-c", firstClient, ops, stage)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir}
		out, err := cmd.CombinedOutput()
		closeServer()
		if err != nil {
			t.Fatalf("%s: %v %s", stage, err, out)
		}
		if post(local, control, body("check", string(initial)), maintenance).Code != 200 {
			t.Fatal("hold lost")
		}
		if stage == "recover" {
			reconcile := body("reconcile", string(initial))
			lost.Store(true)
			if post(local, control, reconcile, maintenance).Code != 503 {
				t.Fatal("unsealed reconciliation")
			}
			lost.Store(false)
			if post(local, control, reconcile, admin).Code != 403 || post(local, control, reconcile, maintenance).Code != 200 {
				t.Fatal("reconciliation")
			}
		}
		stop()
	}
	_, _, hook, stop, err := start(false)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if post(hook, route, string(target), ci).Code != 423 || post(hook, route, string(candidate), token).Code != 403 {
		t.Fatal("lost floor or epoch")
	}
	for _, path := range []string{route, route + "/status"} {
		if w := post(hook, path, string(candidate), ci); w.Code != 200 || !strings.Contains(w.Body.String(), sum("generation")) {
			t.Fatal(path, w.Code, w.Body)
		}
	}
}

func TestEpochFirstReconcileRequiresConfirmation(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := InitializeBrewEpoch(dir, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile("protected-keinemagie.identity")
	if err != nil {
		t.Fatal(err)
	}
	fixturePins(t, 76543)
	commitment, _ := json.Marshal(fixtureCommitment())
	if err := os.WriteFile("first.json", commitment, 0600); err != nil {
		t.Fatal(err)
	}
	files := firstFiles{dir, uint32(os.Geteuid())}
	pins, err := files.load()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TINYSERVE_KM_FIRST_AUTHORITY", "1")
	q, stop, err := files.openBoundQueue(dir, &BrewEpoch{Identity: string(raw), Verify: func() error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	var record firstRecord
	if err := json.Unmarshal(commitment, &record); err != nil {
		t.Fatal(err)
	}
	record.Session = sum("session")
	req := maintenanceRequest{Action: "acquire", Window: pins.id, Challenge: sum("challenge")}
	if code := q.maintenanceTransition(req, &firstRequest{pins: pins, Operation: "acquire", Record: record}); code != 200 {
		t.Fatal(code)
	}
	req.Action = "reconcile"
	if code := q.transition(req); code != 409 {
		t.Fatal("released unconfirmed first window", code)
	}
}
