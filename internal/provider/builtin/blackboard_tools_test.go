package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/policy"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

func TestBlackboardTools_ConcurrentWorkersSQLiteExchangeAndMemoryRecall(t *testing.T) {
	clearEnv(t, "UTA_HOME", "UTA_PROJECT_ROOT", "LOCAL_API_KEY", "LOCAL_MODEL", "LOCAL_BASE_URL")

	projRoot := t.TempDir()
	stateDir := filepath.Join(projRoot, ".uta", "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(stateDir, "uta.db")

	// Seed institutional memory facts into the project SQLite DB before launching workers.
	seedStore, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	memStore := memory.New(seedStore.DB)
	if _, err := memStore.Write(memory.Fact{
		SourceMode: "audit",
		Kind:       "lint_rule",
		Body:       "All external webhook handlers MUST verify HMAC-SHA256 signatures before JSON decoding.",
		Tags:       []string{"webhook", "hmac", "security"},
	}); err != nil {
		seedStore.Close()
		t.Fatalf("seed memory fact 1: %v", err)
	}
	if _, err := memStore.Write(memory.Fact{
		SourceMode: "dev",
		Kind:       "session_outcome",
		Body:       "Database migrations run under WAL pragma with busy_timeout 5000ms.",
		Tags:       []string{"sqlite", "migrations"},
	}); err != nil {
		seedStore.Close()
		t.Fatalf("seed memory fact 2: %v", err)
	}
	seedStore.Close()

	// Synchronization channel so Worker B reads after Worker A posts its discovery,
	// while both workers also perform concurrent writes/reads against the shared SQLite DB.
	workerAPosted := make(chan struct{})
	var postOnce sync.Once

	epA := newFakeEndpoint(t, func(n int, call recordedCall) (int, string) {
		switch n {
		case 0:
			return http.StatusOK, toolReply("memory_recall", `{"query":"webhook HMAC signature security"}`)
		case 1:
			return http.StatusOK, toolReply("whiteboard_write", `{"key":"webhook_contract","value":"X-UTA-Signature-256 required on POST /hooks"}`)
		case 2:
			postOnce.Do(func() { close(workerAPosted) })
			return http.StatusOK, toolReply("whiteboard_write", `{"key":"worker_a_status","value":{"ready":true,"port":9091}}`)
		default:
			msgs, _ := call.Body["messages"].([]any)
			var dump []string
			for _, m := range msgs {
				mm, _ := m.(map[string]any)
				if mm["role"] == "tool" {
					s, _ := mm["content"].(string)
					dump = append(dump, s)
				}
			}
			return http.StatusOK, textReply("A_DONE: " + strings.Join(dump, " | "))
		}
	})

	epB := newFakeEndpoint(t, func(n int, call recordedCall) (int, string) {
		switch n {
		case 0:
			select {
			case <-workerAPosted:
			case <-time.After(5 * time.Second):
			}
			return http.StatusOK, toolReply("whiteboard_read", `{"key":"webhook_contract"}`)
		case 1:
			return http.StatusOK, toolReply("whiteboard_write", `{"key":"worker_b_ack","value":"verified X-UTA-Signature-256 middleware"}`)
		case 2:
			return http.StatusOK, toolReply("whiteboard_read", `{}`)
		case 3:
			return http.StatusOK, toolReply("memory_recall", `{"query":"sqlite WAL migrations"}`)
		default:
			msgs, _ := call.Body["messages"].([]any)
			var dump []string
			for _, m := range msgs {
				mm, _ := m.(map[string]any)
				if mm["role"] == "tool" {
					s, _ := mm["content"].(string)
					dump = append(dump, s)
				}
			}
			return http.StatusOK, textReply("B_DONE: " + strings.Join(dump, " | "))
		}
	})

	provA := mustProvider(t, OpenAIConfig{Name: "local", BaseURL: epA.srv.URL, Model: "worker-a", KeyOptional: true, Options: map[string]string{OptMCP: "0"}})
	provB := mustProvider(t, OpenAIConfig{Name: "local", BaseURL: epB.srv.URL, Model: "worker-b", KeyOptional: true, Options: map[string]string{OptMCP: "0"}})

	sharedEnv := []string{"UTA_PROJECT_ROOT=" + projRoot, "UTA_LOCAL_STREAM=0"}
	var (
		resA, resB provider.RunResult
		errA, errB error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		resA, errA = provA.RunHeadless(context.Background(), "Recall webhook rules and publish contract", provider.RunOptions{
			Workdir:         projRoot,
			Role:            provider.RoleWorker,
			PreApproveTools: []string{"*"},
			Env:             append(append([]string(nil), sharedEnv...), "UTA_WORKER_ID=w-alpha"),
		}, nil)
	}()
	go func() {
		defer wg.Done()
		resB, errB = provB.RunHeadless(context.Background(), "Read sibling contract, acknowledge, and recall DB rules", provider.RunOptions{
			Workdir:         projRoot,
			Role:            provider.RoleWorker,
			PreApproveTools: []string{"*"},
			Env:             append(append([]string(nil), sharedEnv...), "UTA_WORKER_ID=w-beta"),
		}, nil)
	}()
	wg.Wait()

	if errA != nil {
		t.Fatalf("Worker A failed: %v", errA)
	}
	if errB != nil {
		t.Fatalf("Worker B failed: %v", errB)
	}

	if !strings.Contains(resA.FinalText, "HMAC-SHA256") {
		t.Errorf("Worker A did not recall HMAC institutional fact: %s", resA.FinalText)
	}
	if !strings.Contains(resB.FinalText, "X-UTA-Signature-256 required on POST /hooks") {
		t.Errorf("Worker B did not read Worker A's blackboard note: %s", resB.FinalText)
	}
	if !strings.Contains(resB.FinalText, "worker_b_ack") || !strings.Contains(resB.FinalText, "webhook_contract") {
		t.Errorf("Worker B empty-key whiteboard_read did not list shared entries: %s", resB.FinalText)
	}
	if !strings.Contains(resB.FinalText, "busy_timeout 5000ms") {
		t.Errorf("Worker B did not recall SQLite WAL institutional fact: %s", resB.FinalText)
	}

	// Verify all notes persisted cleanly into the SQLite whiteboard table.
	verifyStore, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer verifyStore.Close()
	entries, err := whiteboard.New(verifyStore.DB).List(20)
	if err != nil {
		t.Fatalf("whiteboard.List: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("persisted whiteboard entries = %d, want 3: %+v", len(entries), entries)
	}
}

func TestBlackboardTools_ConcurrentInMemoryFallbackInTempWorkdir(t *testing.T) {
	clearEnv(t, "UTA_HOME", "UTA_PROJECT_ROOT")
	tempWork := t.TempDir()
	opts := provider.RunOptions{Workdir: tempWork, Role: provider.RoleWorker}

	const workers = 8
	const keysPerWorker = 4 // 32 keys total -> tests latest-20 listing cap too
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; k < keysPerWorker; k++ {
				key := fmt.Sprintf("w%d_k%d", w, k)
				val := fmt.Sprintf("discovery-%d-%d", w, k)
				out, isErr := executeNebiusToolCall(context.Background(), toolCall("whiteboard_write", map[string]any{
					"key":   key,
					"value": val,
				}), opts)
				if isErr {
					t.Errorf("whiteboard_write(%s) error: %s", key, out)
					return
				}
				readOut, readErr := executeNebiusToolCall(context.Background(), toolCall("whiteboard_read", map[string]any{
					"key": key,
				}), opts)
				if readErr || !strings.Contains(readOut, val) {
					t.Errorf("whiteboard_read(%s) = %q (err=%v), want %q", key, readOut, readErr, val)
					return
				}
			}
		}()
	}
	wg.Wait()

	// Empty key lists at most the latest 20 entries.
	listOut, isErr := executeNebiusToolCall(context.Background(), toolCall("whiteboard_read", map[string]any{}), opts)
	if isErr {
		t.Fatalf("whiteboard_read list failed: %s", listOut)
	}
	lines := strings.Split(strings.TrimSpace(listOut), "\n")
	if len(lines) != 20 {
		t.Fatalf("expected latest 20 entries, got %d:\n%s", len(lines), listOut)
	}

	// Ensure no .uta state directory or SQLite file was created in the bare temp workdir.
	if _, err := os.Stat(filepath.Join(tempWork, ".uta")); err == nil {
		t.Fatal("in-memory fallback must not create .uta directory in bare temp workdir")
	}
}

