package hostagent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// SleepMode controls system sleep inhibition on the desktop host.
type SleepMode string

const (
	SleepModeOff         SleepMode = "off"
	SleepModeWhileActive SleepMode = "while_active"
	SleepModeAlways      SleepMode = "always"
)

// NormalizeSleepMode validates and normalizes a sleep mode string.
func NormalizeSleepMode(raw string) (SleepMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(SleepModeOff):
		return SleepModeOff, nil
	case string(SleepModeWhileActive), "active":
		return SleepModeWhileActive, nil
	case string(SleepModeAlways), "on":
		return SleepModeAlways, nil
	default:
		return SleepModeOff, fmt.Errorf("invalid sleep_mode %q (expected off, while_active, or always)", raw)
	}
}

// PersistedConfig holds user-editable desktop host settings stored at ~/.config/tether-host/config.json.
// Single-use pairing codes are intentionally never persisted to disk.
type PersistedConfig struct {
	BrokerURL        string    `json:"broker_url"`
	HostName         string    `json:"host_name"`
	DefaultWorkspace string    `json:"default_workspace"`
	WorkspaceRoots   []string  `json:"workspace_roots"`
	HomeDir          string    `json:"home_dir,omitempty"`
	AllowInsecureWS  bool      `json:"allow_insecure_ws"`
	KeepInTray       bool      `json:"keep_in_tray"`
	StartMinimized   bool      `json:"start_minimized"`
	SleepMode        SleepMode `json:"sleep_mode"`
}

// ConfigPatch carries partial updates submitted from the Settings or Host Connect UI.
type ConfigPatch struct {
	BrokerURL         *string  `json:"broker_url,omitempty"`
	HostName          *string  `json:"host_name,omitempty"`
	DefaultWorkspace  *string  `json:"default_workspace,omitempty"`
	WorkspaceRoots    []string `json:"workspace_roots,omitempty"`
	SetWorkspaceRoots bool     `json:"set_workspace_roots,omitempty"`
	HomeDir           *string  `json:"home_dir,omitempty"`
	AllowInsecureWS   *bool    `json:"allow_insecure_ws,omitempty"`
	KeepInTray        *bool    `json:"keep_in_tray,omitempty"`
	StartMinimized    *bool    `json:"start_minimized,omitempty"`
	SleepMode         *string  `json:"sleep_mode,omitempty"`
	PairingCode       string   `json:"pairing_code,omitempty"`
}

// ConfigView exposes both stored and CLI-overridden effective config to the UI.
type ConfigView struct {
	ConfigPath string          `json:"config_path"`
	Stored     PersistedConfig `json:"stored"`
	Effective  PersistedConfig `json:"effective"`
	Overrides  []string        `json:"overrides"`
}

// DefaultConfigPath returns ~/.config/tether-host/config.json.
func DefaultConfigPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "tether-host", "config.json")
}

// DefaultPersistedConfig builds sensible built-in defaults for first launch.
func DefaultPersistedConfig() PersistedConfig {
	home, _ := os.UserHomeDir()
	if home == "" {
		home = "."
	}
	hostname, _ := os.Hostname()
	hostname = strings.TrimSpace(hostname)
	if hostname == "" {
		hostname = "tether-desktop"
	}
	return PersistedConfig{
		BrokerURL:        "",
		HostName:         hostname,
		DefaultWorkspace: home,
		WorkspaceRoots:   []string{home},
		HomeDir:          home,
		AllowInsecureWS:  false,
		KeepInTray:       true,
		StartMinimized:   false,
		SleepMode:        SleepModeWhileActive,
	}
}

// ConfigManager loads, merges (CLI > Env > config.json > defaults), and atomically persists host config.
type ConfigManager struct {
	mu           sync.RWMutex
	path         string
	stored       PersistedConfig
	envValues    PersistedConfig
	envSet       map[string]bool
	cliValues    PersistedConfig
	cliOverrides map[string]bool
}

