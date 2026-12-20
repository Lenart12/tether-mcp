package hostagent

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/Lenart12/tether-mcp/internal/agentcfg"
	"github.com/Lenart12/tether-mcp/internal/protocol"
)

type bundleSpec struct {
	bundleName string
	localDir   string
}

// ConfigSyncCallback is invoked whenever a watched skills & rules directory changes.
type ConfigSyncCallback func(payload protocol.ConfigSyncPayload)

// ConfigSyncer watches ~/.agents/skills, ~/.gemini/skills, ~/.gemini/config/rules,
// and ~/.gemini/config/plugins with fsnotify + debouncing and pushes snapshots to the Broker.
type ConfigSyncer struct {
	homeDir           string
	geminiConfigDir   string
	specs             []bundleSpec
	projectsDir       string
	onSync            ConfigSyncCallback
	onProjectsChanged func()
	mu                sync.Mutex
	timers            map[string]*time.Timer
	debounce          time.Duration
}

// NewConfigSyncer builds a watcher for the skills & rules directories under homeDir.
func NewConfigSyncer(homeDir string, cb ConfigSyncCallback) *ConfigSyncer {
	if strings.TrimSpace(homeDir) == "" {
		homeDir, _ = os.UserHomeDir()
	}
	geminiCfgDir := filepath.Join(homeDir, ".gemini", "config")
	specs := []bundleSpec{
		{bundleName: "agents-skills", localDir: filepath.Join(homeDir, ".agents", "skills")},
		{bundleName: "gemini-skills", localDir: filepath.Join(homeDir, ".gemini", "skills")},
		{bundleName: "gemini-rules", localDir: filepath.Join(geminiCfgDir, "rules")},
		{bundleName: "gemini-plugins", localDir: filepath.Join(geminiCfgDir, "plugins")},
	}
	return &ConfigSyncer{
		homeDir:         homeDir,
		geminiConfigDir: geminiCfgDir,
		specs:           specs,
		projectsDir:     antigravityProjectsDir(homeDir),
		onSync:          cb,
		timers:          make(map[string]*time.Timer),
		debounce:        300 * time.Millisecond,
	}
}

// SetOnProjectsChanged registers a debounced callback fired when ~/.gemini/config/projects changes.
func (cs *ConfigSyncer) SetOnProjectsChanged(cb func()) {
	cs.mu.Lock()
	cs.onProjectsChanged = cb
	cs.mu.Unlock()
}

// SyncAll immediately pushes snapshots for all configured bundles that exist on disk.
func (cs *ConfigSyncer) SyncAll() {
	if cs.onSync == nil {
		return
	}
	for _, sp := range cs.specs {
		if payload, ok := cs.buildBundlePayload(sp); ok {
			cs.onSync(payload)
		}
	}
}

const (
	maxConfigFileBytes   = 2 * 1024 * 1024 // 2 MiB per config file
	maxConfigBundleBytes = 8 * 1024 * 1024 // 8 MiB raw (~10.7 MiB base64 JSON, well under 16 MiB WS limit)
	maxConfigFileCount   = 2000
)

func (cs *ConfigSyncer) buildBundlePayload(sp bundleSpec) (protocol.ConfigSyncPayload, bool) {
	return buildBundlePayloadWithOpts(sp, cs.homeDir, cs.geminiConfigDir)
}

func buildBundlePayload(sp bundleSpec) (protocol.ConfigSyncPayload, bool) {
	home, _ := os.UserHomeDir()
	return buildBundlePayloadWithOpts(sp, home, filepath.Join(home, ".gemini", "config"))
}

