package hostagent

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Lenart12/tether-mcp/internal/protocol"
)

type agyProjectFile struct {
	ID               string              `json:"id"`
	Name             string              `json:"name"`
	ProjectResources agyProjectResources `json:"projectResources"`
	PermissionGrants map[string]any      `json:"permissionGrants"`
	Settings         map[string]any      `json:"settings"`
	IsWorkspaceOnly  bool                `json:"isWorkspaceOnly"`
}

type agyProjectResources struct {
	Resources []agyResource `json:"resources,omitempty"`
}

type agyResource struct {
	FolderURI string        `json:"folderUri,omitempty"`
	GitFolder *agyGitFolder `json:"gitFolder,omitempty"`
}

type agyGitFolder struct {
	FolderURI     string `json:"folderUri,omitempty"`
	DefaultBranch string `json:"defaultBranch,omitempty"`
}

func antigravityProjectsDir(homeDir string) string {
	if strings.TrimSpace(homeDir) == "" {
		homeDir, _ = os.UserHomeDir()
	}
	if strings.TrimSpace(homeDir) == "" {
		return ""
	}
	return filepath.Join(homeDir, ".gemini", "config", "projects")
}

func folderURIToPath(rawURI string) (string, bool) {
	rawURI = strings.TrimSpace(rawURI)
	if rawURI == "" {
		return "", false
	}
	u, err := url.Parse(rawURI)
	if err != nil || u.Scheme != "file" {
		return "", false
	}
	p := u.Path
	if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	if p == "" {
		return "", false
	}
	return filepath.Clean(filepath.FromSlash(p)), true
}

func pathToFolderURI(p string) string {
	slash := filepath.ToSlash(filepath.Clean(p))
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	return (&url.URL{Scheme: "file", Path: slash}).String()
}

func extractProjectFolderPath(pf agyProjectFile) (string, bool) {
	for _, res := range pf.ProjectResources.Resources {
		if res.GitFolder != nil && res.GitFolder.FolderURI != "" {
			if p, ok := folderURIToPath(res.GitFolder.FolderURI); ok {
				return p, true
			}
		}
		if res.FolderURI != "" {
			if p, ok := folderURIToPath(res.FolderURI); ok {
				return p, true
			}
		}
	}
	return "", false
}

