package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/shirou/gopsutil/v3/mem"
	"tinyserve/internal/auth"
	"tinyserve/internal/cloudflare"
	"tinyserve/internal/docker"
	"tinyserve/internal/generate"
	"tinyserve/internal/state"
	"tinyserve/internal/validate"
	"tinyserve/internal/version"
)

type Handler struct {
	firstFiles     firstFiles
	BrewEpoch      *BrewEpoch
	lifecycleMu    sync.Mutex
	queue          *protectedQueue
	adminHash      string
	Store          state.Store
	GeneratedRoot  string
	BackupsDir     string
	StatePath      string
	CloudflaredDir string
	AccessLogs     *AccessLogs
	StartedAt      time.Time
}

func NewHandler(store state.Store, generatedRoot, backupsDir, statePath, cloudflaredDir string) *Handler {
	return &Handler{
		Store:          store,
		GeneratedRoot:  generatedRoot,
		BackupsDir:     backupsDir,
		StatePath:      statePath,
		CloudflaredDir: cloudflaredDir,
		StartedAt:      time.Now(),
	}
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux, browserAuth *BrowserAuthMiddleware) {
	mux.HandleFunc(maintenancePath, h.maintenance)
	mux.HandleFunc("/status", h.handleStatus)
	mux.HandleFunc("/version", h.handleVersion)
	mux.HandleFunc("/services", h.handleServices)
	mux.HandleFunc("/services/", h.handleServiceByName) // DELETE /services/{name}
	mux.HandleFunc("/deploy", h.handleDeploy)
	mux.HandleFunc("/rollback", h.handleRollback)
	mux.HandleFunc("/logs", h.handleLogs)
	mux.HandleFunc("/init", h.handleInit)
	mux.HandleFunc("/init/token", h.handleInitToken)
	mux.HandleFunc("/health", h.handleHealth)

	mux.HandleFunc("/tokens", h.handleTokens)
	mux.HandleFunc("/tokens/", h.handleTokenByID)

	mux.HandleFunc("/remote/enable", h.handleRemoteEnable)
	mux.HandleFunc("/remote/disable", h.handleRemoteDisable)
	mux.HandleFunc("/remote/auth", h.handleRemoteAuth)

	mux.Handle("/me", browserAuth.Wrap(http.HandlerFunc(h.handleMe)))
}

func (h *Handler) handleMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	user := auth.BrowserUserFromContext(r.Context())
	if user == nil {
		writeJSON(w, map[string]any{"authenticated": false})
		return
	}

	writeJSON(w, map[string]any{
		"authenticated": true,
		"email":         user.Email,
		"name":          user.Name,
		"id":            user.ID,
		"provider":      user.Provider,
	})
}

func (h *Handler) handleServicesWithAuth(authMw *AuthMiddleware) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			authMw.RequireToken(h.handleServices)(w, r)
		} else {
			h.handleServices(w, r)
		}
	}
}

type serviceResponse struct {
	state.Service
	Cloudflare bool   `json:"cloudflare,omitempty"`
	DataBytes  *int64 `json:"data_bytes,omitempty"`
}

func (h *Handler) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	setNoCache(w)
	st, err := h.Store.Load(r.Context())
	if err != nil {
		http.Error(w, fmt.Sprintf("load state: %v", err), http.StatusInternalServerError)
		return
	}

	statusMap, _ := h.containerStatus(r.Context())
	proxy := summarizeContainer(statusMap["traefik"])
	tunnel := summarizeContainer(statusMap["cloudflared"])
	status := "ok"
	var statusDetail string
	if composeExists(h.currentDir()) && !containerHealthy(statusMap["traefik"]) {
		status = "degraded"
		statusDetail = "Traefik not running"
	}

	var tunnelConfig map[string]any
	if st.Settings.Tunnel.TunnelID != "" {
		tunnelConfig = map[string]any{
			"id":     st.Settings.Tunnel.TunnelID,
			"name":   st.Settings.Tunnel.TunnelName,
			"domain": st.Settings.DefaultDomain,
		}
	}

	resp := map[string]any{
		"status":               status,
		"version":              version.Version,
		"lifecycle_exception":  map[string]any{"service": docker.ManagedComposeService, "mode": "managedCompose", "policy_version": docker.LifecyclePolicyVersion, "automatic_up_excluded": true},
		"service_count":        len(st.Services),
		"updated_at":           st.UpdatedAt.Format(time.RFC3339),
		"proxy":                proxy,
		"tunnel":               tunnel,
		"tunnel_config":        tunnelConfig,
		"has_cloudflare_token": st.Settings.CloudflareAPIToken != "",
		"uptime_seconds":       int(time.Since(h.StartedAt).Seconds()),
	}
	if statusDetail != "" {
		resp["status_detail"] = statusDetail
	}
	if freeBytes, err := freeDiskSpace("/"); err == nil {
		resp["free_disk_bytes"] = freeBytes
	}
	if cpuPercent, err := hostCPUPercent(); err == nil {
		resp["cpu_percent"] = cpuPercent
	}
	if total, used, usedPercent, err := hostMemoryUsage(); err == nil {
		resp["memory_total_bytes"] = total
		resp["memory_used_bytes"] = used
		resp["memory_used_percent"] = usedPercent
	}
	writeJSON(w, resp)
}

