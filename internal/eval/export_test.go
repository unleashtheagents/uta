package eval

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/store"
)

func sampleExportData() (store.Session, []store.Subtask, []store.EventRow) {
	sess := store.Session{
		ID:        "12345678-aaaa-bbbb-cccc-ddddeeeeffff",
		Goal:      "summarize the architecture of this repo",
		Worker:    "claude",
		Status:    "completed",
		ModeName:  "dev",
		CreatedAt: time.Unix(1_700_000_000, 0).UTC(),
	}
	subtasks := []store.Subtask{
		{
			ID:        "st-1",
			SessionID: sess.ID,
			Title:     "inspect packages",
			Worker:    "claude",
			Status:    "completed",
			MetaJSON:  `{"tokens_in":600,"tokens_out":400,"usd_cents":3}`,
		},
		{
			ID:        "st-2",
			SessionID: sess.ID,
			Title:     "write summary",
			Worker:    "gemini",
			Status:    "completed",
			MetaJSON:  `{"tokens_in":200,"tokens_out":300,"usd_cents":2}`,
		},
	}
	events := []store.EventRow{
		{SessionID: sess.ID, Seq: 1, Kind: "subtask_tool_call", Payload: json.RawMessage(`{"name":"read_file"}`)},
		{SessionID: sess.ID, Seq: 2, Kind: "subtask_tool_call", Payload: json.RawMessage(`{"tool_name":"grep_search"}`)},
		{SessionID: sess.ID, Seq: 3, Kind: "subtask_tool_call", Payload: json.RawMessage(`{"tool":"read_file"}`)},
		{SessionID: sess.ID, Seq: 4, Kind: "subtask_tool_call", Payload: json.RawMessage(`{"tool":"run_command"}`)},
	}
	return sess, subtasks, events
}

func TestExportSessionSuite_CompletedWithUsageAndTools(t *testing.T) {
	sess, subtasks, events := sampleExportData()
	art, err := ExportSessionArtifact(sess, subtasks, events, ExportOptions{})
	if err != nil {
		t.Fatalf("ExportSessionArtifact: %v", err)
	}

	s := art.Suite
	if s.Version != 1 {
		t.Errorf("Version = %d, want 1", s.Version)
	}
	if s.Name != "export-12345678" {
		t.Errorf("Name = %q, want export-12345678", s.Name)
	}
	if len(s.Workers) != 1 || s.Workers[0] != "claude" {
		t.Errorf("Workers = %v, want [claude]", s.Workers)
	}
	if s.Defaults.Mode != "dev" || s.Defaults.MaxSubtasks != 2 {
		t.Errorf("Defaults = %+v, want mode=dev max_subtasks=2", s.Defaults)
	}
	if len(s.Cases) != 1 {
		t.Fatalf("len(Cases) = %d, want 1", len(s.Cases))
	}

	c := s.Cases[0]
	if c.Name != "session-12345678" || c.Goal != sess.Goal || c.Mode != "dev" {
		t.Errorf("Case = %+v", c)
	}
	if c.Assert.Status != "completed" {
		t.Errorf("Assert.Status = %q, want completed", c.Assert.Status)
	}
	// Total tokens = 600+400+200+300 = 1500; * 1.5 = 2250.
	if c.Assert.MaxTokens != 2250 {
		t.Errorf("MaxTokens = %d, want 2250", c.Assert.MaxTokens)
	}
	// Total cents = 3+2 = 5; ceil(5 * 1.5) = 8.
	if c.Assert.MaxUSDCents != 8 {
		t.Errorf("MaxUSDCents = %d, want 8", c.Assert.MaxUSDCents)
	}
	if len(c.Assert.NotContains) != 0 {
		t.Errorf("completed session should not have NotContains failures: %v", c.Assert.NotContains)
	}

	wantTools := []string{"read_file", "grep_search", "run_command"}
	if strings.Join(art.Metadata.ObservedTools, ",") != strings.Join(wantTools, ",") {
		t.Errorf("ObservedTools = %v, want %v", art.Metadata.ObservedTools, wantTools)
	}
	if len(art.Metadata.Subtasks) != 2 {
		t.Errorf("Subtasks len = %d, want 2", len(art.Metadata.Subtasks))
	}

	// ExportSessionSuite returns the exact same Suite.
	direct, err := ExportSessionSuite(sess, subtasks, events, ExportOptions{})
	if err != nil {
		t.Fatalf("ExportSessionSuite: %v", err)
	}
	if direct.Name != s.Name || direct.Cases[0].Assert.MaxTokens != s.Cases[0].Assert.MaxTokens {
		t.Errorf("ExportSessionSuite diverged from ExportSessionArtifact")
	}
}

