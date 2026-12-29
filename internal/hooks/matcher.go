package hooks

import (
	"fmt"
	"regexp"
	"strings"
)

// Matcher matches tool names using either glob syntax (e.g., "*", "write_*",
// "mcp__*") or Go regular expressions (e.g., "bash|write_file", "^(Bash|Edit)$").
type Matcher struct {
	raw        string
	matchAll   bool
	re         *regexp.Regexp
	isRegexRaw bool
}

// CompileMatcher parses pattern into a reusable Matcher.
// Empty string, "*", and ".*" match any tool name.
func CompileMatcher(pattern string) (*Matcher, error) {
	raw := strings.TrimSpace(pattern)
	if raw == "" || raw == "*" || raw == ".*" {
		return &Matcher{raw: raw, matchAll: true}, nil
	}

	if looksLikeGlobMatcher(raw) {
		expr := globAlternationToRegexp(raw)
		re, err := regexp.Compile(expr)
		if err != nil {
			return nil, fmt.Errorf("compile glob matcher %q: %w", raw, err)
		}
		return &Matcher{raw: raw, re: re}, nil
	}

	// Anchor full-string match case-insensitively so "Edit|Write" matches
	// "Edit" and "Write" without accidentally matching "Credit".
	re, err := regexp.Compile("(?i)^(?:" + raw + ")$")
	if err != nil {
		return nil, fmt.Errorf("compile regex matcher %q: %w", raw, err)
	}
	return &Matcher{raw: raw, re: re, isRegexRaw: true}, nil
}

// Match reports whether toolName matches this matcher.
func (m *Matcher) Match(toolName string) bool {
	if m == nil || m.matchAll {
		return true
	}
	return m.re.MatchString(strings.TrimSpace(toolName))
}

// Pattern returns the original pattern string.
func (m *Matcher) Pattern() string {
	if m == nil {
		return ""
	}
	return m.raw
}

// MatchTool compiles pattern and evaluates it against toolName.
func MatchTool(pattern, toolName string) (bool, error) {
	m, err := CompileMatcher(pattern)
	if err != nil {
		return false, err
	}
	return m.Match(toolName), nil
}

// looksLikeGlobMatcher detects glob-style tool matchers such as "write_*",
// "mcp__*", "read_?", or "bash|write_*", while treating patterns with regex
// syntax ("^Bash$", "mcp__.*", "(Bash|Edit)", "[a-z]+", "foo\\d+") as regex.
func looksLikeGlobMatcher(s string) bool {
	if strings.ContainsAny(s, "^$()[]{}+\\.") {
		return false
	}
	return strings.ContainsAny(s, "*?")
}

func globAlternationToRegexp(s string) string {
	parts := strings.Split(s, "|")
	var b strings.Builder
	b.WriteString("(?i)^(?:")
	for i, part := range parts {
		if i > 0 {
			b.WriteByte('|')
		}
		part = strings.TrimSpace(part)
		for _, r := range part {
			switch r {
			case '*':
				b.WriteString(".*")
			case '?':
				b.WriteString(".")
			default:
				b.WriteString(regexp.QuoteMeta(string(r)))
			}
		}
	}
	b.WriteString(")$")
	return b.String()
}
