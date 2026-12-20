package agentcfg

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestParseFrontmatter(t *testing.T) {
	t.Run("no frontmatter", func(t *testing.T) {
		in := "# Heading\r\n\r\nBody text.\r\n"
		fm := ParseFrontmatter(in)
		if fm.HasFrontmatter {
			t.Fatalf("expected HasFrontmatter=false")
		}
		if fm.Body != "# Heading\n\nBody text.\n" {
			t.Fatalf("unexpected body: %q", fm.Body)
		}
	})

	t.Run("unclosed frontmatter treated as plain body", func(t *testing.T) {
		in := "---\nname: broken\n# Not closed\n"
		fm := ParseFrontmatter(in)
		if fm.HasFrontmatter {
			t.Fatalf("expected HasFrontmatter=false")
		}
		if fm.Body != in {
			t.Fatalf("unexpected body: %q", fm.Body)
		}
	})

	t.Run("UTF-8 BOM and CRLF with dot-dot-dot close", func(t *testing.T) {
		in := "\uFEFF---\r\nname: \"demo-rule\"\r\ndescription: 'Handles   CRLF\r\n  and BOM'\r\ntrigger:  GLOB \r\nglobs: \"**/src/foo/**, ~/src/bar/**\"\r\n...\r\n\r\n# Rule Body\r\nLine 2\r\n"
		fm := ParseFrontmatter(in)
		if !fm.HasFrontmatter {
			t.Fatalf("expected HasFrontmatter=true")
		}
		if fm.Name != "demo-rule" {
			t.Fatalf("Name = %q, want %q", fm.Name, "demo-rule")
		}
		if fm.Description != "Handles CRLF and BOM" {
			t.Fatalf("Description = %q, want %q", fm.Description, "Handles CRLF and BOM")
		}
		if fm.Trigger != "glob" {
			t.Fatalf("Trigger = %q, want %q", fm.Trigger, "glob")
		}
		wantGlobs := []string{"**/src/foo/**", "~/src/bar/**"}
		if !reflect.DeepEqual(fm.Globs, wantGlobs) {
			t.Fatalf("Globs = %#v, want %#v", fm.Globs, wantGlobs)
		}
		if fm.Body != "# Rule Body\nLine 2\n" {
			t.Fatalf("Body = %q, want %q", fm.Body, "# Rule Body\nLine 2\n")
		}
	})

	t.Run("YAML block scalars", func(t *testing.T) {
		styles := []struct {
			name   string
			header string
		}{
			{"literal", "|"},
			{"folded", ">"},
			{"literal strip", "|-"},
			{"folded strip", ">-"},
			{"literal keep", "|+"},
			{"folded keep", ">+"},
			{"explicit indent literal", "|2"},
			{"explicit indent folded strip", ">-2"},
		}
		for _, tc := range styles {
			t.Run(tc.name, func(t *testing.T) {
				doc := "---\nname: blk\ndescription: " + tc.header + "\n  First line\n  second   line\n\n  third line\n\n---\n\nBody\n"
				fm := ParseFrontmatter(doc)
				if !fm.HasFrontmatter {
					t.Fatalf("expected HasFrontmatter=true")
				}
				if fm.Description != "First line second line third line" {
					t.Fatalf("Description = %q, want %q", fm.Description, "First line second line third line")
				}
				if fm.Body != "Body\n" {
					t.Fatalf("Body = %q, want %q", fm.Body, "Body\n")
				}
			})
		}
	})

	t.Run("YAML list vs comma-separated globs and singular glob fallback", func(t *testing.T) {
		listDoc := "---\ntrigger: glob\nglobs:\n  - \"**/*.go\"\n  - \"**/src/topograf/**\"\n---\nbody"
		fm := ParseFrontmatter(listDoc)
		want := []string{"**/*.go", "**/src/topograf/**"}
		if !reflect.DeepEqual(fm.Globs, want) {
			t.Fatalf("list Globs = %#v, want %#v", fm.Globs, want)
		}

		inlineListDoc := "---\ntrigger: glob\nglobs: [\"a/**\", \"b/**\"]\n---\nbody"
		fm = ParseFrontmatter(inlineListDoc)
		want = []string{"a/**", "b/**"}
		if !reflect.DeepEqual(fm.Globs, want) {
			t.Fatalf("inline list Globs = %#v, want %#v", fm.Globs, want)
		}

		commaDoc := "---\ntrigger: glob\nglobs: \"a/**,  b/** , \"\n---\nbody"
		fm = ParseFrontmatter(commaDoc)
		if !reflect.DeepEqual(fm.Globs, want) {
			t.Fatalf("comma Globs = %#v, want %#v", fm.Globs, want)
		}

		singularDoc := "---\ntrigger: glob\nglob: \"~/src/solo/**\"\n---\nbody"
		fm = ParseFrontmatter(singularDoc)
		if !reflect.DeepEqual(fm.Globs, []string{"~/src/solo/**"}) {
			t.Fatalf("singular glob = %#v", fm.Globs)
		}
	})

	t.Run("lenient fallback with unquoted colons and multiline continuation", func(t *testing.T) {
		doc := "---\nname: auth-helper\ndescription: Auth helper: refreshes tokens\n  when the session: expires\ntrigger: GLOB\nglobs: **/*.go, **/src/auth/**\n---\n\n# Auth\n"
		fm := ParseFrontmatter(doc)
		if !fm.HasFrontmatter {
			t.Fatalf("expected HasFrontmatter=true")
		}
		if fm.Name != "auth-helper" {
			t.Fatalf("Name = %q", fm.Name)
		}
		wantDesc := "Auth helper: refreshes tokens when the session: expires"
		if fm.Description != wantDesc {
			t.Fatalf("Description = %q, want %q", fm.Description, wantDesc)
		}
		if fm.Trigger != "glob" {
			t.Fatalf("Trigger = %q", fm.Trigger)
		}
		wantGlobs := []string{"**/*.go", "**/src/auth/**"}
		if !reflect.DeepEqual(fm.Globs, wantGlobs) {
			t.Fatalf("Globs = %#v, want %#v", fm.Globs, wantGlobs)
		}
		if fm.Body != "# Auth\n" {
			t.Fatalf("Body = %q", fm.Body)
		}
	})

	t.Run("lenient fallback without continuation and with block scalar", func(t *testing.T) {
		doc := "---\nname: single\ndescription: Auth helper: refreshes tokens\ntrigger: always_on\n---\nHello\n"
		fm := ParseFrontmatter(doc)
		if fm.Description != "Auth helper: refreshes tokens" {
			t.Fatalf("Description = %q", fm.Description)
		}
		if fm.Trigger != "always_on" {
			t.Fatalf("Trigger = %q", fm.Trigger)
		}

		blockFallback := "---\nname: bad: colon: name\ndescription: >-\n  Line one: with colon\n  and line two\nglobs:\n  - \"**/src/a/**\"\n  - '**/src/b/**'\n---\nText\n"
		fm = ParseFrontmatter(blockFallback)
		if fm.Name != "bad: colon: name" {
			t.Fatalf("Name = %q", fm.Name)
		}
		if fm.Description != "Line one: with colon and line two" {
			t.Fatalf("Description = %q", fm.Description)
		}
		if !reflect.DeepEqual(fm.Globs, []string{"**/src/a/**", "**/src/b/**"}) {
			t.Fatalf("Globs = %#v", fm.Globs)
		}
	})
}

