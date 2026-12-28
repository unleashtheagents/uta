package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/trajectory"
)

// newTestRenderer constructs a Renderer writing to an in-memory buffer with
// color forced off (via forceNoColor=true) and the writer not being a *os.File
// — so the autodetect TTY branch in NewRenderer also evaluates safely on
// CI/headless environments. Returns the buffer so callers can assert output.
func newTestRenderer(t *testing.T) (*Renderer, *bytes.Buffer) {
	t.Helper()
	t.Setenv("NO_COLOR", "")
	var buf bytes.Buffer
	r := NewRenderer(&buf, true)
	if r.color {
		t.Fatalf("expected color disabled when forceNoColor=true")
	}
	return r, &buf
}

// TestNewRenderer_ColorRules covers the three ways color is disabled:
// 1) the caller passes forceNoColor=true (e.g. --no-color flag),
// 2) the NO_COLOR env var is set (https://no-color.org/), and
// 3) the writer is a *os.File whose FD is not a terminal.
// A plain bytes.Buffer satisfies neither the env nor TTY branch, so the only
// thing that flips color off there is forceNoColor.
func TestNewRenderer_ColorRules(t *testing.T) {
	t.Run("force_no_color", func(t *testing.T) {
		t.Setenv("NO_COLOR", "")
		var buf bytes.Buffer
		r := NewRenderer(&buf, true)
		if r.color {
			t.Errorf("forceNoColor=true should disable color")
		}
	})
	t.Run("env_no_color", func(t *testing.T) {
		t.Setenv("NO_COLOR", "1")
		var buf bytes.Buffer
		r := NewRenderer(&buf, false)
		if r.color {
			t.Errorf("NO_COLOR env should disable color")
		}
	})
	t.Run("non_tty_file_falls_back", func(t *testing.T) {
		// Open a real file — its FD isn't a terminal in the test
		// process, so the isatty branch should clear color.
		t.Setenv("NO_COLOR", "")
		path := filepath.Join(t.TempDir(), "out.log")
		f, err := os.Create(path)
		if err != nil {
			t.Fatalf("create temp file: %v", err)
		}
		t.Cleanup(func() { _ = f.Close() })
		r := NewRenderer(f, false)
		if r.color {
			t.Errorf("expected color disabled when writer is a non-TTY *os.File")
		}
	})
	t.Run("buffer_writer_stays_color", func(t *testing.T) {
		// A bytes.Buffer is neither a *os.File nor blocked by env, so when
		// the caller explicitly opts in (forceNoColor=false, NO_COLOR unset),
		// color stays on.
		t.Setenv("NO_COLOR", "")
		var buf bytes.Buffer
		r := NewRenderer(&buf, false)
		if !r.color {
			t.Errorf("expected color enabled for non-file writer with no env override")
		}
	})
}

// TestRenderer_ColorHelpersNoColor confirms the color helpers are pure
// passthroughs when r.color is false — no ANSI escapes leak into plain-text
// output (CI logs, pipes, etc.).
func TestRenderer_ColorHelpersNoColor(t *testing.T) {
	r, _ := newTestRenderer(t)
	cases := []struct {
		name string
		got  string
	}{
		{"green", r.green("x")},
		{"red", r.red("x")},
		{"yellow", r.yellow("x")},
		{"cyan", r.cyan("x")},
		{"bold", r.bold("x")},
		{"dim", r.dim("x")},
	}
	for _, c := range cases {
		if c.got != "x" {
			t.Errorf("%s with color off = %q, want %q", c.name, c.got, "x")
		}
		if strings.Contains(c.got, "\x1b[") {
			t.Errorf("%s with color off leaked ANSI escape: %q", c.name, c.got)
		}
	}
}

// TestRenderer_ColorHelpersWithColor exercises the wrapping branch so the
// ANSI escape codes are actually applied when color is enabled.
func TestRenderer_ColorHelpersWithColor(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	var buf bytes.Buffer
	r := NewRenderer(&buf, false)
	if !r.color {
		t.Skip("color autodetect disabled in this environment; skipping")
	}
	got := r.green("ok")
	if !strings.Contains(got, ansiGreen) || !strings.HasSuffix(got, ansiReset) {
		t.Errorf("green('ok') = %q, want it wrapped with ansiGreen+ansiReset", got)
	}
}

