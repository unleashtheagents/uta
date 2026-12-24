package optimize

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/eval"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/store"
)

func openTestStore(t *testing.T) (*store.Store, *store.Blobs) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "uta.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	blobsDir := filepath.Join(dir, "blobs")
	if err := os.MkdirAll(blobsDir, 0o755); err != nil {
		t.Fatalf("mkdir blobs: %v", err)
	}
	return st, store.NewBlobs(blobsDir)
}

func TestCollectFailureSignals_ExtractsSignalsAndBaselineMetrics(t *testing.T) {
	st, blobs := openTestStore(t)
	now := time.Now().UTC()

	// Session 1 (mode=dev, completed): 1000 tokens, 20 cents ($0.20)
	s1 := store.Session{
		ID:        "sess-dev-pass",
		Goal:      "implement cache layer",
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: now.Add(-2 * time.Minute),
		ModeName:  "dev",
	}
	if err := st.CreateSession(s1); err != nil {
		t.Fatalf("CreateSession s1: %v", err)
	}
	if err := st.CreateSubtask(store.Subtask{
		ID:        "sub-1",
		SessionID: s1.ID,
		Ord:       1,
		SpecID:    "s1",
		Title:     "write cache",
		Worker:    "claude",
		Status:    "completed",
		MetaJSON:  `{"tokens_in":600,"tokens_out":400,"usd_cents":20}`,
	}); err != nil {
		t.Fatalf("CreateSubtask sub-1: %v", err)
	}

	// Session 2 (mode=dev, failed): 3000 tokens, 60 cents ($0.60), gate_failed + capability_gate_denied + sentinel_alert + raw blob
	s2 := store.Session{
		ID:        "sess-dev-fail",
		Goal:      "fix race condition in worker",
		Worker:    "claude",
		Status:    "failed",
		CreatedAt: now.Add(-1 * time.Minute),
		ModeName:  "dev",
	}
	if err := st.CreateSession(s2); err != nil {
		t.Fatalf("CreateSession s2: %v", err)
	}
	rawRef, err := blobs.Put([]byte("panic: data race in pool.go:44"), "txt")
	if err != nil {
		t.Fatalf("blobs.Put: %v", err)
	}
	sub2 := store.Subtask{
		ID:           "sub-2",
		SessionID:    s2.ID,
		Ord:          1,
		SpecID:       "s1",
		Title:        "patch pool",
		Worker:       "claude",
		Status:       "failed",
		RawOutputRef: rawRef,
		Error:        "gate command exited 1",
		ErrorKind:    "gate_failed",
		MetaJSON:     `{"tokens_in":2000,"tokens_out":1000,"usd_cents":60}`,
	}
	if err := st.CreateSubtask(sub2); err != nil {
		t.Fatalf("CreateSubtask sub-2: %v", err)
	}
	if err := st.UpdateSubtask(sub2); err != nil {
		t.Fatalf("UpdateSubtask sub-2: %v", err)
	}

	mustEvent := func(seq int64, kind string, payload any) {
		raw, merr := json.Marshal(payload)
		if merr != nil {
			t.Fatalf("marshal event: %v", merr)
		}
		if ierr := st.InsertEvent(s2.ID, sub2.ID, seq, now, kind, raw); ierr != nil {
			t.Fatalf("InsertEvent(%s): %v", kind, ierr)
		}
	}
	mustEvent(1, "gate_failed", map[string]any{
		"cmd":         "go test -race ./...",
		"exit":        1,
		"stderr_tail": "FAIL internal/pool (race detected)",
	})
	mustEvent(2, "capability_gate_denied", map[string]any{
		"tool":    "Bash",
		"pattern": "Bash(rm -rf *)",
		"reason":  "matches deny rule Bash(rm -rf *)",
	})
	mustEvent(3, "sentinel_alert", map[string]any{
		"rule":     "repeated_tool_loop",
		"severity": "warn",
		"message":  "same tool call 8 times in a row",
	})

	// Session 3 (mode=audit, failed) — must be excluded when filtering by mode="dev"
	s3 := store.Session{
		ID:        "sess-audit-fail",
		Goal:      "audit contracts",
		Worker:    "claude",
		Status:    "failed",
		CreatedAt: now,
		ModeName:  "audit",
	}
	if err := st.CreateSession(s3); err != nil {
		t.Fatalf("CreateSession s3: %v", err)
	}

	signals, base, err := CollectFailureSignals(st, blobs, "dev", 20)
	if err != nil {
		t.Fatalf("CollectFailureSignals: %v", err)
	}
	if base.SessionsScanned != 2 || base.SessionsCompleted != 1 || base.SessionsFailed != 1 {
		t.Fatalf("unexpected session counts: %+v", base)
	}
	if base.PassRate != 0.5 {
		t.Errorf("PassRate = %v, want 0.5", base.PassRate)
	}
	if base.AvgTokens != 2000 {
		t.Errorf("AvgTokens = %v, want 2000", base.AvgTokens)
	}
	if base.AvgUSD != 0.40 {
		t.Errorf("AvgUSD = %v, want 0.40", base.AvgUSD)
	}

	byKind := map[string]FailureSignal{}
	for _, sig := range signals {
		if sig.Mode != "dev" {
			t.Errorf("unexpected mode %q in filtered signals", sig.Mode)
		}
		byKind[sig.Kind] = sig
	}
	for _, wantKind := range []string{
		SignalSubtaskFailed,
		SignalGateFailed,
		SignalCapabilityGateDenied,
		SignalSentinelAlert,
	} {
		if _, ok := byKind[wantKind]; !ok {
			t.Errorf("missing expected signal kind %q in %+v", wantKind, signals)
		}
	}
	if byKind[SignalGateFailed].Command != "go test -race ./..." || !strings.Contains(byKind[SignalGateFailed].StderrTail, "race detected") {
		t.Errorf("unexpected gate_failed signal: %+v", byKind[SignalGateFailed])
	}
	if !strings.Contains(byKind[SignalSubtaskFailed].StderrTail, "data race in pool.go") {
		t.Errorf("expected blob raw output tail in subtask signal, got: %+v", byKind[SignalSubtaskFailed])
	}
	if byKind[SignalCapabilityGateDenied].Pattern != "Bash(rm -rf *)" {
		t.Errorf("unexpected capability_gate_denied signal: %+v", byKind[SignalCapabilityGateDenied])
	}
	if byKind[SignalSentinelAlert].Rule != "repeated_tool_loop" {
		t.Errorf("unexpected sentinel_alert signal: %+v", byKind[SignalSentinelAlert])
	}
}

