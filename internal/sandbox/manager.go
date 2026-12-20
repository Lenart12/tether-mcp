package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/Lenart12/tether-mcp/internal/fileops"
	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/version"
)

// Config controls ephemeral Docker sandbox containers.
type Config struct {
	DefaultImage     string
	DefaultWorkspace string
	IdleTTL          time.Duration
	ReaperInterval   time.Duration
	MemoryMB         int64
	CPUs             float64
	// DataDir is the Broker's local data directory (used to check whether synced config dirs exist).
	DataDir string
	// HostDataDir is the host path corresponding to DataDir when broker itself runs inside Docker.
	// Defaults to DataDir if empty.
	HostDataDir string
	// CustomLabels are extra Docker labels applied to sandbox containers.
	CustomLabels map[string]string
}

// SpawnOptions configures a single ephemeral sandbox container.
type SpawnOptions struct {
	SessionID           string
	UserID              string
	Workspace           string
	DefaultConfigHostID string
}

// SpawnResult describes a newly started sandbox container.
type SpawnResult struct {
	ContainerID   string
	Image         string
	Workspace     string
	WorkspaceName string
	Persistent    bool
}

// Runtime defines the sandbox operations required by the Broker (mockable in unit tests).
type Runtime interface {
	Spawn(ctx context.Context, opts SpawnOptions) (*SpawnResult, error)
	Remove(ctx context.Context, containerID string) error
	Snapshot(ctx context.Context, containerID, workspace, workspaceName string) (*protocol.WorkspaceSnapshot, error)
	ViewFile(ctx context.Context, containerID, workspace string, p protocol.ViewFileParams) (string, *protocol.Image, error)
	SearchFiles(ctx context.Context, containerID, workspace string, p protocol.SearchFilesParams) (string, error)
	CreateFile(ctx context.Context, containerID, workspace string, p protocol.CreateFileParams) (protocol.ToolResponse, error)
	EditFile(ctx context.Context, containerID, workspace string, p protocol.EditFileParams) (protocol.ToolResponse, error)
	RevertFile(ctx context.Context, containerID, workspace string, p protocol.RevertFileParams) error
	RunCommand(ctx context.Context, userID, containerID, workspace string, p protocol.RunCommandParams) (string, error)
	ReadSkill(ctx context.Context, containerID, workspace, name string) (string, error)
	ManageTask(ctx context.Context, userID, containerID, workspace string, p protocol.ManageTaskParams) (string, error)
	ListSessionTasks(sessionID string) []protocol.TaskInfo
	StopSessionTasks(ctx context.Context, sessionID string)
	SetTaskEventHandler(h TaskEventHandler)
}

var _ Runtime = (*Manager)(nil)

type pullFlight struct {
	done chan struct{}
	err  error
}

// Manager manages ephemeral Docker containers via the Docker Engine API.
type Manager struct {
	cli         *client.Client
	cfg         Config
	tasksMu     sync.Mutex
	tasks       map[string]map[string]*taskHandle // sessionID -> taskID -> handle
	pullMu      sync.Mutex
	pulls       map[string]*pullFlight // image -> in-flight pull
	onTaskEvent TaskEventHandler
}

// NewManager connects to the local Docker daemon using environment defaults.
func NewManager(cfg Config) (*Manager, error) {
	if cfg.DefaultImage == "" {
		cfg.DefaultImage = version.DefaultSandboxImage()
	}
	if cfg.DefaultWorkspace == "" {
		cfg.DefaultWorkspace = "/workspace"
	}
	if cfg.IdleTTL <= 0 {
		cfg.IdleTTL = 30 * time.Minute
	}
	if cfg.ReaperInterval <= 0 {
		cfg.ReaperInterval = 30 * time.Second
	}
	if cfg.MemoryMB <= 0 {
		cfg.MemoryMB = 2048
	}
	if cfg.CPUs <= 0 {
		cfg.CPUs = 2
	}
	if cfg.HostDataDir == "" {
		cfg.HostDataDir = cfg.DataDir
	}

	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("docker client: %w", err)
	}
	return &Manager{
		cli:   cli,
		cfg:   cfg,
		tasks: make(map[string]map[string]*taskHandle),
		pulls: make(map[string]*pullFlight),
	}, nil
}

