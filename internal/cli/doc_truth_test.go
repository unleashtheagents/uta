package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/unleashtheagents/uta/internal/config"
)

// TestREADME_CLITruthCheck scans ../../README.md fenced bash/sh code blocks
// for every `uta ...` invocation, tokenizes the subcommand path and flags,
// and verifies against NewRootCmd()'s live Cobra command/flag tree that every
// documented subcommand and --flag exists in the binary.
func TestREADME_CLITruthCheck(t *testing.T) {
	readmePath := filepath.Join("..", "..", "README.md")
	if override := strings.TrimSpace(os.Getenv("UTA_README_PATH")); override != "" {
		readmePath = override
	}
	raw, err := os.ReadFile(readmePath)
	if err != nil {
		t.Fatalf("read %s: %v", readmePath, err)
	}

	root := NewRootCmd()
	invocations := extractREADMEUTAInvocations(string(raw))
	if len(invocations) < 10 {
		t.Fatalf("expected at least 10 uta invocations in README.md bash/sh blocks, found %d", len(invocations))
	}

	for _, inv := range invocations {
		if err := validateUTAInvocation(root, inv.tokens); err != nil {
			t.Errorf("README.md:%d: `%s`: %v", inv.line, inv.raw, err)
		}
	}
	t.Logf("verified %d uta CLI invocations in README.md", len(invocations))
}

func TestValidateUTAInvocation_RejectsUnknownSubcommandsAndFlags(t *testing.T) {
	root := NewRootCmd()

	validCases := []string{
		`uta`,
		`uta --version`,
		`uta --help`,
		`uta demo --instant --no-record`,
		`uta quickstart --non-interactive`,
		`uta templates list`,
		`uta templates show pr-review`,
		`uta templates apply pr-review -o pr-review.yaml --overwrite`,
		`uta "explain and audit this repo"`,
		`uta explain @README.md`,
		`uta run -g "summarize repo" --plan --scout --heterogeneous --auto-isolate --on-conflict referee --budget-usd 1.50 -y`,
		`uta --mode dev run -g "check persistent flag before subcommand"`,
		`uta providers add work --base-url https://llm.example.com/v1 --model <model id>`,
		`uta sandbox exec -- go test -race --bench=. ./...`,
		`uta serve --print-mcp-config claude-code > .mcp.json`,
		`uta serve --web --open --demo`,
		`uta serve --acp`,
		`uta serve --mcp-http`,
		`uta discuss --council -t "monolith vs modular"`,
		`uta memory dream --dry-run`,
		`uta skills crystallize`,
		`uta eval export`,
		`uta trajectory $(uta sessions --limit 1)`,
		"uta run -g \"multi-line\" \\\n  --plan \\\n  --budget-usd 2",
	}
	for _, line := range validCases {
		invs := extractREADMEUTAInvocations("```bash\n" + line + "\n```\n")
		if len(invs) != 1 {
			t.Fatalf("expected 1 invocation from %q, got %d", line, len(invs))
		}
		if err := validateUTAInvocation(root, invs[0].tokens); err != nil {
			t.Errorf("expected valid command %q, got error: %v", line, err)
		}
	}

	invalidCases := []struct {
		line string
		want string
	}{
		{`uta nonexistent-cmd`, "unknown subcommand"},
		{`uta memory nonexistent-sub`, "unknown subcommand"},
		{`uta ledger nonexistent-sub`, "unknown subcommand"},
		{`uta providers bogus`, "unknown command"},
		{`uta eval bogus`, "unknown subcommand"},
		{`uta run -g "hi" --no-such-flag`, "unknown flag --no-such-flag"},
		{`uta serve --web --fake-port=8080`, "unknown flag --fake-port"},
		{`uta demo -z`, "unknown short flag -z"},
	}
	for _, tc := range invalidCases {
		invs := extractREADMEUTAInvocations("```sh\n" + tc.line + "\n```\n")
		if len(invs) != 1 {
			t.Fatalf("expected 1 invocation from %q, got %d", tc.line, len(invs))
		}
		err := validateUTAInvocation(root, invs[0].tokens)
		if err == nil {
			t.Errorf("expected error for %q, got nil", tc.line)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("for %q: error = %q, want substring %q", tc.line, err.Error(), tc.want)
		}
	}
}

