package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/sandbox"
)

// RunOutcome is what one orchestration run produced — the slice of
// reality the assertions grade. The CLI fills it from engine.RunResult
// + the session row; tests fabricate it directly.
type RunOutcome struct {
	SessionID   string
	Worker      string
	Status      string
	FinalAnswer string
	TokensIn    int64
	TokensOut   int64
	USDCents    int64
	ExactUSD    float64
	Err         error
}

// RunFunc executes one (case, worker) cell and reports the outcome.
// worker may be "" when neither suite nor case pinned one — the
// implementation picks its default.
type RunFunc func(ctx context.Context, c Case, worker string) RunOutcome

// JudgeVerdict is the strict JSON structure expected from an LLM judge.
type JudgeVerdict struct {
	Score     float64 `json:"score"`
	Passed    bool    `json:"passed"`
	Rationale string  `json:"rationale"`
}

// JudgeFunc evaluates a case's final answer against a JudgeAssertion.
// Tests supply deterministic fake judges; production callers wire
// NewProviderJudge via RunOptions.Providers.
type JudgeFunc func(ctx context.Context, c Case, out RunOutcome, assertion JudgeAssertion) (JudgeVerdict, error)

// ProviderResolver looks up an AgentProvider by name (satisfied by *provider.Registry).
type ProviderResolver interface {
	Get(name string) (provider.AgentProvider, bool)
}

// RunOptions configures RunSuiteWithOptions. Its zero value preserves the
// exact default single-trial behavior of RunSuite.
type RunOptions struct {
	// Trials overrides the number of trials per (case, worker) cell when > 0.
	Trials int
	// Judge scores Assertions.Judge checks. When nil and Providers is set,
	// NewProviderJudge is used automatically with provider.RoleJudge.
	Judge JudgeFunc
	// Providers resolves provider names for LLM-as-Judge assertions.
	Providers ProviderResolver
	// JudgeWorkdir sets Workdir on judge provider calls.
	JudgeWorkdir string
	// JudgeEnv sets extra environment variables on judge provider calls.
	JudgeEnv []string
}

// CheckResult is one graded assertion.
type CheckResult struct {
	Name      string   `json:"name"`
	Passed    bool     `json:"passed"`
	Detail    string   `json:"detail,omitempty"`
	Score     *float64 `json:"score,omitempty"`
	Rationale string   `json:"rationale,omitempty"`
}

// TrialResult records one trial execution within a (case, worker) cell.
type TrialResult struct {
	Trial     int           `json:"trial"`
	SessionID string        `json:"session_id,omitempty"`
	Passed    bool          `json:"passed"`
	Elapsed   time.Duration `json:"elapsed_ns"`
	TokensIn  int64         `json:"tokens_in,omitempty"`
	TokensOut int64         `json:"tokens_out,omitempty"`
	USDCents  int64         `json:"usd_cents,omitempty"`
	ExactUSD  float64       `json:"exact_usd,omitempty"`
	Checks    []CheckResult `json:"checks"`
}

// CellResult is one (case, worker) cell of the matrix.
type CellResult struct {
	Case         string        `json:"case"`
	Worker       string        `json:"worker"`
	SessionID    string        `json:"session_id,omitempty"`
	Passed       bool          `json:"passed"`
	Elapsed      time.Duration `json:"elapsed_ns"`
	Checks       []CheckResult `json:"checks"`
	TokensIn     int64         `json:"tokens_in,omitempty"`
	TokensOut    int64         `json:"tokens_out,omitempty"`
	USDCents     int64         `json:"usd_cents,omitempty"`
	ExactUSD     float64       `json:"exact_usd,omitempty"`
	JudgeScore   *float64      `json:"judge_score,omitempty"`
	Trials       int           `json:"trials,omitempty"`
	TrialsPassed int           `json:"trials_passed,omitempty"`
	PassAtK      float64       `json:"pass_at_k,omitempty"`
	PassPowK     float64       `json:"pass_pow_k,omitempty"`
	PassRate     float64       `json:"pass_rate,omitempty"`
	P95LatencyMs float64       `json:"p95_latency_ms,omitempty"`
	TrialResults []TrialResult `json:"trial_results,omitempty"`
}

