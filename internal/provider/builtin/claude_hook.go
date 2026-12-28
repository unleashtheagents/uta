package builtin

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/policy"
	"github.com/unleashtheagents/uta/internal/provider"
)

// claudeHookBundle describes a materialized temporary Claude Code --settings
// bundle enforcing uta's pre-execution PreToolUse deny rules.
type claudeHookBundle struct {
	Dir          string
	HookPath     string
	RulesPath    string
	SettingsPath string
	DenyRules    []string
}

// Cleanup removes the temporary hook directory and all generated files.
func (b *claudeHookBundle) Cleanup() {
	if b == nil || b.Dir == "" {
		return
	}
	_ = os.RemoveAll(b.Dir)
}

type claudeSettingsJSON struct {
	Hooks claudeSettingsHooks `json:"hooks"`
}

type claudeSettingsHooks struct {
	PreToolUse []claudeHookMatcher `json:"PreToolUse"`
}

type claudeHookMatcher struct {
	Matcher string              `json:"matcher"`
	Hooks   []claudeCommandHook `json:"hooks"`
}

type claudeCommandHook struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

// prepareClaudePreToolHook inspects active .uta/permissions.yaml +
// ~/.uta/permissions.yaml deny rules (and opts.DeniedTools / UTA_CLAUDE_PRETOOL_HOOK=1).
// When active deny rules exist or UTA_CLAUDE_PRETOOL_HOOK=1 is set, it writes a
// 0700 POSIX shell PreToolUse hook script and a 0600 Claude settings JSON file
// in a private temporary directory, returning the bundle (or nil when inactive).
func prepareClaudePreToolHook(opts provider.RunOptions) (*claudeHookBundle, error) {
	// Only the operator's own process environment may disable the PreToolUse
	// hook; ignore UTA_CLAUDE_PRETOOL_HOOK=0/false/off from untrusted opts.Env.
	procToggle := strings.TrimSpace(os.Getenv("UTA_CLAUDE_PRETOOL_HOOK"))
	if procToggle == "0" || strings.EqualFold(procToggle, "false") || strings.EqualFold(procToggle, "off") {
		return nil, nil
	}
	hookToggle := strings.TrimSpace(lookupClaudeEnv(opts.Env, "UTA_CLAUDE_PRETOOL_HOOK"))
	forceEnable := procToggle == "1" || strings.EqualFold(procToggle, "true") || strings.EqualFold(procToggle, "on") ||
		hookToggle == "1" || strings.EqualFold(hookToggle, "true") || strings.EqualFold(hookToggle, "on")

	denyRules := collectClaudePolicyDenyRules(opts)
	if len(denyRules) == 0 && !forceEnable {
		return nil, nil
	}

	compiled := compileClaudeDenyRules(denyRules)
	if len(compiled) == 0 && !forceEnable {
		return nil, nil
	}

	tmpDir, err := os.MkdirTemp("", "uta-claude-hook-*")
	if err != nil {
		return nil, fmt.Errorf("create claude hook temp dir: %w", err)
	}
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("chmod claude hook temp dir: %w", err)
	}

	rulesPath := filepath.Join(tmpDir, "rules.tsv")
	rulesContent := renderClaudeRulesTSV(compiled)
	if err := os.WriteFile(rulesPath, []byte(rulesContent), 0o600); err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("write claude hook rules: %w", err)
	}
	_ = os.Chmod(rulesPath, 0o600)

	workdir := effectiveClaudePolicyWorkdir(opts)
	hookPath := filepath.Join(tmpDir, "pre_tool_use.sh")
	script := renderClaudePreToolScript(rulesPath, workdir)
	if err := os.WriteFile(hookPath, []byte(script), 0o700); err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("write claude hook script: %w", err)
	}
	if err := os.Chmod(hookPath, 0o700); err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("chmod claude hook script: %w", err)
	}

	cmdStr := hookPath
	if strings.ContainsAny(hookPath, " \t'\"\\") {
		cmdStr = shellSingleQuote(hookPath)
	}
	settings := claudeSettingsJSON{
		Hooks: claudeSettingsHooks{
			PreToolUse: []claudeHookMatcher{
				{
					Matcher: ".*",
					Hooks: []claudeCommandHook{
						{
							Type:    "command",
							Command: cmdStr,
						},
					},
				},
			},
		},
	}
	settingsBytes, err := json.Marshal(settings)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("marshal claude hook settings: %w", err)
	}

	settingsPath := filepath.Join(tmpDir, "settings.json")
	if err := os.WriteFile(settingsPath, settingsBytes, 0o600); err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("write claude hook settings: %w", err)
	}
	if err := os.Chmod(settingsPath, 0o600); err != nil {
		_ = os.RemoveAll(tmpDir)
		return nil, fmt.Errorf("chmod claude hook settings: %w", err)
	}

	return &claudeHookBundle{
		Dir:          tmpDir,
		HookPath:     hookPath,
		RulesPath:    rulesPath,
		SettingsPath: settingsPath,
		DenyRules:    denyRules,
	}, nil
}

