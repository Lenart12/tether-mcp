package version

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Lenart12/tether-mcp/internal/protocol"
)

const (
	// DefaultRepo is the upstream GitHub repository checked for releases.
	DefaultRepo = "Lenart12/tether-mcp"

	defaultCheckTTL = 6 * time.Hour
)

// UpdateInfo describes the current build version and whether a newer GitHub Release exists.
type UpdateInfo struct {
	CurrentVersion  string    `json:"current_version"`
	LatestVersion   string    `json:"latest_version,omitempty"`
	ReleaseURL      string    `json:"release_url,omitempty"`
	UpdateAvailable bool      `json:"update_available"`
	Disabled        bool      `json:"disabled,omitempty"`
	CheckedAt       time.Time `json:"checked_at,omitempty"`
}

// Checker polls the GitHub Releases API at most once per TTL, using ETag conditional requests.
type Checker struct {
	repo       string
	current    string
	apiBaseURL string
	httpClient *http.Client
	ttl        time.Duration
	disabled   bool

	mu     sync.Mutex
	etag   string
	cached UpdateInfo
}

// NewChecker constructs a cached GitHub Releases update checker for currentVersion.
func NewChecker(currentVersion string) *Checker {
	disabled := strings.TrimSpace(os.Getenv("TETHER_DISABLE_UPDATE_CHECK")) == "1"
	return &Checker{
		repo:       DefaultRepo,
		current:    strings.TrimSpace(currentVersion),
		apiBaseURL: "https://api.github.com",
		httpClient: protocol.NewHTTPClient(5 * time.Second),
		ttl:        defaultCheckTTL,
		disabled:   disabled,
	}
}

// Check returns cached update information if fresh, or queries GitHub Releases when stale or force=true.
// Network or rate-limit errors are handled silently and return the last known state.
func (c *Checker) Check(ctx context.Context, force bool) UpdateInfo {
	c.mu.Lock()
	if c.disabled {
		info := UpdateInfo{CurrentVersion: c.current, Disabled: true}
		c.mu.Unlock()
		return info
	}
	if !force && !c.cached.CheckedAt.IsZero() && time.Since(c.cached.CheckedAt) < c.ttl {
		info := c.cached
		c.mu.Unlock()
		return info
	}
	etag := c.etag
	prev := c.cached
	c.mu.Unlock()

	url := strings.TrimRight(c.apiBaseURL, "/") + "/repos/" + c.repo + "/releases/latest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return UpdateInfo{CurrentVersion: c.current}
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "tether-mcp/"+c.current)
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if !prev.CheckedAt.IsZero() {
			return prev
		}
		return UpdateInfo{CurrentVersion: c.current}
	}
	defer resp.Body.Close()

	now := time.Now().UTC()
	if resp.StatusCode == http.StatusNotModified && !prev.CheckedAt.IsZero() {
		prev.CheckedAt = now
		c.mu.Lock()
		c.cached = prev
		c.mu.Unlock()
		return prev
	}
	if resp.StatusCode != http.StatusOK {
		if !prev.CheckedAt.IsZero() {
			return prev
		}
		return UpdateInfo{CurrentVersion: c.current}
	}

	var rel struct {
		TagName string `json:"tag_name"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil || strings.TrimSpace(rel.TagName) == "" {
		return UpdateInfo{CurrentVersion: c.current}
	}

	info := UpdateInfo{
		CurrentVersion:  c.current,
		LatestVersion:   strings.TrimSpace(rel.TagName),
		ReleaseURL:      strings.TrimSpace(rel.HTMLURL),
		UpdateAvailable: IsNewer(c.current, rel.TagName),
		CheckedAt:       now,
	}
	c.mu.Lock()
	if newTag := strings.TrimSpace(resp.Header.Get("ETag")); newTag != "" {
		c.etag = newTag
	}
	c.cached = info
	c.mu.Unlock()
	return info
}

// IsNewer reports whether latest is a strictly higher semantic version than current.
// Non-semver current builds (such as "dev") return false.
func IsNewer(current, latest string) bool {
	cMaj, cMin, cPat, cPre, ok1 := parseSemver(current)
	lMaj, lMin, lPat, lPre, ok2 := parseSemver(latest)
	if !ok1 || !ok2 {
		return false
	}
	if lMaj != cMaj {
		return lMaj > cMaj
	}
	if lMin != cMin {
		return lMin > cMin
	}
	if lPat != cPat {
		return lPat > cPat
	}
	// Stable release is newer than a pre-release of the same version.
	if cPre != "" && lPre == "" {
		return true
	}
	if cPre == "" && lPre != "" {
		return false
	}
	return lPre > cPre
}

func parseSemver(raw string) (maj, min, pat int, pre string, ok bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return 0, 0, 0, "", false
	}
	var err error
	if maj, err = strconv.Atoi(parts[0]); err != nil || maj < 0 {
		return 0, 0, 0, "", false
	}
	if min, err = strconv.Atoi(parts[1]); err != nil || min < 0 {
		return 0, 0, 0, "", false
	}
	if pat, err = strconv.Atoi(parts[2]); err != nil || pat < 0 {
		return 0, 0, 0, "", false
	}
	return maj, min, pat, pre, true
}