// ParseLabels parses comma-separated Docker container labels (key=value or bare key).
func ParseLabels(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	out := make(map[string]string)
	for _, part := range strings.Split(raw, ",") {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		key, val, hasEq := strings.Cut(entry, "=")
		key = strings.TrimSpace(key)
		if key == "" {
			return nil, fmt.Errorf("invalid label %q: empty key", entry)
		}
		if strings.HasPrefix(key, "tether.") {
			return nil, fmt.Errorf("invalid label %q: tether.* labels are reserved", entry)
		}
		if hasEq {
			val = strings.TrimSpace(val)
		}
		out[key] = val
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func buildContainerLabels(custom map[string]string, opts SpawnOptions, wsName string) map[string]string {
	labels := make(map[string]string, len(custom)+4)
	for k, v := range custom {
		if k == "" || strings.HasPrefix(k, "tether.") {
			continue
		}
		labels[k] = v
	}
	labels["tether.managed"] = "true"
	labels["tether.session_id"] = opts.SessionID
	labels["tether.user_id"] = opts.UserID
	if wsName != "" {
		labels["tether.workspace"] = wsName
	}
	return labels
}

// EnsureImage verifies that img exists locally in Docker and pulls it if missing.
// Concurrent callers for the same image share a single in-flight pull.
func (m *Manager) EnsureImage(ctx context.Context, img string) (bool, error) {
	img = strings.TrimSpace(img)
	if img == "" {
		img = m.cfg.DefaultImage
	}
	if _, err := m.cli.ImageInspect(ctx, img); err == nil {
		return false, nil
	} else if !errdefs.IsNotFound(err) {
		return false, fmt.Errorf("inspect sandbox image %s: %w", img, err)
	}

	m.pullMu.Lock()
	flight, inFlight := m.pulls[img]
	if !inFlight {
		flight = &pullFlight{done: make(chan struct{})}
		m.pulls[img] = flight
		go func() {
			pullCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			flight.err = m.pullImage(pullCtx, img)
			close(flight.done)
			m.pullMu.Lock()
			delete(m.pulls, img)
			m.pullMu.Unlock()
		}()
	}
	m.pullMu.Unlock()

	select {
	case <-flight.done:
		if flight.err != nil {
			return false, flight.err
		}
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func (m *Manager) pullImage(ctx context.Context, img string) error {
	rc, err := m.cli.ImagePull(ctx, img, image.PullOptions{})
	if err != nil {
		return fmt.Errorf("pull image %s: %w", img, err)
	}
	defer rc.Close()
	if _, err := io.Copy(io.Discard, rc); err != nil {
		return fmt.Errorf("pull image %s stream: %w", img, err)
	}
	return nil
}

// Close closes the underlying Docker API client.
func (m *Manager) Close() error {
	return m.cli.Close()
}

// Ping verifies Docker daemon reachability.
func (m *Manager) Ping(ctx context.Context) error {
	_, err := m.cli.Ping(ctx)
	return err
}

// Config returns the active sandbox configuration.
func (m *Manager) Config() Config {
	return m.cfg
}

// Spawn creates and starts an ephemeral container for a session, mounting any synced skills & rules read-only.
func (m *Manager) Spawn(ctx context.Context, opts SpawnOptions) (*SpawnResult, error) {
	img := m.cfg.DefaultImage

	rawWS := strings.TrimSpace(opts.Workspace)
	ws := m.cfg.DefaultWorkspace
	var wsName string
	var persistent bool

	mounts := m.buildConfigMounts(opts.UserID, opts.DefaultConfigHostID)

	if name, ok := SanitizeWorkspaceName(rawWS); ok && m.cfg.DataDir != "" && opts.UserID != "" {
		localPath := filepath.Join(m.cfg.DataDir, "workspaces", opts.UserID, name)
		if err := os.MkdirAll(localPath, 0o755); err != nil {
			return nil, fmt.Errorf("create persistent workspace dir: %w", err)
		}
		hostPath := filepath.Join(m.cfg.HostDataDir, "workspaces", opts.UserID, name)
		if abs, err := filepath.Abs(hostPath); err == nil {
			hostPath = abs
		}
		mounts = append(mounts, mount.Mount{
			Type:     mount.TypeBind,
			Source:   hostPath,
			Target:   m.cfg.DefaultWorkspace,
			ReadOnly: false,
		})
		ws = m.cfg.DefaultWorkspace
		wsName = name
		persistent = true
	} else if rawWS != "" && !strings.EqualFold(rawWS, "scratch") {
		ws = ResolvePOSIXPath(m.cfg.DefaultWorkspace, rawWS)
	}

	containerName := "tether-sbx-" + strings.TrimPrefix(opts.SessionID, "sess_")
	if len(containerName) > 48 {
		containerName = containerName[:48]
	}

	labels := buildContainerLabels(m.cfg.CustomLabels, opts, wsName)

	pidsLimit := int64(512)
	createContainer := func() (container.CreateResponse, error) {
		return m.cli.ContainerCreate(ctx,
			&container.Config{
				Image:      img,
				Cmd:        []string{"sleep", "infinity"},
				WorkingDir: ws,
				Env:        []string{"HOME=/root", "TETHER_SESSION_ID=" + opts.SessionID},
				Labels:     labels,
			},
			&container.HostConfig{
				Mounts:      mounts,
				CapDrop:     []string{"ALL"},
				CapAdd:      []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "SETUID", "SETGID"},
				SecurityOpt: []string{"no-new-privileges:true"},
				Resources: container.Resources{
					Memory:    m.cfg.MemoryMB * 1024 * 1024,
					NanoCPUs:  int64(m.cfg.CPUs * 1e9),
					PidsLimit: &pidsLimit,
				},
			},
			nil, nil, containerName,
		)
	}

	resp, err := createContainer()
	if err != nil && errdefs.IsNotFound(err) {
		if _, pullErr := m.EnsureImage(ctx, img); pullErr != nil {
			return nil, fmt.Errorf("create sandbox container (image=%s): %w", img, pullErr)
		}
		resp, err = createContainer()
	}
	if err != nil {
		return nil, fmt.Errorf("create sandbox container (image=%s): %w", img, err)
	}

	if err := m.cli.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		_ = m.Remove(context.Background(), resp.ID)
		return nil, fmt.Errorf("start sandbox container: %w", err)
	}

	// Ensure workspace & spill directories exist inside container.
	_, _, _, _ = m.execRaw(ctx, resp.ID, "/", []string{"mkdir", "-p", ws, SpillDir})

	return &SpawnResult{
		ContainerID:   resp.ID,
		Image:         img,
		Workspace:     ws,
		WorkspaceName: wsName,
		Persistent:    persistent,
	}, nil
}

func (m *Manager) buildConfigMounts(userID, hostID string) []mount.Mount {
	if m.cfg.DataDir == "" || userID == "" || hostID == "" {
		return nil
	}
	if strings.Contains(hostID, "..") || strings.ContainsAny(hostID, `/\`) {
		return nil
	}
	userConfigsBase := filepath.Clean(filepath.Join(m.cfg.DataDir, "configs", userID))
	type mapping struct {
		sub    string
		target string
	}
	mappings := []mapping{
		{sub: "agents-skills", target: "/root/.agents/skills"},
		{sub: "gemini-skills", target: "/root/.gemini/skills"},
		{sub: "gemini-rules", target: "/root/.gemini/config/rules"},
		{sub: "gemini-plugins", target: "/root/.gemini/config/plugins"},
	}

	var mounts []mount.Mount
	for _, mp := range mappings {
		localPath := filepath.Clean(filepath.Join(userConfigsBase, hostID, mp.sub))
		if !strings.HasPrefix(localPath, userConfigsBase+string(filepath.Separator)) {
			continue
		}
		info, err := os.Stat(localPath)
		if err != nil || !info.IsDir() {
			continue
		}
		hostPath := filepath.Clean(filepath.Join(m.cfg.HostDataDir, "configs", userID, hostID, mp.sub))
		if abs, err := filepath.Abs(hostPath); err == nil {
			hostPath = abs
		}
		mounts = append(mounts, mount.Mount{
			Type:     mount.TypeBind,
			Source:   hostPath,
			Target:   mp.target,
			ReadOnly: true,
		})
	}
	return mounts
}

// Remove force-removes a sandbox container and its anonymous volumes.
func (m *Manager) Remove(ctx context.Context, containerID string) error {
	if containerID == "" {
		return nil
	}
	err := m.cli.ContainerRemove(ctx, containerID, container.RemoveOptions{
		Force:         true,
		RemoveVolumes: true,
	})
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "no such container") {
		return nil
	}
	return err
}

// CleanupOrphans removes any tether.managed=true containers not present in activeContainerIDs,
// and returns the set of still-running managed container IDs so the broker can reconcile dead DB sessions.
func (m *Manager) CleanupOrphans(ctx context.Context, activeContainerIDs map[string]struct{}) (int, map[string]struct{}, error) {
	f := filters.NewArgs(filters.Arg("label", "tether.managed=true"))
	list, err := m.cli.ContainerList(ctx, container.ListOptions{All: true, Filters: f})
	if err != nil {
		return 0, nil, err
	}
	running := make(map[string]struct{})
	removed := 0
	for _, c := range list {
		if _, keep := activeContainerIDs[c.ID]; keep && c.State == "running" {
			running[c.ID] = struct{}{}
			continue
		}
		if err := m.Remove(ctx, c.ID); err == nil {
			removed++
		}
	}
	return removed, running, nil
}

// Snapshot collects top-level files, git status, rules, and 1-line skill index inside the sandbox.

func (m *Manager) spillIfLarge(ctx context.Context, containerID, text, prefix string) (string, error) {
	if len(text) <= fileops.MaxInlineBytes {
		return text, nil
	}
	spillPath := path.Join(SpillDir, fmt.Sprintf("%s-%s.txt", fileops.SanitizeSpillPrefix(prefix), randomHex(4)))
	if err := m.writeFile(ctx, containerID, spillPath, []byte(text)); err != nil {
		return fileops.FormatSpilledOutput(text, ""), nil
	}
	return fileops.FormatSpilledOutput(text, spillPath), nil
}

func (m *Manager) statPath(ctx context.Context, containerID, target string) (container.PathStat, bool, error) {
	stat, err := m.cli.ContainerStatPath(ctx, containerID, target)
	if err != nil {
		if errdefs.IsNotFound(err) ||
			strings.Contains(strings.ToLower(err.Error()), "no such file") ||
			strings.Contains(strings.ToLower(err.Error()), "not found") ||
			strings.Contains(strings.ToLower(err.Error()), "could not find") {
			return container.PathStat{}, false, nil
		}
		return container.PathStat{}, false, err
	}
	return stat, true, nil
}

func (m *Manager) pathExists(ctx context.Context, containerID, target string) (bool, error) {
	_, exists, err := m.statPath(ctx, containerID, target)
	return exists, err
}

func (m *Manager) isRegularNonSymlink(ctx context.Context, containerID, target string) (bool, error) {
	_, _, code, err := m.execRaw(ctx, containerID, "/", []string{"sh", "-c", `test -f "$1" && test ! -L "$1"`, "--", target})
	if err != nil {
		return false, err
	}
	return code == 0, nil
}

func (m *Manager) pathNotExistsOrSymlink(ctx context.Context, containerID, target string) (bool, error) {
	_, _, code, err := m.execRaw(ctx, containerID, "/", []string{"sh", "-c", `test ! -e "$1" && test ! -L "$1"`, "--", target})
	if err != nil {
		return false, err
	}
	return code == 0, nil
}

func (m *Manager) removeFile(ctx context.Context, containerID, target string) error {
	_, stderr, code, err := m.execRaw(ctx, containerID, "/", []string{"rm", "-f", "--", target})
	if err != nil || code != 0 {
		return fmt.Errorf("remove %s: exit=%d stderr=%s err=%v", target, code, strings.TrimSpace(stderr), err)
	}
	return nil
}

func (m *Manager) moveFile(ctx context.Context, containerID, src, dst string) error {
	_, stderr, code, err := m.execRaw(ctx, containerID, "/", []string{
		"sh", "-c", `mkdir -p -- "$1" && mv -T -- "$2" "$3"`, "--", path.Dir(dst), src, dst,
	})
	if err != nil || code != 0 {
		return fmt.Errorf("move %s to %s: exit=%d stderr=%s err=%v", src, dst, code, strings.TrimSpace(stderr), err)
	}
	return nil
}

const (
	maxReadFileBytes = fileops.MaxReadBytes
	maxSymlinkHops   = 16
)

var errIsDirectory = errors.New("not a file (is a directory)")

func (m *Manager) readFile(ctx context.Context, containerID, target string) ([]byte, error) {
	return m.readFileWithLimit(ctx, containerID, target, maxReadFileBytes, false, 0, make(map[string]struct{}))
}

func (m *Manager) readFileBounded(ctx context.Context, containerID, target string, maxBytes int64) ([]byte, error) {
	return m.readFileWithLimit(ctx, containerID, target, maxBytes, true, 0, make(map[string]struct{}))
}

func (m *Manager) readFileWithLimit(ctx context.Context, containerID, target string, maxBytes int64, allowTruncate bool, depth int, visited map[string]struct{}) ([]byte, error) {
	if depth > maxSymlinkHops {
		return nil, fmt.Errorf("read %s: too many symlink hops", target)
	}
	cleaned := path.Clean(target)
	if _, seen := visited[cleaned]; seen {
		return nil, fmt.Errorf("read %s: symlink loop detected", target)
	}
	visited[cleaned] = struct{}{}

	rc, stat, err := m.cli.CopyFromContainer(ctx, containerID, cleaned)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", target, err)
	}

	if stat.Mode.IsDir() {
		_ = rc.Close()
		return nil, fmt.Errorf("%w: %s", errIsDirectory, target)
	}
	tr := tar.NewReader(rc)
	hdr, err := tr.Next()
	if err != nil {
		_ = rc.Close()
		return nil, fmt.Errorf("read tar for %s: %w", target, err)
	}
	if hdr.Typeflag == tar.TypeDir {
		_ = rc.Close()
		return nil, fmt.Errorf("%w: %s", errIsDirectory, target)
	}
	if hdr.Typeflag == tar.TypeSymlink {
		resolved := hdr.Linkname
		_ = rc.Close()
		if !strings.HasPrefix(resolved, "/") {
			resolved = path.Clean(path.Join(path.Dir(cleaned), resolved))
		}
		return m.readFileWithLimit(ctx, containerID, resolved, maxBytes, allowTruncate, depth+1, visited)
	}
	limit := maxBytes + 1
	if allowTruncate {
		limit = maxBytes
	}
	data, readErr := io.ReadAll(io.LimitReader(tr, limit))
	_ = rc.Close()
	if readErr != nil {
		return nil, readErr
	}
	if !allowTruncate && int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("read %s: file exceeds maximum readable size (%d bytes)", target, maxBytes)
	}
	return data, nil
}

func (m *Manager) writeFile(ctx context.Context, containerID, target string, content []byte) error {
	return m.writeFileWithMode(ctx, containerID, target, content, 0o644)
}

func (m *Manager) writeFileWithMode(ctx context.Context, containerID, target string, content []byte, mode int64) error {
	if mode == 0 {
		mode = 0o644
	}
	parent := path.Dir(target)
	base := path.Base(target)

	if _, stderr, code, err := m.execRaw(ctx, containerID, "/", []string{"mkdir", "-p", parent}); err != nil || code != 0 {
		return fmt.Errorf("mkdir -p %s: exit=%d stderr=%s err=%v", parent, code, stderr, err)
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	hdr := &tar.Header{
		Name:    base,
		Mode:    mode,
		Size:    int64(len(content)),
		ModTime: time.Now(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if _, err := tw.Write(content); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}

	return m.cli.CopyToContainer(ctx, containerID, parent, &buf, container.CopyToContainerOptions{
		AllowOverwriteDirWithFile: false,
	})
}

func (m *Manager) statFileMode(ctx context.Context, containerID, target string) int64 {
	stat, err := m.cli.ContainerStatPath(ctx, containerID, target)
	if err != nil {
		return 0o644
	}
	if perm := stat.Mode.Perm(); perm != 0 {
		return int64(perm)
	}
	return 0o644
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (m *Manager) execShell(ctx context.Context, containerID, workdir, command string, timeout time.Duration) (string, string, int, error) {
	secs := int(timeout.Seconds())
	if secs < 1 {
		secs = 1
	}
	// Give the host context slightly more slack than the in-container timeout so `timeout -k 2`
	// cleanly kills the container process tree before Docker detaches.
	tctx, cancel := context.WithTimeout(ctx, timeout+3*time.Second)
	defer cancel()

	// Prefer bash + GNU/busybox timeout when installed in the sandbox image.
	shellScript := `sec="$1"; cmd="$2"
if command -v bash >/dev/null 2>&1; then shbin="bash"; else shbin="sh"; fi
if command -v timeout >/dev/null 2>&1; then
  exec timeout -k 2 "$sec" "$shbin" -c "$cmd"
else
  exec "$shbin" -c "$cmd"
fi`
	cmd := []string{"/bin/sh", "-c", shellScript, "--", fmt.Sprintf("%d", secs), command}
	stdout, stderr, code, err := m.execRaw(tctx, containerID, workdir, cmd)
	if errors.Is(tctx.Err(), context.DeadlineExceeded) || code == 124 || code == 137 && errors.Is(tctx.Err(), context.DeadlineExceeded) {
		return stdout, stderr + "\n[command timed out]", 124, nil
	}
	return stdout, stderr, code, err
}

func (m *Manager) execRaw(ctx context.Context, containerID, workdir string, cmd []string) (string, string, int, error) {
	execResp, err := m.cli.ContainerExecCreate(ctx, containerID, container.ExecOptions{
		AttachStdout: true,
		AttachStderr: true,
		WorkingDir:   workdir,
		Cmd:          cmd,
	})
	if err != nil {
		return "", "", -1, err
	}

	attach, err := m.cli.ContainerExecAttach(ctx, execResp.ID, container.ExecAttachOptions{})
	if err != nil {
		return "", "", -1, err
	}
	defer attach.Close()

	var stdoutBuf, stderrBuf syncBuffer
	done := make(chan error, 1)
	go func() {
		_, cpErr := stdcopy.StdCopy(&stdoutBuf, &stderrBuf, attach.Reader)
		done <- cpErr
	}()

	select {
	case <-ctx.Done():
		attach.Close()
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
		}
		return stdoutBuf.String(), stderrBuf.String(), -1, ctx.Err()
	case cpErr := <-done:
		if cpErr != nil && !errors.Is(cpErr, io.EOF) {
			return stdoutBuf.String(), stderrBuf.String(), -1, cpErr
		}
	}

	inspect, err := m.cli.ContainerExecInspect(ctx, execResp.ID)
	if err != nil {
		return stdoutBuf.String(), stderrBuf.String(), -1, err
	}
	return stdoutBuf.String(), stderrBuf.String(), inspect.ExitCode, nil
}
