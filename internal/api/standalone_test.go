package api

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStandaloneMissingLedger(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "standalone-keinemagie.identity"), []byte(sum("anchor")), 0600); err != nil {
		t.Fatal(err)
	}
	if stop, err := (&Handler{}).RegisterProtected(context.Background(), http.NewServeMux(), dir); err == nil {
		stop()
		t.Fatal("ignored standalone activation without queue")
	}
	if InitializeBrewEpoch(dir, func() error { return nil }) == nil {
		t.Fatal("managed enrollment over standalone evidence")
	}
}
func standaloneFixture(t *testing.T) (string, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "runner")
	script := `#!/bin/sh
set -eu
cd '` + dir + `'
read -r line
printf '%s\n' "$line" >> calls
if test -f busy; then echo '{"state":"deferred"}'; exit; fi
if test -f fail; then exit 1; fi
printf '%s\n' "${line%\}}"',"state":"verified","generation_sha256":"` + sum("verified") + `"}'
`
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return dir, fmt.Sprintf(`{"container":"km-standalone-backend-1","source_sha":"%s","image":"ghcr.io/ptmt/diktat-server@sha256:%s","adapter":%q,"adapter_sha256":"%s","token_sha256":"%s"}`, strings.Repeat("d", 40), sum("baseline"), path, sum(script), sum(token))
}
func TestStandaloneWebhook(t *testing.T) {
	dir, config := standaloneFixture(t)
	if err := EnrollStandalone(dir, strings.NewReader(config)); err != nil {
		t.Fatal(err)
	}
	if err := EnrollStandalone(dir, strings.NewReader(config)); err == nil {
		t.Fatal("reset allowed")
	}
	start := func() *httptest.Server {
		m, stop := startQueue(t, dir)
		s := httptest.NewServer(m)
		t.Cleanup(stop)
		t.Cleanup(s.Close)
		return s
	}
	var s *httptest.Server
	send := func(path, body, key string, want int) int {
		t.Helper()
		r, err := http.NewRequest("POST", s.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+key)
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if want == 200 && path == route+"/status" && res.StatusCode == 202 {
			return 202
		}
		if res.StatusCode != want || want == 200 && !strings.Contains(string(b), sum("verified")) {
			t.Fatalf("%d %s", res.StatusCode, b)
		}
		return res.StatusCode
	}
	m, stop := startQueue(t, dir)
	defer stop()
	s = httptest.NewServer(m)
	defer s.Close()
	send(route, publication, "wrong", 403)
	send(route, strings.Replace(publication, "managedCompose-v2", "wrong", 1), token, 400)
	send(route, strings.Replace(publication, strings.Repeat("a", 40), strings.Repeat("d", 40), 1), token, 423)
	send(route, publication, token, 200)
	next := strings.NewReplacer(":42", ":43", strings.Repeat("a", 40), strings.Repeat("c", 40), strings.Repeat("b", 64), sum("second")).Replace(publication)
	busy := filepath.Join(dir, "busy")
	if err := os.WriteFile(busy, nil, 0600); err != nil {
		t.Fatal(err)
	}
	send(route, next, token, 202)
	s.Close()
	stop()
	if err := os.Remove(busy); err != nil {
		t.Fatal(err)
	}
	s = start()
	// Restart schedules the busy attempt asynchronously. Observe without resubmitting.
	deadline := time.Now().Add(10 * time.Second)
	for send(route+"/status", next, token, 200) == 202 {
		if time.Now().After(deadline) {
			t.Fatal("busy attempt did not resume")
		}
		time.Sleep(10 * time.Millisecond)
	}
	send(route+"/status", publication, token, 409)
	if calls, err := os.ReadFile(filepath.Join(dir, "calls")); err != nil || string(calls) != publication+"\n"+next+"\n"+next+"\n" {
		t.Fatalf("flat stdin %s %v", calls, err)
	}
	if err := os.Mkdir(filepath.Join(dir, "protected-keinemagie.old"), 0700); err != nil {
		t.Fatal(err)
	}
	send(route+"/status", next, token, 503)
	send(route, publication, token, 503)
}
func TestStandaloneEvidence(t *testing.T) {
	for _, tc := range []string{"missing queue", "missing anchor", "foreign schema", "substitution", "permissions", "adapter", "managed credentials", "managed files", "other owner lock"} {
		t.Run(tc, func(t *testing.T) {
			dir, config := standaloneFixture(t)
			if err := EnrollStandalone(dir, strings.NewReader(config)); err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(dir, standaloneBase)
			ledger := filepath.Join(root, "queue.db")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch tc {
			case "missing queue":
				must(os.Remove(ledger))
			case "missing anchor":
				must(os.Remove(root + ".identity"))
			case "permissions":
				must(os.Chmod(root, 0755))
			case "adapter":
				must(os.WriteFile(filepath.Join(dir, "runner"), []byte("changed"), 0700))
			case "managed credentials":
				t.Setenv("TINYSERVE_KM_MAINTENANCE_SHA256", sum("maintenance"))
			case "managed files":
				must(os.WriteFile(filepath.Join(dir, "protected-keinemagie.identity"), nil, 0600))
			case "foreign schema":
				db, err := sql.Open("sqlite", ledger)
				must(err)
				_, err = db.Exec("CREATE TABLE maintenance(slot INTEGER)")
				must(err)
				must(db.Close())
			case "substitution":
				raw, err := os.ReadFile(ledger)
				must(err)
				must(os.Rename(ledger, ledger+".old"))
				must(os.WriteFile(ledger, raw, 0600))
			case "other owner lock":
				_, stop := startQueue(t, dir)
				defer stop()
			}
			if stop, err := (&Handler{}).StartProtected(context.Background(), http.NewServeMux(), dir, func(bool) error { t.Error("startup mutation allowed"); return nil }); err == nil {
				stop()
				t.Fatal("started despite interference")
			}
			if EnrollStandalone(dir, strings.NewReader(config)) == nil {
				t.Fatal("reset allowed")
			}
			if tc == "missing queue" {
				if _, err := os.Lstat(ledger); !os.IsNotExist(err) {
					t.Fatal("recreated ledger")
				}
			}
		})
	}
}
func TestStandaloneUncertain(t *testing.T) {
	dir, config := standaloneFixture(t)
	if err := EnrollStandalone(dir, strings.NewReader(config)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fail"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		m, stop := startQueue(t, dir)
		w := post(m, route, publication, token)
		stop()
		if w.Code != 409 || !strings.Contains(w.Body.String(), "uncertain") {
			t.Fatal(w.Code, w.Body)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "calls")); err != nil || string(b) != publication+"\n" {
		t.Fatal("uncertain attempt replayed")
	}
}
