package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/policy"
	"github.com/unleashtheagents/uta/internal/provider/builtin"
	"github.com/unleashtheagents/uta/internal/store"
)

// fileRefRe finds @path tokens: "@main.go", "@src/", "@docs/plan.md,".
var fileRefRe = regexp.MustCompile(`(^|\s)@([^\s@]+)`)

const (
	maxRefFileBytes = 48 * 1024
	maxRefDirEntry  = 200
)

// expandFileRefs replaces @path tokens whose path exists under workdir
// with the bare path and appends the file (or directory listing) to the
// goal. Tokens that do not resolve are left untouched, so "@gemini" in the
// middle of a sentence stays a word. It returns the expanded goal and a
// label per attachment.
func expandFileRefs(goal, workdir string) (string, []string) {
	if !strings.Contains(goal, "@") {
		return goal, nil
	}
	if workdir == "" {
		workdir, _ = os.Getwd()
	}
	var blocks, labels []string
	seen := map[string]bool{}
	out := fileRefRe.ReplaceAllStringFunc(goal, func(tok string) string {
		m := fileRefRe.FindStringSubmatch(tok)
		lead, raw := m[1], m[2]
		p := strings.TrimRight(raw, ",.;:!?)")
		trail := raw[len(p):]
		if p == "" || filepath.IsAbs(p) || strings.HasPrefix(p, "..") {
			return tok
		}
		full := filepath.Join(workdir, p)
		st, err := os.Stat(full)
		if err != nil {
			return tok
		}
		if !seen[p] {
			seen[p] = true
			if st.IsDir() {
				entries, _ := os.ReadDir(full)
				var names []string
				for i, e := range entries {
					if i >= maxRefDirEntry {
						names = append(names, fmt.Sprintf("... [%d more]", len(entries)-maxRefDirEntry))
						break
					}
					n := e.Name()
					if e.IsDir() {
						n += "/"
					}
					names = append(names, n)
				}
				blocks = append(blocks, fmt.Sprintf("--- directory %s (%d entries) ---\n%s", p, len(entries), strings.Join(names, "\n")))
				labels = append(labels, fmt.Sprintf("%s/ (%d entries)", strings.TrimSuffix(p, "/"), len(entries)))
			} else {
				data, rerr := os.ReadFile(full)
				if rerr != nil {
					return tok
				}
				note := ""
				if len(data) > maxRefFileBytes {
					data = data[:maxRefFileBytes]
					note = "\n... [truncated]"
				}
				blocks = append(blocks, fmt.Sprintf("--- file %s ---\n%s%s", p, string(data), note))
				labels = append(labels, fmt.Sprintf("%s (%s)", p, humanBytes(st.Size())))
			}
		}
		return lead + p + trail
	})
	if len(blocks) == 0 {
		return goal, nil
	}
	return out + "\n\n" + strings.Join(blocks, "\n\n"), labels
}

func (s *utaShell) effectiveWorkdir() string {
	if s.workdir != "" {
		return s.workdir
	}
	cwd, _ := os.Getwd()
	return cwd
}

// HasAgent implements shellBackend.
func (s *utaShell) HasAgent(name string) bool {
	_, ok := s.app.Registry.Get(name)
	return ok
}

// Vision implements shellBackend: one Super-VL call, answer printed and
// kept for the next goal.
func (s *utaShell) Vision(ctx context.Context, w io.Writer, imagePath, prompt string) error {
	if strings.TrimSpace(os.Getenv("NEBIUS_API_KEY")) == "" {
		return fmt.Errorf("NEBIUS_API_KEY is not set (uta setup)")
	}
	full := imagePath
	if !filepath.IsAbs(full) {
		full = filepath.Join(s.effectiveWorkdir(), imagePath)
	}
	res, err := describeImage(ctx, s.app, full, prompt)
	if err != nil {
		return err
	}
	printWrapped(w, res.Text)
	fmt.Fprintf(s.errw, "[uta] %s read %s in %d ms (%d in / %d out tokens, $%.4f) — attached to your next goal\n",
		shortNebiusModel(res.Model), filepath.Base(imagePath), res.LatencyMS, res.TokensIn, res.TokensOut, float64(res.USDCents)/100)
	s.pendingContext = append(s.pendingContext, fmt.Sprintf("Image analysis of %s (by %s):\n%s", imagePath, res.Model, res.Text))
	return nil
}

