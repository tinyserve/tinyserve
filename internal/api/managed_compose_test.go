package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tinyserve/internal/auth"
	"tinyserve/internal/docker"
	"tinyserve/internal/state"
	"tinyserve/internal/testdocker"
)

func lifecycleHandler(t *testing.T) (*Handler, string, string) {
	t.Helper()
	fake := testdocker.Setup(t)
	h, dir := newTestHandler(t)
	t.Cleanup(func() { os.RemoveAll(dir) })
	os.WriteFile(h.StatePath, []byte(`{}`), 0600)
	st := state.NewState()
	st.Services = []state.Service{{Name: "keinemagie", Image: "old-writer", InternalPort: 80, Enabled: true}, {Name: "other", Image: "other", InternalPort: 80, Enabled: true}}
	if err := h.Store.Save(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	return h, dir, fake
}

func TestManagedComposeActualHandlersDeny(t *testing.T) {
	h, _, fake := lifecycleHandler(t)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, NewBrowserAuthMiddleware(h.Store))
	mux.HandleFunc("/webhook/deploy/", h.HandleWebhookDeploy)
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/deploy", `{"service":"keinemagie"}`},
		{"POST", "/deploy", `{"services":["other","KeineMagie"]}`},
		{"POST", "/deploy", `{"service":"keinemagie","services":["other"]}`},
		{"POST", "/webhook/deploy/keinemagie", ``},
		{"PUT", "/services/keinemagie", `{"name":"renamed","image":"old-writer","internal_port":80}`},
		{"PUT", "/services/other", `{"name":"keinemagie","image":"old-writer","internal_port":80}`},
		{"DELETE", "/services/keinemagie", ``},
		{"POST", "/services", `{"name":"keinemagie","image":"old-writer"}`},
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
	st, _ := h.Store.Load(context.Background())
	if st.Services[0].Name != "keinemagie" || st.Services[0].LastDeploy != nil {
		t.Fatal("denied request mutated service")
	}
	if _, _, err := h.applyConfig(context.Background(), st, []string{"keinemagie"}, time.Second); err == nil {
		t.Fatal("apply allowed")
	}
	if testdocker.Calls(t, fake) != "" {
		t.Fatal("denied handler invoked Docker")
	}
	if _, err := os.Stat(h.currentDir()); !os.IsNotExist(err) {
		t.Fatal("denied handler generated config")
	}
}

func TestManagedComposeGlobalDeployAndConcurrentHandlers(t *testing.T) {
	h, _, fake := lifecycleHandler(t)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			h.handleDeploy(w, httptest.NewRequest("POST", "/deploy", strings.NewReader(`{"service":"keinemagie"}`)))
			if w.Code != 403 {
				t.Errorf("denial: %d", w.Code)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		w := httptest.NewRecorder()
		h.handleDeploy(w, httptest.NewRequest("POST", "/deploy", strings.NewReader(`{}`)))
		if w.Code != 200 {
			t.Errorf("global: %d %s", w.Code, w.Body.String())
		}
	}()
	wg.Wait()
	st, _ := h.Store.Load(context.Background())
	if st.Services[0].LastDeploy != nil || st.Services[1].LastDeploy == nil {
		t.Fatal("incorrect deployment metadata")
	}
	if calls := testdocker.Calls(t, fake); !strings.Contains(calls, "up -d other traefik") {
		t.Fatal(calls)
	}
}

