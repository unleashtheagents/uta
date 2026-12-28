package skills

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/unleashtheagents/uta/internal/engine/capability"
	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/policy"
	"github.com/unleashtheagents/uta/internal/redact"
)

// CompleteFunc executes an optional LLM completion to refine a crystallized
// SKILL.md playbook. When nil, Crystallize synthesizes the skill
// deterministically from the session trajectory.
type CompleteFunc func(ctx context.Context, prompt string) (string, error)

// SessionTrace captures a recorded session, its subtasks, its trajectory
// events, and any modified workspace file paths for skill crystallization.
type SessionTrace struct {
	ID          string         `json:"id"`
	Goal        string         `json:"goal"`
	Worker      string         `json:"worker,omitempty"`
	Status      string         `json:"status"`
	ModeName    string         `json:"mode_name,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
	CompletedAt *time.Time     `json:"completed_at,omitempty"`
	Subtasks    []SubtaskTrace `json:"subtasks,omitempty"`
	Events      []EventTrace   `json:"events,omitempty"`
	Diffs       []string       `json:"diffs,omitempty"`
}

// SubtaskTrace is the crystallization view of one subtask row.
type SubtaskTrace struct {
	ID         string `json:"id"`
	Ord        int    `json:"ord"`
	Title      string `json:"title"`
	Status     string `json:"status"`
	ResultText string `json:"result_text,omitempty"`
	Error      string `json:"error,omitempty"`
}

// EventTrace is the crystallization view of one trajectory_events row.
type EventTrace struct {
	SubtaskID string          `json:"subtask_id,omitempty"`
	Seq       int64           `json:"seq"`
	Ts        time.Time       `json:"ts"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload"`
}

// CrystallizeOptions configures skill crystallization and permission mining.
type CrystallizeOptions struct {
	Workdir      string
	GlobalHome   string
	Global       bool
	DryRun       bool
	RequireGate  bool
	MinApprovals int
	// SkillName optionally overrides the generated skill slug/name.
	SkillName string
	// OutDir optionally overrides the parent skills directory (e.g. .agents/skills).
	OutDir string
	// RefuseOverwrite causes Crystallize to fail instead of overwriting an
	// existing SKILL.md when the target path already exists.
	RefuseOverwrite bool
	Complete        CompleteFunc
}