// TestShowGoal_FormatsAndTruncates verifies the goal banner: it strips
// newlines (collapses to a single line), truncates overlong goals to 95
// chars + ellipsis, and renders the worker= sub-line. We use NoColor so we
// can assert plain substrings rather than ANSI-wrapped fragments.
func TestShowGoal_FormatsAndTruncates(t *testing.T) {
	r, buf := newTestRenderer(t)
	long := strings.Repeat("a", 200) + "\nmore"
	r.ShowGoal(long, "claude-default")
	out := buf.String()

	// First line: → + bolded goal. The total goal portion must be ≤96 chars
	// (95 + ellipsis) and must not contain a literal newline mid-goal.
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines (goal + worker), got %d: %q", len(lines), out)
	}
	if !strings.HasPrefix(lines[0], "→ ") {
		t.Errorf("goal line should start with arrow, got %q", lines[0])
	}
	if !strings.HasSuffix(lines[0], "…") {
		t.Errorf("oversized goal should end with ellipsis, got %q", lines[0])
	}
	// Body of the goal (without arrow prefix) should be exactly 96 runes:
	// 95 'a' chars + the ellipsis rune.
	body := strings.TrimPrefix(lines[0], "→ ")
	if got := runeLen(body); got != 96 {
		t.Errorf("truncated goal rune length = %d, want 96", got)
	}
	if !strings.Contains(lines[1], "worker=claude-default") {
		t.Errorf("worker line missing worker name: %q", lines[1])
	}
}

// TestShowGoal_ShortGoalUntouched confirms short goals pass through as-is —
// no truncation, no ellipsis — so the common case stays readable.
func TestShowGoal_ShortGoalUntouched(t *testing.T) {
	r, buf := newTestRenderer(t)
	r.ShowGoal("ship it", "w")
	out := buf.String()
	if !strings.Contains(out, "→ ship it\n") {
		t.Errorf("expected verbatim short goal, got %q", out)
	}
	if strings.Contains(out, "…") {
		t.Errorf("short goal should not be truncated: %q", out)
	}
}

// TestHandle_PlanFlow walks the GoalReceived → PlanProposed → SubtaskStarted
// → SubtaskCompleted → SynthesisStarted → SynthesisCompleted → RunCompleted
// sequence to exercise the happy-path phase transitions: each end-of-phase
// closes with ✓, subtask events emit dots, and the run terminates with
// "Done in …". Plain-text mode (color off) keeps assertions simple.
func TestHandle_PlanFlow(t *testing.T) {
	r, buf := newTestRenderer(t)

	emit := func(k trajectory.Kind, payload any) {
		var raw json.RawMessage
		if payload != nil {
			b, err := json.Marshal(payload)
			if err != nil {
				t.Fatalf("marshal %s: %v", k, err)
			}
			raw = b
		}
		r.handle(trajectory.Event{Kind: k, Ts: time.Now(), Payload: raw})
	}

	emit(trajectory.GoalReceived, nil)
	emit(trajectory.PlanProposed, map[string]any{
		"subtasks": []map[string]any{{"id": "a"}, {"id": "b"}},
		"source":   "workflow-yaml",
	})
	emit(trajectory.SubtaskStarted, nil)
	emit(trajectory.SubtaskCompleted, nil)
	emit(trajectory.SubtaskCompleted, nil)
	emit(trajectory.SynthesisStarted, nil)
	emit(trajectory.SynthesisCompleted, map[string]any{"chars": 1234, "mode": "summarize"})
	emit(trajectory.RunCompleted, map[string]any{"status": "ok", "subtasks": 2})

	out := buf.String()
	for _, want := range []string{
		"Planning",
		"2 subtasks (from workflow)",
		"Running 2 subtasks",
		"Synthesizing",
		"1234 chars",
		"Done in",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q\nfull output:\n%s", want, out)
		}
	}
	// Two SubtaskCompleted events should each render a bullet marker.
	if got := strings.Count(out, "•"); got < 2 {
		t.Errorf("expected ≥2 subtask-completion markers, got %d\nout: %s", got, out)
	}
}

// TestHandle_PlanProposedUnparseable feeds a deliberately-malformed payload
// to the PlanProposed branch. The renderer must not panic; it should fall
// back to a warning-suffixed phase close and still open the "Running
// subtasks" phase so subsequent dots have a home.
func TestHandle_PlanProposedUnparseable(t *testing.T) {
	r, buf := newTestRenderer(t)
	r.handle(trajectory.Event{Kind: trajectory.GoalReceived, Ts: time.Now()})
	r.handle(trajectory.Event{
		Kind:    trajectory.PlanProposed,
		Ts:      time.Now(),
		Payload: json.RawMessage(`not-json-at-all`),
	})
	out := buf.String()
	if !strings.Contains(out, "plan payload unparseable") {
		t.Errorf("expected unparseable-plan warning, got:\n%s", out)
	}
	if !strings.Contains(out, "Running subtasks") {
		t.Errorf("expected fallback 'Running subtasks' phase, got:\n%s", out)
	}
}

