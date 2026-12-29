package store

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestPeerMailboxMigration_TablesAndConstraints(t *testing.T) {
	s := newTestStore(t)

	for _, table := range []string{"peer_messages", "peer_task_claims"} {
		var name string
		if err := s.DB.QueryRow(
			`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, table,
		).Scan(&name); err != nil {
			t.Fatalf("expected table %q after migration 0015: %v", table, err)
		}
	}

	var idx string
	if err := s.DB.QueryRow(
		`SELECT name FROM sqlite_master WHERE type='index' AND name='idx_peer_messages_session_seq'`,
	).Scan(&idx); err != nil {
		t.Fatalf("expected index idx_peer_messages_session_seq: %v", err)
	}

	// CHECK constraint on peer_task_claims.status must reject invalid statuses.
	if _, err := s.DB.Exec(
		`INSERT INTO peer_task_claims (session_id, task_id, owner, status, updated_at) VALUES ('s1', 't1', 'w1', 'bogus', ?)`,
		formatSortableUTC(time.Now().UTC()),
	); err == nil {
		t.Fatal("expected CHECK constraint error for invalid peer_task_claims.status")
	}
}

func TestPeerMessages_PostAndListFiltering(t *testing.T) {
	s := newTestStore(t)

	m1, err := s.PostPeerMessage(PeerMessage{
		SessionID: "sess-a",
		Sender:    "claude",
		Body:      "schema v1 broadcast",
	})
	if err != nil {
		t.Fatalf("PostPeerMessage m1: %v", err)
	}
	if m1.Seq <= 0 || m1.Recipient != "all" || m1.Kind != "note" || m1.CreatedAt.IsZero() {
		t.Fatalf("unexpected defaults on m1: %+v", m1)
	}

	m2, err := s.PostPeerMessage(PeerMessage{
		SessionID: "sess-a",
		Sender:    "claude",
		Recipient: "codex",
		Kind:      "contract",
		Body:      "direct contract for codex",
	})
	if err != nil {
		t.Fatalf("PostPeerMessage m2: %v", err)
	}
	if m2.Seq <= m1.Seq {
		t.Fatalf("seq not monotonic: m1=%d m2=%d", m1.Seq, m2.Seq)
	}

	m3, err := s.PostPeerMessage(PeerMessage{
		SessionID: "sess-a",
		Sender:    "codex",
		Recipient: "gemini",
		Kind:      "question",
		Body:      "direct question for gemini",
	})
	if err != nil {
		t.Fatalf("PostPeerMessage m3: %v", err)
	}

	// Different session must be isolated.
	if _, err := s.PostPeerMessage(PeerMessage{
		SessionID: "sess-b",
		Sender:    "claude",
		Body:      "other session message",
	}); err != nil {
		t.Fatalf("PostPeerMessage other session: %v", err)
	}

	// Empty recipient returns every message in sess-a.
	allMsgs, err := s.ListPeerMessages("sess-a", 0, "", 0)
	if err != nil {
		t.Fatalf("ListPeerMessages all: %v", err)
	}
	if len(allMsgs) != 3 {
		t.Fatalf("allMsgs len = %d, want 3", len(allMsgs))
	}

	// Recipient "codex" sees broadcasts ("all") + direct ("codex"), NOT "gemini".
	codexMsgs, err := s.ListPeerMessages("sess-a", 0, "codex", 0)
	if err != nil {
		t.Fatalf("ListPeerMessages codex: %v", err)
	}
	if len(codexMsgs) != 2 || codexMsgs[0].Seq != m1.Seq || codexMsgs[1].Seq != m2.Seq {
		t.Fatalf("codexMsgs = %+v, want [m1, m2]", codexMsgs)
	}

	// Recipient "all" returns broadcasts only.
	bcastMsgs, err := s.ListPeerMessages("sess-a", 0, "all", 0)
	if err != nil {
		t.Fatalf("ListPeerMessages broadcast: %v", err)
	}
	if len(bcastMsgs) != 1 || bcastMsgs[0].Seq != m1.Seq {
		t.Fatalf("bcastMsgs = %+v, want [m1]", bcastMsgs)
	}

	// sinceSeq cursor + limit.
	afterM1, err := s.ListPeerMessages("sess-a", m1.Seq, "", 1)
	if err != nil {
		t.Fatalf("ListPeerMessages cursor+limit: %v", err)
	}
	if len(afterM1) != 1 || afterM1[0].Seq != m2.Seq {
		t.Fatalf("afterM1 = %+v, want [m2]", afterM1)
	}

	afterM2, err := s.ListPeerMessages("sess-a", m2.Seq, "", 10)
	if err != nil {
		t.Fatalf("ListPeerMessages afterM2: %v", err)
	}
	if len(afterM2) != 1 || afterM2[0].Seq != m3.Seq {
		t.Fatalf("afterM2 = %+v, want [m3]", afterM2)
	}

	// Validation errors.
	if _, err := s.PostPeerMessage(PeerMessage{Sender: "a", Body: "x"}); err == nil {
		t.Error("expected error for missing session_id")
	}
	if _, err := s.PostPeerMessage(PeerMessage{SessionID: "s", Body: "x"}); err == nil {
		t.Error("expected error for missing sender")
	}
	if _, err := s.PostPeerMessage(PeerMessage{SessionID: "s", Sender: "a", Body: "   "}); err == nil {
		t.Error("expected error for blank body")
	}
}

func TestPeerTaskClaims_AtomicConcurrency(t *testing.T) {
	s := newTestStore(t)

	const workers = 16
	start := make(chan struct{})
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		winners   []string
		observed  []PeerTaskClaim
		claimErrs []error
	)

	for i := 0; i < workers; i++ {
		owner := fmt.Sprintf("worker-%02d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			claim, ok, err := s.ClaimPeerTask("sess-race", "shared-task", owner, "taking slice")
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				claimErrs = append(claimErrs, err)
				return
			}
			if ok {
				winners = append(winners, owner)
			} else {
				observed = append(observed, claim)
			}
		}()
	}

	close(start)
	wg.Wait()

	if len(claimErrs) > 0 {
		t.Fatalf("unexpected ClaimPeerTask errors: %v", claimErrs)
	}
	if len(winners) != 1 {
		t.Fatalf("winners = %v (count=%d), want exactly 1 winner", winners, len(winners))
	}
	winner := winners[0]
	if len(observed) != workers-1 {
		t.Fatalf("losers = %d, want %d", len(observed), workers-1)
	}
	for _, c := range observed {
		if c.Owner != winner || c.Status != "claimed" {
			t.Errorf("loser observed %+v, want owner=%q status=claimed", c, winner)
		}
	}
}

func TestPeerTaskClaims_LifecycleAndOwnership(t *testing.T) {
	s := newTestStore(t)

	// 1. Initial claim by claude succeeds.
	c1, ok, err := s.ClaimPeerTask("sess-1", "task-api", "claude", "designing types")
	if err != nil || !ok {
		t.Fatalf("initial ClaimPeerTask: ok=%v err=%v", ok, err)
	}
	if c1.Owner != "claude" || c1.Status != "claimed" || c1.Note != "designing types" {
		t.Fatalf("unexpected c1: %+v", c1)
	}

	// 2. Idempotent re-claim by same owner succeeds and updates note.
	c1b, ok, err := s.ClaimPeerTask("sess-1", "task-api", "claude", "refining types")
	if err != nil || !ok || c1b.Note != "refining types" {
		t.Fatalf("same-owner re-claim: claim=%+v ok=%v err=%v", c1b, ok, err)
	}

	// 3. Competing claim by codex fails cleanly and reports claude as owner.
	c2, ok, err := s.ClaimPeerTask("sess-1", "task-api", "codex", "trying to take")
	if err != nil {
		t.Fatalf("competing ClaimPeerTask error: %v", err)
	}
	if ok || c2.Owner != "claude" || c2.Status != "claimed" {
		t.Fatalf("competing claim = (%+v, %v), want owner=claude claimed=false", c2, ok)
	}

	// 4. Non-owner update fails with ErrPeerTaskNotOwner.
	if _, err := s.UpdatePeerTaskClaim("sess-1", "task-api", "codex", "done", "hijack"); !errors.Is(err, ErrPeerTaskNotOwner) {
		t.Fatalf("non-owner update err = %v, want ErrPeerTaskNotOwner", err)
	}

	// 5. Missing task update fails with ErrPeerTaskNotFound.
	if _, err := s.UpdatePeerTaskClaim("sess-1", "task-missing", "claude", "done", ""); !errors.Is(err, ErrPeerTaskNotFound) {
		t.Fatalf("missing task update err = %v, want ErrPeerTaskNotFound", err)
	}

	// 6. Owner releases task -> codex can now claim it.
	rel, err := s.UpdatePeerTaskClaim("sess-1", "task-api", "claude", "released", "handing off")
	if err != nil || rel.Status != "released" || rel.Note != "handing off" {
		t.Fatalf("release update = (%+v, %v)", rel, err)
	}

	c3, ok, err := s.ClaimPeerTask("sess-1", "task-api", "codex", "implementing handlers")
	if err != nil || !ok || c3.Owner != "codex" || c3.Status != "claimed" {
		t.Fatalf("post-release claim = (%+v, %v, %v)", c3, ok, err)
	}

	// 7. Codex marks task done -> neither claude nor codex can re-claim a done task.
	doneClaim, err := s.UpdatePeerTaskClaim("sess-1", "task-api", "codex", "done", "merged")
	if err != nil || doneClaim.Status != "done" {
		t.Fatalf("done update = (%+v, %v)", doneClaim, err)
	}
	if got, ok, err := s.ClaimPeerTask("sess-1", "task-api", "claude", "retry"); err != nil || ok || got.Status != "done" {
		t.Fatalf("claim on done task by other = (%+v, %v, %v)", got, ok, err)
	}
	if got, ok, err := s.ClaimPeerTask("sess-1", "task-api", "codex", "retry"); err != nil || ok || got.Status != "done" {
		t.Fatalf("claim on done task by owner = (%+v, %v, %v)", got, ok, err)
	}

	// 8. ListPeerTaskClaims returns sorted claims isolated by session.
	if _, ok, err := s.ClaimPeerTask("sess-1", "task-00", "gemini", "tests"); err != nil || !ok {
		t.Fatalf("claim task-00: ok=%v err=%v", ok, err)
	}
	if _, ok, err := s.ClaimPeerTask("sess-2", "task-other", "claude", "other"); err != nil || !ok {
		t.Fatalf("claim other session: ok=%v err=%v", ok, err)
	}
	claims, err := s.ListPeerTaskClaims("sess-1")
	if err != nil {
		t.Fatalf("ListPeerTaskClaims: %v", err)
	}
	if len(claims) != 2 || claims[0].TaskID != "task-00" || claims[1].TaskID != "task-api" {
		t.Fatalf("claims = %+v, want [task-00, task-api]", claims)
	}
}
