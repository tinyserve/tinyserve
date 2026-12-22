package docker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Compiled policy: registry edits and old rollback bundles cannot remove it.
const ManagedComposeService = "keinemagie"
const StandaloneContainer = "km-standalone-backend-1"
const LifecyclePolicyVersion = "keinemagie-managed-compose-v1"

var ErrProtectedTarget = errors.New("managedCompose: target uses protected service or resources")

// Serializes this process's runners, including old rollback directories.
var mutationMu sync.Mutex

func ProtectedService(name string) bool {
	name = strings.TrimSpace(name)
	return strings.EqualFold(name, ManagedComposeService) || strings.EqualFold(name, StandaloneContainer)
}
func CheckTargets(names []string) error {
	for _, name := range names {
		if ProtectedService(name) {
			return ErrProtectedTarget
		}
		if name == "" || strings.TrimSpace(name) != name || strings.HasPrefix(name, "-") {
			return fmt.Errorf("invalid service target")
		}
	}
	return nil
}

type composeService struct {
	StopGrace     string                     `json:"stop_grace_period"`
	Profiles      []string                   `json:"profiles"`
	ContainerName string                     `json:"container_name"`
	DependsOn     map[string]json.RawMessage `json:"depends_on"`
	Links         []string                   `json:"links"`
	VolumesFrom   []string                   `json:"volumes_from"`
	NetworkMode   string                     `json:"network_mode"`
	IPC           string                     `json:"ipc"`
	PID           string                     `json:"pid"`
	Volumes       []struct {
		Type   string `json:"type"`
		Source string `json:"source"`
	} `json:"volumes"`
}
type composeConfig struct {
	Name     string                    `json:"name"`
	Services map[string]composeService `json:"services"`
	Volumes  map[string]struct {
		Name       string            `json:"name"`
		Driver     string            `json:"driver"`
		DriverOpts map[string]string `json:"driver_opts"`
	} `json:"volumes"`
}