// CrystallizedSkill describes one generated (or dry-run previewed) SKILL.md.
type CrystallizedSkill struct {
	Slug        string         `json:"slug"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Trigger     string         `json:"trigger"`
	Scope       string         `json:"scope"`
	Path        string         `json:"path"`
	SessionIDs  []string       `json:"session_ids"`
	GateCmds    []string       `json:"gate_cmds,omitempty"`
	Content     string         `json:"content"`
	Written     bool           `json:"written"`
	Redactions  map[string]int `json:"redactions,omitempty"`
}

// PermissionSuggestion recommends an allow pattern for .uta/permissions.yaml
// mined from repeated interactive approvals in verified sessions.
type PermissionSuggestion struct {
	Rule      string `json:"rule"`
	Tool      string `json:"tool"`
	Count     int    `json:"count"`
	Target    string `json:"target,omitempty"`
	Rationale string `json:"rationale,omitempty"`
}

// CrystallizeReport summarizes the output of Crystallize.
type CrystallizeReport struct {
	DryRun                bool                   `json:"dry_run"`
	ScannedSessions       int                    `json:"scanned_sessions"`
	VerifiedSessions      int                    `json:"verified_sessions"`
	Skills                []CrystallizedSkill    `json:"skills"`
	PermissionSuggestions []PermissionSuggestion `json:"permission_suggestions,omitempty"`
}

type llmSkillDraft struct {
	Slug          string   `json:"slug"`
	Name          string   `json:"name"`
	Description   string   `json:"description"`
	Applicability []string `json:"applicability"`
	Steps         []string `json:"steps"`
	Verification  []string `json:"verification"`
	Notes         []string `json:"notes"`
}

var windowsReservedSlugs = map[string]bool{
	"con": true, "prn": true, "aux": true, "nul": true,
	"com1": true, "com2": true, "com3": true, "com4": true, "com5": true,
	"com6": true, "com7": true, "com8": true, "com9": true,
	"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true,
	"lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true,
}

var skillStopWords = map[string]struct{}{
	"the": {}, "and": {}, "for": {}, "with": {}, "from": {}, "that": {}, "this": {},
	"into": {}, "onto": {}, "are": {}, "was": {}, "were": {}, "but": {}, "not": {},
	"any": {}, "all": {}, "use": {}, "make": {}, "your": {}, "you": {}, "have": {},
	"please": {}, "implement": {}, "create": {}, "update": {}, "add": {},
}

// Crystallize turns verified passing session trajectories into portable
// SKILL.md files under .uta/skills/<slug>/SKILL.md (or <GlobalHome>/skills/<slug>/SKILL.md
// when opts.Global is true, or <OutDir>/<slug>/SKILL.md when opts.OutDir is set),
// scrubbing all text through internal/redact before writing to disk and mining
// repeated approvals into permissions.yaml suggestions.
func Crystallize(ctx context.Context, traces []SessionTrace, opts CrystallizeOptions) (*CrystallizeReport, error) {
	workdir := strings.TrimSpace(opts.Workdir)
	if workdir == "" {
		workdir, _ = os.Getwd()
	}
	globalHome := strings.TrimSpace(opts.GlobalHome)
	if opts.Global && globalHome == "" {
		h, err := paths.Home()
		if err != nil {
			return nil, fmt.Errorf("skills: resolve global home: %w", err)
		}
		globalHome = h
	}
	minApprovals := opts.MinApprovals
	if minApprovals <= 0 {
		minApprovals = 2
	}

	report := &CrystallizeReport{
		DryRun:          opts.DryRun,
		ScannedSessions: len(traces),
		Skills:          []CrystallizedSkill{},
	}

	var verified []SessionTrace
	for _, tr := range traces {
		if IsVerifiedPassing(tr, opts.RequireGate) {
			verified = append(verified, tr)
		}
	}
	report.VerifiedSessions = len(verified)
	report.PermissionSuggestions = SuggestPermissions(traces, workdir, globalHome, opts.Global, minApprovals)

	if len(verified) == 0 {
		return report, nil
	}

	// Group verified sessions by canonical slug so repeated runs on the same
	// workflow synthesize one cohesive skill instead of clobbering each other.
	type group struct {
		slug   string
		traces []SessionTrace
	}
	var groups []group
	idxBySlug := map[string]int{}
	explicitName := strings.TrimSpace(opts.SkillName)
	for _, tr := range verified {
		var slug string
		if explicitName != "" {
			cleanName, _ := redact.String(explicitName)
			slug = Slugify(cleanName)
		} else {
			cleanGoal, _ := redact.String(tr.Goal)
			slug = Slugify(cleanGoal)
		}
		if idx, ok := idxBySlug[slug]; ok {
			groups[idx].traces = append(groups[idx].traces, tr)
			continue
		}
		idxBySlug[slug] = len(groups)
		groups = append(groups, group{slug: slug, traces: []SessionTrace{tr}})
	}

	for _, g := range groups {
		sk, err := synthesizeSkillGroup(ctx, g.slug, g.traces, workdir, globalHome, opts)
		if err != nil {
			return nil, err
		}
		if !opts.DryRun {
			if opts.RefuseOverwrite {
				if _, serr := os.Stat(sk.Path); serr == nil {
					return nil, fmt.Errorf("skill %s already exists (pass --overwrite or --name <slug>)", sk.Path)
				}
			}
			if err := os.MkdirAll(filepath.Dir(sk.Path), 0o755); err != nil {
				return nil, fmt.Errorf("skills: mkdir %s: %w", filepath.Dir(sk.Path), err)
			}
			if err := paths.WriteFileAtomic(sk.Path, []byte(sk.Content), 0o644); err != nil {
				return nil, fmt.Errorf("skills: write %s: %w", sk.Path, err)
			}
			sk.Written = true
		}
		report.Skills = append(report.Skills, sk)
	}

	return report, nil
}

// IsVerifiedPassing reports whether trace represents a completed session whose
// verification checks passed without any unresolved gate failure. When
// requireExplicitGate is true (used for multi-session --since scans), the
// session must also contain at least one explicit verification event
// (gate_passed, judge_completed, reflector_completed, or passing test command).
func IsVerifiedPassing(trace SessionTrace, requireExplicitGate bool) bool {
	if !strings.EqualFold(strings.TrimSpace(trace.Status), "completed") {
		return false
	}
	for _, sub := range trace.Subtasks {
		if strings.EqualFold(sub.Status, "failed") {
			return false
		}
	}

	type gateKey struct {
		subID string
		cmd   string
	}
	failedGates := map[gateKey]bool{}
	hasVerifySignal := false
	pendingVerifyToolCall := false

	for _, ev := range trace.Events {
		switch ev.Kind {
		case "gate_failed":
			cmd := extractPayloadString(ev.Payload, "cmd")
			failedGates[gateKey{subID: ev.SubtaskID, cmd: cmd}] = true
		case "gate_passed":
			cmd := extractPayloadString(ev.Payload, "cmd")
			delete(failedGates, gateKey{subID: ev.SubtaskID, cmd: cmd})
			delete(failedGates, gateKey{subID: "", cmd: cmd})
			hasVerifySignal = true
		case "judge_completed":
			if !payloadIndicatesFailure(ev.Payload) {
				hasVerifySignal = true
			}
		case "reflector_completed":
			if !payloadIndicatesFailure(ev.Payload) {
				hasVerifySignal = true
			}
		case "subtask_tool_call":
			tool, input := capability.ExtractToolNameAndInput(ev.Payload)
			if isVerificationCommand(tool, input) {
				pendingVerifyToolCall = true
			}
		case "subtask_tool_result":
			if pendingVerifyToolCall && !payloadIndicatesFailure(ev.Payload) {
				hasVerifySignal = true
			}
			pendingVerifyToolCall = false
		}
	}

	if len(failedGates) > 0 {
		return false
	}
	if requireExplicitGate {
		return hasVerifySignal
	}
	return hasVerifySignal || len(trace.Subtasks) > 0 || len(trace.Events) > 0
}

func synthesizeSkillGroup(
	ctx context.Context,
	baseSlug string,
	traces []SessionTrace,
	workdir, globalHome string,
	opts CrystallizeOptions,
) (CrystallizedSkill, error) {
	var totalRedact redact.Result
	scrub := func(s string) string {
		clean, r := redact.String(s)
		totalRedact.Merge(r)
		return clean
	}

	var sessionIDs []string
	var goals []string
	var steps []string
	var gateCmds []string
	var files []string
	seenSteps := map[string]bool{}
	seenGates := map[string]bool{}
	seenFiles := map[string]bool{}

	addGate := func(cmd string) {
		cmd = strings.TrimSpace(scrub(cmd))
		if cmd == "" || seenGates[cmd] {
			return
		}
		seenGates[cmd] = true
		gateCmds = append(gateCmds, cmd)
	}
	addFile := func(p string) {
		p = filepath.ToSlash(strings.TrimSpace(scrub(p)))
		if p == "" || seenFiles[p] {
			return
		}
		seenFiles[p] = true
		files = append(files, p)
	}
	addStep := func(s string) {
		s = singleLineSkill(scrub(s), 220)
		if s == "" || seenSteps[s] {
			return
		}
		seenSteps[s] = true
		steps = append(steps, s)
	}

	for _, tr := range traces {
		sessionIDs = append(sessionIDs, tr.ID)
		if g := singleLineSkill(scrub(tr.Goal), 180); g != "" {
			goals = append(goals, g)
		}
		for _, d := range tr.Diffs {
			addFile(d)
		}
		for _, sub := range tr.Subtasks {
			if strings.EqualFold(sub.Status, "completed") {
				line := strings.TrimSpace(sub.Title)
				if res := singleLineSkill(sub.ResultText, 140); res != "" && !strings.EqualFold(res, line) {
					if line != "" {
						line += ": " + res
					} else {
						line = res
					}
				}
				addStep(line)
			}
		}
		for _, ev := range tr.Events {
			switch ev.Kind {
			case "gate_passed":
				addGate(extractPayloadString(ev.Payload, "cmd"))
			case "subtask_tool_call":
				tool, input := capability.ExtractToolNameAndInput(ev.Payload)
				if isVerificationCommand(tool, input) {
					addGate(extractCommandFromInput(input))
				}
				if p := extractPathFromInput(input); p != "" {
					addFile(p)
				}
			}
		}
	}

	draft := llmSkillDraft{
		Slug:         baseSlug,
		Name:         baseSlug,
		Description:  defaultSkillDescription(goals, gateCmds),
		Steps:        steps,
		Verification: gateCmds,
	}
	if len(files) > 0 {
		sort.Strings(files)
		if len(files) > 8 {
			files = files[:8]
		}
		draft.Applicability = append(draft.Applicability,
			"Relevant workspace paths: "+strings.Join(files, ", "))
	}
	if len(goals) > 0 {
		draft.Applicability = append(draft.Applicability,
			"Use when tackling tasks matching: "+goals[0])
	}

	if opts.Complete != nil {
		prompt := renderCrystallizePrompt(baseSlug, goals, steps, gateCmds, files)
		raw, err := opts.Complete(ctx, prompt)
		if err != nil {
			return CrystallizedSkill{}, fmt.Errorf("skills: crystallize completion failed: %w", err)
		}
		if parsed, ok := parseLLMSkillDraft(raw); ok {
			if strings.TrimSpace(opts.SkillName) == "" {
				if s := Slugify(scrub(parsed.Slug)); s != "crystallized-skill" || parsed.Slug != "" {
					if parsed.Slug != "" {
						draft.Slug = Slugify(scrub(parsed.Slug))
					}
				}
				if n := Slugify(scrub(parsed.Name)); parsed.Name != "" && n != "" {
					draft.Name = n
				}
			}
			if d := singleLineSkill(scrub(parsed.Description), 160); d != "" {
				draft.Description = d
			}
			if len(parsed.Applicability) > 0 {
				draft.Applicability = scrubSlice(parsed.Applicability, &totalRedact)
			}
			if len(parsed.Steps) > 0 {
				draft.Steps = scrubSlice(parsed.Steps, &totalRedact)
			}
			if len(parsed.Verification) > 0 {
				draft.Verification = scrubSlice(parsed.Verification, &totalRedact)
			}
			if len(parsed.Notes) > 0 {
				draft.Notes = scrubSlice(parsed.Notes, &totalRedact)
			}
		}
	}

	slug := Slugify(draft.Slug)
	name := Slugify(draft.Name)
	if name == "" {
		name = slug
	}
	desc := singleLineSkill(scrub(draft.Description), 160)
	if desc == "" {
		desc = defaultSkillDescription(goals, gateCmds)
	}

	rawDoc := renderSkillMarkdown(name, desc, draft, sessionIDs)
	// Final full-document redaction pass guarantees no secret-shaped string can
	// ever reach disk regardless of source (trajectory or LLM output).
	cleanDoc, finalRes := redact.String(rawDoc)
	totalRedact.Merge(finalRes)
	cleanDesc, descRes := redact.String(desc)
	totalRedact.Merge(descRes)

	scope := "workspace"
	skillPath := filepath.Join(workdir, ".uta", "skills", slug, "SKILL.md")
	if outDir := strings.TrimSpace(opts.OutDir); outDir != "" {
		skillPath = filepath.Join(outDir, slug, "SKILL.md")
	} else if opts.Global {
		scope = "global"
		skillPath = filepath.Join(globalHome, "skills", slug, "SKILL.md")
	}

	var redactionCounts map[string]int
	if totalRedact.Total() > 0 {
		redactionCounts = totalRedact.Counts
	}

	return CrystallizedSkill{
		Slug:        slug,
		Name:        name,
		Description: cleanDesc,
		Trigger:     "on_demand",
		Scope:       scope,
		Path:        skillPath,
		SessionIDs:  sessionIDs,
		GateCmds:    gateCmds,
		Content:     cleanDoc,
		Redactions:  redactionCounts,
	}, nil
}

func renderSkillMarkdown(name, description string, draft llmSkillDraft, sessionIDs []string) string {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("name: " + name + "\n")
	b.WriteString("description: " + quoteYAMLString(description) + "\n")
	b.WriteString("trigger: on_demand\n")
	b.WriteString("---\n\n")

	b.WriteString("# " + name + "\n\n")
	b.WriteString(description + "\n")

	if len(draft.Applicability) > 0 {
		b.WriteString("\n## Applicability\n\n")
		for _, item := range draft.Applicability {
			if line := singleLineSkill(item, 240); line != "" {
				b.WriteString("- " + line + "\n")
			}
		}
	}

	b.WriteString("\n## Workflow Steps\n\n")
	if len(draft.Steps) == 0 {
		b.WriteString("1. Inspect the target package and reproduce the current behavior.\n")
		b.WriteString("2. Apply minimal, focused changes and run verification checks.\n")
	} else {
		for i, step := range draft.Steps {
			if line := singleLineSkill(step, 240); line != "" {
				fmt.Fprintf(&b, "%d. %s\n", i+1, line)
			}
		}
	}

	if len(draft.Verification) > 0 {
		b.WriteString("\n## Verification\n\n```sh\n")
		for _, cmd := range draft.Verification {
			if line := singleLineSkill(cmd, 240); line != "" {
				b.WriteString(line + "\n")
			}
		}
		b.WriteString("```\n")
	}

	if len(draft.Notes) > 0 {
		b.WriteString("\n## Guardrails & Notes\n\n")
		for _, note := range draft.Notes {
			if line := singleLineSkill(note, 240); line != "" {
				b.WriteString("- " + line + "\n")
			}
		}
	}

	if len(sessionIDs) > 0 {
		short := make([]string, 0, len(sessionIDs))
		for _, id := range sessionIDs {
			if len(id) > 8 {
				id = id[:8]
			}
			short = append(short, id)
		}
		b.WriteString("\n<!-- crystallized from uta session(s): " + strings.Join(short, ", ") + " -->\n")
	}
	return b.String()
}

