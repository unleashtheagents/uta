package cli

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/lsp"
	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/steer"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/version"
)

func newMissionLspCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "lsp",
		Short: "serve steer diagnostics, hover, definition, completion, and formatting (LSP over stdio)",
		Long: `Speaks the Language Server Protocol base protocol (JSON-RPC 2.0 with
Content-Length framing) on stdin/stdout:
  - textDocument/didOpen, didChange (full sync), didClose -> push diagnostics
  - textDocument/formatting -> canonical steer fmt shape
  - textDocument/hover -> static @k / @{Lens} refinements, active policy/with-cap
    grants, declared costs ceilings, and historical p50/p95 token & USD telemetry
  - textDocument/definition -> jump to type, agent fn, context, let binding, or
    .uta/profiles/<policy>.yaml
  - textDocument/completion -> steer keywords, agent fns, types, and in-scope bindings

Editor setup is one stanza: register "uta mission lsp" as the language
server for *.steer files.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			state := openDefaultSteerLSP()
			defer state.Close()
			srv := state.newServer()
			return srv.Serve(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
}

// steerLSP holds optional read-only store/profile context behind `uta mission lsp`.
type steerLSP struct {
	mu          sync.Mutex
	db          *sql.DB
	ownedStores []*store.Store
	dbByPath    map[string]*sql.DB
	lastValid   map[string]*steer.Program
	globalHome  string
	projectRoot string
}

func openDefaultSteerLSP() *steerLSP {
	s := &steerLSP{
		dbByPath:  map[string]*sql.DB{},
		lastValid: map[string]*steer.Program{},
	}
	if gh, err := paths.Home(); err == nil {
		s.globalHome = gh
	}
	stateDir := s.globalHome
	if os.Getenv("UTA_HOME") == "" {
		if cwd, err := os.Getwd(); err == nil {
			if root, ok := paths.FindProjectRoot(cwd); ok {
				s.projectRoot = root
				stateDir = paths.ProjectStateDir(root)
			}
		}
	}
	if stateDir != "" {
		s.db = s.openExistingDB(paths.DB(stateDir))
	}
	return s
}

func newSteerLSPWithDB(db *sql.DB, globalHome, projectRoot string) *steerLSP {
	return &steerLSP{
		db:          db,
		dbByPath:    map[string]*sql.DB{},
		lastValid:   map[string]*steer.Program{},
		globalHome:  globalHome,
		projectRoot: projectRoot,
	}
}

func (s *steerLSP) openExistingDB(dbPath string) *sql.DB {
	if dbPath == "" {
		return nil
	}
	if db, ok := s.dbByPath[dbPath]; ok {
		return db
	}
	info, err := os.Stat(dbPath)
	if err != nil || info.IsDir() {
		return nil
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return nil
	}
	s.ownedStores = append(s.ownedStores, st)
	s.dbByPath[dbPath] = st.DB
	return st.DB
}

func (s *steerLSP) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range s.ownedStores {
		_ = st.Close()
	}
	s.ownedStores = nil
	s.dbByPath = map[string]*sql.DB{}
}

func (s *steerLSP) newServer() *lsp.Server {
	srv := lsp.NewServer("uta-steer", version.Version, func(uri, text string) []lsp.Diagnostic {
		if prog, pd := steer.Parse(path.Base(uri), text); pd == nil {
			s.mu.Lock()
			s.lastValid[uri] = prog
			s.mu.Unlock()
		}
		return steerDiagnostics(uri, text)
	})
	srv.SetFormatter(steerFormat)
	srv.SetHover(s.hover)
	srv.SetDefinition(s.definition)
	srv.SetCompletion(s.completion)
	return srv
}

func (s *steerLSP) parseForEditor(uri, text string, line0 int) *steer.Program {
	prog := steer.ParseResilient(path.Base(uri), text, line0)
	if prog != nil {
		s.mu.Lock()
		s.lastValid[uri] = prog
		s.mu.Unlock()
		return prog
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastValid[uri]
}

func (s *steerLSP) dbForURI(uri string) *sql.DB {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		return s.db
	}
	if os.Getenv("UTA_HOME") == "" {
		if root := s.projectRootForURI(uri); root != "" {
			if db := s.openExistingDB(paths.DB(paths.ProjectStateDir(root))); db != nil {
				return db
			}
		}
	}
	if s.globalHome != "" {
		return s.openExistingDB(paths.DB(s.globalHome))
	}
	return nil
}

func (s *steerLSP) projectRootForURI(uri string) string {
	if docPath, ok := lsp.URIToPath(uri); ok && docPath != "" {
		dir := filepath.Dir(docPath)
		for {
			if st, err := os.Stat(filepath.Join(dir, ".uta")); err == nil && st.IsDir() {
				return dir
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return s.projectRoot
}

func (s *steerLSP) resolveProfileFile(uri, policyName string) string {
	if policyName == "" {
		return ""
	}
	var dirs []string
	if docPath, ok := lsp.URIToPath(uri); ok && docPath != "" {
		dir := filepath.Dir(docPath)
		for {
			dirs = append(dirs, filepath.Join(dir, ".uta", "profiles"))
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	if s.projectRoot != "" {
		dirs = append(dirs, profile.ProjectProfilesDir(s.projectRoot))
	}
	if s.globalHome != "" {
		dirs = append(dirs, profile.GlobalProfilesDir(s.globalHome))
	}
	for _, d := range dirs {
		if d == "" {
			continue
		}
		for _, ext := range []string{".yaml", ".yml"} {
			candidate := filepath.Join(d, policyName+ext)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate
			}
		}
	}
	return ""
}

func (s *steerLSP) loadProfileForURI(uri, policyName string) *profile.MissionProfile {
	if policyName == "" {
		return nil
	}
	if p := s.resolveProfileFile(uri, policyName); p != "" {
		if loaded, err := profile.Load(p); err == nil {
			return loaded
		}
	}
	profiles, _ := profile.LoadAll(s.globalHome, s.projectRootForURI(uri))
	p, err := profile.Find(profiles, policyName)
	if err != nil {
		return nil
	}
	return p
}

// steerDiagnostics is the DiagnoseFunc behind `uta mission lsp`: the same
// parse -> check pipeline as `uta mission check`, positions shifted to the
// protocol's zero-based lines and columns.
func steerDiagnostics(uri, text string) []lsp.Diagnostic {
	// URIs use '/' regardless of platform, so path (not filepath) gives
	// the bare file name steer diagnostics carry.
	prog, pd := steer.Parse(path.Base(uri), text)
	if pd != nil {
		return []lsp.Diagnostic{steerDiagToLSP(*pd)}
	}
	diags := steer.Check(prog, text)
	out := make([]lsp.Diagnostic, 0, len(diags))
	for _, d := range diags {
		out = append(out, steerDiagToLSP(d))
	}
	return out
}

// steerFormat is the FormatFunc behind `uta mission lsp`: the same
// canonical print as `uta mission fmt`, refusing the same inputs — a
// program with parse errors, or one with // comments the v0 formatter
// would drop. Like fmt, a leading #! shebang line is carried over.
func steerFormat(uri, text string) (string, bool) {
	prog, pd := steer.Parse(path.Base(uri), text)
	if pd != nil || steer.HasComments(text) {
		return "", false
	}
	out := steer.Format(prog)
	if strings.HasPrefix(text, "#!") {
		line := text
		if nl := strings.IndexByte(text, '\n'); nl >= 0 {
			line = text[:nl]
		}
		out = strings.TrimRight(line, "\r") + "\n" + out
	}
	return out, true
}

func steerDiagToLSP(d steer.Diag) lsp.Diagnostic {
	sev := lsp.SeverityError
	if d.Warning {
		sev = lsp.SeverityWarning
	}
	// steer positions are 1-based; a zero-width range at the offending
	// column is enough for editors to place the squiggle.
	pos := lsp.Position{Line: max(d.Pos.Line-1, 0), Character: max(d.Pos.Col-1, 0)}
	return lsp.Diagnostic{
		Range:    lsp.Range{Start: pos, End: pos},
		Severity: sev,
		Source:   "steer",
		Message:  d.Msg,
	}
}

// ----- Hover -----

func (s *steerLSP) hover(uri, text string, pos lsp.Position) *lsp.Hover {
	lines := strings.Split(text, "\n")
	if pos.Line < 0 || pos.Line >= len(lines) {
		return nil
	}
	lineText := strings.TrimRight(lines[pos.Line], "\r")
	word, tokRange, endByte := lspWordAt(lineText, pos.Line, pos.Character)
	if word == "" {
		return nil
	}

	prog := s.parseForEditor(uri, text, pos.Line)
	if prog == nil {
		return nil
	}
	analysis := steer.Inspect(prog, text)
	line1 := pos.Line + 1

	// Policy declaration or `with cap ... from policy <name>`.
	if polName := lspPolicyNameOnLine(lineText, word); polName != "" {
		md := s.renderPolicyHover(uri, prog, analysis, polName, line1)
		return &lsp.Hover{Contents: lsp.MarkupContent{Kind: "markdown", Value: md}, Range: &tokRange}
	}

	// Keyword shortcuts on declaration lines (`context`, `type`, `agent`, `fn`).
	if word == "context" {
		if ctxName := lspWordAfterKeyword(lineText, "context"); ctxName != "" {
			word = ctxName
		}
	} else if word == "type" {
		if tName := lspWordAfterKeyword(lineText, "type"); tName != "" {
			word = tName
		}
	} else if word == "agent" || word == "fn" {
		if fnName := lspWordAfterKeyword(lineText, "fn"); fnName != "" {
			word = fnName
		}
	}

	// Inside an `agent fn` declaration / prompt block.
	if ag := analysis.EnclosingAgentFn(line1); ag != nil {
		if word == ag.Fn.Name && line1 == ag.Fn.Pos.Line {
			md := s.renderAgentFnHover(uri, prog, analysis, ag.Fn, 0)
			return &lsp.Hover{Contents: lsp.MarkupContent{Kind: "markdown", Value: md}, Range: &tokRange}
		}
		if t := prog.Type(word); t != nil && line1 == ag.Fn.Pos.Line {
			md := renderRecordTypeHover(t, lspParamForTypeWord(ag.Fn, word))
			return &lsp.Hover{Contents: lsp.MarkupContent{Kind: "markdown", Value: md}, Range: &tokRange}
		}
		for _, p := range ag.Fn.Params {
			if p.Name == word {
				md := renderParamHover(ag.Fn, p)
				return &lsp.Hover{Contents: lsp.MarkupContent{Kind: "markdown", Value: md}, Range: &tokRange}
			}
		}
		if cb := analysis.ResolveMissionContext(word); cb != nil {
			md := s.renderBindingHover(uri, prog, analysis, *cb, line1)
			return &lsp.Hover{Contents: lsp.MarkupContent{Kind: "markdown", Value: md}, Range: &tokRange}
		}
	}

	// Declared record type.
	if t := prog.Type(word); t != nil {
		md := renderRecordTypeHover(t, nil)
		return &lsp.Hover{Contents: lsp.MarkupContent{Kind: "markdown", Value: md}, Range: &tokRange}
	}

	// Agent fn call site (or unshadowed fn reference).
	isCall := lspLooksLikeCall(lineText, endByte)
	if fn := prog.Agent(word); fn != nil && (isCall || analysis.ResolveBinding(word, line1) == nil) {
		callLine := 0
		if line1 >= analysis.MissionStartLine && line1 <= analysis.MissionEndLine {
			callLine = line1
		}
		md := s.renderAgentFnHover(uri, prog, analysis, fn, callLine)
		return &lsp.Hover{Contents: lsp.MarkupContent{Kind: "markdown", Value: md}, Range: &tokRange}
	}

	// Variable / binding (`let`, `context`, `gate choose`, `par for`).
	if b := analysis.ResolveBinding(word, line1); b != nil {
		md := s.renderBindingHover(uri, prog, analysis, *b, line1)
		return &lsp.Hover{Contents: lsp.MarkupContent{Kind: "markdown", Value: md}, Range: &tokRange}
	}

	// `recall` construct hover.
	if word == "recall" {
		var sb strings.Builder
		sb.WriteString("```steer\nrecall \"<query>\" [top <K>] [max_age <duration>] -> Text\n```\n\n")
		sb.WriteString("- **Type**: `Text` (`@0` unjudged)\n")
		sb.WriteString("- **Provenance (Paper No. 02 Q5)**: recalled memory never carries `@k` or `@{Lens}` verification refinements unless explicitly passed through a `judge` block.")
		if caps := s.renderActiveCapsSection(uri, prog, analysis, line1); caps != "" {
			sb.WriteString("\n" + caps)
		}
		return &lsp.Hover{Contents: lsp.MarkupContent{Kind: "markdown", Value: sb.String()}, Range: &tokRange}
	}

	// `mission <name>` header hover.
	if prog.Mission != nil && (word == prog.Mission.Name || word == "mission") && line1 == prog.Mission.Pos.Line {
		var sb strings.Builder
		fmt.Fprintf(&sb, "```steer\nmission %s\n```\n\n", prog.Mission.Name)
		fmt.Fprintf(&sb, "- **Budget**: `%s`\n", formatBudget(prog.Mission.Budget))
		fmt.Fprintf(&sb, "- **Planned calls**: %d", len(prog.Mission.Calls()))
		if caps := s.renderActiveCapsSection(uri, prog, analysis, line1); caps != "" {
			sb.WriteString("\n" + caps)
		}
		return &lsp.Hover{Contents: lsp.MarkupContent{Kind: "markdown", Value: sb.String()}, Range: &tokRange}
	}

	return nil
}

