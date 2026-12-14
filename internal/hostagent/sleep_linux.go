//go:build linux

package hostagent

import (
	"log/slog"
	"sync"
	"syscall"

	"github.com/godbus/dbus/v5"
)

// SleepInhibitor prevents system sleep via systemd-logind D-Bus (with ScreenSaver fallback).
type SleepInhibitor struct {
	mu      sync.Mutex
	active  bool
	backend string
	fd      int
	sysConn *dbus.Conn
	sesConn *dbus.Conn
	cookie  uint32
}

// NewSleepInhibitor creates an inactive Linux sleep inhibitor.
func NewSleepInhibitor() *SleepInhibitor {
	return &SleepInhibitor{fd: -1}
}

// Active reports whether an OS sleep inhibition lock is currently held.
func (s *SleepInhibitor) Active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active
}

// Backend returns the active inhibition backend name ("systemd-logind", "freedesktop-screensaver", or "").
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
	if reason == "" {
		reason = "Tether Host active"
	}
	if s.acquireLogindLocked(reason) || s.acquireScreenSaverLocked(reason) {
		s.active = true
		return true
	}
	slog.Debug("sleep inhibition unavailable on this Linux session")
	return false
}

// Close releases any held sleep inhibition lock.
func (s *SleepInhibitor) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releaseLocked()
}

func (s *SleepInhibitor) acquireLogindLocked(reason string) bool {
	conn, err := dbus.SystemBus()
	if err != nil {
		return false
	}
	obj := conn.Object("org.freedesktop.login1", dbus.ObjectPath("/org/freedesktop/login1"))
	var fd dbus.UnixFD
	err = obj.Call("org.freedesktop.login1.Manager.Inhibit", 0, "sleep:idle", "Tether Host", reason, "block").Store(&fd)
	if err != nil {
		return false
	}
	s.sysConn = conn
	s.fd = int(fd)
	s.backend = "systemd-logind"
	slog.Info("acquired system sleep inhibitor", "backend", s.backend, "reason", reason)
	return true
}

func (s *SleepInhibitor) acquireScreenSaverLocked(reason string) bool {
	conn, err := dbus.SessionBus()
	if err != nil {
		return false
	}
	obj := conn.Object("org.freedesktop.ScreenSaver", dbus.ObjectPath("/org/freedesktop/ScreenSaver"))
	var cookie uint32
	err = obj.Call("org.freedesktop.ScreenSaver.Inhibit", 0, "Tether Host", reason).Store(&cookie)
	if err != nil {
		return false
	}
	s.sesConn = conn
	s.cookie = cookie
	s.backend = "freedesktop-screensaver"
	slog.Info("acquired session sleep inhibitor", "backend", s.backend, "reason", reason)
	return true
}

func (s *SleepInhibitor) releaseLocked() {
	if s.fd >= 0 {
		_ = syscall.Close(s.fd)
		s.fd = -1
	}
	if s.sesConn != nil && s.cookie != 0 {
		obj := s.sesConn.Object("org.freedesktop.ScreenSaver", dbus.ObjectPath("/org/freedesktop/ScreenSaver"))
		_ = obj.Call("org.freedesktop.ScreenSaver.UnInhibit", 0, s.cookie).Err
		s.cookie = 0
	}
	if s.active {
		slog.Info("released sleep inhibitor", "backend", s.backend)
	}
	s.active = false
	s.backend = ""
}