// SuggestPermissions inspects trajectory events for repeated human-approved or
// verified non-read-only tool invocations and proposes allow patterns for
// .uta/permissions.yaml (skipping rules already allowed or unsafe commands).
func SuggestPermissions(traces []SessionTrace, workdir, globalHome string, global bool, minApprovals int) []PermissionSuggestion {
	if minApprovals <= 0 {
		minApprovals = 2
	}
	existingAllow := map[string]bool{}
	if pol, err := policy.LoadMerged(globalHome, workdir); err == nil && pol != nil {
		for _, r := range pol.Allow {
			existingAllow[strings.TrimSpace(r)] = true
		}
	}

	type counter struct {
		tool  string
		count int
		hitl  int
	}
	counts := map[string]*counter{}
	record := func(tool, summary string, fromHITL bool) {
		tool = strings.TrimSpace(tool)
		if tool == "" || policy.ReadOnlyTools[tool] || isReadOnlyAlias(tool) {
			return
		}
		cleanSummary, res := redact.String(strings.TrimSpace(summary))
		// Never propose an allow rule derived from a command that contained a secret.
		if res.Total() > 0 || isUnsafePermissionSummary(tool, cleanSummary) {
			return
		}
		rule := buildPermissionPattern(tool, cleanSummary)
		if rule == "" || existingAllow[rule] {
			return
		}
		c, ok := counts[rule]
		if !ok {
			c = &counter{tool: tool}
			counts[rule] = c
		}
		c.count++
		if fromHITL {
			c.hitl++
		}
	}

	for _, tr := range traces {
		if !strings.EqualFold(tr.Status, "completed") {
			continue
		}
		var lastHITLTool, lastHITLSummary string
		for i, ev := range tr.Events {
			switch ev.Kind {
			case "hitl_requested":
				lastHITLTool, lastHITLSummary = extractHITLToolRequest(ev.Payload)
			case "hitl_approved":
				if lastHITLTool != "" {
					record(lastHITLTool, lastHITLSummary, true)
					lastHITLTool, lastHITLSummary = "", ""
				}
			case "hitl_denied":
				lastHITLTool, lastHITLSummary = "", ""
			case "subtask_tool_call":
				// Skip if immediately denied by capability gate.
				if i+1 < len(tr.Events) && tr.Events[i+1].Kind == "capability_gate_denied" {
					continue
				}
				tool, input := capability.ExtractToolNameAndInput(ev.Payload)
				summary := extractCommandFromInput(input)
				if summary == "" {
					summary = extractPathFromInput(input)
				}
				record(tool, summary, false)
			}
		}
	}

	target := policy.ProjectFile(workdir)
	if global && globalHome != "" {
		target = policy.GlobalFile(globalHome)
	}

	var out []PermissionSuggestion
	for rule, c := range counts {
		if c.count < minApprovals {
			continue
		}
		rationale := fmt.Sprintf("Approved %d times across verified session trajectories", c.count)
		if c.hitl > 0 {
			rationale = fmt.Sprintf("Explicitly approved %d time(s) (%d total verified uses)", c.hitl, c.count)
		}
		out = append(out, PermissionSuggestion{
			Rule:      rule,
			Tool:      c.tool,
			Count:     c.count,
			Target:    target,
			Rationale: rationale,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Rule < out[j].Rule
	})
	return out
}

// LoadSessionTrace reads a single session's metadata, subtasks, events, and
// checkpointed file paths from uta's SQLite database.
func LoadSessionTrace(db *sql.DB, sessionID string) (SessionTrace, error) {
	if db == nil {
		return SessionTrace{}, errors.New("skills: nil database")
	}
	var tr SessionTrace
	var createdNs int64
	var completedNs sql.NullInt64
	err := db.QueryRow(
		`SELECT id, goal, worker, status, COALESCE(mode_name, ''), created_at, completed_at
		   FROM sessions WHERE id = ?`, sessionID,
	).Scan(&tr.ID, &tr.Goal, &tr.Worker, &tr.Status, &tr.ModeName, &createdNs, &completedNs)
	if err != nil {
		return SessionTrace{}, err
	}
	tr.CreatedAt = time.Unix(0, createdNs)
	if completedNs.Valid {
		ct := time.Unix(0, completedNs.Int64)
		tr.CompletedAt = &ct
	}

	subRows, err := db.Query(
		`SELECT id, ord, title, status, COALESCE(result_text, ''), COALESCE(error, '')
		   FROM subtasks WHERE session_id = ? ORDER BY ord ASC`, sessionID)
	if err != nil {
		return SessionTrace{}, err
	}
	for subRows.Next() {
		var st SubtaskTrace
		if err := subRows.Scan(&st.ID, &st.Ord, &st.Title, &st.Status, &st.ResultText, &st.Error); err != nil {
			subRows.Close()
			return SessionTrace{}, err
		}
		tr.Subtasks = append(tr.Subtasks, st)
	}
	if err := subRows.Err(); err != nil {
		subRows.Close()
		return SessionTrace{}, err
	}
	subRows.Close()

	evRows, err := db.Query(
		`SELECT COALESCE(subtask_id, ''), seq, ts, kind, payload_json
		   FROM trajectory_events WHERE session_id = ? ORDER BY seq ASC, id ASC`, sessionID)
	if err != nil {
		return SessionTrace{}, err
	}
	for evRows.Next() {
		var ev EventTrace
		var tsNs int64
		var raw string
		if err := evRows.Scan(&ev.SubtaskID, &ev.Seq, &tsNs, &ev.Kind, &raw); err != nil {
			evRows.Close()
			return SessionTrace{}, err
		}
		ev.Ts = time.Unix(0, tsNs)
		ev.Payload = json.RawMessage(raw)
		tr.Events = append(tr.Events, ev)
	}
	if err := evRows.Err(); err != nil {
		evRows.Close()
		return SessionTrace{}, err
	}
	evRows.Close()

	cpRows, err := db.Query(
		`SELECT DISTINCT path FROM file_checkpoints WHERE session_id = ? ORDER BY path ASC`, sessionID)
	if err == nil {
		for cpRows.Next() {
			var p string
			if scanErr := cpRows.Scan(&p); scanErr == nil && strings.TrimSpace(p) != "" {
				tr.Diffs = append(tr.Diffs, p)
			}
		}
		cpRows.Close()
	}

	return tr, nil
}

// LoadRecentSessionTraces loads sessions created at or after cutoff (up to
// limit, default 100), newest-first.
func LoadRecentSessionTraces(db *sql.DB, cutoff time.Time, limit int) ([]SessionTrace, error) {
	if db == nil {
		return nil, errors.New("skills: nil database")
	}
	if limit <= 0 {
		limit = 100
	}
	rows, err := db.Query(
		fmt.Sprintf(`SELECT id FROM sessions WHERE created_at >= ? ORDER BY created_at DESC LIMIT %d`, limit),
		cutoff.UnixNano(),
	)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	out := make([]SessionTrace, 0, len(ids))
	for _, id := range ids {
		tr, err := LoadSessionTrace(db, id)
		if err != nil {
			return nil, err
		}
		out = append(out, tr)
	}
	return out, nil
}

// Slugify converts free-form goal text into a portable, Windows-safe kebab-case
// directory slug.
func Slugify(raw string) string {
	fields := strings.FieldsFunc(strings.ToLower(strings.TrimSpace(raw)), func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	})
	var kept []string
	for _, f := range fields {
		if len(f) < 2 {
			continue
		}
		if _, stop := skillStopWords[f]; stop && len(fields) > 2 {
			continue
		}
		kept = append(kept, f)
		if len(kept) >= 5 {
			break
		}
	}
	if len(kept) == 0 {
		for _, f := range fields {
			if f != "" {
				kept = append(kept, f)
				if len(kept) >= 4 {
					break
				}
			}
		}
	}
	slug := strings.Join(kept, "-")
	if len(slug) > 48 {
		slug = strings.TrimRight(slug[:48], "-")
	}
	if slug == "" {
		return "crystallized-skill"
	}
	if windowsReservedSlugs[slug] {
		slug = "skill-" + slug
	}
	return slug
}

