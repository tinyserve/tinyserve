package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Opt-in: use only a reviewed local KeineMagie checkout, never a request path.
func TestProtectedPythonLoopback(t *testing.T) {
	root := os.Getenv("KM_TEST_CHECKOUT")
	if root == "" {
		t.Skip("set KM_TEST_CHECKOUT to run cross-repository contract")
	}
	dir := commissionedDir(t)
	fixture := func(args ...string) {
		cmd := exec.Command("python3", append([]string{"-I", "-B", filepath.Join(root, "ops/tests/delivery_loopback.py"), dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	fixture()
	file := filepath.Join(dir, "launcher")
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TINYSERVE_KM_ADAPTER", file)
	t.Setenv("TINYSERVE_KM_ADAPTER_SHA256", sum(string(raw)))
	t.Setenv("TINYSERVE_KM_TOKEN_SHA256", sum(token))
	mux, stop := startQueue(t, dir)
	defer stop()
	bad := strings.Replace(publication, "ghcr.io", "ghcrXio", 1)
	if w := post(mux, route, bad, token); w.Code != 400 {
		t.Fatal(w.Code)
	}
	if w := post(mux, route+"/status", publication, "wrong"); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if w := post(mux, route+"/status", publication, token); w.Code != 404 {
		t.Fatal(w.Code)
	}
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"status":"ok"}`)) })
	mux.HandleFunc("GET /v1/history", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) })
	server := httptest.NewServer(mux)
	defer server.Close()
	fixture(server.URL, token, publication)
}
