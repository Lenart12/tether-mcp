//go:build desktop

package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fyne.io/systray"
	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/linux"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"

	"github.com/Lenart12/tether-mcp/internal/hostagent"
	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/version"
	"github.com/Lenart12/tether-mcp/web"
)

const desktopBuild = true

//go:embed assets/icon-64.png
var tetherTrayIconPNG []byte

//go:embed assets/icon-256.png
var tetherWindowIconPNG []byte

// fyne systray on Windows only accepts ICO bytes.
//
//go:embed assets/icon.ico
var tetherTrayIconICO []byte

// HostBridge exposes native desktop host controls and dialogs to the embedded React UI via Wails bindings.
type HostBridge struct {
	appCtx        context.Context
	appCancel     context.CancelFunc
	client        *hostagent.Client
	rt            *hostagent.DesktopRuntime
	cfgMgr        *hostagent.ConfigManager
	logger        *slog.Logger
	standalone    *standaloneRunner
	tray          *trayController
	updateChecker *version.Checker

	mu        sync.RWMutex
	wailsCtx  context.Context
	forceQuit atomic.Bool
}

func newHostBridge(appCtx context.Context, appCancel context.CancelFunc, client *hostagent.Client, rt *hostagent.DesktopRuntime, cfgMgr *hostagent.ConfigManager, logger *slog.Logger) *HostBridge {
	return &HostBridge{
		appCtx:        appCtx,
		appCancel:     appCancel,
		client:        client,
		rt:            rt,
		cfgMgr:        cfgMgr,
		logger:        logger,
		standalone:    &standaloneRunner{},
		updateChecker: version.NewChecker(version.Version),
	}
}

// CheckForUpdates returns cached or fresh GitHub Releases update status for tether-host.
func (b *HostBridge) CheckForUpdates(force bool) version.UpdateInfo {
	return b.updateChecker.Check(b.appCtx, force)
}

func (b *HostBridge) setWailsCtx(ctx context.Context) {
	b.mu.Lock()
	b.wailsCtx = ctx
	b.mu.Unlock()
}

func (b *HostBridge) getWailsCtx() context.Context {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.wailsCtx
}

func (b *HostBridge) emit(event string, data any) {
	ctx := b.getWailsCtx()
	if ctx != nil {
		wailsruntime.EventsEmit(ctx, event, data)
	}
}

// ShowWindow brings the desktop window to the foreground (used by tray & SingleInstanceLock).
func (b *HostBridge) ShowWindow() {
	ctx := b.getWailsCtx()
	if ctx == nil {
		return
	}
	wailsruntime.WindowShow(ctx)
	wailsruntime.WindowUnminimise(ctx)
}

// GetHostStatus returns the live desktop host tunnel, sleep, and notification snapshot.
func (b *HostBridge) GetHostStatus() hostagent.HostStatusSnapshot {
	return b.rt.Snapshot()
}

// GetHostConfig returns stored config.json values, effective merged values, and CLI-overridden keys.
func (b *HostBridge) GetHostConfig() hostagent.ConfigView {
	return b.rt.ConfigView()
}

// SaveHostConfig updates ~/.config/tether-host/config.json and applies changes immediately.
func (b *HostBridge) SaveHostConfig(patch hostagent.ConfigPatch) (hostagent.ConfigView, error) {
	return b.rt.ApplyConfigPatch(patch)
}

// ReconnectHost immediately restarts the broker WebSocket tunnel.
func (b *HostBridge) ReconnectHost() {
	b.client.Reconnect()
}

// StartStandalone starts the embedded standalone MCP server and switches the desktop UI to it.
func (b *HostBridge) StartStandalone(listenAddr, publicURL string) error {
	return b.startStandaloneServer(listenAddr, publicURL, true)
}