func renderCrystallizePrompt(slug string, goals, steps, gates, files []string) string {
	var b strings.Builder
	b.WriteString("You are uta's skill synthesizer ('uta skills crystallize').\n")
	b.WriteString("Distill the verified session trajectory below into a reusable progressive-disclosure SKILL.md playbook.\n")
	b.WriteString("Return ONLY valid JSON matching this schema (no secrets, no markdown fences outside JSON):\n")
	b.WriteString(`{
  "slug": "kebab-case-name",
  "name": "kebab-case-name",
  "description": "Concise single-line trigger summary (under 140 chars)",
  "applicability": ["When to activate this skill"],
  "steps": ["Actionable step 1", "Actionable step 2"],
  "verification": ["go test ./..."],
  "notes": ["Key repository invariant or pitfall"]
}` + "\n\n")
	fmt.Fprintf(&b, "Suggested slug: %s\n", slug)
	fmt.Fprintf(&b, "Goals: %v\n", goals)
	fmt.Fprintf(&b, "Subtask steps: %v\n", steps)
	fmt.Fprintf(&b, "Verification commands: %v\n", gates)
	fmt.Fprintf(&b, "Touched files: %v\n", files)
	return b.String()
}

func parseLLMSkillDraft(raw string) (llmSkillDraft, bool) {
	var d llmSkillDraft
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end < start {
		return d, false
	}
	if err := json.Unmarshal([]byte(s[start:end+1]), &d); err != nil {
		return d, false
	}
	return d, true
}

