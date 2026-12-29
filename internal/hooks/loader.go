package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/sandbox"
)

// ValidationIssue describes one schema or syntax issue in a hooks config file.
type ValidationIssue struct {
	Severity string `json:"severity"` // "error" | "warning"
	Field    string `json:"field,omitempty"`
	Message  string `json:"message"`
}

// ValidationResult is the outcome of validating a single hooks config file.
type ValidationResult struct {
	Path      string            `json:"path"`
	Exists    bool              `json:"exists"`
	Valid     bool              `json:"valid"`
	HookCount int               `json:"hook_count"`
	Issues    []ValidationIssue `json:"issues,omitempty"`
}

// ErrorCount returns the number of error-severity validation issues.
func (v ValidationResult) ErrorCount() int {
	n := 0
	for _, iss := range v.Issues {
		if iss.Severity == "error" {
			n++
		}
	}
	return n
}

// rawHookEntry models either a matcher group ({"matcher": ..., "hooks": [...]})
// or a flat hook definition ({"matcher": ..., "type": "command", "command": ...}).
type rawHookEntry struct {
	ID         string            `json:"id,omitempty"`
	Name       string            `json:"name,omitempty"`
	Matcher    string            `json:"matcher,omitempty"`
	Type       string            `json:"type,omitempty"`
	Command    string            `json:"command,omitempty"`
	URL        string            `json:"url,omitempty"`
	Headers    map[string]string `json:"headers,omitempty"`
	TimeoutMS  *int              `json:"timeout_ms,omitempty"`
	TimeoutSec *float64          `json:"timeout,omitempty"`
	Mode       string            `json:"mode,omitempty"`
	FailClosed bool              `json:"fail_closed,omitempty"`
	Hooks      []rawHookEntry    `json:"hooks,omitempty"`
}

// UserHooksFile returns the user-level hooks config path (~/.uta/hooks.json or
// $UTA_HOME/hooks.json).
func UserHooksFile(utaHome string) string {
	home := resolveUTAHome(utaHome)
	if home == "" {
		return ""
	}
	return filepath.Join(home, "hooks.json")
}

// RepoHookCandidates returns the ordered repo-local hook config paths and their
// ecosystem labels for repoDir.
func RepoHookCandidates(repoDir string) []struct {
	Path           string
	Ecosystem      string
	ClaudeSettings bool
} {
	if strings.TrimSpace(repoDir) == "" {
		return nil
	}
	return []struct {
		Path           string
		Ecosystem      string
		ClaudeSettings bool
	}{
		{Path: filepath.Join(repoDir, ".uta", "hooks.json"), Ecosystem: "uta"},
		{Path: filepath.Join(repoDir, ".agents", "hooks.json"), Ecosystem: "agy"},
		{Path: filepath.Join(repoDir, ".claude", "settings.json"), Ecosystem: "claude", ClaudeSettings: true},
	}
}

func resolveUTAHome(utaHome string) string {
	if h := strings.TrimSpace(utaHome); h != "" {
		return h
	}
	if h := strings.TrimSpace(os.Getenv("UTA_HOME")); h != "" {
		return h
	}
	if u, err := paths.UserHome(); err == nil && strings.TrimSpace(u) != "" {
		return filepath.Join(u, ".uta")
	}
	return ""
}

// loadResult holds parsed hooks and top-level config directives from one file.
type loadResult struct {
	Hooks            []HookSpec
	AllowedHTTPHosts []string
	Issues           []ValidationIssue
}

