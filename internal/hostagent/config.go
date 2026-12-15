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

	"github.com/Lenart12/tether-mcp/internal/version"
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

// SecurityMode controls host filesystem access restrictions.
type SecurityMode string

const (
	SecurityModeJailed SecurityMode = "jailed"
	SecurityModeFull   SecurityMode = "full"
)

// NormalizeSecurityMode validates and normalizes a security mode string.
func NormalizeSecurityMode(raw string) (SecurityMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(SecurityModeJailed):
		return SecurityModeJailed, nil
	case string(SecurityModeFull):
		return SecurityModeFull, nil
	default:
		return SecurityModeJailed, fmt.Errorf("invalid security_mode %q (expected jailed or full)", raw)
	}
}

// DirectoryRule defines per-directory read-only ("ro") or read-write ("rw") access for jailed file tools.
type DirectoryRule struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
}

// NormalizeDirectoryRules validates, cleans, and checks nesting invariants for directory rules.
// Read-write rules nested inside read-only rules are allowed; read-only rules nested inside
// read-write rules are rejected so enforcement fails safe on case-insensitive filesystems.
func NormalizeDirectoryRules(in []DirectoryRule, homeDir string) ([]DirectoryRule, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if strings.TrimSpace(homeDir) == "" {
		homeDir, _ = os.UserHomeDir()
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]DirectoryRule, 0, len(in))
	for _, r := range in {
		if strings.ContainsRune(r.Path, '\x00') {
			return nil, fmt.Errorf("invalid directory rule path: contains null byte")
		}
		p := strings.TrimSpace(r.Path)
		if p == "" {
			return nil, errors.New("directory rule path must not be empty")
		}
		if p == "~" && homeDir != "" {
			p = homeDir
		} else if strings.HasPrefix(p, "~/") && homeDir != "" {
			p = filepath.Join(homeDir, strings.TrimPrefix(p, "~/"))
		}
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("directory rule path %q must be absolute", r.Path)
		}
		clean := filepath.Clean(p)
		mode := strings.ToLower(strings.TrimSpace(r.Mode))
		if mode != "ro" && mode != "rw" {
			return nil, fmt.Errorf("invalid directory rule mode %q for %s (expected ro or rw)", r.Mode, clean)
		}
		key := strings.ToLower(clean)
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("duplicate directory rule for %s", clean)
		}
		seen[key] = struct{}{}
		out = append(out, DirectoryRule{Path: clean, Mode: mode})
	}
	for i, child := range out {
		if child.Mode != "ro" {
			continue
		}
		for j, parent := range out {
			if i == j || parent.Mode != "rw" {
				continue
			}
			if isWithinDirFold(child.Path, parent.Path) {
				return nil, fmt.Errorf("invalid directory rules: read-only rule %q cannot be nested inside read-write rule %q", child.Path, parent.Path)
			}
		}
	}
	return out, nil
}

func isWithinDirFold(candidate, dir string) bool {
	return isWithinDir(strings.ToLower(filepath.Clean(candidate)), strings.ToLower(filepath.Clean(dir)))
}

// PersistedConfig holds user-editable desktop host settings stored at ~/.config/tether-host/config.json.
// Single-use pairing codes are intentionally never persisted to disk.
type PersistedConfig struct {
	BrokerURL           string          `json:"broker_url"`
	HostName            string          `json:"host_name"`
	DefaultWorkspace    string          `json:"default_workspace"`
	WorkspaceRoots      []string        `json:"workspace_roots"`
	HomeDir             string          `json:"home_dir,omitempty"`
	AllowInsecureWS     bool            `json:"allow_insecure_ws"`
	KeepInTray          bool            `json:"keep_in_tray"`
	StartMinimized      bool            `json:"start_minimized"`
	SleepMode           SleepMode       `json:"sleep_mode"`
	SecurityMode        SecurityMode    `json:"security_mode"`
	AllowShell          bool            `json:"allow_shell"`
	DirectoryRules      []DirectoryRule `json:"directory_rules,omitempty"`
	Standalone          bool            `json:"standalone,omitempty"`
	StandaloneListen    string          `json:"standalone_listen,omitempty"`
	StandalonePublicURL string          `json:"standalone_public_url,omitempty"`
}

// ConfigPatch carries partial updates submitted from the Settings or Host Connect UI.
type ConfigPatch struct {
	BrokerURL           *string         `json:"broker_url,omitempty"`
	HostName            *string         `json:"host_name,omitempty"`
	DefaultWorkspace    *string         `json:"default_workspace,omitempty"`
	WorkspaceRoots      []string        `json:"workspace_roots,omitempty"`
	SetWorkspaceRoots   bool            `json:"set_workspace_roots,omitempty"`
	HomeDir             *string         `json:"home_dir,omitempty"`
	AllowInsecureWS     *bool           `json:"allow_insecure_ws,omitempty"`
	KeepInTray          *bool           `json:"keep_in_tray,omitempty"`
	StartMinimized      *bool           `json:"start_minimized,omitempty"`
	SleepMode           *string         `json:"sleep_mode,omitempty"`
	SecurityMode        *string         `json:"security_mode,omitempty"`
	AllowShell          *bool           `json:"allow_shell,omitempty"`
	DirectoryRules      []DirectoryRule `json:"directory_rules,omitempty"`
	SetDirectoryRules   bool            `json:"set_directory_rules,omitempty"`
	Standalone          *bool           `json:"standalone,omitempty"`
	StandaloneListen    *string         `json:"standalone_listen,omitempty"`
	StandalonePublicURL *string         `json:"standalone_public_url,omitempty"`
	PairingCode         string          `json:"pairing_code,omitempty"`
}