func TestBlackboardTools_UTAHomeAndToolRoleInvariants(t *testing.T) {
	clearEnv(t, "UTA_HOME", "UTA_PROJECT_ROOT")
	homeDir := t.TempDir()
	st, err := store.Open(filepath.Join(homeDir, "uta.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := memory.New(st.DB).Write(memory.Fact{
		SourceMode: "ops",
		Kind:       "incident_lesson",
		Body:       "Canary rollouts require 5 minutes of zero-5xx telemetry before full cutover.",
		Tags:       []string{"canary", "rollout", "telemetry"},
	}); err != nil {
		st.Close()
		t.Fatal(err)
	}
	st.Close()

	opts := provider.RunOptions{
		Workdir: t.TempDir(),
		Role:    provider.RoleWorker,
		Env:     []string{"UTA_HOME=" + homeDir},
	}

	if out, isErr := executeNebiusToolCall(context.Background(), toolCall("whiteboard_write", map[string]any{
		"key":   "deploy_gate",
		"value": "canary healthy",
	}), opts); isErr {
		t.Fatalf("whiteboard_write via UTA_HOME failed: %s", out)
	}
	if out, isErr := executeNebiusToolCall(context.Background(), toolCall("whiteboard_read", map[string]any{
		"key": "deploy_gate",
	}), opts); isErr || !strings.Contains(out, "canary healthy") {
		t.Fatalf("whiteboard_read via UTA_HOME = %q (err=%v)", out, isErr)
	}
	if out, isErr := executeNebiusToolCall(context.Background(), toolCall("memory_recall", map[string]any{
		"query": "canary rollout telemetry",
	}), opts); isErr || !strings.Contains(out, "zero-5xx telemetry") {
		t.Fatalf("memory_recall via UTA_HOME = %q (err=%v)", out, isErr)
	}

	// Verify tool exposure & policy invariants:
	// 1. RolePlanner without OptPlannerTools gets 0 tools.
	if got := nebiusToolsFor(provider.RunOptions{Workdir: opts.Workdir, Role: provider.RolePlanner}); got != nil {
		t.Fatalf("RolePlanner without OptPlannerTools must have 0 tools, got %d", len(got))
	}
	// 2. RolePlanner with OptPlannerTools=1 gets ONLY the 4 read-only scout tools.
	scout := nebiusToolsFor(provider.RunOptions{
		Workdir: opts.Workdir,
		Role:    provider.RolePlanner,
		Env:     []string{"UTA_NEBIUS_PLANNER_TOOLS=1"},
	})
	var scoutNames []string
	for _, s := range scout {
		scoutNames = append(scoutNames, s.Function.Name)
	}
	if strings.Join(scoutNames, ",") != "read_file,list_dir,search_files,glob" {
		t.Fatalf("RolePlanner with OptPlannerTools got %v, want only 4 scout tools", scoutNames)
	}
	// 3. Scoped un-preapproved RoleWorker gets read-only blackboard/memory tools, NOT whiteboard_write.
	roWorker := nebiusToolsFor(opts)
	var hasRead, hasRecall, hasWrite bool
	for _, s := range roWorker {
		switch s.Function.Name {
		case "whiteboard_read":
			hasRead = true
		case "memory_recall":
			hasRecall = true
		case "whiteboard_write":
			hasWrite = true
		}
	}
	if !hasRead || !hasRecall || hasWrite {
		t.Fatalf("scoped read-only worker tools: read=%v recall=%v write=%v", hasRead, hasRecall, hasWrite)
	}
	// 4. Policy treats whiteboard_read and memory_recall as Allow by default, whiteboard_write as Ask.
	var pol *policy.Policy
	if v, _ := pol.Decide("whiteboard_read", json.RawMessage(`{}`)); v != policy.Allow {
		t.Errorf("policy default for whiteboard_read = %v, want allow", v)
	}
	if v, _ := pol.Decide("memory_recall", json.RawMessage(`{"query":"x"}`)); v != policy.Allow {
		t.Errorf("policy default for memory_recall = %v, want allow", v)
	}
	if v, _ := pol.Decide("whiteboard_write", json.RawMessage(`{"key":"k","value":"v"}`)); v != policy.Ask {
		t.Errorf("policy default for whiteboard_write = %v, want ask", v)
	}
}