// Report is the full suite outcome.
type Report struct {
	Suite          string       `json:"suite"`
	Cells          []CellResult `json:"cells"`
	Passed         int          `json:"passed"`
	Failed         int          `json:"failed"`
	Trials         int          `json:"trials,omitempty"`
	PassRate       float64      `json:"pass_rate"`
	PassAtK        float64      `json:"pass_at_k"`
	PassPowK       float64      `json:"pass_pow_k"`
	P95LatencyMs   float64      `json:"p95_latency_ms"`
	TotalCostCents int64        `json:"total_cost_cents"`
	TotalCostUSD   float64      `json:"total_cost_usd"`
	TotalTokens    int64        `json:"total_tokens"`
}

// AllPassed reports whether every cell passed.
func (r *Report) AllPassed() bool { return r.Failed == 0 }

// PassAtK computes the unbiased pass@k estimator:
// 1 - C(n - c, k) / C(n, k)
// where n is the number of trials, c is the number of passing trials, and
// k is the target sample budget. When n == k, this equals 1.0 iff at least
// one trial passed (any-pass) and 0.0 otherwise.
func PassAtK(n, c, k int) float64 {
	if n <= 0 || k <= 0 || c <= 0 {
		return 0
	}
	if k > n {
		k = n
	}
	if c > n {
		c = n
	}
	if n-c < k {
		return 1.0
	}
	failProb := 1.0
	for i := 0; i < k; i++ {
		failProb *= float64(n-c-i) / float64(n-i)
	}
	res := 1.0 - failProb
	if res < 0 {
		return 0
	}
	if res > 1 {
		return 1
	}
	return res
}

// PassPowK computes the unbiased pass^k consistency metric:
// C(c, k) / C(n, k)
// where n is the number of trials, c is the number of passing trials, and
// k is the target consistency horizon. When n == k, this equals 1.0 iff
// every trial passed (all-pass consistency) and 0.0 otherwise.
func PassPowK(n, c, k int) float64 {
	if n <= 0 || k <= 0 || c < k {
		return 0
	}
	if k > n {
		k = n
	}
	if c > n {
		c = n
	}
	prob := 1.0
	for i := 0; i < k; i++ {
		prob *= float64(c-i) / float64(n-i)
	}
	if prob < 0 {
		return 0
	}
	if prob > 1 {
		return 1
	}
	return prob
}

// RunSuite executes every (case × worker) cell sequentially and grades
// each. Sequential on purpose: eval runs measure provider behavior, and
// parallel cells competing for the same provider's rate limits would
// add noise to the very signal the harness exists to capture.
func RunSuite(ctx context.Context, s *Suite, fallbackWorker string, run RunFunc, onProgress func(CellResult)) *Report {
	return RunSuiteWithOptions(ctx, s, fallbackWorker, run, onProgress, RunOptions{})
}

