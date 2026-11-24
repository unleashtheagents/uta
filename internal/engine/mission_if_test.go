package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/trajectory"
)

const ifMissionSrc = `
agent fn plan(goal: Text) -> Text
  prompt """
  PLAN ${goal}
  """

agent fn deploy(plan: Text) -> Text
  prompt """
  DEPLOY ${plan}
  """

agent fn report(plan: Text) -> Text
  prompt """
  REPORT ${plan}
  """

mission release {
  budget 50k tokens
  let p = plan("the release")
  let decision = gate choose "Ship or hold?" of ["ship", "hold"]
  if decision == "ship" {
    let out = deploy(p)
    emit out
  } else {
    let r = report(p)
    emit r
  }
}
`

// ifProvider answers by the first word of the prompt and records the calls.
func ifProvider(calls *[]string) *fakeProvider {
	var mu sync.Mutex
	return &fakeProvider{name: "worker", run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
		word, _, _ := strings.Cut(strings.TrimSpace(prompt), " ")
		mu.Lock()
		*calls = append(*calls, word)
		mu.Unlock()
		switch word {
		case "PLAN":
			return provider.RunResult{FinalText: "the plan", TokensIn: 1, TokensOut: 1}, nil
		case "DEPLOY":
			return provider.RunResult{FinalText: "deployed", TokensIn: 1, TokensOut: 1}, nil
		case "REPORT":
			return provider.RunResult{FinalText: "reported", TokensIn: 1, TokensOut: 1}, nil
		case "VERDICT":
			// Text from a model: the answer with stray whitespace around it.
			return provider.RunResult{FinalText: "  go \n", TokensIn: 1, TokensOut: 1}, nil
		}
		return provider.RunResult{FinalText: "?"}, nil
	}}
}

func branchesTaken(t *testing.T, deps Deps, sessionID string) string {
	t.Helper()
	var taken []string
	for _, payload := range isoEvents(t, deps, sessionID, trajectory.MissionBranch) {
		switch {
		case strings.Contains(payload, `"taken":"then"`):
			taken = append(taken, "then")
		case strings.Contains(payload, `"taken":"else"`):
			taken = append(taken, "else")
		default:
			taken = append(taken, "none")
		}
	}
	return strings.Join(taken, ",")
}

func TestMissionIf_TakesTheBranchTheChoiceSelects(t *testing.T) {
	for _, tc := range []struct {
		option, answer, calls, taken string
	}{
		{"ship", "deployed", "PLAN,DEPLOY", "then"},
		{"hold", "reported", "PLAN,REPORT", "else"},
		{"", "deployed", "PLAN,DEPLOY", "then"}, // an approver that only says yes: the first option
	} {
		t.Run("option "+tc.option, func(t *testing.T) {
			deps := newTestDeps(t)
			var calls []string
			if err := deps.Registry.Register(ifProvider(&calls), false); err != nil {
				t.Fatal(err)
			}
			res, err := New(deps).RunMission(context.Background(), MissionRequest{
				Program: parseMission(t, ifMissionSrc), SourceFile: "release.steer",
				DefaultWorker: "worker", Available: []string{"worker"},
				HITL: &hitl.StaticApprover{Approve: true, Option: tc.option},
			})
			if err != nil {
				t.Fatalf("RunMission: %v", err)
			}
			if res.FinalAnswer != tc.answer || strings.Join(calls, ",") != tc.calls {
				t.Errorf("answer=%q calls=%v, want %q / %s", res.FinalAnswer, calls, tc.answer, tc.calls)
			}
			if got := branchesTaken(t, deps, res.SessionID); got != tc.taken {
				t.Errorf("branch events = %q, want %q", got, tc.taken)
			}
		})
	}
}

