//go:build !desktop

package main

import (
	"context"
	"errors"
	"log/slog"

	"github.com/Lenart12/tether-mcp/internal/hostagent"
)

const desktopBuild = false

func runDesktopUI(_ context.Context, _ context.CancelFunc, _ *hostagent.Client, _ *hostagent.DesktopRuntime, _ *hostagent.ConfigManager, _ *slog.Logger) error {
	return errors.New("desktop UI is not included in the headless build of tether-host")
}

func installDesktopShortcut() (string, error) {
	return "", errors.New("desktop shortcut installation requires the desktop build of tether-host")
}
