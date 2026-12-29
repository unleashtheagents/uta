package whiteboard

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/store"
)

func mailboxBackends(t *testing.T) []struct {
	name string
	new  func(t *testing.T) *Mailbox
} {
	return []struct {
		name string
		new  func(t *testing.T) *Mailbox
	}{
		{
			name: "sqlite",
			new: func(t *testing.T) *Mailbox {
				return NewMailbox(newTestStore(t))
			},
		},
		{
			name: "in-memory",
			new: func(t *testing.T) *Mailbox {
				return NewMailbox(nil)
			},
		},
	}
}

func TestMailbox_PostRedactsSecretsAndReadsFiltered(t *testing.T) {
	for _, b := range mailboxBackends(t) {
		t.Run(b.name, func(t *testing.T) {
			mb := b.new(t)
			ctx := context.Background()

			secretAnthropic := "sk-ant-api03-1234567890abcdef1234567890abcdef"
			secretBearer := "Bearer abcdefghijklmnopqrstuvwxyz1234567890"
			msg, err := mb.Post(ctx, "sess-1", "claude", "", "contract",
				"Use schema v2; never expose "+secretAnthropic+" or Authorization: "+secretBearer)
			if err != nil {
				t.Fatalf("Post: %v", err)
			}
			if msg.Seq <= 0 || msg.Recipient != "all" || msg.Kind != "contract" {
				t.Fatalf("unexpected msg: %+v", msg)
			}
			if strings.Contains(msg.Body, secretAnthropic) || strings.Contains(msg.Body, "abcdefghijklmnopqrstuvwxyz1234567890") {
				t.Fatalf("secret leaked in Post return: %q", msg.Body)
			}
			if !strings.Contains(msg.Body, "[REDACTED:anthropic-key]") || !strings.Contains(msg.Body, "[REDACTED:auth-header]") {
				t.Fatalf("expected redaction markers in body, got %q", msg.Body)
			}

			// Directed messages to codex and gemini.
			mCodex, err := mb.Post(ctx, "sess-1", "claude", "codex", "note", "for codex")
			if err != nil {
				t.Fatalf("Post codex: %v", err)
			}
			if _, err := mb.Post(ctx, "sess-1", "claude", "gemini", "note", "for gemini"); err != nil {
				t.Fatalf("Post gemini: %v", err)
			}

			gotCodex, err := mb.Read(ctx, "sess-1", 0, "codex", 0)
			if err != nil {
				t.Fatalf("Read codex: %v", err)
			}
			if len(gotCodex) != 2 || gotCodex[0].Seq != msg.Seq || gotCodex[1].Seq != mCodex.Seq {
				t.Fatalf("gotCodex = %+v, want [broadcast, codex]", gotCodex)
			}
			if strings.Contains(gotCodex[0].Body, secretAnthropic) {
				t.Fatalf("secret leaked in stored Read body: %q", gotCodex[0].Body)
			}

			gotLimited, err := mb.Read(ctx, "sess-1", 0, "", 2)
			if err != nil {
				t.Fatalf("Read limited: %v", err)
			}
			if len(gotLimited) != 2 {
				t.Fatalf("gotLimited len = %d, want 2", len(gotLimited))
			}
		})
	}
}

func TestMailbox_WaitInstantWakeupAndFiltering(t *testing.T) {
	for _, b := range mailboxBackends(t) {
		t.Run(b.name, func(t *testing.T) {
			mb := b.new(t)
			ctx := context.Background()

			type waitRes struct {
				msgs    []PeerMessage
				err     error
				elapsed time.Duration
			}
			resCh := make(chan waitRes, 1)
			go func() {
				t0 := time.Now()
				msgs, err := mb.Wait(ctx, "sess-wait", 0, "codex", 5*time.Second)
				resCh <- waitRes{msgs: msgs, err: err, elapsed: time.Since(t0)}
			}()

			// Wait briefly for waiter registration, then send a non-matching message
			// addressed only to gemini; codex must NOT wake on it.
			time.Sleep(25 * time.Millisecond)
			if _, err := mb.Post(ctx, "sess-wait", "claude", "gemini", "note", "private to gemini"); err != nil {
				t.Fatalf("Post gemini: %v", err)
			}
			select {
			case r := <-resCh:
				t.Fatalf("codex woke prematurely on gemini-only message: %+v", r)
			case <-time.After(40 * time.Millisecond):
			}

			// Now send a broadcast contract; codex should wake immediately.
			postTime := time.Now()
			posted, err := mb.Post(ctx, "sess-wait", "claude", "all", "contract", "type User struct { ID string }")
			if err != nil {
				t.Fatalf("Post broadcast: %v", err)
			}

			select {
			case r := <-resCh:
				if r.err != nil {
					t.Fatalf("Wait error: %v", r.err)
				}
				if len(r.msgs) != 1 || r.msgs[0].Seq != posted.Seq || r.msgs[0].Body != posted.Body {
					t.Fatalf("Wait msgs = %+v, want [%+v]", r.msgs, posted)
				}
				if sincePost := time.Since(postTime); sincePost > 500*time.Millisecond {
					t.Fatalf("wakeup latency too slow (%v) — expected instant pub/sub wakeup", sincePost)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Wait did not wake after matching Post")
			}

			// Verify Wait returns immediately when unread messages already exist.
			t0 := time.Now()
			immediate, err := mb.Wait(ctx, "sess-wait", 0, "codex", 5*time.Second)
			if err != nil {
				t.Fatalf("immediate Wait: %v", err)
			}
			if len(immediate) != 1 || immediate[0].Seq != posted.Seq {
				t.Fatalf("immediate Wait msgs = %+v", immediate)
			}
			if time.Since(t0) > 250*time.Millisecond {
				t.Fatalf("immediate Wait blocked unnecessarily: %v", time.Since(t0))
			}

			// Verify bounded timeout returns empty slice without error.
			t1 := time.Now()
			empty, err := mb.Wait(ctx, "sess-wait", posted.Seq, "codex", 60*time.Millisecond)
			if err != nil {
				t.Fatalf("timeout Wait err: %v", err)
			}
			if len(empty) != 0 {
				t.Fatalf("expected empty slice on timeout, got %+v", empty)
			}
			if dt := time.Since(t1); dt < 45*time.Millisecond || dt > time.Second {
				t.Fatalf("unexpected timeout Wait duration: %v", dt)
			}

			// Verify context cancellation unblocks Wait immediately.
			cancelCtx, cancel := context.WithCancel(context.Background())
			go func() {
				time.Sleep(30 * time.Millisecond)
				cancel()
			}()
			if _, err := mb.Wait(cancelCtx, "sess-wait", posted.Seq, "codex", 5*time.Second); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled Wait err = %v, want context.Canceled", err)
			}
		})
	}
}

