package capability

import (
	"encoding/json"
	"testing"
)

func TestGate_CanonicalToolAliasesAndJSONStringArgs(t *testing.T) {
	g := NewGate(
		[]string{"Read", "Bash(go test*)"},
		[]string{"Bash(* push *)"},
	)

	// Nebius / OpenAI emit tool="run_command" and JSON-stringified "arguments".
	payload := json.RawMessage(`{"name":"run_command","arguments":"{\"cmd\":\"go test ./...\"}"}`)
	name, input := ExtractToolNameAndInput(payload)
	if dec, _ := g.Inspect(name, input); dec != Allow {
		t.Errorf("expected run_command('go test ./...') to match Bash(go test*), got %v", dec)
	}

	denyPayload := json.RawMessage(`{"name":"run_command","arguments":"{\"cmd\":\"git push origin main\"}"}`)
	name, input = ExtractToolNameAndInput(denyPayload)
	if dec, pat := g.Inspect(name, input); dec != Deny || pat != "Bash(* push *)" {
		t.Errorf("expected run_command('git push') to be denied by Bash(* push *), got (%v, %q)", dec, pat)
	}

	readPayload := json.RawMessage(`{"name":"read_file","arguments":"{\"path\":\"main.go\"}"}`)
	name, input = ExtractToolNameAndInput(readPayload)
	if dec, _ := g.Inspect(name, input); dec != Allow {
		t.Errorf("expected read_file to match Read alias, got %v", dec)
	}
}