func (s *steerLSP) renderPolicyHover(uri string, prog *steer.Program, analysis *steer.Analysis, polName string, line1 int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "```steer\npolicy %s\n```\n\n", polName)
	prof := s.loadProfileForURI(uri, polName)
	if prof == nil {
		fmt.Fprintf(&sb, "- **Profile**: `%s` (unresolved — add `.uta/profiles/%s.yaml`)", polName, polName)
		return sb.String()
	}
	if prof.Source != "" && prof.Source != profile.EmbeddedSource {
		fmt.Fprintf(&sb, "- **Source**: `%s`\n", filepath.ToSlash(prof.Source))
	} else {
		sb.WriteString("- **Source**: built-in default profile\n")
	}
	if len(prof.AllowedTools) > 0 {
		fmt.Fprintf(&sb, "- **Allowed capabilities**: `%s`\n", strings.Join(prof.AllowedTools, "`, `"))
	} else {
		sb.WriteString("- **Allowed capabilities**: *(all tools allowed unless denied)*\n")
	}
	if len(prof.DeniedTools) > 0 {
		fmt.Fprintf(&sb, "- **Denied capabilities**: `%s`\n", strings.Join(prof.DeniedTools, "`, `"))
	}
	if raises := analysis.ActiveCapRaises(line1); len(raises) > 0 && prog != nil && prog.Mission != nil && prog.Mission.Policy != nil && prog.Mission.Policy.Name == polName {
		parts := make([]string, len(raises))
		for i, r := range raises {
			parts[i] = fmt.Sprintf("`%s` (from `%s`)", r.Cap, r.Policy)
		}
		fmt.Fprintf(&sb, "- **Scoped capability raises**: %s\n", strings.Join(parts, ", "))
	}
	return strings.TrimRight(sb.String(), "\n")
}

