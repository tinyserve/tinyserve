package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"tinyserve/internal/api"
	"tinyserve/internal/testdocker"
)

func TestMaintenanceDaemon(t *testing.T) {
	if os.Getenv("TS_TEST_DAEMON") == "1" {
		t.Fatal(serve("127.0.0.1:0"))
	}
	fake := testdocker.Setup(t)
	t.Setenv("HOME", t.TempDir())
	dir, err := ensureDataDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := api.InitializeProtectedLedger(dir, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(dir, "generated", "current")
	if err := os.Mkdir(current, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(current, "docker-compose.yml"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	config := `{"name":"tinyserve","services":{"keinemagie":{"volumes":[{"type":"volume","source":"shared"}]},"alias":{"volumes":[{"type":"volume","source":"shared"}]},"dep":{"depends_on":{"alias":{}}},"weirdstats":{"image":"stats"}}}`
	if err := os.WriteFile(filepath.Join(fake, "config"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fake, "ps"), []byte(`[{"Service":"weirdstats","State":"running"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	const admin = "only-synthetic-daemon-maintenance-token"
	t.Setenv("TINYSERVE_KM_MAINTENANCE_SHA256", fmt.Sprintf("%x", sha256.Sum256([]byte(admin))))
	for _, k := range []string{"TINYSERVE_KM_TOKEN_SHA256", "TINYSERVE_KM_ADAPTER", "TINYSERVE_KM_ADAPTER_SHA256"} {
		t.Setenv(k, "")
	}
	for _, k := range []string{"TINYSERVE_UI_ADDR", "TINYSERVE_WEBHOOK_ADDR"} {
		t.Setenv(k, "127.0.0.1:0")
	}
	for i, op := range []string{"acquire", "check", "reconcile"} {
		func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMaintenanceDaemon$")
			cmd.Env = append(os.Environ(), "TS_TEST_DAEMON=1")
			logs, err := cmd.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { cmd.Process.Kill(); cmd.Wait() }()
			scanner := bufio.NewScanner(logs)
			for scanner.Scan() {
				_, s, ok := strings.Cut(scanner.Text(), "tinyserved listening on ")
				if !ok {
					continue
				}
				addr, _, _ := strings.Cut(s, " ")
				msg := fmt.Sprintf(`{"action":"%s","window":"%064x","challenge":"%064x"}`, op, 1, i+1)
				req, err := http.NewRequestWithContext(ctx, "POST", "http://"+addr+"/maintenance/keinemagie", strings.NewReader(msg))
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
					t.Fatal(op, resp.StatusCode)
				}
				expected := i + 1
				if op == "reconcile" {
					expected++
				}
				if calls := testdocker.Calls(t, fake); strings.Count(calls, " up -d weirdstats\n") != expected || strings.Count(calls, " up -d ") != expected {
					t.Fatalf("%s: unexpected Docker recovery: %s", op, calls)
				}
				if op == "check" {
					// Negative control: a separate same-UID process can still change
					// synthetic host input. The hold covers daemon admission only.
					input := filepath.Join(dir, "synthetic-keinemagie-input")
					if err := os.WriteFile(input, []byte("before"), 0600); err != nil {
						t.Fatal(err)
					}
					if err := exec.CommandContext(ctx, "/bin/sh", "-c", `printf after > "$1"`, "sh", input).Run(); err != nil {
						t.Fatal(err)
					}
					if raw, err := os.ReadFile(input); err != nil || string(raw) != "after" {
						t.Fatal("host control", err)
					}
					for _, name := range []string{"keinemagie", "alias", "dep", "weirdstats"} {
						req, err := http.NewRequestWithContext(ctx, "POST", "http://"+addr+"/deploy", strings.NewReader(`{"service":"`+name+`"}`))
						if err != nil {
							t.Fatal(err)
						}
						res, err := http.DefaultClient.Do(req)
						if err != nil {
							t.Fatal(err)
						}
						res.Body.Close()
						want := 423
						if name == "weirdstats" {
							want = 200
						}
						if res.StatusCode != want {
							t.Fatalf("after SIGKILL %s: %d", name, res.StatusCode)
						}
					}
				}
				return
			}
			t.Fatal("daemon did not start")
		}()
	}
}
