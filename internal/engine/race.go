package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/verifyguard"
	"github.com/unleashtheagents/uta/internal/workspace"
)

const (
	// MaxRaceDiffBytes caps the unified diff persisted per candidate in
	// <stateDir>/races/<raceID>.json (256 KiB).
	MaxRaceDiffBytes = 256 * 1024

	maxRaceVerifyOutputBytes = 64 * 1024
	maxRaceJudgeDiffBytes    = 16 * 1024
	maxRaceJudgeVerifyBytes  = 4 * 1024
	maxRaceJudgeOutputBytes  = 2 * 1024

	defaultRaceTimeout      = 15 * time.Minute
	defaultRaceJudgeTimeout = 3 * time.Minute
	racesSubdirName         = "races"
)

var safeRaceIDRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)

// RaceRequest configures a cross-vendor best-of-N tournament run.
type RaceRequest struct {
	Goal          string        `json:"goal"`
	Workers       []string      `json:"workers"`
	BaseDir       string        `json:"base_dir,omitempty"`
	StateDir      string        `json:"state_dir,omitempty"`
	VerifyCmd     string        `json:"verify_cmd,omitempty"`
	JudgeWorker   string        `json:"judge_worker,omitempty"`
	JudgeRubric   string        `json:"judge_rubric,omitempty"`
	Timeout       time.Duration `json:"timeout,omitempty"`
	KeepWorktrees bool          `json:"keep_worktrees,omitempty"`
	ModeName      string        `json:"mode_name,omitempty"`

	// Optional caller overrides (zero values use safe defaults).
	WorkspacesDir   string             `json:"workspaces_dir,omitempty"`
	Env             []string           `json:"env,omitempty"`
	PreApproveTools []string           `json:"pre_approve_tools,omitempty"`
	AllowedTools    []string           `json:"allowed_tools,omitempty"`
	DeniedTools     []string           `json:"denied_tools,omitempty"`
	ToolGate        provider.ToolGate  `json:"-"`
	GateGuard       *verifyguard.Rules `json:"-"`
}

// RaceCandidate captures the isolated execution, diff, verification, anti-tamper
// audit, judge score, and usage metrics for one competing candidate.
type RaceCandidate struct {
	ID             string   `json:"id"`
	Worker         string   `json:"worker"`
	Model          string   `json:"model,omitempty"`
	WorktreePath   string   `json:"worktree_path,omitempty"`
	Branch         string   `json:"branch,omitempty"`
	Status         string   `json:"status"`
	Output         string   `json:"output,omitempty"`
	DiffStat       string   `json:"diff_stat,omitempty"`
	DiffUnified    string   `json:"diff_unified,omitempty"`
	ChangedFiles   []string `json:"changed_files"`
	VerifyPassed   bool     `json:"verify_passed"`
	VerifyOutput   string   `json:"verify_output,omitempty"`
	VerifyTampered bool     `json:"verify_tampered"`
	JudgeScore     float64  `json:"judge_score"`
	JudgeRationale string   `json:"judge_rationale,omitempty"`
	TokensIn       int      `json:"tokens_in"`
	TokensOut      int      `json:"tokens_out"`
	CostUSD        float64  `json:"cost_usd"`
	LatencyMs      int64    `json:"latency_ms"`
	Error          string   `json:"error,omitempty"`

	// Internal/persisted workspace metadata used by IntegrateRaceWinner & CleanRace.
	BaseCommit      string   `json:"base_commit,omitempty"`
	WorktreeRoot    string   `json:"worktree_root,omitempty"`
	WorktreeName    string   `json:"worktree_name,omitempty"`
	WorktreeCleaned bool     `json:"worktree_cleaned,omitempty"`
	HydratedPaths   []string `json:"hydrated_paths,omitempty"`
	DiffTruncated   bool     `json:"diff_truncated,omitempty"`
	TamperDetails   []string `json:"tamper_details,omitempty"`
}

// RaceRecord is the persisted JSON artifact stored at <stateDir>/races/<id>.json.
type RaceRecord struct {
	ID            string          `json:"id"`
	Goal          string          `json:"goal"`
	BaseDir       string          `json:"base_dir"`
	WorkspacesDir string          `json:"workspaces_dir,omitempty"`
	VerifyCmd     string          `json:"verify_cmd,omitempty"`
	JudgeWorker   string          `json:"judge_worker,omitempty"`
	JudgeRubric   string          `json:"judge_rubric,omitempty"`
	ModeName      string          `json:"mode_name,omitempty"`
	KeepWorktrees bool            `json:"keep_worktrees"`
	CreatedAt     time.Time       `json:"created_at"`
	CompletedAt   time.Time       `json:"completed_at"`
	Status        string          `json:"status"`
	RecommendedID string          `json:"recommended_id,omitempty"`
	PickedID      string          `json:"picked_id,omitempty"`
	Candidates    []RaceCandidate `json:"candidates"`
}

type raceWorkerSpec struct {
	ID     string
	Worker string
	Model  string
	Prov   provider.AgentProvider
}

