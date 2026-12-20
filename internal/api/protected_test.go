package api

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const route = "/webhook/deploy/keinemagie"
const token = "fake-ci-token-only-long-enough-for-tests"
const publication = `{"repository":"ptmt/KeineMagie","workflow":"Build server docker image","source_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","image":"ghcr.io/ptmt/diktat-server@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","run_id":42,"run_attempt":1,"service":"keinemagie","protocol":"managedCompose-v2"}`

func post(m http.Handler, path, body, key string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	m.ServeHTTP(w, r)
	return w
}
func sum(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
func setupDelivery(t *testing.T, script string) string {
	t.Helper()
	dir := commissionedDir(t)
	file := filepath.Join(dir, "adapter")
	script = "#!/bin/sh\noriginal='" + file + "'\n" + strings.ReplaceAll(script, "$0.", "$original.")
	if err := os.WriteFile(file, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TINYSERVE_KM_ADAPTER", file)
	t.Setenv("TINYSERVE_KM_ADAPTER_SHA256", sum(script))
	t.Setenv("TINYSERVE_KM_TOKEN_SHA256", sum(token))
	return dir
}
func TestProtectedDelivery(t *testing.T) {
	gen := strings.Repeat("d", 64)
	want := strings.TrimSuffix(publication, "}") + `,"state":"verified","generation_sha256":"` + gen + `"}`
	dir := setupDelivery(t, `test "$#" = 0 && test -z "$TINYSERVE_KM_TOKEN_SHA256" || exit 1
read -r line
printf '%s\n' "${line%\}}"'`+want[len(publication)-1:]+`'`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := &Handler{}
	m := http.NewServeMux()
	m.HandleFunc("/webhook/deploy/", h.HandleWebhookDeploy)
	closeQueue, err := h.RegisterProtected(ctx, m, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer closeQueue()
	if w := post(m, route, publication, token); w.Code != 200 || strings.TrimSpace(w.Body.String()) != want {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
func startQueue(t *testing.T, dir string) (*http.ServeMux, func()) {
	t.Helper()
	h := &Handler{}
	m := http.NewServeMux()
	m.HandleFunc("/webhook/deploy/", h.HandleWebhookDeploy)
	stop, err := h.RegisterProtected(context.Background(), m, dir)
	if err != nil {
		t.Fatal(err)
	}
	return m, stop
}
func TestProtectedRestart(t *testing.T) {
	dir := setupDelivery(t, `read -r line
cd "$(dirname "$original")" || exit 1
echo called >>calls
state=busy
[ ! -f ready ] || state=stale
printf '%s\n' "${line%\}}"',"state":"'"$state"'"}'`)
	m, stop := startQueue(t, dir)
	for _, path := range []string{route, route, route + "/status"} {
		if w := post(m, path, publication, token); w.Code != 202 || !strings.Contains(w.Body.String(), `"state":"busy"`) {
			t.Errorf("busy %d %s", w.Code, w.Body)
		}
	}
	stop()
	if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	m, stop = startQueue(t, dir)
	defer stop()
	for i := 0; i < 100; i++ {
		w := post(m, route+"/status", publication, token)
		if w.Code == 409 && strings.Contains(w.Body.String(), `"state":"stale"`) {
			break
		}
		if i == 99 {
			t.Fatalf("restart: %d %s", w.Code, w.Body)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if w := post(m, route, publication, token); w.Code != 409 {
		t.Fatal(w.Code)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if string(raw) != "called\ncalled\n" {
		t.Fatal(string(raw))
	}
}
func TestProtectedDenials(t *testing.T) {
	dir := setupDelivery(t, `exit 1`)
	m, stop := startQueue(t, dir)
	defer stop()
	for _, path := range []string{route, route + "/status"} {
		for _, bad := range []string{"", token + "x"} {
			if w := post(m, path, publication, bad); w.Code != 403 {
				t.Fatalf("auth %d", w.Code)
			}
		}
		for _, body := range []string{"", publication + "{}", strings.Repeat(" ", 8192) + publication, `{"run_id":42,` + publication[1:], `{"command":"deploy",` + publication[1:], strings.Replace(publication, "run_id", "RUN_ID", 1), strings.Replace(publication, "42", "true", 1), strings.Replace(publication, "42", "0", 1), strings.Replace(publication, "keinemagie", "other", 1), strings.Replace(publication, "ptmt/KeineMagie", "fork/KeineMagie", 1), strings.Replace(publication, "docker", "fake", 1), strings.Replace(publication, "@sha256:", ":latest", 1), strings.Replace(publication, "managedCompose-v2", "managedCompose-v1", 1)} {
			if w := post(m, path, body, token); w.Code != 400 {
				t.Fatalf("body %d", w.Code)
			}
		}
	}
	if w := post(m, route+"?timeout=5", publication, token); w.Code != 400 {
		t.Fatal(w.Code)
	}
	if w := post(m, route+"/status", publication, token); w.Code != 404 {
		t.Fatal(w.Code)
	}
	if _, err := (&Handler{}).RegisterProtected(context.Background(), http.NewServeMux(), dir); err == nil {
		t.Fatal("second worker")
	}
	t.Setenv("TINYSERVE_KM_ADAPTER_SHA256", strings.Repeat("a", 64))
	if _, err := (&Handler{}).RegisterProtected(context.Background(), http.NewServeMux(), dir); err == nil {
		t.Fatal("incorrect pin")
	}
	for _, key := range []string{"TINYSERVE_KM_ADAPTER_SHA256", "TINYSERVE_KM_ADAPTER", "TINYSERVE_KM_TOKEN_SHA256"} {
		t.Setenv(key, "")
	}
	stop() // even disabled receivers now own the maintenance ledger
	off, done := startQueue(t, dir)
	defer done()
	if w := post(off, route, publication, token); w.Code != 403 {
		t.Fatal(w.Code)
	}
}
func TestProtectedUncertain(t *testing.T) {
	for _, script := range []string{`exit 1`, `echo not-json`, `echo '` + publication[:len(publication)-1] + `,"state":"busy"}';exit 1`, `echo '` + strings.Replace(publication[:len(publication)-1], "42", "43", 1) + `,"state":"busy"}'`, `echo '` + publication[:len(publication)-1] + `,"state":"verified"}'`, `printf '%10000s' '';echo '` + publication[:len(publication)-1] + `,"state":"busy"}'`} {
		dir := setupDelivery(t, `echo call >>"$0.calls"
`+script)
		m, stop := startQueue(t, dir)
		w := post(m, route, publication, token)
		stop()
		if w.Code != 409 || !strings.Contains(w.Body.String(), "uncertain") {
			t.Errorf("expected fence: %d %s", w.Code, w.Body)
		}
		m, stop = startQueue(t, dir)
		w = post(m, route, strings.Replace(publication, "42", "43", 1), token)
		stop()
		if w.Code != 409 {
			t.Errorf("expected restart fence: %d", w.Code)
		}
		raw, _ := os.ReadFile(filepath.Join(dir, "adapter.calls"))
		if string(raw) != "call\n" {
			t.Error("unexpected replay")
		}
	}
}
func TestProtectedDuplicate(t *testing.T) {
	dir := setupDelivery(t, `echo call >>"$0.calls"
read -r line
printf '%s\n' "${line%\}}"',"state":"verified","generation_sha256":"`+strings.Repeat("e", 64)+`"}'`)
	m, stop := startQueue(t, dir)
	codes := make(chan int, 12)
	for i := 0; i < 12; i++ {
		go func() { codes <- post(m, route, publication, token).Code }()
	}
	for i := 0; i < 12; i++ {
		if c := <-codes; c != 200 {
			t.Error(c)
		}
	}
	stop()
	m, stop = startQueue(t, dir)
	defer stop()
	if w := post(m, route, publication, token); w.Code != 200 {
		t.Error(w.Code)
	}
	if w := post(m, route, strings.Replace(publication, "bbbb", "cccc", 1), token); w.Code != 409 || strings.Contains(w.Body.String(), "verified") {
		t.Error(w.Code)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "adapter.calls"))
	if string(raw) != "call\n" {
		t.Error("unexpected replay")
	}
}
func TestProtectedPendingAuthority(t *testing.T) {
	dir := setupDelivery(t, `read -r line
state=busy
case "$line" in *'"run_id":43'*) state=rejected;; esac
printf '%s\n' "${line%\}}"',"state":"'"$state"'"}'`)
	m, stop := startQueue(t, dir)
	defer stop()
	if w := post(m, route, publication, token); w.Code != 202 {
		t.Fatal(w.Code)
	}
	if w := post(m, route, strings.Replace(publication, "42", "43", 1), token); w.Code != 409 {
		t.Fatal(w.Code)
	}
	if w := post(m, route+"/status", publication, token); w.Code != 202 {
		t.Fatal("untrusted submission evicted busy work")
	}
	newer := strings.Replace(strings.Replace(publication, "42", "44", 1), "aaaa", "ffff", 1)
	if w := post(m, route, newer, token); w.Code != 202 {
		t.Fatal(w.Code)
	}
	if w := post(m, route+"/status", publication, token); w.Code != 409 {
		t.Error("prior busy work still scheduled")
	}
}
func TestProtectedInterruptedDispatch(t *testing.T) {
	dir := setupDelivery(t, `echo call >>"$0.calls";exit 1`)
	q, stop, err := openQueue(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, err = q.db.Exec(`INSERT INTO jobs(run,attempt,payload,state) VALUES (42,1,?,'running')`, publication)
	if err != nil {
		t.Fatal(err)
	}
	stop()
	m, done := startQueue(t, dir)
	defer done()
	for _, path := range []string{route, route + "/status"} {
		if w := post(m, path, publication, token); w.Code != 409 || !strings.Contains(w.Body.String(), "uncertain") {
			t.Fatal(w.Code, w.Body)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "adapter.calls")); !os.IsNotExist(err) {
		t.Error("replayed interrupted dispatch")
	}
}
func TestProtectedNoSuccessDuringReplacement(t *testing.T) {
	dir := setupDelivery(t, `read -r line
case "$line" in *'"run_id":43'*) touch "$0.started"; while [ ! -f "$0.finish" ]; do sleep 0.02; done;;esac
printf '%s\n' "${line%\}}"',"state":"verified","generation_sha256":"`+strings.Repeat("d", 64)+`"}'`)
	m, stop := startQueue(t, dir)
	defer stop()
	defer func() { os.WriteFile(filepath.Join(dir, "adapter.finish"), nil, 0600) }()
	if w := post(m, route, publication, token); w.Code != 200 {
		t.Fatal(w.Code)
	}
	result := make(chan int, 1)
	go func() { result <- post(m, route, strings.Replace(publication, "42", "43", 1), token).Code }()
	for i := 0; i < 200; i++ {
		if _, err := os.Stat(filepath.Join(dir, "adapter.started")); err == nil {
			break
		}
		if i == 199 {
			t.Fatal("no replacement")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if w := post(m, route+"/status", publication, token); w.Code == 200 {
		t.Error("stale verification during replacement")
	}
	if err := os.WriteFile(filepath.Join(dir, "adapter.finish"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if <-result != 200 {
		t.Fatal("new publication failed")
	}
	if w := post(m, route, publication, token); w.Code != 409 {
		t.Fatal(w.Code)
	}
}
func TestProtectedRejectedCannotReserveRun(t *testing.T) {
	dir := setupDelivery(t, `read -r line
state=busy
case "$line" in *cccc*) state=rejected;; esac
printf '%s\n' "${line%\}}"',"state":"'"$state"'"}'`)
	m, stop := startQueue(t, dir)
	defer stop()
	if w := post(m, route, strings.Replace(publication, "bbbb", "cccc", 1), token); w.Code != 409 {
		t.Error(w.Code)
	}
	if w := post(m, route, publication, token); w.Code != 202 {
		t.Error("rejected evidence reserved run")
	}
}
func TestProtectedSnapshot(t *testing.T) {
	dir := setupDelivery(t, `test "$0" != "$original" || exit 1
read -r line
printf '%s\n' "${line%\}}"',"state":"busy"}'`)
	m, stop := startQueue(t, dir)
	defer stop()
	if w := post(m, route, publication, token); w.Code != 202 {
		t.Error("must execute pinned private copy")
	}
}
func TestProtectedSignedDeferral(t *testing.T) {
	dir := setupDelivery(t, `echo '{"state":"deferred"}'`)
	m, stop := startQueue(t, dir)
	defer stop()
	if w := post(m, route, publication, token); w.Code != 202 || !strings.Contains(w.Body.String(), `"state":"busy"`) {
		t.Fatal(w.Code, w.Body)
	}
}
func TestProtectedLedgerLoss(t *testing.T) {
	dir := setupDelivery(t, `exit 1`)
	_, stop := startQueue(t, dir)
	stop()
	if err := os.Remove(filepath.Join(dir, "protected-keinemagie", "queue.db")); err != nil {
		t.Fatal(err)
	}
	if done, err := (&Handler{}).RegisterProtected(context.Background(), http.NewServeMux(), dir); err == nil {
		done()
		t.Fatal("recreated missing ledger")
	}
}
func TestProtectedStatusReadFailure(t *testing.T) {
	q, stop, err := openQueue(commissionedDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	// The first lookup can read the receipt, but a full fence scan fails.
	_, err = q.db.Exec(`ALTER TABLE jobs RENAME TO records;
 CREATE VIEW jobs AS SELECT run,attempt,payload,generation,CASE WHEN run=43 THEN json('invalid') ELSE state END AS state FROM records;
 INSERT INTO records(run,attempt,payload,state,generation) VALUES(42,1,?,'verified',?),(43,1,'{}','running','')`, publication, strings.Repeat("d", 64))
	if err != nil {
		t.Fatal(err)
	}
	var p publicationRequest
	if !exactObject([]byte(publication), &p) {
		t.Fatal("fixture")
	}
	res, code, _ := q.lookup(p, false)
	if code != 503 || res.State != "" || res.Generation != "" {
		t.Fatal(code, res)
	}
}