func TestGlobMatching(t *testing.T) {
	tests := []struct {
		pattern   string
		candidate string
		want      bool
	}{
		// ** zero, one, and multi-segment matches
		{"a/**/b", "a/b", true},
		{"a/**/b", "a/x/b", true},
		{"a/**/b", "a/x/y/z/b", true},
		{"a/**/b", "a/xb", false},

		// Leading and trailing **
		{"**/src/topograf/**", "/home/lenart/src/topograf", true},
		{"**/src/topograf/**", "/home/lenart/src/topograf/", true},
		{"**/src/topograf/**", "/home/lenart/src/topograf/cmd/main.go", true},
		{"**/src/topograf/**", "/src/topograf/", true},
		{"**/src/topograf/**", "/home/lenart/src/other/", false},
		{"/home/lenart/src/topograf/**", "/home/lenart/src/topograf", true},
		{"/home/lenart/src/topograf/**", "/home/lenart/src/topograf/", true},
		{"/home/lenart/src/topograf/**", "/home/lenart/src/topograf2/", false},
		{"**/topograf", "/topograf", true},
		{"**/topograf", "topograf", true},
		{"**", "/anything/at/all", true},

		// Single-segment *, ?, [...]
		{"/home/*/src/topograf", "/home/lenart/src/topograf", true},
		{"/home/*/src/topograf", "/home/a/b/src/topograf", false},
		{"/src/app-?", "/src/app-1", true},
		{"/src/app-?", "/src/app-12", false},
		{"/src/[a-c]*.go", "/src/beta.go", true},
		{"/src/[a-c]*.go", "/src/delta.go", false},

		// Windows separators
		{`C:\Users\lenart\src\topograf\**`, `C:/Users/lenart/src/topograf/`, true},
		{`**/src/topograf/**`, `C:\Users\lenart\src\topograf\`, true},

		// Absolute vs relative mismatch
		{"/src/foo", "src/foo", false},
		{"src/foo", "/src/foo", false},
		{"*/*", "/foo", false},

		// Empty / malformed patterns
		{"", "/home/lenart", false},
		{"/src/[unclosed", "/src/a", false},
	}

	for _, tc := range tests {
		got := MatchGlob(tc.pattern, tc.candidate)
		if got != tc.want {
			t.Errorf("MatchGlob(%q, %q) = %v, want %v", tc.pattern, tc.candidate, got, tc.want)
		}
	}
}

func TestExpandHomeAndWorkspaceCandidates(t *testing.T) {
	if got := ExpandHome("~/src/topograf/**", "/home/lenart"); got != "/home/lenart/src/topograf/**" {
		t.Fatalf("ExpandHome = %q", got)
	}
	if got := ExpandHome(`~\src\topograf\**`, `C:\Users\lenart\`); got != "C:/Users/lenart/src/topograf/**" {
		t.Fatalf("ExpandHome windows = %q", got)
	}
	if got := ExpandHome("~", "/home/lenart/"); got != "/home/lenart" {
		t.Fatalf("ExpandHome tilde = %q", got)
	}

	hostCands := HostWorkspaceCandidates("/home/lenart/src/topograf/")
	wantHost := []string{"/home/lenart/src/topograf", "/home/lenart/src/topograf/"}
	if !reflect.DeepEqual(hostCands, wantHost) {
		t.Fatalf("HostWorkspaceCandidates = %#v, want %#v", hostCands, wantHost)
	}

	if !MatchesAnyGlob([]string{"~/src/topograf/**"}, hostCands, "/home/lenart") {
		t.Fatalf("expected ~/src/topograf/** to match host workspace")
	}

	sandboxUnnamed := SandboxWorkspaceCandidates("/workspace", "")
	wantUnnamed := []string{"/workspace", "/workspace/"}
	if !reflect.DeepEqual(sandboxUnnamed, wantUnnamed) {
		t.Fatalf("SandboxWorkspaceCandidates unnamed = %#v, want %#v", sandboxUnnamed, wantUnnamed)
	}

	sandboxNamed := SandboxWorkspaceCandidates("/workspace/", "topograf")
	wantNamed := []string{
		"/workspace",
		"/workspace/",
		"/workspace/topograf",
		"/workspace/topograf/",
		"/src/topograf",
		"/src/topograf/",
	}
	if !reflect.DeepEqual(sandboxNamed, wantNamed) {
		t.Fatalf("SandboxWorkspaceCandidates named = %#v, want %#v", sandboxNamed, wantNamed)
	}

	if !MatchesAnyGlob([]string{"**/src/topograf/**"}, sandboxNamed, "/root") {
		t.Fatalf("expected **/src/topograf/** to match named sandbox workspace")
	}
	if !MatchesAnyGlob([]string{"~/src/topograf/**"}, sandboxNamed, "/root") {
		t.Fatalf("expected ~/src/topograf/** to match named sandbox workspace when homeDir=/root")
	}
	if MatchesAnyGlob([]string{"~/src/other/**"}, sandboxNamed, "/root") {
		t.Fatalf("did not expect ~/src/other/** to match named sandbox workspace when homeDir=/root")
	}
	if MatchesAnyGlob([]string{"~/src/topograf/**"}, sandboxNamed, "/home/other") {
		t.Fatalf("did not expect ~/src/topograf/** to rewrite for non-/root homeDir")
	}
	if MatchesAnyGlob([]string{"**/src/other/**"}, sandboxNamed, "/root") {
		t.Fatalf("did not expect **/src/other/** to match named sandbox workspace")
	}
}

func TestShouldInjectRule(t *testing.T) {
	cands := HostWorkspaceCandidates("/home/lenart/src/topograf")

	cases := []struct {
		name string
		doc  string
		want bool
	}{
		{"no frontmatter", "# Plain rule", true},
		{"empty trigger", "---\nname: x\n---\nbody", true},
		{"always_on", "---\ntrigger: always_on\n---\nbody", true},
		{"glob match", "---\ntrigger: glob\nglobs: ~/src/topograf/**\n---\nbody", true},
		{"glob mismatch", "---\ntrigger: glob\nglobs: ~/src/other/**\n---\nbody", false},
		{"model_decision skipped", "---\ntrigger: model_decision\ndescription: use when deploying\n---\nbody", false},
		{"manual skipped", "---\ntrigger: manual\n---\nbody", false},
		{"unknown skipped", "---\ntrigger: future_mode\n---\nbody", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fm := ParseFrontmatter(tc.doc)
			if got := ShouldInjectRule(fm, cands, "/home/lenart"); got != tc.want {
				t.Fatalf("ShouldInjectRule = %v, want %v (fm=%+v)", got, tc.want, fm)
			}
		})
	}
}

func TestTruncateRuleContent(t *testing.T) {
	short := "hello world"
	if got := TruncateRuleContent(short, 100); got != short {
		t.Fatalf("short content altered: %q", got)
	}

	// Multi-byte UTF-8 characters near the boundary + line boundary snapping.
	line := "čšž-" + strings.Repeat("a", 40) + "\n"
	big := strings.Repeat(line, 20)
	maxBytes := 200
	got := TruncateRuleContent(big, maxBytes)
	if len(got) > maxBytes {
		t.Fatalf("truncated length %d exceeds maxBytes %d", len(got), maxBytes)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("truncated string is not valid UTF-8")
	}
	if !strings.HasSuffix(got, ruleTruncationNotice) {
		t.Fatalf("missing truncation notice in %q", got)
	}
	prefix := strings.TrimSuffix(got, ruleTruncationNotice)
	if strings.Contains(prefix, "\n") {
		lastLine := prefix[strings.LastIndexByte(prefix, '\n')+1:]
		if lastLine != strings.TrimSuffix(line, "\n") {
			t.Fatalf("expected clean line boundary, got last line %q", lastLine)
		}
	}

	// Single long UTF-8 line without newlines must still stay valid UTF-8 and bounded.
	singleLine := strings.Repeat("ščž", 100)
	gotSingle := TruncateRuleContent(singleLine, 120)
	if len(gotSingle) > 120 || !utf8.ValidString(gotSingle) {
		t.Fatalf("invalid single-line truncation: len=%d valid=%v", len(gotSingle), utf8.ValidString(gotSingle))
	}
}

func TestSelectRulesPrecedenceDedupAndBudgets(t *testing.T) {
	matchPaths := HostWorkspaceCandidates("/home/lenart/src/topograf")

	t.Run("precedence, filtering, and canonical dedup", func(t *testing.T) {
		candidates := []RuleCandidate{
			{
				Path:          "/plugins/p/rules/low.md",
				CanonicalPath: "/real/shared.md",
				Content:       "low-precedence copy",
				Precedence:    2,
			},
			{
				Path:          "/workspace/.agents/rules/high.md",
				CanonicalPath: "/real/shared.md",
				Content:       "high-precedence copy",
				Precedence:    0,
			},
			{
				Path:       "/global/skipped.md",
				Content:    "---\ntrigger: manual\n---\nmanual only",
				Precedence: 1,
			},
			{
				Path:       "/global/glob-match.md",
				Content:    "---\ntrigger: glob\nglobs: '**/src/topograf/**'\n---\nmatched glob",
				Precedence: 1,
			},
			{
				Path:       "/global/glob-miss.md",
				Content:    "---\ntrigger: glob\nglobs: '**/src/other/**'\n---\nmissed glob",
				Precedence: 1,
			},
		}

		got := SelectRules(candidates, matchPaths, "/home/lenart")
		if len(got) != 2 {
			t.Fatalf("got %d rules, want 2: %+v", len(got), got)
		}
		if got[0].Path != "/workspace/.agents/rules/high.md" || got[0].Content != "high-precedence copy" {
			t.Fatalf("unexpected rule[0]: %+v", got[0])
		}
		if got[1].Path != "/global/glob-match.md" {
			t.Fatalf("unexpected rule[1]: %+v", got[1])
		}
	})

	t.Run("per-file 24 KiB truncation and 64 KiB aggregate stub demotion", func(t *testing.T) {
		oversized := strings.Repeat("rule content line 1234567890\n", 1200) // ~34.8 KiB > 24 KiB
		chunk24k := strings.Repeat("x", MaxRuleFileBytes-100)

		candidates := []RuleCandidate{
			{Path: "/r/1.md", Content: oversized, Precedence: 0},
			{Path: "/r/2.md", Content: chunk24k, Precedence: 0},
			{Path: "/r/3.md", Content: chunk24k, Precedence: 0}, // 24k + 24k + 24k > 64k -> stub
			{Path: "/r/4.md", Content: "small trailing rule", Precedence: 1},
		}

		got := SelectRules(candidates, matchPaths, "/home/lenart")
		if len(got) != 4 {
			t.Fatalf("got %d rules, want 4", len(got))
		}
		if len(got[0].Content) > MaxRuleFileBytes || !strings.HasSuffix(got[0].Content, ruleTruncationNotice) {
			t.Fatalf("rule[0] not properly truncated: len=%d", len(got[0].Content))
		}
		if got[1].Content != chunk24k {
			t.Fatalf("rule[1] should be intact, len=%d", len(got[1].Content))
		}
		if got[2].Content != omittedRuleStub {
			t.Fatalf("rule[2] expected omitted stub, got %q", got[2].Content)
		}
		if got[3].Content != omittedRuleStub {
			t.Fatalf("rule[3] expected omitted stub once budget exceeded, got %q", got[3].Content)
		}
	})
}

func TestPluginsEnablement(t *testing.T) {
	tmp := t.TempDir()

	// Missing config.json returns empty map.
	if ov := LoadPluginOverrides(filepath.Join(tmp, "missing")); len(ov) != 0 {
		t.Fatalf("expected empty overrides for missing dir, got %v", ov)
	}

	// Malformed config.json returns empty map.
	badCfgDir := filepath.Join(tmp, "badcfg")
	if err := os.MkdirAll(badCfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badCfgDir, "config.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ov := LoadPluginOverrides(badCfgDir); len(ov) != 0 {
		t.Fatalf("expected empty overrides for malformed json, got %v", ov)
	}

	// Valid config.json with overrides (plus entry without "enabled" field).
	cfgDir := filepath.Join(tmp, "cfg")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgJSON := `{
		"plugins": {
			"force-enabled": {"enabled": true},
			"force-disabled": {"enabled": false},
			"no-flag": {}
		}
	}`
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(cfgJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	overrides := LoadPluginOverrides(cfgDir)
	if len(overrides) != 2 || !overrides["force-enabled"] || overrides["force-disabled"] {
		t.Fatalf("unexpected overrides: %v", overrides)
	}

	// Default enabled (no manifest).
	defaultDir := filepath.Join(tmp, "plugins", "default-plugin")
	if err := os.MkdirAll(defaultDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if !IsPluginEnabled(defaultDir, "default-plugin", overrides) {
		t.Fatalf("expected default-plugin to be enabled")
	}

	// Manifest disabled via plugin.json.
	disabledDir := filepath.Join(tmp, "plugins", "disabled-root")
	if err := os.MkdirAll(disabledDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(disabledDir, "plugin.json"), []byte(`{"disabled": true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if IsPluginEnabled(disabledDir, "disabled-root", overrides) {
		t.Fatalf("expected disabled-root to be disabled via plugin.json")
	}

	// Manifest disabled via .antigravity-plugin/plugin.json.
	agDisabledDir := filepath.Join(tmp, "plugins", "ag-disabled")
	if err := os.MkdirAll(filepath.Join(agDisabledDir, ".antigravity-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agDisabledDir, ".antigravity-plugin", "plugin.json"), []byte(`{"disabled": true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if IsPluginEnabled(agDisabledDir, "ag-disabled", overrides) {
		t.Fatalf("expected ag-disabled to be disabled via .antigravity-plugin/plugin.json")
	}

	// Manifest disabled via .claude-plugin/plugin.json.
	claudeDisabledDir := filepath.Join(tmp, "plugins", "claude-disabled")
	if err := os.MkdirAll(filepath.Join(claudeDisabledDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDisabledDir, ".claude-plugin", "plugin.json"), []byte(`{"disabled": true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if IsPluginEnabled(claudeDisabledDir, "claude-disabled", overrides) {
		t.Fatalf("expected claude-disabled to be disabled via .claude-plugin/plugin.json")
	}

	// Override enabling a manifest-disabled plugin.
	if !IsPluginEnabled(disabledDir, "force-enabled", overrides) {
		t.Fatalf("expected config.json override=true to re-enable manifest-disabled plugin")
	}

	// Override disabling an otherwise enabled plugin.
	if IsPluginEnabled(defaultDir, "force-disabled", overrides) {
		t.Fatalf("expected config.json override=false to disable enabled plugin")
	}

	// Entry without explicit "enabled" falls back to manifest.
	if IsPluginEnabled(disabledDir, "no-flag", overrides) {
		t.Fatalf("expected no-flag entry to fall back to manifest disabled=true")
	}
}

func TestWalkFollowingSymlinks(t *testing.T) {
	tmp := t.TempDir()

	// Build directory layout:
	//   root/
	//     real.md
	//     .hidden/secret.md
	//     link-file.md -> external/ext.md
	//     link-dir -> external/sub (contains sub/nested.md and cycle back to root)
	//     broken-link -> does-not-exist
	//     denied-dir-link -> fakehome/.ssh
	//     denied-file-link -> fakehome/.ssh/id_ed25519
	//     deep/d1/d2/d3/too-deep.md
	root := filepath.Join(tmp, "root")
	extDir := filepath.Join(tmp, "external")
	extSub := filepath.Join(extDir, "sub")
	fakeHome := filepath.Join(tmp, "fakehome")
	sshDir := filepath.Join(fakeHome, ".ssh")

	for _, d := range []string{
		filepath.Join(root, ".hidden"),
		filepath.Join(root, "deep", "d1", "d2", "d3"),
		extSub,
		sshDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	write := func(p, body string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "real.md"), "real")
	write(filepath.Join(root, ".hidden", "secret.md"), "hidden")
	write(filepath.Join(extDir, "ext.md"), "external file")
	write(filepath.Join(extSub, "nested.md"), "nested external file")
	write(filepath.Join(sshDir, "id_ed25519"), "private key")
	write(filepath.Join(root, "deep", "d1", "at-d1.md"), "d1")
	write(filepath.Join(root, "deep", "d1", "d2", "at-d2.md"), "d2")
	write(filepath.Join(root, "deep", "d1", "d2", "d3", "too-deep.md"), "d3")

	// Symlinks including an A -> B -> A directory cycle.
	links := [][2]string{
		{filepath.Join(extDir, "ext.md"), filepath.Join(root, "link-file.md")},
		{extSub, filepath.Join(root, "link-dir")},
		{root, filepath.Join(extSub, "back-to-root")}, // cycle: root -> link-dir (extSub) -> back-to-root (root)
		{filepath.Join(tmp, "does-not-exist"), filepath.Join(root, "broken-link")},
		{sshDir, filepath.Join(root, "denied-dir-link")},
		{filepath.Join(sshDir, "id_ed25519"), filepath.Join(root, "denied-file-link")},
	}
	for _, l := range links {
		if err := os.Symlink(l[0], l[1]); err != nil {
			t.Fatal(err)
		}
	}

	var seenFiles []string
	err := WalkFollowingSymlinks(root, WalkOptions{
		MaxDepth:   3,
		SkipHidden: true,
		DeniedDirs: DefaultDeniedDirs(fakeHome),
	}, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			rel, rErr := filepath.Rel(root, p)
			if rErr != nil {
				return rErr
			}
			seenFiles = append(seenFiles, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkFollowingSymlinks error: %v", err)
	}

	// Depth counts from root=0:
	//   real.md (depth 1)
	//   link-file.md (depth 1)
	//   link-dir/nested.md (depth 2)
	//   deep/d1/at-d1.md (depth 3)
	//   deep/d1/d2/at-d2.md (depth 4 -> excluded by MaxDepth=3)
	//   .hidden/secret.md -> excluded by SkipHidden
	//   denied-dir-link / denied-file-link -> excluded by DeniedDirs
	//   back-to-root cycle -> terminated without loop
	want := []string{
		"deep/d1/at-d1.md",
		"link-dir/nested.md",
		"link-file.md",
		"real.md",
	}
	if !reflect.DeepEqual(seenFiles, want) {
		t.Fatalf("seenFiles = %#v, want %#v", seenFiles, want)
	}

	// Verify hidden root directory itself is still walked when SkipHidden=true.
	hiddenRoot := filepath.Join(root, ".hidden")
	var hiddenRootFiles []string
	err = WalkFollowingSymlinks(hiddenRoot, WalkOptions{SkipHidden: true}, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			hiddenRootFiles = append(hiddenRootFiles, d.Name())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkFollowingSymlinks on hidden root failed: %v", err)
	}
	if !reflect.DeepEqual(hiddenRootFiles, []string{"secret.md"}) {
		t.Fatalf("hiddenRootFiles = %#v, want [secret.md]", hiddenRootFiles)
	}
}

func TestWalkFollowingSymlinksSecurityAndLimits(t *testing.T) {
	write := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("blocks ancestor, root, home, hidden home, Library, and AppData symlinks", func(t *testing.T) {
		tmp := t.TempDir()
		fakeHome := filepath.Join(tmp, "home")
		root := filepath.Join(fakeHome, ".gemini", "skills", "my-skill")
		allowedTarget := filepath.Join(fakeHome, "src", "shared", "good.md")
		allowedHiddenTarget := filepath.Join(fakeHome, ".agents", "shared", "agents-ok.md")

		write(filepath.Join(root, "SKILL.md"), "skill")
		write(allowedTarget, "good")
		write(allowedHiddenTarget, "agents ok")
		write(filepath.Join(fakeHome, ".kube", "config"), "kube secret")
		write(filepath.Join(fakeHome, ".netrc"), "netrc secret")
		write(filepath.Join(fakeHome, ".mozilla", "profile.ini"), "browser secret")
		write(filepath.Join(fakeHome, "Library", "Keychains", "login.keychain"), "keychain secret")
		write(filepath.Join(fakeHome, "AppData", "Roaming", "secret.txt"), "appdata secret")
		write(filepath.Join(fakeHome, "top.txt"), "home root file")

		links := [][2]string{
			{allowedTarget, filepath.Join(root, "good-link.md")},
			{allowedHiddenTarget, filepath.Join(root, "agents-link.md")},
			{"/", filepath.Join(root, "fs-root")},
			{fakeHome, filepath.Join(root, "home-root")},
			{tmp, filepath.Join(root, "home-ancestor")},
			{filepath.Join(root, "..", ".."), filepath.Join(root, "root-ancestor")},
			{filepath.Join(fakeHome, ".kube"), filepath.Join(root, "kube-dir")},
			{filepath.Join(fakeHome, ".kube", "config"), filepath.Join(root, "kube-file")},
			{filepath.Join(fakeHome, ".netrc"), filepath.Join(root, "netrc-file")},
			{filepath.Join(fakeHome, ".mozilla"), filepath.Join(root, "mozilla-dir")},
			{filepath.Join(fakeHome, "Library"), filepath.Join(root, "library-dir")},
			{filepath.Join(fakeHome, "AppData"), filepath.Join(root, "appdata-dir")},
		}
		for _, l := range links {
			if err := os.Symlink(l[0], l[1]); err != nil {
				t.Skipf("symlinks unsupported: %v", err)
			}
		}

		var seen []string
		err := WalkFollowingSymlinks(root, WalkOptions{
			HomeDir:    fakeHome,
			DeniedDirs: DefaultDeniedDirs(fakeHome),
		}, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				rel, rErr := filepath.Rel(root, p)
				if rErr != nil {
					return rErr
				}
				seen = append(seen, filepath.ToSlash(rel))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WalkFollowingSymlinks error: %v", err)
		}

		want := []string{"SKILL.md", "agents-link.md", "good-link.md"}
		if !reflect.DeepEqual(seen, want) {
			t.Fatalf("seen = %#v, want %#v", seen, want)
		}

		// Even with empty DeniedDirs, hidden home entries (.kube, .netrc, .mozilla),
		// Library, AppData, home root, and ancestors are still blocked.
		var seenNoDenied []string
		err = WalkFollowingSymlinks(root, WalkOptions{
			HomeDir: fakeHome,
		}, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				rel, rErr := filepath.Rel(root, p)
				if rErr != nil {
					return rErr
				}
				seenNoDenied = append(seenNoDenied, filepath.ToSlash(rel))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WalkFollowingSymlinks (nil DeniedDirs) error: %v", err)
		}
		if !reflect.DeepEqual(seenNoDenied, want) {
			t.Fatalf("seenNoDenied = %#v, want %#v", seenNoDenied, want)
		}
	})

	t.Run("blocks AllowedRoot escapes while allowing in-root symlinks", func(t *testing.T) {
		tmp := t.TempDir()
		repo := filepath.Join(tmp, "repo")
		rulesDir := filepath.Join(repo, ".agents", "rules")
		outside := filepath.Join(tmp, "outside")

		write(filepath.Join(rulesDir, "local.md"), "local")
		write(filepath.Join(repo, "docs", "shared-rule.md"), "in-repo")
		write(filepath.Join(outside, "secret.md"), "outside")

		if err := os.Symlink(filepath.Join(repo, "docs", "shared-rule.md"), filepath.Join(rulesDir, "in-repo.md")); err != nil {
			t.Skipf("symlinks unsupported: %v", err)
		}
		if err := os.Symlink(filepath.Join(outside, "secret.md"), filepath.Join(rulesDir, "escape-file.md")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(rulesDir, "escape-dir")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/", filepath.Join(rulesDir, "escape-root")); err != nil {
			t.Fatal(err)
		}

		var seen []string
		err := WalkFollowingSymlinks(rulesDir, WalkOptions{
			AllowedRoot: repo,
		}, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				rel, rErr := filepath.Rel(rulesDir, p)
				if rErr != nil {
					return rErr
				}
				seen = append(seen, filepath.ToSlash(rel))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WalkFollowingSymlinks error: %v", err)
		}

		want := []string{"in-repo.md", "local.md"}
		if !reflect.DeepEqual(seen, want) {
			t.Fatalf("seen = %#v, want %#v", seen, want)
		}
	})

	t.Run("enforces MaxFiles cap", func(t *testing.T) {
		root := t.TempDir()
		for i := 0; i < 20; i++ {
			write(filepath.Join(root, "sub", string(rune('a'+i))+".md"), "body")
		}

		count := 0
		err := WalkFollowingSymlinks(root, WalkOptions{
			MaxFiles: 5,
		}, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				count++
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WalkFollowingSymlinks error: %v", err)
		}
		if count != 5 {
			t.Fatalf("yielded %d files, want 5", count)
		}
	})
}