func TestMailbox_WaitNoLostWakeupsUnderConcurrency(t *testing.T) {
	for _, b := range mailboxBackends(t) {
		t.Run(b.name, func(t *testing.T) {
			mb := b.new(t)
			ctx := context.Background()

			const rounds = 20
			var cursor int64
			for i := 0; i < rounds; i++ {
				wantBody := fmt.Sprintf("msg-%d", i)
				errCh := make(chan error, 1)
				msgCh := make(chan []PeerMessage, 1)
				go func(since int64) {
					msgs, err := mb.Wait(ctx, "sess-stress", since, "codex", 2*time.Second)
					if err != nil {
						errCh <- err
						return
					}
					msgCh <- msgs
				}(cursor)

				posted, err := mb.Post(ctx, "sess-stress", "claude", "codex", "note", wantBody)
				if err != nil {
					t.Fatalf("round %d Post: %v", i, err)
				}

				select {
				case err := <-errCh:
					t.Fatalf("round %d Wait err: %v", i, err)
				case msgs := <-msgCh:
					if len(msgs) == 0 || msgs[len(msgs)-1].Seq != posted.Seq {
						t.Fatalf("round %d missed wakeup: got %+v want seq %d", i, msgs, posted.Seq)
					}
					cursor = posted.Seq
				case <-time.After(2 * time.Second):
					t.Fatalf("round %d Wait timed out (lost wakeup)", i)
				}
			}
		})
	}
}

func TestMailbox_ClaimReleaseAndConcurrency(t *testing.T) {
	for _, b := range mailboxBackends(t) {
		t.Run(b.name, func(t *testing.T) {
			mb := b.new(t)
			ctx := context.Background()

			const workers = 16
			start := make(chan struct{})
			var (
				wg      sync.WaitGroup
				mu      sync.Mutex
				winners []string
				losers  []TaskClaim
				errs    []error
			)
			for i := 0; i < workers; i++ {
				owner := fmt.Sprintf("w-%02d", i)
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					c, ok, err := mb.Claim(ctx, "sess-claims", "task-1", owner, "note with ghp_123456789012345678901234567890123456")
					mu.Lock()
					defer mu.Unlock()
					if err != nil {
						errs = append(errs, err)
						return
					}
					if ok {
						winners = append(winners, owner)
					} else {
						losers = append(losers, c)
					}
				}()
			}
			close(start)
			wg.Wait()

			if len(errs) > 0 {
				t.Fatalf("Claim errors: %v", errs)
			}
			if len(winners) != 1 {
				t.Fatalf("winners = %v, want 1", winners)
			}
			winner := winners[0]
			for _, l := range losers {
				if l.Owner != winner || l.Status != "claimed" {
					t.Errorf("loser saw %+v, want owner=%q", l, winner)
				}
				if strings.Contains(l.Note, "ghp_") {
					t.Errorf("secret leaked in claim note: %q", l.Note)
				}
			}

			// Non-owner Release must fail.
			other := "other-worker"
			if err := mb.Release(ctx, "sess-claims", "task-1", other, "done", ""); !errors.Is(err, store.ErrPeerTaskNotOwner) {
				t.Fatalf("non-owner Release err = %v, want ErrPeerTaskNotOwner", err)
			}

			// Owner releases -> other worker claims -> marks done.
			if err := mb.Release(ctx, "sess-claims", "task-1", winner, "released", "yielding"); err != nil {
				t.Fatalf("Release: %v", err)
			}
			reclaimed, ok, err := mb.Claim(ctx, "sess-claims", "task-1", other, "taking over")
			if err != nil || !ok || reclaimed.Owner != other {
				t.Fatalf("reclaim = (%+v, %v, %v)", reclaimed, ok, err)
			}
			if err := mb.Release(ctx, "sess-claims", "task-1", other, "done", "finished"); err != nil {
				t.Fatalf("Release done: %v", err)
			}

			claims, err := mb.Claims(ctx, "sess-claims")
			if err != nil {
				t.Fatalf("Claims: %v", err)
			}
			if len(claims) != 1 || claims[0].Owner != other || claims[0].Status != "done" || claims[0].Note != "finished" {
				t.Fatalf("Claims = %+v", claims)
			}
		})
	}
}