// describeImage runs the vision call through the user-level spend guard so
// /image and `uta nebius see` count against the same daily cap as runs.
func describeImage(ctx context.Context, app *App, imagePath, prompt string) (builtin.VisionResult, error) {
	if app.Usage != nil {
		if err := app.Usage.BeforeCall(ctx, "nebius"); err != nil {
			return builtin.VisionResult{}, err
		}
	}
	res, err := (&builtin.Nebius{}).Describe(ctx, imagePath, prompt, nil)
	if app.Usage != nil && (res.TokensIn > 0 || res.TokensOut > 0) {
		app.Usage.AfterCall(ctx, engine.UsageRecord{Ts: time.Now(), Provider: "nebius", Role: "vision",
			TokensIn: res.TokensIn, TokensOut: res.TokensOut, USDCents: res.USDCents, Err: err})
	}
	return res, err
}

func (s *utaShell) lastRun() (string, error) {
	if s.lastSession != "" {
		return s.lastSession, nil
	}
	if s.sessionID != "" {
		return s.sessionID, nil
	}
	return "", fmt.Errorf("no run in this shell yet")
}

// Diff implements shellBackend.
func (s *utaShell) Diff(w io.Writer) error {
	sid, err := s.lastRun()
	if err != nil {
		return err
	}
	changes, err := sessionFileChanges(s.app, sid)
	if err != nil {
		return err
	}
	if len(changes) == 0 {
		fmt.Fprintf(w, "run %s changed no files (checkpoints are taken for write_file / edit_file through the permissions gate)\n", shortID(sid))
		return nil
	}
	printFileDiffs(w, changes, !s.noColor && os.Getenv("NO_COLOR") == "")
	return nil
}

// Rewind implements shellBackend.
func (s *utaShell) Rewind(w io.Writer) error {
	sid, err := s.lastRun()
	if err != nil {
		return err
	}
	changes, err := sessionFileChanges(s.app, sid)
	if err != nil {
		return err
	}
	if len(changes) == 0 {
		fmt.Fprintf(w, "run %s changed no files; nothing to rewind\n", shortID(sid))
		return nil
	}
	sort.SliceStable(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	n, err := undoChanges(w, changes, false)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "rewound run %s: %d file(s) restored\n", shortID(sid), n)
	return nil
}

type sessionCostRow struct {
	Provider        string
	Model           string
	Calls           int
	TokensIn        int64
	TokensOut       int64
	ReasoningTokens int64
	CachedTokens    int64
	USD             float64
}

type sessionCostRoleRow struct {
	Role      string
	Calls     int
	TokensIn  int64
	TokensOut int64
	USD       float64
	Share     float64
}

type sessionCostReport struct {
	SessionID       string
	Worker          string
	Goal            string
	Status          string
	Calls           int
	TokensIn        int64
	TokensOut       int64
	ReasoningTokens int64
	CachedTokens    int64
	USD             float64
	NebiusUSD       float64
	AllUltraUSD     float64
	SavingsPct      float64
	SentinelChecks  int
	SentinelBlocks  int
	TavilySearches  int
	ToolCalls       int
	ByProviderModel []sessionCostRow
	ByRole          []sessionCostRoleRow
}

