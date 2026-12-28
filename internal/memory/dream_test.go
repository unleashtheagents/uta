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

func TestDreamAndReindex_CleansFTS5StaleTerms(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "mem-fts.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	ctx := context.Background()
	mem := New(st.DB)

	// Two near-duplicate facts where the older one has a distinct token ("obsoleteword")
	// while still meeting >= 0.85 Jaccard overlap.
	id1, err := mem.Write(Fact{
		SourceMode: "dev",
		Kind:       "lint_rule",
		Body:       "always validate webhook hmac signatures before decoding incoming payload json requests safely obsoleteword",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.IndexDocument(ctx, Document{
		Kind: "fact", Ref: "fact:1", ModeName: "dev",
		Body: "always validate webhook hmac signatures before decoding incoming payload json requests safely obsoleteword",
	}); err != nil {
		t.Fatal(err)
	}
	_ = id1

	if _, err := mem.Write(Fact{
		SourceMode: "dev",
		Kind:       "lint_rule",
		Body:       "always validate webhook hmac signatures before decoding incoming payload json requests safely",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.IndexDocument(ctx, Document{
		Kind: "fact", Ref: "fact:2", ModeName: "dev",
		Body: "always validate webhook hmac signatures before decoding incoming payload json requests safely",
	}); err != nil {
		t.Fatal(err)
	}

	rep, err := mem.Dream(ctx, false)
	if err != nil {
		t.Fatalf("Dream: %v", err)
	}
	if rep.Deleted != 1 {
		t.Fatalf("Dream deleted = %d, want 1", rep.Deleted)
	}

	// Searching for the deleted doc's unique term must return 0 FTS hits.
	res, err := mem.SearchHybrid(ctx, "obsoleteword", 5)
	if err != nil {
		t.Fatalf("SearchHybrid after Dream: %v", err)
	}
	if len(res) != 0 {
		t.Fatalf("expected 0 stale FTS hits for obsoleteword after Dream, got %+v", res)
	}

	// Reindex after adding an unrelated doc must also not leak stale FTS terms.
	if _, err := mem.IndexDocument(ctx, Document{
		Kind: "retrospective", Ref: "retro:99", ModeName: "ops",
		Body: "ephemeralghosttoken should disappear after reindex",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mem.Reindex(ctx); err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	ghostHits, err := mem.SearchHybrid(ctx, "ephemeralghosttoken", 5)
	if err != nil {
		t.Fatalf("SearchHybrid after Reindex: %v", err)
	}
	if len(ghostHits) != 0 {
		t.Fatalf("expected 0 stale FTS hits for ephemeralghosttoken after Reindex, got %+v", ghostHits)
	}
}