func TestNewApp_GitRootAutoScopeWithoutProjectYAML(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("UTA_HOME", "")

	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	if err := os.Mkdir(filepath.Join(repoRoot, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	deepDir := filepath.Join(repoRoot, "internal", "pkg")
	if err := os.MkdirAll(deepDir, 0o755); err != nil {
		t.Fatalf("mkdir deepDir: %v", err)
	}
	chdirTo(t, deepDir)

	app, err := newApp(context.Background())
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	defer app.Close()

	if app.InProject() {
		t.Errorf("InProject() = true without .uta/project.yaml, want false")
	}
	if !app.InGitRepo() {
		t.Errorf("InGitRepo() = false inside .git tree, want true")
	}
	if app.GitRoot != repoRoot {
		t.Errorf("GitRoot = %q, want %q", app.GitRoot, repoRoot)
	}
	if got := app.WorkspaceRoot(); got != repoRoot {
		t.Errorf("WorkspaceRoot() = %q, want %q", got, repoRoot)
	}
	if got := app.EffectiveWorkdir(""); got != repoRoot {
		t.Errorf("EffectiveWorkdir(\"\") = %q, want %q", got, repoRoot)
	}
	if got := app.EffectiveWorkdir("/custom/dir"); got != "/custom/dir" {
		t.Errorf("EffectiveWorkdir(explicit) = %q, want /custom/dir", got)
	}
	if app.StateDir != app.GlobalHome {
		t.Errorf("StateDir = %q, want GlobalHome %q when .uta/project.yaml is absent", app.StateDir, app.GlobalHome)
	}

	// Initializing .uta/project.yaml promotes ProjectRoot while preserving GitRoot.
	if err := config.SaveProject(repoRoot, &config.Project{Name: "git-and-uta"}); err != nil {
		t.Fatalf("SaveProject: %v", err)
	}
	app2, err := newApp(context.Background())
	if err != nil {
		t.Fatalf("newApp with project.yaml: %v", err)
	}
	defer app2.Close()
	if !app2.InProject() || app2.ProjectRoot != repoRoot || app2.WorkspaceRoot() != repoRoot {
		t.Errorf("expected ProjectRoot=%q WorkspaceRoot=%q InProject=true, got ProjectRoot=%q WorkspaceRoot=%q InProject=%v",
			repoRoot, repoRoot, app2.ProjectRoot, app2.WorkspaceRoot(), app2.InProject())
	}
}

func TestFindGitRoot_WorktreeFileAndHomeBoundary(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	t.Setenv("HOME", home)

	// A dotfiles .git at $HOME itself must not turn subdirectories of $HOME into a workspace.
	if err := os.Mkdir(filepath.Join(home, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir home .git: %v", err)
	}
	plainSub := filepath.Join(home, "Downloads")
	if err := os.MkdirAll(plainSub, 0o755); err != nil {
		t.Fatalf("mkdir Downloads: %v", err)
	}
	if got, ok := findGitRoot(plainSub); ok {
		t.Errorf("findGitRoot(%q) = (%q, true); want (_, false) across $HOME boundary", plainSub, got)
	}

	// A git worktree deeper than $HOME uses a regular .git file ("gitdir: ...") and must be detected.
	wtRoot := filepath.Join(home, "projects", "wt")
	wtSub := filepath.Join(wtRoot, "cmd", "app")
	if err := os.MkdirAll(wtSub, 0o755); err != nil {
		t.Fatalf("mkdir wtSub: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtRoot, ".git"), []byte("gitdir: /tmp/main/.git/worktrees/wt\n"), 0o644); err != nil {
		t.Fatalf("write worktree .git file: %v", err)
	}
	got, ok := findGitRoot(wtSub)
	if !ok || got != wtRoot {
		t.Errorf("findGitRoot(%q) = (%q, %v); want (%q, true)", wtSub, got, ok, wtRoot)
	}
}

func TestRootCmd_ZeroProvidersOnboardingPrompt(t *testing.T) {
	home := t.TempDir()
	emptyBin := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("UTA_HOME", filepath.Join(home, ".uta"))
	t.Setenv("PATH", emptyBin)
	for _, k := range []string{
		"NEBIUS_API_KEY",
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
		"OPENROUTER_API_KEY",
		"GROQ_API_KEY",
		"GEMINI_API_KEY",
		"OLLAMA_HOST",
		"UTA_OLLAMA_MODEL",
		"LMSTUDIO_HOST",
		"UTA_LMSTUDIO_MODEL",
		"UTA_DETECT_LOCAL",
	} {
		t.Setenv(k, "")
	}
	chdirTo(t, t.TempDir())

	// Verify the 3-line zero-key onboarding prompt format itself.
	lines := strings.Split(zeroProviderOnboardingText, "\n")
	if len(lines) != 3 {
		t.Fatalf("zeroProviderOnboardingText has %d lines, want 3:\n%s", len(lines), zeroProviderOnboardingText)
	}

	root := NewRootCmd()
	var out, errBuf bytes.Buffer
	root.SetIn(strings.NewReader(""))
	root.SetOut(&out)
	root.SetErr(&errBuf)
	root.SetArgs(nil)

	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("bare uta with 0 providers returned error: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"uta demo",
		"zero keys",
		"uta setup",
		"Getting Started:",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("bare uta output missing %q:\n%s", want, got)
		}
	}
}

type readmeUTAInvocation struct {
	line   int
	raw    string
	tokens []string
}

func extractREADMEUTAInvocations(markdown string) []readmeUTAInvocation {
	rawLines := strings.Split(markdown, "\n")
	var out []readmeUTAInvocation

	inBashBlock := false
	var contBuf strings.Builder
	contStartLine := 0

	flushLogicalLine := func(lineNum int, logical string) {
		for _, seg := range splitShellSegments(logical) {
			toks := tokenizeShellWords(seg)
			if len(toks) == 0 {
				continue
			}
			if toks[0] == "$" {
				toks = toks[1:]
			}
			for len(toks) > 0 && isShellEnvAssignment(toks[0]) {
				toks = toks[1:]
			}
			if len(toks) == 0 || toks[0] != "uta" {
				continue
			}
			out = append(out, readmeUTAInvocation{
				line:   lineNum,
				raw:    strings.TrimSpace(seg),
				tokens: toks[1:], // tokens after `uta`
			})
		}
	}

	for idx, rawLine := range rawLines {
		lineNum := idx + 1
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)

		if !inBashBlock {
			if lang, ok := parseCodeFenceLang(trimmed); ok && (lang == "sh" || lang == "bash") {
				inBashBlock = true
				contBuf.Reset()
				contStartLine = 0
			}
			continue
		}

		if strings.HasPrefix(trimmed, "```") {
			if contBuf.Len() > 0 {
				flushLogicalLine(contStartLine, contBuf.String())
				contBuf.Reset()
				contStartLine = 0
			}
			inBashBlock = false
			continue
		}

		clean := strings.TrimSpace(stripUnquotedShellComment(line))
		if clean == "" {
			if contBuf.Len() > 0 {
				flushLogicalLine(contStartLine, contBuf.String())
				contBuf.Reset()
				contStartLine = 0
			}
			continue
		}

		if strings.HasSuffix(clean, `\`) && !strings.HasSuffix(clean, `\\`) {
			piece := strings.TrimSpace(strings.TrimSuffix(clean, `\`))
			if contBuf.Len() == 0 {
				contStartLine = lineNum
				contBuf.WriteString(piece)
			} else {
				contBuf.WriteByte(' ')
				contBuf.WriteString(piece)
			}
			continue
		}

		if contBuf.Len() > 0 {
			contBuf.WriteByte(' ')
			contBuf.WriteString(clean)
			flushLogicalLine(contStartLine, contBuf.String())
			contBuf.Reset()
			contStartLine = 0
		} else {
			flushLogicalLine(lineNum, clean)
		}
	}

	return out
}

func parseCodeFenceLang(trimmed string) (string, bool) {
	if !strings.HasPrefix(trimmed, "```") {
		return "", false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
	if rest == "" {
		return "", true
	}
	fields := strings.Fields(rest)
	return strings.ToLower(fields[0]), true
}

// stripUnquotedShellComment strips a `# ...` comment when `#` occurs outside
// single/double quotes and at the start of a shell token.
func stripUnquotedShellComment(s string) string {
	var inSingle, inDouble, escaped bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		switch c {
		case '\\':
			escaped = true
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '#':
			if i == 0 || s[i-1] == ' ' || s[i-1] == '\t' {
				return s[:i]
			}
		}
	}
	return s
}

// splitShellSegments splits a shell line on unquoted `;`, `|`, `||`, and `&&`
// outside `$(...)` command substitutions.
func splitShellSegments(s string) []string {
	var segments []string
	var inSingle, inDouble, escaped bool
	substDepth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if c == '$' && i+1 < len(s) && s[i+1] == '(' {
			substDepth++
			i++
			continue
		}
		if substDepth > 0 {
			if c == '(' {
				substDepth++
			} else if c == ')' {
				substDepth--
			}
			continue
		}
		switch c {
		case '\\':
			escaped = true
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case ';':
			segments = append(segments, s[start:i])
			start = i + 1
		case '|':
			segments = append(segments, s[start:i])
			if i+1 < len(s) && s[i+1] == '|' {
				i++
			}
			start = i + 1
		case '&':
			if i+1 < len(s) && s[i+1] == '&' {
				segments = append(segments, s[start:i])
				i++
				start = i + 1
			}
		}
	}
	if start <= len(s) {
		segments = append(segments, s[start:])
	}
	return segments
}

// tokenizeShellWords splits a simple shell command into argv tokens, handling
// quotes, `$(...)` command substitutions, angle-bracket doc placeholders like
// `<model id>`, and stripping shell redirections (`> file`, `>> file`, `2>&1`).
func tokenizeShellWords(s string) []string {
	var rawTokens []string
	var cur strings.Builder
	inToken := false

	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inToken && (c == ' ' || c == '\t') {
			continue
		}
		if c == ' ' || c == '\t' {
			rawTokens = append(rawTokens, cur.String())
			cur.Reset()
			inToken = false
			continue
		}

		// Handle unquoted `<placeholder>` tokens (even with spaces such as `<model id>`),
		// either standalone or right after `=` in `--flag=<model id>`.
		if (!inToken || (i > 0 && s[i-1] == '=')) && c == '<' && i+1 < len(s) && isPlaceholderStart(s[i+1]) {
			if end := strings.IndexByte(s[i+1:], '>'); end > 0 && end <= 48 {
				candidate := s[i : i+1+end+1]
				if !strings.ContainsAny(candidate, "\"'`/\\") {
					if !inToken {
						rawTokens = append(rawTokens, candidate)
					} else {
						cur.WriteString(candidate)
					}
					i += end + 1
					continue
				}
			}
		}

		// Handle standalone shell redirection operators when unquoted.
		if !inToken && (c == '>' || c == '<') {
			op := string(c)
			if i+1 < len(s) && s[i+1] == c {
				op += string(c)
				i++
			}
			rawTokens = append(rawTokens, "\x00REDIR:"+op)
			continue
		}

		inToken = true
		if c == '$' && i+1 < len(s) && s[i+1] == '(' {
			depth := 1
			cur.WriteString("$(")
			for i += 2; i < len(s) && depth > 0; i++ {
				if s[i] == '(' {
					depth++
				} else if s[i] == ')' {
					depth--
				}
				cur.WriteByte(s[i])
			}
			i--
			continue
		}
		switch c {
		case '\'':
			for i++; i < len(s) && s[i] != '\''; i++ {
				cur.WriteByte(s[i])
			}
		case '"':
			for i++; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) {
					i++
				}
				cur.WriteByte(s[i])
			}
		case '\\':
			if i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
			}
		default:
			cur.WriteByte(c)
		}
	}
	if inToken {
		rawTokens = append(rawTokens, cur.String())
	}

	// Strip redirection operators and their target arguments.
	var out []string
	for i := 0; i < len(rawTokens); i++ {
		tok := rawTokens[i]
		if strings.HasPrefix(tok, "\x00REDIR:") {
			i++ // skip redirection target filename
			continue
		}
		if tok == "2>&1" || tok == "1>&2" {
			continue
		}
		if strings.HasPrefix(tok, "2>") || strings.HasPrefix(tok, "&>") {
			if tok == "2>" || tok == "2>>" || tok == "&>" || tok == "&>>" {
				i++
			}
			continue
		}
		out = append(out, tok)
	}
	return out
}

func isPlaceholderStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isShellEnvAssignment(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	key := tok[:eq]
	for i := 0; i < len(key); i++ {
		c := key[i]
		valid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || (i > 0 && c >= '0' && c <= '9')
		if !valid {
			return false
		}
	}
	return true
}

func validateUTAInvocation(root *cobra.Command, tokens []string) error {
	cur := root
	var positionalArgs []string
	seenPositional := false

	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]

		if tok == "--" {
			positionalArgs = append(positionalArgs, tokens[i+1:]...)
			break
		}

		if strings.HasPrefix(tok, "--") {
			name, _, hasEq := strings.Cut(strings.TrimPrefix(tok, "--"), "=")
			if name == "" {
				return fmt.Errorf("empty long flag on %q", cur.CommandPath())
			}
			f := lookupLongFlag(cur, name)
			if f == nil {
				return fmt.Errorf("unknown flag --%s on %q", name, cur.CommandPath())
			}
			if !hasEq && f.NoOptDefVal == "" {
				if i+1 >= len(tokens) {
					return fmt.Errorf("flag --%s on %q requires a value", name, cur.CommandPath())
				}
				i++
			}
			continue
		}

		if strings.HasPrefix(tok, "-") && tok != "-" {
			body, _, hasEq := strings.Cut(strings.TrimPrefix(tok, "-"), "=")
			for j := 0; j < len(body); j++ {
				short := string(body[j])
				f := lookupShortFlag(cur, short)
				if f == nil {
					return fmt.Errorf("unknown short flag -%s on %q", short, cur.CommandPath())
				}
				if f.NoOptDefVal == "" {
					if hasEq || j < len(body)-1 {
						break
					}
					if i+1 >= len(tokens) {
						return fmt.Errorf("short flag -%s on %q requires a value", short, cur.CommandPath())
					}
					i++
					break
				}
			}
			continue
		}

		if !seenPositional && len(cur.Commands()) > 0 {
			if sub := findCobraSubcommand(cur, tok); sub != nil {
				cur = sub
				continue
			}
			if !cur.Runnable() || (cur == root && cur.Args == nil) {
				return fmt.Errorf("unknown subcommand %q under %q", tok, cur.CommandPath())
			}
		}

		seenPositional = true
		positionalArgs = append(positionalArgs, tok)
	}

	if len(cur.Commands()) > 0 && cur.Args == nil && len(positionalArgs) > 0 {
		return fmt.Errorf("unknown subcommand %q under %q", positionalArgs[0], cur.CommandPath())
	}
	if cur.Args != nil {
		if err := cur.Args(cur, positionalArgs); err != nil {
			if cur == root && len(positionalArgs) > 0 && !LooksLikeNaturalLanguageGoal(positionalArgs, knownRootSubcommands(root)) {
				return fmt.Errorf("unknown subcommand %q under %q", positionalArgs[0], cur.CommandPath())
			}
			return fmt.Errorf("%s: %w", cur.CommandPath(), err)
		}
	}
	return nil
}

