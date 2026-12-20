package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"tinyserve/internal/api"
	"tinyserve/internal/docker"
	"tinyserve/internal/state"
	"tinyserve/internal/version"
	"tinyserve/webui"
)

// Outside the writable brew prefix, HOME and daemon backups. No path override.
const brewRoot = "/private/etc/tinyserve-keinemagie"

func brewStartup(data string) (*api.BrewEpoch, error) {
	if _, err := os.Lstat(brewRoot); os.IsNotExist(err) {
		return nil, nil
	}
	return installedEpoch(data)
}

func firstStartup(args []string) error {
	if len(args) > 2 && (args[1] == "first-launchd" || args[1] == "check-first-install" || args[1] == "init-first-ledger" || args[1] == "enroll-keinemagie" || args[1] == standaloneCommand) {
		return fmt.Errorf("unexpected installation arguments")
	}
	launch := len(args) == 2 && args[1] == "first-launchd"
	if launch != (os.Getenv("TINYSERVE_KM_FIRST_AUTHORITY") == "1") {
		return fmt.Errorf("first authority requires protected launchd job and explicit opt-in")
	}
	if launch {
		return checkFirstInstall(false)
	}
	return nil
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == standaloneCommand {
		dir, err := standaloneDataDir()
		if err == nil {
			err = enrollStandalone(dir, os.Stdin)
		}
		if err != nil {
			log.Fatalf("standalone enrollment refused: %v", err)
		}
		fmt.Println("Standalone queue enrolled; keep the handover barrier through Homebrew daemon verification.")
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "enroll-keinemagie" {
		if err := enrollHomebrew(); err != nil {
			log.Fatal("offline KeineMagie enrollment refused; preserve evidence for independent review")
		}
		fmt.Println("new empty KeineMagie epoch; independent seal required before restart")
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "init-first-ledger" {
		if initializeFirstLedger() != nil {
			log.Fatal("offline ledger initialization refused; inspect commissioning history before proceeding")
		}
		fmt.Println("empty ledger initialized offline; handover still required")
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "check-first-install" {
		if err := checkFirstInstall(true); err != nil {
			log.Fatalf("first installation refused: %v", err)
		}
		fmt.Println("first installation inputs checked; launchd activation not tested")
		return
	}
	if err := firstStartup(os.Args); err != nil {
		log.Fatalf("first installation refused: %v", err)
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "ack-install-handover":
			home, err := os.UserHomeDir()
			if err == nil {
				err = acknowledgeInstallHandover(context.Background(), filepath.Join(home, "Library", "Application Support", "tinyserve", "generated"), "http://127.0.0.1:7070/status")
			}
			if err != nil {
				log.Fatalf("acknowledge handover: %v", err)
			}
			return
		case "version", "--version", "-v":
			fmt.Println(version.String())
			return
		}
	}
	if err := run(); err != nil {
		log.Fatalf("tinyserved exited: %v", err)
	}
}

func run() error { return serve("127.0.0.1:7070") }
func serve(apiAddr string) error {
	log.Printf("starting %s", version.String())

	// Set up signal handling for graceful shutdown
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	dataDir, err := ensureDataDir()
	if err != nil {
		return err
	}

	if present, err := api.StandalonePresent(dataDir); err != nil {
		return err
	} else if present {
		if dir, err := standaloneDataDir(); err != nil || dir != dataDir {
			return fmt.Errorf("standalone requires the Homebrew user data directory")
		}
		if err := standaloneStartup(dataDir); err != nil {
			return err
		}
	}
	epoch, err := brewStartup(dataDir)
	if err != nil {
		return err
	}
	store, err := state.NewSQLiteStore(filepath.Join(dataDir, "state.db"))
	if err != nil {
		return fmt.Errorf("open state db: %w", err)
	}
	defer store.Close()

	initialState, err := store.Load(ctx)
	if err != nil {
		return fmt.Errorf("load state: %w", err)
	}

	logRemoteHosts(initialState)

	generatedRoot := filepath.Join(dataDir, "generated")
	backupsDir := filepath.Join(dataDir, "backups")
	cloudflaredDir := filepath.Join(dataDir, "cloudflared")

	browserAuth := api.NewBrowserAuthMiddleware(store)
	handler := api.NewHandler(store, generatedRoot, backupsDir, filepath.Join(dataDir, "state.db"), cloudflaredDir)
	handler.BrewEpoch = epoch
	handler.AccessLogs = api.NewAccessLogs(1000)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux, browserAuth)
	mux.Handle("/", browserAuth.Wrap(webui.Handler()))

	server := &http.Server{
		Addr:    apiAddr,
		Handler: withAccessLogs("api", handler.AccessLogs.API, mux),
	}

	uiMux := http.NewServeMux()
	uiMux.Handle("/status", browserAuth.Wrap(http.HandlerFunc(handler.HandleStatus)))
	uiMux.Handle("/services", browserAuth.Wrap(http.HandlerFunc(handler.HandleServicesReadOnly)))
	uiMux.Handle("/services/", browserAuth.Wrap(http.HandlerFunc(handler.HandleServiceActions)))
	uiMux.Handle("/me", browserAuth.Wrap(http.HandlerFunc(handler.HandleMe)))
	uiMux.Handle("/logs", browserAuth.Wrap(http.HandlerFunc(handler.HandleLogsReadOnly)))
	uiMux.Handle("/", browserAuth.Wrap(webui.Handler()))
	uiServer := &http.Server{
		Addr:    uiAddr(),
		Handler: withAccessLogs("ui", handler.AccessLogs.UI, uiMux),
	}

	webhookMux := http.NewServeMux()
	webhookMux.HandleFunc("/webhook/deploy/", handler.HandleWebhookDeploy)
	webhookServer := &http.Server{
		Addr:    webhookAddr(),
		Handler: withAccessLogs("webhook", handler.AccessLogs.Webhook, webhookMux),
	}

	defer server.Close()
	defer uiServer.Close()
	defer webhookServer.Close()

	// Own all listeners before resuming durable work. In particular the
	// adapter checks this instance's guard, never a previous daemon's port.
	apiLn, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	defer apiLn.Close()
	uiLn, err := net.Listen("tcp", uiServer.Addr)
	if err != nil {
		return err
	}
	defer uiLn.Close()
	hookLn, err := net.Listen("tcp", webhookServer.Addr)
	if err != nil {
		return err
	}
	defer hookLn.Close()
	stopProtected, err := startDelivery(ctx, handler, webhookMux, dataDir, func(held bool) error {
		if !held {
			if err := store.Save(ctx, initialState); err != nil {
				return fmt.Errorf("init state: %w", err)
			}
		}
		// Recovery uses managedCompose's filtered snapshot, never an unscoped Up.
		return recoverOnStartup(ctx, generatedRoot)
	})
	if err != nil {
		return fmt.Errorf("protected webhook: %w", err)
	}
	defer stopProtected()

	// Start servers in goroutines
	errChan := make(chan error, 3)
	go func() {
		log.Printf("tinyserved listening on %s (state: %s)", apiLn.Addr(), filepath.Join(dataDir, "state.db"))
		if err := server.Serve(apiLn); err != nil && err != http.ErrServerClosed {
			errChan <- err
		}
	}()
	go func() {
		log.Printf("tinyserved ui listening on %s", uiServer.Addr)
		if err := uiServer.Serve(uiLn); err != nil && err != http.ErrServerClosed {
			errChan <- err
		}
	}()
	go func() {
		log.Printf("tinyserved webhook listening on %s", webhookServer.Addr)
		if err := webhookServer.Serve(hookLn); err != nil && err != http.ErrServerClosed {
			errChan <- err
		}
	}()

	// Wait for shutdown signal or server error
	select {
	case <-ctx.Done():
		log.Println("shutting down gracefully...")
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer shutdownCancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		if err := uiServer.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown ui: %w", err)
		}
		if err := webhookServer.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown webhook: %w", err)
		}
		log.Println("shutdown complete")
		return nil
	case err := <-errChan:
		return err
	}
}