// NewConfigManager loads config.json at path (creating defaults in memory if missing)
// and applies environment and CLI overrides without mutating the stored file.
func NewConfigManager(path string, envVals PersistedConfig, envSet map[string]bool, cliVals PersistedConfig, cliOverrides map[string]bool) (*ConfigManager, error) {
	if strings.TrimSpace(path) == "" {
		path = DefaultConfigPath()
	}
	stored := DefaultPersistedConfig()
	if data, err := os.ReadFile(path); err == nil {
		var loaded PersistedConfig
		if uErr := json.Unmarshal(data, &loaded); uErr != nil {
			return nil, fmt.Errorf("parse host config %s: %w", path, uErr)
		}
		// Keep built-in defaults for unset essential fields on older/partial files.
		if strings.TrimSpace(loaded.HostName) != "" {
			stored.HostName = strings.TrimSpace(loaded.HostName)
		}
		if strings.TrimSpace(loaded.DefaultWorkspace) != "" {
			stored.DefaultWorkspace = strings.TrimSpace(loaded.DefaultWorkspace)
		}
		if len(loaded.WorkspaceRoots) > 0 {
			stored.WorkspaceRoots = cleanRoots(loaded.WorkspaceRoots)
		} else {
			stored.WorkspaceRoots = []string{stored.DefaultWorkspace}
		}
		if strings.TrimSpace(loaded.HomeDir) != "" {
			stored.HomeDir = strings.TrimSpace(loaded.HomeDir)
		}
		stored.BrokerURL = strings.TrimSpace(loaded.BrokerURL)
		stored.AllowInsecureWS = loaded.AllowInsecureWS
		stored.KeepInTray = loaded.KeepInTray
		stored.StartMinimized = loaded.StartMinimized
		if mode, mErr := NormalizeSleepMode(string(loaded.SleepMode)); mErr == nil {
			stored.SleepMode = mode
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read host config %s: %w", path, err)
	}

	cm := &ConfigManager{
		path:         path,
		stored:       stored,
		envValues:    envVals,
		envSet:       copyBoolMap(envSet),
		cliValues:    cliVals,
		cliOverrides: copyBoolMap(cliOverrides),
	}
	return cm, nil
}

// View returns the stored config, effective merged config, and sorted list of CLI-overridden keys.
func (m *ConfigManager) View() ConfigView {
	m.mu.RLock()
	defer m.mu.RUnlock()
	overrides := make([]string, 0, len(m.cliOverrides))
	for k, v := range m.cliOverrides {
		if v {
			overrides = append(overrides, k)
		}
	}
	sort.Strings(overrides)
	return ConfigView{
		ConfigPath: m.path,
		Stored:     clonePersisted(m.stored),
		Effective:  m.effectiveLocked(),
		Overrides:  overrides,
	}
}

// Effective returns the merged configuration (CLI > Env > stored > defaults).
func (m *ConfigManager) Effective() PersistedConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.effectiveLocked()
}

func (m *ConfigManager) effectiveLocked() PersistedConfig {
	eff := clonePersisted(m.stored)

	// Environment variables override stored config (unless overridden by CLI flags).
	if m.envSet["broker_url"] {
		eff.BrokerURL = strings.TrimSpace(m.envValues.BrokerURL)
	}
	if m.envSet["host_name"] {
		eff.HostName = strings.TrimSpace(m.envValues.HostName)
	}
	if m.envSet["default_workspace"] {
		eff.DefaultWorkspace = strings.TrimSpace(m.envValues.DefaultWorkspace)
	}
	if m.envSet["workspace_roots"] {
		eff.WorkspaceRoots = cleanRoots(m.envValues.WorkspaceRoots)
	}
	if m.envSet["home_dir"] {
		eff.HomeDir = strings.TrimSpace(m.envValues.HomeDir)
	}
	if m.envSet["allow_insecure_ws"] {
		eff.AllowInsecureWS = m.envValues.AllowInsecureWS
	}
	if m.envSet["keep_in_tray"] {
		eff.KeepInTray = m.envValues.KeepInTray
	}
	if m.envSet["start_minimized"] {
		eff.StartMinimized = m.envValues.StartMinimized
	}
	if m.envSet["sleep_mode"] {
		if mode, err := NormalizeSleepMode(string(m.envValues.SleepMode)); err == nil {
			eff.SleepMode = mode
		}
	}

	// CLI flags take highest precedence over both config.json and env vars.
	if m.cliOverrides["broker_url"] {
		eff.BrokerURL = strings.TrimSpace(m.cliValues.BrokerURL)
	}
	if m.cliOverrides["host_name"] {
		eff.HostName = strings.TrimSpace(m.cliValues.HostName)
	}
	if m.cliOverrides["default_workspace"] {
		eff.DefaultWorkspace = strings.TrimSpace(m.cliValues.DefaultWorkspace)
	}
	if m.cliOverrides["workspace_roots"] {
		eff.WorkspaceRoots = cleanRoots(m.cliValues.WorkspaceRoots)
	}
	if m.cliOverrides["home_dir"] {
		eff.HomeDir = strings.TrimSpace(m.cliValues.HomeDir)
	}
	if m.cliOverrides["allow_insecure_ws"] {
		eff.AllowInsecureWS = m.cliValues.AllowInsecureWS
	}
	if m.cliOverrides["keep_in_tray"] {
		eff.KeepInTray = m.cliValues.KeepInTray
	}
	if m.cliOverrides["start_minimized"] {
		eff.StartMinimized = m.cliValues.StartMinimized
	}
	if m.cliOverrides["sleep_mode"] {
		if mode, err := NormalizeSleepMode(string(m.cliValues.SleepMode)); err == nil {
			eff.SleepMode = mode
		}
	}

	if len(eff.WorkspaceRoots) == 0 && eff.DefaultWorkspace != "" {
		eff.WorkspaceRoots = []string{eff.DefaultWorkspace}
	}
	return eff
}

