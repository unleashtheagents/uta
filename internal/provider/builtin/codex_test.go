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

func TestBuildCodexArgs_NoFullAutoOverEscalation(t *testing.T) {
	hasFullAuto := func(args []string) bool {
		for _, a := range args {
			if a == "--full-auto" {
				return true
			}
		}
		return false
	}

	cases := []struct {
		name     string
		opts     provider.RunOptions
		wantAuto bool
	}{
		{
			name:     "narrow read-only Read does NOT emit --full-auto",
			opts:     provider.RunOptions{Workdir: "/work", PreApproveTools: []string{"Read"}},
			wantAuto: false,
		},
		{
			name:     "multiple read-only tools do NOT emit --full-auto",
			opts:     provider.RunOptions{PreApproveTools: []string{"Read", "Grep", "Glob", "read_file"}},
			wantAuto: false,
		},
		{
			name:     "arg-restricted Bash does NOT emit --full-auto",
			opts:     provider.RunOptions{PreApproveTools: []string{"Read", "Bash(go test *)", "write_file"}},
			wantAuto: false,
		},
		{
			name:     "shell alone without write does NOT emit --full-auto",
			opts:     provider.RunOptions{PreApproveTools: []string{"Bash"}},
			wantAuto: false,
		},
		{
			name:     "write alone without shell does NOT emit --full-auto",
			opts:     provider.RunOptions{PreApproveTools: []string{"write_file", "edit_file"}},
			wantAuto: false,
		},
		{
			name:     "wildcard PreApprove with read-only AllowedTools does NOT emit --full-auto",
			opts:     provider.RunOptions{PreApproveTools: []string{"*"}, AllowedTools: []string{"Read", "read_file"}},
			wantAuto: false,
		},
		{
			name:     "explicit wildcard emits --full-auto",
			opts:     provider.RunOptions{PreApproveTools: []string{"*"}},
			wantAuto: true,
		},
		{
			name:     "explicit Bash + write_file emits --full-auto",
			opts:     provider.RunOptions{PreApproveTools: []string{"Bash", "write_file"}},
			wantAuto: true,
		},
		{
			name:     "explicit run_command + edit_file emits --full-auto",
			opts:     provider.RunOptions{PreApproveTools: []string{"run_command", "edit_file"}},
			wantAuto: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := buildCodexArgs(tc.opts, "")
			if got := hasFullAuto(args); got != tc.wantAuto {
				t.Errorf("has --full-auto = %v, want %v (args=%v)", got, tc.wantAuto, args)
			}
		})
	}
}