func protectedIdentity(s string) bool {
	s = strings.ToLower(s)
	return strings.Contains(s, ManagedComposeService) || strings.Contains(s, "km-standalone")
}
func mountIdentity(kind, source string) string {
	if kind == "bind" {
		if !filepath.IsAbs(source) {
			return "invalid:"
		}
		source = filepath.Clean(source)
		// Resolve the longest existing prefix, including symlinked parents of a
		// directory Compose has yet to create. An unreadable prefix fails closed.
		tail := []string{}
		prefix := source
		for {
			resolved, err := filepath.EvalSymlinks(prefix)
			if err == nil {
				for i := len(tail) - 1; i >= 0; i-- {
					resolved = filepath.Join(resolved, tail[i])
				}
				source = resolved
				break
			}
			if info, statErr := os.Lstat(prefix); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
				return "invalid:"
			}
			if !os.IsNotExist(err) || prefix == filepath.Dir(prefix) {
				return "invalid:"
			}
			tail = append(tail, filepath.Base(prefix))
			prefix = filepath.Dir(prefix)
		}
	}
	return kind + ":" + source
}
func overlap(a, b string) bool {
	if a == b {
		return true
	}
	if !strings.HasPrefix(a, "bind:") || !strings.HasPrefix(b, "bind:") {
		return false
	}
	a = strings.ToLower(strings.TrimPrefix(a, "bind:"))
	b = strings.ToLower(strings.TrimPrefix(b, "bind:"))
	contains := func(parent, child string) bool {
		rel, err := filepath.Rel(parent, child)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	return contains(a, b) || contains(b, a)
}

// Compose config escapes literal dollars for another Compose parse. Decode only
// the comparison model; the execution document keeps that escaping.
func composeIdentities(value any) any {
	switch v := value.(type) {
	case string:
		return strings.ReplaceAll(v, "$$", "$")
	case []any:
		decoded := make([]any, len(v))
		for i := range v {
			decoded[i] = composeIdentities(v[i])
		}
		return decoded
	case map[string]any:
		decoded := make(map[string]any, len(v))
		for k, item := range v {
			decoded[k] = composeIdentities(item)
		}
		return decoded
	}
	return value
}

// Older generated files lack a provider network. Use Compose's resolved
// name, not the logical key, so multi-network backends route via the edge.
func defaultTraefikNetwork(doc, svc map[string]any) {
	attached, _ := svc["networks"].(map[string]any)
	if _, ok := attached["edge"]; !ok {
		return
	}
	networks, _ := doc["networks"].(map[string]any)
	edge, _ := networks["edge"].(map[string]any)
	name, _ := edge["name"].(string)
	if name == "" {
		return
	}
	command, _ := svc["command"].([]any)
	enabled := false
	for _, arg := range command {
		flag, _ := arg.(string)
		key, _, _ := strings.Cut(strings.ToLower(flag), "=")
		if key == "--providers.docker.network" {
			return
		}
		if flag == "--providers.docker=true" {
			enabled = true
		}
	}
	if enabled {
		svc["command"] = append(command, "--providers.docker.network="+name)
	}
}

// Pin resolved host paths and default the generated proxy network. Preserve every other
// field (including secret/environment escaping) without projecting through the
// deliberately limited comparison structs.
func pinComposeMounts(raw string) (string, error) {
	if !json.Valid([]byte(raw)) {
		return "", fmt.Errorf("invalid config JSON")
	}
	var doc map[string]any
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&doc); err != nil {
		return "", err
	}
	pin := func(m map[string]any, key string) {
		escaped, _ := m[key].(string)
		source := strings.ReplaceAll(escaped, "$$", "$")
		if !filepath.IsAbs(source) {
			return
		}
		id := mountIdentity("bind", source)
		if id != "invalid:" {
			m[key] = strings.ReplaceAll(strings.TrimPrefix(id, "bind:"), "$", "$$")
		}
	}
	if services, ok := doc["services"].(map[string]any); ok {
		for name, item := range services {
			svc, _ := item.(map[string]any)
			if name == "traefik" {
				defaultTraefikNetwork(doc, svc)
			}
			volumes, _ := svc["volumes"].([]any)
			for _, item := range volumes {
				v, _ := item.(map[string]any)
				// This exact read-only bind is in the Docker VM, where
				// macOS's /private/var alias does not identify the socket.
				// Keep mountIdentity checks below for protected aliases.
				const socket = "/var/run/docker.sock"
				if name == "traefik" && v["source"] == socket && v["target"] == socket && v["read_only"] == true {
					continue
				}
				if v["type"] == "bind" {
					pin(v, "source")
				}
			}
		}
	}
	// Local-driver device paths belong to the Linux Docker daemon, not this
	// macOS client. Never resolve or rewrite them through host symlinks.
	encoded, err := json.Marshal(doc)
	return string(encoded), err
}

// ProtectMount reserves an external resource before the runner is used.
func (r *Runner) ProtectMount(kind, source string) {
	r.protectedMounts = append(r.protectedMounts, mountIdentity(kind, source))
}

