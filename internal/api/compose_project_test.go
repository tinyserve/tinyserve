package api

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tinyserve/internal/auth"
	"tinyserve/internal/state"
	"tinyserve/internal/testdocker"
)

const projectFile = `name: independent
services:
  backend:
    image: example/app:stable
    stop_grace_period: 1h
`

func projectFixture(t *testing.T, name string) (*Handler, string, string, string) {
	t.Helper()
	h, root, fake := lifecycleHandler(t)
	dir := filepath.Join(root, "compose-projects", name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(projectFile), 0600); err != nil {
		t.Fatal(err)
	}
	model := `{"name":"independent","services":{"backend":{"image":"example/app:stable","stop_grace_period":"1h0m0s"}}}`
	if err := os.WriteFile(filepath.Join(dir, "fake-config.json"), []byte(model), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_PROJECT_DIR", dir)
	token, err := auth.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	hash, err := auth.HashToken(token)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := h.Store.Load(t.Context())
	st.Tokens = []state.APIToken{{ID: "test", Hash: hash, Services: []string{name}}}
	if err := h.Store.Save(t.Context(), st); err != nil {
		t.Fatal(err)
	}
	return h, dir, fake, token
}

func projectRequest(h *Handler, name, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/webhook/deploy/"+name, strings.NewReader(`{"project":"tinyserve","image":"wrong"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	h.HandleWebhookDeploy(w, req)
	return w
}

func TestComposeProjectWebhook(t *testing.T) {
	for _, name := range []string{"keinemagie", "other"} {
		t.Run(name, func(t *testing.T) {
			h, dir, fake, token := projectFixture(t, name)
			t.Setenv("COMPOSE_REMOVE_ORPHANS", "1")
			t.Setenv("COMPOSE_FILE", "wrong")
			w := projectRequest(h, name, token)
			if w.Code != 200 {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
			prefix := "compose --env-file /dev/null -f " + filepath.Join(dir, "compose.yaml") + " --project-name independent "
			want := prefix + "config --format json\n" + prefix + "pull backend\n" + prefix + "up -d --no-deps --wait --timeout 3600 backend\n"
			if calls := strings.TrimPrefix(testdocker.Calls(t, fake), "compose version\n"); calls != want {
				t.Fatalf("unexpected commands: %s", calls)
			}
			st, _ := h.Store.Load(t.Context())
			for _, s := range st.Services {
				if (s.LastDeploy != nil) != (s.Name == name) {
					t.Fatal("wrong deployment metadata")
				}
			}
		})
	}
}

func TestComposeProjectDisconnect(t *testing.T) {
	h, _, fake, token := projectFixture(t, "other")
	t.Setenv("FAKE_WAIT_UP", "1")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequest("POST", "/webhook/deploy/other", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); h.HandleWebhookDeploy(w, req) }()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(testdocker.Calls(t, fake), " up -d ") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if _, err := os.Stat(filepath.Join(fake, "completed")); err != nil || w.Code != 200 {
		t.Fatalf("deployment interrupted: %v, %d", err, w.Code)
	}
	st, err := h.Store.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range st.Services {
		if s.Name == "other" && s.LastDeploy == nil {
			t.Fatal("missing deployment timestamp")
		}
	}
}

func TestComposeProjectAdmission(t *testing.T) {
	h, _, fake, token := projectFixture(t, "keinemagie")
	st, _ := h.Store.Load(t.Context())
	for _, scope := range [][]string{nil, {"other"}, {"keinemagie", "other"}} {
		st.Tokens[0].Services = scope
		if err := h.Store.Save(t.Context(), st); err != nil {
			t.Fatal(err)
		}
		if w := projectRequest(h, "keinemagie", token); w.Code != 403 {
			t.Fatalf("scope %v: %d", scope, w.Code)
		}
	}
	st.Tokens[0].Services = []string{"keinemagie"}
	st.Services[0].Enabled = false
	if err := h.Store.Save(t.Context(), st); err != nil {
		t.Fatal(err)
	}
	if w := projectRequest(h, "keinemagie", token); w.Code != 400 {
		t.Fatal(w.Code)
	}
	st.Services = st.Services[1:]
	if err := h.Store.Save(t.Context(), st); err != nil {
		t.Fatal(err)
	}
	if w := projectRequest(h, "keinemagie", token); w.Code != 404 {
		t.Fatal(w.Code)
	}
	if w := projectRequest(h, "keinemagie", "invalid"); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := projectRequest(h, "..%252Fother", token); w.Code != 400 {
		t.Fatal(w.Code)
	}
	if calls := testdocker.Calls(t, fake); calls != "" {
		t.Fatal(calls)
	}
}

func TestComposeProjectOnlyLocalWebhook(t *testing.T) {
	h, dir, fake, token := projectFixture(t, "keinemagie")
	w := httptest.NewRecorder()
	h.handleDeploy(w, httptest.NewRequest("POST", "/deploy", strings.NewReader(`{"service":"keinemagie"}`)))
	if w.Code != 403 {
		t.Fatal(w.Code)
	}
	file := filepath.Join(dir, "compose.yaml")
	if err := os.Rename(file, file+".off"); err != nil {
		t.Fatal(err)
	}
	if w := projectRequest(h, "keinemagie", token); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if err := os.Symlink(file+".off", file); err != nil {
		t.Fatal(err)
	}
	if w := projectRequest(h, "keinemagie", token); w.Code != 500 {
		t.Fatal(w.Code)
	}
	if calls := testdocker.Calls(t, fake); calls != "" {
		t.Fatal(calls)
	}
}

func TestComposeProjectFailure(t *testing.T) {
	for _, phase := range []string{"pull", "up"} {
		t.Run(phase, func(t *testing.T) {
			h, _, fake, token := projectFixture(t, "other")
			t.Setenv("FAKE_PROJECT_FAIL", phase)
			w := projectRequest(h, "other", token)
			if w.Code != 500 || w.Body.String() != "deploy failed: compose "+phase+" failed\n" {
				t.Fatal(w.Code, w.Body.String())
			}
			calls := testdocker.Calls(t, fake)
			if strings.Count(calls, " pull ") != 1 || strings.Count(calls, " up ") != map[string]int{"pull": 0, "up": 1}[phase] || strings.Contains(calls, "tinyserve pull") {
				t.Fatal(calls)
			}
			st, _ := h.Store.Load(t.Context())
			if st.Services[1].LastDeploy != nil {
				t.Fatal("recorded failed deployment")
			}
		})
	}
}

func TestComposeProjectInvalidSource(t *testing.T) {
	h, dir, fake, token := projectFixture(t, "other")
	for _, data := range []string{
		strings.Replace(projectFile, "independent", "tinyserve", 1),
		strings.TrimPrefix(projectFile, "name: independent\n"),
		projectFile + "  sibling: {image: sibling}\n",
		strings.Replace(projectFile, "backend:", "wrong:", 1),
		projectFile + "include: [../repo.yaml]\n",
		projectFile + "    build: ../repo\n",
		projectFile + "    extends: {file: ../repo.yaml, service: backend}\n",
		projectFile + "---\nservices: {}\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if w := projectRequest(h, "other", token); w.Code != 500 {
			t.Errorf("accepted %s", data)
		}
	}
	if err := os.Rename(dir, dir+"-repo"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir+"-repo", dir); err != nil {
		t.Fatal(err)
	}
	if w := projectRequest(h, "other", token); w.Code != 500 {
		t.Fatal("symlink accepted")
	}
	if calls := testdocker.Calls(t, fake); calls != "" {
		t.Fatal(calls)
	}
}

func TestComposeProjectInvalidModel(t *testing.T) {
	h, dir, fake, token := projectFixture(t, "other")
	for _, backend := range []string{`"stop_grace_period":"10s"`, `"stop_grace_period":"1h","volumes":[{"type":"bind","source":"/nonexistent/not-mounted"}]`} {
		model := `{"name":"independent","services":{"backend":{"image":"example/app:stable",` + backend + `}}}`
		if err := os.WriteFile(filepath.Join(dir, "fake-config.json"), []byte(model), 0600); err != nil {
			t.Fatal(err)
		}
		if w := projectRequest(h, "other", token); w.Code != 500 {
			t.Errorf("accepted %s", backend)
		}
	}
	if calls := testdocker.Calls(t, fake); strings.Contains(calls, " pull ") || strings.Contains(calls, " up ") {
		t.Fatal(calls)
	}
}