func TestParetoFrontier_DominanceAndEpsilon(t *testing.T) {
	candidates := []CandidateEval{
		{ID: "baseline", PassRate: 0.60, AvgUSD: 0.25, AvgTokens: 5000},
		{ID: "strictly-better", PassRate: 0.85, AvgUSD: 0.20, AvgTokens: 4000},                         // dominates baseline and dominated-tokens
		{ID: "dominated-tokens", PassRate: 0.85, AvgUSD: 0.20, AvgTokens: 4500},                        // dominated by strictly-better
		{ID: "high-acc-premium", PassRate: 1.00, AvgUSD: 0.45, AvgTokens: 9000},                        // non-dominated tradeoff (highest PassRate)
		{ID: "ultra-cheap", PassRate: 0.70, AvgUSD: 0.05, AvgTokens: 1200},                             // non-dominated tradeoff (lowest cost/tokens)
		{ID: "float-noise-tie", PassRate: 0.85 - 1e-12, AvgUSD: 0.20 + 1e-12, AvgTokens: 4000 + 1e-12}, // within epsilon of strictly-better -> NOT dominated
	}

	if !Dominates(candidates[1], candidates[0]) {
		t.Errorf("expected strictly-better to dominate baseline")
	}
	if !Dominates(candidates[1], candidates[2]) {
		t.Errorf("expected strictly-better to dominate dominated-tokens")
	}
	if Dominates(candidates[1], candidates[5]) {
		t.Errorf("expected epsilon tolerance to prevent false dominance on float noise")
	}

	frontier := ParetoFrontier(candidates)
	var ids []string
	for _, c := range frontier {
		ids = append(ids, c.ID)
	}
	// Ordered by PassRate DESC, AvgUSD ASC, AvgTokens ASC, ID ASC:
	// high-acc-premium (1.00), float-noise-tie & strictly-better (0.85, tie-broken by ID), ultra-cheap (0.70)
	want := []string{"high-acc-premium", "float-noise-tie", "strictly-better", "ultra-cheap"}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("ParetoFrontier IDs = %v, want %v", ids, want)
	}
}

