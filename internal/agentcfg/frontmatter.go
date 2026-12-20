package agentcfg

import (
	"strings"

	"gopkg.in/yaml.v3"
)

// Frontmatter holds parsed YAML frontmatter metadata and the remaining markdown body.
type Frontmatter struct {
	Name           string
	Description    string
	Trigger        string
	Globs          []string
	Body           string
	HasFrontmatter bool
}

// NormalizeSingleLine collapses internal newlines and runs of whitespace into single spaces.
func NormalizeSingleLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// ParseFrontmatter extracts YAML frontmatter from a markdown document.
// It normalizes line endings, strips a leading UTF-8 BOM, parses via gopkg.in/yaml.v3,
// and falls back to a lenient line-based parser for informal hand-authored frontmatter.
func ParseFrontmatter(content string) Frontmatter {
	normalized := strings.TrimPrefix(content, "\uFEFF")
	normalized = strings.ReplaceAll(normalized, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")

	block, body, ok := splitFrontmatter(normalized)
	if !ok {
		return Frontmatter{Body: normalized}
	}

	fm := Frontmatter{
		Body:           trimLeadingBlankLines(body),
		HasFrontmatter: true,
	}

	if strings.TrimSpace(block) == "" {
		return fm
	}

	if parsed, ok := parseYAMLFrontmatter(block); ok {
		fm.Name = parsed.Name
		fm.Description = parsed.Description
		fm.Trigger = parsed.Trigger
		fm.Globs = parsed.Globs
		return fm
	}

	parsed := parseLenientFrontmatter(block)
	fm.Name = parsed.Name
	fm.Description = parsed.Description
	fm.Trigger = parsed.Trigger
	fm.Globs = parsed.Globs
	return fm
}

// splitFrontmatter splits a normalized document with a leading "---" fence and a
// closing "---" or "..." fence into (yamlBlock, rawBody, true).
func splitFrontmatter(s string) (string, string, bool) {
	firstNL := strings.IndexByte(s, '\n')
	if firstNL < 0 {
		return "", "", false
	}
	if strings.TrimRight(s[:firstNL], " \t") != "---" {
		return "", "", false
	}

	rest := s[firstNL+1:]
	offset := 0
	for offset <= len(rest) {
		relNL := strings.IndexByte(rest[offset:], '\n')
		var line string
		var nextOffset int
		if relNL < 0 {
			line = rest[offset:]
			nextOffset = len(rest)
		} else {
			line = rest[offset : offset+relNL]
			nextOffset = offset + relNL + 1
		}

		trimmed := strings.TrimRight(line, " \t")
		if trimmed == "---" || trimmed == "..." {
			block := strings.TrimSuffix(rest[:offset], "\n")
			return block, rest[nextOffset:], true
		}

		if relNL < 0 {
			break
		}
		offset = nextOffset
	}

	return "", "", false
}

// trimLeadingBlankLines drops leading empty or whitespace-only lines while
// preserving indentation on the first content line and any trailing newline.
func trimLeadingBlankLines(s string) string {
	for s != "" {
		nl := strings.IndexByte(s, '\n')
		if nl < 0 {
			if strings.Trim(s, " \t") == "" {
				return ""
			}
			return s
		}
		if strings.Trim(s[:nl], " \t") != "" {
			return s
		}
		s = s[nl+1:]
	}
	return s
}

func parseYAMLFrontmatter(block string) (Frontmatter, bool) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(block), &doc); err != nil {
		return Frontmatter{}, false
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return Frontmatter{}, true
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return Frontmatter{}, false
	}

	var fm Frontmatter
	var globsSet bool
	var fallbackGlobs []string

	for i := 0; i+1 < len(root.Content); i += 2 {
		kNode := root.Content[i]
		vNode := root.Content[i+1]
		key := strings.ToLower(strings.TrimSpace(kNode.Value))

		switch key {
		case "name":
			fm.Name = NormalizeSingleLine(yamlScalarString(vNode))
		case "description":
			fm.Description = NormalizeSingleLine(yamlScalarString(vNode))
		case "trigger":
			fm.Trigger = strings.ToLower(strings.TrimSpace(yamlScalarString(vNode)))
		case "globs":
			globsSet = true
			fm.Globs = yamlGlobs(vNode)
		case "glob":
			fallbackGlobs = yamlGlobs(vNode)
		}
	}

	if !globsSet && len(fallbackGlobs) > 0 {
		fm.Globs = fallbackGlobs
	}
	return fm, true
}

func yamlScalarString(n *yaml.Node) string {
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag == "!!null" {
		return ""
	}
	return n.Value
}