func TestExportSessionSuite_CapturesPassedGateWithRedaction(t *testing.T) {
	sess, subtasks, events := sampleExportData()
	secret := strings.Join([]string{"sk-ant-api03-", "abcdefghijklmnopqrstuvwx123456"}, "")
	events = append(events, store.EventRow{
		SessionID: sess.ID,
		Seq:       5,
		Kind:      "gate_passed",
		Payload:   json.RawMessage(`{"cmd":"TOKEN=` + secret + ` go test ./internal/eval/..."}`),
	})
	art, err := ExportSessionArtifact(sess, subtasks, events, ExportOptions{})
	if err != nil {
		t.Fatalf("ExportSessionArtifact: %v", err)
	}
	gate := art.Suite.Cases[0].Assert.Gate
	if strings.Contains(gate, secret) {
		t.Fatalf("gate leaked secret: %q", gate)
	}
	if !strings.Contains(gate, "go test ./internal/eval/...") || !strings.Contains(gate, "[REDACTED:") {
		t.Fatalf("unexpected gate assertion: %q", gate)
	}
}

func TestExportSessionsArtifact_MultiSessionCombinedSuite(t *testing.T) {
	s1, sub1, ev1 := sampleExportData()
	s2 := store.Session{
		ID:        "87654321-aaaa-bbbb-cccc-ddddeeeeffff",
		Goal:      "verify websocket reconnect backoff",
		Worker:    "gemini",
		Status:    "completed",
		ModeName:  "ops",
		CreatedAt: time.Unix(1_700_000_100, 0).UTC(),
	}
	art, err := ExportSessionsArtifact([]SessionInput{
		{Session: s1, Subtasks: sub1, Events: ev1},
		{Session: s2},
	}, ExportOptions{Name: "multi-regression"})
	if err != nil {
		t.Fatalf("ExportSessionsArtifact: %v", err)
	}
	if art.Suite.Name != "multi-regression" || len(art.Suite.Cases) != 2 {
		t.Fatalf("unexpected combined suite: %+v", art.Suite)
	}
	data, err := MarshalArtifact(art, "yaml")
	if err != nil {
		t.Fatalf("MarshalArtifact: %v", err)
	}
	if !strings.Contains(string(data), "# Exported from 2 sessions:") {
		t.Errorf("missing multi-session comment:\n%s", data)
	}
	path := filepath.Join(t.TempDir(), "multi.yaml")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadSuite(path)
	if err != nil {
		t.Fatalf("LoadSuite(multi): %v\n%s", err, data)
	}
	if len(loaded.Cases) != 2 {
		t.Errorf("loaded cases = %d, want 2", len(loaded.Cases))
	}
}

func TestExportSessionSuite_DerivesWorkersFromSubtasks(t *testing.T) {
	sess, subtasks, events := sampleExportData()
	sess.Worker = ""
	s, err := ExportSessionSuite(sess, subtasks, events, ExportOptions{
		Name:             "custom-suite",
		CaseName:         "custom-case",
		BudgetMultiplier: 2.0,
	})
	if err != nil {
		t.Fatalf("ExportSessionSuite: %v", err)
	}
	if s.Name != "custom-suite" || s.Cases[0].Name != "custom-case" {
		t.Errorf("custom names not preserved: suite=%q case=%q", s.Name, s.Cases[0].Name)
	}
	if strings.Join(s.Workers, ",") != "claude,gemini" {
		t.Errorf("Workers = %v, want [claude gemini]", s.Workers)
	}
	if s.Cases[0].Assert.MaxTokens != 3000 || s.Cases[0].Assert.MaxUSDCents != 10 {
		t.Errorf("budget ceilings = tokens:%d cents:%d, want 3000/10",
			s.Cases[0].Assert.MaxTokens, s.Cases[0].Assert.MaxUSDCents)
	}
}