func (s *steerLSP) renderAgentFnHover(uri string, prog *steer.Program, analysis *steer.Analysis, fn *steer.AgentFn, callLine1 int) string {
	var sb strings.Builder
	sb.WriteString("```steer\n")
	sb.WriteString(steer.FormatAgentSignature(fn))
	if len(fn.Workers) == 1 {
		sb.WriteString("\n  worker " + fn.Workers[0])
	} else if len(fn.Workers) > 1 {
		sb.WriteString("\n  worker any(" + strings.Join(fn.Workers, ", ") + ")")
	}
	if fn.CostTokens > 0 {
		sb.WriteString("\n  costs <= " + steer.FormatTokenCeiling(fn.CostTokens) + " tokens")
	}
	sb.WriteString("\n```\n\n")

	fmt.Fprintf(&sb, "- **Return type**: `%s` (`@0` unjudged until verified by `judge`)\n", fn.ReturnType)
	if rec, isList, structured := prog.SchemaFor(fn); structured && rec != nil {
		fields := make([]string, len(rec.Fields))
		for i, f := range rec.Fields {
			fields[i] = f.Name + ": " + f.Type
		}
		shape := "{" + strings.Join(fields, ", ") + "}"
		if isList {
			shape = "[" + shape + "]"
		}
		fmt.Fprintf(&sb, "- **Boundary schema**: `%s`\n", shape)
	}
	if fn.CostTokens > 0 {
		fmt.Fprintf(&sb, "- **Declared ceiling**: `costs <= %s tokens`\n", steer.FormatTokenCeiling(fn.CostTokens))
	} else {
		sb.WriteString("- **Declared ceiling**: uncapped (bounded by mission budget)\n")
	}
	if callLine1 > 0 {
		if caps := s.renderActiveCapsSection(uri, prog, analysis, callLine1); caps != "" {
			sb.WriteString(caps + "\n")
		}
	}
	db := s.dbForURI(uri)
	if tel, ok := queryAgentFnTelemetry(db, fn.Name); ok {
		fmt.Fprintf(&sb, "- **Historical telemetry** (n=%d): p50 `%s tokens` (`%s`), p95 `%s tokens` (`%s`)\n",
			tel.Samples,
			steer.FormatTokenCeiling(tel.P50Tokens), formatUSDCents(tel.P50Cents),
			steer.FormatTokenCeiling(tel.P95Tokens), formatUSDCents(tel.P95Cents))
	}
	if summary := querySteerFnTelemetry(db, fn.Name); summary != nil && summary.Calls > 0 {
		sb.WriteString("\n" + lsp.FormatTelemetryFooter(summary) + "\n")
	}
	return strings.TrimRight(sb.String(), "\n")
}

