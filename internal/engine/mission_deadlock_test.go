package engine

import (
	"context"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/provider"
)

func TestRunMission_NestedParForJudgeDoesNotDeadlock(t *testing.T) {
	deps := newTestDeps(t)
	prov := &fakeProvider{
		name: "claude",
		run: func(_ context.Context, _ string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			return provider.RunResult{FinalText: "Holds up.\nSTANDS", TokensIn: 5, TokensOut: 5}, nil
		},
	}
	if err := deps.Registry.Register(prov, false); err != nil {
		t.Fatal(err)
	}

	src := `
agent fn refute(lens: Text, claim: Text) -> Text
  prompt """LENS=${lens} Refute: ${claim}"""

mission nested_par {
  budget 50k tokens
  let judged = par for c in ["claim one", "claim two", "claim three", "claim four"] {
    judge c by refute("sec"), refute("repro") require 2 of 2
  }
  emit judged
}
`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := New(deps).RunMission(ctx, MissionRequest{
		Program:       parseMission(t, src),
		SourceFile:    "nested_par.steer",
		DefaultWorker: "claude",
		Available:     []string{"claude"},
		MaxParallel:   2, // smaller than len(items)=4: previously deadlocked on shared semaphore
	})
	if err != nil {
		t.Fatalf("RunMission deadlocked or failed: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %q, want completed", res.Status)
	}
}