func (h *Handler) handleServices(w http.ResponseWriter, r *http.Request) {
	setNoCache(w)
	switch r.Method {
	case http.MethodGet:
		st, err := h.Store.Load(r.Context())
		if err != nil {
			http.Error(w, fmt.Sprintf("load state: %v", err), http.StatusInternalServerError)
			return
		}
		statusMap, _ := h.containerStatus(r.Context())
		withData := parseBoolQuery(r.URL.Query().Get("data"))
		if withData && len(st.Services) > 10 {
			withData = false
		}
		dataRoot := ""
		if withData {
			dataRoot = h.dataRoot()
			if dataRoot == "" {
				log.Printf("services: data root unavailable; skipping data usage")
				withData = false
			}
		}
		services := make([]serviceResponse, 0, len(st.Services))
		for _, svc := range st.Services {
			c := svc
			if cs, ok := statusMap[sanitizeName(svc.Name)]; ok {
				c.Status = describeStatus(cs)
				if cs.StartedAt != nil {
					c.UptimeSeconds = int(time.Since(*cs.StartedAt).Seconds())
				}
			} else if c.Status == "" {
				c.Status = "unknown"
			}
			var dataBytes *int64
			if withData {
				root := filepath.Join(dataRoot, "services", c.Name)
				if bytes, err := dirSizeBytes(root); err != nil {
					log.Printf("services: data usage for %s: %v", c.Name, err)
				} else {
					dataBytes = &bytes
				}
			}
			services = append(services, serviceResponse{
				Service:    c,
				Cloudflare: serviceCloudflareEnabled(st, c),
				DataBytes:  dataBytes,
			})
		}
		writeJSON(w, services)
	case http.MethodPost:
		h.handleAddService(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (h *Handler) handleServicesReadOnly(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	h.handleServices(w, r)
}

// Exported wrappers for UI-only mux in tinyserved.
func (h *Handler) HandleStatus(w http.ResponseWriter, r *http.Request) {
	h.handleStatus(w, r)
}

func (h *Handler) HandleServicesReadOnly(w http.ResponseWriter, r *http.Request) {
	h.handleServicesReadOnly(w, r)
}

func (h *Handler) HandleServiceActions(w http.ResponseWriter, r *http.Request) {
	h.handleServiceActionReadOnly(w, r)
}

func (h *Handler) HandleMe(w http.ResponseWriter, r *http.Request) {
	h.handleMe(w, r)
}

func (h *Handler) HandleLogsReadOnly(w http.ResponseWriter, r *http.Request) {
	h.handleLogs(w, r)
}

func (h *Handler) HandleWebhookDeploy(w http.ResponseWriter, r *http.Request) {
	held, ok := h.beginMutation(w)
	if !ok {
		return
	}
	defer h.lifecycleMu.Unlock()

	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	serviceName, err := parseWebhookService(r.URL.Path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if denyManagedService(w, held, serviceName) {
		return
	}
	matchedToken, status, msg := h.requireWebhookToken(r)
	if status != 0 {
		http.Error(w, msg, status)
		return
	}

	if !isTokenAllowedForService(matchedToken, serviceName) {
		http.Error(w, "token not authorized for this service", http.StatusForbidden)
		return
	}

	timeout := 60 * time.Second
	if q := r.URL.Query().Get("timeout"); q != "" {
		if seconds, err := strconv.Atoi(q); err == nil && seconds > 0 {
			timeout = time.Duration(seconds) * time.Second
		} else {
			http.Error(w, "invalid timeout", http.StatusBadRequest)
			return
		}
	}

	ctx := r.Context()
	st, err := h.Store.Load(ctx)
	if err != nil {
		http.Error(w, fmt.Sprintf("load state: %v", err), http.StatusInternalServerError)
		return
	}

	serviceIdx := -1
	for i, svc := range st.Services {
		if strings.EqualFold(svc.Name, serviceName) {
			serviceIdx = i
			break
		}
	}
	if serviceIdx == -1 {
		http.Error(w, "service not found", http.StatusNotFound)
		return
	}
	if !st.Services[serviceIdx].Enabled {
		http.Error(w, "service disabled", http.StatusBadRequest)
		return
	}

	target := sanitizeName(st.Services[serviceIdx].Name)
	if err := h.applyConfig(ctx, st, []string{target}, timeout); err != nil {
		if held && errors.Is(err, docker.ErrProtectedTarget) {
			w.WriteHeader(http.StatusLocked)
			return
		}
		http.Error(w, fmt.Sprintf("deploy failed: %v", err), http.StatusInternalServerError)
		return
	}

	now := time.Now().UTC()
	st.Services[serviceIdx].LastDeploy = &now
	if err := h.Store.Save(ctx, st); err != nil {
		http.Error(w, fmt.Sprintf("save state: %v", err), http.StatusInternalServerError)
		return
	}

	writeJSON(w, map[string]any{
		"status":  "deployed",
		"service": st.Services[serviceIdx].Name,
		"time":    now.Format(time.RFC3339),
	})
}

type addServiceRequest struct {
	ID           string                    `json:"id,omitempty"`
	Name         string                    `json:"name"`
	Type         string                    `json:"type,omitempty"`
	Image        string                    `json:"image"`
	InternalPort int                       `json:"internal_port"`
	Hostnames    []string                  `json:"hostnames,omitempty"`
	Env          map[string]string         `json:"env,omitempty"`
	Volumes      []string                  `json:"volumes,omitempty"`
	Command      []string                  `json:"command,omitempty"`
	Entrypoint   []string                  `json:"entrypoint,omitempty"`
	Healthcheck  *state.ServiceHealthcheck `json:"healthcheck,omitempty"`
	Resources    state.ServiceResources    `json:"resources"`
	Enabled      *bool                     `json:"enabled,omitempty"`
	Cloudflare   bool                      `json:"cloudflare,omitempty"` // If true, setup DNS for auto-generated hostname
	AutoVolumes  bool                      `json:"auto_volumes,omitempty"`
}

type purgeCacheRequest struct {
	PurgeEverything bool     `json:"purge_everything,omitempty"`
	Files           []string `json:"files,omitempty"`
}

func (h *Handler) handleAddService(w http.ResponseWriter, r *http.Request) {
	held, ok := h.beginMutation(w)
	if !ok {
		return
	}
	defer h.lifecycleMu.Unlock()

	var payload addServiceRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&payload); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}

	svc := state.Service{
		ID:           payload.ID,
		Name:         strings.TrimSpace(payload.Name),
		Type:         payload.Type,
		Image:        strings.TrimSpace(payload.Image),
		InternalPort: payload.InternalPort,
		Hostnames:    payload.Hostnames,
		Env:          payload.Env,
		Volumes:      payload.Volumes,
		Command:      payload.Command,
		Entrypoint:   payload.Entrypoint,
		Healthcheck:  payload.Healthcheck,
		Resources:    payload.Resources,
	}
	if payload.Enabled != nil {
		svc.Enabled = *payload.Enabled
	} else {
		svc.Enabled = true
	}

	if svc.Image == "" {
		http.Error(w, "image is required", http.StatusBadRequest)
		return
	}

	// Derive name from image if not specified
	if svc.Name == "" {
		svc.Name = nameFromImage(svc.Image)
	}

	if denyManagedService(w, held, svc.Name) {
		return
	}
	// Load state early to access default_domain for auto-hostname generation
	ctx := r.Context()
	st, err := h.Store.Load(ctx)
	if err != nil {
		http.Error(w, fmt.Sprintf("load state: %v", err), http.StatusInternalServerError)
		return
	}

	// Auto-generate hostname if no hostname provided and default_domain is configured
	if len(svc.Hostnames) == 0 && st.Settings.DefaultDomain != "" {
		autoHostname := fmt.Sprintf("%s.%s", sanitizeName(svc.Name), st.Settings.DefaultDomain)
		svc.Hostnames = []string{autoHostname}
		log.Printf("add service: auto-generated hostname %q", autoHostname)
	}

	// Validate service name
	if err := validate.ServiceName(svc.Name); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Validate image name
	if err := validate.ImageName(svc.Image); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Validate hostnames
	for _, hostname := range svc.Hostnames {
		if err := validate.Hostname(hostname); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	// Validate environment variables
	for key, value := range svc.Env {
		if err := validate.EnvKey(key); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := validate.EnvValue(value); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	// Validate volumes
	for _, volume := range svc.Volumes {
		if err := validate.VolumePath(volume); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	if err := validate.CommandArgs("command", svc.Command); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := validate.CommandArgs("entrypoint", svc.Entrypoint); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Validate healthcheck
	if svc.Healthcheck != nil {
		if err := validate.HealthcheckCommand(svc.Healthcheck.Command); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	if held && h.denyRegistryMutation(ctx, w, st, -1, svc) {
		return
	}
	// Auto-detect port and volumes from image when requested
	needPort := svc.InternalPort == 0
	needAutoVolumes := payload.AutoVolumes && len(svc.Volumes) == 0
	if needPort || needAutoVolumes {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()

		// Pull image first to ensure it's available locally
		if err := docker.PullImage(ctx, svc.Image); err != nil {
			if needPort {
				http.Error(w, fmt.Sprintf("failed to pull image for port detection: %v", err), http.StatusBadRequest)
				return
			}
			log.Printf("add service: auto volume detection skipped (pull failed): %v", err)
		} else {
			if needPort {
				port, err := docker.InspectImagePort(ctx, svc.Image)
				if err != nil {
					http.Error(w, fmt.Sprintf("failed to detect port from image: %v", err), http.StatusBadRequest)
					return
				}
				if port == 0 {
					port = 80 // Default to 80 if no EXPOSE directive found
				}
				svc.InternalPort = port
			}

			if needAutoVolumes {
				volumePaths, err := docker.InspectImageVolumes(ctx, svc.Image)
				if err != nil {
					log.Printf("add service: auto volume detection failed: %v", err)
				} else {
					autoVolumes := h.autoVolumesForService(svc.Name, volumePaths)
					if len(autoVolumes) > 0 {
						svc.Volumes = autoVolumes
						if held && h.denyRegistryMutation(ctx, w, st, -1, svc) {
							return
						}
						for _, mount := range autoVolumes {
							host, _, _ := strings.Cut(mount, ":")
							if err := os.MkdirAll(host, 0700); err != nil {
								http.Error(w, "create auto volume", 500)
								return
							}
						}
					}
				}
			}
		}
	}

	// Validate port
	if err := validate.Port(svc.InternalPort); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if svc.Type == "" {
		svc.Type = state.ServiceTypeRegistryImage
	}
	if svc.Resources.MemoryLimitMB == 0 {
		svc.Resources.MemoryLimitMB = 256
	}
	if svc.Enabled == false {
		svc.Enabled = true
	}
	if svc.ID == "" {
		svc.ID = fmt.Sprintf("%s-%d", sanitizeName(svc.Name), time.Now().Unix())
	}

	// If --cloudflare flag is set and we have auto-generated hostname, setup DNS
	if payload.Cloudflare && len(svc.Hostnames) > 0 {
		if st.Settings.CloudflareAPIToken == "" || st.Settings.Tunnel.TunnelID == "" {
			http.Error(w, "cloudflare tunnel not initialized; run tinyserve init first", http.StatusBadRequest)
			return
		}

		cfClient := cloudflare.NewClient(st.Settings.CloudflareAPIToken)
		target := fmt.Sprintf("%s.cfargotunnel.com", st.Settings.Tunnel.TunnelID)

		for _, hostname := range svc.Hostnames {
			log.Printf("add service: looking up Cloudflare zone for %q", hostname)
			zoneID, err := cfClient.GetZoneID(ctx, hostname)
			if err != nil {
				http.Error(w, fmt.Sprintf("get zone ID for %s: %v", hostname, err), http.StatusBadRequest)
				return
			}

			log.Printf("add service: ensuring CNAME %q -> %q", hostname, target)
			if err := cfClient.EnsureCNAME(ctx, zoneID, hostname, target, true); err != nil {
				http.Error(w, fmt.Sprintf("configure DNS for %s: %v", hostname, err), http.StatusInternalServerError)
				return
			}
		}
		log.Printf("add service: Cloudflare DNS configured for %v", svc.Hostnames)
	}

	for _, existing := range st.Services {
		if strings.EqualFold(existing.Name, svc.Name) {
			http.Error(w, "service name already exists", http.StatusConflict)
			return
		}
		// Check for hostname collisions
		for _, existingHost := range existing.Hostnames {
			for _, newHost := range svc.Hostnames {
				if strings.EqualFold(existingHost, newHost) {
					http.Error(w, fmt.Sprintf("hostname %q already used by service %q", newHost, existing.Name), http.StatusConflict)
					return
				}
			}
		}
	}

	st.Services = append(st.Services, svc)
	if err := h.Store.Save(ctx, st); err != nil {
		http.Error(w, fmt.Sprintf("save state: %v", err), http.StatusInternalServerError)
		return
	}
	writeJSON(w, svc)
}

func (h *Handler) handleServiceByName(w http.ResponseWriter, r *http.Request) {
	// Extract service name from path: /services/{name}
	raw := strings.TrimPrefix(r.URL.Path, "/services/")
	if raw == "" {
		http.Error(w, "service name required", http.StatusBadRequest)
		return
	}

	parts := strings.SplitN(raw, "/", 2)
	name := parts[0]
	if name == "" {
		http.Error(w, "service name required", http.StatusBadRequest)
		return
	}
	if len(parts) > 1 {
		switch parts[1] {
		case "purge-cache":
			h.handlePurgeCache(w, r, name)
			return
		default:
			http.Error(w, "unknown service action", http.StatusNotFound)
			return
		}
	}

	switch r.Method {
	case http.MethodGet:
		h.handleGetService(w, r, name)
	case http.MethodPut:
		h.handleUpdateService(w, r, name)
	case http.MethodDelete:
		h.handleDeleteService(w, r, name)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (h *Handler) handleServiceActionReadOnly(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimPrefix(r.URL.Path, "/services/")
	if raw == "" {
		http.Error(w, "service name required", http.StatusBadRequest)
		return
	}

	parts := strings.SplitN(raw, "/", 2)
	if len(parts) != 2 || parts[0] == "" {
		http.Error(w, "invalid service action", http.StatusNotFound)
		return
	}
	if parts[1] != "purge-cache" {
		http.Error(w, "unknown service action", http.StatusNotFound)
		return
	}
	h.handlePurgeCache(w, r, parts[0])
}

func (h *Handler) handleGetService(w http.ResponseWriter, r *http.Request, name string) {
	ctx := r.Context()
	st, err := h.Store.Load(ctx)
	if err != nil {
		http.Error(w, fmt.Sprintf("load state: %v", err), http.StatusInternalServerError)
		return
	}

	for _, svc := range st.Services {
		if strings.EqualFold(svc.Name, name) {
			writeJSON(w, svc)
			return
		}
	}
	http.Error(w, fmt.Sprintf("service %q not found", name), http.StatusNotFound)
}

func (h *Handler) handleUpdateService(w http.ResponseWriter, r *http.Request, name string) {
	held, ok := h.beginMutation(w)
	if !ok {
		return
	}
	defer h.lifecycleMu.Unlock()

	if denyManagedService(w, held, name) {
		return
	}
	ctx := r.Context()
	st, err := h.Store.Load(ctx)
	if err != nil {
		http.Error(w, fmt.Sprintf("load state: %v", err), http.StatusInternalServerError)
		return
	}

	serviceIdx := -1
	for i, svc := range st.Services {
		if strings.EqualFold(svc.Name, name) {
			serviceIdx = i
			break
		}
	}
	if serviceIdx == -1 {
		http.Error(w, fmt.Sprintf("service %q not found", name), http.StatusNotFound)
		return
	}

	var updated state.Service
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&updated); err != nil {
		http.Error(w, fmt.Sprintf("invalid JSON: %v", err), http.StatusBadRequest)
		return
	}

	// Preserve immutable fields
	updated.ID = st.Services[serviceIdx].ID
	updated.LastDeploy = st.Services[serviceIdx].LastDeploy

	if denyManagedService(w, held, updated.Name) {
		return
	}
	// Validate required fields
	if updated.Name == "" {
		updated.Name = st.Services[serviceIdx].Name
	}
	if updated.Image == "" {
		http.Error(w, "image is required", http.StatusBadRequest)
		return
	}
	if updated.InternalPort == 0 {
		http.Error(w, "internal_port is required", http.StatusBadRequest)
		return
	}
	if err := validate.CommandArgs("command", updated.Command); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := validate.CommandArgs("entrypoint", updated.Entrypoint); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if held {
		if validate.ServiceName(updated.Name) != nil || validate.ImageName(updated.Image) != nil {
			http.Error(w, "invalid service or image", http.StatusBadRequest)
			return
		}
		for _, volume := range updated.Volumes {
			if err := validate.VolumePath(volume); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		if h.denyRegistryMutation(ctx, w, st, serviceIdx, st.Services[serviceIdx]) || h.denyRegistryMutation(ctx, w, st, serviceIdx, updated) {
			return
		}
	}
	st.Services[serviceIdx] = updated
	if err := h.Store.Save(ctx, st); err != nil {
		http.Error(w, fmt.Sprintf("save state: %v", err), http.StatusInternalServerError)
		return
	}

	writeJSON(w, updated)
}

func (h *Handler) handlePurgeCache(w http.ResponseWriter, r *http.Request, name string) {
	held, ok := h.beginMutation(w)
	if !ok {
		return
	}
	defer h.lifecycleMu.Unlock()
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if denyManagedService(w, held, name) {
		return
	}
	ctx := r.Context()
	st, err := h.Store.Load(ctx)
	if err != nil {
		http.Error(w, fmt.Sprintf("load state: %v", err), http.StatusInternalServerError)
		return
	}

	var svc *state.Service
	for i := range st.Services {
		if strings.EqualFold(st.Services[i].Name, name) {
			if held && h.denyRegistryMutation(ctx, w, st, i, st.Services[i]) {
				return
			}
			svc = &st.Services[i]
			break
		}
	}
	if svc == nil {
		http.Error(w, fmt.Sprintf("service %q not found", name), http.StatusNotFound)
		return
	}
	if st.Settings.CloudflareAPIToken == "" {
		http.Error(w, "cloudflare api token not configured", http.StatusBadRequest)
		return
	}

	hostnames := filterCloudflareHostnames(svc.Hostnames)
	if len(hostnames) == 0 {
		http.Error(w, "service has no cloudflare hostnames", http.StatusBadRequest)
		return
	}

	var req purgeCacheRequest
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil && err != io.EOF {
			http.Error(w, fmt.Sprintf("invalid JSON: %v", err), http.StatusBadRequest)
			return
		}
	}
	if req.PurgeEverything && len(req.Files) > 0 {
		http.Error(w, "purge_everything and files are mutually exclusive", http.StatusBadRequest)
		return
	}
	if !req.PurgeEverything && len(req.Files) == 0 {
		http.Error(w, "provide files or set purge_everything", http.StatusBadRequest)
		return
	}

	cfClient := cloudflare.NewClient(st.Settings.CloudflareAPIToken)
	if err := purgeCacheForHostnames(ctx, cfClient, hostnames, req); err != nil {
		http.Error(w, fmt.Sprintf("purge cache: %v", err), http.StatusInternalServerError)
		return
	}

	writeJSON(w, map[string]any{
		"status":    "purged",
		"service":   svc.Name,
		"files":     req.Files,
		"hostnames": hostnames,
	})
}

func (h *Handler) handleDeleteService(w http.ResponseWriter, r *http.Request, name string) {
	held, ok := h.beginMutation(w)
	if !ok {
		return
	}
	defer h.lifecycleMu.Unlock()

	if denyManagedService(w, held, name) {
		return
	}
	ctx := r.Context()
	st, err := h.Store.Load(ctx)
	if err != nil {
		http.Error(w, fmt.Sprintf("load state: %v", err), http.StatusInternalServerError)
		return
	}

	// Find and remove the service
	found := false
	var newServices []state.Service
	for i, svc := range st.Services {
		if strings.EqualFold(svc.Name, name) {
			if held && h.denyRegistryMutation(ctx, w, st, i, svc) {
				return
			}
			found = true
			continue // skip this one
		}
		newServices = append(newServices, svc)
	}

	if !found {
		http.Error(w, fmt.Sprintf("service %q not found", name), http.StatusNotFound)
		return
	}

	st.Services = newServices
	if err := h.Store.Save(ctx, st); err != nil {
		http.Error(w, fmt.Sprintf("save state: %v", err), http.StatusInternalServerError)
		return
	}

	writeJSON(w, map[string]any{"status": "removed", "name": name})
}

type deployRequest struct {
	Service   string   `json:"service,omitempty"`
	Services  []string `json:"services,omitempty"`
	TimeoutMs int      `json:"timeout_ms,omitempty"` // health check timeout in milliseconds, default 60000
}

func (h *Handler) handleDeploy(w http.ResponseWriter, r *http.Request) {
	held, ok := h.beginMutation(w)
	if !ok {
		return
	}
	defer h.lifecycleMu.Unlock()

	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	start := time.Now()
	var req deployRequest
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil && err != io.EOF {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
	}

	if denyManagedService(w, held, req.Service) {
		return
	}
	for _, name := range req.Services {
		if denyManagedService(w, held, name) {
			return
		}
	}
	if err := docker.CheckTargets(req.Services); err != nil {
		http.Error(w, "invalid service targets", http.StatusBadRequest)
		return
	}
	// Default timeout: 60 seconds
	timeout := 60 * time.Second
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
	}
	log.Printf("deploy: request received (service=%q services=%v timeout=%s)", req.Service, req.Services, timeout)

	ctx := r.Context()
	st, err := h.Store.Load(ctx)
	if err != nil {
		http.Error(w, fmt.Sprintf("load state: %v", err), http.StatusInternalServerError)
		return
	}

	// Generate staging config from full state.
	log.Printf("deploy: generating config")
	out, err := generate.GenerateBaseFiles(ctx, st, h.GeneratedRoot)
	if err != nil {
		http.Error(w, fmt.Sprintf("generate: %v", err), http.StatusInternalServerError)
		return
	}

	defer os.RemoveAll(out.StagingDir)
	runner := docker.NewRunner(out.StagingDir)
	targets := []string{}
	if len(req.Services) > 0 {
		for _, svc := range req.Services {
			if svc == "" {
				continue
			}
			targets = append(targets, sanitizeName(svc))
		}
	} else if req.Service != "" {
		targets = append(targets, sanitizeName(req.Service))
	}
	log.Printf("deploy: targets=%v", targets)

	log.Printf("deploy: docker pull start")
	pullOutput := ""
	if out, err := runner.Pull(ctx, targets...); err != nil {
		if held && errors.Is(err, docker.ErrProtectedTarget) {
			w.WriteHeader(http.StatusLocked)
			return
		}
		log.Printf("deploy: docker pull failed: %v", err)
		http.Error(w, fmt.Sprintf("docker pull: %v", err), http.StatusInternalServerError)
		return
	} else {
		pullOutput = strings.TrimSpace(out)
	}
	log.Printf("deploy: docker pull complete")

	// Backup current state and config before applying changes
	ts := time.Now().UTC().Format("20060102-150405.000000000")
	if err := h.backupState(ts); err != nil {
		http.Error(w, fmt.Sprintf("backup state: %v", err), http.StatusInternalServerError)
		return
	}
	if err := h.backupCurrentConfig(ts); err != nil {
		http.Error(w, fmt.Sprintf("backup config: %v", err), http.StatusInternalServerError)
		return
	}

	// Start containers
	log.Printf("deploy: docker up start")
	if _, err := runner.Up(ctx, targets...); err != nil {
		if held && errors.Is(err, docker.ErrProtectedTarget) {
			w.WriteHeader(http.StatusLocked)
			return
		}
		http.Error(w, fmt.Sprintf("docker up: %v", err), http.StatusInternalServerError)
		return
	}
	log.Printf("deploy: docker up complete")

	// Wait for services to become healthy
	log.Printf("deploy: wait healthy start")
	if err := runner.WaitHealthy(ctx, targets, timeout); err != nil {
		// Health check failed - rollback to previous config
		rollbackErr := h.rollbackFromBackup(ctx, ts)
		if rollbackErr != nil {
			http.Error(w, fmt.Sprintf("health check failed: %v; rollback also failed: %v", err, rollbackErr), http.StatusInternalServerError)
			return
		}
		http.Error(w, fmt.Sprintf("health check failed, rolled back: %v", err), http.StatusInternalServerError)
		return
	}
	log.Printf("deploy: wait healthy complete")

	// Health check passed - promote staging to current
	log.Printf("deploy: promote staging")
	if err := h.promote(out.StagingDir, ts); err != nil {
		http.Error(w, fmt.Sprintf("promote staging: %v", err), http.StatusInternalServerError)
		return
	}

	now := time.Now().UTC()
	// Use exactly the admitted services for both metadata and cache purges.
	var deployed []state.Service
	for i := range st.Services {
		svc := &st.Services[i]
		key := generate.ComposeServiceName(svc.Name)
		if !svc.Enabled || runner.Excluded(key) || (len(targets) > 0 && !slices.Contains(targets, key)) {
			continue
		}
		svc.LastDeploy = &now
		deployed = append(deployed, *svc)
	}
	if err := h.Store.Save(ctx, st); err != nil {
		http.Error(w, fmt.Sprintf("save state: %v", err), http.StatusInternalServerError)
		return
	}

	cachePurge := purgeCacheForServices(ctx, st, deployed)

	// Prune old backups
	maxBackups := st.Settings.MaxBackups
	if maxBackups == 0 {
		maxBackups = 10
	}
	_ = h.pruneBackups(maxBackups)

	resp := map[string]any{
		"status": "deployed",
		"time":   now.Format(time.RFC3339),
	}
	if cachePurge != nil {
		resp["cache_purge"] = cachePurge
	}
	if pullOutput != "" {
		resp["pull_output"] = pullOutput
		resp["pull_summary"] = summarizePullOutput(pullOutput)
	}
	writeJSON(w, resp)
	log.Printf("deploy: complete (duration=%s)", time.Since(start))
}

func (h *Handler) handleRollback(w http.ResponseWriter, r *http.Request) {
	if !h.beginGlobalMutation(w) {
		return
	}
	defer h.lifecycleMu.Unlock()

	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	target, err := h.latestBackup()
	if err != nil {
		http.Error(w, fmt.Sprintf("rollback: %v", err), http.StatusBadRequest)
		return
	}

	current := h.currentDir()
	tmpBackup := filepath.Join(h.BackupsDir, "backup-"+time.Now().UTC().Format("20060102-150405.000000000")+"-current")
	_ = os.RemoveAll(tmpBackup)
	if _, err := os.Stat(current); err == nil {
		_ = os.Rename(current, tmpBackup)
	}
	if err := os.Rename(target, current); err != nil {
		http.Error(w, fmt.Sprintf("restore backup: %v", err), http.StatusInternalServerError)
		return
	}

	runner := docker.NewRunner(current)
	if _, err := runner.Up(ctx); err != nil {
		http.Error(w, fmt.Sprintf("docker up after rollback: %v", err), http.StatusInternalServerError)
		return
	}

	stateBackup := h.latestStateBackup()
	if stateBackup != "" && h.StatePath != "" {
		_ = copyFile(stateBackup, h.StatePath)
	}

	writeJSON(w, map[string]any{"status": "rolled_back", "from": filepath.Base(target)})
}

func (h *Handler) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	service := r.URL.Query().Get("service")
	if service == "" {
		http.Error(w, "service is required", http.StatusBadRequest)
		return
	}
	tail := 200
	if t := r.URL.Query().Get("tail"); t != "" {
		if n, err := strconv.Atoi(t); err == nil {
			tail = n
		}
	}

	follow := r.URL.Query().Get("follow") == "1"
	if h.AccessLogs != nil {
		if buf := h.AccessLogs.Get(service); buf != nil {
			if follow {
				http.Error(w, "follow not supported for access logs", http.StatusBadRequest)
				return
			}
			lines := buf.Lines(tail)
			w.Header().Set("Content-Type", "text/plain")
			if len(lines) > 0 {
				_, _ = w.Write([]byte(strings.Join(lines, "\n") + "\n"))
			}
			return
		}
	}
	runner := docker.NewRunner(h.currentDir())

	if follow {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Transfer-Encoding", "chunked")
		w.Header().Set("X-Content-Type-Options", "nosniff")

		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming not supported", http.StatusInternalServerError)
			return
		}

		ctx := r.Context()
		pr, pw := io.Pipe()
		go func() {
			_ = runner.LogsFollow(ctx, sanitizeName(service), tail, pw)
			pw.Close()
		}()

		buf := make([]byte, 4096)
		for {
			n, err := pr.Read(buf)
			if n > 0 {
				w.Write(buf[:n])
				flusher.Flush()
			}
			if err != nil {
				break
			}
		}
		return
	}

	out, err := runner.Logs(r.Context(), sanitizeName(service), tail)
	if err != nil {
		http.Error(w, fmt.Sprintf("logs: %v", err), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	_, _ = w.Write([]byte(out))
}

type initRequest struct {
	Domain     string `json:"domain"`
	APIToken   string `json:"api_token"`
	TunnelName string `json:"tunnel_name"`
	AccountID  string `json:"account_id,omitempty"`
}

func (h *Handler) handleInit(w http.ResponseWriter, r *http.Request) {
	h.lifecycleMu.Lock()
	defer h.lifecycleMu.Unlock()
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req initRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}

	if req.APIToken == "" {
		http.Error(w, "api_token is required", http.StatusBadRequest)
		return
	}

	// Auto-generate tunnel name from hostname if not provided
	if req.TunnelName == "" {
		hostname, _ := os.Hostname()
		if hostname == "" {
			hostname = "tinyserve"
		}
		req.TunnelName = "tinyserve-" + hostname
	}

	ctx := r.Context()

	// Verify Docker is available
	if err := h.checkDocker(ctx); err != nil {
		http.Error(w, fmt.Sprintf("docker check failed: %v", err), http.StatusInternalServerError)
		return
	}

	// Create Cloudflare client
	cfClient := cloudflare.NewClient(req.APIToken)

	// Get account ID if not provided
	accountID := req.AccountID
	if accountID == "" {
		var err error
		accountID, err = cfClient.GetAccountID(ctx)
		if err != nil {
			http.Error(w, fmt.Sprintf("get account ID: %v", err), http.StatusBadRequest)
			return
		}
	}

	// Check if tunnel already exists
	existing, err := cfClient.FindTunnel(ctx, accountID, req.TunnelName)
	if err != nil {
		http.Error(w, fmt.Sprintf("find tunnel: %v", err), http.StatusInternalServerError)
		return
	}

	var tunnelID string
	var creds *cloudflare.TunnelCredentials

	if existing != nil {
		// Tunnel exists, get its token
		tunnelID = existing.ID
	} else {
		// Create new tunnel
		tunnel, newCreds, err := cfClient.CreateTunnel(ctx, accountID, req.TunnelName)
		if err != nil {
			http.Error(w, fmt.Sprintf("create tunnel: %v", err), http.StatusInternalServerError)
			return
		}
		tunnelID = tunnel.ID
		creds = newCreds
	}

	// Get tunnel token for running cloudflared
	token, err := cfClient.GetTunnelToken(ctx, accountID, tunnelID)
	if err != nil {
		http.Error(w, fmt.Sprintf("get tunnel token: %v", err), http.StatusInternalServerError)
		return
	}

	// Write credentials file if we created a new tunnel
	credsPath := ""
	if creds != nil {
		credsPath = filepath.Join(h.CloudflaredDir, fmt.Sprintf("%s.json", tunnelID))
		credsData, _ := json.MarshalIndent(creds, "", "  ")
		if err := os.WriteFile(credsPath, credsData, 0o600); err != nil {
			http.Error(w, fmt.Sprintf("write credentials: %v", err), http.StatusInternalServerError)
			return
		}
	}

	// Update state
	st, err := h.Store.Load(ctx)
	if err != nil {
		http.Error(w, fmt.Sprintf("load state: %v", err), http.StatusInternalServerError)
		return
	}

	st.Settings.DefaultDomain = req.Domain
	st.Settings.Tunnel.Mode = state.TunnelModeToken
	st.Settings.Tunnel.Token = token
	st.Settings.Tunnel.TunnelID = tunnelID
	st.Settings.Tunnel.TunnelName = req.TunnelName
	st.Settings.Tunnel.AccountID = accountID
	st.Settings.CloudflareAPIToken = req.APIToken
	if credsPath != "" {
		st.Settings.Tunnel.CredentialsFile = credsPath
	}

	if err := h.Store.Save(ctx, st); err != nil {
		http.Error(w, fmt.Sprintf("save state: %v", err), http.StatusInternalServerError)
		return
	}

	resp := map[string]any{
		"status":      "initialized",
		"tunnel_id":   tunnelID,
		"tunnel_name": req.TunnelName,
		"domain":      req.Domain,
		"account_id":  accountID,
		"created":     existing == nil,
	}
	writeJSON(w, resp)
}

func (h *Handler) handleInitToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	st, err := h.Store.Load(r.Context())
	if err != nil {
		http.Error(w, fmt.Sprintf("load state: %v", err), http.StatusInternalServerError)
		return
	}

	writeJSON(w, map[string]any{
		"cloudflare_api_token": st.Settings.CloudflareAPIToken,
	})
}

func (h *Handler) checkDocker(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, "docker", "info")
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker not available: %w", err)
	}
	return nil
}

func (h *Handler) promote(stagingDir, timestamp string) error {
	current := h.currentDir()
	backup := filepath.Join(h.BackupsDir, "backup-"+timestamp)

	if err := os.MkdirAll(h.BackupsDir, 0o700); err != nil {
		return fmt.Errorf("ensure backups dir: %w", err)
	}
	if _, err := os.Stat(current); err == nil {
		_ = os.RemoveAll(backup)
		if err := os.Rename(current, backup); err != nil {
			return fmt.Errorf("move current to backup: %w", err)
		}
	}
	if err := os.Rename(stagingDir, current); err != nil {
		return fmt.Errorf("promote staging: %w", err)
	}
	return nil
}

func (h *Handler) backupState(timestamp string) error {
	if h.StatePath == "" {
		return nil
	}
	if err := os.MkdirAll(h.BackupsDir, 0o700); err != nil {
		return err
	}
	dst := filepath.Join(h.BackupsDir, "state-"+timestamp+".json")
	return copyFile(h.StatePath, dst)
}

// backupCurrentConfig copies current config directory to backups (if it exists).
func (h *Handler) backupCurrentConfig(timestamp string) error {
	current := h.currentDir()
	if _, err := os.Stat(current); os.IsNotExist(err) {
		// No current config to backup
		return nil
	}
	backup := filepath.Join(h.BackupsDir, "backup-"+timestamp)
	if err := os.MkdirAll(h.BackupsDir, 0o700); err != nil {
		return err
	}
	return copyDir(current, backup)
}

// rollbackFromBackup restores config from backup and restarts services.
func (h *Handler) rollbackFromBackup(ctx context.Context, timestamp string) error {
	backup := filepath.Join(h.BackupsDir, "backup-"+timestamp)
	if _, err := os.Stat(backup); os.IsNotExist(err) {
		return fmt.Errorf("backup not found: %s", backup)
	}

	current := h.currentDir()
	_ = os.RemoveAll(current)
	if err := copyDir(backup, current); err != nil {
		return fmt.Errorf("restore backup: %w", err)
	}

	runner := docker.NewRunner(current)
	if _, err := runner.Up(ctx); err != nil {
		return fmt.Errorf("docker up after rollback: %w", err)
	}
	return nil
}

// copyDir recursively copies a directory tree.
func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		relPath, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		dstPath := filepath.Join(dst, relPath)

		if info.IsDir() {
			return os.MkdirAll(dstPath, info.Mode())
		}
		return copyFile(path, dstPath)
	})
}

