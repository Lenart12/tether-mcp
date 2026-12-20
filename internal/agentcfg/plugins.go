package agentcfg

import (
	"encoding/json"
	"os"
	"path/filepath"
)

type pluginConfigFile struct {
	Plugins map[string]struct {
		Enabled *bool `json:"enabled"`
	} `json:"plugins"`
}

type pluginManifest struct {
	Disabled bool `json:"disabled"`
}

// LoadPluginOverrides reads <geminiConfigDir>/config.json and returns explicit
// per-plugin enabled overrides. Missing or malformed files yield an empty map.
func LoadPluginOverrides(geminiConfigDir string) map[string]bool {
	overrides := make(map[string]bool)
	if geminiConfigDir == "" {
		return overrides
	}

	data, err := os.ReadFile(filepath.Join(geminiConfigDir, "config.json"))
	if err != nil {
		return overrides
	}

	var cfg pluginConfigFile
	if err := json.Unmarshal(data, &cfg); err != nil {
		return overrides
	}

	for name, entry := range cfg.Plugins {
		if entry.Enabled != nil {
			overrides[name] = *entry.Enabled
		}
	}
	return overrides
}

// IsPluginEnabled reports whether the plugin at pluginDir (with directory name
// dirName) is enabled. Explicit config.json overrides take precedence over
// manifest "disabled": true flags; plugins default to enabled.
func IsPluginEnabled(pluginDir, dirName string, overrides map[string]bool) bool {
	if enabled, ok := overrides[dirName]; ok {
		return enabled
	}

	manifestPaths := []string{
		filepath.Join(pluginDir, "plugin.json"),
		filepath.Join(pluginDir, ".antigravity-plugin", "plugin.json"),
		filepath.Join(pluginDir, ".claude-plugin", "plugin.json"),
	}

	for _, mp := range manifestPaths {
		data, err := os.ReadFile(mp)
		if err != nil {
			continue
		}
		var m pluginManifest
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		if m.Disabled {
			return false
		}
	}

	return true
}