// ConfigView exposes both stored and CLI-overridden effective config to the UI.
type ConfigView struct {
	ConfigPath string          `json:"config_path"`
	Stored     PersistedConfig `json:"stored"`
	Effective  PersistedConfig `json:"effective"`
	Overrides  []string        `json:"overrides"`
}

// DefaultConfigDirName returns "tether-host-dev" for dev builds and "tether-host" for releases.
func DefaultConfigDirName() string {
	if version.IsDev() {
		return "tether-host-dev"
	}
	return "tether-host"
}

// DefaultConfigDir returns ~/.config/tether-host (or ~/.config/tether-host-dev for dev builds).
func DefaultConfigDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", DefaultConfigDirName())
}

// DefaultConfigPath returns the default config.json path inside DefaultConfigDir.
func DefaultConfigPath() string {
	return filepath.Join(DefaultConfigDir(), "config.json")
}

// DefaultIdentityPath returns the default identity.json path inside DefaultConfigDir.
func DefaultIdentityPath() string {
	return filepath.Join(DefaultConfigDir(), "identity.json")
}

// DefaultStandaloneDataDir returns the default standalone SQLite data directory inside DefaultConfigDir.
func DefaultStandaloneDataDir() string {
	return filepath.Join(DefaultConfigDir(), "standalone-data")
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
		SecurityMode:     SecurityModeJailed,
		AllowShell:       true,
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
		loaded := PersistedConfig{AllowShell: true}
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
		secMode, sErr := NormalizeSecurityMode(string(loaded.SecurityMode))
		if sErr != nil {
			return nil, fmt.Errorf("parse host config %s: %w", path, sErr)
		}
		stored.SecurityMode = secMode
		stored.AllowShell = loaded.AllowShell
		rules, rErr := NormalizeDirectoryRules(loaded.DirectoryRules, stored.HomeDir)
		if rErr != nil {
			return nil, fmt.Errorf("parse host config %s: %w", path, rErr)
		}
		stored.DirectoryRules = rules
		stored.Standalone = loaded.Standalone
		stored.StandaloneListen = strings.TrimSpace(loaded.StandaloneListen)
		stored.StandalonePublicURL = strings.TrimSpace(loaded.StandalonePublicURL)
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
	if m.envSet["security_mode"] {
		if mode, err := NormalizeSecurityMode(string(m.envValues.SecurityMode)); err == nil {
			eff.SecurityMode = mode
		}
	}
	if m.envSet["allow_shell"] {
		eff.AllowShell = m.envValues.AllowShell
	}
	if m.envSet["standalone"] {
		eff.Standalone = m.envValues.Standalone
	}
	if m.envSet["standalone_listen"] {
		eff.StandaloneListen = strings.TrimSpace(m.envValues.StandaloneListen)
	}
	if m.envSet["standalone_public_url"] {
		eff.StandalonePublicURL = strings.TrimSpace(m.envValues.StandalonePublicURL)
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
	if m.cliOverrides["security_mode"] {
		if mode, err := NormalizeSecurityMode(string(m.cliValues.SecurityMode)); err == nil {
			eff.SecurityMode = mode
		}
	}
	if m.cliOverrides["allow_shell"] {
		eff.AllowShell = m.cliValues.AllowShell
	}
	if m.cliOverrides["standalone"] {
		eff.Standalone = m.cliValues.Standalone
	}
	if m.cliOverrides["standalone_listen"] {
		eff.StandaloneListen = strings.TrimSpace(m.cliValues.StandaloneListen)
	}
	if m.cliOverrides["standalone_public_url"] {
		eff.StandalonePublicURL = strings.TrimSpace(m.cliValues.StandalonePublicURL)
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
	if p.SecurityMode != nil {
		mode, err := NormalizeSecurityMode(*p.SecurityMode)
		if err != nil {
			return ConfigView{}, false, err
		}
		next.SecurityMode = mode
	}
	if p.AllowShell != nil {
		next.AllowShell = *p.AllowShell
	}
	if p.SetDirectoryRules || len(p.DirectoryRules) > 0 {
		rules, err := NormalizeDirectoryRules(p.DirectoryRules, next.HomeDir)
		if err != nil {
			return ConfigView{}, false, err
		}
		next.DirectoryRules = rules
	}
	if p.Standalone != nil {
		next.Standalone = *p.Standalone
	}
	if p.StandaloneListen != nil {
		next.StandaloneListen = strings.TrimSpace(*p.StandaloneListen)
	}
	if p.StandalonePublicURL != nil {
		next.StandalonePublicURL = strings.TrimSpace(*p.StandalonePublicURL)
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
	if p.SecurityMode != nil {
		delete(m.envSet, "security_mode")
	}
	if p.AllowShell != nil {
		delete(m.envSet, "allow_shell")
	}
	if p.SetDirectoryRules || len(p.DirectoryRules) > 0 {
		delete(m.envSet, "directory_rules")
	}
	if p.Standalone != nil {
		delete(m.envSet, "standalone")
	}
	if p.StandaloneListen != nil {
		delete(m.envSet, "standalone_listen")
	}
	if p.StandalonePublicURL != nil {
		delete(m.envSet, "standalone_public_url")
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
	cp.DirectoryRules = append([]DirectoryRule(nil), c.DirectoryRules...)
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