func TestExportSessionSuite_FailedSessionCapturesError(t *testing.T) {
	sess, subtasks, _ := sampleExportData()
	sess.Status = "failed"
	subtasks[1].Status = "failed"
	subtasks[1].Error = "provider timeout after 30s"
	events := []store.EventRow{
		{SessionID: sess.ID, Seq: 1, Kind: "run_failed", Payload: json.RawMessage(`{"reason":"budget exceeded","error":"hit hard cap of 50 cents"}`)},
		{SessionID: sess.ID, Seq: 2, Kind: "run_failed", Payload: json.RawMessage(`{"reason":"fallback reason only"}`)},
	}

	art, err := ExportSessionArtifact(sess, subtasks, events, ExportOptions{})
	if err != nil {
		t.Fatalf("ExportSessionArtifact: %v", err)
	}
	// Regression case expects the fixed run to complete without repeating the failure.
	if art.Suite.Cases[0].Assert.Status != "completed" {
		t.Errorf("Assert.Status = %q, want completed", art.Suite.Cases[0].Assert.Status)
	}
	got := art.Suite.Cases[0].Assert.NotContains
	want := []string{"hit hard cap of 50 cents", "fallback reason only", "provider timeout after 30s"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("NotContains = %v, want %v", got, want)
	}
	if art.Metadata.FailureError != "hit hard cap of 50 cents" {
		t.Errorf("FailureError = %q", art.Metadata.FailureError)
	}
}

func TestExportSessionSuite_RedactionDefaultAndOptOut(t *testing.T) {
	secret := strings.Join([]string{"sk-ant-api03-", "abcdefghijklmnopqrstuvwx123456"}, "")
	awsKey := strings.Join([]string{"AKIA", "IOSFODNN7EXAMPLE"}, "")
	sess := store.Session{
		ID:     "deadbeef-1111-2222-3333-444455556666",
		Goal:   "call API with " + secret,
		Worker: "claude",
		Status: "failed",
	}
	subtasks := []store.Subtask{
		{ID: "st-1", Title: "deploy", Worker: "claude", Status: "failed", Error: "bad key " + awsKey},
	}

	redacted, err := ExportSessionArtifact(sess, subtasks, nil, ExportOptions{})
	if err != nil {
		t.Fatalf("ExportSessionArtifact (redacted): %v", err)
	}
	if strings.Contains(redacted.Suite.Cases[0].Goal, secret) {
		t.Errorf("goal leaked secret: %q", redacted.Suite.Cases[0].Goal)
	}
	if !strings.Contains(redacted.Suite.Cases[0].Goal, "[REDACTED:anthropic-key]") {
		t.Errorf("goal missing redaction marker: %q", redacted.Suite.Cases[0].Goal)
	}
	if strings.Contains(strings.Join(redacted.Suite.Cases[0].Assert.NotContains, " "), awsKey) {
		t.Errorf("not_contains leaked AWS key: %v", redacted.Suite.Cases[0].Assert.NotContains)
	}
	if redacted.Redactions.Total() < 2 {
		t.Errorf("expected >= 2 redactions, got %d (%v)", redacted.Redactions.Total(), redacted.Redactions.Counts)
	}

	raw, err := ExportSessionArtifact(sess, subtasks, nil, ExportOptions{NoRedact: true})
	if err != nil {
		t.Fatalf("ExportSessionArtifact (no-redact): %v", err)
	}
	if !strings.Contains(raw.Suite.Cases[0].Goal, secret) {
		t.Errorf("NoRedact should preserve secret in goal: %q", raw.Suite.Cases[0].Goal)
	}
	if raw.Redactions.Total() != 0 {
		t.Errorf("NoRedact should record 0 redactions, got %d", raw.Redactions.Total())
	}
}