func (b *HostBridge) startStandaloneServer(listenAddr, publicURL string, persist bool) error {
	listenAddr = strings.TrimSpace(listenAddr)
	if listenAddr == "" {
		listenAddr = "127.0.0.1:8787"
	}
	publicURL = strings.TrimRight(strings.TrimSpace(publicURL), "/")

	res, err := b.standalone.Start(b.appCtx, b.client, standaloneOptions{
		ListenAddr: listenAddr,
		PublicURL:  publicURL,
		OnLocalCode: func(code string, expiresAt time.Time) {
			b.rt.SetLocalAuthCode(code, expiresAt)
			b.rt.RecordNotification(protocol.DesktopNotifyPayload{
				Title: "Sign-in code",
				Body:  fmt.Sprintf("Enter %s in your browser to finish signing in.", code),
				Level: "attention",
			})
		},
		OnLocalCodeConsumed: func() {
			b.rt.ClearLocalAuthCode()
		},
		OnUIToken: b.rt.SetStandaloneUIToken,
		OnError: func(err error) {
			b.logger.Error("standalone server stopped", "err", err)
			b.rt.ClearStandaloneBackend()
			b.rt.SetStatus("error", "Standalone server stopped: "+err.Error())
		},
	}, b.logger)
	if err != nil {
		return err
	}

	if persist {
		standaloneTrue := true
		empty := ""
		if _, err := b.rt.ApplyConfigPatch(hostagent.ConfigPatch{
			BrokerURL:           &empty,
			Standalone:          &standaloneTrue,
			StandaloneListen:    &listenAddr,
			StandalonePublicURL: &publicURL,
		}); err != nil {
			b.standalone.Stop()
			return err
		}
	} else {
		eff := b.cfgMgr.Effective()
		b.client.UpdateConfig("", eff.HostName, eff.DefaultWorkspace, eff.WorkspaceRoots, eff.HomeDir, eff.AllowInsecureWS, "", true)
	}

	b.rt.SetStandaloneBackend(res.LocalBaseURL, res.PublicURL, res.UIToken)
	return nil
}

// DismissLocalAuthCode clears the displayed standalone OAuth approval code banner.
func (b *HostBridge) DismissLocalAuthCode() {
	b.rt.ClearLocalAuthCode()
}

// Disconnect signs out of the current remote broker or standalone server and returns to the connect screen.
func (b *HostBridge) Disconnect() error {
	b.standalone.Stop()
	b.rt.ClearStandaloneBackend()

	empty := ""
	standaloneFalse := false
	if _, err := b.rt.ApplyConfigPatch(hostagent.ConfigPatch{
		BrokerURL:  &empty,
		Standalone: &standaloneFalse,
	}); err != nil {
		return err
	}

	eff := b.cfgMgr.Effective()
	b.client.UpdateConfig("", eff.HostName, eff.DefaultWorkspace, eff.WorkspaceRoots, eff.HomeDir, eff.AllowInsecureWS, "", true)
	b.client.ClearUIToken()
	b.rt.SetStatus("unconfigured", "Enter the server address and pairing code to connect.")
	return nil
}

// SyncConfigsNow pushes all watched skills & rules directories immediately.
func (b *HostBridge) SyncConfigsNow() {
	b.client.SyncConfigsNow()
}

// TestNotification fires a local test OS notification through the desktop notifier.
func (b *HostBridge) TestNotification() {
	b.rt.RecordNotification(protocol.DesktopNotifyPayload{
		Title: "Tether",
		Body:  "Notifications are working.",
		Level: "info",
	})
}

// ClearNotifications clears the in-memory desktop notification log.
func (b *HostBridge) ClearNotifications() {
	b.rt.ClearNotifications()
}

// PickDirectory opens a native OS folder selection dialog.
func (b *HostBridge) PickDirectory(title, defaultDir string) (string, error) {
	ctx := b.getWailsCtx()
	if ctx == nil {
		return "", errors.New("desktop window not ready")
	}
	if strings.TrimSpace(title) == "" {
		title = "Select Folder"
	}
	if defaultDir != "" {
		if info, err := os.Stat(defaultDir); err != nil || !info.IsDir() {
			defaultDir = ""
		}
	}
	return wailsruntime.OpenDirectoryDialog(ctx, wailsruntime.OpenDialogOptions{
		Title:            title,
		DefaultDirectory: defaultDir,
	})
}