func defaultSkillDescription(goals, gates []string) string {
	base := "Reusable verified workflow crystallized from uta session trajectories"
	if len(goals) > 0 && goals[0] != "" {
		base = "Verified workflow for " + singleLineSkill(goals[0], 96)
	}
	if len(gates) > 0 && gates[0] != "" {
		base += " (verified with " + singleLineSkill(gates[0], 40) + ")"
	}
	return singleLineSkill(base, 150)
}

func quoteYAMLString(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

func singleLineSkill(s string, max int) string {
	clean := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' || !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, s)
	clean = strings.Join(strings.Fields(clean), " ")
	if max <= 0 || len(clean) <= max {
		return clean
	}
	if max <= 3 {
		return clean[:max]
	}
	return clean[:max-3] + "..."
}

func scrubSlice(in []string, total *redact.Result) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		clean, r := redact.String(strings.TrimSpace(s))
		total.Merge(r)
		if clean != "" {
			out = append(out, clean)
		}
	}
	return out
}

func extractPayloadString(raw json.RawMessage, key string) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

func payloadIndicatesFailure(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return false
	}
	if isErr, ok := m["is_error"].(bool); ok && isErr {
		return true
	}
	if passed, ok := m["passed"].(bool); ok && !passed {
		return true
	}
	if code, ok := m["exit"].(float64); ok && code != 0 {
		return true
	}
	if code, ok := m["exit_code"].(float64); ok && code != 0 {
		return true
	}
	if errStr, ok := m["error"].(string); ok && strings.TrimSpace(errStr) != "" {
		return true
	}
	return false
}