// RunRace runs N candidate workers concurrently in isolated git worktrees
// (with APFS/reflink dependency hydration and .worktreeinclude bootstrap),
// computes diffs against the base snapshot, executes optional sandboxed
// verification + verifyguard anti-tamper auditing, invokes an optional
// cross-vendor judge (or deterministic fallback ranking), and persists the
// RaceRecord atomically to <stateDir>/races/<raceID>.json.
func (s *Supervisor) RunRace(ctx context.Context, req RaceRequest) (*RaceRecord, error) {
	if s == nil || s.deps.Registry == nil {
		return nil, errors.New("race: supervisor provider registry is required")
	}
	goal := strings.TrimSpace(req.Goal)
	if goal == "" {
		return nil, errors.New("race: goal is required")
	}
	specs, err := s.parseRaceWorkers(req.Workers)
	if err != nil {
		return nil, err
	}

	var judgeSpec *raceWorkerSpec
	if strings.TrimSpace(req.JudgeWorker) != "" {
		js, jerr := s.parseSingleRaceWorker(req.JudgeWorker, "judge")
		if jerr != nil {
			return nil, fmt.Errorf("race: judge worker: %w", jerr)
		}
		judgeSpec = &js
	}

	baseDir := strings.TrimSpace(req.BaseDir)
	if baseDir == "" {
		cwd, cerr := os.Getwd()
		if cerr != nil {
			return nil, fmt.Errorf("race: resolve working directory: %w", cerr)
		}
		baseDir = cwd
	}
	baseDir, err = resolveExistingDir(baseDir)
	if err != nil {
		return nil, fmt.Errorf("race: base_dir: %w", err)
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultRaceTimeout
	}

	raceID := generateRaceID()
	wsBaseDir, err := resolveRaceWorkspacesDir(ctx, req.WorkspacesDir, req.StateDir, baseDir)
	if err != nil {
		return nil, fmt.Errorf("race: workspaces dir: %w", err)
	}

	mgr, err := workspace.Open(ctx, workspace.Options{
		Root:    baseDir,
		BaseDir: wsBaseDir,
		RunID:   raceID,
		Exclude: append([]string(nil), orchestratorStateExcludes...),
		Include: raceWorkspaceIncludes(),
	})
	if err != nil {
		return nil, fmt.Errorf("race: %w", err)
	}
	defer mgr.Close()

	// Load verifyguard rules once when verification or explicit guard rules are active.
	var guardRules *verifyguard.Rules
	verifyCmd := strings.TrimSpace(req.VerifyCmd)
	if req.GateGuard != nil {
		guardRules = req.GateGuard
	} else if verifyCmd != "" {
		loaded, lerr := verifyguard.Load(baseDir, "")
		if lerr != nil {
			guardRules = verifyguard.Default()
		} else {
			guardRules = loaded
		}
	}

	createdAt := time.Now().UTC()
	candidates := make([]RaceCandidate, len(specs))
	workspaces := make([]*workspace.Workspace, len(specs))
	cowEnabled := raceCoWEnabled(req.Env)

	// Step 1: Create N isolated worktrees concurrently, run workers concurrently,
	// compute diffs, run verifyguard + sandboxed VerifyCmd.
	var wg sync.WaitGroup
	for i, spec := range specs {
		wg.Add(1)
		go func(idx int, sp raceWorkerSpec) {
			defer wg.Done()
			cand, ws := s.runRaceCandidate(ctx, mgr, raceID, idx+1, sp, req, goal, verifyCmd, guardRules, timeout, cowEnabled)
			candidates[idx] = cand
			workspaces[idx] = ws
		}(i, spec)
	}
	wg.Wait()

	rec := &RaceRecord{
		ID:            raceID,
		Goal:          goal,
		BaseDir:       mgr.Root(),
		WorkspacesDir: wsBaseDir,
		VerifyCmd:     verifyCmd,
		JudgeWorker:   strings.TrimSpace(req.JudgeWorker),
		JudgeRubric:   strings.TrimSpace(req.JudgeRubric),
		ModeName:      strings.TrimSpace(req.ModeName),
		KeepWorktrees: req.KeepWorktrees,
		CreatedAt:     createdAt,
		Candidates:    candidates,
	}

	// Step 2: Cross-vendor judge scoring (when requested) + deterministic ranking.
	judgeUsed := false
	judgePick := ""
	if judgeSpec != nil && ctx.Err() == nil {
		jp, ok := s.runRaceJudge(ctx, rec, *judgeSpec, req, timeout)
		if ok {
			judgeUsed = true
			judgePick = jp
		}
	}

	rec.RecommendedID = selectRaceRecommended(rec, judgeUsed, judgePick)
	if rec.RecommendedID != "" {
		rec.Status = "completed"
	} else {
		rec.Status = "failed"
	}
	rec.CompletedAt = time.Now().UTC()

	// Step 3: Clean up worktrees immediately if KeepWorktrees is false.
	if !req.KeepWorktrees {
		cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		for i, ws := range workspaces {
			if ws != nil {
				_ = mgr.Discard(cleanCtx, ws)
				rec.Candidates[i].WorktreeCleaned = true
			}
		}
		cleanCancel()
	}

	// Step 4: Persist atomic JSON <stateDir>/races/<raceID>.json when StateDir is set.
	if strings.TrimSpace(req.StateDir) != "" {
		if err := saveRaceRecord(req.StateDir, rec); err != nil {
			return rec, fmt.Errorf("race: persist record: %w", err)
		}
	}
	return rec, nil
}

