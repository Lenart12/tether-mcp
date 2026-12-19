//go:build !windows

package hostagent

import (
	"os/exec"
	"runtime"
	"strings"
)

// ConfigureOSNotifications is a no-op on non-Windows platforms.
func ConfigureOSNotifications(_ []byte, _ func()) {}

func sendPlatformNotification(title, body, level string) {
	switch runtime.GOOS {
	case "linux":
		if path, err := exec.LookPath("notify-send"); err == nil {
			timeoutMs := "8000"
			if strings.EqualFold(level, "attention") || strings.EqualFold(level, "warning") {
				timeoutMs = "12000"
			}
			startAndReap(exec.Command(path, "-u", "normal", "-t", timeoutMs, "-a", "Tether", "-i", "tether-host", "-h", "string:desktop-entry:tether-host", "--", title, body))
		}
	case "darwin":
		if path, err := exec.LookPath("osascript"); err == nil {
			cmd := exec.Command(path,
				"-e", "on run argv",
				"-e", "display notification item 1 of argv with title item 2 of argv",
				"-e", "end run",
				"--", body, title,
			)
			startAndReap(cmd)
		}
	}
}