// parseHooksJSON decodes and normalizes a hooks configuration JSON document.
// When claudeSettings is true, only the top-level "hooks" section is inspected
// (unrelated Claude settings keys are ignored, and non-UTA Claude event names
// emit warnings rather than errors).
func parseHooksJSON(data []byte, source string, scope Scope, ecosystem string, trusted bool, claudeSettings bool, extraAllowedHosts []string) (loadResult, error) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return loadResult{}, nil
	}

	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil {
		return loadResult{}, fmt.Errorf("parse %s: invalid JSON: %w", source, err)
	}

	var res loadResult

	if hostsRaw, ok := root["allow_http_hosts"]; ok {
		var hosts []string
		if err := json.Unmarshal(hostsRaw, &hosts); err != nil {
			res.Issues = append(res.Issues, ValidationIssue{
				Severity: "error",
				Field:    "allow_http_hosts",
				Message:  fmt.Sprintf("must be a string array: %v", err),
			})
		} else {
			for _, h := range hosts {
				h = strings.TrimSpace(h)
				if h != "" {
					res.AllowedHTTPHosts = append(res.AllowedHTTPHosts, h)
				}
			}
		}
	}

	effectiveAllowedHosts := append([]string(nil), extraAllowedHosts...)
	if trusted {
		effectiveAllowedHosts = append(effectiveAllowedHosts, res.AllowedHTTPHosts...)
	}

	var eventMap map[string]json.RawMessage
	if hooksSection, hasHooks := root["hooks"]; hasHooks {
		if string(bytesTrimSpace(hooksSection)) == "null" {
			return res, nil
		}
		if err := json.Unmarshal(hooksSection, &eventMap); err != nil {
			return res, fmt.Errorf("parse %s: \"hooks\" must be a JSON object mapping event names to arrays: %w", source, err)
		}
	} else if claudeSettings {
		// .claude/settings.json without a "hooks" section is completely normal.
		return res, nil
	} else {
		// Direct event-map format at top level: {"PreToolUse": [...], ...}
		eventMap = make(map[string]json.RawMessage, len(root))
		for k, v := range root {
			switch k {
			case "version", "$schema", "allow_http_hosts", "description":
				continue
			default:
				eventMap[k] = v
			}
		}
	}

	// Deterministic traversal order over event keys.
	keys := make([]string, 0, len(eventMap))
	for k := range eventMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, rawEvent := range keys {
		ev, ok := ParseEvent(rawEvent)
		if !ok {
			sev := "error"
			if claudeSettings {
				sev = "warning"
			}
			res.Issues = append(res.Issues, ValidationIssue{
				Severity: sev,
				Field:    "hooks." + rawEvent,
				Message:  fmt.Sprintf("unsupported lifecycle event %q (supported: %s)", rawEvent, joinEvents(AllEvents())),
			})
			continue
		}

		var entries []rawHookEntry
		if err := json.Unmarshal(eventMap[rawEvent], &entries); err != nil {
			res.Issues = append(res.Issues, ValidationIssue{
				Severity: "error",
				Field:    "hooks." + rawEvent,
				Message:  fmt.Sprintf("event value must be an array of hook entries: %v", err),
			})
			continue
		}

		for idx, entry := range entries {
			fieldPrefix := fmt.Sprintf("hooks.%s[%d]", ev, idx)
			if len(entry.Hooks) > 0 {
				// Matcher group format: {"matcher": "...", "hooks": [...]}
				for hIdx, child := range entry.Hooks {
					childField := fmt.Sprintf("%s.hooks[%d]", fieldPrefix, hIdx)
					merged := mergeGroupEntry(entry, child)
					spec, issues := normalizeHookEntry(merged, ev, childField, source, scope, ecosystem, trusted, idx, hIdx, effectiveAllowedHosts)
					res.Issues = append(res.Issues, issues...)
					if spec != nil {
						res.Hooks = append(res.Hooks, *spec)
					}
				}
				continue
			}

			// Flat entry format: {"matcher": "...", "type": "command", "command": "..."}
			spec, issues := normalizeHookEntry(entry, ev, fieldPrefix, source, scope, ecosystem, trusted, idx, 0, effectiveAllowedHosts)
			res.Issues = append(res.Issues, issues...)
			if spec != nil {
				res.Hooks = append(res.Hooks, *spec)
			}
		}
	}

	return res, nil
}

