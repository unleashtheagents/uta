package builtin

import (
	"testing"

	"github.com/unleashtheagents/uta/internal/provider"
)

func TestBuildCodexArgs(t *testing.T) {
	got := buildCodexArgs(provider.RunOptions{
		Workdir:         "/work",
		PreApproveTools: []string{"*"},
	}, "")
	want := []string{"exec", "--json", "--full-auto", "-C", "/work", "-"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("args[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	resumed := buildCodexArgs(provider.RunOptions{}, "thr_123")
	wantResume := []string{"exec", "resume", "thr_123", "--json", "-"}
	if len(resumed) != len(wantResume) {
		t.Fatalf("resumed = %v, want %v", resumed, wantResume)
	}
}

func TestParseCodexLine_ThreadMessageAndUsage(t *testing.T) {
	ch := make(chan provider.Event, 8)
	sid, _, _, _ := parseCodexLine([]byte(`{"type":"thread.started","thread_id":"thr_abc"}`), ch)
	if sid != "thr_abc" {
		t.Fatalf("sid = %q, want thr_abc", sid)
	}
	_, txt, _, _ := parseCodexLine([]byte(`{"type":"item.completed","item":{"id":"i1","type":"agent_message","text":"fixed rate limiter"}}`), ch)
	if txt != "fixed rate limiter" {
		t.Fatalf("txt = %q", txt)
	}
	_, _, inTok, outTok := parseCodexLine([]byte(`{"type":"turn.completed","usage":{"input_tokens":420,"output_tokens":85}}`), ch)
	if inTok != 420 || outTok != 85 {
		t.Fatalf("usage = (%d, %d), want (420, 85)", inTok, outTok)
	}
}