func TestProposeProfilePatch_ClonesValidatesAndRoundTripsYAML(t *testing.T) {
	base := &profile.MissionProfile{
		Name:         "dev",
		Description:  "Developer mode",
		Personas:     []string{"go-engineer"},
		AllowedTools: []string{"read_file", "edit_file"},
		Env:          map[string]string{"EXISTING_VAR": "1"},
		Policies: profile.Policies{
			TokenBudget: 100000,
		},
	}
	signals := []FailureSignal{
		{Kind: SignalGateFailed, Command: "go test ./...", StderrTail: "undefined: Foo"},
		{Kind: SignalSentinelAlert, Rule: "repeated_tool_loop", Severity: "warn", Summary: "same tool 8x"},
		{Kind: SignalSentinelAlert, Rule: "sensitive_path", Severity: "warn", Summary: "touched /.env"},
	}

	patched := ProposeProfilePatch(base, signals, "")
	if err := patched.Validate(); err != nil {
		t.Fatalf("patched.Validate() failed: %v", err)
	}

	// Base must not be mutated.
	if _, mutated := base.Env["UTA_DIRECTOR_HINTS"]; mutated {
		t.Fatalf("ProposeProfilePatch mutated base.Env")
	}
	if len(base.DeniedTools) != 0 {
		t.Fatalf("ProposeProfilePatch mutated base.DeniedTools")
	}

	// Patched profile carries guardrails.
	if patched.Env["EXISTING_VAR"] != "1" {
		t.Errorf("lost EXISTING_VAR in patched.Env")
	}
	if !strings.Contains(patched.Env["UTA_DIRECTOR_HINTS"], "go test ./...") {
		t.Errorf("expected gate command in UTA_DIRECTOR_HINTS, got %q", patched.Env["UTA_DIRECTOR_HINTS"])
	}
	if patched.Policies.HITLSeverity != "high" {
		t.Errorf("HITLSeverity = %q, want high", patched.Policies.HITLSeverity)
	}
	if patched.Policies.PerCallBudget == 0 || patched.Policies.HITLTokenThreshold != 80 {
		t.Errorf("expected PerCallBudget and HITLTokenThreshold=80, got %+v", patched.Policies)
	}
	if !patched.Memory.Consolidate || patched.RetrospectiveEvery == 0 || !strings.Contains(patched.RetrospectivePrompt, "{{sessions}}") {
		t.Errorf("expected memory consolidation + retrospective config, got memory=%+v every=%d prompt=%q",
			patched.Memory, patched.RetrospectiveEvery, patched.RetrospectivePrompt)
	}

	// Round-trip through MarshalProfileYAML and profile.Load (KnownFields=true).
	yamlBytes, err := MarshalProfileYAML(patched)
	if err != nil {
		t.Fatalf("MarshalProfileYAML: %v", err)
	}
	tmpPath := filepath.Join(t.TempDir(), "dev.yaml")
	if err := os.WriteFile(tmpPath, []byte(yamlBytes), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	loaded, err := profile.Load(tmpPath)
	if err != nil {
		t.Fatalf("profile.Load failed on marshaled YAML: %v\nYAML:\n%s", err, yamlBytes)
	}
	if loaded.Env["UTA_DIRECTOR_HINTS"] != patched.Env["UTA_DIRECTOR_HINTS"] {
		t.Errorf("round-trip UTA_DIRECTOR_HINTS mismatch: got %q, want %q",
			loaded.Env["UTA_DIRECTOR_HINTS"], patched.Env["UTA_DIRECTOR_HINTS"])
	}
}

func TestRun_ReflectAndSuiteEvalIntegration(t *testing.T) {
	st, blobs := openTestStore(t)
	sess := store.Session{
		ID:        "sess-1",
		Goal:      "add feature",
		Worker:    "claude",
		Status:    "failed",
		CreatedAt: time.Now().UTC(),
		ModeName:  "dev",
	}
	if err := st.CreateSession(sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := st.InsertEvent(sess.ID, "", 1, time.Now().UTC(), "gate_failed",
		json.RawMessage(`{"cmd":"go vet ./...","exit":2,"stderr_tail":"unreachable code"}`)); err != nil {
		t.Fatalf("InsertEvent: %v", err)
	}

	suite := &eval.Suite{
		Version: 1,
		Name:    "opt-suite",
		Cases: []eval.Case{
			{Name: "c1", Goal: "fix vet", Assert: eval.Assertions{Contains: []string{"ok"}}},
			{Name: "c2", Goal: "fix test", Assert: eval.Assertions{Contains: []string{"ok"}}},
		},
	}

	reflectCalls := 0
	reflectFn := func(_ context.Context, prompt string) (string, error) {
		reflectCalls++
		if !strings.Contains(prompt, "go vet ./...") {
			t.Errorf("reflection prompt missing gate signal: %s", prompt)
		}
		return "Always run go vet ./... before completing any Go edit.", nil
	}

	evalFn := NewSuiteEvalFunc(suite, "stub-worker", func(_ context.Context, cand *profile.MissionProfile, c eval.Case, _ string) eval.RunOutcome {
		hasVetHint := cand != nil && strings.Contains(cand.Env["UTA_DIRECTOR_HINTS"], "go vet")
		if hasVetHint {
			return eval.RunOutcome{Status: "completed", FinalAnswer: "ok", TokensIn: 500, TokensOut: 200, USDCents: 2}
		}
		// Baseline fails c2 and uses more tokens.
		if c.Name == "c2" {
			return eval.RunOutcome{Status: "failed", FinalAnswer: "broken", TokensIn: 900, TokensOut: 500, USDCents: 5}
		}
		return eval.RunOutcome{Status: "completed", FinalAnswer: "ok", TokensIn: 900, TokensOut: 500, USDCents: 5}
	})

	// DryRun must skip both ReflectFunc and EvalFunc!
	dryRes, err := Run(context.Background(), Request{
		Store:   st,
		Blobs:   blobs,
		Mode:    "dev",
		DryRun:  true,
		Reflect: reflectFn,
		Eval:    evalFn,
	})
	if err != nil {
		t.Fatalf("Run(DryRun): %v", err)
	}
	if reflectCalls != 0 {
		t.Errorf("DryRun invoked ReflectFunc %d times, want 0", reflectCalls)
	}
	if dryRes.ReflectionSource != "heuristic" {
		t.Errorf("DryRun ReflectionSource = %q, want heuristic", dryRes.ReflectionSource)
	}

	// Live Run invokes ReflectFunc + EvalFunc and selects the dominating Pareto candidate.
	liveRes, err := Run(context.Background(), Request{
		Store:   st,
		Blobs:   blobs,
		Mode:    "dev",
		DryRun:  false,
		Reflect: reflectFn,
		Eval:    evalFn,
	})
	if err != nil {
		t.Fatalf("Run(live): %v", err)
	}
	if reflectCalls != 1 {
		t.Errorf("live Run invoked ReflectFunc %d times, want 1", reflectCalls)
	}
	if liveRes.ReflectionSource != "llm" {
		t.Errorf("ReflectionSource = %q, want llm", liveRes.ReflectionSource)
	}
	// Baseline (0.5 pass, $0.05, 1400 tok) is strictly dominated by gepa-reflective (1.0 pass, $0.02, 700 tok).
	for _, f := range liveRes.Frontier {
		if f.ID == "baseline" {
			t.Errorf("dominated baseline should not appear on Pareto frontier: %+v", liveRes.Frontier)
		}
	}
	if !strings.Contains(liveRes.YAMLDiff, "UTA_DIRECTOR_HINTS") {
		t.Errorf("expected UTA_DIRECTOR_HINTS in YAMLDiff:\n%s", liveRes.YAMLDiff)
	}

	// Non-regression invariant: a cheaper candidate on the Pareto frontier that
	// drops PassRate below baseline must NOT replace baseline.
	regressingEvalFn := func(_ context.Context, cand *profile.MissionProfile) (CandidateMetrics, error) {
		if cand != nil && strings.Contains(cand.Env["UTA_DIRECTOR_HINTS"], "go vet") {
			return CandidateMetrics{PassRate: 0.50, AvgUSD: 0.01, AvgTokens: 200, EvalPassed: 1, EvalFailed: 1}, nil
		}
		return CandidateMetrics{PassRate: 1.00, AvgUSD: 0.05, AvgTokens: 1000, EvalPassed: 2, EvalFailed: 0}, nil
	}
	nonRegRes, err := Run(context.Background(), Request{
		Store:   st,
		Blobs:   blobs,
		Mode:    "dev",
		Reflect: reflectFn,
		Eval:    regressingEvalFn,
	})
	if err != nil {
		t.Fatalf("Run(non-regression): %v", err)
	}
	if nonRegRes.SelectedID != "baseline" {
		t.Errorf("SelectedID = %q, want baseline when patch regresses PassRate", nonRegRes.SelectedID)
	}
}