// TestHandle_SynthesisCompletedUnparseable confirms graceful handling when
// the synthesis-completed payload can't be decoded. The renderer must close
// the current phase with a yellow warning suffix rather than panicking on
// the nil unmarshal target.
func TestHandle_SynthesisCompletedUnparseable(t *testing.T) {
	r, buf := newTestRenderer(t)
	r.handle(trajectory.Event{Kind: trajectory.SynthesisStarted, Ts: time.Now()})
	r.handle(trajectory.Event{
		Kind:    trajectory.SynthesisCompleted,
		Ts:      time.Now(),
		Payload: json.RawMessage(`{`),
	})
	out := buf.String()
	if !strings.Contains(out, "synth payload unparseable") {
		t.Errorf("expected synth payload warning, got:\n%s", out)
	}
}

// TestHandle_RunCompletedPartial verifies the "partial" branch — at least
// one subtask failed but the run reached completion. The output should
// surface the ◐ marker and word "Partial" with the subtask count so an
// operator scanning logs can tell at a glance.
func TestHandle_RunCompletedPartial(t *testing.T) {
	r, buf := newTestRenderer(t)
	r.handle(trajectory.Event{
		Kind:    trajectory.RunCompleted,
		Ts:      time.Now(),
		Payload: mustJSON(t, map[string]any{"status": "partial", "subtasks": 3}),
	})
	out := buf.String()
	if !strings.Contains(out, "◐") {
		t.Errorf("partial run should render ◐ marker; got: %s", out)
	}
	if !strings.Contains(out, "Partial: 3 subtasks") {
		t.Errorf("partial summary missing subtask count; got: %s", out)
	}
}

// TestHandle_RunFailed verifies the failure terminal: regardless of any
// open phase, the renderer closes it (without crashing) and prints a
// red ✗ "Run failed" banner.
func TestHandle_RunFailed(t *testing.T) {
	r, buf := newTestRenderer(t)
	// Open a phase first so the endPhaseLocked branch runs.
	r.handle(trajectory.Event{Kind: trajectory.GoalReceived, Ts: time.Now()})
	r.handle(trajectory.Event{Kind: trajectory.RunFailed, Ts: time.Now()})
	out := buf.String()
	if !strings.Contains(out, "✗") || !strings.Contains(out, "Run failed") {
		t.Errorf("expected failure banner, got:\n%s", out)
	}
}

// TestHandle_RunCancelled is the user-cancellation counterpart to RunFailed:
// yellow × marker and "Run cancelled" wording.
func TestHandle_RunCancelled(t *testing.T) {
	r, buf := newTestRenderer(t)
	r.handle(trajectory.Event{Kind: trajectory.GoalReceived, Ts: time.Now()})
	r.handle(trajectory.Event{Kind: trajectory.RunCancelled, Ts: time.Now()})
	out := buf.String()
	if !strings.Contains(out, "×") || !strings.Contains(out, "Run cancelled") {
		t.Errorf("expected cancellation banner, got:\n%s", out)
	}
}

// TestHandle_PlanFallback exercises the planner-output-unparseable bus event
// (distinct from a malformed PlanProposed payload). The renderer should emit
// the fallback warning and open a single-subtask phase.
func TestHandle_PlanFallback(t *testing.T) {
	r, buf := newTestRenderer(t)
	r.handle(trajectory.Event{Kind: trajectory.GoalReceived, Ts: time.Now()})
	r.handle(trajectory.Event{Kind: trajectory.PlanFallback, Ts: time.Now()})
	out := buf.String()
	if !strings.Contains(out, "planner output unparseable") {
		t.Errorf("expected planner-fallback warning, got:\n%s", out)
	}
	if !strings.Contains(out, "Running 1 subtask") {
		t.Errorf("expected fallback subtask phase, got:\n%s", out)
	}
}

// TestHandle_CapabilityGateDeniedAndFailures covers the in-phase markers for
// denied tool calls (yellow x) and failed subtasks (red !). Both depend on
// an active phase, so we open Planning first.
func TestHandle_CapabilityGateDeniedAndFailures(t *testing.T) {
	r, buf := newTestRenderer(t)
	r.handle(trajectory.Event{Kind: trajectory.GoalReceived, Ts: time.Now()})
	r.handle(trajectory.Event{Kind: trajectory.CapabilityGateDenied, Ts: time.Now()})
	r.handle(trajectory.Event{Kind: trajectory.SubtaskFailed, Ts: time.Now()})
	out := buf.String()
	if !strings.Contains(out, "x") {
		t.Errorf("expected capability-denied marker 'x', got:\n%s", out)
	}
	if !strings.Contains(out, "!") {
		t.Errorf("expected subtask-failed marker '!', got:\n%s", out)
	}
}