func lookupClaudeEnv(env []string, key string) string {
	prefix := key + "="
	// Later entries override earlier ones.
	found := ""
	hasFound := false
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			found = kv[len(prefix):]
			hasFound = true
		}
	}
	if hasFound {
		return found
	}
	return os.Getenv(key)
}

func resolveClaudeUTAHome(env []string) string {
	if h := strings.TrimSpace(lookupClaudeEnv(env, "UTA_HOME")); h != "" {
		return h
	}
	if u := strings.TrimSpace(lookupClaudeEnv(env, "HOME")); u != "" {
		return filepath.Join(u, ".uta")
	}
	h, err := paths.Home()
	if err != nil {
		return ""
	}
	return h
}

func effectiveClaudePolicyWorkdir(opts provider.RunOptions) string {
	if strings.TrimSpace(opts.Workdir) != "" {
		return opts.Workdir
	}
	if mw := strings.TrimSpace(lookupClaudeEnv(opts.Env, "UTA_MAIN_WORKDIR")); mw != "" {
		return mw
	}
	return ""
}

func collectClaudePolicyDenyRules(opts provider.RunOptions) []string {
	home := resolveClaudeUTAHome(opts.Env)
	mainWorkdir := strings.TrimSpace(lookupClaudeEnv(opts.Env, "UTA_MAIN_WORKDIR"))
	workdir := strings.TrimSpace(opts.Workdir)

	seen := map[string]bool{}
	var out []string
	add := func(list []string) {
		for _, r := range list {
			r = strings.TrimSpace(r)
			if r != "" && !seen[r] {
				seen[r] = true
				out = append(out, r)
			}
		}
	}

	// Merge global ~/.uta/permissions.yaml + main workdir (for isolated worktrees
	// where .uta/ is excluded from checkout) + active workdir.
	if pol, err := policy.LoadMerged(home, mainWorkdir); err == nil && pol != nil {
		add(pol.Deny)
	}
	if workdir != "" && workdir != mainWorkdir {
		if f, err := policy.Load(policy.ProjectFile(workdir)); err == nil {
			add(f.Deny)
		}
	} else if mainWorkdir == "" && home == "" && workdir != "" {
		if f, err := policy.Load(policy.ProjectFile(workdir)); err == nil {
			add(f.Deny)
		}
	}
	add(opts.DeniedTools)
	return out
}

type compiledClaudeDenyRule struct {
	raw           string
	canonicalTool string
	hasArgGlob    bool
	argGlob       string
}

func parseClaudeDenyPattern(s string) (toolName, argGlob string, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", false
	}
	openIdx := strings.IndexByte(s, '(')
	if openIdx < 0 {
		if strings.ContainsRune(s, ')') {
			return "", "", false
		}
		return s, "", true
	}
	if openIdx == 0 || !strings.HasSuffix(s, ")") || strings.ContainsRune(s[:openIdx], ')') {
		return "", "", false
	}
	depth := 0
	for idx := openIdx; idx < len(s); idx++ {
		switch s[idx] {
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return "", "", false
			}
			if depth == 0 && idx != len(s)-1 {
				return "", "", false
			}
		}
	}
	if depth != 0 {
		return "", "", false
	}
	toolName = strings.TrimSpace(s[:openIdx])
	if toolName == "" {
		return "", "", false
	}
	argGlob = strings.TrimSpace(s[openIdx+1 : len(s)-1])
	return toolName, argGlob, true
}