// RunSuiteWithOptions executes every (case × worker) cell sequentially with
// optional multi-trial execution (pass@k / pass^k) and LLM-as-Judge scoring.
func RunSuiteWithOptions(
	ctx context.Context,
	s *Suite,
	fallbackWorker string,
	run RunFunc,
	onProgress func(CellResult),
	opts RunOptions,
) *Report {
	if ctx == nil {
		ctx = context.Background()
	}
	judgeFn := opts.Judge
	if judgeFn == nil && opts.Providers != nil {
		judgeFn = NewProviderJudge(opts.Providers, fallbackWorker, opts.JudgeWorkdir, opts.JudgeEnv)
	}

	rep := &Report{Suite: s.Name}
	var allLatenciesMs []float64
	var totalTrials int
	var totalTrialsPassed int
	var sumPassAtK float64
	var sumPassPowK float64
	maxTrials := 1

	for i := range s.Cases {
		c := s.Cases[i]
		applyDefaults(&c, s.Defaults, s.Runs)
		trials := resolveTrials(c.Runs, opts.Trials)
		if trials > maxTrials {
			maxTrials = trials
		}

		for _, worker := range s.matrixFor(&c, fallbackWorker) {
			cell := runCellTrials(ctx, c, worker, trials, run, judgeFn)
			for _, tr := range cell.TrialResults {
				allLatenciesMs = append(allLatenciesMs, float64(tr.Elapsed)/float64(time.Millisecond))
			}
			totalTrials += cell.Trials
			totalTrialsPassed += cell.TrialsPassed
			sumPassAtK += cell.PassAtK
			sumPassPowK += cell.PassPowK

			rep.TotalCostCents += cell.USDCents
			rep.TotalCostUSD += cellCostUSD(cell)
			rep.TotalTokens += cell.TokensIn + cell.TokensOut
			if cell.Passed {
				rep.Passed++
			} else {
				rep.Failed++
			}
			rep.Cells = append(rep.Cells, cell)
			if onProgress != nil {
				onProgress(cell)
			}
			if ctx.Err() != nil {
				finalizeReport(rep, maxTrials, totalTrials, totalTrialsPassed, sumPassAtK, sumPassPowK, allLatenciesMs)
				return rep
			}
		}
	}

	finalizeReport(rep, maxTrials, totalTrials, totalTrialsPassed, sumPassAtK, sumPassPowK, allLatenciesMs)
	return rep
}

func finalizeReport(
	rep *Report,
	maxTrials, totalTrials, totalTrialsPassed int,
	sumPassAtK, sumPassPowK float64,
	allLatenciesMs []float64,
) {
	rep.Trials = maxTrials
	if totalTrials > 0 {
		rep.PassRate = float64(totalTrialsPassed) / float64(totalTrials)
	}
	if n := len(rep.Cells); n > 0 {
		rep.PassAtK = sumPassAtK / float64(n)
		rep.PassPowK = sumPassPowK / float64(n)
	}
	rep.P95LatencyMs = percentile95(allLatenciesMs)
}

func runCellTrials(
	ctx context.Context,
	c Case,
	worker string,
	trials int,
	run RunFunc,
	judgeFn JudgeFunc,
) CellResult {
	if trials < 1 {
		trials = 1
	}
	cell := CellResult{
		Case:   c.Name,
		Worker: workerLabel(worker),
		Trials: trials,
	}

	var latenciesMs []float64
	var judgeScores []float64
	var totalElapsed time.Duration
	var repChecks []CheckResult
	var repSessionID string
	haveRepFailure := false

	for t := 1; t <= trials; t++ {
		start := time.Now()
		out := run(ctx, c, worker)
		elapsed := time.Since(start)
		if out.Worker == "" {
			out.Worker = worker
		}
		checks := gradeWithJudge(ctx, c, out, judgeFn)
		passed := checksAllPassed(checks)
		if passed {
			cell.TrialsPassed++
		}

		tr := TrialResult{
			Trial:     t,
			SessionID: out.SessionID,
			Passed:    passed,
			Elapsed:   elapsed,
			TokensIn:  out.TokensIn,
			TokensOut: out.TokensOut,
			USDCents:  out.USDCents,
			ExactUSD:  out.ExactUSD,
			Checks:    checks,
		}
		cell.TrialResults = append(cell.TrialResults, tr)

		totalElapsed += elapsed
		latenciesMs = append(latenciesMs, float64(elapsed)/float64(time.Millisecond))
		cell.TokensIn += out.TokensIn
		cell.TokensOut += out.TokensOut
		cell.USDCents += out.USDCents
		if out.ExactUSD > 0 {
			cell.ExactUSD += out.ExactUSD
		} else if out.USDCents > 0 {
			cell.ExactUSD += float64(out.USDCents) / 100.0
		}

		for _, ch := range checks {
			if ch.Score != nil {
				judgeScores = append(judgeScores, *ch.Score)
			}
		}

		if !passed && !haveRepFailure {
			repChecks = checks
			repSessionID = out.SessionID
			haveRepFailure = true
		} else if !haveRepFailure {
			repChecks = checks
			repSessionID = out.SessionID
		}

		if ctx.Err() != nil && t < trials {
			break
		}
	}

	executed := len(cell.TrialResults)
	cell.Trials = executed
	cell.Elapsed = totalElapsed
	cell.SessionID = repSessionID
	cell.Checks = repChecks
	cell.Passed = executed > 0 && cell.TrialsPassed == executed
	cell.PassAtK = PassAtK(executed, cell.TrialsPassed, executed)
	cell.PassPowK = PassPowK(executed, cell.TrialsPassed, executed)
	if executed > 0 {
		cell.PassRate = float64(cell.TrialsPassed) / float64(executed)
	}
	cell.P95LatencyMs = percentile95(latenciesMs)
	if len(judgeScores) > 0 {
		var sum float64
		for _, sc := range judgeScores {
			sum += sc
		}
		avg := sum / float64(len(judgeScores))
		cell.JudgeScore = &avg
	}
	// Preserve compact output for single-trial cells when no multi-trial requested.
	if trials == 1 {
		cell.TrialResults = nil
	}
	return cell
}