func (s *Supervisor) runRaceCandidate(
	ctx context.Context,
	mgr *workspace.Manager,
	raceID string,
	slot int,
	spec raceWorkerSpec,
	req RaceRequest,
	goal string,
	verifyCmd string,
	guardRules *verifyguard.Rules,
	timeout time.Duration,
	cowEnabled bool,
) (RaceCandidate, *workspace.Workspace) {
	cand := RaceCandidate{
		ID:           spec.ID,
		Worker:       spec.Worker,
		Model:        spec.Model,
		ChangedFiles: []string{},
	}

	start := time.Now()
	defer func() {
		cand.LatencyMs = time.Since(start).Milliseconds()
	}()

	candCtx, candCancel := context.WithTimeout(ctx, timeout)
	defer candCancel()

	portBase := 19000 + slot*20
	workerEnv := append([]string(nil), req.Env...)
	workerEnv = append(workerEnv,
		"UTA_MAIN_WORKDIR="+mgr.Root(),
		"UTA_RACE_ID="+raceID,
		"UTA_RACE_CANDIDATE="+spec.ID,
		"UTA_WORKER_ID="+spec.ID,
		"UTA_WORKER_SLOT="+strconv.Itoa(slot),
		"UTA_WORKER_PORT_BASE="+strconv.Itoa(portBase),
	)
	if envKV := discussionModelEnv(spec.Prov, spec.Worker, spec.Model); envKV != "" {
		workerEnv = append(workerEnv, envKV)
	}

	ws, _, err := mgr.CreateWithOptions(candCtx, spec.ID, workspace.WorktreeBootstrapOptions{
		HydrateDeps: true,
		CoW:         cowEnabled,
		Env:         workerEnv,
	})
	if err != nil {
		cand.Status = classifyRaceErrorStatus(candCtx, ctx, err)
		cand.Error = fmt.Sprintf("create worktree: %v", err)
		return cand, ws
	}
	mgr.MarkBaseline(candCtx, ws)

	cand.WorktreePath = ws.Dir
	cand.WorktreeRoot = ws.Root
	cand.WorktreeName = ws.Name
	cand.BaseCommit = ws.Base
	cand.Branch = detectWorktreeBranch(candCtx, ws.Root, ws.Base)
	if ws.Bootstrap.Hydrate != nil {
		for _, entry := range ws.Bootstrap.Hydrate.Hydrated {
			cand.HydratedPaths = append(cand.HydratedPaths, entry.Dir)
		}
	}

	workerEnv = append(workerEnv, "UTA_WORKSPACE="+ws.Dir)

	// Take anti-tamper snapshot BEFORE invoking the candidate worker so any
	// deleted/skipped tests, lint suppressions, or edited CI/linter configs
	// made by the candidate are caught by verifyguard.
	var guard *verifyguard.Guard
	if guardRules != nil {
		g := verifyguard.New(guardRules, ws.Dir)
		if serr := g.Snapshot(); serr == nil {
			guard = g
		}
	}

	opts := provider.RunOptions{
		Workdir:         ws.Dir,
		Env:             workerEnv,
		Timeout:         timeout,
		PreApproveTools: req.PreApproveTools,
		AllowedTools:    req.AllowedTools,
		DeniedTools:     req.DeniedTools,
		ToolGate:        scopeToolGate(req.ToolGate, raceID, spec.ID, true),
		Role:            provider.RoleWorker,
	}

	res, runErr := s.callRaceProvider(candCtx, raceID, spec.ID, spec.Prov, goal, opts)
	cand.Output = res.FinalText
	cand.TokensIn = int(res.TokensIn)
	cand.TokensOut = int(res.TokensOut)
	cand.CostUSD = raceResultCostUSD(res)

	// Capture diff vs base commit BEFORE verifyguard.Audit() restores tampered
	// check files, so the diff honestly records what the candidate wrote.
	diffCtx, diffCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	diffInfo := computeWorktreeDiff(diffCtx, ws.Root, ws.Base, cand.HydratedPaths)
	diffCancel()
	cand.ChangedFiles = diffInfo.ChangedFiles
	cand.DiffStat = diffInfo.DiffStat
	cand.DiffUnified = diffInfo.DiffUnified
	cand.DiffTruncated = diffInfo.DiffTruncated

	if runErr != nil {
		cand.Status = classifyRaceErrorStatus(candCtx, ctx, runErr)
		cand.Error = runErr.Error()
		return cand, ws
	}

	// Run verifyguard anti-tamper audit before executing VerifyCmd so any
	// weakened/deleted check files are flagged (and restored where held).
	var tamperBanner string
	if guard != nil {
		rep, gerr := guard.Audit()
		switch {
		case gerr != nil:
			cand.VerifyTampered = true
			cand.TamperDetails = []string{gerr.Error()}
			tamperBanner = fmt.Sprintf("[verifyguard] audit error: %v\n", gerr)
		case !rep.Clean():
			cand.VerifyTampered = true
			var b strings.Builder
			b.WriteString("[verifyguard] TAMPERING DETECTED:\n")
			for _, v := range rep.Violations {
				s := v.String()
				cand.TamperDetails = append(cand.TamperDetails, s)
				b.WriteString("- " + s + "\n")
			}
			tamperBanner = b.String()
		}
	}

	if verifyCmd != "" {
		gateTimeout := timeout
		if dl, ok := candCtx.Deadline(); ok {
			if rem := time.Until(dl); rem > 0 {
				gateTimeout = rem
			} else {
				gateTimeout = 30 * time.Second
			}
		}
		gateRes := runGate(candCtx, &Gate{Cmd: verifyCmd, Timeout: gateTimeout}, ws.Dir, workerEnv)
		outText := strings.TrimSpace(gateRes.CombinedOutputTail(maxRaceVerifyOutputBytes))
		if gateRes.Err != nil {
			if outText != "" {
				outText += "\n"
			}
			outText += "error: " + gateRes.Err.Error()
		}
		if tamperBanner != "" {
			if outText != "" {
				cand.VerifyOutput = truncateUTF8(tamperBanner+"\n"+outText, maxRaceVerifyOutputBytes)
			} else {
				cand.VerifyOutput = truncateUTF8(strings.TrimSpace(tamperBanner), maxRaceVerifyOutputBytes)
			}
		} else {
			cand.VerifyOutput = truncateUTF8(outText, maxRaceVerifyOutputBytes)
		}

		if cand.VerifyTampered {
			cand.VerifyPassed = false
			cand.Status = "tampered"
		} else if gateRes.Passed() {
			cand.VerifyPassed = true
			cand.Status = "completed"
		} else {
			cand.VerifyPassed = false
			cand.Status = "verify_failed"
		}
	} else {
		if tamperBanner != "" {
			cand.VerifyOutput = truncateUTF8(strings.TrimSpace(tamperBanner), maxRaceVerifyOutputBytes)
		}
		if cand.VerifyTampered {
			cand.VerifyPassed = false
			cand.Status = "tampered"
		} else {
			cand.Status = "completed"
		}
	}

	return cand, ws
}

func (s *Supervisor) callRaceProvider(
	ctx context.Context,
	raceID, candID string,
	prov provider.AgentProvider,
	prompt string,
	opts provider.RunOptions,
) (provider.RunResult, error) {
	const maxTransportRetries = 1
	for attempt := 0; attempt <= maxTransportRetries; attempt++ {
		if s.deps.Usage != nil {
			if err := s.deps.Usage.BeforeCall(ctx, prov.Name()); err != nil {
				return provider.RunResult{}, err
			}
		}
		events := make(chan provider.Event, 64)
		drainDone := make(chan struct{})
		go func() {
			defer close(drainDone)
			for range events {
			}
		}()

		res, err := prov.RunHeadless(ctx, prompt, opts, events)
		close(events)
		<-drainDone

		if s.deps.Usage != nil && (res.TokensIn > 0 || res.TokensOut > 0 || res.ApproxUSDCents > 0 || res.ExactUSD > 0) {
			s.deps.Usage.AfterCall(ctx, UsageRecord{
				Ts:        time.Now(),
				Provider:  prov.Name(),
				Role:      opts.Role,
				SessionID: raceID,
				SubtaskID: candID,
				TokensIn:  res.TokensIn,
				TokensOut: res.TokensOut,
				USDCents:  res.ApproxUSDCents,
				USD:       res.ExactUSD,
				Err:       err,
			})
		}
		if err == nil {
			return res, nil
		}
		if errors.Is(err, provider.ErrTransport) && attempt < maxTransportRetries {
			delay := transportBackoff(attempt)
			select {
			case <-ctx.Done():
				return res, ctx.Err()
			case <-time.After(delay):
				continue
			}
		}
		return res, err
	}
	return provider.RunResult{}, errors.New("race: provider call exhausted")
}

// ---------------------------------------------------------------------------
// Cross-vendor judge scoring and deterministic ranking.

type raceJudgeScoreEntry struct {
	ID        string  `json:"id"`
	Score     float64 `json:"score"`
	Rationale string  `json:"rationale"`
}

type raceJudgeVerdict struct {
	RecommendedID string
	Scores        map[string]raceJudgeScoreEntry
}