// applyConfig generates new config, starts specified containers, waits for health, and promotes staging.
// If targets is empty, all services are started.
func (h *Handler) applyConfig(ctx context.Context, st state.State, targets []string, timeout time.Duration) error {
	if err := docker.CheckTargets(targets); err != nil {
		return err
	}
	out, err := generate.GenerateBaseFiles(ctx, st, h.GeneratedRoot)
	if err != nil {
		return fmt.Errorf("generate: %w", err)
	}

	defer os.RemoveAll(out.StagingDir)
	runner := docker.NewRunner(out.StagingDir)

	log.Printf("applyConfig: docker pull start for %v", targets)
	if _, err := runner.Pull(ctx, targets...); err != nil {
		log.Printf("applyConfig: docker pull failed: %v", err)
		return fmt.Errorf("docker pull: %w", err)
	}
	log.Printf("applyConfig: docker pull complete")

	ts := time.Now().UTC().Format("20060102-150405.000000000")
	if err := h.backupState(ts); err != nil {
		return fmt.Errorf("backup state: %w", err)
	}
	if err := h.backupCurrentConfig(ts); err != nil {
		return fmt.Errorf("backup config: %w", err)
	}

	if _, err := runner.Up(ctx, targets...); err != nil {
		return fmt.Errorf("docker up: %w", err)
	}

	if err := runner.WaitHealthy(ctx, targets, timeout); err != nil {
		if rbErr := h.rollbackFromBackup(ctx, ts); rbErr != nil {
			return fmt.Errorf("health check failed: %v; rollback also failed: %v", err, rbErr)
		}
		return fmt.Errorf("health check failed, rolled back: %w", err)
	}

	if err := h.promote(out.StagingDir, ts); err != nil {
		return fmt.Errorf("promote staging: %w", err)
	}

	maxBackups := st.Settings.MaxBackups
	if maxBackups == 0 {
		maxBackups = 10
	}
	_ = h.pruneBackups(maxBackups)

	return nil
}

