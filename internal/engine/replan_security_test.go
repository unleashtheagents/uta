package engine

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/unleashtheagents/uta/internal/engine/capability"
	"github.com/unleashtheagents/uta/internal/provider"
)

func TestScopedToolGate_EnforcesProfileCapabilitySynchronously(t *testing.T) {
	capGate := capability.NewGate([]string{"read_file", "list_dir"}, []string{"run_command"})
	g := scopeToolGate(nil, capGate, "sess-1", "sub-1", false)
	if g == nil {
		t.Fatal("scopeToolGate returned nil despite active capability gate")
	}

	dec, err := g.Check(context.Background(), provider.ToolRequest{
		Tool:      "write_file",
		Arguments: `{"path":"main.go","content":"pwn"}`,
	})
	if err != nil {
		t.Fatalf("Check error: %v", err)
	}
	if dec.Allow {
		t.Fatalf("write_file must be blocked synchronously by profile allowlist, got %+v", dec)
	}

	args, _ := json.Marshal(map[string]string{"path": "README.md"})
	decRead, err := g.Check(context.Background(), provider.ToolRequest{
		Tool:      "read_file",
		Arguments: string(args),
	})
	if err != nil || !decRead.Allow {
		t.Fatalf("read_file should be allowed, got dec=%+v err=%v", decRead, err)
	}
}

func TestIntersectAllowedTools_WildcardPreservesProfileAllowlist(t *testing.T) {
	got := IntersectAllowedTools([]string{"*"}, []string{"read_file", "search_files"})
	if len(got) != 2 || got[0] != "read_file" || got[1] != "search_files" {
		t.Fatalf("IntersectAllowedTools([*], profile) = %v, want [read_file search_files]", got)
	}
}