// buildSessionCostReport folds a session's usage across ALL configured
// providers (CLI providers like Claude/Codex/Gemini and API endpoints like
// OpenAI/Anthropic/OpenRouter/Groq/Ollama/Nebius) without double-counting.
func buildSessionCostReport(sess store.Session, subtasks []store.Subtask, events []store.EventRow) sessionCostReport {
	rep := sessionCostReport{
		SessionID: sess.ID,
		Worker:    strings.TrimSpace(sess.Worker),
		Goal:      sess.Goal,
		Status:    sess.Status,
	}

	subtaskWorkers := make(map[string]string, len(subtasks))
	for _, st := range subtasks {
		if st.ID != "" && strings.TrimSpace(st.Worker) != "" {
			subtaskWorkers[st.ID] = strings.TrimSpace(st.Worker)
		}
	}

	byPM := map[string]*sessionCostRow{}
	byRole := map[string]*sessionCostRoleRow{}
	addUsage := func(prov, model, role string, tokIn, tokOut, reasoning, cached int64, usd float64) {
		if prov == "" {
			prov = firstNonEmptyStr(rep.Worker, "unknown")
		}
		if model == "" {
			model = "(default)"
		}
		if role == "" {
			role = "worker"
		}
		pmKey := prov + "\x00" + model
		pm, ok := byPM[pmKey]
		if !ok {
			pm = &sessionCostRow{Provider: prov, Model: model}
			byPM[pmKey] = pm
		}
		pm.Calls++
		pm.TokensIn += tokIn
		pm.TokensOut += tokOut
		pm.ReasoningTokens += reasoning
		pm.CachedTokens += cached
		pm.USD += usd

		rl, ok := byRole[role]
		if !ok {
			rl = &sessionCostRoleRow{Role: role}
			byRole[role] = rl
		}
		rl.Calls++
		rl.TokensIn += tokIn
		rl.TokensOut += tokOut
		rl.USD += usd

		rep.Calls++
		rep.TokensIn += tokIn
		rep.TokensOut += tokOut
		rep.ReasoningTokens += reasoning
		rep.CachedTokens += cached
		rep.USD += usd
	}

	// Pass 1: per-call endpoint usage events (Nebius, OpenAI, Anthropic,
	// OpenRouter, Groq, Ollama, custom OpenAI-compatible providers) and tool
	// telemetry.
	usageSubtasks := map[string]bool{}
	for _, ev := range events {
		switch ev.Kind {
		case "sentinel_alert":
			var pl struct {
				Rule string `json:"rule"`
			}
			_ = json.Unmarshal(ev.Payload, &pl)
			if pl.Rule == "nemotron_sentinel_tool_block" {
				rep.SentinelBlocks++
				rep.SentinelChecks++
			}
		case "subtask_tool_call":
			var pl struct {
				Tool string `json:"tool_name"`
			}
			_ = json.Unmarshal(ev.Payload, &pl)
			rep.ToolCalls++
			if pl.Tool == "tavily_search" {
				rep.TavilySearches++
			}
		case "subtask_tool_result":
			var pl struct {
				Sentinel string `json:"sentinel"`
			}
			_ = json.Unmarshal(ev.Payload, &pl)
			if pl.Sentinel == "pass" || pl.Sentinel == "error" || pl.Sentinel == "warn" {
				rep.SentinelChecks++
			}
		case "subtask_stdout":
			var u nebiusUsageEvent
			if err := json.Unmarshal(ev.Payload, &u); err != nil || u.Type != "usage" {
				continue
			}
			if u.Model == "" && u.TokensIn == 0 && u.TokensOut == 0 && u.USD == 0 {
				continue
			}
			prov := strings.TrimSpace(u.Provider)
			if prov == "" {
				if strings.HasPrefix(u.Model, "nvidia/") || rep.Worker == "nebius" {
					prov = "nebius"
				} else {
					prov = firstNonEmptyStr(firstNonEmptyStr(subtaskWorkers[ev.SubtaskID], rep.Worker), "unknown")
				}
			}
			if ev.SubtaskID != "" {
				usageSubtasks[ev.SubtaskID] = true
			}
			addUsage(prov, strings.TrimSpace(u.Model), strings.TrimSpace(u.Role),
				u.TokensIn, u.TokensOut, u.ReasoningTokens, u.CachedTokens, u.USD)
			if prov == "nebius" {
				rep.NebiusUSD += u.USD
				if ultra, ok := builtin.NebiusEstimateUSD(nil, builtin.NebiusModelUltra, u.TokensIn, u.TokensOut); ok {
					rep.AllUltraUSD += ultra
				}
			}
		}
	}

	// Pass 2: persisted subtask usage metadata for CLI providers (Claude,
	// Codex, Gemini, Agy, etc.) that report totals on subtask completion rather
	// than per-turn endpoint usage events.
	countedSubtasks := map[string]bool{}
	for _, st := range subtasks {
		if st.ID != "" && usageSubtasks[st.ID] {
			continue
		}
		if strings.TrimSpace(st.MetaJSON) == "" {
			continue
		}
		var m struct {
			TokensIn  int64   `json:"tokens_in"`
			TokensOut int64   `json:"tokens_out"`
			USDCents  int64   `json:"usd_cents"`
			ExactUSD  float64 `json:"exact_usd"`
			Model     string  `json:"model"`
		}
		if err := json.Unmarshal([]byte(st.MetaJSON), &m); err != nil {
			continue
		}
		usd := m.ExactUSD
		if usd == 0 && m.USDCents > 0 {
			usd = float64(m.USDCents) / 100.0
		}
		if m.TokensIn == 0 && m.TokensOut == 0 && usd == 0 {
			continue
		}
		if st.ID != "" {
			countedSubtasks[st.ID] = true
		}
		prov := firstNonEmptyStr(firstNonEmptyStr(strings.TrimSpace(st.Worker), rep.Worker), "unknown")
		addUsage(prov, strings.TrimSpace(m.Model), "worker", m.TokensIn, m.TokensOut, 0, 0, usd)
	}

	// Pass 3: fallback to subtask_completed events for any subtask not already
	// covered by Pass 1 or Pass 2.
	for _, ev := range events {
		if ev.Kind != "subtask_completed" {
			continue
		}
		if ev.SubtaskID != "" && (usageSubtasks[ev.SubtaskID] || countedSubtasks[ev.SubtaskID]) {
			continue
		}
		var p struct {
			Worker    string  `json:"worker"`
			Model     string  `json:"model"`
			TokensIn  int64   `json:"tokens_in"`
			TokensOut int64   `json:"tokens_out"`
			USDCents  int64   `json:"usd_cents"`
			ExactUSD  float64 `json:"exact_usd"`
		}
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			continue
		}
		usd := p.ExactUSD
		if usd == 0 && p.USDCents > 0 {
			usd = float64(p.USDCents) / 100.0
		}
		if p.TokensIn == 0 && p.TokensOut == 0 && usd == 0 {
			continue
		}
		prov := firstNonEmptyStr(strings.TrimSpace(p.Worker), firstNonEmptyStr(subtaskWorkers[ev.SubtaskID], firstNonEmptyStr(rep.Worker, "unknown")))
		addUsage(prov, strings.TrimSpace(p.Model), "worker", p.TokensIn, p.TokensOut, 0, 0, usd)
	}

	totalTok := float64(rep.TokensIn + rep.TokensOut)
	rep.ByProviderModel = make([]sessionCostRow, 0, len(byPM))
	for _, row := range byPM {
		rep.ByProviderModel = append(rep.ByProviderModel, *row)
	}
	sort.Slice(rep.ByProviderModel, func(i, j int) bool {
		a, b := rep.ByProviderModel[i], rep.ByProviderModel[j]
		if a.USD != b.USD {
			return a.USD > b.USD
		}
		at, bt := a.TokensIn+a.TokensOut, b.TokensIn+b.TokensOut
		if at != bt {
			return at > bt
		}
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		return a.Model < b.Model
	})

	rep.ByRole = make([]sessionCostRoleRow, 0, len(byRole))
	for _, row := range byRole {
		if totalTok > 0 {
			row.Share = float64(row.TokensIn+row.TokensOut) / totalTok * 100
		}
		rep.ByRole = append(rep.ByRole, *row)
	}
	sort.Slice(rep.ByRole, func(i, j int) bool {
		a, b := rep.ByRole[i], rep.ByRole[j]
		if a.USD != b.USD {
			return a.USD > b.USD
		}
		return a.Role < b.Role
	})

	if rep.AllUltraUSD > 0 {
		rep.SavingsPct = (1 - rep.NebiusUSD/rep.AllUltraUSD) * 100
	}
	return rep
}