// pruneBackups removes old backups keeping only the most recent maxKeep.
func (h *Handler) pruneBackups(maxKeep int) error {
	if maxKeep <= 0 {
		maxKeep = 10 // default
	}

	entries, err := os.ReadDir(h.BackupsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	// Collect backup directories and state files
	var backupDirs, stateFiles []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "backup-") && e.IsDir() {
			backupDirs = append(backupDirs, name)
		} else if strings.HasPrefix(name, "state-") && strings.HasSuffix(name, ".json") {
			stateFiles = append(stateFiles, name)
		}
	}

	// Sort by name (which includes timestamp, so older first)
	sort.Strings(backupDirs)
	sort.Strings(stateFiles)

	// Remove oldest backup directories if over limit
	if len(backupDirs) > maxKeep {
		for _, name := range backupDirs[:len(backupDirs)-maxKeep] {
			_ = os.RemoveAll(filepath.Join(h.BackupsDir, name))
		}
	}

	// Remove oldest state files if over limit
	if len(stateFiles) > maxKeep {
		for _, name := range stateFiles[:len(stateFiles)-maxKeep] {
			_ = os.Remove(filepath.Join(h.BackupsDir, name))
		}
	}

	return nil
}

func (h *Handler) latestBackup() (string, error) {
	entries, err := os.ReadDir(h.BackupsDir)
	if err != nil {
		return "", fmt.Errorf("list backups: %w", err)
	}
	var backups []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "backup-") {
			backups = append(backups, filepath.Join(h.BackupsDir, e.Name()))
		}
	}
	if len(backups) == 0 {
		return "", fmt.Errorf("no backups found")
	}
	sort.Strings(backups)
	return backups[len(backups)-1], nil
}

