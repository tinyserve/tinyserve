package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"tinyserve/internal/testdocker"
)

func config(t *testing.T, dir, raw string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "fake-config.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerExplicitProtected(t *testing.T) {
	fake := testdocker.Setup(t)
	for _, name := range []string{"keinemagie", "KeineMagie", "km-standalone-backend-1", "--force-recreate", " other"} {
		for _, op := range []func(context.Context, ...string) (string, error){NewRunner(t.TempDir()).Up, NewRunner(t.TempDir()).Pull} {
			if _, err := op(context.Background(), name); err == nil {
				t.Fatalf("allowed %q", name)
			}
		}
	}
	if calls := testdocker.Calls(t, fake); calls != "" {
		t.Fatalf("explicit denial executed docker: %s", calls)
	}
}

func TestRunnerOldRollbackAndDependencies(t *testing.T) {
	fake := testdocker.Setup(t)
	os.WriteFile(filepath.Join(fake, "ps"), []byte(`[{"Service":"db","State":"running"},{"Service":"other","State":"running"}]`), 0600)
	t.Setenv("COMPOSE_REMOVE_ORPHANS", "true")
	t.Setenv("COMPOSE_FILE", "untrusted.yml")
	for _, legacy := range []bool{false, true} {
		old := t.TempDir()
		config(t, old, `{"name":"tinyserve","services":{"keinemagie":{"image":"old-writer"},"db":{"image":"db"},"other":{"image":"other","depends_on":{"db":{"condition":"service_healthy"}}},"unsafe":{"image":"unsafe","depends_on":{"keinemagie":{}}}}}`)
		r := NewRunner(old)
		r.useLegacyCompose = func() bool { return legacy }
		if _, err := r.Up(context.Background(), "other"); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Up(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Up(context.Background(), "unsafe"); err == nil {
			t.Fatal("dependency bypass")
		}
		if err := r.WaitHealthy(context.Background(), nil, time.Second); err != nil {
			t.Fatal(err)
		}
	}
	calls := testdocker.Calls(t, fake)
	if !strings.Contains(calls, "name=^/km-standalone-backend-1$") {
		t.Fatal("standalone mounts not discovered")
	}
	if !strings.Contains(calls, "up -d db other") || !strings.Contains(calls, "up -d other") || strings.Contains(calls, "--no-deps") {
		t.Fatal(calls)
	}
}

func TestRunnerAliasesAndFailClosed(t *testing.T) {
	fake := testdocker.Setup(t)
	cases := []string{
		`{"name":"km-standalone","services":{"alias":{"image":"old"}}}`,
		`{"name":"p","services":{"alias":{"container_name":"km-standalone-backend-1"}}}`,
		`{"name":"p","services":{"alias":{"volumes":[{"type":"volume","source":"km-standalone_data"}]}}}`,
		`{"name":"p","services":{"keinemagie":{"volumes":[{"type":"bind","source":"/data/opaque"}]},"alias":{"volumes":[{"type":"bind","source":"/data/opaque/sub"}]}}}`,
		`{"name":"p","services":{"alias":{"container_name":"tinyserve-keinemagie-1"}}}`,
		`{"name":"p","services":{"alias":{"volumes":[{"type":"volume","source":"alias"}] }},"volumes":{"alias":{"name":"keinemagie_data"}}}`,
		`{"name":"p","services":{"keinemagie":{},"alias":{"network_mode":"service:keinemagie"}}}`,
		`{"name":"p","services":{"keinemagie":{},"alias":{"links":["keinemagie:writer"]}}}`,
		`{"name":"p","services":{"keinemagie":{},"alias":{"volumes_from":["keinemagie:ro"]}}}`,
		`{"name":"p","services":{"alias":{"depends_on":{"missing":{}}}}}`,
		`not JSON`, `{}`, `{"name":"p","services":{}}`,
	}
	for _, raw := range cases {
		dir := t.TempDir()
		config(t, dir, raw)
		if _, err := NewRunner(dir).Up(context.Background(), "alias"); err == nil {
			t.Fatal("allowed unsafe config")
		}
	}
	if strings.Contains(testdocker.Calls(t, fake), " up ") {
		t.Fatal("mutation after validation failure")
	}
}

func TestRunnerExistingMountAndConcurrentCalls(t *testing.T) {
	fake := testdocker.Setup(t)
	os.WriteFile(filepath.Join(fake, "ids"), []byte("abc\n"), 0600)
	os.WriteFile(filepath.Join(fake, "mounts"), []byte(`{"name":"/opaque-writer","mounts":[{"Type":"volume","Name":"opaque-data","Source":"/docker/volumes/opaque-data"}]}`), 0600)
	dir := t.TempDir()
	config(t, dir, `{"name":"p","services":{"alias":{"volumes":[{"type":"volume","source":"opaque-data"}]},"other":{}}}`)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := NewRunner(dir)
			if _, err := r.Up(context.Background(), "alias"); err == nil {
				t.Error("existing mount bypass")
			}
			if _, err := r.Up(context.Background(), "other"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if strings.Count(testdocker.Calls(t, fake), "up -d other") != 12 {
		t.Fatal("missing concurrent calls")
	}
	os.WriteFile(filepath.Join(fake, "mounts"), []byte("broken"), 0600)
	if _, err := NewRunner(dir).Up(context.Background(), "other"); err == nil {
		t.Fatal("bad discovery allowed")
	}
}

func TestRootAndSymlinkMountAliases(t *testing.T) {
	fake := testdocker.Setup(t)
	base := t.TempDir()
	protected := filepath.Join(base, "protected")
	os.MkdirAll(protected, 0700)
	link := filepath.Join(base, "alias")
	if err := os.Symlink(protected, link); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"/", filepath.Join(link, "not-created")} {
		dir := t.TempDir()
		raw := fmt.Sprintf(`{"name":"p","services":{"keinemagie":{"volumes":[{"type":"bind","source":%q}]},"alias":{"volumes":[{"type":"bind","source":%q}]}}}`, protected, source)
		config(t, dir, raw)
		if _, err := NewRunner(dir).Up(context.Background(), "alias"); err == nil {
			t.Fatal("bind alias allowed")
		}
	}
	if strings.Contains(testdocker.Calls(t, fake), " up ") {
		t.Fatal("alias mutated")
	}
}

func TestProfilesAndVolumeDriverAlias(t *testing.T) {
	fake := testdocker.Setup(t)
	dir := t.TempDir()
	config(t, dir, `{"name":"p","services":{"keinemagie":{"volumes":[{"type":"bind","source":"/data/writer"}]},"alias":{"volumes":[{"type":"volume","source":"v"}]},"dormant":{"profiles":["optional"]},"other":{}},"volumes":{"v":{"name":"opaque","driver":"local","driver_opts":{"type":"none","o":"bind","device":"/data/writer"}}}}`)
	if _, err := NewRunner(dir).Up(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls := testdocker.Calls(t, fake); !strings.Contains(calls, "up -d other\n") {
		t.Fatal(calls)
	}
	if _, err := NewRunner(dir).Up(context.Background(), "dormant"); err != nil {
		t.Fatal(err)
	}
	if _, err := NewRunner(dir).Up(context.Background(), "alias"); err == nil {
		t.Fatal("volume driver alias allowed")
	}
}

func TestBrokenSymlinkFailsClosed(t *testing.T) {
	testdocker.Setup(t)
	dir := t.TempDir()
	link := filepath.Join(dir, "broken")
	os.Symlink(filepath.Join(dir, "absent"), link)
	config(t, dir, fmt.Sprintf(`{"name":"p","services":{"keinemagie":{"volumes":[{"type":"bind","source":"/data/protected"}]},"other":{"volumes":[{"type":"bind","source":%q}]}}}`, filepath.Join(link, "child")))
	if _, err := NewRunner(dir).Up(context.Background(), "other"); err == nil {
		t.Fatal("unresolved symlink allowed")
	}
}

func TestSnapshotPreservesDependenciesAndLiterals(t *testing.T) {
	fake := testdocker.Setup(t)
	dir := t.TempDir()
	raw := `{"name":"p","services":{"keinemagie":{},"db":{},"other":{"depends_on":{"db":{"condition":"service_healthy"}},"environment":{"LITERAL":"a$$b"},"command":["echo","$$VALUE"]}}}`
	config(t, dir, raw)
	os.WriteFile(filepath.Join(dir, ".env"), []byte("COMPOSE_REMOVE_ORPHANS=true\nCOMPOSE_FILE=evil.yml\n"), 0600)
	if _, err := NewRunner(dir).Up(context.Background(), "other"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := os.ReadFile(filepath.Join(fake, "snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	json.Unmarshal(snapshot, &got)
	json.Unmarshal([]byte(raw), &want)
	delete(want.(map[string]any)["services"].(map[string]any), "keinemagie")
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Fatal("snapshot changed resolved config")
	}
	matches, _ := filepath.Glob(filepath.Join(dir, ".managed-compose-*.json"))
	if len(matches) != 0 {
		t.Fatal("snapshot not cleaned up")
	}
}

func TestExistingExternalVolumeBackingAlias(t *testing.T) {
	fake := testdocker.Setup(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(fake, "volumes"), []byte("external-opaque\n"), 0600)
	os.WriteFile(filepath.Join(fake, "volume-info"), []byte(`{"driver":"local","mountpoint":"/docker/volumes/opaque","device":"/data/writer"}`), 0600)
	config(t, dir, `{"name":"p","services":{"keinemagie":{"volumes":[{"type":"bind","source":"/data/writer"}]},"alias":{"volumes":[{"type":"volume","source":"v"}]},"other":{}},"volumes":{"v":{"name":"external-opaque","external":true}}}`)
	r := NewRunner(dir)
	if _, err := r.Up(context.Background(), "alias"); err == nil {
		t.Fatal("external driver alias allowed")
	}
	if _, err := r.Up(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls := testdocker.Calls(t, fake); !strings.Contains(calls, "up -d other\n") {
		t.Fatal(calls)
	}
}

func TestGlobalHealthIgnoresAllExcludedAndEmptySet(t *testing.T) {
	fake := testdocker.Setup(t)
	dir := t.TempDir()
	config(t, dir, `{"name":"p","services":{"keinemagie":{},"unsafe":{"depends_on":{"keinemagie":{}}},"other":{}}}`)
	os.WriteFile(filepath.Join(fake, "ps"), []byte(`[{"Service":"keinemagie","State":"exited"},{"Service":"unsafe","State":"exited","Health":"unhealthy"},{"Service":"other","State":"running"}]`), 0600)
	r := NewRunner(dir)
	if _, err := r.Up(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := r.WaitHealthy(context.Background(), nil, time.Second); err != nil {
		t.Fatal(err)
	}
	config(t, dir, `{"name":"p","services":{"keinemagie":{}}}`)
	os.WriteFile(filepath.Join(fake, "ps"), []byte(`[]`), 0600)
	if _, err := r.Up(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := r.WaitHealthy(context.Background(), nil, time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestIncompleteExistingVolumeReadbackFailsClosed(t *testing.T) {
	fake := testdocker.Setup(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(fake, "volumes"), []byte("opaque\n"), 0600)
	os.WriteFile(filepath.Join(fake, "volume-info"), []byte(`{"driver":"local"}`), 0600)
	config(t, dir, `{"name":"p","services":{"keinemagie":{"volumes":[{"type":"bind","source":"/data/protected"}]},"other":{"volumes":[{"type":"volume","source":"v"}]}},"volumes":{"v":{"name":"opaque","external":true}}}`)
	if _, err := NewRunner(dir).Up(context.Background(), "other"); err == nil {
		t.Fatal("incomplete volume metadata allowed")
	}
	if strings.Contains(testdocker.Calls(t, fake), " up ") {
		t.Fatal("invalid metadata mutated Docker")
	}
}

// Config dollars are escaped; inspect identities are actual runtime strings.
func TestEscapedComposeMountAliasesExistingProtected(t *testing.T) {
	for _, kind := range []string{"bind", "volume", "device"} {
		t.Run(kind, func(t *testing.T) {
			fake := testdocker.Setup(t)
			dir := t.TempDir()
			os.WriteFile(filepath.Join(fake, "ids"), []byte("abc"), 0600)
			existing := `{"name":"/opaque-writer","mounts":[{"Type":"bind","Source":"/data/$tenant"}]}`
			source := `{"type":"bind","source":"/data/$$tenant"}`
			definitions := ""
			if kind == "volume" {
				existing = `{"name":"/opaque-writer","mounts":[{"Type":"volume","Name":"data-$tenant","Source":"/docker/data"}]}`
				source = `{"type":"volume","source":"v"}`
				definitions = `,"volumes":{"v":{"name":"data-$$tenant"}}`
			} else if kind == "device" {
				source = `{"type":"volume","source":"v"}`
				definitions = `,"volumes":{"v":{"name":"alias","driver":"local","driver_opts":{"device":"/data/$$tenant","o":"bind","type":"none"}}}`
			}
			os.WriteFile(filepath.Join(fake, "mounts"), []byte(existing), 0600)
			config(t, dir, `{"name":"p","services":{"alias":{"volumes":[`+source+`]},"other":{}}`+definitions+`}`)
			for _, op := range []func(context.Context, ...string) (string, error){NewRunner(dir).Up, NewRunner(dir).Pull} {
				if _, err := op(context.Background(), "alias"); err == nil {
					t.Fatal("escaped identity bypass")
				}
				if _, err := op(context.Background(), "other"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestSnapshotPinsSymlinkBeforeExecution(t *testing.T) {
	for _, device := range []bool{false, true} {
		t.Run(fmt.Sprint(device), func(t *testing.T) {
			fake := testdocker.Setup(t)
			dir := t.TempDir()
			safe := filepath.Join(dir, "safe-$tenant")
			protected := filepath.Join(dir, "protected")
			os.MkdirAll(safe, 0700)
			os.MkdirAll(protected, 0700)
			link := filepath.Join(dir, "alias")
			os.Symlink(safe, link)
			t.Setenv("FAKE_RETARGET_LINK", link)
			t.Setenv("FAKE_RETARGET_DEST", protected)
			source := `{"type":"bind","source":` + fmt.Sprintf("%q", filepath.Join(link, "new")) + `}`
			defs := ""
			if device {
				source = `{"type":"volume","source":"v"}`
				defs = fmt.Sprintf(`,"volumes":{"v":{"name":"safe","driver":"local","driver_opts":{"device":%q,"o":"bind","type":"none"}}}`, filepath.Join(link, "new"))
			}
			config(t, dir, fmt.Sprintf(`{"name":"p","services":{"keinemagie":{"volumes":[{"type":"bind","source":%q}]},"other":{"volumes":[%s],"environment":{"LITERAL":"a$$b"}}}%s}`, protected, source, defs))
			if _, err := NewRunner(dir).Up(context.Background(), "other"); err != nil {
				t.Fatal(err)
			}
			snapshot, err := os.ReadFile(filepath.Join(fake, "snapshot.json"))
			if err != nil {
				t.Fatal(err)
			}
			var doc struct {
				Services map[string]struct {
					Volumes     []struct{ Source string }
					Environment map[string]string
				}
				Volumes map[string]struct {
					DriverOpts map[string]string `json:"driver_opts"`
				}
			}
			if err := json.Unmarshal(snapshot, &doc); err != nil {
				t.Fatal(err)
			}
			pinned := doc.Services["other"].Volumes[0].Source
			if device {
				pinned = doc.Volumes["v"].DriverOpts["device"]
			}
			want := strings.ReplaceAll(strings.TrimPrefix(mountIdentity("bind", filepath.Join(safe, "new")), "bind:"), "$", "$$")
			if device {
				// This path belongs to Docker's VM; host symlinks must not rewrite it.
				want = filepath.Join(link, "new")
			}
			if pinned != want {
				t.Fatal("execution mount changed outside its host/daemon namespace")
			}
			if doc.Services["other"].Environment["LITERAL"] != "a$$b" {
				t.Fatal("literal escaping changed")
			}
			resolved, err := filepath.EvalSymlinks(link)
			if err != nil {
				t.Fatal(err)
			}
			canonicalProtected, err := filepath.EvalSymlinks(protected)
			if err != nil {
				t.Fatal(err)
			}
			if resolved != canonicalProtected {
				t.Fatal("test did not retarget symlink")
			}
		})
	}
}

func TestDaemonVolumeDeviceRemainsDaemonNative(t *testing.T) {
	raw := `{"name":"p","services":{},"volumes":{"data":{"driver":"local","driver_opts":{"device":"/var/lib/other-data","o":"bind","type":"none"}}}}`
	got, err := pinComposeMounts(raw)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(got), &doc); err != nil {
		t.Fatal(err)
	}
	device := doc["volumes"].(map[string]any)["data"].(map[string]any)["driver_opts"].(map[string]any)["device"]
	if device != "/var/lib/other-data" {
		t.Fatalf("Linux daemon device rewritten by Mac host: %v", device)
	}
}

func TestComposeWarningsStayOffMachineStdout(t *testing.T) {
	fake := testdocker.Setup(t)
	os.WriteFile(filepath.Join(fake, "config-warning"), []byte("warning: obsolete version\n"), 0600)
	dir := t.TempDir()
	for _, legacy := range []bool{false, true} {
		r := NewRunner(dir)
		r.useLegacyCompose = func() bool { return legacy }
		for _, op := range []func(context.Context, ...string) (string, error){r.Up, r.Pull} {
			if _, err := op(context.Background(), "other"); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestUnrelatedPluginVolumesAndExternalContainersRemainManaged(t *testing.T) {
	for _, protected := range []bool{false, true} {
		t.Run(fmt.Sprint(protected), func(t *testing.T) {
			fake := testdocker.Setup(t)
			os.WriteFile(filepath.Join(fake, "volumes"), []byte("remote-data"), 0600)
			os.WriteFile(filepath.Join(fake, "volume-info"), []byte(`{"driver":"unrelated-plugin","mountpoint":"/remote/data","device":"server:/export"}`), 0600)
			os.WriteFile(filepath.Join(fake, "external-info"), []byte(`{"name":"/external-worker","service":"worker","mounts":[{"Type":"bind","Source":"/other/data"}]}`), 0600)
			dir := t.TempDir()
			extra := ""
			if protected {
				extra = `"keinemagie":{"volumes":[{"type":"bind","source":"/data/protected"}]},`
			}
			config(t, dir, `{"name":"p","services":{`+extra+`"other":{"volumes":[{"type":"volume","source":"v"}],"volumes_from":["container:external:ro"],"network_mode":"container:external","ipc":"container:external","pid":"container:external"}},"volumes":{"v":{"name":"remote-data","external":true}}}`)
			r := NewRunner(dir)
			for _, targets := range [][]string{nil, {"other"}} {
				if _, err := r.Up(context.Background(), targets...); err != nil {
					t.Fatal(err)
				}
			}
			if strings.Count(testdocker.Calls(t, fake), "up -d other") != 2 {
				t.Fatal("unrelated service omitted")
			}
			os.WriteFile(filepath.Join(fake, "external-info"), []byte(`{"name":"/opaque-writer","service":"keinemagie","mounts":[]}`), 0600)
			if _, err := r.Up(context.Background(), "other"); err == nil {
				t.Fatal("protected container ID reference allowed")
			}
		})
	}
}

func TestAmbiguousMountDoesNotBlockUnrelatedTargets(t *testing.T) {
	testdocker.Setup(t)
	dir := t.TempDir()
	broken := filepath.Join(dir, "broken")
	os.Symlink(filepath.Join(dir, "absent"), broken)
	for _, protected := range []bool{false, true} {
		extra := ""
		if protected {
			extra = `"keinemagie":{"volumes":[{"type":"bind","source":"/data/protected"}]},`
		}
		config(t, dir, fmt.Sprintf(`{"name":"p","services":{%s"ambiguous":{"volumes":[{"type":"bind","source":%q}]},"other":{}}}`, extra, filepath.Join(broken, "child")))
		r := NewRunner(dir)
		if _, err := r.Up(context.Background(), "other"); err != nil {
			t.Fatal(err)
		}
		_, err := r.Up(context.Background(), "ambiguous")
		if (err != nil) != protected {
			t.Fatal("ambiguity was not scoped to potential protected resources")
		}
	}
}

func TestOpaquePluginAmbiguityScopedToProtectedDriver(t *testing.T) {
	testdocker.Setup(t)
	dir := t.TempDir()
	config(t, dir, `{"name":"p","services":{"keinemagie":{"volumes":[{"type":"volume","source":"protected"}]},"ambiguous":{"volumes":[{"type":"volume","source":"same"}]},"other":{"volumes":[{"type":"volume","source":"different"}]}},"volumes":{"protected":{"name":"opaque-protected","driver":"plugin-a"},"same":{"name":"opaque-alias","driver":"plugin-a"},"different":{"name":"unrelated","driver":"plugin-b"}}}`)
	r := NewRunner(dir)
	if _, err := r.Up(context.Background(), "ambiguous"); err == nil {
		t.Fatal("potential protected plugin alias allowed")
	}
	if _, err := r.Up(context.Background(), "other"); err != nil {
		t.Fatal(err)
	}
}

func TestMissingHealthTarget(t *testing.T) {
	testdocker.Setup(t)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if NewRunner(t.TempDir()).WaitHealthy(ctx, []string{"missing"}, time.Minute) == nil {
		t.Fatal("unrelated containers satisfied health check")
	}
}

func TestSnapshotExcludesWriterVolumes(t *testing.T) {
	fake := testdocker.Setup(t)
	dir := t.TempDir()
	config(t, dir, `{"name":"p","services":{"keinemagie":{"volumes":[{"type":"volume","source":"private"}]},"alias":{"volumes":[{"type":"volume","source":"private"}]},"other":{"volumes":[{"type":"volume","source":"public"}]}},"volumes":{"private":{"name":"opaque"},"public":{"name":"ok"}}}`)
	if _, err := NewRunner(dir).Up(t.Context()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(fake, "snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	var got composeConfig
	if err := json.Unmarshal(b, &got); err != nil || len(got.Services) != 1 || len(got.Volumes) != 1 || got.Volumes["public"].Name != "ok" {
		t.Fatalf("unsafe execution snapshot: %s", b)
	}
}
