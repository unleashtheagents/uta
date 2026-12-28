// Package eval is uta's regression harness for orchestration quality.
// A suite is a YAML file of golden goals with assertions; the runner
// executes each case (optionally across a worker matrix) through the
// real supervisor and grades the outcome. Use it to answer "did my
// profile / prompt / provider change make things worse?" before
// trusting the change.
//
// The package is engine-agnostic at the seam: the runner takes a
// RunFunc so tests grade assertion logic without spawning providers,
// and the CLI wires the real supervisor in.
package eval

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// DefaultJudgeMinScore is the default passing threshold for LLM-as-Judge
// assertions when min_score is omitted (0).
const DefaultJudgeMinScore = 0.7

// Suite is the on-disk shape of an eval file.
type Suite struct {
	Version int    `yaml:"version"`
	Name    string `yaml:"name"`
	// Workers is the default provider matrix — every case runs once per
	// worker unless the case pins its own. Empty means "whatever the
	// CLI's --worker resolution picks".
	Workers []string `yaml:"workers"`
	// Runs sets the suite-wide default number of trials per (case, worker)
	// cell (for pass@k / pass^k metrics). 0 or 1 runs each cell once.
	Runs int `yaml:"runs,omitempty"`
	// Defaults applied to every case that doesn't override.
	Defaults CaseDefaults `yaml:"defaults"`
	Cases    []Case       `yaml:"cases"`
}

// CaseDefaults holds suite-wide knobs.
type CaseDefaults struct {
	Timeout     time.Duration `yaml:"timeout"`      // per-case wall clock
	MaxSubtasks int           `yaml:"max_subtasks"` // planner cap
	Mode        string        `yaml:"mode"`         // MissionProfile name
	Workdir     string        `yaml:"workdir"`
	Runs        int           `yaml:"runs,omitempty"` // trials per cell
}

// Case is one golden goal.
type Case struct {
	Name    string        `yaml:"name"`
	Goal    string        `yaml:"goal"`
	Workers []string      `yaml:"workers"` // overrides suite matrix
	Mode    string        `yaml:"mode"`
	Workdir string        `yaml:"workdir"`
	Timeout time.Duration `yaml:"timeout"`
	Runs    int           `yaml:"runs,omitempty"` // overrides suite/defaults runs
	Assert  Assertions    `yaml:"assert"`
}

// JudgeAssertion grades a case's final answer using an LLM judge
// (provider.RoleJudge) against a natural-language rubric. The judge is
// prompted to return strict JSON: {"score": 0.0-1.0, "passed": bool, "rationale": "..."}.
type JudgeAssertion struct {
	Rubric   string  `yaml:"rubric" json:"rubric"`
	MinScore float64 `yaml:"min_score,omitempty" json:"min_score,omitempty"`
	Provider string  `yaml:"provider,omitempty" json:"provider,omitempty"`
	Model    string  `yaml:"model,omitempty" json:"model,omitempty"`
}

// EffectiveMinScore returns MinScore if configured (> 0), else DefaultJudgeMinScore.
func (j JudgeAssertion) EffectiveMinScore() float64 {
	if j.MinScore > 0 {
		return j.MinScore
	}
	return DefaultJudgeMinScore
}

// Assertions grade one case result. All configured checks must pass.
type Assertions struct {
	// Contains: every entry must appear in the final answer
	// (case-insensitive).
	Contains []string `yaml:"contains"`
	// NotContains: no entry may appear (case-insensitive).
	NotContains []string `yaml:"not_contains"`
	// Gate: shell command run after the case (in the case workdir);
	// exit 0 = pass. The final answer is piped to stdin and exported
	// as $UTA_EVAL_ANSWER.
	Gate string `yaml:"gate"`
	// MinChars guards against empty/truncated answers.
	MinChars int `yaml:"min_chars"`
	// MaxUSDCents fails the case when the run cost more.
	// 0 = unchecked.
	MaxUSDCents int64 `yaml:"max_usd_cents"`
	// MaxTokens fails the case when tokens_in+tokens_out exceeded it.
	// 0 = unchecked.
	MaxTokens int64 `yaml:"max_tokens"`
	// Status, when set, requires the session to end in this exact
	// status (default: "completed").
	Status string `yaml:"status"`
	// Judge grades the final answer with an LLM judge against a rubric.
	Judge *JudgeAssertion `yaml:"judge,omitempty"`
}

// LoadSuite reads + validates an eval suite. Validation is strict —
// a typoed assertion key failing silently would make the whole harness
// lie, so unknown fields are rejected.
func LoadSuite(path string) (*Suite, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("eval: read suite: %w", err)
	}
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	var s Suite
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("eval: parse %s: %w", path, err)
	}
	if err := s.validate(); err != nil {
		return nil, fmt.Errorf("eval: %s: %w", path, err)
	}
	return &s, nil
}

func (s *Suite) validate() error {
	if s.Runs < 0 {
		return fmt.Errorf("runs must be >= 0 (got %d)", s.Runs)
	}
	if s.Defaults.Runs < 0 {
		return fmt.Errorf("defaults.runs must be >= 0 (got %d)", s.Defaults.Runs)
	}
	if len(s.Cases) == 0 {
		return errors.New("suite has no cases")
	}
	seen := map[string]bool{}
	for i := range s.Cases {
		c := &s.Cases[i]
		if strings.TrimSpace(c.Name) == "" {
			return fmt.Errorf("case %d: name is required", i+1)
		}
		if seen[c.Name] {
			return fmt.Errorf("duplicate case name %q", c.Name)
		}
		seen[c.Name] = true
		if strings.TrimSpace(c.Goal) == "" {
			return fmt.Errorf("case %q: goal is required", c.Name)
		}
		if c.Runs < 0 {
			return fmt.Errorf("case %q: runs must be >= 0 (got %d)", c.Name, c.Runs)
		}
		a := c.Assert
		if a.Judge != nil {
			if strings.TrimSpace(a.Judge.Rubric) == "" {
				return fmt.Errorf("case %q: judge.rubric is required", c.Name)
			}
			if math.IsNaN(a.Judge.MinScore) || math.IsInf(a.Judge.MinScore, 0) ||
				a.Judge.MinScore < 0 || a.Judge.MinScore > 1 {
				return fmt.Errorf("case %q: judge.min_score must be within [0.0, 1.0] (got %v)", c.Name, a.Judge.MinScore)
			}
		}
		if len(a.Contains) == 0 && len(a.NotContains) == 0 && a.Gate == "" &&
			a.MinChars == 0 && a.MaxUSDCents == 0 && a.MaxTokens == 0 && a.Status == "" && a.Judge == nil {
			return fmt.Errorf("case %q: at least one assertion is required (a case that can't fail isn't an eval)", c.Name)
		}
	}
	return nil
}

// matrixFor resolves the worker list for one case: case-level pin wins,
// then the suite matrix, then the single fallback the caller supplies.
func (s *Suite) matrixFor(c *Case, fallback string) []string {
	if len(c.Workers) > 0 {
		return c.Workers
	}
	if len(s.Workers) > 0 {
		return s.Workers
	}
	if fallback != "" {
		return []string{fallback}
	}
	return []string{""}
}