func (h *Handler) latestStateBackup() string {
	entries, err := os.ReadDir(h.BackupsDir)
	if err != nil {
		return ""
	}
	var states []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "state-") && strings.HasSuffix(e.Name(), ".json") {
			states = append(states, filepath.Join(h.BackupsDir, e.Name()))
		}
	}
	if len(states) == 0 {
		return ""
	}
	sort.Strings(states)
	return states[len(states)-1]
}

func (h *Handler) currentDir() string {
	return filepath.Join(h.GeneratedRoot, "current")
}

func (h *Handler) containerStatus(ctx context.Context) (map[string]docker.ContainerStatus, error) {
	current := h.currentDir()
	if _, err := os.Stat(filepath.Join(current, "docker-compose.yml")); err != nil {
		return map[string]docker.ContainerStatus{}, nil
	}
	runner := docker.NewRunner(current)
	containers, _, err := runner.PSStatus(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(containers))
	for _, c := range containers {
		if c.Name != "" {
			names = append(names, c.Name)
		}
	}
	startedMap, _ := runner.InspectStartedAt(ctx, names)
	statusMap := make(map[string]docker.ContainerStatus)
	for _, c := range containers {
		if c.Name != "" {
			if startedAt, ok := startedMap[strings.TrimPrefix(c.Name, "/")]; ok {
				c.StartedAt = &startedAt
			}
		}
		statusMap[strings.ToLower(c.Service)] = c
	}
	return statusMap, nil
}

