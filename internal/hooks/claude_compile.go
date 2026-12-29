package hooks

import (
	"encoding/json"
	"math"
	"strings"
)

// ClaudeSettings is the native Claude Code settings JSON schema for projected
// PreToolUse hooks (passed via `claude --settings <file>`).
type ClaudeSettings struct {
	Hooks ClaudeHooksSection `json:"hooks"`
}

// ClaudeHooksSection maps lifecycle events to Claude hook matchers.
type ClaudeHooksSection struct {
	PreToolUse []ClaudeHookMatcher `json:"PreToolUse,omitempty"`
}

// ClaudeHookMatcher matches Claude tool names and lists commands to invoke.
type ClaudeHookMatcher struct {
	Matcher string              `json:"matcher"`
	Hooks   []ClaudeCommandHook `json:"hooks"`
}

// ClaudeCommandHook is one native Claude Code command hook entry.
type ClaudeCommandHook struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout,omitempty"` // seconds
}

// CompileClaudeSettings projects trusted PreToolUse command hooks from specs
// into Claude Code's native settings structure. Untrusted repo-local hooks are
// NEVER projected so they cannot execute via the wrapped Claude CLI.
func CompileClaudeSettings(specs []HookSpec) ClaudeSettings {
	var settings ClaudeSettings
	matcherIdx := map[string]int{}

	for _, h := range specs {
		if !h.Trusted {
			continue
		}
		if h.Event != EventPreToolUse {
			continue
		}
		if h.Type != HandlerCommand || strings.TrimSpace(h.Command) == "" {
			continue
		}
		cm := translateMatcherForClaude(h.Matcher)
		timeoutSec := int(math.Ceil(float64(NormalizeTimeoutMS(h.TimeoutMS)) / 1000.0))
		cmdHook := ClaudeCommandHook{
			Type:    "command",
			Command: h.Command,
			Timeout: timeoutSec,
		}
		if idx, ok := matcherIdx[cm]; ok {
			settings.Hooks.PreToolUse[idx].Hooks = append(settings.Hooks.PreToolUse[idx].Hooks, cmdHook)
		} else {
			matcherIdx[cm] = len(settings.Hooks.PreToolUse)
			settings.Hooks.PreToolUse = append(settings.Hooks.PreToolUse, ClaudeHookMatcher{
				Matcher: cm,
				Hooks:   []ClaudeCommandHook{cmdHook},
			})
		}
	}
	return settings
}

// CompileClaudeHooksJSON projects trusted PreToolUse hooks into Claude Code's
// native `--settings` JSON format.
func CompileClaudeHooksJSON(specs []HookSpec) ([]byte, error) {
	settings := CompileClaudeSettings(specs)
	return json.MarshalIndent(settings, "", "  ")
}

// CompileClaudeHooksJSON projects this Manager's trusted PreToolUse hooks into
// Claude Code's native `--settings` JSON format.
func (m *Manager) CompileClaudeHooksJSON() ([]byte, error) {
	if m == nil {
		return CompileClaudeHooksJSON(nil)
	}
	return CompileClaudeHooksJSON(m.Hooks())
}

// translateMatcherForClaude maps common UTA tool names and glob wildcards into
// Claude Code's native regex matcher format (e.g., "*" -> ".*",
// "bash|write_file" -> "Bash|Write").
func translateMatcherForClaude(pattern string) string {
	raw := strings.TrimSpace(pattern)
	if raw == "" || raw == "*" || raw == ".*" {
		return ".*"
	}
	if strings.ContainsAny(raw, "^$()[]{}+\\.") {
		return raw
	}
	parts := strings.Split(raw, "|")
	out := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		mapped := mapUTAToolToClaude(part)
		if strings.ContainsAny(mapped, "*?") {
			mapped = globSegmentToClaudeRegex(mapped)
		}
		if !seen[mapped] {
			seen[mapped] = true
			out = append(out, mapped)
		}
	}
	if len(out) == 0 {
		return ".*"
	}
	return strings.Join(out, "|")
}

func mapUTAToolToClaude(tool string) string {
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "bash", "run_command", "shell":
		return "Bash"
	case "write_file", "write":
		return "Write"
	case "edit_file", "edit":
		return "Edit"
	case "read_file", "read":
		return "Read"
	case "search_files", "grep":
		return "Grep"
	case "list_dir", "ls":
		return "LS"
	case "glob":
		return "Glob"
	case "tavily_extract", "webfetch":
		return "WebFetch"
	case "tavily_search", "websearch":
		return "WebSearch"
	default:
		return tool
	}
}

func globSegmentToClaudeRegex(seg string) string {
	var b strings.Builder
	for _, r := range seg {
		switch r {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