// TestHandle_DotMarkersIgnoredWithoutPhase guards the dotLocked early-return:
// when no phase is open, streaming events must not write anything (the
// renderer's contract is that dots only appear inside an active phase line).
func TestHandle_DotMarkersIgnoredWithoutPhase(t *testing.T) {
	r, buf := newTestRenderer(t)
	for _, k := range []trajectory.Kind{
		trajectory.SubtaskStdout,
		trajectory.SubtaskAssistantText,
		trajectory.SubtaskToolCall,
		trajectory.SubtaskToolResult,
		trajectory.SubtaskCompleted,
		trajectory.SubtaskFailed,
		trajectory.CapabilityGateDenied,
	} {
		r.handle(trajectory.Event{Kind: k, Ts: time.Now()})
	}
	if buf.Len() != 0 {
		t.Errorf("expected no output for dot events without an active phase, got %q", buf.String())
	}
}

// TestSubscribe_DrainsAndFinishes wires the renderer to a real Bus, publishes
// a minimal happy-path sequence, then shuts the bus down. The done channel
// must close, proving the goroutine drains cleanly and finish() runs.
func TestSubscribe_DrainsAndFinishes(t *testing.T) {
	r, buf := newTestRenderer(t)
	bus := trajectory.NewBus()
	done := r.Subscribe(bus)

	bus.Publish(trajectory.Event{Kind: trajectory.GoalReceived, Ts: time.Now()})
	bus.Publish(trajectory.Event{
		Kind:    trajectory.RunCompleted,
		Ts:      time.Now(),
		Payload: mustJSON(t, map[string]any{"status": "ok", "subtasks": 0}),
	})
	bus.Shutdown()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("renderer did not finish after bus shutdown")
	}
	if !strings.Contains(buf.String(), "Done in") {
		t.Errorf("expected terminal banner in output, got:\n%s", buf.String())
	}
}

// TestFinish_FlushesOpenPhase verifies finish() emits a trailing newline
// when the bus shuts down mid-phase (e.g. process killed) so the next
// terminal write doesn't smash into the dot line.
func TestFinish_FlushesOpenPhase(t *testing.T) {
	r, buf := newTestRenderer(t)
	r.handle(trajectory.Event{Kind: trajectory.GoalReceived, Ts: time.Now()})
	prefix := buf.String()
	r.finish()
	if !strings.HasSuffix(buf.String(), "\n") {
		t.Errorf("finish() should flush a newline; output was %q", buf.String())
	}
	if r.phase != "" {
		t.Errorf("finish() should clear phase; got %q", r.phase)
	}
	if len(buf.String()) <= len(prefix) {
		t.Errorf("finish() wrote nothing despite open phase: before=%q after=%q", prefix, buf.String())
	}
}

// TestHandle_SessionAnnouncedOnce verifies the session id is printed on the
// first GoalReceived, repeated only when a handoff chain switches to a new
// session id, and never duplicated for the same session.
func TestHandle_SessionAnnouncedOnce(t *testing.T) {
	r, buf := newTestRenderer(t)
	r.handle(trajectory.Event{Kind: trajectory.GoalReceived, Ts: time.Now(), SessionID: "aaaabbbbccccdddd"})
	r.handle(trajectory.Event{Kind: trajectory.GoalReceived, Ts: time.Now(), SessionID: "aaaabbbbccccdddd"})
	r.handle(trajectory.Event{Kind: trajectory.GoalReceived, Ts: time.Now(), SessionID: "eeeeffff00001111"})
	out := buf.String()
	if got := strings.Count(out, "session=aaaabbbb"); got != 1 {
		t.Errorf("expected first session announced exactly once, got %d\nout: %s", got, out)
	}
	if got := strings.Count(out, "session=eeeeffff"); got != 1 {
		t.Errorf("expected handoff session announced once, got %d\nout: %s", got, out)
	}
}