// DownloadWorkspaceFile opens a native Save File dialog and downloads a persistent sandbox file.
func (b *HostBridge) DownloadWorkspaceFile(workspace, relPath string) (string, error) {
	ctx := b.getWailsCtx()
	if ctx == nil {
		return "", errors.New("desktop window not ready")
	}
	defName := filepath.Base(relPath)
	if relPath == "" {
		defName = workspace + ".zip"
	}
	dest, err := wailsruntime.SaveFileDialog(ctx, wailsruntime.SaveDialogOptions{
		Title:           "Save Workspace File",
		DefaultFilename: defName,
	})
	if err != nil || strings.TrimSpace(dest) == "" {
		return "", err
	}
	if err := b.rt.DownloadWorkspaceFile(b.appCtx, workspace, relPath, dest); err != nil {
		return "", err
	}
	return dest, nil
}

// OpenExternalURL opens a validated http/https URL in the user's default browser.
func (b *HostBridge) OpenExternalURL(rawURL string) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return
	}
	if ctx := b.getWailsCtx(); ctx != nil {
		wailsruntime.BrowserOpenURL(ctx, u.String())
		return
	}
	hostagent.OpenInBrowser(u.String())
}

// QuitApp exits the entire desktop host application (bypassing hide-to-tray).
func (b *HostBridge) QuitApp() {
	b.forceQuit.Store(true)
	b.appCancel()
	if ctx := b.getWailsCtx(); ctx != nil {
		wailsruntime.Quit(ctx)
	}
}

func runDesktopUI(appCtx context.Context, appCancel context.CancelFunc, client *hostagent.Client, rt *hostagent.DesktopRuntime, cfgMgr *hostagent.ConfigManager, logger *slog.Logger) error {
	distFS, err := web.DistFS()
	if err != nil {
		return fmt.Errorf("load embedded web UI: %w", err)
	}
	bridge := newHostBridge(appCtx, appCancel, client, rt, cfgMgr, logger)
	hostagent.ConfigureOSNotifications(tetherWindowIconPNG, bridge.ShowWindow)
	trayIcon := tetherTrayIconPNG
	if runtime.GOOS == "windows" {
		trayIcon = tetherTrayIconICO
	}
	tray := newTrayController(bridge, rt, trayIcon)
	bridge.tray = tray

	rt.SetStatusListener(func(snap hostagent.HostStatusSnapshot) {
		bridge.emit("tether:host-status", snap)
		tray.UpdateStatus(snap)
	})
	rt.SetConfigListener(func(cfg hostagent.ConfigView) {
		bridge.emit("tether:host-config", cfg)
	})
	rt.SetSSEStateListener(func(connected bool) {
		bridge.emit("tether:sse-state", connected)
	})
	rt.SetUIEventListener(func(ev protocol.UIStreamEvent) {
		bridge.emit("tether:ui-event", ev)
	})

	eff := cfgMgr.Effective()

	// Wayland shells take the window icon only from a .desktop file matching the app id.
	// Skip when a system package already installed /usr/share/applications/tether-host.desktop.
	if runtime.GOOS == "linux" && !hasSystemDesktopShortcut() {
		if _, err := installDesktopShortcut(); err != nil {
			logger.Warn("desktop shortcut install failed", "err", err)
		}
	}

	// Cancel Wails if OS signal (SIGINT/SIGTERM) cancels appCtx.
	go func() {
		<-appCtx.Done()
		bridge.forceQuit.Store(true)
		if ctx := bridge.getWailsCtx(); ctx != nil {
			wailsruntime.Quit(ctx)
		}
	}()

	singleInstanceID := "tether-mcp-host-desktop-v1"
	if version.IsDev() {
		singleInstanceID = "tether-mcp-host-desktop-dev-v1"
	}

	err = wails.Run(&options.App{
		Title:            "Tether",
		Width:            1280,
		Height:           820,
		MinWidth:         900,
		MinHeight:        600,
		StartHidden:      eff.StartMinimized,
		Frameless:        true, // the web UI draws its own top bar with window controls
		BackgroundColour: &options.RGBA{R: 25, G: 25, B: 28, A: 255},
		AssetServer: &assetserver.Options{
			Assets:  distFS,
			Handler: rt.BrokerProxyHandler(),
		},
		SingleInstanceLock: &options.SingleInstanceLock{
			UniqueId: singleInstanceID,
			OnSecondInstanceLaunch: func(_ options.SecondInstanceData) {
				logger.Info("second tether-host launch detected; focusing existing window")
				bridge.ShowWindow()
			},
		},
		OnStartup: func(ctx context.Context) {
			bridge.setWailsCtx(ctx)
			tray.Start()
			if eff := cfgMgr.Effective(); eff.Standalone {
				if err := bridge.startStandaloneServer(eff.StandaloneListen, eff.StandalonePublicURL, false); err != nil {
					logger.Error("failed to start embedded standalone server on startup", "err", err)
					rt.SetStatus("error", fmt.Sprintf("Standalone server failed: %v", err))
				}
			}
			go client.Run(appCtx)
			go rt.RunBackground(appCtx)
		},
		OnDomReady: func(ctx context.Context) {
			makeFrameless()
			bridge.emit("tether:host-status", rt.Snapshot())
			bridge.emit("tether:host-config", rt.ConfigView())
		},
		OnBeforeClose: func(ctx context.Context) bool {
			if !bridge.forceQuit.Load() && cfgMgr.Effective().KeepInTray {
				wailsruntime.WindowHide(ctx)
				return true
			}
			return false
		},
		OnShutdown: func(_ context.Context) {
			bridge.forceQuit.Store(true)
			bridge.standalone.Stop()
			appCancel()
			tray.Stop()
		},
		Bind: []interface{}{bridge},
		Windows: &windows.Options{
			Theme: windows.SystemDefault,
		},
		Linux: &linux.Options{
			Icon:             tetherWindowIconPNG,
			ProgramName:      "tether-host",
			WebviewGpuPolicy: linux.WebviewGpuPolicyOnDemand,
		},
	})
	return err
}

