package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/store"
)

// setupMemoryProject mirrors setupIdeasProject: isolated HOME, isolated UTA
// global home, and an initialized project rooted at a fresh temp dir. Tests
// chdir into the project so newApp() resolves to the project DB.
func setupMemoryProject(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("UTA_HOME", "")
	t.Setenv("UTA_EMBEDDER", "off")
	t.Setenv("UTA_SANDBOX", "off")
	t.Setenv("UTA_DISABLED_PROVIDERS", "agy,claude,codex,gemini,nebius,openai,anthropic,openrouter,groq,ollama,lmstudio")

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	if err := config.SaveProject(root, &config.Project{Name: "memory-test"}); err != nil {
		t.Fatalf("SaveProject: %v", err)
	}

	prev, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(prev) })
	return root
}

// runMemory builds a fresh memory command tree and executes it with the
// given args. Returns stdout, stderr, and the executor error.
func runMemory(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := newMemoryCmd()
	var out, errBuf bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	cmd.SetArgs(args)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	err := cmd.ExecuteContext(context.Background())
	return out.String(), errBuf.String(), err
}

// seedMemoryFacts opens the project DB directly and writes the supplied
// facts, then closes the store so the CLI can reopen it.
func seedMemoryFacts(t *testing.T, root string, facts ...memory.Fact) {
	t.Helper()
	st, err := store.Open(paths.DB(paths.ProjectStateDir(root)))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	m := memory.New(st.DB)
	for _, f := range facts {
		if _, err := m.Write(f); err != nil {
			t.Fatalf("seed Write: %v", err)
		}
	}
}

func TestMemoryStats_TextEmpty(t *testing.T) {
	setupMemoryProject(t)

	out, _, err := runMemory(t, "stats")
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	// Header and TOTAL row should render even when there are no rows.
	if !strings.Contains(out, "SOURCE_MODE") || !strings.Contains(out, "COUNT") {
		t.Errorf("missing header row: %q", out)
	}
	if !strings.Contains(out, "TOTAL") || !strings.Contains(out, "0") {
		t.Errorf("missing TOTAL row with 0: %q", out)
	}
}

func TestMemoryStats_TextAggregatesByMode(t *testing.T) {
	root := setupMemoryProject(t)

	// Seed: 2 audit + 1 dev + 1 with empty source_mode. The CLI groups by
	// source_mode and should render the empty mode as "(none)".
	seedMemoryFacts(t, root,
		memory.Fact{SourceMode: "audit", Kind: "lint_rule", Body: "b1", Tags: []string{"alpha"}},
		memory.Fact{SourceMode: "audit", Kind: "lint_rule", Body: "b2", Tags: []string{"beta"}},
		memory.Fact{SourceMode: "dev", Kind: "note", Body: "b3", Tags: []string{"gamma"}},
		memory.Fact{SourceMode: "", Kind: "note", Body: "b4", Tags: []string{"delta"}},
	)

	out, _, err := runMemory(t, "stats")
	if err != nil {
		t.Fatalf("stats: %v", err)
	}

	// Each mode label should appear with its count on the same line.
	wantLine := func(label string, count int) {
		t.Helper()
		found := false
		for _, line := range strings.Split(out, "\n") {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			if fields[0] == label && fields[len(fields)-1] == itoa(count) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected line with label=%q count=%d in:\n%s", label, count, out)
		}
	}

	wantLine("audit", 2)
	wantLine("dev", 1)
	// Graceful handling of empty source_mode: rendered as "(none)".
	wantLine("(none)", 1)
	wantLine("TOTAL", 4)
}

func TestMemoryStats_JSONEmission(t *testing.T) {
	root := setupMemoryProject(t)

	seedMemoryFacts(t, root,
		memory.Fact{SourceMode: "audit", Kind: "lint_rule", Body: "b1", Tags: []string{"alpha"}},
		memory.Fact{SourceMode: "dev", Kind: "note", Body: "b2", Tags: []string{"beta"}},
		memory.Fact{SourceMode: "dev", Kind: "note", Body: "b3", Tags: []string{"gamma"}},
		memory.Fact{SourceMode: "", Kind: "note", Body: "b4", Tags: []string{"delta"}},
	)

	out, _, err := runMemory(t, "stats", "--json")
	if err != nil {
		t.Fatalf("stats --json: %v", err)
	}

	var payload struct {
		Total        int            `json:"total"`
		BySourceMode map[string]int `json:"by_source_mode"`
	}
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("decode json: %v\nraw=%s", err, out)
	}

	if payload.Total != 4 {
		t.Errorf("total: got %d want 4", payload.Total)
	}
	want := map[string]int{"audit": 1, "dev": 2, "": 1}
	if len(payload.BySourceMode) != len(want) {
		t.Errorf("by_source_mode size: got %d want %d (%v)", len(payload.BySourceMode), len(want), payload.BySourceMode)
	}
	for k, v := range want {
		if payload.BySourceMode[k] != v {
			t.Errorf("by_source_mode[%q]: got %d want %d", k, payload.BySourceMode[k], v)
		}
	}
}

