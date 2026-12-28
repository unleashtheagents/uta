package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/policy"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

// fakeShellBackend records every dispatch so tests can assert routing
// without touching providers, the store, or the engine.
type fakeShellBackend struct {
	turns     []string    // ExecTurn goals
	turnsAs   [][2]string // ExecTurnAs (worker, goal)
	localCmds []string    // LocalExec command lines
	turnErr   error       // returned from ExecTurn/ExecTurnAs
	attachErr error       // returned from Attach
	workerErr error       // returned from SetWorker
	modelErr  error       // returned from SetModel

	worker     string
	session    string
	mode       string
	model      string
	tools      []string
	workdir    string
	newCalls   int
	missions   []string        // RunMissionFile calls as "run:path" / "check:path"
	agents     map[string]bool // HasAgent answers; nil means every name is an agent
	direct     bool
	planStudio bool
	fanouts    []string
	images     []string // Vision calls as "path|prompt"
	steers     []string // Steer calls as "note:<text>" or "pause"
	steerErr   error
}

func (f *fakeShellBackend) Direct() bool          { return f.direct }
func (f *fakeShellBackend) SetDirect(on bool)     { f.direct = on }
func (f *fakeShellBackend) PlanStudio() bool      { return f.planStudio }
func (f *fakeShellBackend) SetPlanStudio(on bool) { f.planStudio = on }
func (f *fakeShellBackend) ExecFanout(_ context.Context, goal string) error {
	f.fanouts = append(f.fanouts, goal)
	return f.turnErr
}
func (f *fakeShellBackend) Steer(w io.Writer, note string, pause bool) error {
	if f.steerErr != nil {
		return f.steerErr
	}
	if pause {
		f.steers = append(f.steers, "pause")
		fmt.Fprintln(w, "steer pause ok")
		return nil
	}
	f.steers = append(f.steers, "note:"+note)
	fmt.Fprintln(w, "steer note ok")
	return nil
}

func (f *fakeShellBackend) HasAgent(name string) bool {
	if f.agents == nil {
		return true
	}
	return f.agents[name]
}
func (f *fakeShellBackend) Vision(_ context.Context, w io.Writer, path, prompt string) error {
	f.images = append(f.images, path+"|"+prompt)
	fmt.Fprintln(w, "vision ok")
	return nil
}
func (f *fakeShellBackend) Diff(w io.Writer) error        { fmt.Fprintln(w, "diff ok"); return nil }
func (f *fakeShellBackend) Rewind(w io.Writer) error      { fmt.Fprintln(w, "rewind ok"); return nil }
func (f *fakeShellBackend) Cost(w io.Writer) error        { fmt.Fprintln(w, "cost ok"); return nil }
func (f *fakeShellBackend) Permissions(w io.Writer) error { fmt.Fprintln(w, "perms ok"); return nil }

func (f *fakeShellBackend) ExecTurn(_ context.Context, goal string) error {
	f.turns = append(f.turns, goal)
	return f.turnErr
}

func (f *fakeShellBackend) ExecTurnAs(_ context.Context, worker, goal string) error {
	f.turnsAs = append(f.turnsAs, [2]string{worker, goal})
	return f.turnErr
}

func (f *fakeShellBackend) SessionShort() string { return f.session }
func (f *fakeShellBackend) NewConversation()     { f.newCalls++; f.session = "" }

func (f *fakeShellBackend) Attach(id string) (string, error) {
	if f.attachErr != nil {
		return "", f.attachErr
	}
	f.session = shortID(id)
	return id, nil
}

func (f *fakeShellBackend) Sessions(w io.Writer, limit int) error {
	fmt.Fprintf(w, "sessions(limit=%d)\n", limit)
	return nil
}

func (f *fakeShellBackend) Agents(_ context.Context, w io.Writer) error {
	fmt.Fprintln(w, "agents-listing")
	return nil
}

func (f *fakeShellBackend) Worker() string { return f.worker }

func (f *fakeShellBackend) SetWorker(_ context.Context, name string) error {
	if f.workerErr != nil {
		return f.workerErr
	}
	f.worker = name
	return nil
}

func (f *fakeShellBackend) ModeName() string { return f.mode }

func (f *fakeShellBackend) SetMode(name string) error {
	f.mode = name
	return nil
}

func (f *fakeShellBackend) ClearMode() { f.mode = "" }

func (f *fakeShellBackend) Model() string { return f.model }

func (f *fakeShellBackend) SetModel(spec string) error {
	if f.modelErr != nil {
		return f.modelErr
	}
	f.model = spec
	return nil
}

func (f *fakeShellBackend) ClearModel() { f.model = "" }

func (f *fakeShellBackend) Tools() []string { return f.tools }

func (f *fakeShellBackend) SetTools(tools []string) { f.tools = tools }

func (f *fakeShellBackend) SetWorkdir(dir string) error {
	f.workdir = dir
	return nil
}

func (f *fakeShellBackend) Workdir() string { return f.workdir }

func (f *fakeShellBackend) LocalExec(_ context.Context, cmdline string) error {
	f.localCmds = append(f.localCmds, cmdline)
	return nil
}

func (f *fakeShellBackend) RunMissionFile(_ context.Context, path string, checkOnly bool) error {
	mode := "run"
	if checkOnly {
		mode = "check"
	}
	f.missions = append(f.missions, mode+":"+path)
	return nil
}

func (f *fakeShellBackend) Status(w io.Writer) { fmt.Fprintln(w, "status-report") }

func dispatch(t *testing.T, f *fakeShellBackend, line string) (out, errw string, quit bool) {
	t.Helper()
	var ob, eb strings.Builder
	quit = dispatchShellLine(context.Background(), line, f, &ob, &eb)
	return ob.String(), eb.String(), quit
}