// trayController manages the native OS system tray icon and menu alongside Wails.
type trayController struct {
	bridge *HostBridge
	rt     *hostagent.DesktopRuntime
	icon   []byte

	mu           sync.Mutex
	started      bool
	stopFn       func()
	doneCh       chan struct{}
	mStatus      *systray.MenuItem
	mSleepOff    *systray.MenuItem
	mSleepActive *systray.MenuItem
	mSleepAlways *systray.MenuItem
	ready        bool
}

func newTrayController(bridge *HostBridge, rt *hostagent.DesktopRuntime, icon []byte) *trayController {
	return &trayController{
		bridge: bridge,
		rt:     rt,
		icon:   icon,
		doneCh: make(chan struct{}),
	}
}

func (t *trayController) Start() {
	t.mu.Lock()
	if t.started {
		t.mu.Unlock()
		return
	}
	t.started = true
	t.mu.Unlock()

	startFn, endFn := systray.RunWithExternalLoop(t.onReady, func() {})
	t.mu.Lock()
	t.stopFn = endFn
	t.mu.Unlock()
	go startFn()
}

func (t *trayController) Stop() {
	t.mu.Lock()
	if !t.started {
		t.mu.Unlock()
		return
	}
	stopFn := t.stopFn
	t.stopFn = nil
	t.ready = false
	select {
	case <-t.doneCh:
	default:
		close(t.doneCh)
	}
	t.mu.Unlock()

	if stopFn != nil {
		stopFn()
	}
}

func (t *trayController) onReady() {
	systray.SetIcon(t.icon)
	systray.SetTitle("Tether")
	systray.SetTooltip("Tether")
	systray.SetOnTapped(func() {
		t.bridge.ShowWindow()
	})

	mOpen := systray.AddMenuItem("Open Tether", "Show the Tether workspace window")
	mStatus := systray.AddMenuItem("Connecting…", "Connection status")
	mStatus.Disable()

	systray.AddSeparator()
	mSleepParent := systray.AddMenuItem("Keep awake", "Stop this computer from sleeping")
	mSleepOff := mSleepParent.AddSubMenuItemCheckbox("Off", "Let this computer sleep normally", false)
	mSleepActive := mSleepParent.AddSubMenuItemCheckbox("While working", "Stay awake while Gemini is working on this computer", false)
	mSleepAlways := mSleepParent.AddSubMenuItemCheckbox("Always", "Stay awake while Tether is running", false)

	systray.AddSeparator()
	mSync := systray.AddMenuItem("Sync skills & rules", "Push local skills and rules now")
	mQuit := systray.AddMenuItem("Quit Tether", "Disconnect and exit")

	t.mu.Lock()
	t.mStatus = mStatus
	t.mSleepOff = mSleepOff
	t.mSleepActive = mSleepActive
	t.mSleepAlways = mSleepAlways
	t.ready = true
	t.mu.Unlock()

	t.UpdateStatus(t.rt.Snapshot())

	go func() {
		for {
			select {
			case <-t.doneCh:
				return
			case <-mOpen.ClickedCh:
				t.bridge.ShowWindow()
			case <-mSleepOff.ClickedCh:
				_, _ = t.rt.SetSleepMode(hostagent.SleepModeOff)
			case <-mSleepActive.ClickedCh:
				_, _ = t.rt.SetSleepMode(hostagent.SleepModeWhileActive)
			case <-mSleepAlways.ClickedCh:
				_, _ = t.rt.SetSleepMode(hostagent.SleepModeAlways)
			case <-mSync.ClickedCh:
				t.bridge.SyncConfigsNow()
			case <-mQuit.ClickedCh:
				t.bridge.QuitApp()
				return
			}
		}
	}()
}