// ApplyPatch updates stored config.json atomically and returns the updated ConfigView
// plus whether any connection-affecting effective field changed.
func (m *ConfigManager) ApplyPatch(p ConfigPatch) (ConfigView, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	before := m.effectiveLocked()
	next := clonePersisted(m.stored)

	if p.BrokerURL != nil {
		val := strings.TrimSpace(*p.BrokerURL)
		if val != "" {
			allowInsec := next.AllowInsecureWS
			if p.AllowInsecureWS != nil {
				allowInsec = *p.AllowInsecureWS
			}
			if _, err := toWSURL(val, allowInsec); err != nil {
				return ConfigView{}, false, err
			}
		}
		next.BrokerURL = val
	}
	if p.HostName != nil {
		if v := strings.TrimSpace(*p.HostName); v != "" {
			next.HostName = v
		}
	}
	if p.DefaultWorkspace != nil {
		if v := strings.TrimSpace(*p.DefaultWorkspace); v != "" {
			next.DefaultWorkspace = v
		}
	}
	if p.SetWorkspaceRoots || len(p.WorkspaceRoots) > 0 {
		roots := cleanRoots(p.WorkspaceRoots)
		if len(roots) == 0 && next.DefaultWorkspace != "" {
			roots = []string{next.DefaultWorkspace}
		}
		next.WorkspaceRoots = roots
	}
	if p.HomeDir != nil {
		next.HomeDir = strings.TrimSpace(*p.HomeDir)
	}
	if p.AllowInsecureWS != nil {
		next.AllowInsecureWS = *p.AllowInsecureWS
		if next.BrokerURL != "" {
			if _, err := toWSURL(next.BrokerURL, next.AllowInsecureWS); err != nil {
				return ConfigView{}, false, err
			}
		}
	}
	if p.KeepInTray != nil {
		next.KeepInTray = *p.KeepInTray
	}
	if p.StartMinimized != nil {
		next.StartMinimized = *p.StartMinimized
	}
	if p.SleepMode != nil {
		mode, err := NormalizeSleepMode(*p.SleepMode)
		if err != nil {
			return ConfigView{}, false, err
		}
		next.SleepMode = mode
	}

	if err := saveConfigFile(m.path, next); err != nil {
		return ConfigView{}, false, err
	}
	m.stored = next
	// Clear env override for fields explicitly updated via the UI so UI edits take effect immediately
	// while keeping explicit CLI flag overrides authoritative.
	if p.BrokerURL != nil {
		delete(m.envSet, "broker_url")
	}
	if p.HostName != nil {
		delete(m.envSet, "host_name")
	}
	if p.DefaultWorkspace != nil {
		delete(m.envSet, "default_workspace")
	}
	if p.SetWorkspaceRoots || len(p.WorkspaceRoots) > 0 {
		delete(m.envSet, "workspace_roots")
	}
	if p.HomeDir != nil {
		delete(m.envSet, "home_dir")
	}
	if p.AllowInsecureWS != nil {
		delete(m.envSet, "allow_insecure_ws")
	}
	if p.KeepInTray != nil {
		delete(m.envSet, "keep_in_tray")
	}
	if p.StartMinimized != nil {
		delete(m.envSet, "start_minimized")
	}
	if p.SleepMode != nil {
		delete(m.envSet, "sleep_mode")
	}

	after := m.effectiveLocked()
	connChanged := before.BrokerURL != after.BrokerURL ||
		before.HostName != after.HostName ||
		before.DefaultWorkspace != after.DefaultWorkspace ||
		before.AllowInsecureWS != after.AllowInsecureWS ||
		before.HomeDir != after.HomeDir ||
		!stringSlicesEqual(before.WorkspaceRoots, after.WorkspaceRoots) ||
		strings.TrimSpace(p.PairingCode) != ""

	overrides := make([]string, 0, len(m.cliOverrides))
	for k, v := range m.cliOverrides {
		if v {
			overrides = append(overrides, k)
		}
	}
	sort.Strings(overrides)
	return ConfigView{
		ConfigPath: m.path,
		Stored:     clonePersisted(m.stored),
		Effective:  after,
		Overrides:  overrides,
	}, connChanged, nil
}

func saveConfigFile(path string, cfg PersistedConfig) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir config dir: %w", err)
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config file: %w", err)
	}
	tmpName := tmp.Name()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func cleanRoots(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, r := range in {
		v := strings.TrimSpace(r)
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func clonePersisted(c PersistedConfig) PersistedConfig {
	cp := c
	cp.WorkspaceRoots = append([]string(nil), c.WorkspaceRoots...)
	return cp
}

func copyBoolMap(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in))
	for k, v := range in {
		if v {
			out[k] = true
		}
	}
	return out
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