func TestDispatch_ExitWords(t *testing.T) {
	f := &fakeShellBackend{}
	for _, line := range []string{"exit", "quit", "/exit", "/quit"} {
		if _, _, quit := dispatch(t, f, line); !quit {
			t.Errorf("%q should quit the shell", line)
		}
	}
	if len(f.turns) != 0 {
		t.Errorf("exit words must not become goals, got %v", f.turns)
	}
}

func TestDispatch_FreeTextBecomesTurn(t *testing.T) {
	f := &fakeShellBackend{}
	_, _, quit := dispatch(t, f, "summarize the repo")
	if quit {
		t.Fatal("a goal must not quit the shell")
	}
	if len(f.turns) != 1 || f.turns[0] != "summarize the repo" {
		t.Errorf("turns = %v, want the goal verbatim", f.turns)
	}
}

func TestDispatch_TurnErrorIsPrintedNotFatal(t *testing.T) {
	f := &fakeShellBackend{turnErr: errors.New("provider melted")}
	_, errw, quit := dispatch(t, f, "do something")
	if quit {
		t.Fatal("a failed turn must not quit the shell")
	}
	if !strings.Contains(errw, "provider melted") {
		t.Errorf("stderr should carry the turn error, got %q", errw)
	}
}

func TestDispatch_AtRoutesToNamedAgent(t *testing.T) {
	f := &fakeShellBackend{}
	dispatch(t, f, "@gemini cross-check the last answer")
	if len(f.turnsAs) != 1 {
		t.Fatalf("turnsAs = %v, want one routed turn", f.turnsAs)
	}
	if f.turnsAs[0] != [2]string{"gemini", "cross-check the last answer"} {
		t.Errorf("routed turn = %v", f.turnsAs[0])
	}
}

func TestDispatch_AtWithoutGoalIsUsageError(t *testing.T) {
	f := &fakeShellBackend{}
	_, errw, _ := dispatch(t, f, "@gemini")
	if len(f.turnsAs) != 0 {
		t.Errorf("no turn should run, got %v", f.turnsAs)
	}
	if !strings.Contains(errw, "usage: @<agent>") {
		t.Errorf("stderr should show usage, got %q", errw)
	}
}

func TestDispatch_BangRunsLocally(t *testing.T) {
	f := &fakeShellBackend{}
	dispatch(t, f, "!git status -sb")
	if len(f.localCmds) != 1 || f.localCmds[0] != "git status -sb" {
		t.Errorf("localCmds = %v", f.localCmds)
	}
	if len(f.turns) != 0 {
		t.Errorf("a !-line must not become a goal, got %v", f.turns)
	}
}

func TestDispatch_NewAndClearResetConversation(t *testing.T) {
	for _, cmd := range []string{"/new", "/clear"} {
		f := &fakeShellBackend{session: "1a2b3c4d"}
		dispatch(t, f, cmd)
		if f.newCalls != 1 {
			t.Errorf("%s: newCalls = %d, want 1", cmd, f.newCalls)
		}
	}
}

func TestDispatch_UseAndResumeAttach(t *testing.T) {
	for _, cmd := range []string{"/use", "/resume"} {
		f := &fakeShellBackend{}
		out, _, _ := dispatch(t, f, cmd+" 1a2b3c4d")
		if f.session != "1a2b3c4d" {
			t.Errorf("%s: session = %q", cmd, f.session)
		}
		if !strings.Contains(out, "attached to session") {
			t.Errorf("%s: out = %q", cmd, out)
		}
	}
}

func TestDispatch_UseWithoutArgShowsInvokedName(t *testing.T) {
	f := &fakeShellBackend{}
	_, errw, _ := dispatch(t, f, "/resume")
	if !strings.Contains(errw, "usage: /resume <session-id>") {
		t.Errorf("usage should echo the invoked alias, got %q", errw)
	}
}

func TestDispatch_SessionsParsesLimit(t *testing.T) {
	f := &fakeShellBackend{}
	out, _, _ := dispatch(t, f, "/sessions 3")
	if !strings.Contains(out, "sessions(limit=3)") {
		t.Errorf("out = %q, want limit 3", out)
	}
	out, _, _ = dispatch(t, f, "/sessions")
	if !strings.Contains(out, "sessions(limit=10)") {
		t.Errorf("out = %q, want default limit 10", out)
	}
	_, errw, _ := dispatch(t, f, "/sessions nope")
	if !strings.Contains(errw, "usage: /sessions") {
		t.Errorf("errw = %q, want usage error", errw)
	}
}

func TestDispatch_WorkerShowAndSwitch(t *testing.T) {
	f := &fakeShellBackend{worker: "claude"}
	out, _, _ := dispatch(t, f, "/worker")
	if !strings.Contains(out, "worker: claude") {
		t.Errorf("out = %q", out)
	}
	dispatch(t, f, "/worker gemini")
	if f.worker != "gemini" {
		t.Errorf("worker = %q, want gemini", f.worker)
	}

	f = &fakeShellBackend{worker: "claude", workerErr: errors.New("not detected")}
	_, errw, _ := dispatch(t, f, "/worker ghost")
	if f.worker != "claude" || !strings.Contains(errw, "not detected") {
		t.Errorf("failed switch must keep the old worker and print the error; worker=%q errw=%q", f.worker, errw)
	}
}

func TestDispatch_ModelPinShowClear(t *testing.T) {
	f := &fakeShellBackend{}
	out, _, _ := dispatch(t, f, "/model")
	if !strings.Contains(out, "(provider default)") {
		t.Errorf("out = %q", out)
	}
	dispatch(t, f, "/model claude-fable-5")
	if f.model != "claude-fable-5" {
		t.Errorf("model = %q", f.model)
	}
	dispatch(t, f, "/model default")
	if f.model != "" {
		t.Errorf("model should be cleared, got %q", f.model)
	}
}