// DiscoverAntigravityProjects reads local folder projects from ~/.gemini/config/projects/*.json.
func DiscoverAntigravityProjects(homeDir string) []protocol.WorkspaceInfo {
	dir := antigravityProjectsDir(homeDir)
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	seen := make(map[string]struct{})
	var out []protocol.WorkspaceInfo
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, ent.Name()))
		if err != nil {
			continue
		}
		var pf agyProjectFile
		if err := json.Unmarshal(raw, &pf); err != nil {
			continue
		}
		localPath, ok := extractProjectFolderPath(pf)
		if !ok {
			continue
		}
		if _, dup := seen[localPath]; dup {
			continue
		}
		info, err := os.Stat(localPath)
		if err != nil || !info.IsDir() {
			continue
		}
		seen[localPath] = struct{}{}
		name := strings.TrimSpace(pf.Name)
		if name == "" {
			name = filepath.Base(localPath)
		}
		t := info.ModTime().UTC()
		if fi, fErr := ent.Info(); fErr == nil && fi.ModTime().UTC().After(t) {
			t = fi.ModTime().UTC()
		}
		out = append(out, protocol.WorkspaceInfo{
			Name:       name,
			Path:       localPath,
			Persistent: true,
			UpdatedAt:  &t,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

// DiscoverHostWorkspaces merges registered local projects (~/.gemini/config/projects) with configured workspace roots.
func DiscoverHostWorkspaces(roots []string, homeDir string) []protocol.WorkspaceInfo {
	agy := DiscoverAntigravityProjects(homeDir)
	scanned := DiscoverWorkspaces(roots)

	seen := make(map[string]struct{}, len(agy)+len(scanned))
	out := make([]protocol.WorkspaceInfo, 0, len(agy)+len(scanned))
	for _, w := range agy {
		clean := filepath.Clean(w.Path)
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, w)
	}
	for _, w := range scanned {
		clean := filepath.Clean(w.Path)
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

// CreateAntigravityProject creates (or opens) a project folder and registers it in ~/.gemini/config/projects/.
func CreateAntigravityProject(homeDir, defaultWorkspace, rawName, rawPath string) (protocol.WorkspaceInfo, error) {
	if strings.TrimSpace(homeDir) == "" {
		homeDir, _ = os.UserHomeDir()
	}
	name := strings.TrimSpace(rawName)
	targetPath := strings.TrimSpace(rawPath)

	// Allow entering a path directly in the name field if path wasn't provided separately.
	if targetPath == "" {
		if name == "" {
			return protocol.WorkspaceInfo{}, errors.New("project name or path is required")
		}
		if strings.HasPrefix(name, "~/") || filepath.IsAbs(name) {
			targetPath = name
			name = filepath.Base(filepath.Clean(targetPath))
		} else {
			if strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
				return protocol.WorkspaceInfo{}, errors.New("invalid project name")
			}
			base := strings.TrimSpace(defaultWorkspace)
			if base == "" {
				base = homeDir
			}
			targetPath = filepath.Join(base, name)
		}
	}

	if strings.HasPrefix(targetPath, "~/") && homeDir != "" {
		targetPath = filepath.Join(homeDir, strings.TrimPrefix(targetPath, "~/"))
	} else if targetPath == "~" && homeDir != "" {
		targetPath = homeDir
	}
	absPath, err := filepath.Abs(targetPath)
	if err != nil {
		return protocol.WorkspaceInfo{}, fmt.Errorf("resolve project path: %w", err)
	}
	cleanPath := filepath.Clean(absPath)
	if name == "" {
		name = filepath.Base(cleanPath)
	}

	if err := os.MkdirAll(cleanPath, 0o755); err != nil {
		return protocol.WorkspaceInfo{}, fmt.Errorf("create project folder: %w", err)
	}

	projectsDir := antigravityProjectsDir(homeDir)
	if projectsDir == "" {
		return protocol.WorkspaceInfo{}, errors.New("home directory not configured")
	}
	if err := os.MkdirAll(projectsDir, 0o755); err != nil {
		return protocol.WorkspaceInfo{}, fmt.Errorf("create projects config dir: %w", err)
	}

	// Return existing project if one already points to cleanPath.
	if entries, err := os.ReadDir(projectsDir); err == nil {
		for _, ent := range entries {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
				continue
			}
			full := filepath.Join(projectsDir, ent.Name())
			raw, rErr := os.ReadFile(full)
			if rErr != nil {
				continue
			}
			var pf agyProjectFile
			if json.Unmarshal(raw, &pf) != nil {
				continue
			}
			if p, ok := extractProjectFolderPath(pf); ok && p == cleanPath {
				now := time.Now().UTC()
				resName := strings.TrimSpace(pf.Name)
				if resName == "" {
					resName = name
				}
				return protocol.WorkspaceInfo{
					Name:       resName,
					Path:       cleanPath,
					Persistent: true,
					UpdatedAt:  &now,
				}, nil
			}
		}
	}

	id := uuid.NewString()
	uri := pathToFolderURI(cleanPath)
	var res agyResource
	if st, sErr := os.Stat(filepath.Join(cleanPath, ".git")); sErr == nil && st != nil {
		res.GitFolder = &agyGitFolder{FolderURI: uri}
	} else {
		res.FolderURI = uri
	}
	pf := agyProjectFile{
		ID:               id,
		Name:             name,
		ProjectResources: agyProjectResources{Resources: []agyResource{res}},
		PermissionGrants: map[string]any{"v2Migrated": true},
		Settings:         map[string]any{},
		IsWorkspaceOnly:  false,
	}
	encoded, err := json.MarshalIndent(pf, "", "  ")
	if err != nil {
		return protocol.WorkspaceInfo{}, err
	}
	dst := filepath.Join(projectsDir, id+".json")
	tmp, err := os.CreateTemp(projectsDir, ".project-*.tmp")
	if err != nil {
		return protocol.WorkspaceInfo{}, fmt.Errorf("write project config: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(append(encoded, '\n')); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return protocol.WorkspaceInfo{}, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return protocol.WorkspaceInfo{}, err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return protocol.WorkspaceInfo{}, err
	}

	now := time.Now().UTC()
	return protocol.WorkspaceInfo{
		Name:       name,
		Path:       cleanPath,
		Persistent: true,
		UpdatedAt:  &now,
	}, nil
}

// RemoveAntigravityProject unlists a project from ~/.gemini/config/projects/ without deleting local files.
func RemoveAntigravityProject(homeDir, rawPath string) error {
	targetPath := strings.TrimSpace(rawPath)
	if targetPath == "" {
		return errors.New("project path is required")
	}
	if strings.HasPrefix(targetPath, "~/") && homeDir != "" {
		targetPath = filepath.Join(homeDir, strings.TrimPrefix(targetPath, "~/"))
	}
	cleanPath := filepath.Clean(targetPath)
	projectsDir := antigravityProjectsDir(homeDir)
	if projectsDir == "" {
		return errors.New("home directory not configured")
	}
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return os.ErrNotExist
		}
		return err
	}
	removed := false
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		full := filepath.Join(projectsDir, ent.Name())
		raw, rErr := os.ReadFile(full)
		if rErr != nil {
			continue
		}
		var pf agyProjectFile
		if json.Unmarshal(raw, &pf) != nil {
			continue
		}
		if p, ok := extractProjectFolderPath(pf); ok && p == cleanPath {
			if err := os.Remove(full); err != nil {
				return err
			}
			removed = true
		}
	}
	if !removed {
		return os.ErrNotExist
	}
	return nil
}
