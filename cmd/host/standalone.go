package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Lenart12/tether-mcp/internal/auth"
	"github.com/Lenart12/tether-mcp/internal/broker"
	"github.com/Lenart12/tether-mcp/internal/hostagent"
	"github.com/Lenart12/tether-mcp/internal/mcp"
	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/store"
	"github.com/Lenart12/tether-mcp/internal/version"
	"github.com/Lenart12/tether-mcp/web"
)

type standaloneOptions struct {
	ListenAddr          string
	PublicURL           string
	DataDir             string
	AllowedEmails       []string
	OnLocalCode         func(code string, expiresAt time.Time)
	OnLocalCodeConsumed func()
	OnUIToken           func(token string) // renewed desktop UI token
	OnError             func(err error)    // server stopped unexpectedly
}

const standaloneUITokenTTL = 24 * time.Hour

type standaloneResult struct {
	LocalBaseURL string
	PublicURL    string
	UIToken      string
}

type standaloneRunner struct {
	mu      sync.Mutex
	srv     *http.Server
	brk     *broker.Broker
	st      *store.Store
	client  *hostagent.Client
	cancel  context.CancelFunc
	bgWG    sync.WaitGroup
	errCh   chan error
	running bool
}

func defaultStandaloneDataDir() string {
	if dir := strings.TrimSpace(hostagent.DefaultStandaloneDataDir()); dir != "" && dir != "standalone-data" {
		return dir
	}
	return "./standalone-data"
}