func TestMissionIf_ApproverNamingAnUnknownOptionDeniesTheGate(t *testing.T) {
	deps := newTestDeps(t)
	var calls []string
	if err := deps.Registry.Register(ifProvider(&calls), false); err != nil {
		t.Fatal(err)
	}
	_, err := New(deps).RunMission(context.Background(), MissionRequest{
		Program: parseMission(t, ifMissionSrc), SourceFile: "release.steer",
		DefaultWorker: "worker", Available: []string{"worker"},
		HITL: &hitl.StaticApprover{Approve: true, Option: "abort"},
	})
	if !errors.Is(err, ErrGateDenied) || !strings.Contains(err.Error(), `invalid choice "abort"`) {
		t.Fatalf("err = %v, want ErrGateDenied for an unknown option", err)
	}
	if strings.Join(calls, ",") != "PLAN" {
		t.Errorf("calls = %v; neither branch may run", calls)
	}
}

// The choice is made while the mission is suspended; the resumed run takes
// the branch it selects, and a run resumed from *that* one takes it again
// without asking and without calling anything.
func TestMissionIf_SameBranchAcrossResumes(t *testing.T) {
	deps := newTestDeps(t)
	var calls []string
	if err := deps.Registry.Register(ifProvider(&calls), false); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	req := MissionRequest{
		Program: parseMission(t, ifMissionSrc), SourceFile: "release.steer",
		DefaultWorker: "worker", Available: []string{"worker"},
		HITLStateDir: stateDir,
	}
	res1, err := New(deps).RunMission(context.Background(), req)
	if !errors.Is(err, ErrMissionSuspended) {
		t.Fatalf("err = %v, want ErrMissionSuspended", err)
	}
	if got := branchesTaken(t, deps, res1.SessionID); got != "" {
		t.Fatalf("a branch ran before the gate was answered: %s", got)
	}
	if err := hitl.WriteApprovalChoice(hitl.SessionDir(stateDir, res1.SessionID), "g1-gate", "hold"); err != nil {
		t.Fatal(err)
	}

	req.ResumeSessionID = res1.SessionID
	res2, err := New(deps).RunMission(context.Background(), req)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if res2.FinalAnswer != "reported" || branchesTaken(t, deps, res2.SessionID) != "else" {
		t.Fatalf("answer=%q branches=%q", res2.FinalAnswer, branchesTaken(t, deps, res2.SessionID))
	}
	if got := strings.Join(calls, ","); got != "PLAN,REPORT" {
		t.Fatalf("calls = %s, want PLAN (first run) and REPORT (resumed)", got)
	}

	// Resume from the completed run: everything is on the journal.
	calls = nil
	req.ResumeSessionID = res2.SessionID
	res3, err := New(deps).RunMission(context.Background(), req)
	if err != nil {
		t.Fatalf("second resume: %v", err)
	}
	if res3.FinalAnswer != "reported" || branchesTaken(t, deps, res3.SessionID) != "else" {
		t.Errorf("answer=%q branches=%q", res3.FinalAnswer, branchesTaken(t, deps, res3.SessionID))
	}
	if len(calls) != 0 {
		t.Errorf("calls on the second resume = %v, want none", calls)
	}
}

func TestMissionIf_ComparisonIgnoresSurroundingWhitespace(t *testing.T) {
	const src = `
agent fn verdict(q: Text) -> Text
  prompt """
  VERDICT ${q}
  """

agent fn deploy(plan: Text) -> Text
  prompt """
  DEPLOY ${plan}
  """

mission m {
  budget 50k tokens
  let v = verdict("ready?")
  if v != "go" {
    emit v
  }
  if v == "go" {
    let out = deploy(v)
    emit out
  }
  if "stop" == v {
    emit v
  }
}
`
	deps := newTestDeps(t)
	var calls []string
	if err := deps.Registry.Register(ifProvider(&calls), false); err != nil {
		t.Fatal(err)
	}
	res, err := New(deps).RunMission(context.Background(), MissionRequest{
		Program: parseMission(t, src), SourceFile: "m.steer",
		DefaultWorker: "worker", Available: []string{"worker"},
	})
	if err != nil {
		t.Fatalf("RunMission: %v", err)
	}
	if res.FinalAnswer != "deployed" {
		t.Errorf("answer = %q, want deployed", res.FinalAnswer)
	}
	// != does not hold and has no else; == holds; the last == does not hold.
	if got := branchesTaken(t, deps, res.SessionID); got != "none,then,none" {
		t.Errorf("branch events = %q", got)
	}
}
