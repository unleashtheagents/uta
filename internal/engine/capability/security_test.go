package capability

import (
	"encoding/json"
	"testing"
)

func TestGate_MultilineNewlineCannotBypassDeny(t *testing.T) {
	g := NewGate(nil, []string{
		"run_command(* rm -rf *)",
		"Bash(* push *)",
	})

	for _, cmd := range []string{
		"echo hello\nrm -rf /tmp/foo",
		"echo hello\ngit push origin main\n",
	} {
		args, _ := json.Marshal(map[string]string{"command": cmd})
		if dec, _ := g.Inspect("run_command", args); dec != Deny {
			t.Errorf("multiline command %q bypassed deny gate", cmd)
		}
	}
}

func TestGate_FileContentCannotSpoofAllowPathRule(t *testing.T) {
	g := NewGate([]string{"write_file(.uta/context/**)"}, nil)

	spoof, _ := json.Marshal(map[string]string{
		"path":    "internal/main.go",
		"content": ".uta/context/RESEARCH_DATABASE.md",
	})
	if dec, _ := g.Inspect("write_file", spoof); dec != Deny {
		t.Fatalf("write_file to internal/main.go must NOT match allow rule via content field")
	}

	legit, _ := json.Marshal(map[string]string{
		"path":    ".uta/context/RESEARCH_DATABASE.md",
		"content": "notes",
	})
	if dec, rule := g.Inspect("write_file", legit); dec != Allow {
		t.Fatalf("write_file to allowed path was denied: rule=%q", rule)
	}
}