func yamlGlobs(n *yaml.Node) []string {
	if n == nil || n.Tag == "!!null" {
		return nil
	}
	switch n.Kind {
	case yaml.ScalarNode:
		return splitCommaGlobs(n.Value)
	case yaml.SequenceNode:
		var out []string
		for _, item := range n.Content {
			s := strings.TrimSpace(yamlScalarString(item))
			if s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func splitCommaGlobs(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		p := strings.TrimSpace(part)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseLenientFrontmatter handles informal frontmatter that fails strict YAML
// parsing (for example, unquoted colons inside values), supporting multiline
// indented continuations, block scalars, and list items.
func parseLenientFrontmatter(block string) Frontmatter {
	lines := strings.Split(block, "\n")

	var fm Frontmatter
	var globsSet bool
	var fallbackGlobs []string

	i := 0
	for i < len(lines) {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			i++
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			i++
			continue
		}

		key, rawVal, ok := splitTopLevelKeyValue(line)
		if !ok {
			i++
			continue
		}
		i++

		var scalarVal string
		var listVal []string

		if blockStyle, isBlock := parseBlockScalarHeader(rawVal); isBlock {
			var blockLines []string
			for i < len(lines) {
				next := lines[i]
				if strings.TrimSpace(next) == "" {
					blockLines = append(blockLines, "")
					i++
					continue
				}
				if next[0] != ' ' && next[0] != '\t' {
					break
				}
				blockLines = append(blockLines, next)
				i++
			}
			scalarVal = assembleBlockScalar(blockLines, blockStyle)
		} else if rawVal == "" {
			// Empty value may be followed by indented sequence items or continuation lines.
			var contLines []string
			for i < len(lines) {
				next := lines[i]
				nextTrim := strings.TrimSpace(next)
				if nextTrim == "" {
					i++
					continue
				}
				if next[0] != ' ' && next[0] != '\t' {
					break
				}
				if strings.HasPrefix(nextTrim, "- ") || nextTrim == "-" {
					item := strings.TrimSpace(strings.TrimPrefix(nextTrim, "-"))
					item = unquoteScalar(item)
					if item != "" {
						listVal = append(listVal, item)
					}
				} else {
					contLines = append(contLines, nextTrim)
				}
				i++
			}
			if len(listVal) == 0 && len(contLines) > 0 {
				scalarVal = strings.Join(contLines, "\n")
			}
		} else {
			parts := []string{unquoteScalar(rawVal)}
			for i < len(lines) {
				next := lines[i]
				nextTrim := strings.TrimSpace(next)
				if nextTrim == "" {
					break
				}
				if next[0] != ' ' && next[0] != '\t' {
					break
				}
				parts = append(parts, nextTrim)
				i++
			}
			scalarVal = strings.Join(parts, " ")
		}

		switch strings.ToLower(key) {
		case "name":
			fm.Name = NormalizeSingleLine(scalarVal)
		case "description":
			fm.Description = NormalizeSingleLine(scalarVal)
		case "trigger":
			fm.Trigger = strings.ToLower(strings.TrimSpace(scalarVal))
		case "globs":
			globsSet = true
			if len(listVal) > 0 {
				fm.Globs = listVal
			} else {
				fm.Globs = parseLenientGlobs(scalarVal)
			}
		case "glob":
			if len(listVal) > 0 {
				fallbackGlobs = listVal
			} else {
				fallbackGlobs = parseLenientGlobs(scalarVal)
			}
		}
	}

	if !globsSet && len(fallbackGlobs) > 0 {
		fm.Globs = fallbackGlobs
	}
	return fm
}

func splitTopLevelKeyValue(line string) (key, val string, ok bool) {
	colon := strings.IndexByte(line, ':')
	if colon <= 0 {
		return "", "", false
	}
	key = strings.TrimSpace(line[:colon])
	if key == "" {
		return "", "", false
	}
	for _, r := range key {
		valid := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-'
		if !valid {
			return "", "", false
		}
	}
	rest := line[colon+1:]
	if rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return "", "", false
	}
	return key, strings.TrimSpace(rest), true
}

func parseBlockScalarHeader(raw string) (byte, bool) {
	if raw == "" || (raw[0] != '|' && raw[0] != '>') {
		return 0, false
	}
	style := raw[0]
	rest := raw[1:]
	if idx := strings.IndexByte(rest, '#'); idx >= 0 {
		rest = strings.TrimSpace(rest[:idx])
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c != '-' && c != '+' && (c < '1' || c > '9') {
			return 0, false
		}
	}
	return style, true
}

func assembleBlockScalar(lines []string, style byte) string {
	// Trim trailing blank lines.
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return ""
	}

	minIndent := -1
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		indent := 0
		for indent < len(l) && (l[indent] == ' ' || l[indent] == '\t') {
			indent++
		}
		if minIndent < 0 || indent < minIndent {
			minIndent = indent
		}
	}
	if minIndent < 0 {
		minIndent = 0
	}

	dedented := make([]string, len(lines))
	for i, l := range lines {
		if len(l) >= minIndent {
			dedented[i] = l[minIndent:]
		} else {
			dedented[i] = ""
		}
	}

	if style == '>' {
		var b strings.Builder
		for i, l := range dedented {
			if i > 0 {
				if l == "" || dedented[i-1] == "" {
					b.WriteByte('\n')
				} else {
					b.WriteByte(' ')
				}
			}
			b.WriteString(l)
		}
		return b.String()
	}
	return strings.Join(dedented, "\n")
}

func unquoteScalar(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func parseLenientGlobs(raw string) []string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		p := unquoteScalar(part)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
