package version

import (
	"fmt"
	"strconv"
	"strings"
)

// Populated at build time via -ldflags.
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

// String returns a human-readable build version summary.
func String() string {
	return fmt.Sprintf("%s (commit %s, built %s)", Version, Commit, Date)
}

// DefaultSandboxImage returns the sandbox image matching this broker build.
func DefaultSandboxImage() string {
	return defaultSandboxImageFor(Version)
}

func defaultSandboxImageFor(raw string) string {
	if isDevVersion(raw) {
		return "tether-sandbox:latest"
	}
	return "ghcr.io/lenart12/tether-sandbox:" + strings.TrimPrefix(strings.TrimSpace(raw), "v")
}

// IsDev reports whether the current binary is a development build rather than a tagged release.
func IsDev() bool {
	return isDevVersion(Version)
}

func isDevVersion(raw string) bool {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "v") {
		return true
	}
	_, _, _, pre, ok := parseSemver(s)
	if !ok {
		return true
	}
	if strings.HasSuffix(pre, "dirty") {
		return true
	}
	// git describe format for commits past a tag: v0.1.3-2-gabcdef
	if idx := strings.Index(pre, "-g"); idx > 0 {
		if _, err := strconv.Atoi(pre[:idx]); err == nil {
			return true
		}
	}
	return false
}
