package docker

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"tinyserve/internal/testdocker"
)

func TestTraefikSnapshotScope(t *testing.T) {
	dir := t.TempDir()
	alias := filepath.Join(dir, "docker.sock")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	const socket = "/var/run/docker.sock"
	raw := `{"networks":{"edge":{"name":"demo_edge"}},"services":{"traefik":{
		"networks":{"edge":null},"command":["--providers.docker=true","--providers.docker.network=custom"],
		"volumes":[{"type":"bind","source":"/var/run/docker.sock","target":"/var/run/docker.sock","read_only":true},
		{"type":"bind","source":"` + alias + `","target":"/other/docker.sock","read_only":true}]}}}`
	got, err := pinComposeMounts(raw)
	if err != nil {
		t.Fatal(err)
	}
	var cfg composeConfig
	if err := json.Unmarshal([]byte(got), &cfg); err != nil {
		t.Fatal(err)
	}
	mounts := cfg.Services["traefik"].Volumes
	if len(mounts) != 2 || mounts[0].Source != socket || mounts[1].Source != resolved {
		t.Fatalf("unexpected mounts: %+v", mounts)
	}
	if strings.Count(got, "--providers.docker.network=") != 1 || !strings.Contains(got, "--providers.docker.network=custom") {
		t.Fatal("explicit network changed")
	}
}

func TestTraefikStartupSnapshot(t *testing.T) {
	const legacy = `name: demo
services:
  traefik:
    image: traefik:v3.0
    command: [--providers.docker=true, --providers.docker.exposedbydefault=false]
    networks: [edge]
    volumes: [/var/run/docker.sock:/var/run/docker.sock:ro]
  app:
    image: example
    networks: [private, edge]
networks:
  edge: {name: shared-edge}
  private: {}
`
	compose, err := exec.LookPath("docker-compose")
	if err != nil {
		t.Skip("requires standalone Compose for offline config round trip")
	}
	dir := t.TempDir()
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(dir, "absent.sock"))
	resolve := func(input string) string {
		cmd := exec.Command(compose, "-f", "-", "config", "--format", "json")
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	raw := resolve(legacy)
	fake := testdocker.Setup(t)
	config(t, dir, raw)
	if _, err := NewRunner(dir).Up(context.Background()); err != nil {
		t.Fatal(err)
	}
	snapshot, err := os.ReadFile(filepath.Join(fake, "snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	for stage, data := range map[string]string{"config": raw, "snapshot": string(snapshot), "reparsed": resolve(string(snapshot))} {
		var doc struct {
			Services map[string]struct {
				Command []string
				Volumes []struct {
					Source, Target string
					ReadOnly       bool `json:"read_only"`
				}
			}
		}
		if err := json.Unmarshal([]byte(data), &doc); err != nil {
			t.Fatal(err)
		}
		svc := doc.Services["traefik"]
		if stage != "config" && strings.Join(svc.Command, " ") != "--providers.docker=true --providers.docker.exposedbydefault=false --providers.docker.network=shared-edge" {
			t.Errorf("%s: command = %v", stage, svc.Command)
		}
		const socket = "/var/run/docker.sock"
		if len(svc.Volumes) != 1 || svc.Volumes[0].Source != socket || svc.Volumes[0].Target != socket || !svc.Volumes[0].ReadOnly {
			t.Errorf("%s: socket mount = %+v", stage, svc.Volumes)
		}
	}
}
