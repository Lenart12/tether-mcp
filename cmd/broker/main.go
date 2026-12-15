package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Lenart12/tether-mcp/internal/auth"
	"github.com/Lenart12/tether-mcp/internal/broker"
	"github.com/Lenart12/tether-mcp/internal/mcp"
	"github.com/Lenart12/tether-mcp/internal/sandbox"
	"github.com/Lenart12/tether-mcp/internal/store"
	"github.com/Lenart12/tether-mcp/internal/version"
	"github.com/Lenart12/tether-mcp/web"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--version", "-version", "-v":
			fmt.Printf("tether-broker %s\n", version.String())
			return
		case "--healthcheck":
			os.Exit(runHealthcheck(envOr("TETHER_LISTEN_ADDR", ":8080")))
		}
	}

	logger := newLogger(envOr("TETHER_LOG_LEVEL", "info"), envOr("TETHER_LOG_FORMAT", "text"))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	listenAddr := envOr("TETHER_LISTEN_ADDR", ":8080")
	publicURL := strings.TrimRight(envOr("TETHER_PUBLIC_URL", "http"+"://localhost:8080"), "/")
	dataDir := envOr("TETHER_DATA_DIR", "./data")
	hostDataDir := envOr("TETHER_HOST_DATA_DIR", dataDir)
	if hostDataDir != dataDir && !filepath.IsAbs(hostDataDir) {
		logger.Error("TETHER_HOST_DATA_DIR must be an absolute path on the Docker host", "value", hostDataDir)
		os.Exit(1)
	}

	defaultSandboxImage := version.DefaultSandboxImage()
	sandboxImage := defaultSandboxImage
	if override := strings.TrimSpace(os.Getenv("TETHER_SANDBOX_IMAGE")); override != "" {
		sandboxImage = override
		logger.Warn("using custom TETHER_SANDBOX_IMAGE", "image", sandboxImage, "default", defaultSandboxImage)
	}
	sandboxLabels, err := sandbox.ParseLabels(os.Getenv("TETHER_SANDBOX_LABELS"))
	if err != nil {
		logger.Error("invalid TETHER_SANDBOX_LABELS", "err", err)
		os.Exit(1)
	}
	sandboxWorkspace := envOr("TETHER_SANDBOX_DEFAULT_WORKSPACE", "/workspace")
	idleTTL := envDuration("TETHER_SANDBOX_IDLE_TTL", 30*time.Minute)
	reaperInterval := envDuration("TETHER_SANDBOX_REAPER_INTERVAL", 30*time.Second)
	memoryMB := envInt64("TETHER_SANDBOX_MEMORY_MB", 2048)
	cpus := envFloat64("TETHER_SANDBOX_CPUS", 2)
	devAuth := envOr("TETHER_DEV_AUTH", "0") == "1"

	var allowedEmails []string
	if raw := strings.TrimSpace(os.Getenv("TETHER_ALLOWED_EMAILS")); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if e := strings.TrimSpace(part); e != "" {
				allowedEmails = append(allowedEmails, e)
			}
		}
	}
	var allowedRedirectHosts []string
	if raw := strings.TrimSpace(os.Getenv("TETHER_OAUTH_ALLOWED_REDIRECT_HOSTS")); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if h := strings.TrimSpace(part); h != "" {
				allowedRedirectHosts = append(allowedRedirectHosts, h)
			}
		}
	}

	dbPath := filepath.Join(dataDir, "tether.db")
	st, err := store.Open(dbPath)
	if err != nil {
		logger.Error("failed to open sqlite store", "path", dbPath, "err", err)
		os.Exit(1)
	}
	defer st.Close()

	authSrv, err := auth.NewServer(ctx, st, auth.Config{
		PublicURL:            publicURL,
		GoogleClientID:       os.Getenv("TETHER_GOOGLE_CLIENT_ID"),
		GoogleClientSecret:   os.Getenv("TETHER_GOOGLE_CLIENT_SECRET"),
		AllowedEmails:        allowedEmails,
		AllowedRedirectHosts: allowedRedirectHosts,
		DevAuth:              devAuth,
	})
	if err != nil {
		logger.Error("failed to initialize auth server", "err", err)
		os.Exit(1)
	}
	logStartupWarnings(logger, publicURL, devAuth, authSrv.GoogleOIDCConfigured(), allowedEmails)

	var sandboxRT sandbox.Runtime
	dockerConnected := false
	sbxMgr, err := sandbox.NewManager(sandbox.Config{
		DefaultImage:     sandboxImage,
		DefaultWorkspace: sandboxWorkspace,
		IdleTTL:          idleTTL,
		ReaperInterval:   reaperInterval,
		MemoryMB:         memoryMB,
		CPUs:             cpus,
		DataDir:          dataDir,
		HostDataDir:      hostDataDir,
		CustomLabels:     sandboxLabels,
	})
	if err != nil {
		logger.Warn("docker sandbox manager failed to initialize; sandbox target disabled", "err", err)
	} else {
		defer sbxMgr.Close()
		pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if pingErr := sbxMgr.Ping(pingCtx); pingErr != nil {
			logger.Warn("docker daemon unreachable at startup", "err", pingErr)
		} else {
			dockerConnected = true
			logger.Info("connected to docker daemon", "default_image", sandboxImage, "idle_ttl", idleTTL)
			cleanupOrphanSandboxes(ctx, st, sbxMgr, logger)
		}
		cancel()

		sandboxRT = sbxMgr
	}

	brk := broker.New(st, sandboxRT, broker.Config{
		DefaultWorkspace: sandboxWorkspace,
		IdleTTL:          idleTTL,
		DataDir:          dataDir,
	})
	if err := st.SetAllHostsOffline(ctx); err != nil {
		logger.Warn("failed to reset host online state at startup", "err", err)
	}
	var bgWG sync.WaitGroup
	if sbxMgr != nil {
		if dockerConnected {
			bgWG.Add(1)
			go func() {
				defer bgWG.Done()
				pullCtx, pullCancel := context.WithTimeout(ctx, 5*time.Minute)
				defer pullCancel()
				pulled, pullErr := sbxMgr.EnsureImage(pullCtx, sandboxImage)
				if pullErr != nil {
					logger.Warn("sandbox image prepull failed", "image", sandboxImage, "err", pullErr)
					return
				}
				if pulled {
					logger.Info("pulled sandbox image", "image", sandboxImage)
				}
			}()
		}
		reaper := sandbox.NewReaper(st, sbxMgr, idleTTL, reaperInterval, logger)
		reaper.SetOnReaped(brk.HandleSessionReaped)
		reaper.SetBusyCheck(brk.Events().HasInFlight)
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			reaper.Run(ctx)
		}()
	}

	// Periodically prune expired OAuth rows, pairing codes, and revoked UI JTIs.
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = st.PruneExpiredOAuth(ctx)
			}
		}
	}()

	mcpHandler := mcp.NewHandler(brk, publicURL)

	mux := http.NewServeMux()
	authSrv.RegisterRoutes(mux)
	brk.RegisterAPIRoutes(mux, authSrv)
	mux.HandleFunc("GET /ws/host", brk.Hosts().HandleHostWS)
	mux.Handle("/mcp", authSrv.RequireAuth(mcpHandler))

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":  "ok",
			"service": "tether-broker",
			"version": version.Version,
		})
	})

	mux.Handle("/", web.SPAHandler())

	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           requestLogger(logger, securityHeaders(mux)),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("tether-broker listening", "version", version.Version, "addr", listenAddr, "public_url", publicURL, "dev_auth", devAuth)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	go func() {
		chkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		info := version.NewChecker(version.Version).Check(chkCtx, false)
		if info.UpdateAvailable {
			logger.Info("newer tether-mcp release available", "current", info.CurrentVersion, "latest", info.LatestVersion, "url", info.ReleaseURL)
		}
	}()

	var exitErr error
	select {
	case <-ctx.Done():
		logger.Info("shutting down tether-broker...")
	case err := <-errCh:
		logger.Error("http server error", "err", err)
		exitErr = err
		stop()
	}

	shCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shCtx)
	brk.Hosts().CloseAll()
	bgWG.Wait()
	if exitErr != nil {
		_ = st.Close()
		os.Exit(1)
	}
}