func compileClaudeDenyRules(patterns []string) []compiledClaudeDenyRule {
	var out []compiledClaudeDenyRule
	for _, s := range patterns {
		raw := strings.TrimSpace(s)
		toolName, argGlob, ok := parseClaudeDenyPattern(raw)
		if !ok {
			continue
		}
		out = append(out, compiledClaudeDenyRule{
			raw:           raw,
			canonicalTool: canonicalClaudeHookTool(toolName),
			hasArgGlob:    argGlob != "",
			argGlob:       argGlob,
		})
	}
	return out
}

func canonicalClaudeHookTool(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "bash", "run_command", "shell":
		return "exec.cmd"
	case "read", "read_file":
		return "fs.read"
	case "edit", "edit_file", "multiedit":
		return "fs.edit"
	case "write", "write_file", "notebookedit":
		return "fs.write"
	case "grep", "search_files":
		return "fs.search"
	case "glob":
		return "fs.glob"
	case "ls", "list_dir":
		return "fs.list"
	case "webfetch", "tavily_extract":
		return "net.fetch"
	case "websearch", "tavily_search":
		return "net.search"
	default:
		return strings.ToLower(strings.TrimSpace(name))
	}
}

func escapeTSVField(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			b.WriteString(`\\`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func renderClaudeRulesTSV(rules []compiledClaudeDenyRule) string {
	var b strings.Builder
	for _, r := range rules {
		hasArg := "0"
		if r.hasArgGlob {
			hasArg = "1"
		}
		b.WriteString(escapeTSVField(r.canonicalTool))
		b.WriteByte('\t')
		b.WriteString(hasArg)
		b.WriteByte('\t')
		b.WriteString(escapeTSVField(r.argGlob))
		b.WriteByte('\t')
		b.WriteString(escapeTSVField(r.raw))
		b.WriteByte('\n')
	}
	return b.String()
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func renderClaudePreToolScript(rulesPath, defaultWorkdir string) string {
	return fmt.Sprintf(`#!/bin/sh
# Generated by uta — pre-execution Claude Code PreToolUse policy guard.
# Exit 0 allows the tool call; exit 2 blocks execution and feeds stderr back to Claude.
RULES_FILE=%s
DEFAULT_WORKDIR=%s

if [ -n "$RULES_FILE" ] && [ ! -r "$RULES_FILE" ]; then
  printf 'blocked by uta PreToolUse policy: unreadable rules file %%s\n' "$RULES_FILE" >&2
  exit 2
fi

out="$(awk -v RULES_FILE="$RULES_FILE" -v DEFAULT_WORKDIR="$DEFAULT_WORKDIR" '
function unescape_tsv(s,    out, i, n, ch, nx) {
  out = ""
  n = length(s)
  i = 1
  while (i <= n) {
    ch = substr(s, i, 1)
    if (ch == "\\" && i < n) {
      nx = substr(s, i + 1, 1)
      if (nx == "t") out = out "\t"
      else if (nx == "n") out = out "\n"
      else if (nx == "r") out = out "\r"
      else out = out nx
      i += 2
    } else {
      out = out ch
      i++
    }
  }
  return out
}

function hex_digit(c,    idx) {
  idx = index("0123456789abcdef", tolower(c))
  return (idx > 0) ? (idx - 1) : -1
}

function canon_tool(t) {
  t = tolower(t)
  if (t == "bash" || t == "run_command" || t == "shell") return "exec.cmd"
  if (t == "read" || t == "read_file") return "fs.read"
  if (t == "edit" || t == "edit_file" || t == "multiedit") return "fs.edit"
  if (t == "write" || t == "write_file" || t == "notebookedit") return "fs.write"
  if (t == "grep" || t == "search_files") return "fs.search"
  if (t == "glob") return "fs.glob"
  if (t == "ls" || t == "list_dir") return "fs.list"
  if (t == "webfetch" || t == "tavily_extract") return "net.fetch"
  if (t == "websearch" || t == "tavily_search") return "net.search"
  return t
}

function glob_match(pat, s,    pi, si, plen, slen, star_p, star_s, pc) {
  pi = 1
  si = 1
  plen = length(pat)
  slen = length(s)
  star_p = 0
  star_s = 0
  while (si <= slen) {
    pc = (pi <= plen) ? substr(pat, pi, 1) : ""
    if (pi <= plen && (pc == "?" || pc == substr(s, si, 1))) {
      pi++
      si++
    } else if (pi <= plen && pc == "*") {
      star_p = pi
      star_s = si
      pi++
    } else if (star_p > 0) {
      pi = star_p + 1
      star_s++
      si = star_s
    } else {
      return 0
    }
  }
  while (pi <= plen && substr(pat, pi, 1) == "*") {
    pi++
  }
  return pi > plen
}

function basename_of(p,    i, last) {
  last = 0
  for (i = 1; i <= length(p); i++) {
    if (substr(p, i, 1) == "/") last = i
  }
  if (last == 0) return p
  return substr(p, last + 1)
}

function clean_path(p,    is_abs, n, segs, i, seg, stack, sp, out) {
  is_abs = (substr(p, 1, 1) == "/")
  n = split(p, segs, "/")
  sp = 0
  for (i = 1; i <= n; i++) {
    seg = segs[i]
    if (seg == "" || seg == ".") {
      continue
    }
    if (seg == "..") {
      if (sp > 0 && stack[sp] != "..") {
        sp--
      } else if (!is_abs) {
        stack[++sp] = ".."
      }
      continue
    }
    stack[++sp] = seg
  }
  out = ""
  for (i = 1; i <= sp; i++) {
    out = (i == 1) ? stack[i] : (out "/" stack[i])
  }
  if (is_abs) {
    return "/" out
  }
  if (out == "") return "."
  return out
}

function matches_arg(pat, v, is_path, wdir,    has_slash, clean, cwdir, prefix, rel, base) {
  if (glob_match(pat, v)) return 1
  if (is_path) {
    clean = clean_path(v)
    if (clean != v && glob_match(pat, clean)) return 1
    if (wdir != "") {
      cwdir = clean_path(wdir)
      prefix = (cwdir == "/") ? "/" : (cwdir "/")
      if (substr(clean, 1, length(prefix)) == prefix) {
        rel = substr(clean, length(prefix) + 1)
        if (glob_match(pat, rel)) return 1
      }
    }
    has_slash = (index(pat, "/") > 0)
    if (!has_slash) {
      base = basename_of(clean)
      if (base != "" && glob_match(pat, base)) return 1
    }
  }
  return 0
}

BEGIN {
  begin_err = 0
  n_rules = 0
  if (RULES_FILE != "") {
    rstat = 0
    while ((rstat = (getline line < RULES_FILE)) > 0) {
      if (line == "") continue
      nf = split(line, parts, "\t")
      if (nf >= 4) {
        n_rules++
        rule_tool[n_rules] = unescape_tsv(parts[1])
        rule_has_arg[n_rules] = parts[2]
        rule_glob[n_rules] = unescape_tsv(parts[3])
        rule_raw[n_rules] = unescape_tsv(parts[4])
      }
    }
    close(RULES_FILE)
    if (rstat < 0) {
      printf("cannot read rules file: %%s", RULES_FILE)
      begin_err = 3
      exit 3
    }
  }
  buf = ""
}

{
  buf = (NR == 1) ? $0 : (buf "\n" $0)
}

END {
  if (begin_err != 0) exit begin_err
  if (buf == "") {
    if (n_rules == 0) exit 0
    printf("empty PreToolUse JSON payload")
    exit 3
  }

  n = length(buf)
  pos = 1
  depth = 0
  saw_root_obj = 0
  closed_root = 0
  in_tool_input = 0
  tool_name = ""
  payload_cwd = ""
  n_pri = 0
  n_all = 0

  while (pos <= n) {
    ch = substr(buf, pos, 1)
    if (ch == " " || ch == "\t" || ch == "\n" || ch == "\r") {
      pos++
      continue
    }
    if (ch == "{") {
      if (depth == 0) {
        if (closed_root) {
          printf("unexpected trailing JSON object at offset %%d", pos)
          exit 3
        }
        saw_root_obj = 1
      }
      depth++
      is_obj[depth] = 1
      cur_key[depth] = ""
      pos++
      continue
    }
    if (ch == "}") {
      if (depth <= 0 || !is_obj[depth]) {
        printf("unexpected } in JSON payload at offset %%d", pos)
        exit 3
      }
      is_obj[depth] = 0
      cur_key[depth] = ""
      depth--
      if (depth == 0) closed_root = 1
      if (depth < 2) in_tool_input = 0
      pos++
      continue
    }
    if (ch == "[") {
      if (depth == 0) {
        printf("expected top-level JSON object at offset %%d", pos)
        exit 3
      }
      depth++
      is_obj[depth] = 0
      cur_key[depth] = ""
      pos++
      continue
    }
    if (ch == "]") {
      if (depth <= 0 || is_obj[depth]) {
        printf("unexpected ] in JSON payload at offset %%d", pos)
        exit 3
      }
      depth--
      if (depth < 2) in_tool_input = 0
      pos++
      continue
    }
    if (ch == ",") {
      if (depth <= 0) {
        printf("unexpected , outside JSON container at offset %%d", pos)
        exit 3
      }
      if (is_obj[depth]) cur_key[depth] = ""
      if (depth == 1) in_tool_input = 0
      pos++
      continue
    }
    if (ch == "\"") {
      if (depth <= 0) {
        printf("expected top-level JSON object at offset %%d", pos)
        exit 3
      }
      val = ""
      closed = 0
      pos++
      while (pos <= n) {
        c2 = substr(buf, pos, 1)
        if (c2 == "\"") {
          closed = 1
          pos++
          break
        }
        if (c2 == "\\") {
          pos++
          if (pos > n) {
            printf("dangling backslash in JSON string")
            exit 3
          }
          esc = substr(buf, pos, 1)
          if (esc == "n") val = val "\n"
          else if (esc == "r") val = val "\r"
          else if (esc == "t") val = val "\t"
          else if (esc == "b") val = val "\b"
          else if (esc == "f") val = val "\f"
          else if (esc == "\"" || esc == "\\" || esc == "/") val = val esc
          else if (esc == "u") {
            if (pos + 4 > n) {
              printf("truncated JSON \\u escape")
              exit 3
            }
            h1 = hex_digit(substr(buf, pos + 1, 1))
            h2 = hex_digit(substr(buf, pos + 2, 1))
            h3 = hex_digit(substr(buf, pos + 3, 1))
            h4 = hex_digit(substr(buf, pos + 4, 1))
            if (h1 < 0 || h2 < 0 || h3 < 0 || h4 < 0) {
              printf("invalid JSON \\u hex escape")
              exit 3
            }
            cp = h1 * 4096 + h2 * 256 + h3 * 16 + h4
            if (cp >= 1 && cp <= 127) {
              val = val sprintf("%%c", cp)
            } else {
              val = val "\\u" substr(buf, pos + 1, 4)
            }
            pos += 4
          } else {
            printf("invalid JSON escape \\%%s", esc)
            exit 3
          }
          pos++
        } else {
          val = val c2
          pos++
        }
      }
      if (!closed) {
        printf("unterminated JSON string")
        exit 3
      }
      while (pos <= n) {
        ws = substr(buf, pos, 1)
        if (ws == " " || ws == "\t" || ws == "\n" || ws == "\r") pos++
        else break
      }
      if (pos <= n && substr(buf, pos, 1) == ":" && is_obj[depth]) {
        cur_key[depth] = val
        pos++
        if (depth == 1 && (val == "tool_input" || val == "input" || val == "arguments")) {
          in_tool_input = 1
        }
      } else {
        if (depth == 1) {
          k1 = cur_key[1]
          if (k1 == "tool_name") tool_name = val
          else if (tool_name == "" && (k1 == "tool" || k1 == "name")) tool_name = val
          else if (k1 == "cwd") payload_cwd = val
          else if (k1 == "tool_input" || k1 == "input" || k1 == "arguments") {
            all_vals[++n_all] = val
          }
        } else if (in_tool_input) {
          all_vals[++n_all] = val
          kd = cur_key[depth]
          if (kd == "command" || kd == "cmd") {
            pri_vals[++n_pri] = val
            pri_path[n_pri] = 0
          } else if (kd == "file_path" || kd == "path" || kd == "filePath" || kd == "notebook_path") {
            pri_vals[++n_pri] = val
            pri_path[n_pri] = 1
          } else if (kd == "url" || kd == "query" || kd == "pattern") {
            pri_vals[++n_pri] = val
            pri_path[n_pri] = 0
          }
        }
      }
      continue
    }
    if (depth <= 0) {
      printf("invalid top-level JSON token at offset %%d", pos)
      exit 3
    }
    if (substr(buf, pos, 4) == "true") {
      pos += 4
      continue
    }
    if (substr(buf, pos, 5) == "false") {
      pos += 5
      continue
    }
    if (substr(buf, pos, 4) == "null") {
      pos += 4
      continue
    }
    if (ch == "-" || (ch >= "0" && ch <= "9")) {
      pos++
      while (pos <= n) {
        nc = substr(buf, pos, 1)
        if ((nc >= "0" && nc <= "9") || nc == "." || nc == "e" || nc == "E" || nc == "+" || nc == "-") pos++
        else break
      }
      continue
    }
    printf("unexpected JSON token at offset %%d", pos)
    exit 3
  }

  if (!saw_root_obj || depth != 0) {
    printf("unbalanced JSON payload")
    exit 3
  }
  if (n_rules == 0) exit 0
  if (tool_name == "") {
    printf("blocked by uta PreToolUse policy: missing tool_name in payload")
    exit 2
  }
  raw_tool_lower = tolower(tool_name)
  ctool = canon_tool(tool_name)
  wdir = (payload_cwd != "") ? payload_cwd : DEFAULT_WORKDIR
  while (length(wdir) > 1 && substr(wdir, length(wdir), 1) == "/") {
    wdir = substr(wdir, 1, length(wdir) - 1)
  }
  is_fs_tool = (substr(ctool, 1, 3) == "fs.") ? 1 : 0

  for (r = 1; r <= n_rules; r++) {
    if (!glob_match(rule_tool[r], ctool) && !glob_match(rule_tool[r], raw_tool_lower)) continue
    if (rule_has_arg[r] == "0") {
      printf("blocked by uta PreToolUse policy: %%s (tool=%%s)", rule_raw[r], tool_name)
      exit 2
    }
    pat = rule_glob[r]
    if (n_pri > 0) {
      for (j = 1; j <= n_pri; j++) {
        if (matches_arg(pat, pri_vals[j], (pri_path[j] || is_fs_tool), wdir)) {
          printf("blocked by uta PreToolUse policy: %%s (tool=%%s)", rule_raw[r], tool_name)
          exit 2
        }
      }
    } else {
      for (j = 1; j <= n_all; j++) {
        if (matches_arg(pat, all_vals[j], is_fs_tool, wdir)) {
          printf("blocked by uta PreToolUse policy: %%s (tool=%%s)", rule_raw[r], tool_name)
          exit 2
        }
      }
    }
  }
  exit 0
}
' 2>&1)"
rc=$?
if [ "$rc" -eq 0 ]; then
  exit 0
fi
if [ "$rc" -eq 2 ] && [ -n "$out" ]; then
  printf '%%s\n' "$out" >&2
elif [ -n "$out" ]; then
  printf 'blocked by uta PreToolUse policy (hook error rc=%%d): %%s\n' "$rc" "$out" >&2
else
  printf 'blocked by uta PreToolUse policy: hook failed closed (awk rc=%%d)\n' "$rc" >&2
fi
exit 2
`, shellSingleQuote(rulesPath), shellSingleQuote(defaultWorkdir))
}