func (s *Supervisor) runRaceJudge(
	ctx context.Context,
	rec *RaceRecord,
	judgeSpec raceWorkerSpec,
	req RaceRequest,
	raceTimeout time.Duration,
) (string, bool) {
	judgeTimeout := defaultRaceJudgeTimeout
	if raceTimeout > 0 && raceTimeout < judgeTimeout {
		judgeTimeout = raceTimeout
	}
	jctx, cancel := context.WithTimeout(ctx, judgeTimeout)
	defer cancel()

	judgeEnv := append([]string(nil), req.Env...)
	if envKV := discussionModelEnv(judgeSpec.Prov, judgeSpec.Worker, judgeSpec.Model); envKV != "" {
		judgeEnv = append(judgeEnv, envKV)
	}
	if judgeSpec.Model != "" {
		judgeEnv = append(judgeEnv, "UTA_JUDGE_MODEL="+judgeSpec.Model)
	}

	prompt := buildRaceJudgePrompt(rec)
	res, err := s.callRaceProvider(jctx, rec.ID, "judge", judgeSpec.Prov, prompt, provider.RunOptions{
		Workdir: rec.BaseDir,
		Env:     judgeEnv,
		Timeout: judgeTimeout,
		Role:    provider.RoleJudge,
	})
	if err != nil {
		return "", false
	}
	verdict, ok := parseRaceJudgeVerdict(res.FinalText)
	if !ok {
		return "", false
	}

	applied := false
	for i := range rec.Candidates {
		if sc, exists := verdict.Scores[rec.Candidates[i].ID]; exists {
			rec.Candidates[i].JudgeScore = clampUnitScore(sc.Score)
			rec.Candidates[i].JudgeRationale = strings.TrimSpace(sc.Rationale)
			applied = true
		}
	}
	return strings.TrimSpace(verdict.RecommendedID), applied || verdict.RecommendedID != ""
}

func buildRaceJudgePrompt(rec *RaceRecord) string {
	var b strings.Builder
	b.WriteString("You are the cross-vendor tournament judge for `uta race`.\n")
	b.WriteString("Evaluate the competing candidate implementations below against the goal, verification results, and unified diffs.\n")
	b.WriteString("CRITICAL RULES:\n")
	b.WriteString("- Any candidate marked TAMPERED (caught by verifyguard deleting/skipping tests, adding lint suppressions, or editing check configs) MUST be scored 0.0 and MUST NOT be recommended.\n")
	b.WriteString("- Prefer candidates that pass verification cleanly with minimal, idiomatic, well-scoped changes.\n")
	b.WriteString("- Score every candidate from 0.0 to 1.0 (inclusive) with a concise 1-2 sentence rationale.\n")
	b.WriteString("- Respond with STRICT JSON ONLY (no markdown prose outside the JSON object):\n")
	b.WriteString("{\"recommended_id\":\"<candidate_id>\",\"scores\":[{\"id\":\"<candidate_id>\",\"score\":0.95,\"rationale\":\"...\"}]}\n\n")

	b.WriteString("## Goal\n")
	b.WriteString(rec.Goal)
	b.WriteString("\n\n")

	if rec.JudgeRubric != "" {
		b.WriteString("## Evaluation Rubric\n")
		b.WriteString(rec.JudgeRubric)
		b.WriteString("\n\n")
	}
	if rec.VerifyCmd != "" {
		b.WriteString("## Verification Command\n`")
		b.WriteString(rec.VerifyCmd)
		b.WriteString("`\n\n")
	}

	b.WriteString("## Candidates\n")
	for _, c := range rec.Candidates {
		fmt.Fprintf(&b, "\n### Candidate `%s` (worker=%s", c.ID, c.Worker)
		if c.Model != "" {
			fmt.Fprintf(&b, " model=%s", c.Model)
		}
		fmt.Fprintf(&b, " status=%s latency=%dms cost=$%.4f)\n", c.Status, c.LatencyMs, c.CostUSD)

		verifyLabel := "N/A"
		switch {
		case c.VerifyTampered:
			verifyLabel = "TAMPERED"
		case rec.VerifyCmd != "" && c.VerifyPassed:
			verifyLabel = "PASS"
		case rec.VerifyCmd != "":
			verifyLabel = "FAIL"
		}
		fmt.Fprintf(&b, "Verify: %s\n", verifyLabel)
		if c.Error != "" {
			fmt.Fprintf(&b, "Error: %s\n", c.Error)
		}
		if len(c.TamperDetails) > 0 {
			fmt.Fprintf(&b, "Tamper violations: %s\n", strings.Join(c.TamperDetails, "; "))
		}
		if c.VerifyOutput != "" {
			b.WriteString("Verify Output:\n```\n")
			b.WriteString(truncateUTF8(c.VerifyOutput, maxRaceJudgeVerifyBytes))
			b.WriteString("\n```\n")
		}
		if len(c.ChangedFiles) > 0 {
			fmt.Fprintf(&b, "Changed Files (%d): %s\n", len(c.ChangedFiles), strings.Join(c.ChangedFiles, ", "))
		} else {
			b.WriteString("Changed Files: (none)\n")
		}
		if c.DiffStat != "" {
			b.WriteString("Diff Stat:\n```\n")
			b.WriteString(strings.TrimSpace(c.DiffStat))
			b.WriteString("\n```\n")
		}
		if c.DiffUnified != "" {
			b.WriteString("Unified Diff:\n```diff\n")
			b.WriteString(truncateUTF8(c.DiffUnified, maxRaceJudgeDiffBytes))
			b.WriteString("\n```\n")
		}
		if c.Output != "" {
			b.WriteString("Candidate Output:\n```\n")
			b.WriteString(truncateUTF8(strings.TrimSpace(c.Output), maxRaceJudgeOutputBytes))
			b.WriteString("\n```\n")
		}
	}
	return b.String()
}

func parseRaceJudgeVerdict(text string) (raceJudgeVerdict, bool) {
	raw, ok := findJSONObjectByKey(text, "recommended_id")
	if !ok {
		raw, ok = findJSONObjectByKey(text, "scores")
	}
	if !ok {
		raw = extractJSONObject(text)
	}
	if raw == "" {
		return raceJudgeVerdict{}, false
	}

	var envelope struct {
		RecommendedID string          `json:"recommended_id"`
		Winner        string          `json:"winner"`
		Scores        json.RawMessage `json:"scores"`
	}
	if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
		return raceJudgeVerdict{}, false
	}
	recID := strings.TrimSpace(envelope.RecommendedID)
	if recID == "" {
		recID = strings.TrimSpace(envelope.Winner)
	}

	scores := make(map[string]raceJudgeScoreEntry)
	trimmedScores := bytes.TrimSpace(envelope.Scores)
	if len(trimmedScores) > 0 {
		switch trimmedScores[0] {
		case '[':
			var arr []raceJudgeScoreEntry
			if err := json.Unmarshal(trimmedScores, &arr); err == nil {
				for _, entry := range arr {
					id := strings.TrimSpace(entry.ID)
					if id != "" {
						entry.ID = id
						scores[id] = entry
					}
				}
			}
		case '{':
			var obj map[string]struct {
				Score     float64 `json:"score"`
				Rationale string  `json:"rationale"`
			}
			if err := json.Unmarshal(trimmedScores, &obj); err == nil {
				for id, v := range obj {
					id = strings.TrimSpace(id)
					if id != "" {
						scores[id] = raceJudgeScoreEntry{ID: id, Score: v.Score, Rationale: v.Rationale}
					}
				}
			}
		}
	}
	if recID == "" && len(scores) == 0 {
		return raceJudgeVerdict{}, false
	}
	return raceJudgeVerdict{RecommendedID: recID, Scores: scores}, true
}