func (s *steerLSP) renderBindingHover(uri string, prog *steer.Program, analysis *steer.Analysis, b steer.BindingInfo, line1 int) string {
	var sb strings.Builder
	sb.WriteString("```steer\n")
	switch b.Kind {
	case "context":
		fmt.Fprintf(&sb, "context %s: %s = load(%q)", b.Name, b.TypeString(), b.ContextPath)
	case "gate_choose":
		fmt.Fprintf(&sb, "let %s: %s // gate choose [%s]", b.Name, b.TypeString(), strings.Join(b.Choices, ", "))
	case "par_var":
		fmt.Fprintf(&sb, "par for %s: %s", b.Name, b.TypeString())
	default:
		fmt.Fprintf(&sb, "let %s: %s", b.Name, b.TypeString())
	}
	sb.WriteString("\n```\n\n")

	fmt.Fprintf(&sb, "- **Inferred type**: `%s`\n", b.TypeString())
	switch {
	case len(b.Lenses) > 0:
		fmt.Fprintf(&sb, "- **Verification refinement**: `@%d` with standing lenses `{%s}`\n", b.Refine, strings.Join(b.Lenses, ", "))
	case b.Refine > 0:
		fmt.Fprintf(&sb, "- **Verification refinement**: `@%d`\n", b.Refine)
	case b.FromRecall:
		sb.WriteString("- **Verification refinement**: `@0` (unjudged — recalled memory never carries refinements unless passed through `judge`; Paper No. 02 Q5)\n")
	default:
		sb.WriteString("- **Verification refinement**: `@0` (unjudged)\n")
	}
	if b.ContextPath != "" {
		fmt.Fprintf(&sb, "- **Context source**: `load(%q)` (confined to mission workdir)\n", b.ContextPath)
	}
	if len(b.Choices) > 0 {
		fmt.Fprintf(&sb, "- **Allowed choices**: `%s`\n", strings.Join(b.Choices, "`, `"))
	}
	if b.CalledFn != "" {
		if fn := prog.Agent(b.CalledFn); fn != nil {
			if fn.CostTokens > 0 {
				fmt.Fprintf(&sb, "- **Producer ceiling** (`%s`): `costs <= %s tokens`\n", fn.Name, steer.FormatTokenCeiling(fn.CostTokens))
			}
			if tel, ok := queryAgentFnTelemetry(s.dbForURI(uri), fn.Name); ok {
				fmt.Fprintf(&sb, "- **Historical telemetry** (`%s`, n=%d): p50 `%s tokens` (`%s`), p95 `%s tokens` (`%s`)\n",
					fn.Name, tel.Samples,
					steer.FormatTokenCeiling(tel.P50Tokens), formatUSDCents(tel.P50Cents),
					steer.FormatTokenCeiling(tel.P95Tokens), formatUSDCents(tel.P95Cents))
			}
		}
	}
	if caps := s.renderActiveCapsSection(uri, prog, analysis, line1); caps != "" {
		sb.WriteString(caps + "\n")
	}
	return strings.TrimRight(sb.String(), "\n")
}