func startDelivery(ctx context.Context, handler *api.Handler, mux *http.ServeMux, data string, startup func(bool) error) (func(), error) {
	stop, err := handler.StartProtected(ctx, mux, data, startup)
	if err != nil || os.Getenv("TINYSERVE_KM_FIRST_AUTHORITY") != "1" {
		return stop, err
	}
	closeSocket, err := activateFirst(handler)
	if err != nil {
		if handler.BrewEpoch != nil {
			stop()
			return nil, fmt.Errorf("first authority unavailable: %w", err)
		}
		log.Printf("first authority unavailable: %v", err)
		return stop, nil
	}
	return func() { closeSocket(); stop() }, nil
}

func autoRecoverServices(ctx context.Context, generatedRoot string) {
	currentDir := filepath.Join(generatedRoot, "current")
	composePath := filepath.Join(currentDir, "docker-compose.yml")
	if _, err := os.Stat(composePath); err != nil {
		log.Printf("auto-recover: no existing compose config, skipping")
		return
	}
	log.Printf("auto-recover: bringing up services from %s", currentDir)
	runner := docker.NewRunner(currentDir)
	if out, err := runner.Up(ctx); err != nil {
		log.Printf("auto-recover: docker compose up failed: %v\n%s", err, out)
	} else {
		log.Printf("auto-recover: services started successfully")
	}
}

func ensureDataDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dataDir := filepath.Join(home, "Library", "Application Support", "tinyserve")

	subdirs := []string{
		"generated",
		"backups",
		"logs",
		"services",
		"traefik",
		"cloudflared",
	}

	for _, dir := range subdirs {
		if err := os.MkdirAll(filepath.Join(dataDir, dir), 0o700); err != nil {
			return "", err
		}
	}

	return dataDir, nil
}

func logRemoteHosts(st state.State) {
	if !st.Settings.Remote.Enabled {
		return
	}
	if st.Settings.Remote.UIHostname != "" {
		log.Printf("remote ui hostname: %s", st.Settings.Remote.UIHostname)
	} else if st.Settings.Remote.Hostname != "" {
		log.Printf("remote ui hostname: %s", st.Settings.Remote.Hostname)
	}
	if st.Settings.Remote.APIHostname != "" {
		log.Printf("remote api hostname: %s", st.Settings.Remote.APIHostname)
	}
}

func uiAddr() string {
	if v := os.Getenv("TINYSERVE_UI_ADDR"); v != "" {
		return v
	}
	return "0.0.0.0:7071"
}

func webhookAddr() string {
	if v := os.Getenv("TINYSERVE_WEBHOOK_ADDR"); v != "" {
		return v
	}
	return "0.0.0.0:7072"
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(p)
	r.bytes += n
	return n, err
}

func withAccessLogs(kind string, buf *api.LogBuffer, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)

		if buf == nil {
			return
		}
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		line := fmt.Sprintf(
			"%s %s %s %s %d %dB %s %s",
			time.Now().UTC().Format(time.RFC3339),
			kind,
			r.Method,
			r.URL.RequestURI(),
			status,
			rec.bytes,
			time.Since(start).Truncate(time.Millisecond),
			clientIP(r),
		)
		buf.Add(line)
	})
}

func clientIP(r *http.Request) string {
	if v := r.Header.Get("CF-Connecting-IP"); v != "" {
		return v
	}
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		parts := strings.Split(v, ",")
		return strings.TrimSpace(parts[0])
	}
	return r.RemoteAddr
}

// The installer owns this durable barrier. Startup never consumes it: a crash
// before listen (or before health verification) must preserve retry protection.
func recoverOnStartup(ctx context.Context, generatedRoot string) error {
	marker := filepath.Join(generatedRoot, "skip-autorecover-once")
	info, err := os.Lstat(marker)
	if err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("invalid install handover marker")
		}
		log.Printf("auto-recover: install handover awaiting installer acknowledgement; automatic Up skipped")
		return nil
	}
	if !os.IsNotExist(err) {
		return fmt.Errorf("read install handover marker: %w", err)
	}
	autoRecoverServices(ctx, generatedRoot)
	return nil
}

// Called explicitly by the installer after the replacement daemon is serving.
// Verify health and the compiled policy, then durably remove the barrier so
// subsequent ordinary restarts resume guarded autorecovery.
func acknowledgeInstallHandover(ctx context.Context, generatedRoot, statusURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, statusURL, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("handover status unavailable: %w", err)
	}
	defer resp.Body.Close()
	var status struct {
		Status string `json:"status"`
		Policy struct {
			Service  string `json:"service"`
			Mode     string `json:"mode"`
			Version  string `json:"policy_version"`
			Excluded bool   `json:"automatic_up_excluded"`
		} `json:"lifecycle_exception"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&status) != nil || status.Status != "ok" || status.Policy.Service != docker.ManagedComposeService || status.Policy.Mode != "managedCompose" || status.Policy.Version != docker.LifecyclePolicyVersion || !status.Policy.Excluded {
		return fmt.Errorf("handover requires healthy status and expected lifecycle policy")
	}
	marker := filepath.Join(generatedRoot, "skip-autorecover-once")
	info, err := os.Lstat(marker)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("invalid install handover marker")
	}
	dir, err := os.Open(generatedRoot)
	if err != nil {
		return err
	}
	defer dir.Close()
	root := filepath.Dir(generatedRoot)
	if present, err := api.StandalonePresent(root); err != nil {
		return err
	} else if present {
		if err := recordStandaloneAck(root); err != nil {
			return err
		}
	}
	if err := os.Remove(marker); err != nil {
		return err
	}
	return dir.Sync()
}
