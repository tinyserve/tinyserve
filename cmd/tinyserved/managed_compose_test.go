package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"tinyserve/internal/docker"
	"tinyserve/internal/state"
	"tinyserve/internal/testdocker"
)

type statusResponse string

func (body statusResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	w.Header().Set("Content-Type", "application/json")
	w.WriteString(string(body))
	return w.Result(), nil
}

func TestInstallHandoverThenNormalRestarts(t *testing.T) {
	fake := testdocker.Setup(t)
	root := t.TempDir()
	current := filepath.Join(root, "current")
	os.MkdirAll(current, 0700)
	os.WriteFile(filepath.Join(current, "docker-compose.yml"), []byte("old writer bundle"), 0600)
	marker := filepath.Join(root, "skip-autorecover-once")
	os.WriteFile(marker, nil, 0600)
	if err := recoverOnStartup(context.Background(), root, state.NewState()); err != nil {
		t.Fatal(err)
	}
	if testdocker.Calls(t, fake) != "" {
		t.Fatal("handover invoked Docker")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("marker did not persist")
	}
	status := statusResponse(`{"status":"ok","lifecycle_exception":{"service":"keinemagie","mode":"managedCompose","policy_version":"` + docker.LifecyclePolicyVersion + `","automatic_up_excluded":true}}`)
	if err := acknowledgeInstallHandover(context.Background(), root, status); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("acknowledgement did not clear marker")
	}
	for i := 0; i < 2; i++ {
		if err := recoverOnStartup(context.Background(), root, state.NewState()); err != nil {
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
	if err := recoverOnStartup(context.Background(), root, state.NewState()); err == nil {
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
	occupied := func(string, string) (net.Listener, error) { return nil, syscall.EADDRINUSE }
	for i := 0; i < 2; i++ {
		if err := serve(occupied); !errors.Is(err, syscall.EADDRINUSE) {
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
		err := acknowledgeInstallHandover(t.Context(), root, statusResponse(body))
		if err == nil {
			t.Fatal("unverified acknowledgement accepted")
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatal("unhealthy acknowledgement consumed barrier")
		}
	}
}

func TestLegacyEvidenceBeforeRegistryCreation(t *testing.T) {
	fake := testdocker.Setup(t)
	for _, name := range []string{"protected-keinemagie", "standalone-keinemagie.identity", "km-delivery-handover.ack", "PROTECTED-KEINEMAGIE.partial"} {
		home := t.TempDir()
		t.Setenv("HOME", home)
		root := filepath.Join(home, "Library", "Application Support", "tinyserve")
		os.MkdirAll(root, 0700)
		evidence := filepath.Join(root, name)
		os.WriteFile(evidence, []byte("uncertain"), 0600)
		if _, err := ensureDataDir(); err == nil {
			t.Errorf("accepted %s", name)
		}
		if b, _ := os.ReadFile(evidence); string(b) != "uncertain" {
			t.Fatal("altered evidence")
		}
	}
	if testdocker.Calls(t, fake) != "" {
		t.Fatal("Docker called during quarantine")
	}
}

func TestStartupWithoutExternalContainer(t *testing.T) {
	fake := testdocker.Setup(t)
	root := t.TempDir()
	current := filepath.Join(root, "current")
	os.MkdirAll(current, 0700)
	os.WriteFile(filepath.Join(current, "docker-compose.yml"), []byte("legacy"), 0600)
	os.WriteFile(filepath.Join(fake, "config"), []byte(`{"name":"tinyserve","services":{"other":{},"alias":{"volumes":[{"type":"volume","source":"v"}]}},"volumes":{"v":{"name":"tinyserve_neutral"}}}`), 0600)
	st := state.NewState()
	st.Services = []state.Service{{Name: "keinemagie", Volumes: []string{"neutral:/data"}}}
	if err := recoverOnStartup(t.Context(), root, st); err != nil {
		t.Fatal(err)
	}
	if calls := testdocker.Calls(t, fake); !strings.Contains(calls, "up -d other\n") {
		t.Fatal(calls)
	}
}