func (r *Runner) managedMutation(ctx context.Context, operation string, requested []string) (string, error) {
	if err := CheckTargets(requested); err != nil {
		return "", err
	}
	mutationMu.Lock()
	defer mutationMu.Unlock()
	// Use a single explicit file, never ambient override files or COMPOSE_FILE.
	source, err := filepath.Abs(filepath.Join(r.Workdir, "docker-compose.yml"))
	if err != nil {
		return "", fmt.Errorf("managedCompose: resolve workdir: %w", err)
	}
	raw, err := r.run(ctx, "compose", "--profile", "*", "-f", source, "config", "--format", "json")
	if err != nil {
		return "", fmt.Errorf("managedCompose: config readback failed")
	}
	// Canonicalize once, then derive comparison identities from that exact source.
	raw, err = pinComposeMounts(raw)
	if err != nil {
		return "", fmt.Errorf("managedCompose: invalid resolved config")
	}
	var document map[string]any
	decoder := json.NewDecoder(bytes.NewBufferString(raw))
	decoder.UseNumber()
	if decoder.Decode(&document) != nil {
		return "", fmt.Errorf("managedCompose: invalid resolved config")
	}
	identities, err := json.Marshal(composeIdentities(document))
	var cfg composeConfig
	if err != nil || json.Unmarshal(identities, &cfg) != nil || cfg.Name == "" || len(cfg.Services) == 0 {
		return "", fmt.Errorf("managedCompose: invalid resolved config")
	}
	// Even without container_name, Compose can recreate a writer by project/service.
	if strings.EqualFold(cfg.Name, "km-standalone") {
		return "", ErrProtectedTarget
	}
	blocked := map[string]bool{}
	mounts := append([]string(nil), r.protectedMounts...)
	containers := map[string]bool{}
	volumeID := func(kind, source string) string {
		if kind == "volume" {
			if v, ok := cfg.Volumes[source]; ok {
				if v.Name == "" {
					return "invalid:"
				}
				source = v.Name
			}
		}
		return mountIdentity(kind, source)
	}
	for name, svc := range cfg.Services {
		if ProtectedService(name) || protectedIdentity(svc.ContainerName) {
			blocked[name] = true
			if svc.ContainerName != "" {
				containers[svc.ContainerName] = true
			}
			for _, v := range svc.Volumes {
				if v.Source != "" {
					mounts = append(mounts, volumeID(v.Type, v.Source))
					if def, ok := cfg.Volumes[v.Source]; ok && filepath.IsAbs(def.DriverOpts["device"]) {
						mounts = append(mounts, mountIdentity("bind", def.DriverOpts["device"]))
					}
				}
			}
		}
	}
	// Discover existing protected containers without reading environment or logs.
	ids, err := r.run(ctx, "ps", "-a", "--filter", "label=com.docker.compose.service=keinemagie", "--format", "{{.ID}}")
	if err != nil {
		return "", fmt.Errorf("managedCompose: protected container discovery failed")
	}
	standaloneIDs, err := r.run(ctx, "ps", "-a", "--filter", "name=^/"+StandaloneContainer+"$", "--format", "{{.ID}}")
	if err != nil {
		return "", fmt.Errorf("managedCompose: standalone container discovery failed")
	}
	for _, id := range strings.Fields(ids + "\n" + standaloneIDs) {
		out, err := r.run(ctx, "inspect", "--format", `{"name":{{json .Name}},"mounts":{{json .Mounts}}}`, id)
		if err != nil {
			return "", fmt.Errorf("managedCompose: protected mount discovery failed")
		}
		var c struct {
			Name   string
			Mounts []struct{ Type, Source, Name string }
		}
		if json.Unmarshal([]byte(out), &c) != nil || c.Name == "" {
			return "", fmt.Errorf("managedCompose: invalid protected mount readback")
		}
		containers[strings.TrimPrefix(c.Name, "/")] = true
		for _, m := range c.Mounts {
			src := m.Source
			if m.Type == "volume" {
				src = m.Name
				mounts = append(mounts, mountIdentity("bind", m.Source))
			}
			if src == "" {
				return "", fmt.Errorf("managedCompose: unresolved protected mount")
			}
			mounts = append(mounts, mountIdentity(m.Type, src))
		}
	}
	// Resolve existing named-volume backing paths, including external aliases
	// whose driver options are absent from Compose. Select only non-secret fields.
	existing, err := r.run(ctx, "volume", "ls", "--format", "{{.Name}}")
	if err != nil {
		return "", fmt.Errorf("managedCompose: volume discovery failed")
	}
	volumeNames := map[string]bool{}
	for _, name := range strings.Fields(existing) {
		volumeNames[name] = true
	}
	backing := map[string][]string{}
	unresolvedVolumes := map[string]bool{}
	drivers := map[string]string{}
	needed := map[string]bool{}
	for _, svc := range cfg.Services {
		for _, v := range svc.Volumes {
			if v.Type == "volume" && v.Source != "" {
				needed[strings.TrimPrefix(volumeID(v.Type, v.Source), "volume:")] = true
			}
		}
	}
	for _, m := range mounts {
		if strings.HasPrefix(m, "volume:") {
			needed[strings.TrimPrefix(m, "volume:")] = true
		}
	}
	for name := range needed {
		if !volumeNames[name] {
			continue
		}
		out, err := r.run(ctx, "volume", "inspect", "--format", `{"mountpoint":{{json .Mountpoint}},"device":{{json (index .Options "device")}},"driver":{{json .Driver}}}`, name)
		if err != nil {
			unresolvedVolumes["volume:"+name] = true
			continue
		}
		var v struct{ Mountpoint, Device, Driver string }
		if json.Unmarshal([]byte(out), &v) != nil || v.Driver == "" || (v.Driver == "local" && v.Mountpoint == "") {
			unresolvedVolumes["volume:"+name] = true
			continue
		}
		key := "volume:" + name
		drivers[key] = v.Driver
		if v.Device != "" && !filepath.IsAbs(v.Device) {
			backing[key] = append(backing[key], "device:"+v.Driver+":"+v.Device)
		}
		for _, p := range []string{v.Mountpoint, v.Device} {
			if filepath.IsAbs(p) {
				backing[key] = append(backing[key], mountIdentity("bind", p))
			}
		}
	}
	for _, def := range cfg.Volumes {
		if drivers["volume:"+def.Name] == "" {
			drivers["volume:"+def.Name] = def.Driver
		}
	}
	originalMounts := append([]string(nil), mounts...)
	for key, def := range cfg.Volumes {
		device := def.DriverOpts["device"]
		if device != "" && !filepath.IsAbs(device) {
			driver := def.Driver
			if driver == "" {
				driver = "local"
			}
			backing[volumeID("volume", key)] = append(backing[volumeID("volume", key)], "device:"+driver+":"+device)
		}
	}
	protectedUnresolved := false
	for _, m := range originalMounts {
		mounts = append(mounts, backing[m]...)
		protectedUnresolved = protectedUnresolved || m == "invalid:" || unresolvedVolumes[m]
		for _, b := range backing[m] {
			protectedUnresolved = protectedUnresolved || b == "invalid:"
		}
	}
	for name, svc := range cfg.Services {
		if containers[svc.ContainerName] {
			blocked[name] = true
		}
		for _, v := range svc.Volumes {
			if v.Source == "" {
				continue
			}
			id := volumeID(v.Type, v.Source)
			if (unresolvedVolumes[id] && len(mounts) > 0) || protectedUnresolved {
				blocked[name] = true
			}
			if protectedIdentity(v.Source) || protectedIdentity(id) {
				blocked[name] = true
			}
			for _, p := range mounts {
				if overlap(id, p) {
					blocked[name] = true
				}
			}
			// Opaque plugins can alias within the same driver. Only consider
			// ambiguity when a protected volume actually uses that driver.
			driver := drivers[id]
			if def, ok := cfg.Volumes[v.Source]; ok && driver == "" {
				driver = def.Driver
			}
			if driver != "" && driver != "local" {
				for _, p := range originalMounts {
					if drivers[p] == driver {
						blocked[name] = true
					}
				}
			}
			for _, b := range backing[id] {
				if b == "invalid:" {
					if len(mounts) > 0 {
						blocked[name] = true
					}
					continue
				}
				if protectedIdentity(b) {
					blocked[name] = true
				}
				for _, p := range mounts {
					if overlap(b, p) {
						blocked[name] = true
					}
				}
			}

			if v.Type == "volume" {
				if def, ok := cfg.Volumes[v.Source]; ok && filepath.IsAbs(def.DriverOpts["device"]) {
					device := mountIdentity("bind", def.DriverOpts["device"])
					if device == "invalid:" {
						if len(mounts) > 0 {
							blocked[name] = true
						}
						continue
					}
					if protectedIdentity(device) {
						blocked[name] = true
					}
					for _, p := range mounts {
						if overlap(device, p) {
							blocked[name] = true
						}
					}
				}
			}

			if id == "invalid:" {
				if len(mounts) > 0 {
					blocked[name] = true
				}
				continue
			}
		}
	}
	// Resolve external references by name/ID and mounts rather than excluding
	// every container namespace. A failed readback is ambiguous only when there
	// are known protected resources it could reference.
	externalBlocked := func(ref string, volumes bool) bool {
		ref = strings.SplitN(strings.TrimPrefix(ref, "container:"), ":", 2)[0]
		if containers[ref] || protectedIdentity(ref) {
			return true
		}
		out, err := r.run(ctx, "inspect", "--format", `{"name":{{json .Name}},"service":{{json (index .Config.Labels "com.docker.compose.service")}},"mounts":{{json .Mounts}}}`, ref)
		var c struct {
			Name, Service string
			Mounts        []struct{ Type, Source, Name string }
		}
		if err != nil || json.Unmarshal([]byte(out), &c) != nil || c.Name == "" {
			return len(containers) > 0 || len(mounts) > 0
		}
		if containers[strings.TrimPrefix(c.Name, "/")] || protectedIdentity(c.Name) || ProtectedService(c.Service) {
			return true
		}
		if volumes {
			for _, m := range c.Mounts {
				ids := []string{mountIdentity("bind", m.Source)}
				if m.Type == "volume" {
					ids = append(ids, "volume:"+m.Name)
				}
				for _, id := range ids {
					if protectedIdentity(id) || (id == "invalid:" && len(mounts) > 0) {
						return true
					}
					for _, p := range mounts {
						if overlap(id, p) {
							return true
						}
					}
				}
			}
		}
		return false
	}
	// Closure includes Compose implicit dependencies as well as depends_on.
	deps := map[string][]string{}
	for name, svc := range cfg.Services {
		for dep := range svc.DependsOn {
			deps[name] = append(deps[name], dep)
		}
		for _, dep := range svc.Links {
			deps[name] = append(deps[name], strings.SplitN(dep, ":", 2)[0])
		}
		for _, dep := range svc.VolumesFrom {
			if strings.HasPrefix(dep, "container:") {
				blocked[name] = blocked[name] || externalBlocked(dep, true)
				continue
			}
			deps[name] = append(deps[name], strings.SplitN(dep, ":", 2)[0])
		}
		for _, mode := range []string{svc.NetworkMode, svc.IPC, svc.PID} {
			if strings.HasPrefix(mode, "service:") {
				deps[name] = append(deps[name], strings.TrimPrefix(mode, "service:"))
			}
			if strings.HasPrefix(mode, "container:") {
				blocked[name] = blocked[name] || externalBlocked(mode, false)
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for name, ds := range deps {
			for _, dep := range ds {
				if _, ok := cfg.Services[dep]; !ok {
					return "", fmt.Errorf("managedCompose: unresolved dependency")
				}
				if blocked[dep] && !blocked[name] {
					blocked[name] = true
					changed = true
				}
			}
		}
	}
	r.exclusionMu.Lock()
	r.excluded = make(map[string]bool)
	for name, svc := range cfg.Services {
		r.excluded[name] = blocked[name] || (len(requested) == 0 && len(svc.Profiles) > 0)
	}
	r.exclusionMu.Unlock()
	targets := append([]string(nil), requested...)
	if len(targets) == 0 {
		for name := range cfg.Services {
			if !blocked[name] && len(cfg.Services[name].Profiles) == 0 {
				targets = append(targets, name)
			}
		}
		sort.Strings(targets)
	}
	for _, name := range targets {
		if _, ok := cfg.Services[name]; !ok {
			return "", fmt.Errorf("managedCompose: unknown target")
		}
		if blocked[name] {
			return "", fmt.Errorf("%w: %q", ErrProtectedTarget, name)
		}
	}
	if len(targets) == 0 {
		return "no tinyserve-managed targets", nil
	}
	if err := CheckTargets(targets); err != nil {
		return "", err
	}
	// Compose can reconcile top-level volumes independently of target
	// selection. Never hand it a blocked service or an unused volume.
	services, _ := document["services"].(map[string]any)
	volumes, _ := document["volumes"].(map[string]any)
	used := map[string]bool{}
	for name, svc := range cfg.Services {
		if blocked[name] {
			delete(services, name)
			continue
		}
		for _, mount := range svc.Volumes {
			if mount.Type == "volume" {
				used[mount.Source] = true
			}
		}
	}
	for key := range volumes {
		if !used[key] {
			delete(volumes, key)
		}
	}
	f, err := os.CreateTemp(filepath.Dir(source), ".managed-compose-*.json")
	if err != nil {
		return "", fmt.Errorf("managedCompose: create snapshot: %w", err)
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(document); err != nil {
		f.Close()
		return "", err
	}
	if err = f.Close(); err != nil {
		return "", err
	}
	args := []string{"compose", "--env-file", os.DevNull, "-f", f.Name(), "--project-name", cfg.Name, operation}
	if operation == "up" {
		args = append(args, "-d")
	}
	args = append(args, targets...)
	return r.run(ctx, args...)
}
