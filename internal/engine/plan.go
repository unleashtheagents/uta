package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// SubtaskSpec is one decomposed unit of work.
type SubtaskSpec struct {
	ID           string        `json:"id"`
	Title        string        `json:"title"`
	Prompt       string        `json:"prompt"`
	Worker       string        `json:"worker,omitempty"`        // optional per-subtask specialist override
	Needs        []string      `json:"needs,omitempty"`         // DAG dependencies — subtask IDs that must complete first
	FilesTouched []string      `json:"files_touched,omitempty"` // expected paths mutated by this subtask (for conflict & auto-isolation analysis)
	Gate         *Gate         `json:"gate,omitempty"`          // optional verification gate run after the subtask
	Timeout      time.Duration `json:"timeout,omitempty"`       // per-subtask override of RunRequest.SubtaskTimeout
	// Isolation overrides RunRequest.Isolation.Mode for this subtask:
	// "none" runs it in the shared working directory, "worktree" in its own
	// workspace. Empty inherits the run's setting.
	Isolation string `json:"isolation,omitempty"`
	// PriorNeeds carries dependency IDs that already completed in an earlier
	// crashed session (populated by BuildResumeRunRequest so upstream context
	// is injected without tripping intra-plan DAG validation).
	PriorNeeds []string `json:"-"`
}

// WorkerSpecialist describes an available provider to the AI Director planner
// when heterogeneous multi-agent routing is enabled.
type WorkerSpecialist struct {
	Name      string
	Strengths string
}

// Gate is a verification step that runs after a subtask completes. A non-zero
// exit blocks downstream subtasks. When RetryProducer is true the producing
// subtask is re-run with the gate's output appended to its prompt, up to
// MaxRetries times.
type Gate struct {
	Cmd string `json:"cmd"`
	// Args, when non-empty, causes Cmd to be executed directly with these
	// arguments instead of being interpreted by `sh -c`. Direct execution
	// avoids shell-quoting hazards when the binary and arguments are known
	// up front (mirrors ToolSpec's non-ShellMode path).
	Args          []string      `json:"args,omitempty"`
	Timeout       time.Duration `json:"timeout,omitempty"`
	RetryProducer bool          `json:"retry_producer,omitempty"`
	MaxRetries    int           `json:"max_retries,omitempty"`
}

// Plan is what the planner LLM is asked to produce.
type Plan struct {
	Subtasks []SubtaskSpec `json:"subtasks"`
}

// plannerPrompt is rendered once per run; it instructs the chosen provider to
// return strict JSON suitable for json.Unmarshal'ing into a Plan.
const plannerPromptTmpl = `You are the planning step of an agent orchestrator called uta.

Your job: decompose the user's goal into between 1 and %d independent subtasks
that can run in parallel. Each subtask must be entirely self-contained — the
worker that executes it will NOT see other subtasks' outputs or the original
goal in any other way than what you write into its prompt.

Respond with ONLY a single JSON object, no prose, no markdown, no code fences.
The object MUST match this shape:

{
  "subtasks": [
    {"id": "s1", "title": "<short label>", "prompt": "<full instructions for the worker>"}
  ]
}

If the goal is small enough that decomposition would just add overhead, return
exactly one subtask that restates the goal.

Goal:
%s`

// RenderPlannerPrompt builds the prompt that goes to the planner provider.
func RenderPlannerPrompt(goal string, maxSubtasks int) string {
	if maxSubtasks <= 0 {
		maxSubtasks = 8
	}
	return fmt.Sprintf(plannerPromptTmpl, maxSubtasks, strings.TrimSpace(goal))
}

const dagPlannerPromptTmpl = `You are the AI Director planning step of an agent orchestrator called uta.

Your job: decompose the user's goal into between 1 and %d subtasks organized as a Directed Acyclic Graph (DAG). Subtasks can run in parallel (empty "needs": []) or sequentially based on declared dependencies ("needs": ["s1"]).

Rules for high-reliability orchestration:
1. Assign disjoint file ownership ("files_touched") across parallel subtasks in the same wave so concurrent workers do not edit the same file.
2. Subtasks that depend on earlier subtasks must list their IDs in "needs". Upstream outputs will automatically be distilled and passed to downstream subtasks.
3. For code-modifying subtasks when a project test/build command is known, you may attach an optional deterministic verification "gate" ({"cmd": "<test cmd>", "retry_producer": true}).
4. If the goal is small enough that decomposition would only add overhead, return exactly one subtask with "needs": [].

Respond with ONLY a single JSON object, no prose, no markdown, no code fences.
The object MUST match this shape:

{
  "subtasks": [
    {
      "id": "s1",
      "title": "<short label>",
      "prompt": "<full self-contained instructions naming exact files/packages>",
      "needs": [],
      "files_touched": ["path/to/file.go"]
    },
    {
      "id": "s2",
      "title": "<short label>",
      "prompt": "<full instructions building on s1>",
      "needs": ["s1"],
      "files_touched": ["path/to/file_test.go"],
      "gate": {"cmd": "go test ./...", "retry_producer": true}
    }
  ]
}

Goal:
%s`