func summarizeContainer(c docker.ContainerStatus) map[string]string {
	if c.Service == "" {
		return nil
	}
	resp := map[string]string{
		"service": c.Service,
		"state":   c.State,
	}
	if c.Health != "" {
		resp["health"] = c.Health
	}
	return resp
}

func describeStatus(c docker.ContainerStatus) string {
	if c.Health != "" {
		if c.Health == "healthy" {
			return c.Health
		}
		return fmt.Sprintf("%s (%s)", c.State, c.Health)
	}
	return c.State
}

func containerHealthy(c docker.ContainerStatus) bool {
	if c.Service == "" {
		return false
	}
	state := strings.ToLower(c.State)
	if state != "running" && state != "healthy" {
		return false
	}
	if c.Health != "" && strings.ToLower(c.Health) != "healthy" {
		return false
	}
	return true
}

func setNoCache(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
}

func summarizePullOutput(out string) string {
	lower := strings.ToLower(out)
	updated := strings.Contains(lower, "downloaded newer image")
	upToDate := strings.Contains(lower, "image is up to date")
	switch {
	case updated && upToDate:
		return "mixed"
	case updated:
		return "updated"
	case upToDate:
		return "up_to_date"
	default:
		return "unknown"
	}
}

func purgeCacheForHostnames(ctx context.Context, cfClient *cloudflare.Client, hostnames []string, req purgeCacheRequest) error {
	zoneByHost := make(map[string]string, len(hostnames))
	for _, hostname := range hostnames {
		zoneID, err := cfClient.GetZoneID(ctx, hostname)
		if err != nil {
			return fmt.Errorf("get zone ID for %s: %w", hostname, err)
		}
		zoneByHost[strings.ToLower(hostname)] = zoneID
	}

	if req.PurgeEverything {
		seenZones := make(map[string]struct{})
		for _, zoneID := range zoneByHost {
			if _, ok := seenZones[zoneID]; ok {
				continue
			}
			seenZones[zoneID] = struct{}{}
			if err := cfClient.PurgeCache(ctx, zoneID, cloudflare.PurgeCacheRequest{PurgeEverything: true}); err != nil {
				return err
			}
		}
		return nil
	}

	filesByZone, err := expandPurgeFiles(req.Files, hostnames, zoneByHost)
	if err != nil {
		return err
	}
	if len(filesByZone) == 0 {
		return fmt.Errorf("no files to purge")
	}

	for zoneID, files := range filesByZone {
		if err := cfClient.PurgeCache(ctx, zoneID, cloudflare.PurgeCacheRequest{Files: files}); err != nil {
			return err
		}
	}
	return nil
}

func purgeCacheForServices(ctx context.Context, st state.State, services []state.Service) map[string]any {
	if st.Settings.CloudflareAPIToken == "" {
		return map[string]any{
			"status": "skipped",
			"reason": "cloudflare api token not configured",
		}
	}

	seenHostnames := make(map[string]struct{})
	seenServices := make(map[string]struct{})
	for _, svc := range services {
		hostnames := filterCloudflareHostnames(svc.Hostnames)
		if len(hostnames) == 0 {
			continue
		}
		seenServices[svc.Name] = struct{}{}
		for _, host := range hostnames {
			seenHostnames[host] = struct{}{}
		}
	}

	if len(seenHostnames) == 0 {
		return map[string]any{
			"status": "skipped",
			"reason": "no cloudflare hostnames",
		}
	}

	hostnames := make([]string, 0, len(seenHostnames))
	for host := range seenHostnames {
		hostnames = append(hostnames, host)
	}
	sort.Strings(hostnames)

	serviceNames := make([]string, 0, len(seenServices))
	for name := range seenServices {
		serviceNames = append(serviceNames, name)
	}
	sort.Strings(serviceNames)

	cfClient := cloudflare.NewClient(st.Settings.CloudflareAPIToken)
	err := purgeCacheForHostnames(ctx, cfClient, hostnames, purgeCacheRequest{PurgeEverything: true})
	if err != nil {
		return map[string]any{
			"status":    "failed",
			"error":     err.Error(),
			"services":  serviceNames,
			"hostnames": hostnames,
		}
	}

	return map[string]any{
		"status":           "purged",
		"purge_everything": true,
		"services":         serviceNames,
		"hostnames":        hostnames,
	}
}

func serviceCloudflareEnabled(st state.State, svc state.Service) bool {
	if st.Settings.CloudflareAPIToken == "" {
		return false
	}
	return len(filterCloudflareHostnames(svc.Hostnames)) > 0
}

func filterCloudflareHostnames(hostnames []string) []string {
	filtered := make([]string, 0, len(hostnames))
	for _, host := range hostnames {
		trimmed := strings.TrimSpace(host)
		if trimmed == "" || isLocalHostname(trimmed) {
			continue
		}
		filtered = append(filtered, trimmed)
	}
	return filtered
}

func isLocalHostname(host string) bool {
	lower := strings.ToLower(strings.TrimSpace(host))
	if lower == "" {
		return true
	}
	if lower == "localhost" || strings.HasSuffix(lower, ".local") {
		return true
	}
	return net.ParseIP(lower) != nil
}

func expandPurgeFiles(files []string, hostnames []string, zoneByHost map[string]string) (map[string][]string, error) {
	hostSet := make(map[string]struct{}, len(hostnames))
	for _, host := range hostnames {
		hostSet[strings.ToLower(host)] = struct{}{}
	}

	filesByZone := make(map[string]map[string]struct{})
	addURL := func(zoneID, urlStr string) {
		if filesByZone[zoneID] == nil {
			filesByZone[zoneID] = make(map[string]struct{})
		}
		filesByZone[zoneID][urlStr] = struct{}{}
	}

	for _, entry := range files {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}

		if strings.HasPrefix(trimmed, "http://") || strings.HasPrefix(trimmed, "https://") {
			u, err := url.Parse(trimmed)
			if err != nil {
				return nil, fmt.Errorf("invalid url %q", trimmed)
			}
			if u.Scheme != "http" && u.Scheme != "https" {
				return nil, fmt.Errorf("unsupported url scheme: %s", u.Scheme)
			}
			host := strings.ToLower(u.Hostname())
			if host == "" {
				return nil, fmt.Errorf("invalid url host: %q", trimmed)
			}
			if _, ok := hostSet[host]; !ok {
				return nil, fmt.Errorf("url host %q is not a service hostname", host)
			}
			zoneID := zoneByHost[host]
			addURL(zoneID, normalizePurgeURL(u))
			continue
		}

		path := trimmed
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		for _, host := range hostnames {
			zoneID := zoneByHost[strings.ToLower(host)]
			addURL(zoneID, fmt.Sprintf("https://%s%s", host, path))
		}
	}

	result := make(map[string][]string, len(filesByZone))
	for zoneID, urlSet := range filesByZone {
		urls := make([]string, 0, len(urlSet))
		for urlStr := range urlSet {
			urls = append(urls, urlStr)
		}
		sort.Strings(urls)
		result[zoneID] = urls
	}
	return result, nil
}

func normalizePurgeURL(u *url.URL) string {
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	if u.RawQuery != "" {
		path = path + "?" + u.RawQuery
	}
	return fmt.Sprintf("%s://%s%s", u.Scheme, u.Hostname(), path)
}

func sanitizeName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	name = strings.ReplaceAll(name, " ", "-")
	return name
}

func (h *Handler) dataRoot() string {
	if h.StatePath != "" {
		return filepath.Dir(h.StatePath)
	}
	if h.GeneratedRoot != "" {
		return filepath.Dir(h.GeneratedRoot)
	}
	return ""
}

func (h *Handler) autoVolumesForService(serviceName string, volumePaths []string) []string {
	dataRoot := h.dataRoot()
	if dataRoot == "" {
		log.Printf("add service: unable to resolve data root for auto volumes")
		return nil
	}

	seen := make(map[string]struct{})
	auto := make([]string, 0, len(volumePaths))
	for _, containerPath := range volumePaths {
		hostPath, cleanContainer, ok := deriveVolumeMount(dataRoot, serviceName, containerPath)
		if !ok {
			continue
		}
		mount := hostPath + ":" + cleanContainer
		if _, exists := seen[mount]; exists {
			continue
		}
		seen[mount] = struct{}{}
		auto = append(auto, mount)
	}
	sort.Strings(auto)
	return auto
}

