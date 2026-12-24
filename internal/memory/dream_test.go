package memory

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/unleashtheagents/uta/internal/store"
)

func TestDream_DeduplicatesAndMergesTags(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "mem.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	mem := New(st.DB)
	_, err = mem.Write(Fact{
		SourceMode: "audit",
		Kind:       "lint_rule",
		Body:       "Always validate webhook HMAC signatures before JSON decoding.",
		Tags:       []string{"security", "webhook"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = mem.Write(Fact{
		SourceMode: "dev",
		Kind:       "lint_rule",
		Body:       "always validate webhook HMAC signatures before json decoding!",
		Tags:       []string{"hmac", "gateway"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = mem.Write(Fact{
		SourceMode: "ops",
		Kind:       "session_outcome",
		Body:       "Database connection pool cap is 32 connections per replica.",
		Tags:       []string{"postgres"},
	})
	if err != nil {
		t.Fatal(err)
	}

	dryRep, err := mem.Dream(context.Background(), true)
	if err != nil {
		t.Fatalf("Dream dry-run: %v", err)
	}
	if dryRep.Scanned != 3 || dryRep.Merged != 1 || dryRep.Remaining != 2 {
		t.Fatalf("dry-run report = %+v", dryRep)
	}

	rep, err := mem.Dream(context.Background(), false)
	if err != nil {
		t.Fatalf("Dream commit: %v", err)
	}
	if rep.Deleted != 1 || rep.Remaining != 2 {
		t.Fatalf("commit report = %+v", rep)
	}
	tot, _ := mem.Total()
	if tot != 2 {
		t.Fatalf("total facts after dream = %d, want 2", tot)
	}
	hits, err := mem.TopRelevant([]string{"security", "hmac"}, 5)
	if err != nil || len(hits) != 1 {
		t.Fatalf("expected merged fact to carry both security and hmac tags, hits=%+v err=%v", hits, err)
	}
}
