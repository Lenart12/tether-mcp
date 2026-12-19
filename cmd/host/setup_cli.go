package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/mattn/go-isatty"

	"github.com/Lenart12/tether-mcp/internal/hostagent"
)

var errSetupAborted = errors.New("setup aborted")

type setupResult struct {
	ConfigPath  string
	PairingCode string
	StartNow    bool
}

func isInteractiveTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	fd := f.Fd()
	return isatty.IsTerminal(fd) || isatty.IsCygwinTerminal(fd)
}

// runInteractiveSetup runs the terminal configuration wizard using cfgMgr's effective values as defaults.
func runInteractiveSetup(in io.Reader, out io.Writer, cfgMgr *hostagent.ConfigManager) (setupResult, error) {
	return runInteractiveSetupWithOptions(in, out, cfgMgr, false)
}

func runInteractiveSetupWithOptions(in io.Reader, out io.Writer, cfgMgr *hostagent.ConfigManager, askStart bool) (setupResult, error) {
	sc := bufio.NewScanner(in)
	eff := cfgMgr.Effective()

	homeDir := strings.TrimSpace(eff.HomeDir)
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}

	fmt.Fprintln(out, "Tether Host Setup")
	fmt.Fprintln(out, "Press Enter to accept defaults in [brackets]. Press Ctrl+C or Ctrl+D to abort.")
	fmt.Fprintln(out)

	// 1. Mode: Broker vs Standalone.
	defaultMode := "1"
	if eff.Standalone {
		defaultMode = "2"
	}
	var standaloneMode bool
	for {
		ans, err := promptLine(sc, out, "Mode: (1) Connect to Tether broker, (2) Standalone server", defaultMode)
		if err != nil {
			return setupResult{}, err
		}
		switch strings.ToLower(strings.TrimSpace(ans)) {
		case "1", "broker":
			standaloneMode = false
		case "2", "standalone":
			standaloneMode = true
		default:
			fmt.Fprintln(out, "Please enter 1 (broker) or 2 (standalone).")
			continue
		}
		break
	}

	var brokerURL, pairCode, listenAddr, publicURL string
	if !standaloneMode {
		for {
			ans, err := promptLine(sc, out, "Broker URL (e.g. https://tether.example.com)", eff.BrokerURL)
			if err != nil {
				return setupResult{}, err
			}
			ans = strings.TrimSpace(ans)
			if ans == "" {
				fmt.Fprintln(out, "Broker URL is required.")
				continue
			}
			brokerURL = ans
			break
		}
		var err error
		pairCode, err = promptLine(sc, out, "Pairing code (XXXX-XXXX, optional if already approved)", "")
		if err != nil {
			return setupResult{}, err
		}
		pairCode = strings.TrimSpace(pairCode)
	} else {
		defListen := strings.TrimSpace(eff.StandaloneListen)
		if defListen == "" {
			defListen = "127.0.0.1:8787"
		}
		var err error
		listenAddr, err = promptLine(sc, out, "Standalone listen address", defListen)
		if err != nil {
			return setupResult{}, err
		}
		listenAddr = strings.TrimSpace(listenAddr)
		if listenAddr == "" {
			listenAddr = "127.0.0.1:8787"
		}
		publicURL, err = promptLine(sc, out, "Public HTTPS URL (optional, e.g. Tailscale Funnel)", eff.StandalonePublicURL)
		if err != nil {
			return setupResult{}, err
		}
		publicURL = strings.TrimRight(strings.TrimSpace(publicURL), "/")
	}

	// 2. Host name.
	defHostName := strings.TrimSpace(eff.HostName)
	if defHostName == "" {
		defHostName, _ = os.Hostname()
	}
	hostName, err := promptLine(sc, out, "Host name", defHostName)
	if err != nil {
		return setupResult{}, err
	}
	hostName = strings.TrimSpace(hostName)

	// 3. Filesystem access mode (jailed vs full).
	defSecMode := string(eff.SecurityMode)
	if defSecMode == "" {
		defSecMode = string(hostagent.SecurityModeJailed)
	}
	var secMode hostagent.SecurityMode
	for {
		ans, err := promptLine(sc, out, "Filesystem access mode (jailed/full)", defSecMode)
		if err != nil {
			return setupResult{}, err
		}
		m, nErr := hostagent.NormalizeSecurityMode(ans)
		if nErr != nil {
			fmt.Fprintln(out, nErr.Error())
			continue
		}
		secMode = m
		break
	}

	var workspaceRoots []string
	var dirRules []hostagent.DirectoryRule
	var defaultWorkspace string

	if secMode == hostagent.SecurityModeJailed {
		defRoots := eff.WorkspaceRoots
		if len(defRoots) == 0 && homeDir != "" {
			defRoots = []string{homeDir}
		}
		defRuleMode := "rw"
		if len(eff.DirectoryRules) > 0 && strings.EqualFold(eff.DirectoryRules[0].Mode, "ro") {
			defRuleMode = "ro"
		}
		for {
			rawRoots, err := promptLine(sc, out, "Allowed workspace folders (comma-separated)", strings.Join(defRoots, ", "))
			if err != nil {
				return setupResult{}, err
			}
			parts := splitCSV(rawRoots)
			if len(parts) == 0 {
				fmt.Fprintln(out, "At least one workspace folder is required in jailed mode.")
				continue
			}

			var ruleMode string
			for {
				ans, err := promptLine(sc, out, "Default access for allowed folders (rw/ro)", defRuleMode)
				if err != nil {
					return setupResult{}, err
				}
				ans = strings.ToLower(strings.TrimSpace(ans))
				if ans != "rw" && ans != "ro" {
					fmt.Fprintln(out, "Please enter rw or ro.")
					continue
				}
				ruleMode = ans
				break
			}

			expanded := make([]string, 0, len(parts))
			candidateRules := make([]hostagent.DirectoryRule, 0, len(parts))
			for _, p := range parts {
				abs := expandSetupPath(p, homeDir)
				expanded = append(expanded, abs)
				candidateRules = append(candidateRules, hostagent.DirectoryRule{
					Path: abs,
					Mode: ruleMode,
				})
			}
			normalized, rErr := hostagent.NormalizeDirectoryRules(candidateRules, homeDir)
			if rErr != nil {
				fmt.Fprintf(out, "Invalid folder rules: %v\n", rErr)
				continue
			}
			workspaceRoots = expanded
			dirRules = normalized
			break
		}

		defWS := workspaceRoots[0]
		wsAns, err := promptLine(sc, out, "Default workspace path", defWS)
		if err != nil {
			return setupResult{}, err
		}
		defaultWorkspace = expandSetupPath(wsAns, homeDir)
	} else {
		defWS := strings.TrimSpace(eff.DefaultWorkspace)
		if defWS == "" {
			defWS = homeDir
		}
		wsAns, err := promptLine(sc, out, "Default workspace path", defWS)
		if err != nil {
			return setupResult{}, err
		}
		defaultWorkspace = expandSetupPath(wsAns, homeDir)
		workspaceRoots = eff.WorkspaceRoots
		if len(workspaceRoots) == 0 && defaultWorkspace != "" {
			workspaceRoots = []string{defaultWorkspace}
		}
		dirRules = nil
	}

	// 4. Shell execution.
	allowShell, err := promptYesNo(sc, out, "Allow remote shell execution (run_command / background tasks)?", eff.AllowShell)
	if err != nil {
		return setupResult{}, err
	}

	// 5. Persist via ConfigManager.ApplyPatch (pairing code is never written to disk).
	secModeStr := string(secMode)
	patch := hostagent.ConfigPatch{
		HostName:          &hostName,
		DefaultWorkspace:  &defaultWorkspace,
		WorkspaceRoots:    workspaceRoots,
		SetWorkspaceRoots: true,
		SecurityMode:      &secModeStr,
		DirectoryRules:    dirRules,
		SetDirectoryRules: true,
		AllowShell:        &allowShell,
		Standalone:        &standaloneMode,
	}
	if !standaloneMode {
		patch.BrokerURL = &brokerURL
	} else {
		empty := ""
		patch.BrokerURL = &empty
		patch.StandaloneListen = &listenAddr
		patch.StandalonePublicURL = &publicURL
	}

	view, _, err := cfgMgr.ApplyPatch(patch)
	if err != nil {
		return setupResult{}, fmt.Errorf("save config: %w", err)
	}

	fmt.Fprintln(out)
	fmt.Fprintf(out, "Saved configuration to %s\n", view.ConfigPath)
	if standaloneMode {
		fmt.Fprintf(out, "  Mode:       standalone (%s)\n", listenAddr)
		if publicURL != "" {
			fmt.Fprintf(out, "  Public URL: %s\n", publicURL)
		}
	} else {
		fmt.Fprintf(out, "  Mode:       broker (%s)\n", brokerURL)
	}
	fmt.Fprintf(out, "  Host name:  %s\n", view.Effective.HostName)
	fmt.Fprintf(out, "  Access:     %s (shell: %v)\n", view.Effective.SecurityMode, view.Effective.AllowShell)
	fmt.Fprintf(out, "  Workspace:  %s\n", view.Effective.DefaultWorkspace)
	if !standaloneMode && pairCode != "" {
		fmt.Fprintln(out, "  Note:       Approve this host under Machines in the Tether web UI once it connects.")
	}
	fmt.Fprintln(out)

	startNow := true
	if askStart {
		ans, pErr := promptYesNo(sc, out, "Start tether-host now?", true)
		if pErr != nil {
			startNow = false
		} else {
			startNow = ans
		}
	}

	return setupResult{
		ConfigPath:  view.ConfigPath,
		PairingCode: pairCode,
		StartNow:    startNow,
	}, nil
}

