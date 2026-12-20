package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"tinyserve/internal/api"
	"tinyserve/internal/testdocker"
)

func TestStandaloneArguments(t *testing.T) {
	if firstStartup([]string{"tinyserved", "enroll-standalone-keinemagie", "--reset"}) == nil {
		t.Fatal("unexpected enrollment arguments fell through to daemon")
	}
}
func TestStandaloneAdoption(t *testing.T) {
	fake := testdocker.Setup(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gen := filepath.Join(dir, "generated")
	if err = os.MkdirAll(filepath.Join(gen, "current"), 0700); err != nil {
		t.Fatal(err)
	}
	put := func(path, s string) {
		if err := os.WriteFile(path, []byte(s), 0700); err != nil {
			t.Fatal(err)
		}
	}
	state := filepath.Join(dir, "state.db")
	put(state, "unrelated fixture")
	put(filepath.Join(gen, "current/docker-compose.yml"), "unrelated")
	runner := filepath.Join(dir, "adapter")
	put(runner, "#!/bin/sh\nexit 1\n")
	config := fmt.Sprintf(`{"container":"km-standalone-backend-1","source_sha":"%s","image":"ghcr.io/ptmt/diktat-server@sha256:%s","adapter":%q,"adapter_sha256":"%x","token_sha256":"%s"}`, strings.Repeat("a", 40), strings.Repeat("b", 64), runner, sha256.Sum256([]byte("#!/bin/sh\nexit 1\n")), strings.Repeat("c", 64))
	if enrollStandalone(dir, strings.NewReader(config)) == nil {
		t.Fatal("adoption without barrier")
	}
	put(filepath.Join(gen, "skip-autorecover-once"), "")
	if err := enrollStandalone(dir, strings.NewReader(config)); err != nil {
		t.Fatal(err)
	}
	if err := standaloneStartup(dir); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(gen, "skip-autorecover-once")
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if standaloneStartup(dir) == nil {
		t.Fatal("lost barrier treated as acknowledgment")
	}
	put(marker, "")
	if err := recordStandaloneAck(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := standaloneStartup(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(state, state+".unavailable"); err != nil {
		t.Fatal(err)
	}
	if standaloneStartup(dir) == nil {
		t.Fatal("missing registry accepted")
	}
	if err := os.Rename(state+".unavailable", state); err != nil {
		t.Fatal(err)
	}
	put(marker, "")
	stop, err := (&api.Handler{}).StartProtected(context.Background(), http.NewServeMux(), dir, func(held bool) error {
		if !held {
			t.Fatal("would save registry")
		}
		return recoverOnStartup(context.Background(), gen)
	})
	if err != nil {
		t.Fatal(err)
	}
	stop()
	if data, err := os.ReadFile(state); err != nil || string(data) != "unrelated fixture" || testdocker.Calls(t, fake) != "" {
		t.Fatal("adoption touched unrelated state or docker")
	}
}
