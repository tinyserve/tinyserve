package api

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tinyserve/internal/auth"
	"tinyserve/internal/state"
	"tinyserve/internal/testdocker"
)

const admin = "test-only-maintenance-admin-not-a-ci-token"
const control = "/maintenance/keinemagie"

func body(op, id string) string {
	return `{"action":"` + op + `","window":"` + sum(id) + `","challenge":"` + sum(op+id) + `"}`
}
func guard(t *testing.T, dir string) (*Handler, *http.ServeMux, *http.ServeMux, func()) {
	t.Helper()
	h := &Handler{firstFiles: firstFiles{dir, uint32(os.Geteuid())}}
	local, hook := http.NewServeMux(), http.NewServeMux()
	h.RegisterRoutes(local, nil)
	stop, err := h.RegisterProtected(context.Background(), hook, dir)
	if err != nil {
		t.Fatal(err)
	}
	return h, local, hook, stop
}
func TestMaintenanceWindow(t *testing.T) {
	dir := setupDelivery(t, `exit 1`)
	t.Setenv("TINYSERVE_KM_MAINTENANCE_SHA256", sum(admin))
	_, local, hook, stop := guard(t, dir)
	defer stop()
	for _, x := range []struct {
		op, id, key string
		code        int
	}{
		{"acquire", "a", token, 403}, {"check", "a", admin, 409}, {"acquire", "a", admin, 200}, {"acquire", "b", admin, 409}, {"check", "b", admin, 409}, {"reconcile", "b", admin, 409}, {"check", "a", admin, 200}, {"reconcile", "a", admin, 200}, {"check", "a", admin, 409}, {"acquire", "a", admin, 409}, {"acquire", "b", admin, 200}, {"reconcile", "a", admin, 409}} {
		w := post(local, control, body(x.op, x.id), x.key)
		if w.Code != x.code {
			t.Fatalf("%v: %d", x, w.Code)
		}
		if w.Code == 200 && (!strings.Contains(w.Body.String(), sum(x.op+x.id)) || w.Header().Get("Cache-Control") != "no-store") {
			t.Fatal(w.Body)
		}
	}
	if post(hook, control, body("check", "b"), admin).Code != 404 {
		t.Fatal("public control route")
	}
}
func TestMaintenanceWeirdStats(t *testing.T) {
	dir := setupDelivery(t, `exit 1`)
	t.Setenv("TINYSERVE_KM_MAINTENANCE_SHA256", sum(admin))
	h, _, fake := lifecycleHandler(t)
	ctx := context.Background()
	st, err := h.Store.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	webKey, err := auth.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	hash, err := auth.HashToken(webKey)
	if err != nil {
		t.Fatal(err)
	}
	st.Tokens = []state.APIToken{{ID: "stats", Hash: hash}}
	st.Services[1].Name = "WeirdStats"
	alias := st.Services[1]
	alias.Name = "alias_"
	st.Services = append(st.Services, alias)
	if err = h.Store.Save(ctx, st); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"config": `{"name":"tinyserve","services":{"keinemagie":{"volumes":[{"type":"volume","source":"data"}]},"alias":{"volumes":[{"type":"volume","source":"copy"}]},"dep":{"depends_on":{"alias":{}}},"weirdstats":{"image":"stats"}},"volumes":{"data":{"name":"shared"},"copy":{"name":"shared"}}}`,
		"ps":     `[{"Service":"weirdstats","State":"running"}]`,
	} {
		if err = os.WriteFile(filepath.Join(fake, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	local := http.NewServeMux()
	h.RegisterRoutes(local, nil)
	stop, err := h.RegisterProtected(ctx, http.NewServeMux(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if post(local, control, body("acquire", "a"), admin).Code != 200 {
		t.Fatal("acquire")
	}
	local.HandleFunc("/webhook/deploy/", h.HandleWebhookDeploy)
	if w := post(local, "/webhook/deploy/weirdstats", "", webKey); w.Code != 200 {
		t.Fatalf("webhook: %d %s", w.Code, w.Body)
	}
	for _, msg := range []string{`{"service":"WeirdStats"}`, `{}`} {
		if w := post(local, "/deploy", msg, token); w.Code != 200 {
			t.Fatalf("%s: %d %s", msg, w.Code, w.Body)
		}
	}
	for _, name := range []string{"keinemagie", "alias", "dep", "KeineMagie_"} {
		if w := post(local, "/deploy", `{"services":["weirdstats","`+name+`"]}`, token); w.Code != 423 {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if dirs, err := filepath.Glob(filepath.Join(h.GeneratedRoot, ".staging-*")); err != nil || len(dirs) > 0 {
		t.Errorf("denied deployment left staging files: %v %v", dirs, err)
	}
	calls := testdocker.Calls(t, fake)
	if strings.Count(calls, " up -d ") != 3 || strings.Count(calls, " up -d weirdstats\n") != 3 || strings.Count(calls, " pull ") != 3 {
		t.Fatal(calls)
	}
	st, err = h.Store.Load(ctx)
	if err != nil || st.Services[0].LastDeploy != nil || st.Services[1].LastDeploy == nil || st.Services[2].LastDeploy != nil {
		t.Fatal("incorrect deploy metadata", err)
	}
}
func TestMaintenanceRegistry(t *testing.T) {
	dir := setupDelivery(t, `exit 1`)
	t.Setenv("TINYSERVE_KM_MAINTENANCE_SHA256", sum(admin))
	h, _, fake := lifecycleHandler(t)
	local := http.NewServeMux()
	h.RegisterRoutes(local, nil)
	stop, err := h.RegisterProtected(context.Background(), http.NewServeMux(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if post(local, control, body("acquire", "a"), admin).Code != 200 {
		t.Fatal("acquire")
	}
	if w := post(local, "/services", `{"name":"other","image":"test\ninvalid","internal_port":80}`, token); w.Code != 400 || testdocker.Calls(t, fake) != "" {
		t.Error("unvalidated add reached Compose", w.Code)
	}
	for _, path := range []string{"/tokens", "/remote/enable", "/remote/auth", "/init"} {
		if w := post(local, path, "bad", token); w.Code != 400 {
			t.Errorf("%s: %d", path, w.Code)
		}
	}
	for _, tc := range []struct {
		method, path, msg string
		want              int
	}{
		{"POST", "/services", `{"name":"copy","image":"test","internal_port":80,"volumes":["/data/keinemagie:/data"]}`, 423},
		{"PUT", "/services/other", `{"name":"other","image":"test","internal_port":80,"volumes":["/data/shared:/data"]}`, 423},
		{"PUT", "/services/other", `{"name":"other","image":"test","internal_port":80}`, 200},
		{"DELETE", "/services/other", "", 200},
	} {
		cfg := `{"name":"tinyserve","services":{"keinemagie":{"volumes":[{"type":"bind","source":"/data/shared"}]},"other":{},"copy":{"volumes":[{"type":"bind","source":"/data/keinemagie"}]}}}`
		if strings.Contains(tc.msg, "shared") {
			cfg = strings.Replace(cfg, `"other":{}`, `"other":{"volumes":[{"type":"bind","source":"/data/shared"}]}`, 1)
		}
		if err := os.WriteFile(filepath.Join(fake, "config"), []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		local.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.msg)))
		if w.Code != tc.want {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body)
		}
	}
}
func TestMaintenanceMutationFence(t *testing.T) {
	dir := setupDelivery(t, `echo called >>"$0.calls"; echo '{"state":"deferred"}'`)
	t.Setenv("TINYSERVE_KM_MAINTENANCE_SHA256", sum(admin))
	h, local, hook, stop := guard(t, dir)
	defer stop()
	if post(local, control, body("acquire", "a"), admin).Code != 200 {
		t.Fatal("acquire")
	}
	if code := post(hook, route, publication, token).Code; code != 423 {
		t.Fatal("submit", code)
	}
	if post(hook, route+"/status", publication, token).Code != 404 {
		t.Fatal("inserted")
	}
	for _, path := range []string{"/services/keinemagie/purge-cache", "/rollback"} {
		if code := post(local, path, "bad", token).Code; code != 423 {
			t.Fatal(path, code)
		}
	}
	for _, pair := range [][2]string{{"DELETE", "/services/keinemagie"}, {"PUT", "/services/keinemagie"}} {
		method, path := pair[0], pair[1]
		w := httptest.NewRecorder()
		local.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		if w.Code != 423 {
			t.Fatal(path, w.Code)
		}
	}
	for path, f := range map[string]http.HandlerFunc{"/webhook/deploy/keinemagie": h.HandleWebhookDeploy, "/services/keinemagie/purge-cache": h.HandleServiceActions} {
		w := httptest.NewRecorder()
		f(w, httptest.NewRequest("POST", path, nil))
		if w.Code != 423 {
			t.Fatal(w.Code)
		}
	}
	if post(local, control, body("reconcile", "a"), admin).Code != 200 || post(hook, route, publication, token).Code != 202 {
		t.Fatal("did not resume")
	}
	if post(local, "/deploy", `{"service":"keinemagie"}`, token).Code != 403 {
		t.Fatal("managed policy weakened")
	}
}
func TestMaintenanceCrash(t *testing.T) {
	// A separate process commits a window over previously deferred work.
	if dir := os.Getenv("TS_TEST_WINDOW_DIR"); dir != "" {
		_, local, hook, stop := guard(t, dir)
		defer stop()
		if post(hook, route, publication, token).Code != 202 || post(local, control, body("acquire", "a"), admin).Code != 200 {
			t.Fatal("setup")
		}
		fmt.Println("held")
		time.Sleep(time.Minute)
		return
	}
	dir := setupDelivery(t, `echo called >>"$0.calls";echo '{"state":"deferred"}'`)
	t.Setenv("TINYSERVE_KM_MAINTENANCE_SHA256", sum(admin))
	killHolder(t, "TestMaintenanceCrash", "TS_TEST_WINDOW_DIR="+dir)
	// No worker: explicitly exercise the eligible step after startup recovery.
	path := os.Getenv("TINYSERVE_KM_ADAPTER")
	pin := os.Getenv("TINYSERVE_KM_ADAPTER_SHA256")
	for _, k := range []string{"TINYSERVE_KM_ADAPTER", "TINYSERVE_KM_ADAPTER_SHA256", "TINYSERVE_KM_TOKEN_SHA256", "TINYSERVE_KM_MAINTENANCE_SHA256"} {
		t.Setenv(k, "")
	}
	h, local, _, stop := guard(t, dir)
	defer stop()
	if post(local, "/deploy", `{"service":"keinemagie"}`, token).Code != 423 {
		t.Fatal("disabled config bypassed maintenance")
	}
	if more, err := h.queue.step(context.Background(), h, adapter{path, pin, sum(token)}); more || err != nil {
		t.Fatal("resumed during maintenance", more, err)
	}
	stop()
	t.Setenv("TINYSERVE_KM_MAINTENANCE_SHA256", sum(admin))
	h, local, _, done := guard(t, dir)
	defer done()
	if post(local, control, body("check", "a"), admin).Code != 200 {
		t.Fatal("lost window")
	}
	if data, err := os.ReadFile(path + ".calls"); err != nil || string(data) != "called\n" {
		t.Fatal("replay", string(data), err)
	}
	if post(local, control, body("reconcile", "wrong"), admin).Code != 409 || post(local, control, body("reconcile", "a"), admin).Code != 200 {
		t.Fatal("restart reconciliation")
	}
	if more, err := h.queue.step(context.Background(), h, adapter{path, pin, sum(token)}); !more || err != nil {
		t.Fatal("deferred job did not resume", more, err)
	}
	if data, err := os.ReadFile(path + ".calls"); err != nil || string(data) != "called\ncalled\n" {
		t.Fatal("expected one retry", string(data), err)
	}
}
func TestPlainBrewStartup(t *testing.T) {
	for _, key := range []string{"ADAPTER", "ADAPTER_SHA256", "TOKEN_SHA256", "MAINTENANCE_SHA256", "FIRST_AUTHORITY"} {
		t.Setenv("TINYSERVE_KM_"+key, "")
	}
	dir := t.TempDir()
	h := &Handler{firstFiles: firstFiles{dir: filepath.Join(dir, "protected-install")}}
	called := 0
	start := func() error {
		stop, err := h.StartProtected(context.Background(), http.NewServeMux(), dir, func(held bool) error { called++; return nil })
		if err == nil {
			stop()
		}
		return err
	}
	if err := start(); err != nil || called != 1 || h.queue != nil {
		t.Fatal("ordinary install must start without provisioning a queue", err)
	}
	for _, name := range []string{"protected-keinemagie", "protected-keinemagie.identity", "protected-install"} {
		path := filepath.Join(dir, name)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		if start() == nil || called != 1 {
			t.Fatal("incomplete installation accepted", name)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("TINYSERVE_KM_FIRST_AUTHORITY", "1")
	if start() == nil || called != 1 {
		t.Fatal("missing queue accepted")
	}
}
func TestMaintenanceLedgerLoss(t *testing.T) {
	dir := setupDelivery(t, `exit 1`)
	t.Setenv("TINYSERVE_KM_MAINTENANCE_SHA256", sum(admin))
	_, local, hook, stop := guard(t, dir)
	defer stop()
	if post(local, control, body("acquire", "a"), admin).Code != 200 {
		t.Fatal("acquire")
	}
	if err := os.Rename(filepath.Join(dir, "protected-keinemagie"), filepath.Join(dir, "lost")); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"check", "reconcile"} {
		if code := post(local, control, body(op, "a"), admin).Code; code != 503 {
			t.Fatalf("detached ledger: %s %d", op, code)
		}
	}
	if post(hook, route, publication, token).Code != 503 || post(local, "/deploy", "bad", token).Code != 503 {
		t.Fatal("detached ledger not fenced")
	}
	stop()
	if _, cleanup, err := openQueue(dir); err == nil {
		cleanup()
		t.Fatal("lost ledger recreated on restart")
	}
}
func TestMaintenanceJoinsDispatch(t *testing.T) {
	dir := setupDelivery(t, `touch "$0.started"
 while [ ! -f "$0.finish" ]; do sleep 0.02; done
 echo '{"state":"deferred"}'`)
	t.Setenv("TINYSERVE_KM_MAINTENANCE_SHA256", sum(admin))
	_, local, hook, stop := guard(t, dir)
	defer stop()
	finish := filepath.Join(dir, "adapter.finish")
	defer func() { os.WriteFile(finish, nil, 0600) }()
	result := make(chan int, 1)
	go func() { result <- post(hook, route, publication, token).Code }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "adapter.started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("adapter did not run")
		}
		time.Sleep(10 * time.Millisecond)
	}
	acquired := make(chan int, 1)
	go func() { acquired <- post(local, control, body("acquire", "a"), admin).Code }()
	select {
	case code := <-acquired:
		t.Fatal("acquired before adapter exit", code)
	case <-time.After(100 * time.Millisecond):
	}
	if err := os.WriteFile(finish, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if <-acquired != 200 {
		t.Fatal("acquisition failed")
	}
	// Previously admitted work must not be reported as denied.
	if code := <-result; code != 202 {
		t.Fatal(code)
	}
	if post(hook, route+"/status", publication, token).Code != 202 {
		t.Fatal("lost deferred job")
	}
}
func TestMaintenanceUncertain(t *testing.T) {
	dir := setupDelivery(t, `exit 1`)
	t.Setenv("TINYSERVE_KM_MAINTENANCE_SHA256", sum(admin))
	_, local, hook, stop := guard(t, dir)
	defer stop()
	if post(hook, route, publication, token).Code != 409 {
		t.Fatal("expected uncertainty")
	}
	for _, op := range []string{"acquire", "check", "reconcile"} {
		if post(local, control, body(op, "a"), admin).Code != 409 {
			t.Fatal(op)
		}
	}
	if !strings.Contains(post(hook, route+"/status", publication, token).Body.String(), "uncertain") {
		t.Fatal("cleared uncertain work")
	}
}
func TestMaintenanceMalformed(t *testing.T) {
	dir := setupDelivery(t, `exit 1`)
	t.Setenv("TINYSERVE_KM_MAINTENANCE_SHA256", sum(token))
	if stop, err := (&Handler{}).RegisterProtected(context.Background(), http.NewServeMux(), dir); err == nil {
		stop()
		t.Fatal("shared credential accepted")
	}
	t.Setenv("TINYSERVE_KM_MAINTENANCE_SHA256", sum(admin))
	_, local, _, stop := guard(t, dir)
	defer stop()
	valid := body("acquire", "a")
	for _, msg := range []string{valid + "{}", `{"action":"check",` + valid[1:], `{"ttl":5,` + valid[1:], strings.Replace(valid, sum("a"), "broken", 1), body("release", "a")} {
		if code := post(local, control, msg, admin).Code; code != 400 {
			t.Fatal(code)
		}
	}
	if post(local, control, valid, admin).Code != 200 {
		t.Fatal("unexpected hold")
	}
}
func TestMaintenanceControllerDeath(t *testing.T) {
	if addr := os.Getenv("TS_TEST_CONTROLLER"); addr != "" {
		req, err := http.NewRequest("POST", addr+control, strings.NewReader(body("acquire", "a")))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+admin)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatal(resp.StatusCode)
		}
		fmt.Println("held")
		time.Sleep(time.Minute)
		return
	}
	dir := setupDelivery(t, `exit 1`)
	t.Setenv("TINYSERVE_KM_MAINTENANCE_SHA256", sum(admin))
	_, local, hook, stop := guard(t, dir)
	defer stop()
	server := httptest.NewServer(local)
	defer server.Close()
	killHolder(t, "TestMaintenanceControllerDeath", "TS_TEST_CONTROLLER="+server.URL)
	if post(hook, route, publication, token).Code != 423 {
		t.Fatal("controller death released queue")
	}
	w := post(local, control, body("check", "a"), admin)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"state": "held"`) {
		t.Fatal(w.Code, w.Body)
	}
	if err := os.Remove(filepath.Join(dir, "protected-keinemagie.identity")); err != nil {
		t.Fatal(err)
	}
	if post(local, control, body("check", "a"), admin).Code != 503 {
		t.Fatal("lost anchor")
	}
}
func killHolder(t *testing.T, name, setting string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+name+"$")
	cmd.Env = append(os.Environ(), setting)
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	kill := cmd.Process.Kill()
	wait := cmd.Wait()
	if line != "held\n" || err != nil || kill != nil || wait == nil {
		t.Fatal(line, err, kill, wait)
	}
}