func cleanupOrphanSandboxes(ctx context.Context, st *store.Store, mgr *sandbox.Manager, logger *slog.Logger) {
	active, err := st.ListActiveSandboxSessions(ctx)
	if err != nil {
		logger.Warn("failed to list active sandboxes for orphan cleanup", "err", err)
		return
	}
	keep := make(map[string]struct{}, len(active))
	for _, s := range active {
		if s.ContainerID != "" {
			keep[s.ContainerID] = struct{}{}
		}
	}
	removed, running, err := mgr.CleanupOrphans(ctx, keep)
	if err != nil {
		logger.Warn("orphan sandbox cleanup failed", "err", err)
		return
	}
	reconciled := 0
	for _, s := range active {
		if s.ContainerID == "" {
			continue
		}
		if _, alive := running[s.ContainerID]; !alive {
			state := "reaped"
			if s.Persistent {
				state = "sleeping"
			}
			if uErr := st.UpdateSessionState(ctx, s.ID, state); uErr == nil {
				reconciled++
			}
		}
	}
	if removed > 0 || reconciled > 0 {
		logger.Info("reconciled sandbox containers at startup", "removed_orphans", removed, "reaped_missing_sessions", reconciled)
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func newLogger(levelStr, format string) *slog.Logger {
	var level slog.Level
	switch strings.ToLower(strings.TrimSpace(levelStr)) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level}
	if strings.EqualFold(strings.TrimSpace(format), "json") {
		return slog.New(slog.NewJSONHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stdout, opts))
}

func logStartupWarnings(logger *slog.Logger, publicURL string, devAuth, googleConfigured bool, allowedEmails []string) {
	if !devAuth && !googleConfigured {
		logger.Warn("Google OIDC is not configured (TETHER_GOOGLE_CLIENT_ID / TETHER_GOOGLE_CLIENT_SECRET); user sign-in will fail")
	}
	if len(allowedEmails) == 0 {
		logger.Warn("TETHER_ALLOWED_EMAILS is empty; any verified Google account can sign in to this broker")
	}
	if u, err := url.Parse(publicURL); err == nil && u.Scheme == "http" {
		h := strings.ToLower(u.Hostname())
		if h != "localhost" && h != "127.0.0.1" && h != "::1" {
			logger.Warn("TETHER_PUBLIC_URL uses cleartext http:// on a non-loopback host; deploy behind HTTPS/TLS in production", "public_url", publicURL)
		}
	}
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		if h.Get("X-Frame-Options") == "" {
			h.Set("X-Frame-Options", "DENY")
		}
		next.ServeHTTP(w, r)
	})
}

func requestLogger(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/ws/host" || p == "/api/events/stream" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		dur := time.Since(start).Round(time.Millisecond)
		if p == "/mcp" || strings.HasPrefix(p, "/oauth/") || strings.HasPrefix(p, "/.well-known/") {
			logger.Info("http request",
				"method", r.Method,
				"path", p,
				"status", rec.status,
				"mcp_ver", r.Header.Get("MCP-Protocol-Version"),
				"dur", dur,
			)
			return
		}
		logger.Debug("http request", "method", r.Method, "path", p, "status", rec.status, "dur", dur)
	})
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envDuration(key string, fallback time.Duration) time.Duration {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return fallback
}

func envInt64(key string, fallback int64) int64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return fallback
}

func envFloat64(key string, fallback float64) float64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return fallback
}

func runHealthcheck(listenAddr string) int {
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		port = "8080"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http" + "://" + net.JoinHostPort(host, port) + "/healthz")
	if err != nil {
		return 1
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