func formatOptionalUSD(usd float64) string {
	if usd <= 0 {
		return "-"
	}
	return fmt.Sprintf("$%.4f", usd)
}

func writeSessionCostReport(out io.Writer, rep sessionCostReport) error {
	short := shortID(rep.SessionID)
	goal := rep.Goal
	if len(goal) > 70 {
		goal = goal[:70] + "…"
	}
	worker := firstNonEmptyStr(rep.Worker, "(unknown)")
	fmt.Fprintf(out, "Cost report  session=%s  worker=%s  status=%s\n  goal: %s\n\n", short, worker, rep.Status, goal)
	if rep.Calls == 0 {
		fmt.Fprintf(out, "no token or cost usage recorded for run %s (provider: %s)\n", short, worker)
		if rep.ToolCalls > 0 {
			fmt.Fprintf(out, "  tools:          %d call(s)\n", rep.ToolCalls)
		}
		return nil
	}

	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PROVIDER\tMODEL\tCALLS\tTOKENS_IN\tTOKENS_OUT\tUSD")
	for _, row := range rep.ByProviderModel {
		modelLabel := row.Model
		if row.Provider == "nebius" {
			modelLabel = shortNebiusModel(row.Model)
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%s\n",
			row.Provider, modelLabel, row.Calls, row.TokensIn, row.TokensOut, formatOptionalUSD(row.USD))
	}
	_ = tw.Flush()
	fmt.Fprintln(out)

	if len(rep.ByRole) > 1 || (len(rep.ByRole) == 1 && rep.ByRole[0].Role != "worker") {
		tw = tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "ROLE\tCALLS\tTOKENS\tSHARE\tUSD")
		for _, rl := range rep.ByRole {
			fmt.Fprintf(tw, "%s\t%d\t%d\t%.1f%%\t%s\n",
				rl.Role, rl.Calls, rl.TokensIn+rl.TokensOut, rl.Share, formatOptionalUSD(rl.USD))
		}
		_ = tw.Flush()
		fmt.Fprintln(out)
	}

	extraTok := ""
	if rep.ReasoningTokens > 0 || rep.CachedTokens > 0 {
		extraTok = fmt.Sprintf(", %d reasoning, %d cached", rep.ReasoningTokens, rep.CachedTokens)
	}
	usdSummary := "unpriced/local"
	if rep.USD > 0 {
		usdSummary = fmt.Sprintf("$%.4f", rep.USD)
	}
	fmt.Fprintf(out, "  total:          %d call(s), %d tokens (%d in / %d out%s), %s\n",
		rep.Calls, rep.TokensIn+rep.TokensOut, rep.TokensIn, rep.TokensOut, extraTok, usdSummary)
	if rep.AllUltraUSD > 0 {
		fmt.Fprintf(out, "  nebius 90/10:   $%.4f vs $%.4f all-Ultra (saved %.1f%%)\n",
			rep.NebiusUSD, rep.AllUltraUSD, rep.SavingsPct)
	}
	if rep.SentinelChecks > 0 {
		fmt.Fprintf(out, "  sentinel:       %d check(s), %d block(s)\n", rep.SentinelChecks, rep.SentinelBlocks)
	}
	if rep.TavilySearches > 0 {
		fmt.Fprintf(out, "  tools:          %d call(s), %d Tavily web search(es)\n", rep.ToolCalls, rep.TavilySearches)
	} else {
		fmt.Fprintf(out, "  tools:          %d call(s)\n", rep.ToolCalls)
	}
	return nil
}