func TestMemoryStats_JSONFlagParsing(t *testing.T) {
	// With no facts and --json, output must still be valid JSON (not the
	// tab-writer text format). This pins down the flag parsing path.
	setupMemoryProject(t)

	out, _, err := runMemory(t, "stats", "--json")
	if err != nil {
		t.Fatalf("stats --json: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("empty --json should be valid JSON: %v\nraw=%s", err, out)
	}
	if _, ok := payload["total"]; !ok {
		t.Errorf("json missing 'total' key: %v", payload)
	}
	if _, ok := payload["by_source_mode"]; !ok {
		t.Errorf("json missing 'by_source_mode' key: %v", payload)
	}
}

// itoa is a tiny helper that keeps the text-mode assertions readable
// without pulling in strconv at the call site.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

func TestMemoryCLI_AddListSupersedeAndForgetLifecycle(t *testing.T) {
	setupMemoryProject(t)

	// 1. Add two facts (one with --json, one positional).
	outAdd1, _, err := runMemory(t, "add",
		"--kind", "lint_rule",
		"--mode", "audit",
		"--tag", "solidity,reentrancy",
		"--confidence", "0.9",
		"--body", "check external call ordering v1",
		"--json",
	)
	if err != nil {
		t.Fatalf("memory add #1: %v", err)
	}
	var f1 memory.Fact
	if err := json.Unmarshal([]byte(outAdd1), &f1); err != nil {
		t.Fatalf("decode add #1: %v\nraw=%s", err, outAdd1)
	}
	if f1.ID <= 0 || f1.Confidence != 0.9 || f1.Kind != "lint_rule" {
		t.Fatalf("unexpected added fact #1: %+v", f1)
	}

	if _, _, err := runMemory(t, "add", "temporary ops scratch note", "--mode", "ops"); err != nil {
		t.Fatalf("memory add #2: %v", err)
	}

	// 2. Supersede fact #1 with v2.
	outSup, _, err := runMemory(t, "supersede", itoa(int(f1.ID)), "check external call ordering v2 with guard", "--json")
	if err != nil {
		t.Fatalf("memory supersede: %v", err)
	}
	var supPayload struct {
		SupersededID int64       `json:"superseded_id"`
		NewFact      memory.Fact `json:"new_fact"`
	}
	if err := json.Unmarshal([]byte(outSup), &supPayload); err != nil {
		t.Fatalf("decode supersede: %v\nraw=%s", err, outSup)
	}
	if supPayload.SupersededID != f1.ID || supPayload.NewFact.ID <= f1.ID {
		t.Fatalf("unexpected supersede payload: %+v", supPayload)
	}

	// 3. Forget fact #2 (ID = f1.ID + 1).
	forgetID := int(f1.ID) + 1
	if outForget, _, err := runMemory(t, "forget", itoa(forgetID)); err != nil {
		t.Fatalf("memory forget: %v", err)
	} else if !strings.Contains(outForget, "forgot fact") {
		t.Errorf("unexpected forget output: %q", outForget)
	}

	// 4. Active list should contain ONLY the superseding v2 fact.
	outActive, _, err := runMemory(t, "list", "--json")
	if err != nil {
		t.Fatalf("memory list --json: %v", err)
	}
	var activeFacts []memory.Fact
	if err := json.Unmarshal([]byte(outActive), &activeFacts); err != nil {
		t.Fatalf("decode active list: %v\nraw=%s", err, outActive)
	}
	if len(activeFacts) != 1 || activeFacts[0].ID != supPayload.NewFact.ID {
		t.Fatalf("active list = %+v, want only ID=%d", activeFacts, supPayload.NewFact.ID)
	}

	// 5. Historical list (--all) returns all 3 rows with audit provenance intact.
	outAll, _, err := runMemory(t, "list", "--all")
	if err != nil {
		t.Fatalf("memory list --all: %v", err)
	}
	for _, want := range []string{"superseded->#", "forgotten", "active"} {
		if !strings.Contains(outAll, want) {
			t.Errorf("list --all missing state %q:\n%s", want, outAll)
		}
	}

	// 6. Stats reflects active facts by default (1) and all facts with --all (3).
	outStats, _, err := runMemory(t, "stats", "--json")
	if err != nil {
		t.Fatalf("stats --json: %v", err)
	}
	var stActive struct {
		Total int `json:"total"`
	}
	_ = json.Unmarshal([]byte(outStats), &stActive)
	if stActive.Total != 1 {
		t.Errorf("active stats total = %d, want 1", stActive.Total)
	}

	outStatsAll, _, err := runMemory(t, "stats", "--all", "--json")
	if err != nil {
		t.Fatalf("stats --all --json: %v", err)
	}
	var stAll struct {
		Total int `json:"total"`
	}
	_ = json.Unmarshal([]byte(outStatsAll), &stAll)
	if stAll.Total != 3 {
		t.Errorf("historical stats total = %d, want 3", stAll.Total)
	}
}

func TestMemoryListCLI_AsOfSnapshot(t *testing.T) {
	root := setupMemoryProject(t)
	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	t1 := time.Date(2026, 6, 2, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 6, 3, 10, 0, 0, 0, time.UTC)

	st, err := store.Open(paths.DB(paths.ProjectStateDir(root)))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	m := memory.New(st.DB)
	id1, err := m.Write(memory.Fact{SourceMode: "dev", Kind: "note", Body: "as-of v1", CreatedAt: t0})
	if err != nil {
		st.Close()
		t.Fatalf("Write: %v", err)
	}
	id2, err := m.Supersede(id1, memory.Fact{Body: "as-of v2", CreatedAt: t2})
	if err != nil {
		st.Close()
		t.Fatalf("Supersede: %v", err)
	}
	st.Close()

	outT1, _, err := runMemory(t, "list", "--as-of", t1.Format(time.RFC3339), "--json")
	if err != nil {
		t.Fatalf("list --as-of t1: %v", err)
	}
	var factsT1 []memory.Fact
	if err := json.Unmarshal([]byte(outT1), &factsT1); err != nil {
		t.Fatalf("decode as-of t1: %v\nraw=%s", err, outT1)
	}
	if len(factsT1) != 1 || factsT1[0].ID != id1 {
		t.Fatalf("as-of t1 = %+v, want only id=%d", factsT1, id1)
	}

	outT2, _, err := runMemory(t, "list", "--as-of", "2026-06-03", "--json")
	if err != nil {
		t.Fatalf("list --as-of date: %v", err)
	}
	var factsT2 []memory.Fact
	if err := json.Unmarshal([]byte(outT2), &factsT2); err != nil {
		t.Fatalf("decode as-of date: %v\nraw=%s", err, outT2)
	}
	if len(factsT2) != 1 || factsT2[0].ID != id2 {
		t.Fatalf("as-of 2026-06-03 = %+v, want only id=%d", factsT2, id2)
	}

	if _, _, err := runMemory(t, "list", "--as-of", "not-a-date"); err == nil {
		t.Error("expected error for invalid --as-of timestamp")
	}
}

func TestMemoryDreamCLI_DryRunAndOfflineConsolidation(t *testing.T) {
	root := setupMemoryProject(t)
	now := time.Now().UTC()

	seedMemoryFacts(t, root,
		memory.Fact{SourceMode: "dev", Kind: "lint_rule", Body: "always format go imports alphabetically", CreatedAt: now.Add(-time.Hour), Tags: []string{"go"}},
		memory.Fact{SourceMode: "dev", Kind: "lint_rule", Body: "always format all go imports alphabetically", CreatedAt: now.Add(-30 * time.Minute), Tags: []string{"lint"}},
	)

	// Seed a gate_failed -> gate_passed session directly into the project DB.
	st, err := store.Open(paths.DB(paths.ProjectStateDir(root)))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := st.CreateSession(store.Session{
		ID:        "sess-dream-cli-01",
		Goal:      "fix windows filepath separator handling",
		Worker:    "nebius",
		Status:    "completed",
		ModeName:  "dev",
		CreatedAt: now.Add(-15 * time.Minute),
	}); err != nil {
		st.Close()
		t.Fatalf("CreateSession: %v", err)
	}
	_ = st.InsertEvent("sess-dream-cli-01", "", 1, now.Add(-14*time.Minute), "gate_failed", json.RawMessage(`{"cmd":"go test ./internal/paths/...","exit":1,"stderr_tail":"backslash mismatch"}`))
	_ = st.InsertEvent("sess-dream-cli-01", "", 2, now.Add(-13*time.Minute), "gate_passed", json.RawMessage(`{"cmd":"go test ./internal/paths/...","exit":0}`))
	st.Close()

	// Dry-run JSON must preview merges and candidate skills without mutating active count.
	dryOut, _, err := runMemory(t, "dream", "--since", "7d", "--dry-run", "--json")
	if err != nil {
		t.Fatalf("memory dream --dry-run: %v", err)
	}
	var dryRep memory.DreamReport
	if err := json.Unmarshal([]byte(dryOut), &dryRep); err != nil {
		t.Fatalf("decode dry dream report: %v\nraw=%s", err, dryOut)
	}
	if !dryRep.DryRun || len(dryRep.Merged) != 1 || len(dryRep.CandidateSkills) != 1 {
		t.Fatalf("unexpected dry-run dream report: %+v", dryRep)
	}

	// Real offline dream pass commits the merge and adds the gate_recovery fact.
	realOut, _, err := runMemory(t, "dream", "--since", "7d", "--worker", "off")
	if err != nil {
		t.Fatalf("memory dream --worker off: %v", err)
	}
	if !strings.Contains(realOut, "[merge]") || !strings.Contains(realOut, "candidate skills") {
		t.Errorf("unexpected dream text output:\n%s", realOut)
	}

	// Unknown explicit --worker must surface an error.
	if _, _, err := runMemory(t, "dream", "--worker", "nonexistent-provider"); err == nil {
		t.Error("expected error for unknown --worker")
	}
}