// TestHandle_BudgetEventsInterject covers the budget warning / exhausted
// branches: both must surface their message mid-phase and re-open the phase
// label so subsequent dots still have a home line.
func TestHandle_BudgetEventsInterject(t *testing.T) {
	r, buf := newTestRenderer(t)
	r.handle(trajectory.Event{Kind: trajectory.GoalReceived, Ts: time.Now()})
	r.handle(trajectory.Event{
		Kind:    trajectory.BudgetWarning,
		Ts:      time.Now(),
		Payload: mustJSON(t, map[string]any{"message": "tokens budget 80% consumed (used=800, cap=1000)"}),
	})
	r.handle(trajectory.Event{
		Kind:    trajectory.BudgetExhausted,
		Ts:      time.Now(),
		Payload: mustJSON(t, map[string]any{"message": "tokens cap reached"}),
	})
	out := buf.String()
	if !strings.Contains(out, "tokens budget 80% consumed") {
		t.Errorf("expected budget warning surfaced, got:\n%s", out)
	}
	if !strings.Contains(out, "budget exhausted: tokens cap reached") {
		t.Errorf("expected budget exhausted surfaced, got:\n%s", out)
	}
	// Phase label re-printed after each interjection (initial + 2 interjects).
	if got := strings.Count(out, "Planning…"); got != 3 {
		t.Errorf("expected phase label re-opened after interjections (3 total), got %d\nout: %s", got, out)
	}
}

// TestHandle_DoneLineIncludesUsage verifies token/cost accumulation from
// subtask_completed payloads lands in the final Done banner.
func TestHandle_DoneLineIncludesUsage(t *testing.T) {
	r, buf := newTestRenderer(t)
	r.handle(trajectory.Event{Kind: trajectory.GoalReceived, Ts: time.Now()})
	r.handle(trajectory.Event{
		Kind:    trajectory.SubtaskCompleted,
		Ts:      time.Now(),
		Payload: mustJSON(t, map[string]any{"tokens_in": 10_000, "tokens_out": 2_345, "usd_cents": 23}),
	})
	r.handle(trajectory.Event{
		Kind:    trajectory.RunCompleted,
		Ts:      time.Now(),
		Payload: mustJSON(t, map[string]any{"status": "completed", "subtasks": 1}),
	})
	out := buf.String()
	if !strings.Contains(out, "12.3k tokens") {
		t.Errorf("expected token total in Done line, got:\n%s", out)
	}
	if !strings.Contains(out, "~$0.23") {
		t.Errorf("expected cost in Done line, got:\n%s", out)
	}
}