// Cost implements shellBackend.
func (s *utaShell) Cost(w io.Writer) error {
	sid, err := s.lastRun()
	if err != nil {
		return err
	}
	sess, err := s.app.Store.GetSession(sid)
	if err != nil {
		return err
	}
	events, err := s.app.Store.ListEvents(sid, 0, 0)
	if err != nil {
		return err
	}
	subtasks, err := s.app.Store.SubtaskListBySession(sid, 0, 0)
	if err != nil {
		subtasks = nil
	}
	rep := buildSessionCostReport(sess, subtasks, events)
	return writeSessionCostReport(w, rep)
}

// Permissions implements shellBackend.
func (s *utaShell) Permissions(w io.Writer) error {
	p, err := policy.LoadMerged(s.app.GlobalHome, s.effectiveWorkdir())
	if err != nil {
		return err
	}
	if len(p.Sources) == 0 {
		fmt.Fprintf(w, "no permissions files — defaults: read-only tools run, write_file / edit_file / run_command ask.\n(uta permissions init writes %s)\n", policy.ProjectFile(s.effectiveWorkdir()))
	} else {
		fmt.Fprintf(w, "sources: %s\n", strings.Join(p.Sources, ", "))
		for _, r := range p.Deny {
			fmt.Fprintf(w, "  deny   %s\n", r)
		}
		for _, r := range p.Ask {
			fmt.Fprintf(w, "  ask    %s\n", r)
		}
		for _, r := range p.Allow {
			fmt.Fprintf(w, "  allow  %s\n", r)
		}
	}
	if len(s.preApprove) > 0 {
		fmt.Fprintf(w, "pre-approved this shell (/tools): %s\n", strings.Join(s.preApprove, ", "))
	}
	return nil
}

// applyDirectMode turns a run request into a single worker turn: the goal
// is the one subtask, no planner, no synthesis. Later turns resume the
// same conversation through the active provider, giving a single-worker chat
// loop with tools across any configured provider.
func applyDirectMode(req *engine.RunRequest) {
	title := strings.TrimSpace(req.Goal)
	if len(title) > 72 {
		title = title[:72] + "..."
	}
	req.PreSetSubtasks = []engine.SubtaskSpec{{ID: "direct", Title: title, Prompt: req.Goal}}
	req.SkipSynthesis = true
	req.MaxParallel = 1
}
