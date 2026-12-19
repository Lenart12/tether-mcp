//go:build windows

package hostagent

import (
	"bytes"
	"encoding/xml"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"git.sr.ht/~jackmordaunt/go-toast/v2/wintoast"
	"golang.org/x/sys/windows/registry"
)

const (
	winToastAppID = "Tether"
	winToastGUID  = "{B0A70DE0-CCB7-4159-85B4-1991678A5D61}"
)

type winToastRequest struct {
	title string
	body  string
	level string
}

var (
	winNotifyMu         sync.RWMutex
	winNotifyIconPNG    []byte
	winNotifyOnActivate func()

	winNotifyWorkerOnce sync.Once
	winNotifyCh         chan winToastRequest
)

// ConfigureOSNotifications registers the app icon and click callback used by Windows toast notifications.
func ConfigureOSNotifications(iconPNG []byte, onActivate func()) {
	winNotifyMu.Lock()
	if len(iconPNG) > 0 {
		winNotifyIconPNG = append([]byte(nil), iconPNG...)
	}
	winNotifyOnActivate = onActivate
	winNotifyMu.Unlock()

	ensureWinToastWorker()
}

func sendPlatformNotification(title, body, level string) {
	ensureWinToastWorker()
	select {
	case winNotifyCh <- winToastRequest{title: title, body: body, level: level}:
	default:
		slog.Debug("dropping desktop notification: queue full", "title", title)
	}
}

func ensureWinToastWorker() {
	winNotifyWorkerOnce.Do(func() {
		winNotifyCh = make(chan winToastRequest, 32)
		go runWinToastWorker(winNotifyCh)
	})
}

// runWinToastWorker serializes WinRT toast calls on a dedicated MTA OS thread
// so RoInitialize(RO_INIT_MULTITHREADED) never runs on Wails's STA UI thread.
func runWinToastWorker(ch <-chan winToastRequest) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	iconPath := initWinToastIdentity()
	for req := range ch {
		if iconPath == "" {
			iconPath = writeWinToastIcon()
			if iconPath != "" {
				upsertWinToastRegistry(iconPath)
			}
		}
		xmlDoc := buildWinToastXML(req.title, req.body, req.level, iconPath)
		if err := wintoast.Push(winToastAppID, xmlDoc); err != nil {
			slog.Warn("windows toast notification failed", "err", err)
		}
	}
}

func initWinToastIdentity() string {
	setProcessExplicitAppUserModelID(winToastAppID)

	iconPath := writeWinToastIcon()
	upsertWinToastRegistry(iconPath)

	exePath, _ := os.Executable()
	if err := wintoast.SetAppData(wintoast.AppData{
		AppID:         winToastAppID,
		GUID:          winToastGUID,
		IconPath:      iconPath,
		ActivationExe: exePath,
	}); err != nil {
		slog.Debug("wintoast SetAppData failed", "err", err)
	}

	wintoast.SetActivationCallback(func(_, _ string, _ []wintoast.UserData) {
		winNotifyMu.RLock()
		fn := winNotifyOnActivate
		winNotifyMu.RUnlock()
		if fn != nil {
			go fn()
		}
	})

	return iconPath
}

func setProcessExplicitAppUserModelID(appID string) {
	p, err := syscall.UTF16PtrFromString(appID)
	if err != nil {
		return
	}
	shell32 := syscall.NewLazyDLL("shell32.dll")
	proc := shell32.NewProc("SetCurrentProcessExplicitAppUserModelID")
	if err := proc.Find(); err != nil {
		return
	}
	_, _, _ = proc.Call(uintptr(unsafe.Pointer(p)))
}

func writeWinToastIcon() string {
	winNotifyMu.RLock()
	pngData := winNotifyIconPNG
	winNotifyMu.RUnlock()
	if len(pngData) == 0 {
		return ""
	}
	base := strings.TrimSpace(os.Getenv("LOCALAPPDATA"))
	if base == "" {
		base, _ = os.UserCacheDir()
	}
	if base == "" {
		return ""
	}
	dir := filepath.Join(base, "tether-host")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	dst := filepath.Join(dir, "tether-icon.png")
	if err := os.WriteFile(dst, pngData, 0o644); err != nil {
		return ""
	}
	return dst
}

func upsertWinToastRegistry(iconPath string) {
	appKeyPath := `Software\Classes\AppUserModelId\` + winToastAppID
	if k, _, err := registry.CreateKey(registry.CURRENT_USER, appKeyPath, registry.SET_VALUE); err == nil {
		_ = k.SetStringValue("DisplayName", winToastAppID)
		if iconPath != "" {
			_ = k.SetStringValue("IconUri", iconPath)
		}
		_ = k.Close()
	}

	settingsPath := `Software\Microsoft\Windows\CurrentVersion\Notifications\Settings\` + winToastAppID
	if k, _, err := registry.CreateKey(registry.CURRENT_USER, settingsPath, registry.SET_VALUE); err == nil {
		_ = k.SetDWordValue("ShowInActionCenter", 1)
		_ = k.Close()
	}
}

func buildWinToastXML(title, body, level, iconPath string) string {
	duration := "short"
	if strings.EqualFold(level, "attention") || strings.EqualFold(level, "warning") {
		duration = "long"
	}

	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	b.WriteString(`<toast activationType="foreground" duration="`)
	b.WriteString(duration)
	b.WriteString(`"><visual><binding template="ToastGeneric">`)
	if iconPath != "" {
		b.WriteString(`<image placement="appLogoOverride" src="`)
		_ = xml.EscapeText(&b, []byte(iconPath))
		b.WriteString(`"/>`)
	}
	if title != "" {
		b.WriteString(`<text hint-maxLines="1">`)
		_ = xml.EscapeText(&b, []byte(title))
		b.WriteString(`</text>`)
	}
	if body != "" {
		b.WriteString(`<text>`)
		_ = xml.EscapeText(&b, []byte(body))
		b.WriteString(`</text>`)
	}
	b.WriteString(`</binding></visual><audio src="ms-winsoundevent:Notification.Default"/></toast>`)
	return b.String()
}