func TestDispatch_ToolsSetAndClear(t *testing.T) {
	f := &fakeShellBackend{}
	dispatch(t, f, "/tools Read,Bash Edit")
	want := []string{"Read", "Bash", "Edit"}
	if len(f.tools) != len(want) {
		t.Fatalf("tools = %v, want %v", f.tools, want)
	}
	for i := range want {
		if f.tools[i] != want[i] {
			t.Errorf("tools[%d] = %q, want %q", i, f.tools[i], want[i])
		}
	}
	dispatch(t, f, "/tools none")
	if len(f.tools) != 0 {
		t.Errorf("tools should be cleared, got %v", f.tools)
	}
}

func TestDispatch_ModeShowSwitchClear(t *testing.T) {
	f := &fakeShellBackend{}
	out, _, _ := dispatch(t, f, "/mode")
	if !strings.Contains(out, "(none)") {
		t.Errorf("out = %q", out)
	}
	dispatch(t, f, "/mode deep-research")
	if f.mode != "deep-research" {
		t.Errorf("mode = %q", f.mode)
	}
	dispatch(t, f, "/mode none")
	if f.mode != "" {
		t.Errorf("mode should be cleared, got %q", f.mode)
	}
}

func TestDispatch_MissionRunAndCheck(t *testing.T) {
	f := &fakeShellBackend{}
	dispatch(t, f, "/mission hello.steer")
	dispatch(t, f, "/mission check hello.steer")
	dispatch(t, f, "/mission run other.steer")
	want := []string{"run:hello.steer", "check:hello.steer", "run:other.steer"}
	if len(f.missions) != len(want) {
		t.Fatalf("missions = %v", f.missions)
	}
	for i := range want {
		if f.missions[i] != want[i] {
			t.Errorf("missions[%d] = %q, want %q", i, f.missions[i], want[i])
		}
	}

	_, errw, _ := dispatch(t, f, "/mission")
	if !strings.Contains(errw, "usage: /mission") {
		t.Errorf("errw = %q", errw)
	}
	if len(f.missions) != 3 {
		t.Errorf("usage error must not invoke a mission, got %v", f.missions)
	}
}

func TestDispatch_UnknownCommandHintsHelp(t *testing.T) {
	f := &fakeShellBackend{}
	_, errw, _ := dispatch(t, f, "/frobnicate")
	if !strings.Contains(errw, "unknown command /frobnicate") || !strings.Contains(errw, "/help") {
		t.Errorf("errw = %q", errw)
	}
}

func TestDispatch_HelpMentionsEveryCommand(t *testing.T) {
	f := &fakeShellBackend{}
	out, _, _ := dispatch(t, f, "/help")
	for _, want := range []string{"@<agent>", "/new", "/use", "/sessions", "/agents", "/worker", "/model", "/tools", "/mode", "/steer", "/status", "/cd", "/exit", "!<command>"} {
		if !strings.Contains(out, want) {
			t.Errorf("help is missing %q", want)
		}
	}
	if !strings.Contains(out, "one of four things") {
		t.Errorf("help should open with the abstract input-model overview, got %q", out)
	}
}

func TestDispatch_CdWithoutArgShowsWorkdir(t *testing.T) {
	f := &fakeShellBackend{workdir: "/tmp/proj"}
	out, _, _ := dispatch(t, f, "/cd")
	if !strings.Contains(out, "workdir: /tmp/proj") {
		t.Errorf("out = %q", out)
	}
	f = &fakeShellBackend{}
	out, _, _ = dispatch(t, f, "/cd")
	if !strings.Contains(out, "(current directory)") {
		t.Errorf("empty workdir should render as current directory, got %q", out)
	}
}

func TestUtaShell_StatusIncludesTools(t *testing.T) {
	s := &utaShell{app: &App{}, worker: "claude", models: map[string]string{}, preApprove: []string{"Read", "Bash"}}
	var b strings.Builder
	s.Status(&b)
	if !strings.Contains(b.String(), "tools:   Read, Bash") {
		t.Errorf("status = %q", b.String())
	}
}

func TestShellLoop_ScriptedSession(t *testing.T) {
	f := &fakeShellBackend{worker: "claude"}
	in := strings.NewReader("summarize the repo\n/worker gemini\nnow deeper\n/exit\nafter exit\n")
	var out, errw strings.Builder

	if err := shellLoop(context.Background(), newLineReader(in, &out, ""), &out, &errw, f); err != nil {
		t.Fatalf("shellLoop: %v", err)
	}
	if len(f.turns) != 2 || f.turns[0] != "summarize the repo" || f.turns[1] != "now deeper" {
		t.Errorf("turns = %v", f.turns)
	}
	if f.worker != "gemini" {
		t.Errorf("worker = %q, want gemini", f.worker)
	}
}

func TestShellLoop_EOFExitsCleanly(t *testing.T) {
	f := &fakeShellBackend{}
	var out strings.Builder
	if err := shellLoop(context.Background(), newLineReader(strings.NewReader(""), &out, ""), &out, io.Discard, f); err != nil {
		t.Fatalf("EOF should exit cleanly, got %v", err)
	}
	if !strings.Contains(out.String(), "uta> ") {
		t.Errorf("prompt should have been written, out = %q", out.String())
	}
}

func TestShellLoop_BlankLinesReprompt(t *testing.T) {
	f := &fakeShellBackend{}
	var out strings.Builder
	if err := shellLoop(context.Background(), newLineReader(strings.NewReader("\n   \n"), &out, ""), &out, io.Discard, f); err != nil {
		t.Fatalf("shellLoop: %v", err)
	}
	if len(f.turns) != 0 {
		t.Errorf("blank lines must not become goals, got %v", f.turns)
	}
	if got := strings.Count(out.String(), "uta> "); got != 3 {
		t.Errorf("prompt count = %d, want 3 (initial + one per blank line)", got)
	}
}