func TestMarshalArtifact_YAMLAndJSONRoundTrip(t *testing.T) {
	sess, subtasks, events := sampleExportData()
	sess.Status = "failed"
	subtasks[0].Error = "compile error in foo.go"
	art, err := ExportSessionArtifact(sess, subtasks, events, ExportOptions{})
	if err != nil {
		t.Fatalf("ExportSessionArtifact: %v", err)
	}
	art.Suite.Defaults.Timeout = 5 * time.Minute
	art.Suite.Cases[0].Timeout = 2 * time.Minute

	for _, format := range []string{"yaml", "json"} {
		t.Run(format, func(t *testing.T) {
			data, err := MarshalArtifact(art, format)
			if err != nil {
				t.Fatalf("MarshalArtifact(%s): %v", format, err)
			}
			if format == "yaml" {
				s := string(data)
				for _, want := range []string{"# Exported from session", "# Observed tools:", "# Subtasks (2):", "# Captured failure:"} {
					if !strings.Contains(s, want) {
						t.Errorf("YAML missing comment %q:\n%s", want, s)
					}
				}
			} else {
				var raw map[string]any
				if err := json.Unmarshal(data, &raw); err != nil {
					t.Fatalf("JSON invalid: %v\n%s", err, data)
				}
			}

			path := filepath.Join(t.TempDir(), "suite."+format)
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			loaded, err := LoadSuite(path)
			if err != nil {
				t.Fatalf("LoadSuite(%s) round-trip failed: %v\ncontent:\n%s", format, err, data)
			}
			if loaded.Name != art.Suite.Name {
				t.Errorf("Name = %q, want %q", loaded.Name, art.Suite.Name)
			}
			if loaded.Defaults.Timeout != 5*time.Minute || loaded.Cases[0].Timeout != 2*time.Minute {
				t.Errorf("timeouts = %v/%v, want 5m/2m", loaded.Defaults.Timeout, loaded.Cases[0].Timeout)
			}
			if loaded.Cases[0].Goal != art.Suite.Cases[0].Goal {
				t.Errorf("Goal = %q, want %q", loaded.Cases[0].Goal, art.Suite.Cases[0].Goal)
			}
			if loaded.Cases[0].Assert.MaxTokens != art.Suite.Cases[0].Assert.MaxTokens {
				t.Errorf("MaxTokens = %d, want %d", loaded.Cases[0].Assert.MaxTokens, art.Suite.Cases[0].Assert.MaxTokens)
			}
			if strings.Join(loaded.Cases[0].Assert.NotContains, "|") != strings.Join(art.Suite.Cases[0].Assert.NotContains, "|") {
				t.Errorf("NotContains = %v, want %v", loaded.Cases[0].Assert.NotContains, art.Suite.Cases[0].Assert.NotContains)
			}
		})
	}
}

func TestExportSessionSuite_Errors(t *testing.T) {
	if _, err := ExportSessionSuite(store.Session{Goal: "g"}, nil, nil, ExportOptions{}); err == nil {
		t.Error("expected error for empty session id")
	}
	if _, err := ExportSessionSuite(store.Session{ID: "s1"}, nil, nil, ExportOptions{}); err == nil {
		t.Error("expected error for empty goal")
	}
	for _, bad := range []float64{-1, math.NaN(), math.Inf(1)} {
		if _, err := ExportSessionSuite(store.Session{ID: "s1", Goal: "g"}, nil, nil, ExportOptions{BudgetMultiplier: bad}); err == nil {
			t.Errorf("expected error for budget multiplier %v", bad)
		}
	}
	if _, err := ExportSessionsArtifact(nil, ExportOptions{}); err == nil {
		t.Error("expected error for empty session list")
	}
	if _, err := MarshalSuite(Suite{}, "toml"); err == nil {
		t.Error("expected error for unknown format")
	}
	if _, err := MarshalArtifact(nil, "yaml"); err == nil {
		t.Error("expected error for nil artifact")
	}
}