func buildBundlePayloadWithOpts(sp bundleSpec, homeDir, geminiConfigDir string) (protocol.ConfigSyncPayload, bool) {
	info, err := os.Stat(sp.localDir)
	if err != nil || !info.IsDir() {
		return protocol.ConfigSyncPayload{}, false
	}

	var pluginOverrides map[string]bool
	if sp.bundleName == "gemini-plugins" {
		pluginOverrides = agentcfg.LoadPluginOverrides(geminiConfigDir)
	}

	walkOpts := agentcfg.WalkOptions{
		MaxDepth:   16,
		MaxFiles:   maxConfigFileCount,
		SkipHidden: true,
		DeniedDirs: agentcfg.DefaultDeniedDirs(homeDir),
		HomeDir:    homeDir,
	}

	var files []protocol.ConfigSyncFile
	var totalBytes int64
	_ = agentcfg.WalkFollowingSymlinks(sp.localDir, walkOpts, func(p string, d os.DirEntry, wErr error) error {
		if wErr != nil {
			return nil
		}
		if d.IsDir() {
			if sp.bundleName == "gemini-plugins" && filepath.Dir(p) == sp.localDir {
				if !agentcfg.IsPluginEnabled(p, d.Name(), pluginOverrides) {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if len(files) >= maxConfigFileCount {
			slog.Warn("config bundle reached file count cap; skipping remaining files", "bundle", sp.bundleName, "cap_files", maxConfigFileCount)
			return filepath.SkipAll
		}
		fInfo, iErr := d.Info()
		if iErr != nil || !fInfo.Mode().IsRegular() {
			return nil
		}
		if fInfo.Size() > maxConfigFileBytes {
			slog.Warn("skipping oversized config file", "bundle", sp.bundleName, "path", p, "bytes", fInfo.Size())
			return nil
		}
		if totalBytes+fInfo.Size() > maxConfigBundleBytes {
			slog.Warn("config bundle reached size cap; skipping remaining files", "bundle", sp.bundleName, "path", p, "cap_bytes", maxConfigBundleBytes)
			return nil
		}
		rel, rErr := filepath.Rel(sp.localDir, p)
		if rErr != nil {
			return nil
		}
		data, rErr := os.ReadFile(p)
		if rErr != nil {
			return nil
		}
		if int64(len(data)) > maxConfigFileBytes || totalBytes+int64(len(data)) > maxConfigBundleBytes {
			return nil
		}
		totalBytes += int64(len(data))
		files = append(files, protocol.ConfigSyncFile{
			RelPath: filepath.ToSlash(rel),
			Content: data,
		})
		return nil
	})
	return protocol.ConfigSyncPayload{
		Bundle: sp.bundleName,
		Files:  files,
	}, true
}

func (cs *ConfigSyncer) scheduleBundle(ctx context.Context, sp bundleSpec) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	if existing, ok := cs.timers[sp.bundleName]; ok {
		existing.Stop()
	}
	cs.timers[sp.bundleName] = time.AfterFunc(cs.debounce, func() {
		if ctx.Err() != nil || cs.onSync == nil {
			return
		}
		if payload, ok := cs.buildBundlePayload(sp); ok {
			cs.onSync(payload)
		}
	})
}

func (cs *ConfigSyncer) scheduleProjects(ctx context.Context) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if ctx.Err() != nil || cs.onProjectsChanged == nil {
		return
	}
	const key = "_projects"
	if existing, ok := cs.timers[key]; ok {
		existing.Stop()
	}
	cb := cs.onProjectsChanged
	cs.timers[key] = time.AfterFunc(cs.debounce, func() {
		if ctx.Err() != nil {
			return
		}
		cb()
	})
}

// Run watches the skills & rules directories until ctx is canceled.
func (cs *ConfigSyncer) Run(ctx context.Context) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		slog.Warn("fsnotify watcher unavailable; falling back to periodic sync", "err", err)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cs.SyncAll()
			}
		}
	}
	defer watcher.Close()

	walkOpts := agentcfg.WalkOptions{
		MaxDepth:   16,
		MaxFiles:   maxConfigFileCount,
		SkipHidden: true,
		DeniedDirs: agentcfg.DefaultDeniedDirs(cs.homeDir),
		HomeDir:    cs.homeDir,
	}
	watchedDirs := make(map[string]map[string]struct{}, len(cs.specs))
	addTree := func(sp bundleSpec) {
		watchedDirs[sp.bundleName] = make(map[string]struct{})
		if _, sErr := os.Stat(sp.localDir); sErr != nil {
			return
		}
		_ = agentcfg.WalkFollowingSymlinks(sp.localDir, walkOpts, func(p string, d os.DirEntry, wErr error) error {
			if wErr != nil {
				return nil
			}
			if d.IsDir() {
				_ = watcher.Add(p)
				watchedDirs[sp.bundleName][p] = struct{}{}
				if realP, err := filepath.EvalSymlinks(p); err == nil && realP != p {
					watchedDirs[sp.bundleName][realP] = struct{}{}
				}
			}
			return nil
		})
	}

	// Ensure base config directories exist and watch them (plus their parents for atomic dir replacements).
	for _, sp := range cs.specs {
		_ = os.MkdirAll(sp.localDir, 0o755)
		_ = watcher.Add(filepath.Dir(sp.localDir))
		addTree(sp)
	}
	configJSONPath := filepath.Join(cs.geminiConfigDir, "config.json")
	if cs.projectsDir != "" {
		_ = os.MkdirAll(cs.projectsDir, 0o755)
		_ = watcher.Add(filepath.Dir(cs.projectsDir))
		_ = watcher.Add(cs.projectsDir)
	}

	// Initial push on start.
	cs.SyncAll()

	for {
		select {
		case <-ctx.Done():
			cs.mu.Lock()
			for _, tm := range cs.timers {
				tm.Stop()
			}
			cs.mu.Unlock()
			return

		case ev, ok := <-watcher.Events:
			if !ok {
				return
			}
			if ev.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Remove|fsnotify.Rename) != 0 {
				if cs.projectsDir != "" && (ev.Name == cs.projectsDir || strings.HasPrefix(ev.Name, cs.projectsDir+string(filepath.Separator))) {
					if ev.Op&(fsnotify.Create|fsnotify.Rename) != 0 {
						_ = watcher.Add(cs.projectsDir)
					}
					cs.scheduleProjects(ctx)
				}
				if ev.Name == configJSONPath {
					for _, sp := range cs.specs {
						if sp.bundleName == "gemini-plugins" {
							cs.scheduleBundle(ctx, sp)
							break
						}
					}
				}
				for _, sp := range cs.specs {
					matched := ev.Name == sp.localDir || strings.HasPrefix(ev.Name, sp.localDir+string(filepath.Separator))
					if !matched {
						for wd := range watchedDirs[sp.bundleName] {
							if ev.Name == wd || strings.HasPrefix(ev.Name, wd+string(filepath.Separator)) {
								matched = true
								break
							}
						}
					}
					if matched {
						if ev.Op&(fsnotify.Create|fsnotify.Rename) != 0 {
							addTree(sp)
						}
						cs.scheduleBundle(ctx, sp)
						break
					}
				}
			}

		case wErr, ok := <-watcher.Errors:
			if !ok {
				return
			}
			if wErr != nil {
				slog.Debug("fsnotify error", "err", wErr)
			}
		}
	}
}