func TestManagedComposeAuthenticatedWebhookOther(t *testing.T) {
	h, _, fake := lifecycleHandler(t)
	token, err := auth.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	hash, err := auth.HashToken(token)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := h.Store.Load(context.Background())
	st.Tokens = []state.APIToken{{ID: "test", Hash: hash}}
	h.Store.Save(context.Background(), st)
	req := httptest.NewRequest("POST", "/webhook/deploy/other", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.HandleWebhookDeploy(w, req)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(testdocker.Calls(t, fake), "up -d other") {
		t.Fatal("webhook did not execute runner")
	}
}

func TestManagedComposeRollbackOldBundle(t *testing.T) {
	h, _, fake := lifecycleHandler(t)
	backup := filepath.Join(h.BackupsDir, "backup-20000101-000000")
	os.MkdirAll(backup, 0700)
	os.WriteFile(filepath.Join(backup, "docker-compose.yml"), []byte("old protected writer"), 0600)
	os.WriteFile(filepath.Join(backup, "fake-config.json"), []byte(`{"name":"tinyserve","services":{"keinemagie":{"image":"old-writer"},"other":{"image":"other"}}}`), 0600)
	w := httptest.NewRecorder()
	h.handleRollback(w, httptest.NewRequest("POST", "/rollback", nil))
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(testdocker.Calls(t, fake), "up -d other") {
		t.Fatal("rollback did not execute safe targets")
	}
}

func TestManagedComposeStatusReadback(t *testing.T) {
	h, _, fake := lifecycleHandler(t)
	w := httptest.NewRecorder()
	h.HandleStatus(w, httptest.NewRequest("GET", "/status", nil))
	var result struct {
		Version            string
		LifecycleException struct {
			PolicyVersion string `json:"policy_version"`
			Service       string
		} `json:"lifecycle_exception"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Version == "" || result.LifecycleException.PolicyVersion != docker.LifecyclePolicyVersion || result.LifecycleException.Service != "keinemagie" {
		t.Fatal(w.Body.String())
	}
	if testdocker.Calls(t, fake) != "" {
		t.Fatal("status mutated Docker")
	}
	w = httptest.NewRecorder()
	h.HandleStatus(w, httptest.NewRequest("POST", "/status", nil))
	if w.Code != 405 {
		t.Fatal(w.Code)
	}
}

func TestManagedComposeAutomaticRollbackUsesGuard(t *testing.T) {
	h, _, fake := lifecycleHandler(t)
	ts := "20000101-000000"
	backup := filepath.Join(h.BackupsDir, "backup-"+ts)
	os.MkdirAll(backup, 0700)
	os.WriteFile(filepath.Join(backup, "docker-compose.yml"), []byte("old writer config"), 0600)
	if err := h.rollbackFromBackup(context.Background(), ts); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(testdocker.Calls(t, fake), "up -d other traefik") {
		t.Fatal("automatic rollback bypassed runner")
	}
}

func TestManagedComposeInvalidDeployDoesNotBecomeGlobal(t *testing.T) {
	h, _, fake := lifecycleHandler(t)
	for _, body := range []string{`{"services":[""]}`, `{"services":["--force-recreate"]}`, `{"service":"keinemagie"`, `not JSON`, `{} {"service":"keinemagie"}`, `{"servcie":"other"}`} {
		w := httptest.NewRecorder()
		h.handleDeploy(w, httptest.NewRequest("POST", "/deploy", strings.NewReader(body)))
		if w.Code != 400 {
			t.Fatalf("expected bad request for %q, got %d", body, w.Code)
		}
	}
	if testdocker.Calls(t, fake) != "" {
		t.Fatal("invalid input executed Docker")
	}
}

func TestManagedComposeRemoteRoutesDoNotStartApps(t *testing.T) {
	h, _, fake := lifecycleHandler(t)
	for _, tc := range []struct {
		path, body string
		handler    http.HandlerFunc
	}{
		{"/remote/enable", `{"ui_hostname":"ui.example.com"}`, h.handleRemoteEnable},
		{"/remote/disable", `{}`, h.handleRemoteDisable},
		{"/remote/auth", `{"type":"none"}`, h.handleRemoteAuth},
	} {
		w := httptest.NewRecorder()
		tc.handler(w, httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body)))
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", tc.path, w.Code, w.Body.String())
		}
	}
	if testdocker.Calls(t, fake) != "" {
		t.Fatal("remote settings invoked Docker")
	}
}

func TestAbsentExternalWriter(t *testing.T) {
	for _, mode := range []string{"deploy", "manual", "automatic"} {
		t.Run(mode, func(t *testing.T) {
			h, dir, fake := lifecycleHandler(t)
			st, _ := h.Store.Load(t.Context())
			st.Services[0].Enabled = false
			st.Services[0].Volumes = []string{filepath.Join(dir, "neutral") + ":/data", "shared:/db"}
			if err := h.Store.Save(t.Context(), st); err != nil {
				t.Fatal(err)
			}
			config := `{"name":"tinyserve","services":{"other":{},"alias":{"volumes":[{"type":"bind","source":"` + dir + `/neutral/sub"}]},"configwriter":{"volumes":[{"type":"bind","source":"` + dir + `/compose-projects/other"}]},"db":{"volumes":[{"type":"volume","source":"shared"}]}}}`
			os.WriteFile(filepath.Join(fake, "config"), []byte(config), 0600)
			ts := "20260101-000000"
			backup := filepath.Join(h.BackupsDir, "backup-"+ts)
			os.MkdirAll(backup, 0700)
			os.WriteFile(filepath.Join(backup, "docker-compose.yml"), []byte("legacy"), 0600)
			os.WriteFile(filepath.Join(h.BackupsDir, "state-"+ts+".json"), []byte("stale"), 0600)
			w := httptest.NewRecorder()
			switch mode {
			case "manual":
				h.handleRollback(w, httptest.NewRequest("POST", "/rollback", nil))
			case "automatic":
				if err := h.rollbackFromBackup(t.Context(), ts); err != nil {
					t.Fatal(err)
				}
			case "deploy":
				h.handleDeploy(w, httptest.NewRequest("POST", "/deploy", strings.NewReader("{}")))
			}
			calls := testdocker.Calls(t, fake)
			if w.Code != 200 || !strings.Contains(calls, "up -d other\n") || strings.Contains(calls, "pull alias") {
				t.Fatal(w.Body.String(), calls)
			}
			if b, _ := os.ReadFile(h.StatePath); string(b) != "{}" {
				t.Fatal("registry overwritten")
			}
		})
	}
}

func TestPartialUpKeepsData(t *testing.T) {
	h, _, _ := lifecycleHandler(t)
	t.Setenv("FAKE_PARTIAL_UP", "1")
	st, _ := h.Store.Load(t.Context())
	if _, _, err := h.applyConfig(t.Context(), st, []string{"other"}, time.Second); err == nil {
		t.Fatal("expected up failure")
	}
	files, _ := filepath.Glob(filepath.Join(h.GeneratedRoot, ".staging-*", "written"))
	if len(files) != 1 {
		t.Fatal("deleted data from partial up")
	}
}

func TestExternalRegistryIdentity(t *testing.T) {
	h, _, fake := lifecycleHandler(t)
	st, _ := h.Store.Load(t.Context())
	st.Services[0].ID = "external-id"
	st.Services[0].Hostnames = []string{"external.example.org"}
	if err := h.Store.Save(t.Context(), st); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/services", `{"id":"external-id","name":"alias","image":"writer","internal_port":80}`},
		{"PUT", "/services/other", `{"name":"other","image":"other","internal_port":80,"hostnames":["EXTERNAL.example.org"]}`},
	} {
		mux := http.NewServeMux()
		h.RegisterRoutes(mux, NewBrowserAuthMiddleware(h.Store))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		if w.Code != http.StatusConflict {
			t.Errorf("%s returned %d", tc.path, w.Code)
		}
	}
	if testdocker.Calls(t, fake) != "" {
		t.Fatal("registry conflict reached Docker")
	}
}