func (s *steerLSP) renderActiveCapsSection(uri string, prog *steer.Program, analysis *steer.Analysis, line1 int) string {
	if prog == nil || prog.Mission == nil {
		return ""
	}
	raises := analysis.ActiveCapRaises(line1)
	if prog.Mission.Policy == nil && len(raises) == 0 {
		return ""
	}
	var lines []string
	if prog.Mission.Policy != nil {
		polName := prog.Mission.Policy.Name
		prof := s.loadProfileForURI(uri, polName)
		if prof != nil {
			allow := append([]string(nil), prof.AllowedTools...)
			for _, r := range raises {
				allow = append(allow, r.Cap)
			}
			if len(allow) > 0 {
				lines = append(lines, fmt.Sprintf("- **Active capabilities** (`policy %s`): `%s`", polName, strings.Join(allow, "`, `")))
			} else {
				lines = append(lines, fmt.Sprintf("- **Active capabilities** (`policy %s`): *(unrestricted allow-list)*", polName))
			}
			if len(prof.DeniedTools) > 0 {
				lines = append(lines, fmt.Sprintf("- **Denied capabilities**: `%s`", strings.Join(prof.DeniedTools, "`, `")))
			}
		} else {
			lines = append(lines, fmt.Sprintf("- **Active policy**: `%s`", polName))
		}
	}
	if len(raises) > 0 {
		parts := make([]string, len(raises))
		for i, r := range raises {
			parts[i] = fmt.Sprintf("`%s` (from `%s`)", r.Cap, r.Policy)
		}
		lines = append(lines, "- **Scoped raises**: "+strings.Join(parts, ", "))
	}
	return strings.Join(lines, "\n")
}

func renderRecordTypeHover(t *steer.RecordType, param *steer.Param) string {
	var sb strings.Builder
	sb.WriteString("```steer\ntype " + t.Name + " {\n")
	for _, f := range t.Fields {
		fmt.Fprintf(&sb, "  %s: %s\n", f.Name, f.Type)
	}
	sb.WriteString("}\n```\n\n")
	sb.WriteString("- **Boundary validation**: JSON Schema enforced on agent return values")
	if param != nil && param.Refine > 0 {
		fmt.Fprintf(&sb, "\n- **Parameter demand**: `%s`", param.TypeString())
	}
	return sb.String()
}

func renderParamHover(fn *steer.AgentFn, p steer.Param) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "```steer\n(param) %s: %s // in agent fn %s\n```\n\n", p.Name, p.TypeString(), fn.Name)
	fmt.Fprintf(&sb, "- **Declared type**: `%s`\n", p.TypeString())
	switch {
	case len(p.Lenses) > 0:
		fmt.Fprintf(&sb, "- **Required refinement**: `@%d` covering lenses `{%s}`", p.Refine, strings.Join(p.Lenses, ", "))
	case p.Refine > 0:
		fmt.Fprintf(&sb, "- **Required refinement**: `@%d`", p.Refine)
	default:
		sb.WriteString("- **Required refinement**: `@0` (accepts unjudged values)")
	}
	return sb.String()
}

// ----- Definition -----

func (s *steerLSP) definition(uri, text string, pos lsp.Position) []lsp.Location {
	lines := strings.Split(text, "\n")
	if pos.Line < 0 || pos.Line >= len(lines) {
		return nil
	}
	lineText := strings.TrimRight(lines[pos.Line], "\r")
	word, _, endByte := lspWordAt(lineText, pos.Line, pos.Character)
	if word == "" {
		return nil
	}

	// Jump to `.uta/profiles/<policy>.yaml` when cursor is on a policy clause.
	if polName := lspPolicyNameOnLine(lineText, word); polName != "" {
		if profPath := s.resolveProfileFile(uri, polName); profPath != "" {
			return []lsp.Location{{
				URI:   lsp.PathToURI(profPath),
				Range: lsp.Range{Start: lsp.Position{Line: 0, Character: 0}, End: lsp.Position{Line: 0, Character: 0}},
			}}
		}
		return nil
	}

	if word == "context" {
		if ctxName := lspWordAfterKeyword(lineText, "context"); ctxName != "" {
			word = ctxName
		}
	} else if word == "type" {
		if tName := lspWordAfterKeyword(lineText, "type"); tName != "" {
			word = tName
		}
	} else if word == "agent" || word == "fn" {
		if fnName := lspWordAfterKeyword(lineText, "fn"); fnName != "" {
			word = fnName
		}
	}

	prog := s.parseForEditor(uri, text, pos.Line)
	if prog == nil {
		return nil
	}
	analysis := steer.Inspect(prog, text)
	line1 := pos.Line + 1

	if ag := analysis.EnclosingAgentFn(line1); ag != nil {
		if word == ag.Fn.Name && line1 == ag.Fn.Pos.Line {
			return []lsp.Location{{URI: uri, Range: steerPosToLSPRange(lines, ag.Fn.NamePos, ag.Fn.Pos, ag.Fn.Name)}}
		}
		if t := prog.Type(word); t != nil && line1 == ag.Fn.Pos.Line {
			return []lsp.Location{{URI: uri, Range: steerPosToLSPRange(lines, t.NamePos, t.Pos, t.Name)}}
		}
		for _, p := range ag.Fn.Params {
			if p.Name == word {
				return []lsp.Location{{URI: uri, Range: steerPosToLSPRange(lines, p.Pos, p.Pos, p.Name)}}
			}
		}
		if cb := analysis.ResolveMissionContext(word); cb != nil {
			return []lsp.Location{{URI: uri, Range: steerPosToLSPRange(lines, cb.Pos, cb.StmtPos, cb.Name)}}
		}
	}

	if t := prog.Type(word); t != nil {
		return []lsp.Location{{URI: uri, Range: steerPosToLSPRange(lines, t.NamePos, t.Pos, t.Name)}}
	}

	isCall := lspLooksLikeCall(lineText, endByte)
	if fn := prog.Agent(word); fn != nil && (isCall || analysis.ResolveBinding(word, line1) == nil) {
		return []lsp.Location{{URI: uri, Range: steerPosToLSPRange(lines, fn.NamePos, fn.Pos, fn.Name)}}
	}

	if b := analysis.ResolveBinding(word, line1); b != nil {
		return []lsp.Location{{URI: uri, Range: steerPosToLSPRange(lines, b.Pos, b.StmtPos, b.Name)}}
	}

	return nil
}