// TestHumanCount pins the compact-number formatting used in status lines.
func TestHumanCount(t *testing.T) {
	cases := []struct {
		n    int64
		want string
	}{
		{0, "0"}, {999, "999"}, {1000, "1.0k"}, {12345, "12.3k"}, {2_500_000, "2.5M"},
	}
	for _, c := range cases {
		if got := humanCount(c.n); got != c.want {
			t.Errorf("humanCount(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}

// ---- helpers -------------------------------------------------------------

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func runeLen(s string) int { return len([]rune(s)) }

// TestHandle_AssistantTextStreamsWhenSingleSubtask covers the live-prose
// path: with exactly one subtask in flight the worker's text renders as
// dim gutter lines; with two in flight it degrades to dots.
func TestHandle_AssistantTextStreamsWhenSingleSubtask(t *testing.T) {
	r, buf := newTestRenderer(t)
	emit := func(k trajectory.Kind, subtaskID string, payload any) {
		var raw json.RawMessage
		if payload != nil {
			b, _ := json.Marshal(payload)
			raw = b
		}
		r.handle(trajectory.Event{Kind: k, SubtaskID: subtaskID, Ts: time.Now(), Payload: raw})
	}

	emit(trajectory.GoalReceived, "", nil)
	emit(trajectory.PlanProposed, "", map[string]any{"subtasks": []map[string]any{{"id": "a"}}})
	emit(trajectory.SubtaskStarted, "s1", nil)
	emit(trajectory.SubtaskAssistantText, "s1", map[string]string{"text": "Hello there\nsecond line"})
	if out := buf.String(); !strings.Contains(out, "│ Hello there") || !strings.Contains(out, "│ second line") {
		t.Fatalf("single-stream text should render as gutter prose, got:\n%s", out)
	}
	// A second in-flight subtask switches back to dots.
	emit(trajectory.SubtaskStarted, "s2", nil)
	before := buf.Len()
	emit(trajectory.SubtaskAssistantText, "s2", map[string]string{"text": "interleaved"})
	if got := buf.String()[before:]; strings.Contains(got, "interleaved") {
		t.Errorf("parallel subtasks must not stream prose, got %q", got)
	}
	// Completing s1 makes s2 the single stream again.
	emit(trajectory.SubtaskCompleted, "s1", nil)
	emit(trajectory.SubtaskAssistantText, "s2", map[string]string{"text": "back to prose"})
	if !strings.Contains(buf.String(), "│ back to prose") {
		t.Errorf("streaming should resume once one subtask remains:\n%s", buf.String())
	}
}

func TestHandle_MultiLaneParallelCalloutsAndSubCentExactUSD(t *testing.T) {
	r, buf := newTestRenderer(t)
	emit := func(k trajectory.Kind, subtaskID string, payload any) {
		var raw json.RawMessage
		if payload != nil {
			b, _ := json.Marshal(payload)
			raw = b
		}
		r.handle(trajectory.Event{Kind: k, SubtaskID: subtaskID, Ts: time.Now(), Payload: raw})
	}

	emit(trajectory.GoalReceived, "", nil)
	emit(trajectory.PlanProposed, "", map[string]any{
		"subtasks": []map[string]any{
			{"id": "s1", "title": "Audit auth", "worker": "claude"},
			{"id": "s2", "title": "Write tests", "worker": "codex", "needs": []string{"s1"}, "gate": map[string]any{"cmd": "go test ./..."}},
		},
	})
	emit(trajectory.SubtaskStarted, "uuid-1", map[string]any{"spec_id": "s1", "title": "Audit auth", "worker": "claude"})
	emit(trajectory.SubtaskStarted, "uuid-2", map[string]any{"spec_id": "s2", "title": "Write tests", "worker": "codex"})
	emit(trajectory.SubtaskToolCall, "uuid-2", map[string]any{"tool_name": "run_command", "arguments": `{"command":"go test ./..."}`})
	emit(trajectory.GatePassed, "uuid-2", map[string]any{"cmd": "go test ./..."})
	emit(trajectory.SubtaskCompleted, "uuid-1", map[string]any{"spec_id": "s1", "tokens_in": 400, "tokens_out": 100, "exact_usd": 0.0021})
	emit(trajectory.SubtaskCompleted, "uuid-2", map[string]any{"spec_id": "s2", "tokens_in": 500, "tokens_out": 200, "exact_usd": 0.0021})
	emit(trajectory.RunCompleted, "", map[string]any{"status": "completed", "subtasks": 2})

	out := buf.String()
	for _, want := range []string{
		"[s1] Audit auth (@claude)",
		"[s2] Write tests (@codex) ← s1 [gate: go test ./...]",
		"[s2] ⚙ run_command go test ./...",
		"[s2] gate passed: go test ./...",
		"[s1] Audit auth (1/2) @claude",
		"1.2k tokens, ~$0.0042",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("multi-lane output missing %q\nfull output:\n%s", want, out)
		}
	}
}

func TestHandle_SubtaskCompletedIncludesLaneElapsedDuration(t *testing.T) {
	r, buf := newTestRenderer(t)
	t0 := time.Date(2026, 12, 24, 5, 30, 0, 0, time.UTC)

	r.handle(trajectory.Event{Kind: trajectory.GoalReceived, Ts: t0})
	r.handle(trajectory.Event{
		Kind: trajectory.PlanProposed,
		Ts:   t0,
		Payload: mustJSON(t, map[string]any{
			"subtasks": []map[string]any{
				{"id": "s1", "title": "Audit auth", "worker": "claude"},
				{"id": "s2", "title": "Write tests", "worker": "codex"},
			},
		}),
	})
	r.handle(trajectory.Event{
		Kind:      trajectory.SubtaskStarted,
		SubtaskID: "uuid-1",
		Ts:        t0,
		Payload:   mustJSON(t, map[string]any{"spec_id": "s1", "title": "Audit auth", "worker": "claude"}),
	})
	r.handle(trajectory.Event{
		Kind:      trajectory.SubtaskCompleted,
		SubtaskID: "uuid-1",
		Ts:        t0.Add(1400 * time.Millisecond),
		Payload:   mustJSON(t, map[string]any{"spec_id": "s1"}),
	})

	out := buf.String()
	if !strings.Contains(out, "[s1] Audit auth (1/2) @claude (1.4s)") {
		t.Fatalf("expected (1.4s) elapsed duration on completed lane callout, got:\n%s", out)
	}
}

func TestFormatActiveLanes_LiveElapsedAndTools(t *testing.T) {
	r, _ := newTestRenderer(t)
	if got := r.FormatActiveLanes(); got != "" {
		t.Fatalf("FormatActiveLanes() when idle = %q, want empty", got)
	}

	t0 := time.Date(2026, 12, 24, 5, 30, 0, 0, time.UTC)
	r.handle(trajectory.Event{Kind: trajectory.GoalReceived, Ts: t0})
	r.handle(trajectory.Event{
		Kind: trajectory.PlanProposed,
		Ts:   t0,
		Payload: mustJSON(t, map[string]any{
			"subtasks": []map[string]any{
				{"id": "s1", "title": "Audit auth", "worker": "claude"},
				{"id": "s2", "title": "Write tests", "worker": "codex"},
				{"id": "s3", "title": "Polish docs", "worker": "gemini"},
			},
		}),
	})
	r.handle(trajectory.Event{
		Kind:      trajectory.SubtaskStarted,
		SubtaskID: "uuid-2",
		Ts:        t0.Add(600 * time.Millisecond),
		Payload:   mustJSON(t, map[string]any{"spec_id": "s2", "title": "Write tests", "worker": "codex"}),
	})
	r.handle(trajectory.Event{
		Kind:      trajectory.SubtaskStarted,
		SubtaskID: "uuid-1",
		Ts:        t0,
		Payload:   mustJSON(t, map[string]any{"spec_id": "s1", "title": "Audit auth", "worker": "claude"}),
	})
	r.handle(trajectory.Event{
		Kind:      trajectory.SubtaskToolCall,
		SubtaskID: "uuid-2",
		Ts:        t0.Add(700 * time.Millisecond),
		Payload:   mustJSON(t, map[string]any{"tool_name": "run_command", "arguments": `{"command":"go test ./..."}`}),
	})

	got := r.formatActiveLanesAt(t0.Add(1400 * time.Millisecond))
	want := "2 active (0/3 done): [s1 @claude 1.4s] [s2 @codex · run_command 0.8s]"
	if got != want {
		t.Fatalf("formatActiveLanesAt() = %q, want %q", got, want)
	}
	if live := r.FormatActiveLanes(); !strings.Contains(live, "2 active (0/3 done):") {
		t.Fatalf("FormatActiveLanes() = %q, expected active header", live)
	}

	// Completing s1 updates done count and removes s1 from active lanes.
	r.handle(trajectory.Event{
		Kind:      trajectory.SubtaskCompleted,
		SubtaskID: "uuid-1",
		Ts:        t0.Add(2 * time.Second),
		Payload:   mustJSON(t, map[string]any{"spec_id": "s1"}),
	})
	gotAfter := r.formatActiveLanesAt(t0.Add(2600 * time.Millisecond))
	wantAfter := "1 active (1/3 done): [s2 @codex · run_command 2.0s]"
	if gotAfter != wantAfter {
		t.Fatalf("formatActiveLanesAt() after s1 completed = %q, want %q", gotAfter, wantAfter)
	}
}

func TestRenderer_TTYHeartbeatSpinnerAndCleanClear(t *testing.T) {
	r, buf := newTestRenderer(t)
	r.isTTY = true
	r.heartbeatInterval = 20 * time.Millisecond

	t0 := time.Now().Add(-5 * time.Second)
	r.handle(trajectory.Event{Kind: trajectory.GoalReceived, Ts: t0})
	r.handle(trajectory.Event{
		Kind: trajectory.PlanProposed,
		Ts:   t0,
		Payload: mustJSON(t, map[string]any{
			"subtasks": []map[string]any{
				{"id": "s1", "title": "Audit auth", "worker": "claude"},
				{"id": "s2", "title": "Write tests", "worker": "codex"},
			},
		}),
	})
	r.handle(trajectory.Event{
		Kind:      trajectory.SubtaskStarted,
		SubtaskID: "uuid-1",
		Ts:        t0,
		Payload:   mustJSON(t, map[string]any{"spec_id": "s1", "title": "Audit auth", "worker": "claude"}),
	})
	r.handle(trajectory.Event{
		Kind:      trajectory.SubtaskStarted,
		SubtaskID: "uuid-2",
		Ts:        t0,
		Payload:   mustJSON(t, map[string]any{"spec_id": "s2", "title": "Write tests", "worker": "codex"}),
	})

	// Force lastEventAt back slightly so an immediate heartbeat tick renders.
	r.mu.Lock()
	r.lastEventAt = t0
	r.mu.Unlock()

	r.heartbeatTickAt(t0.Add(1500 * time.Millisecond))
	r.heartbeatTickAt(t0.Add(2500 * time.Millisecond))

	out := buf.String()
	for _, want := range []string{
		"\r\x1b[2K  ⠋ Running 2 subtasks… 2 active (0/2 done): [s1 @claude 1.5s] [s2 @codex 1.5s]",
		"\r\x1b[2K  ⠙ Running 2 subtasks… 2 active (0/2 done): [s1 @claude 2.5s] [s2 @codex 2.5s]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("TTY heartbeat output missing %q:\n%q", want, out)
		}
	}

	// Completing a lane must clear the transient spinner line first.
	before := buf.Len()
	r.handle(trajectory.Event{
		Kind:      trajectory.SubtaskCompleted,
		SubtaskID: "uuid-1",
		Ts:        t0.Add(3 * time.Second),
		Payload:   mustJSON(t, map[string]any{"spec_id": "s1"}),
	})
	delta := buf.String()[before:]
	if !strings.HasPrefix(delta, "\r\x1b[2K") {
		t.Errorf("expected transient spinner cleared with \\r\\x1b[2K before milestone, got %q", delta)
	}
}

func TestProgress_TruncateRunesANSIClosesReset(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		limit     int
		want      string
		wantReset bool
	}{
		{
			name:      "single_color_truncated",
			in:        ansiRed + strings.Repeat("a", 40) + ansiReset,
			limit:     8,
			want:      ansiRed + "aaaaaaaa…" + ansiReset,
			wantReset: true,
		},
		{
			name:      "multi_segment_truncated_in_second_segment",
			in:        ansiGreen + "✓ " + ansiReset + ansiDim + "gate passed: go test ./..." + ansiReset,
			limit:     10,
			want:      ansiGreen + "✓ " + ansiReset + ansiDim + "gate pas…" + ansiReset,
			wantReset: true,
		},
		{
			name:      "multi_segment_truncated_on_first_segment_boundary",
			in:        ansiGreen + "✓ " + ansiReset + ansiDim + "gate passed" + ansiReset,
			limit:     2,
			want:      ansiGreen + "✓ …" + ansiReset,
			wantReset: true,
		},
		{
			name:      "multibyte_utf8_with_ansi",
			in:        ansiYellow + "⚠ 日本語テスト長い文字列" + ansiReset,
			limit:     5,
			want:      ansiYellow + "⚠ 日本語…" + ansiReset,
			wantReset: true,
		},
		{
			name:      "unclosed_ansi_still_closes_on_truncate",
			in:        ansiCyan + "unclosed long message",
			limit:     8,
			want:      ansiCyan + "unclosed…" + ansiReset,
			wantReset: true,
		},
		{
			name:      "ansi_string_within_visible_limit_untouched",
			in:        ansiGreen + "short" + ansiReset,
			limit:     5,
			want:      ansiGreen + "short" + ansiReset,
			wantReset: true,
		},
		{
			name:      "plain_text_truncated_without_ansi",
			in:        "hello world",
			limit:     5,
			want:      "hello…",
			wantReset: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := truncateRunes(tc.in, tc.limit)
			if got != tc.want {
				t.Errorf("truncateRunes(%q, %d) =\n  got:  %q\n  want: %q", tc.in, tc.limit, got, tc.want)
			}
			if tc.wantReset && !strings.HasSuffix(got, ansiReset) {
				t.Errorf("truncated ANSI string must close with \\x1b[0m, got %q", got)
			}
			if !tc.wantReset && strings.Contains(got, "\x1b[") {
				t.Errorf("plain string truncation must not inject ANSI escapes, got %q", got)
			}
		})
	}
}