func TestShellPrompt_ReflectsAttachedSession(t *testing.T) {
	f := &fakeShellBackend{}
	if p := shellPrompt(f); p != "uta> " {
		t.Errorf("prompt = %q", p)
	}
	f.session = "1a2b3c4d"
	if p := shellPrompt(f); p != "uta [1a2b3c4d]> " {
		t.Errorf("prompt = %q", p)
	}
}

func TestShellLoop_CancelledContextStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := &fakeShellBackend{}
	err := shellLoop(ctx, newLineReader(strings.NewReader("should never run\n"), io.Discard, ""), io.Discard, io.Discard, f)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(f.turns) != 0 {
		t.Errorf("no turn should run under a cancelled context, got %v", f.turns)
	}
}

func TestModelEnvVarFor(t *testing.T) {
	cases := map[string]string{"claude": "ANTHROPIC_MODEL", "gemini": "GEMINI_MODEL", "custom-wrapper": ""}
	for worker, want := range cases {
		if got := modelEnvVarFor(worker); got != want {
			t.Errorf("modelEnvVarFor(%q) = %q, want %q", worker, got, want)
		}
	}
}

func TestUtaShell_SetModelSpecForms(t *testing.T) {
	s := &utaShell{worker: "claude", models: map[string]string{}}
	if err := s.SetModel("claude-fable-5"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if got := s.Model(); got != "ANTHROPIC_MODEL=claude-fable-5" {
		t.Errorf("Model() = %q", got)
	}

	// Unknown provider: bare names are rejected, VAR=value passes through.
	s.worker = "custom-wrapper"
	if err := s.SetModel("some-model"); err == nil {
		t.Error("bare model name for an unknown provider should error")
	}
	if err := s.SetModel("MY_MODEL=some-model"); err != nil {
		t.Fatalf("explicit spec: %v", err)
	}
	if got := s.Model(); got != "MY_MODEL=some-model" {
		t.Errorf("Model() = %q", got)
	}

	// Pins are per worker: switching back shows the claude pin, clearing
	// removes only the active worker's.
	s.worker = "claude"
	s.ClearModel()
	if got := s.Model(); got != "" {
		t.Errorf("Model() after clear = %q", got)
	}
	s.worker = "custom-wrapper"
	if got := s.Model(); got != "MY_MODEL=some-model" {
		t.Errorf("other worker's pin should survive, got %q", got)
	}
}

func TestDispatch_AtFileGoesToWorkerWhenNotAnAgent(t *testing.T) {
	f := &fakeShellBackend{agents: map[string]bool{"gemini": true}}
	dispatch(t, f, "@main.go explain this file")
	if len(f.turnsAs) != 0 || len(f.turns) != 1 || f.turns[0] != "@main.go explain this file" {
		t.Fatalf("file ref should go to ExecTurn untouched (the backend expands it): turns=%v turnsAs=%v", f.turns, f.turnsAs)
	}
	dispatch(t, f, "@gemini check it")
	if len(f.turnsAs) != 1 {
		t.Fatalf("known agent still routes: %v", f.turnsAs)
	}
}

func TestDispatch_NewShellCommands(t *testing.T) {
	f := &fakeShellBackend{}
	for _, c := range []struct{ line, want string }{
		{"/diff", "diff ok"}, {"/rewind", "rewind ok"}, {"/undo", "rewind ok"},
		{"/cost", "cost ok"}, {"/permissions", "perms ok"},
		{"/image shot.png what is wrong", "vision ok"},
	} {
		out, errw, _ := dispatch(t, f, c.line)
		if !strings.Contains(out, c.want) || errw != "" {
			t.Errorf("%s: out=%q errw=%q", c.line, out, errw)
		}
	}
	if len(f.images) != 1 || f.images[0] != "shot.png|what is wrong" {
		t.Fatalf("images = %v", f.images)
	}
	_, errw, _ := dispatch(t, f, "/image")
	if !strings.Contains(errw, "usage: /image") {
		t.Fatalf("usage expected, got %q", errw)
	}
}

func TestDispatch_DirectModeToggleAndFanout(t *testing.T) {
	f := &fakeShellBackend{}
	if p := shellPrompt(f); p != "uta> " {
		t.Fatalf("prompt = %q", p)
	}
	out, _, _ := dispatch(t, f, "/direct")
	if !f.direct || !strings.Contains(out, "direct mode on") {
		t.Fatalf("toggle on failed: direct=%v out=%q", f.direct, out)
	}
	if p := shellPrompt(f); p != "uta direct> " {
		t.Fatalf("prompt = %q", p)
	}
	dispatch(t, f, "/fanout build the whole thing")
	if len(f.fanouts) != 1 || f.fanouts[0] != "build the whole thing" || len(f.turns) != 0 {
		t.Fatalf("fanouts=%v turns=%v", f.fanouts, f.turns)
	}
	dispatch(t, f, "/direct off")
	if f.direct {
		t.Fatal("off failed")
	}
	_, errw, _ := dispatch(t, f, "/direct maybe")
	if !strings.Contains(errw, "usage: /direct") {
		t.Fatalf("usage expected, got %q", errw)
	}
}

func TestApplyDirectMode(t *testing.T) {
	req := engine.RunRequest{Goal: "fix the failing test in pkg/x", MaxParallel: 4}
	applyDirectMode(&req)
	if len(req.PreSetSubtasks) != 1 || req.PreSetSubtasks[0].Prompt != req.Goal || !req.SkipSynthesis || req.MaxParallel != 1 {
		t.Fatalf("req = %+v", req)
	}
}

func TestDispatch_PlanStudioToggleAndShouldAutoDirect(t *testing.T) {
	f := &fakeShellBackend{}
	out, _, _ := dispatch(t, f, "/plan")
	if !f.planStudio || !strings.Contains(out, "Director Plan Studio on") {
		t.Fatalf("/plan toggle failed: planStudio=%v out=%q", f.planStudio, out)
	}
	out, _, _ = dispatch(t, f, "/studio off")
	if f.planStudio || !strings.Contains(out, "Director Plan Studio off") {
		t.Fatalf("/studio off failed: planStudio=%v out=%q", f.planStudio, out)
	}
	if !shouldAutoDirect("hello, what version of go is this?") {
		t.Error("short conversational question should auto-direct")
	}
	if shouldAutoDirect("audit all packages under internal/ and implement regression tests") {
		t.Error("multi-package engineering goal must stay on Director DAG path")
	}
}

func TestDispatch_SteerCommandAndWhiteboardPersistence(t *testing.T) {
	f := &fakeShellBackend{}
	_, errw, _ := dispatch(t, f, "/steer")
	if !strings.Contains(errw, "usage: /steer") {
		t.Fatalf("expected /steer usage error, got %q", errw)
	}
	out, errw, _ := dispatch(t, f, "/steer prefer table-driven unit tests")
	if errw != "" || !strings.Contains(out, "steer note ok") {
		t.Fatalf("/steer note failed: out=%q errw=%q", out, errw)
	}
	out, errw, _ = dispatch(t, f, "/steer pause")
	if errw != "" || !strings.Contains(out, "steer pause ok") {
		t.Fatalf("/steer pause failed: out=%q errw=%q", out, errw)
	}
	if len(f.steers) != 2 || f.steers[0] != "note:prefer table-driven unit tests" || f.steers[1] != "pause" {
		t.Fatalf("steers = %v", f.steers)
	}

	// Verify production utaShell.Steer writes notes and pause signals against
	// the active/most-recent session in app.Store.DB via whiteboard.New.
	tmp := t.TempDir()
	st, err := store.Open(tmp + "/shell_steer.db")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	const activeSessID = "abcdef12-3333-4444-5555-666666666666"
	if err := st.CreateSession(store.Session{
		ID:        activeSessID,
		Goal:      "active dag run",
		Worker:    "stub",
		Status:    "running",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	sh := &utaShell{
		app:    &App{StateDir: tmp, Store: st},
		models: map[string]string{},
	}
	var sb strings.Builder
	if err := sh.Steer(&sb, "focus on race safety", false); err != nil {
		t.Fatalf("utaShell.Steer note: %v", err)
	}
	if err := sh.Steer(&sb, "", true); err != nil {
		t.Fatalf("utaShell.Steer pause: %v", err)
	}

	wb := whiteboard.New(st.DB)
	noteEntry, ok, err := wb.Get(engine.LiveSteerNotesKey(activeSessID))
	if err != nil || !ok || !strings.Contains(noteEntry.ValueJSON, "focus on race safety") {
		t.Fatalf("whiteboard note entry = (%+v, ok=%v, err=%v)", noteEntry, ok, err)
	}
	pauseEntry, ok, err := wb.Get(engine.LiveSteerPauseKey(activeSessID))
	if err != nil || !ok || !strings.Contains(pauseEntry.ValueJSON, `"pause_after_wave":true`) {
		t.Fatalf("whiteboard pause entry = (%+v, ok=%v, err=%v)", pauseEntry, ok, err)
	}
}

func TestUtaShell_ExecTurnRoutingIndicator(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(tmp + "/shell_route.db")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	if err := os.MkdirAll(tmp+"/blobs", 0o755); err != nil {
		t.Fatalf("mkdir blobs: %v", err)
	}
	blobs := store.NewBlobs(tmp + "/blobs")
	reg := provider.NewRegistry()
	reg.Register(&stubForkProvider{name: "stub"}, false)

	app := &App{
		StateDir:    tmp,
		GlobalHome:  tmp,
		ProjectRoot: tmp,
		Store:       st,
		Blobs:       blobs,
		Registry:    reg,
	}

	// 1. Short conversational prompt triggers auto-direct indicator.
	var outBuf, errBuf strings.Builder
	sh := &utaShell{
		app:            app,
		out:            &outBuf,
		errw:           &errBuf,
		stdin:          strings.NewReader(""),
		noColor:        true,
		worker:         "stub",
		workdir:        tmp,
		models:         map[string]string{},
		maxParallel:    2,
		maxSubtasks:    4,
		subtaskTimeout: 10 * time.Second,
		runTimeout:     30 * time.Second,
	}
	if err := sh.ExecTurn(context.Background(), "what version of go is this?"); err != nil {
		t.Fatalf("ExecTurn auto-direct: %v", err)
	}
	if !strings.Contains(errBuf.String(), "[uta] route: direct turn") {
		t.Errorf("expected '[uta] route: direct turn' in stderr, got:\n%s", errBuf.String())
	}

	// 2. Fresh conversation with multi-step engineering goal triggers director dag indicator.
	sh.NewConversation()
	errBuf.Reset()
	if err := sh.ExecTurn(context.Background(), "audit all packages under internal/ and implement regression tests"); err != nil {
		t.Fatalf("ExecTurn director dag: %v", err)
	}
	if !strings.Contains(errBuf.String(), "[uta] route: director dag") {
		t.Errorf("expected '[uta] route: director dag' in stderr, got:\n%s", errBuf.String())
	}
}

type shellInspectProvider struct {
	name          string
	lastRunOpts   provider.RunOptions
	lastResOpts   provider.RunOptions
	runCalls      int
	resumeCalls   int
	toolGateCheck func(g provider.ToolGate)
}

func (p *shellInspectProvider) Name() string { return p.name }
func (p *shellInspectProvider) Detect(context.Context) provider.Detection {
	return provider.Detection{Available: true, BinaryPath: "stub", Version: "1.0"}
}
func (p *shellInspectProvider) RunHeadless(_ context.Context, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
	p.runCalls++
	p.lastRunOpts = opts
	if p.toolGateCheck != nil {
		p.toolGateCheck(opts.ToolGate)
	}
	return provider.RunResult{FinalText: "ok", SessionID: "prov-sess-1"}, nil
}
func (p *shellInspectProvider) ResumeHeadless(_ context.Context, sessionID, _ string, opts provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
	p.resumeCalls++
	p.lastResOpts = opts
	if p.toolGateCheck != nil {
		p.toolGateCheck(opts.ToolGate)
	}
	return provider.RunResult{FinalText: "resumed", SessionID: sessionID}, nil
}

func TestUtaShell_PostProfileToolGateOrderingAndSurface(t *testing.T) {
	app := newPreambleTestApp(t)
	prov := &shellInspectProvider{name: "inspect"}
	if err := app.Registry.Register(prov, false); err != nil {
		t.Fatalf("register: %v", err)
	}

	mode := &profile.MissionProfile{
		Name:         "restricted-shell",
		AllowedTools: []string{"write_file"},
		DeniedTools:  []string{"run_command"},
	}

	var outBuf, errBuf strings.Builder
	sh := &utaShell{
		app:            app,
		out:            &outBuf,
		errw:           &errBuf,
		stdin:          strings.NewReader(""),
		noColor:        true,
		worker:         "inspect",
		workdir:        app.ProjectRoot,
		mode:           mode,
		models:         map[string]string{},
		preApprove:     []string{"write_file", "run_command", "edit_file"},
		direct:         true,
		maxParallel:    2,
		maxSubtasks:    4,
		subtaskTimeout: 10 * time.Second,
		runTimeout:     30 * time.Second,
	}

	// Turn 1: fresh Run.
	if err := sh.ExecTurn(context.Background(), "hello"); err != nil {
		t.Fatalf("ExecTurn 1: %v", err)
	}
	// Turn 2: Resume attached session.
	if err := sh.ExecTurn(context.Background(), "follow up"); err != nil {
		t.Fatalf("ExecTurn 2 (resume): %v", err)
	}

	if prov.runCalls != 1 || prov.resumeCalls != 1 {
		t.Fatalf("calls = (run=%d, resume=%d), want (1, 1)", prov.runCalls, prov.resumeCalls)
	}

	ctx := context.Background()
	for label, opts := range map[string]provider.RunOptions{
		"run":    prov.lastRunOpts,
		"resume": prov.lastResOpts,
	} {
		if opts.ToolGate == nil {
			t.Fatalf("%s: ToolGate is nil", label)
		}
		if d, _ := opts.ToolGate.Check(ctx, req("run_command", `{"command":"echo hi"}`, "echo hi")); d.Allow || d.Source != "profile" {
			t.Errorf("%s: mode-denied run_command leaked into ToolGate: %+v", label, d)
		}
		if d, _ := opts.ToolGate.Check(ctx, req("edit_file", `{"path":"a.go"}`, "a.go")); d.Allow || d.Source != "profile" {
			t.Errorf("%s: non-allowed edit_file leaked into ToolGate: %+v", label, d)
		}
		if d, _ := opts.ToolGate.Check(ctx, provider.ToolRequest{
			SessionID: "s1", SubtaskID: "sub1", Tool: "write_file", Arguments: `{"path":"a.go","content":"x"}`, Isolated: true,
		}); !d.Allow || d.Source != "pre-approve" {
			t.Errorf("%s: allowed write_file should be pre-approved: %+v", label, d)
		}
	}

	sessions, err := app.Store.ListSessions(10, 0, "")
	if err != nil || len(sessions) < 2 {
		t.Fatalf("ListSessions: len=%d err=%v", len(sessions), err)
	}
	for _, s := range sessions {
		led, lerr := app.Store.LedgerSession(s.ID)
		if lerr != nil {
			t.Fatalf("LedgerSession(%s): %v", s.ID, lerr)
		}
		if led.Surface != principal.SurfaceShell {
			t.Errorf("session %s Surface = %q, want %q", s.ID, led.Surface, principal.SurfaceShell)
		}
	}
}

func TestUtaShell_RunMissionFile_SurfaceAndPermissionsError(t *testing.T) {
	app := newPreambleTestApp(t)
	prov := &shellInspectProvider{name: "inspect"}
	if err := app.Registry.Register(prov, false); err != nil {
		t.Fatalf("register: %v", err)
	}

	steerPath := filepath.Join(app.ProjectRoot, "hello.steer")
	steerSrc := `
agent fn greet(name: Text) -> Text
  prompt """hi ${name}"""
mission hi {
  budget 10k tokens
  emit greet("world")
}
`
	if err := os.WriteFile(steerPath, []byte(steerSrc), 0o644); err != nil {
		t.Fatalf("write steer: %v", err)
	}

	var outBuf, errBuf strings.Builder
	sh := &utaShell{
		app:     app,
		out:     &outBuf,
		errw:    &errBuf,
		stdin:   strings.NewReader(""),
		noColor: true,
		worker:  "inspect",
		workdir: app.ProjectRoot,
		mode: &profile.MissionProfile{
			Name:        "shell-mode",
			DeniedTools: []string{"Bash(rm -rf *)"},
		},
		models: map[string]string{},
	}

	if err := sh.RunMissionFile(context.Background(), steerPath, false); err != nil {
		t.Fatalf("RunMissionFile: %v", err)
	}
	if prov.lastRunOpts.ToolGate == nil {
		t.Fatal("mission ToolGate was not wired")
	}
	if d, _ := prov.lastRunOpts.ToolGate.Check(context.Background(), req("run_command", `{"command":"rm -rf /tmp/x"}`, "rm -rf /tmp/x")); d.Allow || d.Source != "profile" {
		t.Errorf("mission ToolGate must enforce mode DeniedTools, got %+v", d)
	}
	sessions, err := app.Store.ListSessions(5, 0, "")
	if err != nil || len(sessions) == 0 {
		t.Fatalf("ListSessions: %v", err)
	}
	led, err := app.Store.LedgerSession(sessions[0].ID)
	if err != nil {
		t.Fatalf("LedgerSession: %v", err)
	}
	if led.Surface != principal.SurfaceShell {
		t.Errorf("mission session Surface = %q, want %q", led.Surface, principal.SurfaceShell)
	}

	// Corrupt permissions.yaml must return an error instead of being silently discarded.
	if err := os.WriteFile(policy.ProjectFile(app.ProjectRoot), []byte("allow: [broken\n"), 0o644); err != nil {
		t.Fatalf("write bad permissions.yaml: %v", err)
	}
	if err := sh.RunMissionFile(context.Background(), steerPath, false); err == nil || !strings.Contains(err.Error(), "permissions:") {
		t.Fatalf("expected permissions error from RunMissionFile, got %v", err)
	}
}

func TestUtaShell_PromptShowsWorkerAndNonDefaultMode(t *testing.T) {
	cases := []struct {
		name string
		b    fakeShellBackend
		want string
	}{
		{
			name: "default_empty",
			b:    fakeShellBackend{},
			want: "uta> ",
		},
		{
			name: "default_mode_name_stays_clean",
			b:    fakeShellBackend{worker: "claude", mode: "default"},
			want: "uta> ",
		},
		{
			name: "non_default_mode_with_worker",
			b:    fakeShellBackend{worker: "claude", mode: "audit"},
			want: "uta [claude · audit]> ",
		},
		{
			name: "non_default_mode_with_worker_and_session",
			b:    fakeShellBackend{worker: "codex", mode: "dev", session: "1a2b3c4d"},
			want: "uta [codex · dev · 1a2b3c4d]> ",
		},
		{
			name: "non_default_mode_without_worker",
			b:    fakeShellBackend{mode: "ops"},
			want: "uta [ops]> ",
		},
		{
			name: "direct_with_worker_and_mode",
			b:    fakeShellBackend{worker: "gemini", mode: "research", direct: true},
			want: "uta direct [gemini · research]> ",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shellPrompt(&tc.b); got != tc.want {
				t.Errorf("shellPrompt() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUtaShell_PlanProviderAgnostic(t *testing.T) {
	for _, worker := range []string{"claude", "codex", "gemini", "openai", "anthropic", "openrouter", "groq", "ollama"} {
		t.Run(worker, func(t *testing.T) {
			f := &fakeShellBackend{worker: worker, mode: "dev"}
			out, errw, _ := dispatch(t, f, "/plan refactor auth middleware across internal/")
			if errw != "" {
				t.Fatalf("unexpected stderr: %q", errw)
			}
			if !strings.Contains(out, "worker:    "+worker) {
				t.Errorf("plan output missing worker %q:\n%s", worker, out)
			}
			if !strings.Contains(out, "mode:      dev") {
				t.Errorf("plan output missing active mode:\n%s", out)
			}
			if !strings.Contains(out, "isolation: auto-worktree") {
				t.Errorf("plan output missing auto-worktree isolation:\n%s", out)
			}
			low := strings.ToLower(out)
			if strings.Contains(low, "nebius") || strings.Contains(low, "nemotron") || strings.Contains(low, "nvidia/") {
				t.Errorf("/plan for %s leaked Nebius-only copy:\n%s", worker, out)
			}
		})
	}

	t.Run("nebius_keeps_tier_routing", func(t *testing.T) {
		f := &fakeShellBackend{worker: "nebius"}
		out, errw, _ := dispatch(t, f, "/plan audit all packages for concurrency bugs")
		if errw != "" {
			t.Fatalf("unexpected stderr: %q", errw)
		}
		if !strings.Contains(out, "nebius") || !strings.Contains(out, "planner:") || !strings.Contains(out, "sentinel:") {
			t.Errorf("nebius /plan should retain tier breakdown:\n%s", out)
		}
	})

	t.Run("direct_mode_reflected", func(t *testing.T) {
		f := &fakeShellBackend{worker: "claude", direct: true}
		out, errw, _ := dispatch(t, f, "/plan refactor everything")
		if errw != "" {
			t.Fatalf("unexpected stderr: %q", errw)
		}
		if !strings.Contains(out, "direct turn (/direct on)") {
			t.Errorf("expected direct turn indicator in /plan output:\n%s", out)
		}
	})
}

func TestUtaShell_CostProviderAgnostic(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "shell_cost.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	// 1. Non-Nebius CLI + API mixed session (Claude + OpenAI + local Ollama).
	const mixedID = "cost1111-2222-3333-4444-555555555555"
	if err := st.CreateSession(store.Session{
		ID: mixedID, Goal: "add tests and benchmark", Worker: "claude", Status: "completed", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	// Claude subtask usage stored in subtasks.meta_json.
	if err := st.CreateSubtask(store.Subtask{
		ID: "sub-claude", SessionID: mixedID, Ord: 1, Title: "write tests", Worker: "claude", Status: "completed",
		MetaJSON: `{"tokens_in":12000,"tokens_out":3000,"usd_cents":15,"exact_usd":0.152}`,
	}); err != nil {
		t.Fatalf("CreateSubtask claude: %v", err)
	}
	// OpenAI subtask with per-call subtask_stdout usage event AND meta_json (must NOT double-count!).
	if err := st.CreateSubtask(store.Subtask{
		ID: "sub-openai", SessionID: mixedID, Ord: 2, Title: "review", Worker: "openai", Status: "completed",
		MetaJSON: `{"tokens_in":4000,"tokens_out":1000,"usd_cents":2,"exact_usd":0.02}`,
	}); err != nil {
		t.Fatalf("CreateSubtask openai: %v", err)
	}
	openaiUsage, _ := json.Marshal(map[string]any{
		"type": "usage", "provider": "openai", "model": "gpt-4o", "role": "worker",
		"tokens_in": 4000, "tokens_out": 1000, "usd": 0.02,
	})
	if err := st.InsertEvent(mixedID, "sub-openai", 1, time.Now(), "subtask_stdout", openaiUsage); err != nil {
		t.Fatalf("InsertEvent openai: %v", err)
	}
	ollamaUsage, _ := json.Marshal(map[string]any{
		"type": "usage", "provider": "ollama", "model": "llama3.3", "role": "planner",
		"tokens_in": 800, "tokens_out": 200, "usd": 0,
	})
	if err := st.InsertEvent(mixedID, "", 2, time.Now(), "subtask_stdout", ollamaUsage); err != nil {
		t.Fatalf("InsertEvent ollama: %v", err)
	}

	sh := &utaShell{app: &App{Store: st}, worker: "claude", lastSession: mixedID, models: map[string]string{}}
	var out strings.Builder
	if err := sh.Cost(&out); err != nil {
		t.Fatalf("Cost(mixed): %v", err)
	}
	got := out.String()
	for _, want := range []string{"claude", "openai", "gpt-4o", "ollama", "llama3.3", "21000 tokens", "$0.1720"} {
		if !strings.Contains(got, want) {
			t.Errorf("mixed /cost output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(strings.ToLower(got), "nebius") || strings.Contains(strings.ToLower(got), "nemotron") {
		t.Errorf("non-Nebius /cost output leaked Nebius copy:\n%s", got)
	}

	// 2. Empty usage session must report provider-agnostic message (never "made no Nebius calls").
	const emptyID = "cost2222-2222-3333-4444-555555555555"
	if err := st.CreateSession(store.Session{
		ID: emptyID, Goal: "quick question", Worker: "gemini", Status: "completed", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("CreateSession empty: %v", err)
	}
	sh.lastSession = emptyID
	out.Reset()
	if err := sh.Cost(&out); err != nil {
		t.Fatalf("Cost(empty): %v", err)
	}
	if strings.Contains(strings.ToLower(out.String()), "nebius") {
		t.Errorf("empty /cost output leaked Nebius message: %q", out.String())
	}
	if !strings.Contains(out.String(), "no token or cost usage recorded") || !strings.Contains(out.String(), "gemini") {
		t.Errorf("empty /cost output unexpected: %q", out.String())
	}
}

func TestAudit_PreApproveSliceAndYesFlag(t *testing.T) {
	cmd := newAuditCmd()
	if err := cmd.ParseFlags([]string{"--pre-approve", "Read,Bash,Edit", "-y"}); err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	got, err := cmd.Flags().GetStringSlice("pre-approve")
	if err != nil {
		t.Fatalf("GetStringSlice(pre-approve): %v", err)
	}
	want := []string{"Read", "Bash", "Edit"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("audit --pre-approve = %v, want %v", got, want)
	}
	yes, err := cmd.Flags().GetBool("yes")
	if err != nil || !yes {
		t.Errorf("audit -y/--yes = (%v, %v), want (true, nil)", yes, err)
	}
}

func TestImprove_SkipVerifyAliasPreApproveSliceAndYesFlag(t *testing.T) {
	cmd := newImproveCmd()
	if err := cmd.ParseFlags([]string{"--skip-verify", "--pre-approve", "Read,Bash", "-y"}); err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	got, err := cmd.Flags().GetStringSlice("pre-approve")
	if err != nil {
		t.Fatalf("GetStringSlice(pre-approve): %v", err)
	}
	if !reflect.DeepEqual(got, []string{"Read", "Bash"}) {
		t.Errorf("improve --pre-approve = %v, want [Read Bash]", got)
	}
	skipVerify, err := cmd.Flags().GetBool("skip-verify")
	if err != nil || !skipVerify {
		t.Errorf("improve --skip-verify = (%v, %v), want (true, nil)", skipVerify, err)
	}
	yes, err := cmd.Flags().GetBool("yes")
	if err != nil || !yes {
		t.Errorf("improve -y/--yes = (%v, %v), want (true, nil)", yes, err)
	}

	// Backward-compatible --dry-run alias remains registered and explains --skip-verify.
	dryFlag := cmd.Flags().Lookup("dry-run")
	if dryFlag == nil {
		t.Fatal("improve --dry-run alias missing")
	}
	if !strings.Contains(dryFlag.Usage, "skip-verify") && !strings.Contains(strings.ToLower(dryFlag.Usage), "verify") {
		t.Errorf("improve --dry-run usage should explain it skips verify, got %q", dryFlag.Usage)
	}

	// --skip-verify bypasses the --verify requirement (fails on unknown worker instead).
	setupImproveHome(t)
	_, _, err = runImprove(t, "--skip-verify", "--worker", "no-such-worker")
	if err == nil || !strings.Contains(err.Error(), "no-such-worker") {
		t.Errorf("expected --skip-verify to bypass --verify check and reach worker check, got %v", err)
	}
}

func TestPR_YesFlagAndPreApproveSlice(t *testing.T) {
	cmd := newPRCmd()
	if err := cmd.ParseFlags([]string{"-y", "--pre-approve", "Read,Bash"}); err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	yes, err := cmd.Flags().GetBool("yes")
	if err != nil || !yes {
		t.Errorf("pr -y/--yes = (%v, %v), want (true, nil)", yes, err)
	}
	got, err := cmd.Flags().GetStringSlice("pre-approve")
	if err != nil || !reflect.DeepEqual(got, []string{"Read", "Bash"}) {
		t.Errorf("pr --pre-approve = (%v, %v), want ([Read Bash], nil)", got, err)
	}
}

func TestMission_RunYesFlag(t *testing.T) {
	cmd := newMissionRunCmd()
	if err := cmd.ParseFlags([]string{"-y"}); err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	yes, err := cmd.Flags().GetBool("yes")
	if err != nil || !yes {
		t.Errorf("mission run -y/--yes = (%v, %v), want (true, nil)", yes, err)
	}
}