func steerPosToLSPRange(lines []string, namePos, fallbackPos steer.Pos, ident string) lsp.Range {
	p := namePos
	if p.Line <= 0 {
		p = fallbackPos
	}
	line0 := max(p.Line-1, 0)
	if line0 >= len(lines) {
		pos := lsp.Position{Line: line0, Character: max(p.Col-1, 0)}
		return lsp.Range{Start: pos, End: pos}
	}
	ln := strings.TrimRight(lines[line0], "\r")
	byteStart := min(max(p.Col-1, 0), len(ln))
	if !strings.HasPrefix(ln[byteStart:], ident) {
		if idx := strings.Index(ln, ident); idx >= 0 {
			byteStart = idx
		}
	}
	byteEnd := min(byteStart+len(ident), len(ln))
	return lsp.Range{
		Start: lsp.Position{Line: line0, Character: lsp.ByteToUTF16Offset(ln, byteStart)},
		End:   lsp.Position{Line: line0, Character: lsp.ByteToUTF16Offset(ln, byteEnd)},
	}
}

// ----- Completion -----

func (s *steerLSP) completion(uri, text string, pos lsp.Position) []lsp.CompletionItem {
	lines := strings.Split(text, "\n")
	prefix := ""
	if pos.Line >= 0 && pos.Line < len(lines) {
		ln := strings.TrimRight(lines[pos.Line], "\r")
		byteCol := lsp.UTF16ToByteOffset(ln, pos.Character)
		prefix = lspIdentPrefixBefore(ln, byteCol)
	}
	lowerPrefix := strings.ToLower(prefix)
	matches := func(label string) bool {
		return lowerPrefix == "" || strings.HasPrefix(strings.ToLower(label), lowerPrefix)
	}

	prog := s.parseForEditor(uri, text, pos.Line)
	line1 := pos.Line + 1
	seen := map[string]bool{}
	var out []lsp.CompletionItem
	add := func(item lsp.CompletionItem) {
		if item.Label == "" || item.Label == "__uta_cursor__" || seen[item.Label] || !matches(item.Label) {
			return
		}
		seen[item.Label] = true
		out = append(out, item)
	}

	if prog != nil {
		analysis := steer.Inspect(prog, text)

		// 1. In-scope bindings (let, context, gate choose, par for, or prompt params).
		for _, b := range analysis.InScopeBindings(line1) {
			add(lsp.CompletionItem{
				Label:  b.Name,
				Kind:   lsp.CompletionKindVariable,
				Detail: fmt.Sprintf("%s (%s)", b.TypeString(), b.Kind),
			})
		}
		if ag := analysis.EnclosingAgentFn(line1); ag != nil {
			for _, b := range analysis.Bindings {
				if b.Kind == "context" {
					add(lsp.CompletionItem{
						Label:  b.Name,
						Kind:   lsp.CompletionKindVariable,
						Detail: fmt.Sprintf("%s (context)", b.TypeString()),
					})
				}
			}
		}

		// 2. Declared agent fns.
		for _, fn := range prog.Agents {
			detail := steer.FormatAgentSignature(fn)
			if fn.CostTokens > 0 {
				detail += " [costs <= " + steer.FormatTokenCeiling(fn.CostTokens) + " tokens]"
			}
			add(lsp.CompletionItem{
				Label:  fn.Name,
				Kind:   lsp.CompletionKindFunction,
				Detail: detail,
			})
		}

		// 3. Declared record types + built-in types.
		for _, t := range prog.Types {
			add(lsp.CompletionItem{
				Label:  t.Name,
				Kind:   lsp.CompletionKindStruct,
				Detail: "record type",
			})
		}
	} else {
		// Lexical fallback when the buffer has unclosed braces across lines.
		for _, sym := range lspScanFallbackDecls(text) {
			add(sym)
		}
	}

	for _, builtinType := range []string{"Text", "Int", "Bool"} {
		add(lsp.CompletionItem{
			Label:  builtinType,
			Kind:   lsp.CompletionKindStruct,
			Detail: "built-in type",
		})
	}

	// 4. steer keywords.
	for _, kw := range steer.Keywords() {
		add(lsp.CompletionItem{
			Label:  kw,
			Kind:   lsp.CompletionKindKeyword,
			Detail: "steer keyword",
		})
	}

	if out == nil {
		return []lsp.CompletionItem{}
	}
	return out
}

// ----- Telemetry (read-only SQLite subtasks p50/p95) -----

type fnTelemetry struct {
	Samples   int
	P50Tokens int64
	P95Tokens int64
	P50Cents  int64
	P95Cents  int64
}

func escapeSQLiteLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func queryAgentFnTelemetry(db *sql.DB, fnName string) (fnTelemetry, bool) {
	fnName = strings.TrimSpace(fnName)
	if db == nil || fnName == "" {
		return fnTelemetry{}, false
	}
	esc := escapeSQLiteLike(fnName)
	rows, err := db.Query(
		`SELECT COALESCE(spec_id, ''), title, COALESCE(meta_json, '')
		   FROM subtasks
		  WHERE status = 'completed'
		    AND meta_json IS NOT NULL
		    AND meta_json != ''
		    AND meta_json != '{}'
		    AND (
		      spec_id = ?
		      OR spec_id LIKE ? ESCAPE '\'
		      OR title = ?
		      OR title LIKE ? ESCAPE '\'
		    )
		  ORDER BY completed_at DESC
		  LIMIT 500`,
		fnName, "%-"+esc, fnName, esc+"(%",
	)
	if err != nil {
		return fnTelemetry{}, false
	}
	defer rows.Close()

	var tokens, cents []int64
	for rows.Next() {
		var specID, title, metaJSON string
		if err := rows.Scan(&specID, &title, &metaJSON); err != nil {
			continue
		}
		if !subtaskMatchesAgentFn(specID, title, fnName) {
			continue
		}
		if strings.HasSuffix(title, " (recovered)") {
			continue
		}
		var m struct {
			TokensIn      *int64  `json:"tokens_in"`
			TokensOut     *int64  `json:"tokens_out"`
			USDCents      int64   `json:"usd_cents"`
			ExactUSD      float64 `json:"exact_usd"`
			USD           float64 `json:"usd"`
			RecoveredFrom string  `json:"recovered_from"`
		}
		if json.Unmarshal([]byte(metaJSON), &m) != nil || m.RecoveredFrom != "" {
			continue
		}
		if m.TokensIn == nil && m.TokensOut == nil {
			continue
		}
		var tok int64
		if m.TokensIn != nil {
			tok += *m.TokensIn
		}
		if m.TokensOut != nil {
			tok += *m.TokensOut
		}
		c := m.USDCents
		if c == 0 {
			usd := m.ExactUSD
			if usd == 0 {
				usd = m.USD
			}
			if usd > 0 {
				c = int64(math.Round(usd * 100.0))
			}
		}
		tokens = append(tokens, tok)
		cents = append(cents, c)
	}
	if len(tokens) == 0 {
		return fnTelemetry{}, false
	}
	sort.Slice(tokens, func(i, j int) bool { return tokens[i] < tokens[j] })
	sort.Slice(cents, func(i, j int) bool { return cents[i] < cents[j] })
	return fnTelemetry{
		Samples:   len(tokens),
		P50Tokens: percentileInt64(tokens, 0.50),
		P95Tokens: percentileInt64(tokens, 0.95),
		P50Cents:  percentileInt64(cents, 0.50),
		P95Cents:  percentileInt64(cents, 0.95),
	}, true
}

func querySteerFnTelemetry(db *sql.DB, fnName string) *lsp.FnTelemetry {
	fnName = strings.TrimSpace(fnName)
	if db == nil || fnName == "" {
		return nil
	}
	esc := escapeSQLiteLike(fnName)
	rows, err := db.Query(
		`SELECT status, started_at, completed_at, COALESCE(meta_json, '{}'), COALESCE(title, ''), COALESCE(spec_id, '')
		   FROM subtasks
		  WHERE (
		    title = ?
		    OR title LIKE ? ESCAPE '\'
		    OR spec_id = ?
		    OR spec_id LIKE ? ESCAPE '\'
		  )
		  AND status NOT IN ('pending', 'running')
		  ORDER BY rowid DESC
		  LIMIT 500`,
		fnName, esc+"(%", fnName, "%-"+esc,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var (
		calls     int
		passed    int
		totalUSD  float64
		tokens    []int64
		durations []int64
	)
	for rows.Next() {
		var (
			status      string
			startedNs   sql.NullInt64
			completedNs sql.NullInt64
			metaRaw     string
			title       string
			specID      string
		)
		if err := rows.Scan(&status, &startedNs, &completedNs, &metaRaw, &title, &specID); err != nil {
			continue
		}
		if !subtaskMatchesAgentFn(specID, title, fnName) {
			continue
		}
		if strings.HasSuffix(title, " (recovered)") {
			continue
		}
		var meta struct {
			TokensIn      int64   `json:"tokens_in"`
			TokensOut     int64   `json:"tokens_out"`
			ExactUSD      float64 `json:"exact_usd"`
			USD           float64 `json:"usd"`
			USDCents      float64 `json:"usd_cents"`
			RecoveredFrom string  `json:"recovered_from"`
		}
		if metaRaw != "" {
			_ = json.Unmarshal([]byte(metaRaw), &meta)
		}
		if meta.RecoveredFrom != "" {
			continue
		}

		calls++
		switch strings.ToLower(strings.TrimSpace(status)) {
		case "completed", "ok", "done":
			passed++
		}

		if tok := meta.TokensIn + meta.TokensOut; tok > 0 {
			tokens = append(tokens, tok)
		}

		usd := meta.ExactUSD
		if usd == 0 && meta.USD > 0 {
			usd = meta.USD
		}
		if usd == 0 && meta.USDCents > 0 {
			usd = meta.USDCents / 100.0
		}
		totalUSD += usd

		if startedNs.Valid && completedNs.Valid && completedNs.Int64 >= startedNs.Int64 {
			durMs := (completedNs.Int64 - startedNs.Int64) / int64(time.Millisecond)
			durations = append(durations, durMs)
		}
	}
	if calls == 0 {
		return nil
	}

	sort.Slice(tokens, func(i, j int) bool { return tokens[i] < tokens[j] })
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })

	return &lsp.FnTelemetry{
		Calls:         calls,
		PassRate:      float64(passed) / float64(calls),
		P50Tokens:     percentileInt64(tokens, 0.50),
		P95Tokens:     percentileInt64(tokens, 0.95),
		AvgUSD:        totalUSD / float64(calls),
		P50DurationMs: percentileInt64(durations, 0.50),
	}
}

