package skills

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/policy"
	"github.com/unleashtheagents/uta/internal/store"
)

func TestCrystallize_WritesDiscoverableWorkspaceSkillAndScrubsSecrets(t *testing.T) {
	workdir := t.TempDir()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workdir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Assemble synthetic credential shapes at runtime so push-protection
	// scanners never match literal source text.
	awsTok := strings.Join([]string{"AKIA", "IOSFODNN7EXAMPLE"}, "")
	openAITok := strings.Join([]string{"sk-", "abcdefghijklmnopqrstuvwxyz123456"}, "")

	now := time.Unix(1_720_000_000, 0).UTC()
	traces := []SessionTrace{
		{
			ID:        "sess-verified-001",
			Goal:      "Add retry jitter to sqlite store runner using " + awsTok,
			Status:    "completed",
			ModeName:  "dev",
			CreatedAt: now,
			Diffs:     []string{"internal/store/store.go"},
			Subtasks: []SubtaskTrace{
				{
					ID:         "sub-1",
					Ord:        0,
					Title:      "Implement retry helper",
					Status:     "completed",
					ResultText: "Added bounded backoff helper with key " + openAITok,
				},
			},
			Events: []EventTrace{
				{
					SubtaskID: "sub-1",
					Seq:       1,
					Ts:        now.Add(time.Second),
					Kind:      "gate_failed",
					Payload:   json.RawMessage(`{"cmd":"go test ./internal/store/...","exit":1,"stderr_tail":"race detected"}`),
				},
				{
					SubtaskID: "sub-1",
					Seq:       2,
					Ts:        now.Add(2 * time.Second),
					Kind:      "gate_passed",
					Payload:   json.RawMessage(`{"cmd":"go test ./internal/store/...","exit":0}`),
				},
			},
		},
		{
			// Failed session must be ignored.
			ID:        "sess-failed-002",
			Goal:      "Broken experiment",
			Status:    "failed",
			CreatedAt: now,
		},
	}

	rep, err := Crystallize(context.Background(), traces, CrystallizeOptions{
		Workdir:      workdir,
		GlobalHome:   filepath.Join(home, ".uta"),
		RequireGate:  true,
		MinApprovals: 2,
	})
	if err != nil {
		t.Fatalf("Crystallize: %v", err)
	}
	if rep.ScannedSessions != 2 || rep.VerifiedSessions != 1 || len(rep.Skills) != 1 {
		t.Fatalf("unexpected report counts: %+v", rep)
	}

	sk := rep.Skills[0]
	if !sk.Written || sk.Trigger != "on_demand" || sk.Scope != "workspace" {
		t.Errorf("unexpected skill metadata: %+v", sk)
	}
	if len(sk.Redactions) == 0 {
		t.Errorf("expected non-empty redaction counts, got %+v", sk.Redactions)
	}

	raw, err := os.ReadFile(sk.Path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", sk.Path, err)
	}
	diskText := string(raw)
	if strings.Contains(diskText, awsTok) || strings.Contains(diskText, openAITok) {
		t.Fatalf("secret survived on disk:\n%s", diskText)
	}
	for _, want := range []string{
		"---\nname: " + sk.Name,
		"trigger: on_demand",
		"go test ./internal/store/...",
		"[REDACTED:",
	} {
		if !strings.Contains(diskText, want) {
			t.Errorf("SKILL.md missing %q:\n%s", want, diskText)
		}
	}

	// Verify immediate discovery through skills.Discover.
	cat := Discover(workdir, home)
	found, ok := cat.Find(sk.Name)
	if !ok {
		t.Fatalf("Discover did not find crystallized skill %q in %+v", sk.Name, cat.Items)
	}
	if found.Kind != KindSkill || found.Ecosystem != "uta" || found.Scope != "workspace" || found.Trigger != "on_demand" {
		t.Errorf("discovered item mismatch: %+v", found)
	}
}