func defaultPublicURL(listenAddr string) string {
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return "http://" + listenAddr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func (r *standaloneRunner) Start(parentCtx context.Context, client *hostagent.Client, opts standaloneOptions, logger *slog.Logger) (standaloneResult, error) {
	r.Stop()

	listenAddr := strings.TrimSpace(opts.ListenAddr)
	if listenAddr == "" {
		listenAddr = "127.0.0.1:8787"
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return standaloneResult{}, err
	}

	localBaseURL := defaultPublicURL(ln.Addr().String())
	publicURL := strings.TrimRight(strings.TrimSpace(opts.PublicURL), "/")
	if publicURL == "" {
		publicURL = localBaseURL
	}
	dataDir := strings.TrimSpace(opts.DataDir)
	if dataDir == "" {
		dataDir = defaultStandaloneDataDir()
	}

	dbPath := filepath.Join(dataDir, "tether.db")
	st, err := store.Open(dbPath)
	if err != nil {
		_ = ln.Close()
		return standaloneResult{}, err
	}

	srvCtx, srvCancel := context.WithCancel(parentCtx)
	cleanup := func() {
		srvCancel()
		_ = ln.Close()
		_ = st.Close()
	}

	cfgSnap := client.ConfigSnapshot()
	hostID := client.Identity().HostID
	exec := client.Executor()
	workspaces := hostagent.DiscoverHostWorkspaces(cfgSnap.WorkspaceRoots, cfgSnap.HomeDir)

	var brk *broker.Broker
	registerForUser := func(userID string) error {
		if brk == nil || userID == "" {
			return nil
		}
		if err := brk.Hosts().RegisterLocal(
			hostID,
			userID,
			cfgSnap.HostName,
			runtime.GOOS,
			runtime.GOARCH,
			cfgSnap.DefaultWorkspace,
			workspaces,
			exec,
		); err != nil {
			return err
		}
		brk.Hosts().SetLocalNotifier(hostID, func(n protocol.DesktopNotifyPayload) {
			if fn := client.NotificationHandler(); fn != nil {
				fn(n)
			}
		})
		return nil
	}

	var allowedRedirectHosts []string
	if raw := strings.TrimSpace(os.Getenv("TETHER_OAUTH_ALLOWED_REDIRECT_HOSTS")); raw != "" {
		allowedRedirectHosts = splitCSV(raw)
	}

	authSrv, err := auth.NewServer(srvCtx, st, auth.Config{
		PublicURL:            publicURL,
		GoogleClientID:       os.Getenv("TETHER_GOOGLE_CLIENT_ID"),
		GoogleClientSecret:   os.Getenv("TETHER_GOOGLE_CLIENT_SECRET"),
		AllowedEmails:        opts.AllowedEmails,
		AllowedRedirectHosts: allowedRedirectHosts,
		StandaloneMode:       true,
		OnLocalCode:          opts.OnLocalCode,
		OnUserLogin: func(u *store.User) {
			if opts.OnLocalCodeConsumed != nil {
				opts.OnLocalCodeConsumed()
			}
			if u != nil {
				if rErr := registerForUser(u.ID); rErr != nil {
					logger.Warn("failed to bind local host on login", "user_id", u.ID, "err", rErr)
				}
			}
		},
	})
	if err != nil {
		cleanup()
		return standaloneResult{}, err
	}

	brk = broker.New(st, nil, broker.Config{
		DefaultWorkspace: cfgSnap.DefaultWorkspace,
		DataDir:          dataDir,
		Standalone:       true,
	})

	exec.SetTaskEventCallback(func(ev protocol.HostTaskEvent) {
		brk.Hosts().HandleLocalTaskEvent(hostID, ev)
	})

	var owner *store.User
	if authSrv.LocalAuthEnabled() {
		owner, err = authSrv.EnsureLocalUser(srvCtx)
		if err != nil {
			client.ResetTaskEventCallback()
			cleanup()
			return standaloneResult{}, err
		}
		if err := registerForUser(owner.ID); err != nil {
			client.ResetTaskEventCallback()
			cleanup()
			return standaloneResult{}, err
		}
	} else if len(opts.AllowedEmails) > 0 {
		if u, uErr := st.GetUserByEmail(srvCtx, opts.AllowedEmails[0]); uErr == nil && u != nil {
			owner = u
			if err := registerForUser(owner.ID); err != nil {
				logger.Warn("failed to register local host for existing user", "err", err)
			}
		}
	}

	var uiTok string
	if owner != nil {
		uiTok, _, err = authSrv.MintHostUIToken(owner, hostID, standaloneUITokenTTL)
		if err != nil {
			brk.Hosts().CloseAll()
			client.ResetTaskEventCallback()
			cleanup()
			return standaloneResult{}, err
		}
	}

	mcpHandler := mcp.NewHandler(brk, publicURL)

	mux := http.NewServeMux()
	authSrv.RegisterRoutes(mux)
	brk.RegisterAPIRoutes(mux, authSrv)
	mux.Handle("/mcp", authSrv.RequireAuth(mcpHandler))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":     "ok",
			"service":    "tether-host",
			"standalone": true,
			"version":    version.Version,
		})
	})
	mux.Handle("/", web.SPAHandler())

	srv := &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           standaloneSecurityHeaders(mux),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return srvCtx },
	}

	errCh := make(chan error, 1)

	r.mu.Lock()
	r.srv = srv
	r.brk = brk
	r.st = st
	r.client = client
	r.cancel = srvCancel
	r.errCh = errCh
	r.running = true
	r.bgWG.Add(1)
	r.mu.Unlock()

	go func() {
		defer r.bgWG.Done()
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		mintedAt := time.Now()
		for {
			select {
			case <-srvCtx.Done():
				return
			case <-ticker.C:
				_ = st.PruneExpiredOAuth(srvCtx)
				if owner != nil && opts.OnUIToken != nil && time.Since(mintedAt) >= standaloneUITokenTTL/2 {
					if tok, _, mErr := authSrv.MintHostUIToken(owner, hostID, standaloneUITokenTTL); mErr == nil {
						mintedAt = time.Now()
						opts.OnUIToken(tok)
					} else {
						logger.Warn("failed to renew standalone UI token", "err", mErr)
					}
				}
			}
		}
	}()

	go func() {
		logger.Info("tether-host standalone listening",
			"version", version.Version,
			"host_id", hostID,
			"addr", ln.Addr().String(),
			"public_url", publicURL,
			"mcp_url", publicURL+"/mcp",
			"local_auth", authSrv.LocalAuthEnabled(),
			"google_oidc", authSrv.GoogleOIDCConfigured(),
			"data_dir", dataDir,
		)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			if opts.OnError != nil {
				opts.OnError(err)
			}
		}
	}()

	return standaloneResult{
		LocalBaseURL: localBaseURL,
		PublicURL:    publicURL,
		UIToken:      uiTok,
	}, nil
}

func (r *standaloneRunner) Err() <-chan error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.errCh
}

func (r *standaloneRunner) Stop() {
	r.mu.Lock()
	if !r.running {
		r.mu.Unlock()
		return
	}
	srv := r.srv
	brk := r.brk
	st := r.st
	client := r.client
	cancel := r.cancel
	r.srv = nil
	r.brk = nil
	r.st = nil
	r.client = nil
	r.cancel = nil
	r.errCh = nil
	r.running = false
	r.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if srv != nil {
		shCtx, shCancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = srv.Shutdown(shCtx)
		shCancel()
	}
	if brk != nil {
		brk.Hosts().CloseAll()
	}
	r.bgWG.Wait()
	if st != nil {
		_ = st.Close()
	}
	if client != nil {
		client.ResetTaskEventCallback()
	}
}

func runStandalone(ctx context.Context, stop context.CancelFunc, client *hostagent.Client, opts standaloneOptions, logger *slog.Logger) error {
	var runner standaloneRunner
	if _, err := runner.Start(ctx, client, opts, logger); err != nil {
		return err
	}
	defer runner.Stop()

	var exitErr error
	select {
	case <-ctx.Done():
		logger.Info("shutting down tether-host standalone...")
	case err := <-runner.Err():
		exitErr = err
		stop()
	}
	return exitErr
}

func standaloneSecurityHeaders(next http.Handler) http.Handler {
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
