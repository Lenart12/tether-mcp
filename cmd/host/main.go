package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Lenart12/tether-mcp/internal/hostagent"
	"github.com/Lenart12/tether-mcp/internal/media"
	"github.com/Lenart12/tether-mcp/internal/version"
)

func main() {
	if len(os.Args) >= 3 && os.Args[1] == "__extract" {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		text, err := media.ExtractFile(ctx, os.Args[2], media.DefaultLimits())
		cancel()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if _, err := io.WriteString(os.Stdout, text); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	configPath := flag.String("config", envOr("TETHER_HOST_CONFIG", ""), "Path to persisted desktop host config JSON (default ~/.config/tether-host/config.json)")
	brokerURL := flag.String("broker", "", "Broker base or /ws/host URL (overrides config.json)")
	pairCode := flag.String("pair-code", envOr("TETHER_PAIR_CODE", ""), "Single-use pairing code from Tether on the web (Machines → Pair a computer) for first-time pairing")
	email := flag.String("email", envOr("TETHER_USER_EMAIL", ""), "Optional informational label (pairing uses --pair-code)")
	name := flag.String("name", "", "Friendly name for this desktop host (overrides config.json)")
	identityPath := flag.String("identity", envOr("TETHER_HOST_IDENTITY", ""), "Path to persisted ML-DSA-87 identity JSON")
	homeDir := flag.String("home", "", "Home directory containing skills & rules directories (overrides config.json)")
	rootsRaw := flag.String("workspaces", "", "Comma-separated workspace roots to advertise (overrides config.json)")
	defaultWS := flag.String("default-workspace", "", "Default working directory for sessions on this host (overrides config.json)")
	allowInsecureWS := flag.Bool("allow-insecure-ws", false, "Allow cleartext ws:// to non-loopback brokers (dev only)")
	securityModeFlag := flag.String("security-mode", "", "Filesystem access mode: jailed | full (overrides config.json)")
	allowShellFlag := flag.Bool("allow-shell", true, "Allow remote shell execution (run_command and manage_task) on this host")
	sleepModeFlag := flag.String("sleep-mode", "", "Prevent sleep mode: off | while_active | always (overrides config.json)")
	keepInTrayFlag := flag.Bool("keep-in-tray", true, "Keep running in the system tray when closing the window")
	startMinimizedFlag := flag.Bool("start-minimized", false, "Start hidden in the system tray")
	noUI := flag.Bool("no-ui", envOr("TETHER_HOST_NO_UI", "0") == "1", "Run headless without opening the desktop UI window")
	standalone := flag.Bool("standalone", envOr("TETHER_HOST_STANDALONE", "0") == "1" || strings.EqualFold(envOr("TETHER_HOST_STANDALONE", ""), "true"), "Run embedded single-host MCP server without a remote broker")
	listenAddr := flag.String("listen", envOr("TETHER_LISTEN_ADDR", "127.0.0.1:8787"), "Listen address for --standalone HTTP/MCP server")
	publicURL := flag.String("public-url", envOr("TETHER_PUBLIC_URL", ""), "Public base URL for --standalone OAuth/MCP endpoints (defaults to http://<listen>)")
	dataDir := flag.String("data-dir", envOr("TETHER_DATA_DIR", ""), "Data directory for --standalone SQLite database (default ~/.config/tether-host/standalone-data)")
	allowedEmail := flag.String("allowed-email", envOr("TETHER_ALLOWED_EMAILS", ""), "Comma-separated allowed emails when using Google OIDC in --standalone mode")
	installShortcut := flag.Bool("install-desktop", false, "Install Linux .desktop launcher & icon and exit")
	runSetup := flag.Bool("setup", false, "Run interactive CLI setup wizard to configure tether-host")
	showVersion := flag.Bool("version", false, "Print version information and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("tether-host %s\n", version.String())
		return
	}

	if *installShortcut {
		p, err := installDesktopShortcut()
		if err != nil {
			logger.Error("failed to install desktop shortcut", "err", err)
			os.Exit(1)
		}
		fmt.Printf("Installed Tether desktop shortcut: %s\n", p)
		return
	}

	// Collect environment variable overrides.
	envSet := map[string]bool{}
	var envVals hostagent.PersistedConfig
	if v, ok := os.LookupEnv("TETHER_BROKER_URL"); ok && strings.TrimSpace(v) != "" {
		envSet["broker_url"] = true
		envVals.BrokerURL = strings.TrimSpace(v)
	}
	if v, ok := os.LookupEnv("TETHER_HOST_NAME"); ok && strings.TrimSpace(v) != "" {
		envSet["host_name"] = true
		envVals.HostName = strings.TrimSpace(v)
	}
	if v, ok := os.LookupEnv("TETHER_HOME_DIR"); ok && strings.TrimSpace(v) != "" {
		envSet["home_dir"] = true
		envVals.HomeDir = strings.TrimSpace(v)
	}
	if v, ok := os.LookupEnv("TETHER_HOST_WORKSPACES"); ok && strings.TrimSpace(v) != "" {
		envSet["workspace_roots"] = true
		envVals.WorkspaceRoots = splitCSV(v)
	}
	if v, ok := os.LookupEnv("TETHER_HOST_DEFAULT_WORKSPACE"); ok && strings.TrimSpace(v) != "" {
		envSet["default_workspace"] = true
		envVals.DefaultWorkspace = strings.TrimSpace(v)
	}
	if v, ok := os.LookupEnv("TETHER_HOST_ALLOW_INSECURE_WS"); ok && strings.TrimSpace(v) != "" {
		envSet["allow_insecure_ws"] = true
		envVals.AllowInsecureWS = v == "1" || strings.EqualFold(v, "true")
	}
	if v, ok := os.LookupEnv("TETHER_HOST_SLEEP_MODE"); ok && strings.TrimSpace(v) != "" {
		mode, err := hostagent.NormalizeSleepMode(v)
		if err != nil {
			logger.Error("invalid TETHER_HOST_SLEEP_MODE", "err", err)
			os.Exit(1)
		}
		envSet["sleep_mode"] = true
		envVals.SleepMode = mode
	}
	if v, ok := os.LookupEnv("TETHER_HOST_KEEP_IN_TRAY"); ok && strings.TrimSpace(v) != "" {
		envSet["keep_in_tray"] = true
		envVals.KeepInTray = v == "1" || strings.EqualFold(v, "true")
	}
	if v, ok := os.LookupEnv("TETHER_HOST_START_MINIMIZED"); ok && strings.TrimSpace(v) != "" {
		envSet["start_minimized"] = true
		envVals.StartMinimized = v == "1" || strings.EqualFold(v, "true")
	}
	if v, ok := os.LookupEnv("TETHER_HOST_SECURITY_MODE"); ok && strings.TrimSpace(v) != "" {
		mode, err := hostagent.NormalizeSecurityMode(v)
		if err != nil {
			logger.Error("invalid TETHER_HOST_SECURITY_MODE", "err", err)
			os.Exit(1)
		}
		envSet["security_mode"] = true
		envVals.SecurityMode = mode
	}
	if v, ok := os.LookupEnv("TETHER_HOST_ALLOW_SHELL"); ok && strings.TrimSpace(v) != "" {
		envSet["allow_shell"] = true
		envVals.AllowShell = v == "1" || strings.EqualFold(v, "true")
	}
	if v, ok := os.LookupEnv("TETHER_HOST_STANDALONE"); ok && strings.TrimSpace(v) != "" {
		envSet["standalone"] = true
		envVals.Standalone = v == "1" || strings.EqualFold(v, "true")
	}
	if v, ok := os.LookupEnv("TETHER_LISTEN_ADDR"); ok && strings.TrimSpace(v) != "" {
		envSet["standalone_listen"] = true
		envVals.StandaloneListen = strings.TrimSpace(v)
	}
	if v, ok := os.LookupEnv("TETHER_PUBLIC_URL"); ok && strings.TrimSpace(v) != "" {
		envSet["standalone_public_url"] = true
		envVals.StandalonePublicURL = strings.TrimSpace(v)
	}

	// Collect explicitly passed CLI flag overrides (CLI > Env > config.json > defaults).
	cliOverrides := map[string]bool{}
	var cliVals hostagent.PersistedConfig
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "broker":
			cliOverrides["broker_url"] = true
			cliVals.BrokerURL = strings.TrimSpace(*brokerURL)
		case "name":
			cliOverrides["host_name"] = true
			cliVals.HostName = strings.TrimSpace(*name)
		case "home":
			cliOverrides["home_dir"] = true
			cliVals.HomeDir = strings.TrimSpace(*homeDir)
		case "workspaces":
			cliOverrides["workspace_roots"] = true
			cliVals.WorkspaceRoots = splitCSV(*rootsRaw)
		case "default-workspace":
			cliOverrides["default_workspace"] = true
			cliVals.DefaultWorkspace = strings.TrimSpace(*defaultWS)
		case "allow-insecure-ws":
			cliOverrides["allow_insecure_ws"] = true
			cliVals.AllowInsecureWS = *allowInsecureWS
		case "sleep-mode":
			mode, err := hostagent.NormalizeSleepMode(*sleepModeFlag)
			if err != nil {
				logger.Error("invalid --sleep-mode flag", "err", err)
				os.Exit(1)
			}
			cliOverrides["sleep_mode"] = true
			cliVals.SleepMode = mode
		case "keep-in-tray":
			cliOverrides["keep_in_tray"] = true
			cliVals.KeepInTray = *keepInTrayFlag
		case "start-minimized":
			cliOverrides["start_minimized"] = true
			cliVals.StartMinimized = *startMinimizedFlag
		case "security-mode":
			mode, err := hostagent.NormalizeSecurityMode(*securityModeFlag)
			if err != nil {
				logger.Error("invalid --security-mode flag", "err", err)
				os.Exit(1)
			}
			cliOverrides["security_mode"] = true
			cliVals.SecurityMode = mode
		case "allow-shell":
			cliOverrides["allow_shell"] = true
			cliVals.AllowShell = *allowShellFlag
		case "standalone":
			cliOverrides["standalone"] = true
			cliVals.Standalone = *standalone
		case "listen":
			cliOverrides["standalone_listen"] = true
			cliVals.StandaloneListen = strings.TrimSpace(*listenAddr)
		case "public-url":
			cliOverrides["standalone_public_url"] = true
			cliVals.StandalonePublicURL = strings.TrimSpace(*publicURL)
		}
	})

	cfgMgr, err := hostagent.NewConfigManager(*configPath, envVals, envSet, cliVals, cliOverrides)
	if err != nil {
		logger.Error("failed to load host config", "err", err)
		os.Exit(1)
	}
	eff := cfgMgr.Effective()
	headless := *noUI || !desktopBuild
	activePairCode := *pairCode

	if *runSetup {
		res, sErr := runInteractiveSetupWithOptions(os.Stdin, os.Stdout, cfgMgr, true)
		if sErr != nil {
			if errors.Is(sErr, errSetupAborted) {
				fmt.Fprintln(os.Stderr, "\nSetup canceled; no changes were saved.")
				os.Exit(1)
			}
			logger.Error("setup failed", "err", sErr)
			os.Exit(1)
		}
		if activePairCode == "" && res.PairingCode != "" {
			activePairCode = res.PairingCode
		}
		if !res.StartNow {
			return
		}
		eff = cfgMgr.Effective()
	} else if headless && !eff.Standalone && strings.TrimSpace(eff.BrokerURL) == "" {
		if !isInteractiveTerminal(os.Stdin) {
			logger.Error("tether-host is not configured: pass --broker <url> (or --standalone), or run interactively with --setup")
			os.Exit(1)
		}
		res, sErr := runInteractiveSetupWithOptions(os.Stdin, os.Stdout, cfgMgr, false)
		if sErr != nil {
			if errors.Is(sErr, errSetupAborted) {
				fmt.Fprintln(os.Stderr, "\nSetup canceled; no changes were saved.")
				os.Exit(1)
			}
			logger.Error("setup failed", "err", sErr)
			os.Exit(1)
		}
		if activePairCode == "" && res.PairingCode != "" {
			activePairCode = res.PairingCode
		}
		eff = cfgMgr.Effective()
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	allowShell := eff.AllowShell
	client, err := hostagent.NewClient(hostagent.Config{
		BrokerURL:        eff.BrokerURL,
		AllowInsecureWS:  eff.AllowInsecureWS,
		PairingCode:      activePairCode,
		UserEmail:        *email,
		HostName:         eff.HostName,
		IdentityPath:     *identityPath,
		HomeDir:          eff.HomeDir,
		WorkspaceRoots:   eff.WorkspaceRoots,
		DefaultWorkspace: eff.DefaultWorkspace,
		SecurityMode:     eff.SecurityMode,
		AllowShell:       &allowShell,
		DirectoryRules:   eff.DirectoryRules,
		Interactive:      !headless,
		OnStatusChange: func(status, msg string) {
			logger.Info("host tunnel status", "status", status, "message", msg)
		},
	})
	if err != nil {
		logger.Error("failed to initialize tether-host client", "err", err)
		os.Exit(1)
	}

	explicitStandalone := *standalone && (cliOverrides["standalone"] || envSet["standalone"])
	if explicitStandalone || (headless && eff.Standalone) {
		effListen := strings.TrimSpace(eff.StandaloneListen)
		if effListen == "" {
			effListen = "127.0.0.1:8787"
		}
		defer client.Executor().StopAllTasks()
		if err := runStandalone(ctx, stop, client, standaloneOptions{
			ListenAddr:    effListen,
			PublicURL:     eff.StandalonePublicURL,
			DataDir:       *dataDir,
			AllowedEmails: splitCSV(*allowedEmail),
		}, logger); err != nil {
			logger.Error("standalone server exited with error", "err", err)
			os.Exit(1)
		}
		logger.Info("tether-host stopped")
		return
	}

	rt := hostagent.NewDesktopRuntime(client, cfgMgr)
	defer func() {
		rt.Close()
		client.Executor().StopAllTasks()
	}()

	logger.Info("starting tether-host",
		"version", version.Version,
		"host_id", client.Identity().HostID,
		"broker", eff.BrokerURL,
		"headless", headless,
		"sleep_mode", eff.SleepMode,
		"security_mode", eff.SecurityMode,
		"allow_shell", eff.AllowShell,
	)

	if headless {
		go rt.RunBackground(ctx)
		client.Run(ctx)
		logger.Info("tether-host stopped")
		return
	}

	if err := runDesktopUI(ctx, stop, client, rt, cfgMgr, logger); err != nil {
		logger.Error("desktop UI exited with error", "err", err)
		os.Exit(1)
	}
	logger.Info("tether-host stopped")
}

func splitCSV(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
