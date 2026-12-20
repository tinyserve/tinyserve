package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Opt-in integration: creates ONLY a unique disposable project without mounts,
// ports or credentials. A real Compose implementation must exclude the backend
// even when an old rollback config still contains it.
func TestManagedComposeRealDocker(t *testing.T) {
	if os.Getenv("KM_REAL_DOCKER_TEST") != "1" {
		t.Skip("explicit isolated Docker test only")
	}
	project := fmt.Sprintf("km-exclusion-proof-%d", time.Now().UnixNano())
	if !strings.HasPrefix(project, "km-exclusion-proof-") {
		t.Fatal("unsafe project")
	}
	dir := t.TempDir()
	config := map[string]any{"name": project, "services": map[string]any{
		"keinemagie": map[string]any{"image": "python:3.12-alpine", "command": []string{"python", "-c", "import time; time.sleep(120)"}, "restart": "no"},
		"other":      map[string]any{"image": "python:3.12-alpine", "command": []string{"python", "-c", "import time; time.sleep(120)"}, "restart": "no"},
	}}
	b, _ := json.Marshal(config)
	file := filepath.Join(dir, "docker-compose.yml")
	if err := os.WriteFile(file, b, 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd := exec.Command("docker-compose", "-p", project, "-f", file, "down", "--timeout", "1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("fixture cleanup: %v %s", err, out)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	runner := NewRunner(dir)
	for _, operation := range []string{"deploy", "rollback", "restart"} {
		if _, err := runner.Up(ctx); err != nil {
			t.Fatalf("%s: %v", operation, err)
		}
		out, err := exec.Command("docker", "ps", "-a", "--filter", "label=com.docker.compose.project="+project, "--format", "{{.Label \"com.docker.compose.service\"}}").Output()
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(out)) != "other" {
			t.Fatalf("excluded writer created: %s", out)
		}
	}
	for _, op := range []func(context.Context, ...string) (string, error){runner.Up, runner.Pull} {
		if _, err := op(ctx, "keinemagie"); err == nil {
			t.Fatal("explicit target accepted")
		}
	}
}