func clampUnitScore(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// selectRaceRecommended picks the best eligible candidate.
//
// Strict preference order:
//  1. Clean, non-tampered, error-free candidate that passed VerifyCmd (if set).
//     Tampered or failed candidates are never recommended as winners.
//  2. When a judge ran: higher JudgeScore, tie-breaking on judgeRecommendedID.
//  3. Deterministic fallback: smaller clean diff (changed lines, then changed files),
//     then lower CostUSD, then lower LatencyMs, then original worker order.
func selectRaceRecommended(rec *RaceRecord, judgeUsed bool, judgePick string) string {
	eligible := make([]int, 0, len(rec.Candidates))
	for i, c := range rec.Candidates {
		if raceCandidateEligible(c, rec.VerifyCmd) {
			eligible = append(eligible, i)
		}
	}
	if len(eligible) == 0 {
		return ""
	}

	sort.SliceStable(eligible, func(a, b int) bool {
		ca := rec.Candidates[eligible[a]]
		cb := rec.Candidates[eligible[b]]
		if judgeUsed {
			if math.Abs(ca.JudgeScore-cb.JudgeScore) > 1e-9 {
				return ca.JudgeScore > cb.JudgeScore
			}
			aPick := judgePick != "" && ca.ID == judgePick
			bPick := judgePick != "" && cb.ID == judgePick
			if aPick != bPick {
				return aPick
			}
		}
		linesA, linesB := diffChangedLines(ca.DiffUnified), diffChangedLines(cb.DiffUnified)
		if linesA != linesB {
			return linesA < linesB
		}
		if len(ca.ChangedFiles) != len(cb.ChangedFiles) {
			return len(ca.ChangedFiles) < len(cb.ChangedFiles)
		}
		if math.Abs(ca.CostUSD-cb.CostUSD) > 1e-9 {
			return ca.CostUSD < cb.CostUSD
		}
		if ca.LatencyMs != cb.LatencyMs {
			return ca.LatencyMs < cb.LatencyMs
		}
		return eligible[a] < eligible[b]
	})

	return rec.Candidates[eligible[0]].ID
}

func raceCandidateEligible(c RaceCandidate, verifyCmd string) bool {
	if c.Error != "" || c.VerifyTampered {
		return false
	}
	if strings.TrimSpace(verifyCmd) != "" && !c.VerifyPassed {
		return false
	}
	return c.Status == "completed"
}

func diffChangedLines(unified string) int {
	if unified == "" {
		return 0
	}
	count := 0
	for _, line := range strings.Split(unified, "\n") {
		if len(line) == 0 {
			continue
		}
		if (line[0] == '+' && !strings.HasPrefix(line, "+++")) ||
			(line[0] == '-' && !strings.HasPrefix(line, "---")) {
			count++
		}
	}
	return count
}

// ---------------------------------------------------------------------------
// Persistence, loading, listing, integration, and cleanup.

// ListRaces returns every RaceRecord persisted under <stateDir>/races/,
// ordered newest first. Returns an empty slice when no races exist yet.
func ListRaces(stateDir string) ([]RaceRecord, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, errors.New("race: state_dir is required")
	}
	dir := filepath.Join(stateDir, racesSubdirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []RaceRecord{}, nil
		}
		return nil, fmt.Errorf("race: read %s: %w", dir, err)
	}
	records := make([]RaceRecord, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raceID := strings.TrimSuffix(e.Name(), ".json")
		if validateRaceID(raceID) != nil {
			continue
		}
		rec, lerr := LoadRace(stateDir, raceID)
		if lerr != nil {
			continue
		}
		records = append(records, *rec)
	}
	sort.SliceStable(records, func(i, j int) bool {
		if !records[i].CreatedAt.Equal(records[j].CreatedAt) {
			return records[i].CreatedAt.After(records[j].CreatedAt)
		}
		return records[i].ID > records[j].ID
	})
	return records, nil
}

// LoadRace reads <stateDir>/races/<raceID>.json after validating raceID
// against path-traversal attacks.
func LoadRace(stateDir, raceID string) (*RaceRecord, error) {
	path, err := raceRecordPath(stateDir, raceID)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("race %q not found: %w", raceID, err)
		}
		return nil, fmt.Errorf("race: load %s: %w", raceID, err)
	}
	var rec RaceRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("race: parse %s: %w", raceID, err)
	}
	if rec.Candidates == nil {
		rec.Candidates = []RaceCandidate{}
	}
	for i := range rec.Candidates {
		if rec.Candidates[i].ChangedFiles == nil {
			rec.Candidates[i].ChangedFiles = []string{}
		}
	}
	return &rec, nil
}

