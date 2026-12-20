package agentcfg

import (
	"path"
	"strings"
)

// ExpandHome replaces a leading "~" or "~/" in pattern with homeDir,
// normalizing path separators to forward slashes.
func ExpandHome(pattern, homeDir string) string {
	norm := strings.ReplaceAll(pattern, "\\", "/")
	if homeDir == "" {
		return norm
	}
	home := strings.TrimRight(strings.ReplaceAll(homeDir, "\\", "/"), "/")
	if norm == "~" {
		if home == "" {
			return "/"
		}
		return home
	}
	if strings.HasPrefix(norm, "~/") {
		return home + norm[1:]
	}
	return norm
}

// MatchGlob reports whether candidate matches pattern using slash-normalized
// glob semantics: "**" matches zero or more path segments, while "*", "?", and
// "[...]" match within a single segment via path.Match.
func MatchGlob(pattern, candidate string) bool {
	pat := collapseSlashes(strings.ReplaceAll(pattern, "\\", "/"))
	cand := collapseSlashes(strings.ReplaceAll(candidate, "\\", "/"))
	if pat == "" {
		return false
	}

	patAbs := strings.HasPrefix(pat, "/")
	candAbs := strings.HasPrefix(cand, "/")

	if patAbs && !candAbs {
		return false
	}
	if !patAbs && candAbs {
		if pat != "**" && !strings.HasPrefix(pat, "**/") {
			return false
		}
		cand = cand[1:]
	} else if patAbs && candAbs {
		pat = pat[1:]
		cand = cand[1:]
		if pat == "" && cand == "" {
			return true
		}
	}

	patSegs := splitSegments(pat)
	candSegs := splitSegments(cand)
	return matchSegments(patSegs, candSegs)
}

func collapseSlashes(s string) string {
	if !strings.Contains(s, "//") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	prevSlash := false
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			if prevSlash {
				continue
			}
			prevSlash = true
		} else {
			prevSlash = false
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func splitSegments(s string) []string {
	if s == "" {
		return nil
	}
	raw := strings.Split(s, "/")
	// Collapse adjacent "**" segments to avoid redundant DP work.
	out := make([]string, 0, len(raw))
	for _, seg := range raw {
		if seg == "**" && len(out) > 0 && out[len(out)-1] == "**" {
			continue
		}
		out = append(out, seg)
	}
	return out
}

func matchSegments(pat, cand []string) bool {
	pLen := len(pat)
	cLen := len(cand)

	// dp[j] represents whether pat[i:] matches cand[j:].
	next := make([]bool, cLen+1)
	curr := make([]bool, cLen+1)
	next[cLen] = true

	for i := pLen - 1; i >= 0; i-- {
		for j := range curr {
			curr[j] = false
		}
		if pat[i] == "**" {
			curr[cLen] = next[cLen]
			for j := cLen - 1; j >= 0; j-- {
				curr[j] = next[j] || curr[j+1]
			}
		} else {
			for j := cLen - 1; j >= 0; j-- {
				if !next[j+1] {
					continue
				}
				ok, err := path.Match(pat[i], cand[j])
				if err == nil && ok {
					curr[j] = true
				}
			}
		}
		next, curr = curr, next
	}

	return next[0]
}

// HostWorkspaceCandidates returns normalized candidate paths for matching glob
// rules against a host workspace directory.
func HostWorkspaceCandidates(ws string) []string {
	norm := normalizeCandidateBase(ws)
	if norm == "" {
		return nil
	}
	if norm == "/" {
		return []string{"/"}
	}
	return []string{norm, norm + "/"}
}

// SandboxWorkspaceCandidates returns normalized candidate paths for matching
// glob rules against a sandbox workspace, including synthetic named workspace
// paths when workspaceName is non-empty.
func SandboxWorkspaceCandidates(ws, workspaceName string) []string {
	base := normalizeCandidateBase(ws)
	if base == "" {
		base = "/workspace"
	}

	var out []string
	seen := make(map[string]struct{}, 6)
	addPair := func(p string) {
		p = normalizeCandidateBase(p)
		if p == "" {
			return
		}
		add := func(v string) {
			if _, ok := seen[v]; !ok {
				seen[v] = struct{}{}
				out = append(out, v)
			}
		}
		add(p)
		if p != "/" {
			add(p + "/")
		}
	}

	addPair(base)

	name := strings.Trim(strings.ReplaceAll(strings.TrimSpace(workspaceName), "\\", "/"), "/")
	if name != "" {
		addPair("/workspace/" + name)
		addPair("/src/" + name)
	}

	return out
}

// MatchesAnyGlob reports whether any glob pattern matches any candidate path,
// expanding leading "~/" against homeDir before matching.
func MatchesAnyGlob(globs, candidates []string, homeDir string) bool {
	if len(globs) == 0 || len(candidates) == 0 {
		return false
	}
	normHome := strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(homeDir), "\\", "/"), "/")
	for _, g := range globs {
		g = strings.TrimSpace(g)
		if g == "" {
			continue
		}
		expanded := ExpandHome(g, homeDir)
		for _, c := range candidates {
			if MatchGlob(expanded, c) {
				return true
			}
		}
		normGlob := strings.ReplaceAll(g, "\\", "/")
		if normHome == "/root" && strings.HasPrefix(normGlob, "~/") {
			sandboxGlob := "**/" + normGlob[2:]
			for _, c := range candidates {
				if MatchGlob(sandboxGlob, c) {
					return true
				}
			}
		}
	}
	return false
}

func normalizeCandidateBase(p string) string {
	s := strings.TrimSpace(p)
	if s == "" {
		return ""
	}
	s = collapseSlashes(strings.ReplaceAll(s, "\\", "/"))
	if s == "/" {
		return "/"
	}
	return strings.TrimRight(s, "/")
}
