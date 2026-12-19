package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Lenart12/tether-mcp/internal/hostagent"
)

func TestRunInteractiveSetup_Broker(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.json")
	wsA := filepath.Join(tmp, "proj-a")
	wsB := filepath.Join(tmp, "proj-b")

	cfgMgr, err := hostagent.NewConfigManager(cfgPath, hostagent.PersistedConfig{}, nil, hostagent.PersistedConfig{}, nil)
	if err != nil {
		t.Fatalf("NewConfigManager: %v", err)
	}

	input := strings.Join([]string{
		"1",                         // Mode: broker
		"",                          // Empty broker URL -> re-prompt
		"https://tether.example.si", // Broker URL
		"ABCD-EFGH",                 // Pairing code (in memory only)
		"ice-nas",                   // Host name
		"jailed",                    // Security mode
		wsA + ", " + wsB,            // Allowed workspace folders
		"ro",                        // Access mode
		wsA,                         // Default workspace
		"n",                         // Allow shell = false
	}, "\n") + "\n"

	var out bytes.Buffer
	res, err := runInteractiveSetup(strings.NewReader(input), &out, cfgMgr)
	if err != nil {
		t.Fatalf("runInteractiveSetup: %v\noutput:\n%s", err, out.String())
	}

	if res.ConfigPath != cfgPath {
		t.Fatalf("ConfigPath = %q, want %q", res.ConfigPath, cfgPath)
	}
	if res.PairingCode != "ABCD-EFGH" {
		t.Fatalf("PairingCode = %q, want %q", res.PairingCode, "ABCD-EFGH")
	}
	if !res.StartNow {
		t.Fatal("StartNow = false, want true")
	}

	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	if strings.Contains(string(raw), "ABCD-EFGH") {
		t.Fatalf("pairing code must never be persisted to config.json: %s", string(raw))
	}

	var saved hostagent.PersistedConfig
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatalf("unmarshal config.json: %v", err)
	}
	if saved.Standalone {
		t.Fatal("expected standalone=false")
	}
	if saved.BrokerURL != "https://tether.example.si" {
		t.Fatalf("BrokerURL = %q, want https://tether.example.si", saved.BrokerURL)
	}
	if saved.HostName != "ice-nas" {
		t.Fatalf("HostName = %q, want ice-nas", saved.HostName)
	}
	if saved.SecurityMode != hostagent.SecurityModeJailed {
		t.Fatalf("SecurityMode = %q, want jailed", saved.SecurityMode)
	}
	if saved.AllowShell {
		t.Fatal("AllowShell = true, want false")
	}
	if saved.DefaultWorkspace != wsA {
		t.Fatalf("DefaultWorkspace = %q, want %q", saved.DefaultWorkspace, wsA)
	}
	if len(saved.WorkspaceRoots) != 2 || saved.WorkspaceRoots[0] != wsA || saved.WorkspaceRoots[1] != wsB {
		t.Fatalf("WorkspaceRoots = %+v, want [%s %s]", saved.WorkspaceRoots, wsA, wsB)
	}
	if len(saved.DirectoryRules) != 2 || saved.DirectoryRules[0].Mode != "ro" || saved.DirectoryRules[1].Mode != "ro" {
		t.Fatalf("DirectoryRules = %+v, want 2 ro rules", saved.DirectoryRules)
	}
	if !strings.Contains(out.String(), "Approve this host under Machines") {
		t.Fatalf("expected approval reminder in output:\n%s", out.String())
	}
}

func TestRunInteractiveSetup_Standalone(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.json")
	ws := filepath.Join(tmp, "work")

	cfgMgr, err := hostagent.NewConfigManager(cfgPath, hostagent.PersistedConfig{}, nil, hostagent.PersistedConfig{}, nil)
	if err != nil {
		t.Fatalf("NewConfigManager: %v", err)
	}

	input := strings.Join([]string{
		"2",                            // Mode: standalone
		"127.0.0.1:9090",               // Listen address
		"https://host.tailnet.ts.net/", // Public HTTPS URL (trailing slash trimmed)
		"standalone-box",               // Host name
		"full",                         // Security mode
		ws,                             // Default workspace
		"y",                            // Allow shell
		"n",                            // Start now? -> no (when askStart=true)
	}, "\n") + "\n"

	var out bytes.Buffer
	res, err := runInteractiveSetupWithOptions(strings.NewReader(input), &out, cfgMgr, true)
	if err != nil {
		t.Fatalf("runInteractiveSetupWithOptions: %v\noutput:\n%s", err, out.String())
	}
	if res.StartNow {
		t.Fatal("StartNow = true, want false")
	}
	if res.PairingCode != "" {
		t.Fatalf("PairingCode = %q, want empty", res.PairingCode)
	}

	// Reload from disk to confirm standalone settings persist for subsequent plain runs.
	reloaded, err := hostagent.NewConfigManager(cfgPath, hostagent.PersistedConfig{}, nil, hostagent.PersistedConfig{}, nil)
	if err != nil {
		t.Fatalf("reload ConfigManager: %v", err)
	}
	eff := reloaded.Effective()
	if !eff.Standalone {
		t.Fatal("expected persisted standalone=true")
	}
	if eff.BrokerURL != "" {
		t.Fatalf("BrokerURL = %q, want empty", eff.BrokerURL)
	}
	if eff.StandaloneListen != "127.0.0.1:9090" {
		t.Fatalf("StandaloneListen = %q, want 127.0.0.1:9090", eff.StandaloneListen)
	}
	if eff.StandalonePublicURL != "https://host.tailnet.ts.net" {
		t.Fatalf("StandalonePublicURL = %q, want https://host.tailnet.ts.net", eff.StandalonePublicURL)
	}
	if eff.HostName != "standalone-box" {
		t.Fatalf("HostName = %q, want standalone-box", eff.HostName)
	}
	if eff.SecurityMode != hostagent.SecurityModeFull {
		t.Fatalf("SecurityMode = %q, want full", eff.SecurityMode)
	}
	if !eff.AllowShell {
		t.Fatal("AllowShell = false, want true")
	}
}

func TestRunInteractiveSetup_EOFAbortsWithoutSaving(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.json")

	cfgMgr, err := hostagent.NewConfigManager(cfgPath, hostagent.PersistedConfig{}, nil, hostagent.PersistedConfig{}, nil)
	if err != nil {
		t.Fatalf("NewConfigManager: %v", err)
	}

	// Provide only mode + broker URL, then hit EOF mid-wizard.
	input := "1\nhttps://tether.example.si\n"
	var out bytes.Buffer
	_, err = runInteractiveSetup(strings.NewReader(input), &out, cfgMgr)
	if !errors.Is(err, errSetupAborted) {
		t.Fatalf("err = %v, want errSetupAborted", err)
	}
	if _, statErr := os.Stat(cfgPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected config file not to be written on abort, stat err = %v", statErr)
	}
}
