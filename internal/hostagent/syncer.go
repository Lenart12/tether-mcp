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
	specs := []bundleSpec{
		{bundleName: "agents-skills", localDir: filepath.Join(homeDir, ".agents", "skills")},
		{bundleName: "gemini-skills", localDir: filepath.Join(homeDir, ".gemini", "skills")},
		{bundleName: "gemini-rules", localDir: filepath.Join(homeDir, ".gemini", "config", "rules")},
		{bundleName: "gemini-plugins", localDir: filepath.Join(homeDir, ".gemini", "config", "plugins")},
	}
	return &ConfigSyncer{
		specs:       specs,
		projectsDir: antigravityProjectsDir(homeDir),
		onSync:      cb,
		timers:      make(map[string]*time.Timer),
		debounce:    300 * time.Millisecond,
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
		if payload, ok := buildBundlePayload(sp); ok {
			cs.onSync(payload)
		}
	}
}

const (
	maxConfigFileBytes   = 2 * 1024 * 1024 // 2 MiB per config file
	maxConfigBundleBytes = 8 * 1024 * 1024 // 8 MiB raw (~10.7 MiB base64 JSON, well under 16 MiB WS limit)
)

func buildBundlePayload(sp bundleSpec) (protocol.ConfigSyncPayload, bool) {
	info, err := os.Stat(sp.localDir)
	if err != nil || !info.IsDir() {
		return protocol.ConfigSyncPayload{}, false
	}
	var files []protocol.ConfigSyncFile
	var totalBytes int64
	_ = filepath.WalkDir(sp.localDir, func(p string, d os.DirEntry, wErr error) error {
		if wErr != nil {
			return nil
		}
		if d.IsDir() {
			if p != sp.localDir && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			return nil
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
		if payload, ok := buildBundlePayload(sp); ok {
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

	addTree := func(root string) {
		if _, sErr := os.Stat(root); sErr != nil {
			return
		}
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, wErr error) error {
			if wErr != nil {
				return nil
			}
			if d.IsDir() {
				if p != root && strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				_ = watcher.Add(p)
			}
			return nil
		})
	}

	// Ensure base config directories exist and watch them (plus their parents for atomic dir replacements).
	for _, sp := range cs.specs {
		_ = os.MkdirAll(sp.localDir, 0o755)
		_ = watcher.Add(filepath.Dir(sp.localDir))
		addTree(sp.localDir)
	}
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
				for _, sp := range cs.specs {
					if ev.Name == sp.localDir || strings.HasPrefix(ev.Name, sp.localDir+string(filepath.Separator)) {
						if ev.Op&(fsnotify.Create|fsnotify.Rename) != 0 {
							addTree(sp.localDir)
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