func resolveTrials(caseRuns, overrideTrials int) int {
	if overrideTrials > 0 {
		return overrideTrials
	}
	if caseRuns > 0 {
		return caseRuns
	}
	return 1
}

func applyDefaults(c *Case, d CaseDefaults, suiteRuns int) {
	if c.Timeout == 0 {
		c.Timeout = d.Timeout
	}
	if c.Mode == "" {
		c.Mode = d.Mode
	}
	if c.Workdir == "" {
		c.Workdir = d.Workdir
	}
	if c.Runs == 0 {
		if d.Runs > 0 {
			c.Runs = d.Runs
		} else if suiteRuns > 0 {
			c.Runs = suiteRuns
		}
	}
}

func workerLabel(w string) string {
	if w == "" {
		return "(default)"
	}
	return w
}

func checksAllPassed(checks []CheckResult) bool {
	for _, ch := range checks {
		if !ch.Passed {
			return false
		}
	}
	return true
}

func percentile95(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	cp := append([]float64(nil), values...)
	sort.Float64s(cp)
	idx := int(math.Ceil(0.95*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

// grade evaluates every configured assertion against the outcome without a
// judge function (kept for direct unit tests and backwards compatibility).
func grade(c Case, out RunOutcome) []CheckResult {
	return gradeWithJudge(context.Background(), c, out, nil)
}

// gradeWithJudge evaluates every configured assertion against the outcome.
// Always returns at least one check (the run-error / status check) so
// an errored run can never accidentally read as "0 checks, passed".
func gradeWithJudge(ctx context.Context, c Case, out RunOutcome, judgeFn JudgeFunc) []CheckResult {
	var checks []CheckResult
	addCheck := func(name string, passed bool, detail string) {
		checks = append(checks, CheckResult{Name: name, Passed: passed, Detail: detail})
	}

	wantStatus := c.Assert.Status
	if wantStatus == "" {
		wantStatus = "completed"
	}
	switch {
	case out.Err != nil:
		addCheck("run", false, "run errored: "+out.Err.Error())
		return checks // nothing else is meaningful on a dead run
	case out.Status != wantStatus:
		addCheck("status", false, fmt.Sprintf("status %q, want %q", out.Status, wantStatus))
	default:
		addCheck("status", true, "")
	}

	answer := out.FinalAnswer
	lower := strings.ToLower(answer)
	for _, want := range c.Assert.Contains {
		ok := strings.Contains(lower, strings.ToLower(want))
		detail := ""
		if !ok {
			detail = fmt.Sprintf("answer missing %q", want)
		}
		addCheck("contains:"+truncate(want, 40), ok, detail)
	}
	for _, deny := range c.Assert.NotContains {
		ok := !strings.Contains(lower, strings.ToLower(deny))
		detail := ""
		if !ok {
			detail = fmt.Sprintf("answer contains forbidden %q", deny)
		}
		addCheck("not_contains:"+truncate(deny, 40), ok, detail)
	}
	if c.Assert.MinChars > 0 {
		ok := len(answer) >= c.Assert.MinChars
		detail := ""
		if !ok {
			detail = fmt.Sprintf("answer is %d chars, want >= %d", len(answer), c.Assert.MinChars)
		}
		addCheck("min_chars", ok, detail)
	}
	if c.Assert.MaxUSDCents > 0 {
		ok := out.USDCents <= c.Assert.MaxUSDCents
		detail := ""
		if !ok {
			detail = fmt.Sprintf("cost %d cents, cap %d", out.USDCents, c.Assert.MaxUSDCents)
		}
		addCheck("max_usd_cents", ok, detail)
	}
	if c.Assert.MaxTokens > 0 {
		total := out.TokensIn + out.TokensOut
		ok := total <= c.Assert.MaxTokens
		detail := ""
		if !ok {
			detail = fmt.Sprintf("%d tokens, cap %d", total, c.Assert.MaxTokens)
		}
		addCheck("max_tokens", ok, detail)
	}
	if c.Assert.Gate != "" {
		ok, detail := runGate(ctx, c, answer)
		addCheck("gate", ok, detail)
	}
	if c.Assert.Judge != nil {
		checks = append(checks, runJudgeCheck(ctx, c, out, *c.Assert.Judge, judgeFn))
	}
	return checks
}

func runJudgeCheck(ctx context.Context, c Case, out RunOutcome, assertion JudgeAssertion, judgeFn JudgeFunc) CheckResult {
	if judgeFn == nil {
		return CheckResult{
			Name:   "judge",
			Passed: false,
			Detail: "no judge configured for judge assertion",
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	verdict, err := judgeFn(ctx, c, out, assertion)
	if err != nil {
		return CheckResult{
			Name:   "judge",
			Passed: false,
			Detail: fmt.Sprintf("judge error: %v", err),
		}
	}
	if math.IsNaN(verdict.Score) || math.IsInf(verdict.Score, 0) || verdict.Score < 0 || verdict.Score > 1 {
		return CheckResult{
			Name:   "judge",
			Passed: false,
			Detail: fmt.Sprintf("judge returned out-of-range score %v (want [0.0, 1.0])", verdict.Score),
		}
	}

	minScore := assertion.EffectiveMinScore()
	score := verdict.Score
	rationale := strings.TrimSpace(verdict.Rationale)
	passed := verdict.Passed && score >= minScore

	var detail string
	switch {
	case passed:
		detail = fmt.Sprintf("score=%.2f (min=%.2f)", score, minScore)
	case score < minScore:
		detail = fmt.Sprintf("score=%.2f < min=%.2f", score, minScore)
	default:
		detail = fmt.Sprintf("judge rejected (score=%.2f, min=%.2f)", score, minScore)
	}
	if rationale != "" {
		detail += ": " + truncate(rationale, 200)
	}
	return CheckResult{
		Name:      "judge",
		Passed:    passed,
		Detail:    detail,
		Score:     &score,
		Rationale: rationale,
	}
}

// BuildJudgePrompt constructs the strict JSON grading prompt sent to the LLM
// judge for one eval case.
func BuildJudgePrompt(c Case, answer string, assertion JudgeAssertion) string {
	minScore := assertion.EffectiveMinScore()
	var b strings.Builder
	b.WriteString("You are an impartial evaluation judge grading an AI agent's final answer.\n\n")
	fmt.Fprintf(&b, "Case: %s\n", c.Name)
	fmt.Fprintf(&b, "Goal:\n%s\n\n", c.Goal)
	fmt.Fprintf(&b, "Rubric:\n%s\n\n", assertion.Rubric)
	fmt.Fprintf(&b, "Minimum passing score: %.2f (on a 0.0 to 1.0 scale).\n\n", minScore)
	fmt.Fprintf(&b, "Candidate Answer:\n%s\n\n", answer)
	b.WriteString(`Respond with ONLY a single JSON object and no other text or markdown fences, matching this exact schema:
{"score": 0.0, "passed": false, "rationale": "concise explanation"}
Rules:
- "score" MUST be a number between 0.0 and 1.0.
- "passed" MUST be a boolean (true if the answer satisfies the rubric and score >= minimum passing score, false otherwise).
- "rationale" MUST be a brief explanation grounded in the rubric and candidate answer.`)
	return b.String()
}

// ParseJudgeVerdict parses strict JSON {"score": 0.0-1.0, "passed": bool, "rationale": "..."}
// from an LLM judge response, tolerating optional markdown code fences.
func ParseJudgeVerdict(raw string) (JudgeVerdict, error) {
	cleaned := extractJSONObject(raw)
	if cleaned == "" {
		return JudgeVerdict{}, errors.New("judge output did not contain a JSON object")
	}
	var wire struct {
		Score     *float64 `json:"score"`
		Passed    *bool    `json:"passed"`
		Rationale string   `json:"rationale"`
	}
	if err := json.Unmarshal([]byte(cleaned), &wire); err != nil {
		return JudgeVerdict{}, fmt.Errorf("parse judge JSON: %w", err)
	}
	if wire.Score == nil {
		return JudgeVerdict{}, errors.New("judge JSON missing required field \"score\"")
	}
	if math.IsNaN(*wire.Score) || math.IsInf(*wire.Score, 0) || *wire.Score < 0 || *wire.Score > 1 {
		return JudgeVerdict{}, fmt.Errorf("judge score %v out of range [0.0, 1.0]", *wire.Score)
	}
	if wire.Passed == nil {
		return JudgeVerdict{}, errors.New("judge JSON missing required field \"passed\"")
	}
	return JudgeVerdict{
		Score:     *wire.Score,
		Passed:    *wire.Passed,
		Rationale: strings.TrimSpace(wire.Rationale),
	}, nil
}

func extractJSONObject(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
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
		return ""
	}
	return strings.TrimSpace(s[start : end+1])
}

// NewProviderJudge returns a JudgeFunc backed by a ProviderResolver using
// provider.RoleJudge. Resolution order for the judge provider name is:
// assertion.Provider -> out.Worker -> defaultProvider.
func NewProviderJudge(resolver ProviderResolver, defaultProvider, workdir string, env []string) JudgeFunc {
	return func(ctx context.Context, c Case, out RunOutcome, assertion JudgeAssertion) (JudgeVerdict, error) {
		if resolver == nil {
			return JudgeVerdict{}, errors.New("judge provider resolver is nil")
		}
		provName := strings.TrimSpace(assertion.Provider)
		if provName == "" {
			provName = strings.TrimSpace(out.Worker)
		}
		if provName == "" {
			provName = strings.TrimSpace(defaultProvider)
		}
		if provName == "" {
			return JudgeVerdict{}, errors.New("no provider available for judge assertion")
		}
		prov, ok := resolver.Get(provName)
		if !ok || prov == nil {
			return JudgeVerdict{}, fmt.Errorf("judge provider %q not found", provName)
		}

		judgeWorkdir := c.Workdir
		if judgeWorkdir == "" {
			judgeWorkdir = workdir
		}
		judgeEnv := append([]string(nil), env...)
		if model := strings.TrimSpace(assertion.Model); model != "" {
			if ms, ok := prov.(provider.ModelSelector); ok && ms.ModelEnvVar() != "" {
				judgeEnv = append(judgeEnv, ms.ModelEnvVar()+"="+ms.ResolveModel(model))
			}
			judgeEnv = append(judgeEnv, "UTA_JUDGE_MODEL="+model)
		}

		timeout := 2 * time.Minute
		if c.Timeout > 0 && c.Timeout < timeout {
			timeout = c.Timeout
		}
		judgeCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		events := make(chan provider.Event, 32)
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			for range events {
			}
		}()

		prompt := BuildJudgePrompt(c, out.FinalAnswer, assertion)
		res, err := prov.RunHeadless(judgeCtx, prompt, provider.RunOptions{
			Workdir: judgeWorkdir,
			Env:     judgeEnv,
			Timeout: timeout,
			Role:    provider.RoleJudge,
		}, events)
		close(events)
		<-drained

		if err != nil {
			return JudgeVerdict{}, fmt.Errorf("judge provider %q failed: %w", provName, err)
		}
		return ParseJudgeVerdict(res.FinalText)
	}
}

var (
	gateDropOnce     sync.Once
	gateDropPatterns []string
)

func secretEnvDropPatterns() []string {
	gateDropOnce.Do(func() {
		if rules := sandbox.DefaultRules(); rules != nil && len(rules.EnvDrop) > 0 {
			gateDropPatterns = append([]string(nil), rules.EnvDrop...)
			return
		}
		gateDropPatterns = []string{
			"*_KEY", "*_API_KEY*", "*_ACCESS_KEY*", "*PRIVATE_KEY*",
			"*SECRET*", "*_TOKEN", "*_TOKENS", "*_TOKEN_*",
			"*PASSWORD*", "*PASSWD*", "*_PWD", "*CREDENTIAL*",
			"AUTHORIZATION", "BEARER*", "*_AUTH", "*_DSN",
			"DATABASE_URL", "POSTGRES_URL", "REDIS_URL", "MONGODB_URI",
		}
	})
	return gateDropPatterns
}

func isSecretEnvVar(name string) bool {
	upper := strings.ToUpper(name)
	for _, pat := range secretEnvDropPatterns() {
		if ok, _ := path.Match(strings.ToUpper(pat), upper); ok {
			return true
		}
	}
	return false
}

// scrubGateEnv removes secret environment variables (matching sandbox's
// built-in env.drop patterns) and injects UTA_EVAL_ANSWER cleanly.
func scrubGateEnv(base []string, answer string) []string {
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		name, _, ok := strings.Cut(kv, "=")
		if !ok || name == "" {
			continue
		}
		if name == "UTA_EVAL_ANSWER" || isSecretEnvVar(name) {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "UTA_EVAL_ANSWER="+answer)
	return out
}

// runGate executes the assertion gate command inside the process sandbox
// (when enabled) with secret environment variables scrubbed and the final
// answer delivered on stdin and in $UTA_EVAL_ANSWER. 60s cap so a hung gate
// can't stall the suite.
func runGate(parentCtx context.Context, c Case, answer string) (bool, string) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, 60*time.Second)
	defer cancel()

	extraEnv := []string{"UTA_EVAL_ANSWER=" + answer}
	var cmd *exec.Cmd
	var confined *sandbox.Command

	if sb := sandbox.Current(); sb != nil && sb.Checks(c.Workdir, extraEnv) {
		sc, err := sb.Shell(ctx, c.Workdir, extraEnv, c.Assert.Gate)
		if err != nil {
			return false, fmt.Sprintf("gate sandbox failed: %v", err)
		}
		defer sc.Release()
		confined, cmd = sc, sc.Cmd
		if cmd.Env == nil {
			cmd.Env = scrubGateEnv(os.Environ(), answer)
		} else {
			cmd.Env = scrubGateEnv(cmd.Env, answer)
		}
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", c.Assert.Gate)
		if c.Workdir != "" {
			cmd.Dir = c.Workdir
		}
		cmd.Env = scrubGateEnv(os.Environ(), answer)
	}

	cmd.Stdin = strings.NewReader(answer)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if hint := confined.Hint(msg); hint != "" {
			msg = strings.TrimSpace(msg + " " + hint)
		}
		return false, fmt.Sprintf("gate failed: %v: %s", err, truncate(msg, 200))
	}
	return true, ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