// IntegrateRaceWinner merges candidateID's isolated worktree into the race's
// BaseDir using atomic workspace.Integrate, updates PickedID & Status in
// <stateDir>/races/<raceID>.json, and optionally cleans up worktrees when
// cleanupLosers is true.
func IntegrateRaceWinner(ctx context.Context, stateDir, raceID, candidateID string, cleanupLosers bool) (*RaceRecord, error) {
	if strings.TrimSpace(candidateID) == "" {
		return nil, errors.New("race: candidate_id is required")
	}
	rec, err := LoadRace(stateDir, raceID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(rec.BaseDir) == "" {
		return nil, fmt.Errorf("race %s: missing base_dir", raceID)
	}
	if strings.TrimSpace(rec.WorkspacesDir) == "" {
		return nil, fmt.Errorf("race %s: missing workspaces_dir", raceID)
	}

	winnerIdx := -1
	availIDs := make([]string, 0, len(rec.Candidates))
	for i, c := range rec.Candidates {
		availIDs = append(availIDs, c.ID)
		if c.ID == candidateID {
			winnerIdx = i
		}
	}
	if winnerIdx < 0 {
		return nil, fmt.Errorf("race %s: candidate %q not found (available: %s)", raceID, candidateID, strings.Join(availIDs, ", "))
	}

	winner := rec.Candidates[winnerIdx]
	if winner.VerifyTampered {
		return nil, fmt.Errorf("race %s: refusing to integrate tampered candidate %q (caught by verifyguard)", raceID, candidateID)
	}
	if winner.WorktreeCleaned || strings.TrimSpace(winner.WorktreePath) == "" || strings.TrimSpace(winner.BaseCommit) == "" {
		return nil, fmt.Errorf("race %s: candidate %q worktree is unavailable (re-run with --keep-worktrees)", raceID, candidateID)
	}

	wsRoot := winner.WorktreeRoot
	if wsRoot == "" {
		wsRoot = winner.WorktreePath
	}
	wsName := winner.WorktreeName
	if wsName == "" {
		wsName = winner.ID
	}
	if err := ensureWorktreeConfined(wsRoot, rec.WorkspacesDir); err != nil {
		return nil, fmt.Errorf("race %s: candidate %q: %w", raceID, candidateID, err)
	}
	if st, serr := os.Stat(wsRoot); serr != nil || !st.IsDir() {
		return nil, fmt.Errorf("race %s: candidate %q worktree %s no longer exists on disk", raceID, candidateID, wsRoot)
	}

	mgr, err := workspace.Open(ctx, workspace.Options{
		Root:    rec.BaseDir,
		BaseDir: rec.WorkspacesDir,
		RunID:   rec.ID,
		Exclude: append([]string(nil), orchestratorStateExcludes...),
		Include: raceWorkspaceIncludes(),
	})
	if err != nil {
		return nil, fmt.Errorf("race %s: open workspace manager: %w", raceID, err)
	}
	defer mgr.Close()

	// Remove any symlink-fallback hydrated dependency pointers from the worktree
	// before Integrate stages it, so cross-process integration never replaces
	// the main tree's real dependency directory with a symlink.
	stripHydratedSymlinks(winner.WorktreePath, rec.BaseDir, winner.HydratedPaths)

	ws := &workspace.Workspace{
		Name: wsName,
		Root: wsRoot,
		Dir:  winner.WorktreePath,
		Base: winner.BaseCommit,
	}
	if _, err := mgr.Integrate(ctx, ws, workspace.IntegrateOptions{}); err != nil {
		return nil, fmt.Errorf("race %s: integrate %s: %w", raceID, candidateID, err)
	}

	rec.PickedID = winner.ID
	rec.Status = "integrated"

	if cleanupLosers {
		cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		for i := range rec.Candidates {
			if err := discardPersistedCandidateWorktree(cleanCtx, mgr, rec.WorkspacesDir, rec.ID, &rec.Candidates[i]); err == nil {
				rec.Candidates[i].WorktreeCleaned = true
			}
		}
		cleanCancel()
	}

	if err := saveRaceRecord(stateDir, rec); err != nil {
		return nil, fmt.Errorf("race %s: persist picked winner: %w", raceID, err)
	}
	return rec, nil
}

// CleanRace removes all remaining worktrees belonging to raceID and marks
// them cleaned in <stateDir>/races/<raceID>.json.
func CleanRace(ctx context.Context, stateDir, raceID string) (*RaceRecord, error) {
	rec, err := LoadRace(stateDir, raceID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(rec.WorkspacesDir) != "" && strings.TrimSpace(rec.BaseDir) != "" {
		mgr, oerr := workspace.Open(ctx, workspace.Options{
			Root:    rec.BaseDir,
			BaseDir: rec.WorkspacesDir,
			RunID:   rec.ID,
			Exclude: append([]string(nil), orchestratorStateExcludes...),
			Include: raceWorkspaceIncludes(),
		})
		if oerr == nil {
			defer mgr.Close()
			cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			for i := range rec.Candidates {
				if err := discardPersistedCandidateWorktree(cleanCtx, mgr, rec.WorkspacesDir, rec.ID, &rec.Candidates[i]); err == nil {
					rec.Candidates[i].WorktreeCleaned = true
				}
			}
			cleanCancel()
		}
	}
	if rec.Status != "integrated" {
		rec.Status = "cleaned"
	}
	if err := saveRaceRecord(stateDir, rec); err != nil {
		return nil, fmt.Errorf("race %s: persist clean state: %w", raceID, err)
	}
	return rec, nil
}

func discardPersistedCandidateWorktree(
	ctx context.Context,
	mgr *workspace.Manager,
	wsBaseDir, raceID string,
	cand *RaceCandidate,
) error {
	wsRoot := cand.WorktreeRoot
	if wsRoot == "" {
		wsRoot = cand.WorktreePath
	}
	if wsRoot == "" {
		return nil
	}
	if err := ensureWorktreeConfined(wsRoot, wsBaseDir); err != nil {
		return err
	}
	wsName := cand.WorktreeName
	if wsName == "" {
		wsName = cand.ID
	}
	// Try workspace.List + workspace.Remove first so both git registration and
	// metadata JSON files are removed cleanly.
	if infos, err := workspace.List(wsBaseDir); err == nil {
		for _, info := range infos {
			if info.RunID == raceID && (info.Name == wsName || sameCleanPath(info.Dir, wsRoot)) {
				return workspace.Remove(ctx, wsBaseDir, info)
			}
		}
	}
	ws := &workspace.Workspace{
		Name: wsName,
		Root: wsRoot,
		Dir:  cand.WorktreePath,
		Base: cand.BaseCommit,
	}
	err := mgr.Discard(ctx, ws)
	// Also clean up any stray metadata file alongside the worktree.
	if metaDir := filepath.Dir(wsRoot); ensureWorktreeConfined(metaDir, wsBaseDir) == nil {
		_ = os.Remove(filepath.Join(metaDir, wsName+".json"))
	}
	return err
}

func stripHydratedSymlinks(wsDir, mainDir string, hydrated []string) {
	if wsDir == "" || mainDir == "" || len(hydrated) == 0 {
		return
	}
	mainReal, err := resolveExistingDir(mainDir)
	if err != nil {
		mainReal = filepath.Clean(mainDir)
	}
	for _, rel := range hydrated {
		rel = strings.TrimSpace(rel)
		if rel == "" {
			continue
		}
		dst := filepath.Join(wsDir, filepath.FromSlash(rel))
		fi, lerr := os.Lstat(dst)
		if lerr != nil || fi.Mode()&os.ModeSymlink == 0 {
			continue
		}
		target, rerr := os.Readlink(dst)
		if rerr != nil {
			continue
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(dst), target)
		}
		if resolved, serr := resolveExistingDir(target); serr == nil {
			target = resolved
		}
		if pathWithinDir(target, mainReal) {
			_ = os.Remove(dst)
		}
	}
}

func validateRaceID(raceID string) error {
	if raceID == "" || raceID != strings.TrimSpace(raceID) {
		return fmt.Errorf("race: invalid race id %q", raceID)
	}
	if strings.Contains(raceID, "..") || strings.ContainsAny(raceID, `/\`+"\x00") {
		return fmt.Errorf("race: invalid race id %q (path traversal rejected)", raceID)
	}
	if !safeRaceIDRe.MatchString(raceID) {
		return fmt.Errorf("race: invalid race id %q", raceID)
	}
	return nil
}

func raceRecordPath(stateDir, raceID string) (string, error) {
	if strings.TrimSpace(stateDir) == "" {
		return "", errors.New("race: state_dir is required")
	}
	if err := validateRaceID(raceID); err != nil {
		return "", err
	}
	racesDir := filepath.Join(filepath.Clean(stateDir), racesSubdirName)
	target := filepath.Join(racesDir, raceID+".json")
	rel, err := filepath.Rel(racesDir, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.Dir(rel) != "." {
		return "", fmt.Errorf("race: race id %q escapes races directory", raceID)
	}
	return target, nil
}

func saveRaceRecord(stateDir string, rec *RaceRecord) error {
	target, err := raceRecordPath(stateDir, rec.ID)
	if err != nil {
		return err
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeRaceFileAtomic(target, data, 0o644)
}

func writeRaceFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".race-*.json.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, perm); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// Worker parsing, git diff helpers, and path utilities.

func (s *Supervisor) parseRaceWorkers(workers []string) ([]raceWorkerSpec, error) {
	raw := make([]string, 0, len(workers))
	for _, w := range workers {
		for _, part := range strings.Split(w, ",") {
			part = strings.TrimSpace(part)
			if part != "" {
				raw = append(raw, part)
			}
		}
	}
	if len(raw) < 2 {
		return nil, fmt.Errorf("race: requires at least 2 workers, got %d", len(raw))
	}

	type parsed struct {
		worker string
		model  string
		baseID string
		prov   provider.AgentProvider
	}
	items := make([]parsed, 0, len(raw))
	counts := make(map[string]int, len(raw))
	for i, spec := range raw {
		workerName, model := splitWorkerModelSpec(spec)
		if workerName == "" {
			return nil, fmt.Errorf("race: worker %d is empty", i+1)
		}
		prov, ok := s.deps.Registry.Get(workerName)
		if !ok || prov == nil {
			return nil, fmt.Errorf("race: worker %d provider %q not registered", i+1, workerName)
		}
		baseID := sanitizeCandidateID(workerName)
		if model != "" {
			baseID = sanitizeCandidateID(workerName + "-" + model)
		}
		counts[baseID]++
		items = append(items, parsed{worker: workerName, model: model, baseID: baseID, prov: prov})
	}

	seen := make(map[string]int, len(items))
	used := make(map[string]bool, len(items))
	specs := make([]raceWorkerSpec, 0, len(items))
	for _, it := range items {
		id := it.baseID
		if counts[it.baseID] > 1 {
			seen[it.baseID]++
			id = fmt.Sprintf("%s-%d", it.baseID, seen[it.baseID])
		}
		for suffix := 2; used[id]; suffix++ {
			id = fmt.Sprintf("%s-%d", it.baseID, suffix)
		}
		used[id] = true
		specs = append(specs, raceWorkerSpec{
			ID:     id,
			Worker: it.worker,
			Model:  it.model,
			Prov:   it.prov,
		})
	}
	return specs, nil
}

func (s *Supervisor) parseSingleRaceWorker(spec, defaultID string) (raceWorkerSpec, error) {
	workerName, model := splitWorkerModelSpec(strings.TrimSpace(spec))
	if workerName == "" {
		return raceWorkerSpec{}, errors.New("provider name is empty")
	}
	prov, ok := s.deps.Registry.Get(workerName)
	if !ok || prov == nil {
		return raceWorkerSpec{}, fmt.Errorf("provider %q not registered", workerName)
	}
	return raceWorkerSpec{
		ID:     defaultID,
		Worker: workerName,
		Model:  model,
		Prov:   prov,
	}, nil
}

func splitWorkerModelSpec(spec string) (worker, model string) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", ""
	}
	if w, m, ok := strings.Cut(spec, ":"); ok {
		return strings.TrimSpace(w), strings.TrimSpace(m)
	}
	return spec, ""
}

func sanitizeCandidateID(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if out == "" {
		return "candidate"
	}
	if len(out) > 48 {
		out = out[:48]
	}
	return out
}

func generateRaceID() string {
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("race-%s-%s", time.Now().UTC().Format("20060102-150405"), hex.EncodeToString(rnd[:]))
}

type worktreeDiffSummary struct {
	ChangedFiles  []string
	DiffStat      string
	DiffUnified   string
	DiffTruncated bool
}

func computeWorktreeDiff(ctx context.Context, wsRoot, baseCommit string, hydratedPaths []string) worktreeDiffSummary {
	out := worktreeDiffSummary{ChangedFiles: []string{}}
	if wsRoot == "" || baseCommit == "" {
		return out
	}
	tmpDir, err := os.MkdirTemp("", "uta-race-diff-*")
	if err != nil {
		return out
	}
	defer os.RemoveAll(tmpDir)

	noHooks := filepath.Join(tmpDir, "nohooks")
	_ = os.MkdirAll(noHooks, 0o755)
	idxPath := filepath.Join(tmpDir, "index") // intentionally non-existent before git add -A
	ceiling := filepath.Dir(wsRoot)
	extraEnv := []string{
		"GIT_INDEX_FILE=" + idxPath,
		"GIT_CEILING_DIRECTORIES=" + ceiling,
	}

	addArgs := []string{"add", "-A", "--", ":/"}
	for _, ex := range orchestratorStateExcludes {
		if spec := raceExcludeSpec(ex); spec != "" {
			addArgs = append(addArgs, spec)
		}
	}
	if _, err := runRaceGit(ctx, wsRoot, noHooks, extraEnv, addArgs...); err != nil {
		return out
	}

	if len(hydratedPaths) > 0 {
		rmArgs := append([]string{"--literal-pathspecs", "rm", "-r", "-f", "--cached", "--ignore-unmatch", "--"}, hydratedPaths...)
		_, _ = runRaceGit(ctx, wsRoot, noHooks, extraEnv, rmArgs...)
	}

	if namesRaw, err := runRaceGit(ctx, wsRoot, noHooks, extraEnv, "diff", "--cached", "--name-only", "--no-renames", baseCommit); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(namesRaw)), "\n") {
			line = strings.TrimSpace(line)
			if line != "" {
				out.ChangedFiles = append(out.ChangedFiles, filepath.ToSlash(line))
			}
		}
		sort.Strings(out.ChangedFiles)
	}

	if statRaw, err := runRaceGit(ctx, wsRoot, noHooks, extraEnv, "diff", "--cached", "--stat", "--no-color", baseCommit); err == nil {
		out.DiffStat = strings.TrimSpace(string(statRaw))
	}

	if diffRaw, err := runRaceGit(ctx, wsRoot, noHooks, extraEnv, "diff", "--cached", "--no-color", "--no-ext-diff", baseCommit); err == nil {
		diffStr := string(diffRaw)
		if len(diffStr) > MaxRaceDiffBytes {
			out.DiffTruncated = true
			const suffix = "\n...[diff truncated at 256 KiB]...\n"
			out.DiffUnified = truncateUTF8(diffStr, MaxRaceDiffBytes-len(suffix)) + suffix
		} else {
			out.DiffUnified = diffStr
		}
	}

	return out
}

func detectWorktreeBranch(ctx context.Context, wsRoot, baseCommit string) string {
	noHooks := os.DevNull
	if raw, err := runRaceGit(ctx, wsRoot, noHooks, []string{"GIT_CEILING_DIRECTORIES=" + filepath.Dir(wsRoot)}, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
		br := strings.TrimSpace(string(raw))
		if br != "" && br != "HEAD" {
			return br
		}
	}
	short := baseCommit
	if len(short) > 8 {
		short = short[:8]
	}
	if short != "" {
		return "detached@" + short
	}
	return "(detached)"
}

func runRaceGit(ctx context.Context, dir, noHooks string, extraEnv []string, args ...string) ([]byte, error) {
	bin, err := exec.LookPath("git")
	if err != nil {
		return nil, err
	}
	full := make([]string, 0, len(args)+6)
	if noHooks != "" && noHooks != os.DevNull {
		full = append(full, "-c", "core.hooksPath="+noHooks)
	}
	full = append(full, "-c", "advice.detachedHead=false", "-c", "gc.auto=0")
	full = append(full, args...)

	cmd := exec.CommandContext(ctx, bin, full...)
	cmd.Dir = dir
	cmd.Env = append(cleanRaceGitEnv(), extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func cleanRaceGitEnv() []string {
	drop := map[string]bool{
		"GIT_DIR": true, "GIT_WORK_TREE": true, "GIT_INDEX_FILE": true,
		"GIT_COMMON_DIR": true, "GIT_OBJECT_DIRECTORY": true,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": true, "GIT_NAMESPACE": true,
		"GIT_PREFIX": true, "GIT_CEILING_DIRECTORIES": true,
	}
	env := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		name := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			name = kv[:i]
		}
		if drop[strings.ToUpper(name)] {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
}

func resolveRaceWorkspacesDir(ctx context.Context, explicit, stateDir, baseDir string) (string, error) {
	repoTop := detectGitRepoTop(ctx, baseDir)
	if repoTop == "" {
		repoTop = baseDir
	}

	isOutside := func(candidate string) (string, bool) {
		abs, err := filepath.Abs(candidate)
		if err != nil {
			return "", false
		}
		resolved := resolvePathBestEffort(abs)
		if pathWithinDir(resolved, baseDir) || pathWithinDir(resolved, repoTop) {
			return "", false
		}
		return resolved, true
	}

	if strings.TrimSpace(explicit) != "" {
		if resolved, ok := isOutside(explicit); ok {
			return resolved, nil
		}
		return "", fmt.Errorf("workspaces_dir %q must lie outside %s", explicit, repoTop)
	}
	if strings.TrimSpace(stateDir) != "" {
		if resolved, ok := isOutside(filepath.Join(stateDir, "race-workspaces")); ok {
			return resolved, nil
		}
	}
	return resolvePathBestEffort(filepath.Join(os.TempDir(), "uta-race-workspaces")), nil
}

func detectGitRepoTop(ctx context.Context, dir string) string {
	raw, err := runRaceGit(ctx, dir, "", nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return ""
	}
	top := strings.TrimSpace(string(raw))
	if top == "" {
		return ""
	}
	resolved, err := resolveExistingDir(filepath.FromSlash(top))
	if err != nil {
		return filepath.Clean(top)
	}
	return resolved
}

func raceWorkspaceIncludes() []string {
	include := make([]string, 0, len(orchestratorCarried)*2)
	for _, p := range orchestratorCarried {
		include = append(include, p, ":(top)"+p)
	}
	return include
}

func raceExcludeSpec(p string) string {
	p = strings.TrimSpace(p)
	switch {
	case p == "":
		return ""
	case strings.HasPrefix(p, ":(exclude") || strings.HasPrefix(p, ":!") || strings.HasPrefix(p, ":^"):
		return p
	case strings.HasPrefix(p, ":("):
		return ":(exclude," + p[2:]
	case strings.HasPrefix(p, ":/"):
		return ":(exclude,top)" + p[2:]
	}
	return ":(exclude)" + p
}

func raceCoWEnabled(env []string) bool {
	// Default to CoW=true so worktrees automatically benefit from APFS
	// unix.Clonefile / Linux reflink hydration (with automatic clean symlink
	// fallback on non-CoW filesystems), while honoring explicit opt-out.
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], "UTA_ISOLATION_COW="); ok {
			return !isRaceFalsy(v)
		}
	}
	if v, ok := os.LookupEnv("UTA_ISOLATION_COW"); ok && strings.TrimSpace(v) != "" {
		return !isRaceFalsy(v)
	}
	return true
}

func isRaceFalsy(v string) bool {
	v = strings.TrimSpace(v)
	return v == "0" || strings.EqualFold(v, "false") || strings.EqualFold(v, "off") || strings.EqualFold(v, "no")
}

func raceResultCostUSD(r provider.RunResult) float64 {
	if r.ExactUSD > 0 {
		return r.ExactUSD
	}
	if r.ApproxUSDCents > 0 {
		return float64(r.ApproxUSDCents) / 100.0
	}
	return 0
}

func classifyRaceErrorStatus(candCtx, parentCtx context.Context, err error) string {
	if errors.Is(err, provider.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) || errors.Is(candCtx.Err(), context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) || errors.Is(parentCtx.Err(), context.Canceled) {
		return "cancelled"
	}
	return "failed"
}

func resolveExistingDir(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		abs = resolved
	}
	st, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("%s is not a directory", abs)
	}
	return filepath.Clean(abs), nil
}

func resolvePathBestEffort(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		return filepath.Clean(resolved)
	}
	// Resolve deepest existing ancestor to handle macOS /var -> /private/var
	// for not-yet-created subdirectories.
	cur := abs
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs)
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if resolved, rerr := filepath.EvalSymlinks(cur); rerr == nil {
			parts := append([]string{resolved}, tail...)
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func pathWithinDir(child, parent string) bool {
	c := resolvePathBestEffort(child)
	p := resolvePathBestEffort(parent)
	rel, err := filepath.Rel(p, c)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func ensureWorktreeConfined(wsPath, wsBaseDir string) error {
	if strings.TrimSpace(wsPath) == "" || strings.TrimSpace(wsBaseDir) == "" {
		return errors.New("worktree path or base dir is empty")
	}
	c := resolvePathBestEffort(wsPath)
	p := resolvePathBestEffort(wsBaseDir)
	rel, err := filepath.Rel(p, c)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("worktree path %q escapes workspaces dir %q", wsPath, wsBaseDir)
	}
	return nil
}

func sameCleanPath(a, b string) bool {
	return resolvePathBestEffort(a) == resolvePathBestEffort(b)
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