func deriveVolumeMount(dataRoot, serviceName, containerPath string) (string, string, bool) {
	clean := path.Clean(containerPath)
	if clean == "." || clean == "/" || !strings.HasPrefix(clean, "/") {
		return "", "", false
	}
	trimmed := strings.TrimPrefix(clean, "/")
	if trimmed == "" {
		return "", "", false
	}
	for _, part := range strings.Split(trimmed, "/") {
		if part == ".." {
			return "", "", false
		}
	}
	hostPath := filepath.Join(dataRoot, "services", serviceName, filepath.FromSlash(trimmed))
	return hostPath, clean, true
}

func parseBoolQuery(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func dirSizeBytes(root string) (int64, error) {
	info, err := os.Stat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	if !info.IsDir() {
		return info.Size(), nil
	}

	var total int64
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		entryInfo, err := d.Info()
		if err != nil {
			return err
		}
		total += entryInfo.Size()
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

// nameFromImage extracts a service name from a Docker image reference.
// Examples: "nginx" -> "nginx", "nginx:latest" -> "nginx",
// "ghcr.io/org/myapp:v1.2" -> "myapp", "registry.com/path/image" -> "image"
func nameFromImage(image string) string {
	// Remove tag or digest
	if idx := strings.LastIndex(image, ":"); idx != -1 {
		// Check it's not part of a port (e.g., registry:5000/image)
		if !strings.Contains(image[idx:], "/") {
			image = image[:idx]
		}
	}
	if idx := strings.LastIndex(image, "@"); idx != -1 {
		image = image[:idx]
	}

	// Take the last path component (image name)
	if idx := strings.LastIndex(image, "/"); idx != -1 {
		image = image[idx+1:]
	}

	return sanitizeName(image)
}

func parseWebhookService(path string) (string, error) {
	const prefix = "/webhook/deploy/"
	if !strings.HasPrefix(path, prefix) {
		return "", fmt.Errorf("invalid webhook path")
	}
	raw := strings.TrimPrefix(path, prefix)
	if raw == "" {
		return "", fmt.Errorf("service is required")
	}
	// Disallow extra path segments.
	if strings.Contains(raw, "/") {
		return "", fmt.Errorf("invalid service path")
	}
	name, err := url.PathUnescape(raw)
	if err != nil {
		return "", fmt.Errorf("invalid service name")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("service is required")
	}
	return name, nil
}

func (h *Handler) requireWebhookToken(r *http.Request) (*state.APIToken, int, string) {
	ctx := r.Context()
	st, err := h.Store.Load(ctx)
	if err != nil {
		return nil, http.StatusInternalServerError, "internal error"
	}
	if len(st.Tokens) == 0 {
		return nil, http.StatusUnauthorized, "no tokens configured"
	}

	authHeader := r.Header.Get("Authorization")
	if authHeader == "" {
		return nil, http.StatusUnauthorized, "authorization required"
	}
	if !strings.HasPrefix(authHeader, "Bearer ") {
		return nil, http.StatusUnauthorized, "invalid authorization header"
	}
	token := strings.TrimPrefix(authHeader, "Bearer ")
	if !auth.IsValidTokenFormat(token) {
		return nil, http.StatusUnauthorized, "invalid token format"
	}

	var matchedToken *state.APIToken
	for i := range st.Tokens {
		if auth.VerifyToken(token, st.Tokens[i].Hash) {
			matchedToken = &st.Tokens[i]
			break
		}
	}
	if matchedToken == nil {
		return nil, http.StatusUnauthorized, "invalid token"
	}

	now := time.Now().UTC()
	matchedToken.LastUsed = &now
	_ = h.Store.Save(ctx, st)

	return matchedToken, 0, ""
}

func isTokenAllowedForService(token *state.APIToken, serviceName string) bool {
	if token == nil {
		return false
	}
	if len(token.Services) == 0 {
		return true // No restrictions - token can deploy any service
	}
	for _, s := range token.Services {
		if strings.EqualFold(s, serviceName) {
			return true
		}
	}
	return false
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()

	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Close()
}

func writeJSON(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(data)
}

func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ctx := r.Context()
	statusMap, err := h.containerStatus(ctx)

	result := map[string]any{
		"daemon": "ok",
	}

	if err != nil {
		result["error"] = err.Error()
	}

	proxyStatus := statusMap["traefik"]
	tunnelStatus := statusMap["cloudflared"]

	proxy := map[string]any{
		"running": proxyStatus.State == "running",
		"state":   proxyStatus.State,
	}
	if proxyStatus.Health != "" {
		proxy["health"] = proxyStatus.Health
	}
	if proxyStatus.State != "running" && proxyStatus.State != "" {
		proxy["error"] = fmt.Sprintf("proxy container not running: %s", proxyStatus.State)
	} else if proxyStatus.State == "" {
		proxy["error"] = "proxy container not found"
		proxy["running"] = false
	}

	tunnel := map[string]any{
		"running": tunnelStatus.State == "running",
		"state":   tunnelStatus.State,
	}
	if tunnelStatus.Health != "" {
		tunnel["health"] = tunnelStatus.Health
	}
	if tunnelStatus.State != "running" && tunnelStatus.State != "" {
		tunnel["error"] = fmt.Sprintf("tunnel container not running: %s", tunnelStatus.State)
	} else if tunnelStatus.State == "" {
		tunnel["error"] = "tunnel container not found"
		tunnel["running"] = false
	}

	result["proxy"] = proxy
	result["tunnel"] = tunnel

	allHealthy := proxyStatus.State == "running" && tunnelStatus.State == "running"
	if proxyStatus.Health != "" && proxyStatus.Health != "healthy" {
		allHealthy = false
	}
	if tunnelStatus.Health != "" && tunnelStatus.Health != "healthy" {
		allHealthy = false
	}
	result["healthy"] = allHealthy

	writeJSON(w, result)
}

type createTokenRequest struct {
	Name     string   `json:"name"`
	Services []string `json:"services,omitempty"` // If empty, token can deploy any service
}

type tokenResponse struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Services  []string   `json:"services,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	LastUsed  *time.Time `json:"last_used,omitempty"`
}

func (h *Handler) handleTokens(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		h.handleListTokens(w, r)
	case http.MethodPost:
		h.handleCreateToken(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (h *Handler) handleListTokens(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st, err := h.Store.Load(ctx)
	if err != nil {
		http.Error(w, fmt.Sprintf("load state: %v", err), http.StatusInternalServerError)
		return
	}

	tokens := make([]tokenResponse, 0, len(st.Tokens))
	for _, t := range st.Tokens {
		tokens = append(tokens, tokenResponse{
			ID:        t.ID,
			Name:      t.Name,
			Services:  t.Services,
			CreatedAt: t.CreatedAt,
			LastUsed:  t.LastUsed,
		})
	}
	writeJSON(w, tokens)
}

func (h *Handler) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	h.lifecycleMu.Lock()
	defer h.lifecycleMu.Unlock()
	var req createTokenRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}

	if req.Name == "" {
		req.Name = "unnamed"
	}

	plaintext, err := auth.GenerateToken()
	if err != nil {
		http.Error(w, fmt.Sprintf("generate token: %v", err), http.StatusInternalServerError)
		return
	}

	hash, err := auth.HashToken(plaintext)
	if err != nil {
		http.Error(w, fmt.Sprintf("hash token: %v", err), http.StatusInternalServerError)
		return
	}

	token := state.APIToken{
		ID:        auth.GenerateTokenID(),
		Name:      req.Name,
		Hash:      hash,
		Services:  req.Services,
		CreatedAt: time.Now().UTC(),
	}

	ctx := r.Context()
	st, err := h.Store.Load(ctx)
	if err != nil {
		http.Error(w, fmt.Sprintf("load state: %v", err), http.StatusInternalServerError)
		return
	}

	st.Tokens = append(st.Tokens, token)
	if err := h.Store.Save(ctx, st); err != nil {
		http.Error(w, fmt.Sprintf("save state: %v", err), http.StatusInternalServerError)
		return
	}

	resp := map[string]any{
		"id":         token.ID,
		"name":       token.Name,
		"token":      plaintext,
		"created_at": token.CreatedAt,
		"message":    "Store this token securely - it won't be shown again",
	}
	if len(token.Services) > 0 {
		resp["services"] = token.Services
	}
	writeJSON(w, resp)
}

func (h *Handler) handleTokenByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/tokens/")
	if id == "" {
		http.Error(w, "token ID required", http.StatusBadRequest)
		return
	}

	switch r.Method {
	case http.MethodDelete:
		h.handleRevokeToken(w, r, id)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (h *Handler) handleRevokeToken(w http.ResponseWriter, r *http.Request, id string) {
	h.lifecycleMu.Lock()
	defer h.lifecycleMu.Unlock()
	ctx := r.Context()
	st, err := h.Store.Load(ctx)
	if err != nil {
		http.Error(w, fmt.Sprintf("load state: %v", err), http.StatusInternalServerError)
		return
	}

	found := false
	var newTokens []state.APIToken
	for _, t := range st.Tokens {
		if t.ID == id {
			found = true
			continue
		}
		newTokens = append(newTokens, t)
	}

	if !found {
		http.Error(w, fmt.Sprintf("token %q not found", id), http.StatusNotFound)
		return
	}

	st.Tokens = newTokens
	if err := h.Store.Save(ctx, st); err != nil {
		http.Error(w, fmt.Sprintf("save state: %v", err), http.StatusInternalServerError)
		return
	}

	writeJSON(w, map[string]any{"status": "revoked", "id": id})
}

type remoteEnableRequest struct {
	Enabled     bool   `json:"enabled"`
	Hostname    string `json:"hostname"`
	UIHostname  string `json:"ui_hostname"`
	APIHostname string `json:"api_hostname"`
	Cloudflare  bool   `json:"cloudflare"` // If true, setup DNS and tunnel via Cloudflare API
}

func (h *Handler) handleRemoteEnable(w http.ResponseWriter, r *http.Request) {
	h.lifecycleMu.Lock()
	defer h.lifecycleMu.Unlock()

	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	start := time.Now()
	var req remoteEnableRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	log.Printf("remote enable: request received (hostname=%q cloudflare=%t)", req.Hostname, req.Cloudflare)

	uiHostname := strings.TrimSpace(req.UIHostname)
	if uiHostname == "" {
		uiHostname = strings.TrimSpace(req.Hostname)
	}
	apiHostname := strings.TrimSpace(req.APIHostname)

	if uiHostname == "" && apiHostname == "" {
		http.Error(w, "ui_hostname or api_hostname is required", http.StatusBadRequest)
		return
	}

	// Validate hostname format
	if uiHostname != "" {
		if err := validate.Hostname(uiHostname); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	if apiHostname != "" {
		if err := validate.Hostname(apiHostname); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	ctx := r.Context()
	st, err := h.Store.Load(ctx)
	if err != nil {
		http.Error(w, fmt.Sprintf("load state: %v", err), http.StatusInternalServerError)
		return
	}

	// Update state
	st.Settings.Remote.Enabled = true
	st.Settings.Remote.Hostname = uiHostname
	st.Settings.Remote.UIHostname = uiHostname
	st.Settings.Remote.APIHostname = apiHostname

	// If --cloudflare flag is set, setup DNS and tunnel
	if req.Cloudflare {
		log.Printf("remote enable: starting Cloudflare setup (ui=%q api=%q)", uiHostname, apiHostname)
		// Ensure tunnel is configured (via /init)
		if st.Settings.CloudflareAPIToken == "" ||
			st.Settings.Tunnel.TunnelID == "" {
			http.Error(w, "cloudflare tunnel not initialized; run tinyserve init first", http.StatusBadRequest)
			return
		}

		// Create DNS CNAME record pointing to tunnel
		cfClient := cloudflare.NewClient(st.Settings.CloudflareAPIToken)

		hostnames := []string{}
		if uiHostname != "" {
			hostnames = append(hostnames, uiHostname)
		}
		if apiHostname != "" {
			hostnames = append(hostnames, apiHostname)
		}
		target := fmt.Sprintf("%s.cfargotunnel.com", st.Settings.Tunnel.TunnelID)
		for _, h := range hostnames {
			log.Printf("remote enable: looking up Cloudflare zone for %q", h)
			zoneID, err := cfClient.GetZoneID(ctx, h)
			if err != nil {
				http.Error(w, fmt.Sprintf("get zone ID: %v", err), http.StatusBadRequest)
				return
			}
			log.Printf("remote enable: Cloudflare zone resolved (zone_id=%s)", zoneID)

			log.Printf("remote enable: ensuring CNAME %q -> %q", h, target)
			if err := cfClient.EnsureCNAME(ctx, zoneID, h, target, true); err != nil {
				http.Error(w, fmt.Sprintf("configure DNS: %v", err), http.StatusInternalServerError)
				return
			}
		}
		log.Printf("remote enable: Cloudflare DNS configured")

		// Generate config but don't wait for docker (it can take too long on first pull)
		// User can run `tinyserve deploy` to start containers
		if err := h.checkDocker(ctx); err == nil {
			log.Printf("remote enable: generating config for cloudflared")
			out, err := generate.GenerateBaseFiles(ctx, st, h.GeneratedRoot)
			if err != nil {
				http.Error(w, fmt.Sprintf("generate config: %v", err), http.StatusInternalServerError)
				return
			}
			// Promote the config immediately
			ts := time.Now().UTC().Format("20060102-150405.000000000")
			_ = h.backupCurrentConfig(ts)
			_ = h.promote(out.StagingDir, ts)
		} else {
			log.Printf("remote enable: skipping config generation (docker unavailable: %v)", err)
		}
	}

	if err := h.Store.Save(ctx, st); err != nil {
		http.Error(w, fmt.Sprintf("save state: %v", err), http.StatusInternalServerError)
		return
	}

	resp := map[string]any{
		"status":   "enabled",
		"hostname": uiHostname,
	}
	if uiHostname != "" {
		resp["ui_hostname"] = uiHostname
	}
	if apiHostname != "" {
		resp["api_hostname"] = apiHostname
	}
	if req.Cloudflare {
		resp["cloudflare"] = "configured"
	}
	writeJSON(w, resp)
	log.Printf("remote enable: complete (ui=%q api=%q cloudflare=%t duration=%s)", uiHostname, apiHostname, req.Cloudflare, time.Since(start))
}

func (h *Handler) handleRemoteDisable(w http.ResponseWriter, r *http.Request) {
	h.lifecycleMu.Lock()
	defer h.lifecycleMu.Unlock()
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	ctx := r.Context()
	st, err := h.Store.Load(ctx)
	if err != nil {
		http.Error(w, fmt.Sprintf("load state: %v", err), http.StatusInternalServerError)
		return
	}

	st.Settings.Remote.Enabled = false
	st.Settings.Remote.Hostname = ""
	st.Settings.Remote.UIHostname = ""
	st.Settings.Remote.APIHostname = ""

	if err := h.Store.Save(ctx, st); err != nil {
		http.Error(w, fmt.Sprintf("save state: %v", err), http.StatusInternalServerError)
		return
	}

	writeJSON(w, map[string]any{"status": "disabled"})
}

func (h *Handler) handleRemoteAuth(w http.ResponseWriter, r *http.Request) {
	h.lifecycleMu.Lock()
	defer h.lifecycleMu.Unlock()
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Type       string `json:"type"`
		TeamDomain string `json:"team_domain,omitempty"`
		PolicyAUD  string `json:"policy_aud,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid request: %v", err), http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	st, err := h.Store.Load(ctx)
	if err != nil {
		http.Error(w, fmt.Sprintf("load state: %v", err), http.StatusInternalServerError)
		return
	}

	switch req.Type {
	case "cloudflare_access":
		if req.TeamDomain == "" {
			http.Error(w, "team_domain is required for cloudflare_access", http.StatusBadRequest)
			return
		}
		if req.PolicyAUD == "" {
			http.Error(w, "policy_aud is required for cloudflare_access", http.StatusBadRequest)
			return
		}
		st.Settings.Remote.BrowserAuth = state.BrowserAuthSettings{
			Type:       "cloudflare_access",
			TeamDomain: req.TeamDomain,
			PolicyAUD:  req.PolicyAUD,
		}
	case "none", "":
		st.Settings.Remote.BrowserAuth = state.BrowserAuthSettings{
			Type: "none",
		}
	default:
		http.Error(w, fmt.Sprintf("unknown auth type: %s", req.Type), http.StatusBadRequest)
		return
	}

	if err := h.Store.Save(ctx, st); err != nil {
		http.Error(w, fmt.Sprintf("save state: %v", err), http.StatusInternalServerError)
		return
	}

	writeJSON(w, map[string]any{
		"status": "configured",
		"type":   st.Settings.Remote.BrowserAuth.Type,
	})
}