// RenderDAGPlannerPrompt builds the prompt that instructs the planner to produce a DAG plan.
func RenderDAGPlannerPrompt(goal string, maxSubtasks int) string {
	if maxSubtasks <= 0 {
		maxSubtasks = 8
	}
	return fmt.Sprintf(dagPlannerPromptTmpl, maxSubtasks, strings.TrimSpace(goal))
}

// RenderPlannerPromptForStrategy returns the appropriate planner prompt based
// on strategy. Both "" (auto-director default) and "dag" use the DAG-capable
// prompt because flat parallel fan-out is simply a DAG with empty `needs: []`,
// while explicit "fanout" renders the legacy flat-fanout prompt.
func RenderPlannerPromptForStrategy(goal string, maxSubtasks int, strategy string) string {
	if strings.EqualFold(strategy, "fanout") || strings.EqualFold(strategy, "race") {
		return RenderPlannerPrompt(goal, maxSubtasks)
	}
	return RenderDAGPlannerPrompt(goal, maxSubtasks)
}

// RenderDirectorPlannerPrompt enriches the planner prompt with the repository's
// structural map and, when heterogeneous multi-agent routing is enabled across
// >=2 available providers, the specialist roster so the AI Director can cast
// each subtask's "worker" field to the best agent.
func RenderDirectorPlannerPrompt(goal string, maxSubtasks int, strategy string, repoMap RepoMap, specialists []WorkerSpecialist) string {
	var prefix strings.Builder
	if rm := repoMap.Render(); rm != "" {
		prefix.WriteString(rm)
	}
	if len(specialists) >= 2 {
		prefix.WriteString("## Available Specialist Worker Agents\n")
		prefix.WriteString("You may optionally set `\"worker\": \"<name>\"` on any subtask to route it to the best specialist:\n")
		for _, sp := range specialists {
			fmt.Fprintf(&prefix, "- `%s`: %s\n", sp.Name, sp.Strengths)
		}
		prefix.WriteString("\n")
	}
	return prefix.String() + RenderPlannerPromptForStrategy(goal, maxSubtasks, strategy)
}

// ParsePlan extracts a Plan from a planner's free-form output. It's
// deliberately permissive: it locates the first '{' to the last '}' in the
// payload (so accidental prose around the JSON object is tolerated) and then
// json.Unmarshals. Returns an error wrapping ErrPlanUnparseable if no valid
// shape can be recovered.
func ParsePlan(text string) (Plan, error) {
	candidate, ok := findJSONObjectByKey(text, "subtasks")
	if !ok {
		start := strings.Index(text, "{")
		end := strings.LastIndex(text, "}")
		if start < 0 || end <= start {
			return Plan{}, fmt.Errorf("no JSON object found: %w", ErrPlanUnparseable)
		}
		candidate = text[start : end+1]
	}
	var p Plan
	if err := json.Unmarshal([]byte(candidate), &p); err != nil {
		return Plan{}, fmt.Errorf("unmarshal plan: %w: %v", ErrPlanUnparseable, err)
	}
	if len(p.Subtasks) == 0 {
		return Plan{}, fmt.Errorf("plan has zero subtasks: %w", ErrPlanUnparseable)
	}
	// Ensure every subtask has at least an id + prompt; fill blanks defensively.
	for i := range p.Subtasks {
		if strings.TrimSpace(p.Subtasks[i].Prompt) == "" {
			return Plan{}, fmt.Errorf("subtask %d has empty prompt: %w", i, ErrPlanUnparseable)
		}
		if strings.TrimSpace(p.Subtasks[i].ID) == "" {
			p.Subtasks[i].ID = fmt.Sprintf("s%d", i+1)
		}
		if !isValidSubtaskID(p.Subtasks[i].ID) {
			return Plan{}, fmt.Errorf("subtask %d has invalid id %q (allowed: A-Z a-z 0-9 . _ -, max 64): %w", i, p.Subtasks[i].ID, ErrPlanUnparseable)
		}
		if strings.TrimSpace(p.Subtasks[i].Title) == "" {
			p.Subtasks[i].Title = p.Subtasks[i].ID
		}
	}
	return p, nil
}

// isValidSubtaskID restricts planner-supplied IDs to characters that are safe
// across every downstream use (map keys, artifact filenames, JSON event
// payloads, dependency references). Spaces and other punctuation are rejected
// to keep the DAG robust. Auto-generated fallback IDs ("s1", "s2", ...) are
// always valid by construction.
func isValidSubtaskID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '.':
		default:
			return false
		}
	}
	return true
}

// FallbackPlan is what the supervisor uses when planning fails: a single
// subtask that just forwards the user's goal verbatim.
func FallbackPlan(goal string) Plan {
	return Plan{Subtasks: []SubtaskSpec{{
		ID:     "s1",
		Title:  "answer goal directly",
		Prompt: strings.TrimSpace(goal),
	}}}
}

// ErrPlanUnparseable signals the planner returned something we couldn't turn
// into a Plan. Callers fall back to FallbackPlan and emit plan_fallback.
var ErrPlanUnparseable = errors.New("plan unparseable")