func expandSetupPath(raw, homeDir string) string {
	p := strings.TrimSpace(raw)
	if p == "" {
		return ""
	}
	if p == "~" && homeDir != "" {
		p = homeDir
	} else if strings.HasPrefix(p, "~/") && homeDir != "" {
		p = filepath.Join(homeDir, strings.TrimPrefix(p, "~/"))
	}
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

func promptLine(sc *bufio.Scanner, out io.Writer, label, defaultVal string) (string, error) {
	if defaultVal != "" {
		fmt.Fprintf(out, "%s [%s]: ", label, defaultVal)
	} else {
		fmt.Fprintf(out, "%s: ", label)
	}
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return "", err
		}
		return "", errSetupAborted
	}
	val := strings.TrimSpace(sc.Text())
	if val == "" {
		return defaultVal, nil
	}
	return val, nil
}

func promptYesNo(sc *bufio.Scanner, out io.Writer, label string, defaultYes bool) (bool, error) {
	hint := "Y/n"
	if !defaultYes {
		hint = "y/N"
	}
	for {
		fmt.Fprintf(out, "%s [%s]: ", label, hint)
		if !sc.Scan() {
			if err := sc.Err(); err != nil {
				return false, err
			}
			return false, errSetupAborted
		}
		switch strings.ToLower(strings.TrimSpace(sc.Text())) {
		case "":
			return defaultYes, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		default:
			fmt.Fprintln(out, "Please answer y or n.")
		}
	}
}