func (h *Handler) handleVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, map[string]any{
		"version": version.Version,
		"commit":  version.Commit,
		"date":    version.Date,
	})
}

func freeDiskSpace(path string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return stat.Bavail * uint64(stat.Bsize), nil
}

func composeExists(dir string) bool {
	if dir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, "docker-compose.yml"))
	return err == nil
}

func hostCPUPercent() (float64, error) {
	percents, err := cpu.Percent(0, false)
	if err != nil {
		return 0, err
	}
	if len(percents) == 0 {
		return 0, fmt.Errorf("cpu percent unavailable")
	}
	p := percents[0]
	if p < 0 {
		p = 0
	}
	if p > 100 {
		p = 100
	}
	return p, nil
}

func hostMemoryUsage() (uint64, uint64, float64, error) {
	info, err := mem.VirtualMemory()
	if err != nil {
		return 0, 0, 0, err
	}
	return info.Total, info.Used, info.UsedPercent, nil
}

func denyManagedService(w http.ResponseWriter, held bool, name string) bool {
	if docker.ProtectedService(generate.ComposeServiceName(name)) {
		if held {
			w.WriteHeader(http.StatusLocked)
			return true
		}
		http.Error(w, "keinemagie is managedCompose; use its lifecycle runner", http.StatusForbidden)
		return true
	}
	return false
}