func mergeGroupEntry(parent, child rawHookEntry) rawHookEntry {
	out := child
	if out.Matcher == "" {
		out.Matcher = parent.Matcher
	}
	if out.Mode == "" {
		out.Mode = parent.Mode
	}
	if out.TimeoutMS == nil && out.TimeoutSec == nil {
		out.TimeoutMS = parent.TimeoutMS
		out.TimeoutSec = parent.TimeoutSec
	}
	if !out.FailClosed {
		out.FailClosed = parent.FailClosed
	}
	return out
}

func normalizeHookEntry(entry rawHookEntry, ev Event, field, source string, scope Scope, ecosystem string, trusted bool, groupIdx, childIdx int, allowedHosts []string) (*HookSpec, []ValidationIssue) {
	var issues []ValidationIssue

	// Infer handler type when omitted if command or url is unambiguously set.
	htype := HandlerType(strings.ToLower(strings.TrimSpace(entry.Type)))
	if htype == "" {
		switch {
		case strings.TrimSpace(entry.Command) != "":
			htype = HandlerCommand
		case strings.TrimSpace(entry.URL) != "":
			htype = HandlerHTTP
		}
	}
	if htype != HandlerCommand && htype != HandlerHTTP {
		issues = append(issues, ValidationIssue{
			Severity: "error",
			Field:    field + ".type",
			Message:  fmt.Sprintf("unsupported hook handler type %q (must be \"command\" or \"http\")", entry.Type),
		})
		return nil, issues
	}

	if htype == HandlerCommand && strings.TrimSpace(entry.Command) == "" {
		issues = append(issues, ValidationIssue{
			Severity: "error",
			Field:    field + ".command",
			Message:  "command hook requires a non-empty \"command\" field",
		})
		return nil, issues
	}
	if htype == HandlerHTTP {
		u := strings.TrimSpace(entry.URL)
		if u == "" {
			issues = append(issues, ValidationIssue{
				Severity: "error",
				Field:    field + ".url",
				Message:  "http hook requires a non-empty \"url\" field",
			})
			return nil, issues
		}
		if err := ValidateHookURL(u, allowedHosts); err != nil {
			issues = append(issues, ValidationIssue{
				Severity: "error",
				Field:    field + ".url",
				Message:  err.Error(),
			})
			return nil, issues
		}
	}

	cm, err := CompileMatcher(entry.Matcher)
	if err != nil {
		issues = append(issues, ValidationIssue{
			Severity: "error",
			Field:    field + ".matcher",
			Message:  err.Error(),
		})
		return nil, issues
	}

	mode := Mode(strings.ToLower(strings.TrimSpace(entry.Mode)))
	switch mode {
	case "", ModeBlocking:
		mode = ModeBlocking
	case ModeParallel:
		mode = ModeParallel
	default:
		issues = append(issues, ValidationIssue{
			Severity: "error",
			Field:    field + ".mode",
			Message:  fmt.Sprintf("invalid hook mode %q (must be \"blocking\" or \"parallel\")", entry.Mode),
		})
		return nil, issues
	}

	rawTimeoutMS := 0
	if entry.TimeoutMS != nil {
		rawTimeoutMS = *entry.TimeoutMS
		if rawTimeoutMS < 0 {
			issues = append(issues, ValidationIssue{
				Severity: "error",
				Field:    field + ".timeout_ms",
				Message:  fmt.Sprintf("timeout_ms must be >= 0 (got %d)", rawTimeoutMS),
			})
			return nil, issues
		}
		if rawTimeoutMS > MaxTimeoutMS {
			issues = append(issues, ValidationIssue{
				Severity: "warning",
				Field:    field + ".timeout_ms",
				Message:  fmt.Sprintf("timeout_ms %d exceeds maximum %dms and will be clamped to %dms at runtime", rawTimeoutMS, MaxTimeoutMS, MaxTimeoutMS),
			})
		}
	} else if entry.TimeoutSec != nil {
		if *entry.TimeoutSec < 0 {
			issues = append(issues, ValidationIssue{
				Severity: "error",
				Field:    field + ".timeout",
				Message:  fmt.Sprintf("timeout must be >= 0 (got %v)", *entry.TimeoutSec),
			})
			return nil, issues
		}
		rawTimeoutMS = int(*entry.TimeoutSec * 1000)
		if rawTimeoutMS > MaxTimeoutMS {
			issues = append(issues, ValidationIssue{
				Severity: "warning",
				Field:    field + ".timeout",
				Message:  fmt.Sprintf("timeout %vs exceeds maximum %dms and will be clamped at runtime", *entry.TimeoutSec, MaxTimeoutMS),
			})
		}
	}
	timeoutMS := NormalizeTimeoutMS(rawTimeoutMS)

	name := strings.TrimSpace(entry.Name)
	if name == "" {
		name = strings.TrimSpace(entry.ID)
	}
	if name == "" {
		name = fmt.Sprintf("%s:%s#%d.%d", ecosystem, ev, groupIdx+1, childIdx+1)
	}

	var headers map[string]string
	if len(entry.Headers) > 0 {
		headers = make(map[string]string, len(entry.Headers))
		for k, v := range entry.Headers {
			headers[k] = v
		}
	}

	spec := &HookSpec{
		ID:              strings.TrimSpace(entry.ID),
		Name:            name,
		Event:           ev,
		Matcher:         strings.TrimSpace(entry.Matcher),
		Type:            htype,
		Command:         strings.TrimSpace(entry.Command),
		URL:             strings.TrimSpace(entry.URL),
		Headers:         headers,
		TimeoutMS:       timeoutMS,
		Mode:            mode,
		FailClosed:      entry.FailClosed,
		Scope:           scope,
		Ecosystem:       ecosystem,
		Source:          source,
		Trusted:         trusted,
		compiledMatcher: cm,
	}
	return spec, issues
}

