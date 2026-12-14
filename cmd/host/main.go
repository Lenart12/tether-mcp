package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/Lenart12/tether-mcp/internal/hostagent"
	"github.com/Lenart12/tether-mcp/internal/version"
)

func main() {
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
	sleepModeFlag := flag.String("sleep-mode", "", "Prevent sleep mode: off | while_active | always (overrides config.json)")
	keepInTrayFlag := flag.Bool("keep-in-tray", true, "Keep running in the system tray when closing the window")
	startMinimizedFlag := flag.Bool("start-minimized", false, "Start hidden in the system tray")
	noUI := flag.Bool("no-ui", envOr("TETHER_HOST_NO_UI", "0") == "1", "Run headless without opening the desktop UI window")
	installShortcut := flag.Bool("install-desktop", false, "Install Linux .desktop launcher & icon and exit")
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
		}
	})

	cfgMgr, err := hostagent.NewConfigManager(*configPath, envVals, envSet, cliVals, cliOverrides)
	if err != nil {
		logger.Error("failed to load host config", "err", err)
		os.Exit(1)
	}
	eff := cfgMgr.Effective()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	client, err := hostagent.NewClient(hostagent.Config{
		BrokerURL:        eff.BrokerURL,
		AllowInsecureWS:  eff.AllowInsecureWS,
		PairingCode:      *pairCode,
		UserEmail:        *email,
		HostName:         eff.HostName,
		IdentityPath:     *identityPath,
		HomeDir:          eff.HomeDir,
		WorkspaceRoots:   eff.WorkspaceRoots,
		DefaultWorkspace: eff.DefaultWorkspace,
		Interactive:      !*noUI,
		OnStatusChange: func(status, msg string) {
			logger.Info("host tunnel status", "status", status, "message", msg)
		},
	})
	if err != nil {
		logger.Error("failed to initialize tether-host client", "err", err)
		os.Exit(1)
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
		"headless", *noUI,
		"sleep_mode", eff.SleepMode,
	)

	if *noUI {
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
