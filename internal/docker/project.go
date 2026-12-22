package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

var projectName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
var errProject = errors.New("invalid local compose project")

// ProjectFile returns an empty path only when there is no local opt-in.
func ProjectFile(root, service string) (string, error) {
	if !filepath.IsAbs(root) || !projectName.MatchString(service) {
		return "", errProject
	}
	dir := root
	for _, part := range []string{"compose-projects", service} {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if os.IsNotExist(err) {
			return "", nil
		}
		if err != nil || !info.IsDir() {
			return "", errProject
		}
	}
	file := filepath.Join(dir, "compose.yaml")
	info, err := os.Lstat(file)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return "", errProject
	}
	return file, nil
}

// DeployProject is only for a trusted, independently administered project.
// Never propagate runner diagnostics: config output can contain credentials.
func DeployProject(ctx context.Context, file, shared string) error {
	mutationMu.Lock()
	defer mutationMu.Unlock()

	data, err := os.ReadFile(file)
	var source struct {
		Name     string
		Include  any
		Services map[string]struct {
			Image                    string
			Build, Extends, Profiles any
		}
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err != nil || dec.Decode(&source) != nil || dec.Decode(new(yaml.Node)) != io.EOF {
		return errProject
	}
	svc := source.Services["backend"]
	if !projectName.MatchString(source.Name) || shared == "" || strings.EqualFold(source.Name, shared) ||
		source.Include != nil || len(source.Services) != 1 || svc.Image == "" || strings.Contains(svc.Image, "$") ||
		svc.Build != nil || svc.Extends != nil || svc.Profiles != nil {
		return errProject
	}
	r := NewRunner(filepath.Dir(file))
	run := func(args ...string) (string, error) {
		return r.run(ctx, append([]string{"compose", "--env-file", os.DevNull, "-f", file, "--project-name", source.Name}, args...)...)
	}
	raw, err := run("config", "--format", "json")
	var cfg composeConfig
	if err != nil || json.Unmarshal([]byte(raw), &cfg) != nil || cfg.Name != source.Name || len(cfg.Services) != 1 {
		return errProject
	}
	backend, ok := cfg.Services["backend"]
	grace, err := time.ParseDuration(backend.StopGrace)
	if !ok || err != nil || grace < 10*time.Minute || grace%time.Second != 0 {
		return errProject
	}
	for _, v := range backend.Volumes {
		if v.Type == "bind" {
			real, err := filepath.EvalSymlinks(v.Source)
			if err != nil || !filepath.IsAbs(v.Source) || real != v.Source {
				return errProject
			}
		}
	}
	if _, err := run("pull", "backend"); err != nil {
		return errors.New("compose pull failed")
	}
	// After admission the client may disappear during TERM. Let Compose finish
	// the replacement under the same lock rather than orphaning a stopped app.
	if err := ctx.Err(); err != nil {
		return err
	}
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), grace+5*time.Minute)
	defer cancel()
	if _, err := run("up", "-d", "--no-deps", "--wait", "--timeout", strconv.Itoa(int(grace/time.Second)), "backend"); err != nil {
		return errors.New("compose up failed")
	}
	return nil
}