// ValidateFile validates a hooks configuration file (.uta/hooks.json,
// .agents/hooks.json, ~/.uta/hooks.json, or .claude/settings.json).
func ValidateFile(path string) ValidationResult {
	res := ValidationResult{Path: path}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			res.Exists = false
			res.Valid = true
			return res
		}
		res.Exists = true
		res.Valid = false
		res.Issues = append(res.Issues, ValidationIssue{
			Severity: "error",
			Message:  fmt.Sprintf("cannot read file: %v", err),
		})
		return res
	}
	res.Exists = true
	claudeSettings := strings.EqualFold(filepath.Base(path), "settings.json") &&
		strings.EqualFold(filepath.Base(filepath.Dir(path)), ".claude")
	return ValidateBytes(data, path, claudeSettings)
}

// ValidateBytes validates raw JSON hook configuration bytes.
func ValidateBytes(data []byte, source string, claudeSettings bool) ValidationResult {
	res := ValidationResult{Path: source, Exists: true}
	parsed, err := parseHooksJSON(data, source, ScopeRepo, "uta", true, claudeSettings, nil)
	if err != nil {
		res.Valid = false
		res.Issues = append(res.Issues, ValidationIssue{
			Severity: "error",
			Message:  err.Error(),
		})
		return res
	}
	res.HookCount = len(parsed.Hooks)
	res.Issues = parsed.Issues
	res.Valid = res.ErrorCount() == 0
	return res
}

func sameRealPath(a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	if absA, err := filepath.Abs(a); err == nil {
		a = absA
	}
	if absB, err := filepath.Abs(b); err == nil {
		b = absB
	}
	if realA, err := filepath.EvalSymlinks(a); err == nil {
		a = realA
	}
	if realB, err := filepath.EvalSymlinks(b); err == nil {
		b = realB
	}
	return a == b
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

func joinEvents(events []Event) string {
	parts := make([]string, len(events))
	for i, e := range events {
		parts[i] = string(e)
	}
	return strings.Join(parts, ", ")
}

// IsRepoTrusted delegates strictly to sandbox.IsRepoTrusted(repoDir, utaHome).
func IsRepoTrusted(repoDir, utaHome string) bool {
	return sandbox.IsRepoTrusted(repoDir, utaHome)
}