func extractCommandFromInput(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	// Providers sometimes encode arguments as a JSON string inside JSON.
	var asStr string
	if err := json.Unmarshal(raw, &asStr); err == nil && strings.TrimSpace(asStr) != "" {
		raw = json.RawMessage(asStr)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	for _, k := range []string{"command", "cmd"} {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func extractPathFromInput(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var asStr string
	if err := json.Unmarshal(raw, &asStr); err == nil && strings.TrimSpace(asStr) != "" {
		raw = json.RawMessage(asStr)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	for _, k := range []string{"path", "file_path", "file"} {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func isVerificationCommand(tool string, input json.RawMessage) bool {
	lo := strings.ToLower(strings.TrimSpace(tool))
	if lo != "run_command" && lo != "bash" {
		return false
	}
	cmd := strings.ToLower(extractCommandFromInput(input))
	if cmd == "" {
		return false
	}
	for _, marker := range []string{
		"go test", "go vet", "go build", "npm test", "pnpm test", "yarn test",
		"pytest", "cargo test", "cargo check", "forge test", "make test", "make verify",
	} {
		if strings.Contains(cmd, marker) {
			return true
		}
	}
	return false
}

func isReadOnlyAlias(tool string) bool {
	switch strings.ToLower(tool) {
	case "read", "glob", "grep", "ls", "view":
		return true
	}
	return false
}

func isUnsafePermissionSummary(tool, summary string) bool {
	lo := strings.ToLower(summary)
	for _, bad := range []string{
		"rm -rf", "sudo ", "| sh", "| bash", ".env", "credentials", "git push --force",
	} {
		if strings.Contains(lo, bad) {
			return true
		}
	}
	_ = tool
	return false
}

func buildPermissionPattern(tool, summary string) string {
	switch tool {
	case "run_command":
		return policy.AlwaysPattern("run_command", summary)
	case "Bash", "bash":
		fields := strings.Fields(summary)
		switch len(fields) {
		case 0:
			return "run_command"
		case 1:
			return fmt.Sprintf("run_command(%s *)", fields[0])
		default:
			return fmt.Sprintf("run_command(%s %s *)", fields[0], fields[1])
		}
	case "Write":
		return "write_file"
	case "Edit":
		return "edit_file"
	default:
		return policy.AlwaysPattern(tool, summary)
	}
}

func extractHITLToolRequest(raw json.RawMessage) (tool, summary string) {
	var m struct {
		Action string `json:"action"`
		Detail struct {
			Tool    string          `json:"tool"`
			Input   json.RawMessage `json:"input"`
			Pattern string          `json:"pattern"`
		} `json:"detail"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", ""
	}
	tool = strings.TrimSpace(m.Detail.Tool)
	if tool == "" {
		return "", ""
	}
	summary = extractCommandFromInput(m.Detail.Input)
	if summary == "" {
		summary = extractPathFromInput(m.Detail.Input)
	}
	return tool, summary
}