func findCobraSubcommand(parent *cobra.Command, name string) *cobra.Command {
	for _, sub := range parent.Commands() {
		if sub.Name() == name || sub.HasAlias(name) {
			return sub
		}
	}
	return nil
}

func lookupLongFlag(cmd *cobra.Command, name string) *pflag.Flag {
	if name == "help" {
		return &pflag.Flag{Name: "help", NoOptDefVal: "true"}
	}
	if name == "version" && cmd.Parent() == nil && cmd.Version != "" {
		return &pflag.Flag{Name: "version", NoOptDefVal: "true"}
	}
	for c := cmd; c != nil; c = c.Parent() {
		if c == cmd {
			if f := c.Flags().Lookup(name); f != nil {
				return f
			}
		}
		if f := c.PersistentFlags().Lookup(name); f != nil {
			return f
		}
	}
	return nil
}

func lookupShortFlag(cmd *cobra.Command, short string) *pflag.Flag {
	if short == "h" {
		return &pflag.Flag{Name: "help", Shorthand: "h", NoOptDefVal: "true"}
	}
	if short == "v" && cmd.Parent() == nil && cmd.Version != "" {
		return &pflag.Flag{Name: "version", Shorthand: "v", NoOptDefVal: "true"}
	}
	for c := cmd; c != nil; c = c.Parent() {
		if c == cmd {
			if f := c.Flags().ShorthandLookup(short); f != nil {
				return f
			}
		}
		if f := c.PersistentFlags().ShorthandLookup(short); f != nil {
			return f
		}
	}
	return nil
}
