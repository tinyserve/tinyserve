package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"tinyserve/internal/docker"
	"tinyserve/internal/testdocker"
)

func TestInstallHandoverThenNormalRestarts(t *testing.T) {
	fake := testdocker.Setup(t)
	root := t.TempDir()
	current := filepath.Join(root, "current")
	os.MkdirAll(current, 0700)
	os.WriteFile(filepath.Join(current, "docker-compose.yml"), []byte("old writer bundle"), 0600)
	marker := filepath.Join(root, "skip-autorecover-once")
	os.WriteFile(marker, nil, 0600)
	if err := recoverOnStartup(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	if testdocker.Calls(t, fake) != "" {
		t.Fatal("handover invoked Docker")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("marker did not persist")
	}
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok","lifecycle_exception":{"service":"keinemagie","mode":"managedCompose","policy_version":"` + docker.LifecyclePolicyVersion + `","automatic_up_excluded":true}}`))
	}))
	defer status.Close()
	if err := acknowledgeInstallHandover(context.Background(), root, status.URL); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("acknowledgement did not clear marker")
	}
	for i := 0; i < 2; i++ {
		if err := recoverOnStartup(context.Background(), root); err != nil {
			t.Fatal(err)
		}
	}
	if calls := testdocker.Calls(t, fake); strings.Count(calls, "up -d other traefik") != 2 {
		t.Fatal(calls)
	}
}

func TestInvalidHandoverMarkerFailsClosed(t *testing.T) {
	fake := testdocker.Setup(t)
	root := t.TempDir()
	marker := filepath.Join(root, "skip-autorecover-once")
	os.MkdirAll(marker, 0700)
	os.WriteFile(filepath.Join(marker, "child"), nil, 0600)
	if err := recoverOnStartup(context.Background(), root); err == nil {
		t.Fatal("invalid marker silently ignored")
	}
	if testdocker.Calls(t, fake) != "" {
		t.Fatal("invalid handover invoked Docker")
	}
}

func TestFailedStartupRetriesPreserveHandover(t *testing.T) {
	fake := testdocker.Setup(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, "Library", "Application Support", "tinyserve", "generated")
	if err := os.MkdirAll(filepath.Join(root, "current"), 0700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(root, "current", "docker-compose.yml"), []byte("old bundle"), 0600)
	marker := filepath.Join(root, "skip-autorecover-once")
	os.WriteFile(marker, nil, 0600)
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	t.Setenv("TINYSERVE_UI_ADDR", occupied.Addr().String())
	t.Setenv("TINYSERVE_WEBHOOK_ADDR", "127.0.0.1:0")
	for i := 0; i < 2; i++ {
		if err := run(); err == nil {
			t.Fatal("startup unexpectedly succeeded")
		} else if !strings.Contains(err.Error(), "address already in use") {
			t.Fatalf("did not reach the intended listener failure: %v", err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatal("failed startup consumed barrier", err)
		}
	}
	if testdocker.Calls(t, fake) != "" {
		t.Fatal("failed startup/retry invoked Docker")
	}
}

func TestUnhealthyInstallerAcknowledgementPreservesHandover(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "skip-autorecover-once")
	os.WriteFile(marker, nil, 0600)
	for _, body := range []string{`{"status":"degraded"}`, `{"status":"ok"}`, `invalid`} {
		status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) }))
		err := acknowledgeInstallHandover(context.Background(), root, status.URL)
		status.Close()
		if err == nil {
			t.Fatal("unverified acknowledgement accepted")
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatal("unhealthy acknowledgement consumed barrier")
		}
	}
}
