package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/version"
)

// TestS4_A2ASQLitePersistenceAcrossServerRestarts verifies that web.NewServer
// automatically wires SQLite a2a_tasks persistence whenever deps.Store != nil:
// an input-required A2A task created on Server 1 persists to SQLite and cleanly
// resumes to completed on a brand-new Server 2 pointing at the same SQLite DB.
func TestS4_A2ASQLitePersistenceAcrossServerRestarts(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "uta.db")
	blobsDir := filepath.Join(tmp, "blobs")
	if err := os.MkdirAll(blobsDir, 0o755); err != nil {
		t.Fatalf("mkdir blobs: %v", err)
	}

	makeDeps := func(st *store.Store) Deps {
		reg := provider.NewRegistry()
		return Deps{
			Context:     context.Background(),
			Store:       st,
			Blobs:       store.NewBlobs(blobsDir),
			Registry:    reg,
			StateDir:    tmp,
			ProjectRoot: tmp,
			GlobalHome:  tmp,
			ProjectName: "s4-a2a-persist",
			Version:     version.Version,
			Workdir:     tmp,
			ErrOut:      &bytes.Buffer{},
			MCPServer: func() *mcp.Server {
				return newTestMCPServer(st, reg)
			},
		}
	}

	// Server 1: create an input-required A2A task for a mutating tool without confirm.
	st1, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store 1: %v", err)
	}
	srv1 := NewServer(makeDeps(st1))

	irRec := doWebReq(t, srv1.Handler(), http.MethodPost, "/api/a2a/rpc",
		`{"jsonrpc":"2.0","id":1,"method":"message/send","params":{"contextId":"ctx-restart","tool":"uta_ideas_add","arguments":{"title":"survives-sqlite-restart"}}}`, "")
	if irRec.Code != http.StatusOK {
		t.Fatalf("server1 message/send = %d: %s", irRec.Code, irRec.Body.String())
	}
	irTask := decodeA2ATaskResult(t, decodeA2ARPCResponse(t, irRec))
	if irTask.ID == "" || irTask.Status.State != a2aTaskStateInputRequired {
		t.Fatalf("expected input-required task on server1, got %+v", irTask)
	}

	// Verify durable row landed directly in SQLite a2a_tasks table.
	row1, err := st1.GetA2ATask(irTask.ID)
	if err != nil {
		t.Fatalf("st1.GetA2ATask(%q): %v", irTask.ID, err)
	}
	if row1.State != a2aTaskStateInputRequired || row1.ContextID != "ctx-restart" {
		t.Fatalf("unexpected persisted row on server1: %+v", row1)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("close store 1: %v", err)
	}

	// Server 2: brand-new Store & Server pointing at the same SQLite DB file.
	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen store 2: %v", err)
	}
	defer func() { _ = st2.Close() }()
	srv2 := NewServer(makeDeps(st2))

	// tasks/get recovers the input-required task from SQLite.
	getRec := doWebReq(t, srv2.Handler(), http.MethodPost, "/api/a2a/rpc",
		fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tasks/get","params":{"id":%q}}`, irTask.ID), "")
	got := decodeA2ATaskResult(t, decodeA2ARPCResponse(t, getRec))
	if got.ID != irTask.ID || got.Status.State != a2aTaskStateInputRequired {
		t.Fatalf("server2 tasks/get = %+v, want input-required %s", got, irTask.ID)
	}

	// Resume the persisted input-required task on Server 2 -> completes cleanly!
	resumeRec := doWebReq(t, srv2.Handler(), http.MethodPost, "/api/a2a/rpc",
		fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"message/send","params":{"taskId":%q,"confirmed":true}}`, irTask.ID), "")
	if resumeRec.Code != http.StatusOK {
		t.Fatalf("server2 resume = %d: %s", resumeRec.Code, resumeRec.Body.String())
	}
	resumed := decodeA2ATaskResult(t, decodeA2ARPCResponse(t, resumeRec))
	if resumed.ID != irTask.ID || resumed.Status.State != a2aTaskStateCompleted {
		t.Fatalf("expected completed task after restart resume, got %+v", resumed)
	}
	if len(resumed.Artifacts) == 0 || !strings.Contains(resumed.Artifacts[0].Parts[0].Text, "survives-sqlite-restart") {
		t.Fatalf("expected created idea in resumed artifact, got %+v", resumed.Artifacts)
	}

	row2, err := st2.GetA2ATask(irTask.ID)
	if err != nil {
		t.Fatalf("st2.GetA2ATask(%q): %v", irTask.ID, err)
	}
	if row2.State != a2aTaskStateCompleted {
		t.Fatalf("persisted state after resume = %q, want completed", row2.State)
	}
}

// TestS4_ConcurrentHITLActionsInSameSession verifies that two concurrent
// pending HITL actions inside the same session are both listed via
// GET /api/hitl/pending and can be independently approved/chosen via
// POST /api/hitl/action and POST /api/hitl/callback without clobbering or
// hiding each other.
func TestS4_ConcurrentHITLActionsInSameSession(t *testing.T) {
	deps, tmp := newTestDeps(t)
	secret := "concurrent-hitl-callback-secret-32b"
	deps.HITLSecret = secret
	handler := NewHandler(deps)

	const sessionID = "sess-concurrent-hitl-1"
	sessionDir := hitl.SessionDir(tmp, sessionID)
	now := time.Now().UTC()

	// Write two concurrent actions to the SAME session (pending.json pointer only tracks the newest).
	if err := hitl.WritePending(sessionDir, hitl.Pending{
		ActionID:    "act-alpha",
		SessionID:   sessionID,
		SubtaskID:   "sub-1",
		Action:      "tool_call",
		Severity:    "high",
		Prompt:      "Approve first concurrent action?",
		RequestedAt: now.Add(-2 * time.Second).Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("WritePending alpha: %v", err)
	}
	if err := hitl.WritePending(sessionDir, hitl.Pending{
		ActionID:    "act-beta",
		SessionID:   sessionID,
		SubtaskID:   "sub-2",
		Action:      "gate_choose",
		Severity:    "medium",
		Prompt:      "Pick deployment ring",
		Options:     []string{"canary", "prod"},
		RequestedAt: now.Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("WritePending beta: %v", err)
	}

	// GET /api/hitl/pending must return BOTH concurrent pending items.
	listRec := doWebReq(t, handler, http.MethodGet, "/api/hitl/pending", "", "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/hitl/pending = %d: %s", listRec.Code, listRec.Body.String())
	}
	var pending []hitl.Pending
	if err := json.Unmarshal(listRec.Body.Bytes(), &pending); err != nil {
		t.Fatalf("decode pending: %v", err)
	}
	if len(pending) != 2 {
		t.Fatalf("got %d pending items, want 2: %+v", len(pending), pending)
	}

	// Approve the OLDER action (act-alpha, NOT pointed to by pending.json) via POST /api/hitl/action.
	recAlpha := doWebReq(t, handler, http.MethodPost, "/api/hitl/action",
		fmt.Sprintf(`{"session_id":%q,"action_id":"act-alpha","decision":"approve"}`, sessionID), "")
	if recAlpha.Code != http.StatusOK {
		t.Fatalf("approve act-alpha = %d: %s", recAlpha.Code, recAlpha.Body.String())
	}
	if _, err := os.Stat(hitl.ApprovedPath(sessionDir, "act-alpha")); err != nil {
		t.Fatalf("missing act-alpha.approved: %v", err)
	}

	// Approve the SECOND concurrent action (act-beta) via signed POST /api/hitl/callback with option choice.
	tok, err := hitl.SignAction(secret, hitl.SignedAction{
		SessionID: sessionID,
		ActionID:  "act-beta",
		Decision:  "approve",
		Option:    "canary",
		ExpiresAt: time.Now().UTC().Add(10 * time.Minute).Unix(),
		Nonce:     "nonce-concurrent-beta",
	})
	if err != nil {
		t.Fatalf("SignAction: %v", err)
	}
	cbBody, _ := json.Marshal(map[string]string{"token": tok})
	recBeta := doWebReq(t, handler, http.MethodPost, "/api/hitl/callback", string(cbBody), "")
	if recBeta.Code != http.StatusOK {
		t.Fatalf("callback act-beta = %d: %s", recBeta.Code, recBeta.Body.String())
	}
	betaBytes, err := os.ReadFile(hitl.ApprovedPath(sessionDir, "act-beta"))
	if err != nil || strings.TrimSpace(string(betaBytes)) != "canary" {
		t.Fatalf("act-beta.approved = %q err=%v, want canary", string(betaBytes), err)
	}
	// act-alpha marker must remain untouched.
	if _, err := os.Stat(hitl.ApprovedPath(sessionDir, "act-alpha")); err != nil {
		t.Fatalf("act-alpha.approved vanished after act-beta approval: %v", err)
	}
}

// TestS4_SuspendedRunAutoResumeCallback verifies that approving a durable
// suspended_runs checkpoint via POST /api/hitl/action or POST /api/hitl/callback
// fires the async resume hook and includes "resumed": true in the JSON response,
// while denials do not trigger auto-resume.
func TestS4_SuspendedRunAutoResumeCallback(t *testing.T) {
	deps, tmp := newTestDeps(t)
	secret := "suspended-resume-webhook-secret-32b"
	deps.HITLSecret = secret

	resumedCh := make(chan store.SuspendedRun, 4)
	deps.ResumeSuspended = func(_ context.Context, run store.SuspendedRun) error {
		resumedCh <- run
		return nil
	}

	srv := NewServer(deps)
	handler := srv.Handler()
	now := time.Now().UTC()

	seedSuspended := func(sessionID, actionID, kind string) {
		t.Helper()
		if err := deps.Store.CreateSession(store.Session{
			ID:        sessionID,
			Goal:      "suspended goal " + sessionID,
			Worker:    "stub",
			Status:    "awaiting_signature",
			CreatedAt: now,
		}); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		if err := deps.Store.SaveSuspendedRun(store.SuspendedRun{
			SessionID: sessionID,
			Kind:      kind,
			ActionID:  actionID,
			StateJSON: fmt.Sprintf(`{"session_id":%q,"action_id":%q}`, sessionID, actionID),
			CreatedAt: now,
			UpdatedAt: now,
		}); err != nil {
			t.Fatalf("SaveSuspendedRun: %v", err)
		}
		if err := hitl.WritePending(hitl.SessionDir(tmp, sessionID), hitl.Pending{
			ActionID:    actionID,
			SessionID:   sessionID,
			Action:      "tool_call",
			Severity:    "high",
			Prompt:      "Approve suspended action?",
			RequestedAt: now.Format(time.RFC3339),
		}); err != nil {
			t.Fatalf("WritePending: %v", err)
		}
	}

	// 1. POST /api/hitl/action approval triggers ResumeSuspended and sets "resumed": true.
	seedSuspended("sess-susp-action", "act-susp-1", "dag")
	rec := doWebReq(t, handler, http.MethodPost, "/api/hitl/action",
		`{"session_id":"sess-susp-action","action_id":"act-susp-1","decision":"approve"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/hitl/action = %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp["ok"] != true || resp["action"] != "approved" || resp["resumed"] != true {
		t.Fatalf("unexpected /api/hitl/action response: %+v", resp)
	}
	select {
	case got := <-resumedCh:
		if got.SessionID != "sess-susp-action" || got.ActionID != "act-susp-1" || got.Kind != "dag" {
			t.Fatalf("unexpected resumed run: %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ResumeSuspended callback on /api/hitl/action")
	}

	// 2. POST /api/hitl/callback approval triggers ResumeSuspended and sets "resumed": true.
	seedSuspended("sess-susp-cb", "act-susp-2", "reflector")
	tok, err := hitl.SignAction(secret, hitl.SignedAction{
		SessionID: "sess-susp-cb",
		ActionID:  "act-susp-2",
		Decision:  "approve",
		ExpiresAt: time.Now().UTC().Add(10 * time.Minute).Unix(),
		Nonce:     "nonce-susp-cb-1",
	})
	if err != nil {
		t.Fatalf("SignAction: %v", err)
	}
	cbPayload, _ := json.Marshal(map[string]string{"token": tok})
	cbRec := doWebReq(t, handler, http.MethodPost, "/api/hitl/callback", string(cbPayload), "")
	if cbRec.Code != http.StatusOK {
		t.Fatalf("POST /api/hitl/callback = %d: %s", cbRec.Code, cbRec.Body.String())
	}
	var cbResp map[string]any
	if err := json.Unmarshal(cbRec.Body.Bytes(), &cbResp); err != nil {
		t.Fatalf("decode callback response: %v", err)
	}
	if cbResp["ok"] != true || cbResp["decision"] != "approve" || cbResp["resumed"] != true {
		t.Fatalf("unexpected /api/hitl/callback response: %+v", cbResp)
	}
	select {
	case got := <-resumedCh:
		if got.SessionID != "sess-susp-cb" || got.ActionID != "act-susp-2" || got.Kind != "reflector" {
			t.Fatalf("unexpected callback resumed run: %+v", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ResumeSuspended callback on /api/hitl/callback")
	}

	// 3. Denial must NOT trigger auto-resume or include "resumed": true.
	seedSuspended("sess-susp-deny", "act-susp-3", "dag")
	denyRec := doWebReq(t, handler, http.MethodPost, "/api/hitl/action",
		`{"session_id":"sess-susp-deny","action_id":"act-susp-3","decision":"deny","reason":"blocked"}`, "")
	if denyRec.Code != http.StatusOK {
		t.Fatalf("POST /api/hitl/action deny = %d: %s", denyRec.Code, denyRec.Body.String())
	}
	var denyResp map[string]any
	_ = json.Unmarshal(denyRec.Body.Bytes(), &denyResp)
	if _, hasResumed := denyResp["resumed"]; hasResumed {
		t.Fatalf("deny response must not set resumed, got %+v", denyResp)
	}

	waitCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.WaitForResumes(waitCtx); err != nil {
		t.Fatalf("WaitForResumes: %v", err)
	}
	select {
	case unexpected := <-resumedCh:
		t.Fatalf("unexpected resume triggered on denial: %+v", unexpected)
	default:
	}
}

type suspendThenSucceedProvider struct {
	name  string
	calls atomic.Int32
}

func (p *suspendThenSucceedProvider) Name() string { return p.name }

func (p *suspendThenSucceedProvider) Detect(_ context.Context) provider.Detection {
	return provider.Detection{Available: true, Version: "stub-1.0"}
}

func (p *suspendThenSucceedProvider) RunHeadless(ctx context.Context, _ string, _ provider.RunOptions, events chan<- provider.Event) (provider.RunResult, error) {
	p.calls.Add(1)
	if events != nil {
		events <- provider.Event{
			Kind:    provider.EventToolCall,
			Payload: json.RawMessage(`{"name":"Bash","input":{"command":"deploy prod"}}`),
		}
	}
	// Brief wait so event drainer processes HITL suspension before RunHeadless returns.
	select {
	case <-ctx.Done():
		return provider.RunResult{}, ctx.Err()
	case <-time.After(40 * time.Millisecond):
	}
	return provider.RunResult{FinalText: "deploy-prod-succeeded"}, nil
}

// TestS4_BuiltInSuspendedDAGAutoResumeEndToEnd exercises the full zero-process
// durable HITL flow without a custom ResumeSuspended override:
// Supervisor.Run suspends -> POST /api/hitl/action approves -> Server launches
// built-in Supervisor.ResumeDAG -> suspended_runs is cleared and the resumed
// session completes in SQLite.
func TestS4_BuiltInSuspendedDAGAutoResumeEndToEnd(t *testing.T) {
	deps, tmp := newTestDeps(t)
	prov := &suspendThenSucceedProvider{name: "stub"}
	if err := deps.Registry.Register(prov, false); err != nil {
		t.Fatalf("register provider: %v", err)
	}

	// Phase 1: run Supervisor with SuspendOnHITL=true so it checkpoints and suspends.
	bus := trajectory.NewBus()
	defer bus.Shutdown()
	sup := engine.New(engine.Deps{
		Store:    deps.Store,
		Blobs:    deps.Blobs,
		Recorder: trajectory.NewRecorder(deps.Store),
		Bus:      bus,
		Registry: deps.Registry,
	})
	res1, err1 := sup.Run(context.Background(), engine.RunRequest{
		Goal:          "deploy production",
		WorkerName:    "stub",
		Workdir:       tmp,
		SkipSynthesis: true,
		SuspendOnHITL: true,
		HITLStateDir:  tmp,
		HITLTriggers:  []string{"Bash(deploy*)"},
		PreSetSubtasks: []engine.SubtaskSpec{
			{ID: "s1", Title: "Deploy", Prompt: "run deploy prod"},
		},
	})
	var susp *engine.ErrRunSuspended
	if !errors.As(err1, &susp) {
		t.Fatalf("expected *engine.ErrRunSuspended, got res=%+v err=%v", res1, err1)
	}
	if res1.Status != "awaiting_signature" {
		t.Fatalf("initial status = %q, want awaiting_signature", res1.Status)
	}

	// Phase 2: approve via Web Control Plane POST /api/hitl/action using built-in resume.
	srv := NewServer(deps)
	rec := doWebReq(t, srv.Handler(), http.MethodPost, "/api/hitl/action",
		fmt.Sprintf(`{"session_id":%q,"action_id":%q,"decision":"approve"}`, susp.SessionID, susp.ActionID), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/hitl/action = %d: %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["ok"] != true || resp["resumed"] != true {
		t.Fatalf("expected ok=true resumed=true, got %+v", resp)
	}

	// Wait for built-in async ResumeDAG goroutine to finish.
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.WaitForResumes(waitCtx); err != nil {
		t.Fatalf("WaitForResumes: %v", err)
	}

	// suspended_runs row must be consumed and a new completed resumed session must exist.
	if _, err := deps.Store.GetSuspendedRun(susp.SessionID); err == nil {
		t.Fatalf("expected suspended_runs row for %s to be deleted after resume", susp.SessionID)
	}
	sessions, err := deps.Store.ListSessions(10, 0, "")
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	foundCompleted := false
	for _, sess := range sessions {
		if sess.ID != susp.SessionID && sess.Status == "completed" && strings.Contains(sess.MetaJSON, susp.SessionID) {
			foundCompleted = true
			break
		}
	}
	if !foundCompleted {
		t.Fatalf("expected completed resumed session linked to %s, sessions=%+v", susp.SessionID, sessions)
	}
}

func TestS4_WebOptInPIIRedaction(t *testing.T) {
	deps, _ := newTestDeps(t)
	now := time.Now().UTC()
	const sid = "eeeeeeee-1111-2222-3333-444444444444"
	_ = deps.Store.CreateSession(store.Session{
		ID:        sid,
		Goal:      "contact alice@example.com for onboarding",
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: now,
	})
	handler := NewHandler(deps)

	// Default (UTA_REDACT_PII unset): email preserved.
	t.Setenv("UTA_REDACT_PII", "")
	rOff := doWebReq(t, handler, http.MethodGet, "/api/sessions", "", "")
	if rOff.Code != http.StatusOK || !strings.Contains(rOff.Body.String(), "alice@example.com") {
		t.Fatalf("with UTA_REDACT_PII unset, expected email preserved: %d %s", rOff.Code, rOff.Body.String())
	}

	// Opt-in (UTA_REDACT_PII=1): email redacted.
	t.Setenv("UTA_REDACT_PII", "1")
	rOn := doWebReq(t, handler, http.MethodGet, "/api/sessions", "", "")
	if rOn.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions with UTA_REDACT_PII=1 = %d", rOn.Code)
	}
	if strings.Contains(rOn.Body.String(), "alice@example.com") {
		t.Fatalf("with UTA_REDACT_PII=1, email leaked in web response: %s", rOn.Body.String())
	}
}