func TestProgress_InterjectANSINeverBleedsAndRefreshesWidth(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	var buf bytes.Buffer
	r := NewRenderer(&buf, false)
	if !r.color {
		t.Skip("color autodetect disabled in this environment")
	}

	curWidth := 80
	r.width = curWidth
	r.widthFn = func() int { return curWidth }

	r.handle(trajectory.Event{Kind: trajectory.GoalReceived, Ts: time.Now()})
	// Simulate terminal shrinking mid-run (e.g. split pane / window resize).
	curWidth = 24
	before := buf.Len()
	r.handle(trajectory.Event{
		Kind:    trajectory.BudgetExhausted,
		Ts:      time.Now(),
		Payload: mustJSON(t, map[string]any{"message": "token budget cap reached after many subtasks"}),
	})
	delta := buf.String()[before:]

	// Find the interjected budget line (between the initial newline and the restored phase prompt).
	lines := strings.Split(delta, "\n")
	var interjectLine string
	for _, ln := range lines {
		if strings.Contains(ln, "✗ budget") {
			interjectLine = ln
			break
		}
	}
	if interjectLine == "" {
		t.Fatalf("expected interjected budget line in %q", delta)
	}
	if !strings.HasSuffix(interjectLine, "…"+ansiReset) {
		t.Errorf("truncated ANSI interjection must end with …\\x1b[0m to prevent color bleed, got %q", interjectLine)
	}
	if r.width != 24 {
		t.Errorf("expected renderer width refreshed to 24, got %d", r.width)
	}
}
