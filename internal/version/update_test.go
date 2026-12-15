package version

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestIsNewer(t *testing.T) {
	cases := []struct {
		cur, lat string
		want     bool
	}{
		{"v1.0.0", "v1.0.1", true},
		{"v1.0.0", "v1.1.0", true},
		{"v1.0.0", "v2.0.0", true},
		{"v1.0.0-rc.1", "v1.0.0", true},
		{"v1.0.0", "v1.0.0", false},
		{"v1.2.0", "v1.1.9", false},
		{"v1.0.0", "v1.0.0-rc.1", false},
		{"dev", "v1.0.0", false},
		{"v1.0.0", "not-a-version", false},
	}
	for _, tc := range cases {
		if got := IsNewer(tc.cur, tc.lat); got != tc.want {
			t.Errorf("IsNewer(%q, %q) = %v, want %v", tc.cur, tc.lat, got, tc.want)
		}
	}
}

func TestIsDevVersion(t *testing.T) {
	cases := []struct {
		v    string
		want bool
	}{
		{"dev", true},
		{"", true},
		{"a1b2c3d", true},
		{"v0.1.3-dirty", true},
		{"v0.1.3-2-g4a44dbf", true},
		{"v0.1.3-2-g4a44dbf-dirty", true},
		{"v0.1.3", false},
		{"v1.2.3-rc.1", false},
	}
	for _, tc := range cases {
		if got := isDevVersion(tc.v); got != tc.want {
			t.Errorf("isDevVersion(%q) = %v, want %v", tc.v, got, tc.want)
		}
	}
}

func TestDefaultSandboxImageFor(t *testing.T) {
	cases := []struct {
		v    string
		want string
	}{
		{"v0.1.4", "ghcr.io/lenart12/tether-sandbox:0.1.4"},
		{"v1.2.3-rc.1", "ghcr.io/lenart12/tether-sandbox:1.2.3-rc.1"},
		{"dev", "tether-sandbox:latest"},
		{"", "tether-sandbox:latest"},
		{"v0.1.4-2-gabcdef", "tether-sandbox:latest"},
		{"v0.1.4-dirty", "tether-sandbox:latest"},
	}
	for _, tc := range cases {
		if got := defaultSandboxImageFor(tc.v); got != tc.want {
			t.Errorf("defaultSandboxImageFor(%q) = %q, want %q", tc.v, got, tc.want)
		}
	}
}

func TestCheckerCachingAndETag(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("User-Agent") == "" {
			t.Error("expected User-Agent header")
		}
		if r.Header.Get("If-None-Match") == `"etag-1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"etag-1"`)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"v1.2.0","html_url":"https://github.com/Lenart12/tether-mcp/releases/tag/v1.2.0"}`))
	}))
	defer srv.Close()

	chk := &Checker{
		repo:       DefaultRepo,
		current:    "v1.0.0",
		apiBaseURL: srv.URL,
		httpClient: srv.Client(),
		ttl:        time.Hour,
	}

	info := chk.Check(context.Background(), false)
	if !info.UpdateAvailable || info.LatestVersion != "v1.2.0" {
		t.Fatalf("unexpected first check: %+v", info)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 hit, got %d", hits.Load())
	}

	// Second non-forced check should hit cache.
	_ = chk.Check(context.Background(), false)
	if hits.Load() != 1 {
		t.Fatalf("expected cached check (1 hit), got %d", hits.Load())
	}

	// Forced check should send ETag and accept 304.
	info2 := chk.Check(context.Background(), true)
	if !info2.UpdateAvailable || info2.LatestVersion != "v1.2.0" {
		t.Fatalf("unexpected forced check after 304: %+v", info2)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 hits, got %d", hits.Load())
	}
}