func (t *trayController) UpdateStatus(snap hostagent.HostStatusSnapshot) {
	t.mu.Lock()
	if !t.ready {
		t.mu.Unlock()
		return
	}
	mStatus := t.mStatus
	mOff := t.mSleepOff
	mAct := t.mSleepActive
	mAlw := t.mSleepAlways
	t.mu.Unlock()

	label := "Offline"
	switch snap.Status {
	case "online", "connected":
		if snap.Standalone {
			label = "Standalone (" + snap.HostName + ")"
		} else {
			label = "Connected as " + snap.HostName
		}
	case "pending":
		label = "Waiting for approval"
	case "starting", "connecting", "reconnecting":
		label = "Connecting…"
	}
	if snap.SleepInhibited {
		label += " · Keeping awake"
	}
	mStatus.SetTitle(label)

	setCheck := func(item *systray.MenuItem, checked bool) {
		if checked {
			item.Check()
		} else {
			item.Uncheck()
		}
	}
	setCheck(mOff, snap.SleepMode == hostagent.SleepModeOff)
	setCheck(mAct, snap.SleepMode == hostagent.SleepModeWhileActive)
	setCheck(mAlw, snap.SleepMode == hostagent.SleepModeAlways)
}

func hasSystemDesktopShortcut() bool {
	if version.IsDev() {
		return false
	}
	if _, err := os.Stat("/usr/share/applications/tether-host.desktop"); err != nil {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return exe == "/usr/bin/tether-host" || exe == "/usr/local/bin/tether-host"
}

// installDesktopShortcut writes a Freedesktop .desktop entry and PNG app icons on Linux.
func installDesktopShortcut() (string, error) {
	if runtime.GOOS != "linux" {
		return "", fmt.Errorf("automatic desktop shortcut installation is currently supported on Linux (got %s)", runtime.GOOS)
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve executable path: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", errors.New("could not determine user home directory")
	}

	icons := []struct {
		size string
		data []byte
	}{
		{"256x256", tetherWindowIconPNG},
		{"64x64", tetherTrayIconPNG},
	}
	for _, ic := range icons {
		iconDir := filepath.Join(home, ".local", "share", "icons", "hicolor", ic.size, "apps")
		if err := os.MkdirAll(iconDir, 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(iconDir, "tether-host.png"), ic.data, 0o644); err != nil {
			return "", err
		}
	}

	appDir := filepath.Join(home, ".local", "share", "applications")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		return "", err
	}

	desktopFile := "tether-host.desktop"
	appName := "Tether"
	genericName := "Tether desktop app"
	if version.IsDev() {
		desktopFile = "tether-host-dev.desktop"
		appName = "Tether (dev)"
		genericName = "Tether desktop app (dev)"
	}
	desktopPath := filepath.Join(appDir, desktopFile)

	execQuoted := exe
	if strings.ContainsAny(exe, " \t\"'\\") {
		execQuoted = fmt.Sprintf("%q", exe)
	}
	entry := fmt.Sprintf(`[Desktop Entry]
Type=Application
Version=1.0
Name=%s
GenericName=%s
Comment=Let AI assistants work on this computer through Tether
Exec=%s
Icon=tether-host
Terminal=false
Categories=Development;Utility;
StartupNotify=true
StartupWMClass=tether-host
`, appName, genericName, execQuoted)

	if err := os.WriteFile(desktopPath, []byte(entry), 0o644); err != nil {
		return "", err
	}
	return desktopPath, nil
}