func TestCrystallize_GlobalScopeDryRunAndLLMRedaction(t *testing.T) {
	workdir := t.TempDir()
	userHome := t.TempDir()
	globalHome := filepath.Join(userHome, ".uta")

	ghTok := strings.Join([]string{"ghp_", "abcdefghijklmnopqrstuvwxyz0123456789"}, "")
	trace := SessionTrace{
		ID:        "sess-global-001",
		Goal:      "Validate migration ordering",
		Status:    "completed",
		CreatedAt: time.Now().UTC(),
		Events: []EventTrace{
			{
				Seq:     1,
				Kind:    "gate_passed",
				Payload: json.RawMessage(`{"cmd":"go vet ./...","exit":0}`),
			},
		},
	}

	// DryRun must not create any files.
	dryRep, err := Crystallize(context.Background(), []SessionTrace{trace}, CrystallizeOptions{
		Workdir:    workdir,
		GlobalHome: globalHome,
		Global:     true,
		DryRun:     true,
	})
	if err != nil {
		t.Fatalf("Crystallize dry-run: %v", err)
	}
	if len(dryRep.Skills) != 1 || dryRep.Skills[0].Written {
		t.Fatalf("dry-run report wrong: %+v", dryRep)
	}
	if _, statErr := os.Stat(dryRep.Skills[0].Path); !os.IsNotExist(statErr) {
		t.Fatalf("dry-run should not write %s", dryRep.Skills[0].Path)
	}

	// Real write with an LLM callback that accidentally echoes a token.
	rep, err := Crystallize(context.Background(), []SessionTrace{trace}, CrystallizeOptions{
		Workdir:    workdir,
		GlobalHome: globalHome,
		Global:     true,
		Complete: func(_ context.Context, _ string) (string, error) {
			return "```json\n" +
				`{"slug":"migration-order","name":"migration-order","description":"Check SQLite migration sequence","steps":["Inspect migrations using ` + ghTok + `"],"verification":["go vet ./..."]}` +
				"\n```", nil
		},
	})
	if err != nil {
		t.Fatalf("Crystallize global: %v", err)
	}
	if len(rep.Skills) != 1 || !rep.Skills[0].Written {
		t.Fatalf("expected 1 written global skill, got %+v", rep)
	}
	raw, err := os.ReadFile(rep.Skills[0].Path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(raw), ghTok) {
		t.Fatalf("LLM-emitted token survived redaction:\n%s", string(raw))
	}

	// Discoverable both when passing userHome (~/.uta/skills) and globalHome (<home>/skills).
	for _, h := range []string{userHome, globalHome} {
		cat := Discover(workdir, h)
		it, ok := cat.Find("migration-order")
		if !ok || it.Scope != "global" {
			t.Errorf("Discover(%q) failed to find global skill: ok=%v item=%+v", h, ok, it)
		}
	}
}

func TestSuggestPermissions_MinesRepeatedApprovalsAndSkipsExistingOrUnsafe(t *testing.T) {
	workdir := t.TempDir()
	globalHome := t.TempDir()

	// Pre-populate an existing allow rule so SuggestPermissions skips it.
	if err := policy.AddRule(policy.ProjectFile(workdir), policy.Allow, "write_file"); err != nil {
		t.Fatalf("AddRule: %v", err)
	}

	trace := SessionTrace{
		ID:     "sess-perm-01",
		Goal:   "Run tests and lint",
		Status: "completed",
		Events: []EventTrace{
			{
				Seq:     1,
				Kind:    "hitl_requested",
				Payload: json.RawMessage(`{"action":"tool_call","detail":{"tool":"run_command","input":{"command":"go test ./internal/memory/..."}}}`),
			},
			{
				Seq:     2,
				Kind:    "hitl_approved",
				Payload: json.RawMessage(`{"action":"tool_call"}`),
			},
			{
				Seq:     3,
				Kind:    "subtask_tool_call",
				Payload: json.RawMessage(`{"name":"run_command","input":{"command":"go test ./internal/skills/..."}}`),
			},
			{
				Seq:     4,
				Kind:    "subtask_tool_call",
				Payload: json.RawMessage(`{"name":"write_file","input":{"path":"README.md"}}`),
			},
			{
				Seq:     5,
				Kind:    "subtask_tool_call",
				Payload: json.RawMessage(`{"name":"write_file","input":{"path":"CHANGELOG.md"}}`),
			},
			// Unsafe command must never be suggested even if repeated.
			{
				Seq:     6,
				Kind:    "subtask_tool_call",
				Payload: json.RawMessage(`{"name":"run_command","input":{"command":"sudo rm -rf build"}}`),
			},
			{
				Seq:     7,
				Kind:    "subtask_tool_call",
				Payload: json.RawMessage(`{"name":"run_command","input":{"command":"sudo rm -rf dist"}}`),
			},
		},
	}

	suggestions := SuggestPermissions([]SessionTrace{trace}, workdir, globalHome, false, 2)
	if len(suggestions) != 1 {
		t.Fatalf("expected 1 suggestion, got %+v", suggestions)
	}
	if suggestions[0].Rule != "run_command(go test *)" || suggestions[0].Count != 2 {
		t.Errorf("unexpected suggestion: %+v", suggestions[0])
	}
}

func TestLoadSessionTracesFromSQLiteAndSlugifyWindowsSafety(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "traces.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	now := time.Now().UTC()
	if err := st.CreateSession(store.Session{
		ID:        "sess-db-01",
		Goal:      "Fix C:\\Windows\\System32:colon path handling",
		Worker:    "nebius",
		Status:    "completed",
		CreatedAt: now,
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := st.InsertEvent("sess-db-01", "", 1, now, "gate_passed", json.RawMessage(`{"cmd":"go test ./...","exit":0}`)); err != nil {
		t.Fatalf("InsertEvent: %v", err)
	}

	recent, err := LoadRecentSessionTraces(st.DB, now.Add(-time.Hour), 10)
	if err != nil {
		t.Fatalf("LoadRecentSessionTraces: %v", err)
	}
	if len(recent) != 1 || recent[0].ID != "sess-db-01" || len(recent[0].Events) != 1 {
		t.Fatalf("unexpected recent traces: %+v", recent)
	}

	if got := Slugify("CON"); got != "skill-con" {
		t.Errorf("Slugify(CON) = %q, want skill-con", got)
	}
	if got := Slugify("foo:bar\\baz/qux"); strings.ContainsAny(got, ":\\/") {
		t.Errorf("Slugify produced path-unsafe characters: %q", got)
	}
}
