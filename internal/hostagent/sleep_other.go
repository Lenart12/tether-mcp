//go:build !linux

package hostagent

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"sync"
)

// SleepInhibitor prevents system sleep on macOS (via caffeinate) and provides a safe no-op fallback elsewhere.
type SleepInhibitor struct {
	mu      sync.Mutex
	active  bool
	backend string
	cmd     *exec.Cmd
}

// NewSleepInhibitor creates an inactive sleep inhibitor.
func NewSleepInhibitor() *SleepInhibitor {
	return &SleepInhibitor{}
}

// Active reports whether a sleep inhibition lock is currently held.
func (s *SleepInhibitor) Active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}

// Backend returns the active inhibition backend name.
func (s *SleepInhibitor) Backend() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.backend
}

// SetActive acquires or releases the OS sleep inhibitor lock idempotently.
func (s *SleepInhibitor) SetActive(want bool, reason string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if want == s.active {
		return s.active
	}
	if !want {
		s.releaseLocked()
		return false
	}
	if runtime.GOOS == "darwin" {
		if path, err := exec.LookPath("caffeinate"); err == nil {
			cmd := exec.Command(path, "-i", "-s", "-w", fmt.Sprintf("%d", os.Getpid()))
			if err := cmd.Start(); err == nil {
				s.cmd = cmd
				s.active = true
				s.backend = "caffeinate"
				slog.Info("acquired sleep inhibitor", "backend", s.backend, "reason", reason)
				return true
			}
		}
	}
	slog.Debug("sleep inhibition unavailable on this OS", "goos", runtime.GOOS)
	return false
}

// Close releases any held sleep inhibition lock.
func (s *SleepInhibitor) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseLocked()
}

func (s *SleepInhibitor) releaseLocked() {
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
		_ = s.cmd.Wait()
		s.cmd = nil
	}
	s.active = false
	s.backend = ""
}