func subtaskMatchesAgentFn(specID, title, fnName string) bool {
	if strings.HasSuffix(specID, "-gate") || strings.HasSuffix(specID, ".ws") || specID == "ws" {
		return false
	}
	if title == fnName || strings.HasPrefix(title, fnName+"(") {
		return true
	}
	if specID == fnName || strings.HasSuffix(specID, "-"+fnName) {
		return true
	}
	return false
}

func percentileInt64(sorted []int64, p float64) int64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(n))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return sorted[idx]
}

// ----- Lexical helpers -----

func isLSPIdentByte(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func lspWordAt(line string, line0, utf16Col int) (word string, rng lsp.Range, endByte int) {
	if line == "" {
		return "", lsp.Range{}, 0
	}
	col := lsp.UTF16ToByteOffset(line, utf16Col)
	if col >= len(line) {
		col = len(line) - 1
	}
	if !isLSPIdentByte(line[col]) && col > 0 && isLSPIdentByte(line[col-1]) {
		col--
	}
	if !isLSPIdentByte(line[col]) {
		return "", lsp.Range{}, 0
	}
	start := col
	for start > 0 && isLSPIdentByte(line[start-1]) {
		start--
	}
	end := col + 1
	for end < len(line) && isLSPIdentByte(line[end]) {
		end++
	}
	return line[start:end], lsp.Range{
		Start: lsp.Position{Line: line0, Character: lsp.ByteToUTF16Offset(line, start)},
		End:   lsp.Position{Line: line0, Character: lsp.ByteToUTF16Offset(line, end)},
	}, end
}

func lspIdentPrefixBefore(line string, byteCol int) string {
	if byteCol > len(line) {
		byteCol = len(line)
	}
	start := byteCol
	for start > 0 && isLSPIdentByte(line[start-1]) {
		start--
	}
	return line[start:byteCol]
}

func lspLooksLikeCall(line string, endByte int) bool {
	for i := endByte; i < len(line); i++ {
		if line[i] == ' ' || line[i] == '\t' {
			continue
		}
		return line[i] == '('
	}
	return false
}

func lspStripLineComment(line string) string {
	inStr := false
	for i := 0; i < len(line); i++ {
		if line[i] == '"' {
			inStr = !inStr
			continue
		}
		if inStr && line[i] == '\\' {
			i++
			continue
		}
		if !inStr && line[i] == '/' && i+1 < len(line) && line[i+1] == '/' {
			return line[:i]
		}
	}
	return line
}

// lspPolicyNameOnLine returns the policy identifier when word is either the
// `policy` keyword or the policy name on a `policy <name>` or
// `with cap ... from policy <name>` line.
func lspPolicyNameOnLine(line, word string) string {
	fields := strings.Fields(lspStripLineComment(line))
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] != "policy" {
			continue
		}
		pol := strings.TrimRight(fields[i+1], "{")
		if pol == "" {
			continue
		}
		if word == "policy" || word == pol {
			return pol
		}
	}
	return ""
}

func lspWordAfterKeyword(line, kw string) string {
	fields := strings.Fields(lspStripLineComment(line))
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == kw {
			cand := fields[i+1]
			if idx := strings.IndexAny(cand, "({:="); idx >= 0 {
				cand = cand[:idx]
			}
			return cand
		}
	}
	return ""
}

func lspParamForTypeWord(fn *steer.AgentFn, typeWord string) *steer.Param {
	for i := range fn.Params {
		base := strings.TrimSuffix(strings.TrimPrefix(fn.Params[i].Type, "["), "]")
		if base == typeWord {
			return &fn.Params[i]
		}
	}
	return nil
}

func lspScanFallbackDecls(text string) []lsp.CompletionItem {
	var out []lsp.CompletionItem
	for _, raw := range strings.Split(text, "\n") {
		fields := strings.Fields(lspStripLineComment(raw))
		if len(fields) < 2 {
			continue
		}
		switch {
		case fields[0] == "type":
			name := strings.TrimRight(fields[1], "{")
			out = append(out, lsp.CompletionItem{Label: name, Kind: lsp.CompletionKindStruct, Detail: "record type"})
		case fields[0] == "agent" && len(fields) >= 3 && fields[1] == "fn":
			name, _, _ := strings.Cut(fields[2], "(")
			out = append(out, lsp.CompletionItem{Label: name, Kind: lsp.CompletionKindFunction, Detail: "agent fn " + name})
		case fields[0] == "let":
			out = append(out, lsp.CompletionItem{Label: fields[1], Kind: lsp.CompletionKindVariable, Detail: "Text (let)"})
		case fields[0] == "context":
			out = append(out, lsp.CompletionItem{Label: fields[1], Kind: lsp.CompletionKindVariable, Detail: "Text (context)"})
		}
	}
	return out
}
