package memory

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/store"
)

func newRAGStore(t *testing.T) *Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "rag.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return New(st.DB)
}

// fakeEmbedder maps known phrases to fixed 4-dim vectors so KNN
// behavior is deterministic without any network.
type fakeEmbedder struct {
	name string
	vecs map[string][]float32
	def  []float32
}

func (f *fakeEmbedder) Name() string { return f.name }
func (f *fakeEmbedder) Embed(_ context.Context, inputs []string) ([][]float32, error) {
	out := make([][]float32, len(inputs))
	for i, in := range inputs {
		if v, ok := f.vecs[in]; ok {
			out[i] = v
		} else {
			out[i] = f.def
		}
	}
	return out, nil
}

func TestIndexAndSearch_FTSOnly(t *testing.T) {
	m := newRAGStore(t) // no embedder
	ctx := context.Background()

	docs := []string{
		"the gemini provider needs GEMINI_CLI_TRUST_WORKSPACE for headless runs",
		"reentrancy bugs come from external calls before state updates",
		"budget caps are enforced in supervisor run resume and reflector",
	}
	for _, d := range docs {
		if _, err := m.IndexDocument(ctx, Document{Kind: "fact", Body: d}); err != nil {
			t.Fatalf("IndexDocument: %v", err)
		}
	}

	res, err := m.SearchHybrid(ctx, "how do I fix a reentrancy vulnerability?", 2)
	if err != nil {
		t.Fatalf("SearchHybrid: %v", err)
	}
	if len(res) == 0 {
		t.Fatal("no results")
	}
	if !strings.Contains(res[0].Body, "reentrancy") {
		t.Errorf("top result = %q, want the reentrancy doc", res[0].Body)
	}
	if len(res[0].Matched) != 1 || res[0].Matched[0] != "fts" {
		t.Errorf("matched = %v, want [fts] (no embedder configured)", res[0].Matched)
	}
}

func TestSearchHybrid_VectorContributes(t *testing.T) {
	// Two docs that DON'T share keywords with the query; the fake
	// embedder makes one of them the nearest neighbor. With FTS finding
	// nothing, the vector list must carry the result.
	emb := &fakeEmbedder{
		name: "fake/4d",
		vecs: map[string][]float32{
			"alpha doc about cooking pasta":  {1, 0, 0, 0},
			"beta doc about tuning engines":  {0, 1, 0, 0},
			"semantic query about carbonara": {0.95, 0.05, 0, 0}, // near alpha
		},
		def: []float32{0, 0, 1, 0},
	}
	m := newRAGStore(t)
	m.Embedder = emb
	ctx := context.Background()

	for _, d := range []string{"alpha doc about cooking pasta", "beta doc about tuning engines"} {
		if _, err := m.IndexDocument(ctx, Document{Kind: "fact", Body: d}); err != nil {
			t.Fatalf("IndexDocument: %v", err)
		}
	}

	res, err := m.SearchHybrid(ctx, "semantic query about carbonara", 1)
	if err != nil {
		t.Fatalf("SearchHybrid: %v", err)
	}
	if len(res) != 1 {
		t.Fatalf("got %d results, want 1", len(res))
	}
	if !strings.Contains(res[0].Body, "pasta") {
		t.Errorf("top result = %q, want the pasta doc (nearest vector)", res[0].Body)
	}
	hasVec := false
	for _, mlabel := range res[0].Matched {
		if mlabel == "vec" {
			hasVec = true
		}
	}
	if !hasVec {
		t.Errorf("matched = %v, want vec to contribute", res[0].Matched)
	}
}

func TestEnsureVecTable_EmbedderSwitchErrors(t *testing.T) {
	m := newRAGStore(t)
	m.Embedder = &fakeEmbedder{name: "fake/a", def: []float32{1, 2, 3, 4}}
	ctx := context.Background()
	if _, err := m.IndexDocument(ctx, Document{Kind: "fact", Body: "first doc"}); err != nil {
		t.Fatalf("IndexDocument: %v", err)
	}
	// Same dim, different model name → must refuse to mix spaces.
	m.Embedder = &fakeEmbedder{name: "fake/b", def: []float32{4, 3, 2, 1}}
	_, err := m.IndexDocument(ctx, Document{Kind: "fact", Body: "second doc"})
	if err == nil || !strings.Contains(err.Error(), "reindex") {
		t.Fatalf("expected embedder-switch error mentioning reindex, got %v", err)
	}
}

func TestReindex_RebuildsFromFacts(t *testing.T) {
	m := newRAGStore(t)
	ctx := context.Background()

	// Facts written through the normal path are auto-indexed; Reindex
	// must produce the same searchable state from scratch.
	for _, body := range []string{"fact about quasars", "fact about black holes"} {
		if _, err := m.Write(Fact{Kind: "session_outcome", Body: body}); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	indexed, embedded, err := m.Reindex(ctx)
	if err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	if indexed != 2 || embedded != 0 {
		t.Errorf("Reindex = (%d, %d), want (2, 0) with no embedder", indexed, embedded)
	}
	res, err := m.SearchHybrid(ctx, "quasars", 5)
	if err != nil {
		t.Fatalf("SearchHybrid after reindex: %v", err)
	}
	if len(res) == 0 || !strings.Contains(res[0].Body, "quasars") {
		t.Errorf("post-reindex search failed: %+v", res)
	}
}

func TestWrite_AutoIndexesIntoRAG(t *testing.T) {
	m := newRAGStore(t)
	if _, err := m.Write(Fact{Kind: "lint_rule", Body: "never use tx.origin for auth checks"}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	res, err := m.SearchHybrid(context.Background(), "tx.origin authorization", 3)
	if err != nil {
		t.Fatalf("SearchHybrid: %v", err)
	}
	if len(res) == 0 {
		t.Fatal("fact written via Write was not searchable via RAG")
	}
}

func TestSearchHybrid_EmptyQueryAndNoDocs(t *testing.T) {
	m := newRAGStore(t)
	ctx := context.Background()
	if res, err := m.SearchHybrid(ctx, "", 5); err != nil || res != nil {
		t.Errorf("empty query: res=%v err=%v", res, err)
	}
	if res, err := m.SearchHybrid(ctx, "anything", 5); err != nil || len(res) != 0 {
		t.Errorf("empty index: res=%v err=%v", res, err)
	}
}

// FTS5 operator injection: a query containing AND/OR/quotes must not
// produce a syntax error — tokens are quoted before matching.
func TestSearchHybrid_FTSOperatorsNeutralized(t *testing.T) {
	m := newRAGStore(t)
	ctx := context.Background()
	if _, err := m.IndexDocument(ctx, Document{Kind: "fact", Body: "plain document"}); err != nil {
		t.Fatalf("IndexDocument: %v", err)
	}
	for _, q := range []string{`"unbalanced quote`, `a AND OR NOT b`, `col:value NEAR(x y)`} {
		if _, err := m.SearchHybrid(ctx, q, 3); err != nil {
			t.Errorf("query %q errored: %v", q, err)
		}
	}
}

func TestSearchHybrid_ExcludesSupersededAndForgottenByDefault(t *testing.T) {
	m := newRAGStore(t)
	ctx := context.Background()
	t0 := time.Unix(1_710_000_000, 0).UTC()

	idOld, err := m.Write(Fact{
		SourceMode: "dev",
		Kind:       "lint_rule",
		Body:       "legacy connection pool uses ten open handles",
		CreatedAt:  t0,
	})
	if err != nil {
		t.Fatalf("Write old: %v", err)
	}
	idNew, err := m.Supersede(idOld, Fact{
		SourceMode: "dev",
		Kind:       "lint_rule",
		Body:       "modern connection pool pins one open handle for sqlite",
		CreatedAt:  t0.Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("Supersede: %v", err)
	}
	idDrop, err := m.Write(Fact{
		SourceMode: "ops",
		Kind:       "note",
		Body:       "temporary connection pool workaround",
		CreatedAt:  t0,
	})
	if err != nil {
		t.Fatalf("Write drop: %v", err)
	}
	if err := m.Forget(idDrop); err != nil {
		t.Fatalf("Forget: %v", err)
	}

	active, err := m.SearchHybrid(ctx, "connection pool", 10)
	if err != nil {
		t.Fatalf("SearchHybrid active: %v", err)
	}
	if len(active) != 1 || !strings.Contains(active[0].Body, "modern connection pool") {
		t.Fatalf("active results = %+v, want only fact:%d", active, idNew)
	}

	withHistory, err := m.SearchHybridWithOptions(ctx, "connection pool", 10, SearchOptions{IncludeHistorical: true})
	if err != nil {
		t.Fatalf("SearchHybridWithOptions historical: %v", err)
	}
	if len(withHistory) != 3 {
		t.Fatalf("historical results = %d (%+v), want 3", len(withHistory), withHistory)
	}
	if !strings.Contains(withHistory[0].Body, "modern connection pool") || withHistory[0].Superseded {
		t.Errorf("active replacement should rank first and not be marked superseded: %+v", withHistory[0])
	}
	if !withHistory[1].Superseded || !withHistory[2].Superseded {
		t.Errorf("historical rows should carry Superseded=true: %+v", withHistory[1:])
	}

	// Reindex should rebuild only the 1 active fact into rag_documents.
	indexed, _, err := m.Reindex(ctx)
	if err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	if indexed != 1 {
		t.Errorf("Reindex indexed = %d, want 1 active fact", indexed)
	}
}

func TestSearchHybridWithOptions_AsOfSnapshot(t *testing.T) {
	m := newRAGStore(t)
	ctx := context.Background()
	t0 := time.Unix(1_710_000_000, 0).UTC()
	t1 := t0.Add(30 * time.Minute)
	t2 := t0.Add(time.Hour)

	idOld, err := m.Write(Fact{
		SourceMode: "dev",
		Kind:       "architecture",
		Body:       "legacy connection pool alpha uses ten open handles",
		CreatedAt:  t0,
	})
	if err != nil {
		t.Fatalf("Write old: %v", err)
	}
	if _, err := m.Supersede(idOld, Fact{
		SourceMode: "dev",
		Kind:       "architecture",
		Body:       "modern connection pool beta pins one open handle",
		CreatedAt:  t2,
	}); err != nil {
		t.Fatalf("Supersede: %v", err)
	}

	// Before t0: nothing valid.
	resBefore, err := m.SearchHybridWithOptions(ctx, "connection pool", 5, SearchOptions{AsOf: t0.Add(-time.Second)})
	if err != nil || len(resBefore) != 0 {
		t.Fatalf("AsOf before t0 = (%+v, %v), want empty", resBefore, err)
	}

	// At t1: only the superseded v1 fact was valid.
	resT1, err := m.SearchHybridWithOptions(ctx, "connection pool", 5, SearchOptions{AsOf: t1})
	if err != nil {
		t.Fatalf("AsOf t1: %v", err)
	}
	if len(resT1) != 1 || !strings.Contains(resT1[0].Body, "alpha") {
		t.Fatalf("AsOf t1 = %+v, want only v1 alpha fact", resT1)
	}

	// At t2: only the replacement v2 fact is valid.
	resT2, err := m.SearchHybridWithOptions(ctx, "connection pool", 5, SearchOptions{AsOf: t2})
	if err != nil {
		t.Fatalf("AsOf t2: %v", err)
	}
	if len(resT2) != 1 || !strings.Contains(resT2[0].Body, "beta") {
		t.Fatalf("AsOf t2 = %+v, want only v2 beta fact", resT2)
	}
}

func TestSearchHybrid_ConfidenceAndRecencyWeighting(t *testing.T) {
	m := newRAGStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	// Identical keyword match ("circuit breaker retry"), different confidence.
	_, _ = m.Write(Fact{
		Kind:       "note",
		Body:       "circuit breaker retry backoff alpha",
		CreatedAt:  now,
		Confidence: 0.4,
	})
	_, _ = m.Write(Fact{
		Kind:       "note",
		Body:       "circuit breaker retry backoff beta",
		CreatedAt:  now.Add(-2 * time.Hour),
		Confidence: 1.0,
	})

	res, err := m.SearchHybrid(ctx, "circuit breaker retry backoff", 5)
	if err != nil {
		t.Fatalf("SearchHybrid: %v", err)
	}
	if len(res) != 2 {
		t.Fatalf("expected 2 results, got %d", len(res))
	}
	if !strings.Contains(res[0].Body, "beta") {
		t.Errorf("higher-confidence fact should rank first, got %+v", res)
	}
}

func TestReindex_NoStaleTokensWhenRowIDReused(t *testing.T) {
	m := newRAGStore(t)
	ctx := context.Background()

	idOld, err := m.Write(Fact{
		SourceMode: "dev",
		Kind:       "note",
		Body:       "obsolete token zephyr999 held rowid one",
	})
	if err != nil {
		t.Fatalf("Write old: %v", err)
	}
	if _, err := m.Supersede(idOld, Fact{
		SourceMode: "dev",
		Kind:       "note",
		Body:       "replacement fact quartz777 only",
	}); err != nil {
		t.Fatalf("Supersede: %v", err)
	}
	// Simulate an out-of-sync FTS index entry left behind at rowid=1
	// (such as after DELETE FROM rag_fts or failed delete command).
	if _, err := m.DB.ExecContext(ctx,
		`INSERT INTO rag_fts(rowid, body) VALUES (1, ?)`,
		"obsolete token zephyr999 held rowid one",
	); err != nil {
		t.Fatalf("seed stale fts row: %v", err)
	}

	indexed, _, err := m.Reindex(ctx)
	if err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	if indexed != 1 {
		t.Fatalf("Reindex indexed = %d, want 1", indexed)
	}
	var gotID int64
	if err := m.DB.QueryRowContext(ctx, `SELECT id FROM rag_documents LIMIT 1`).Scan(&gotID); err != nil {
		t.Fatalf("read rebuilt rag_documents id: %v", err)
	}
	if gotID != 1 {
		t.Fatalf("expected rebuilt document to reuse rowid 1, got %d", gotID)
	}

	stale, err := m.SearchHybrid(ctx, "zephyr999", 5)
	if err != nil {
		t.Fatalf("SearchHybrid stale: %v", err)
	}
	if len(stale) != 0 {
		t.Errorf("stale token zephyr999 leaked into reused rowid=1: %+v", stale)
	}

	fresh, err := m.SearchHybrid(ctx, "quartz777", 5)
	if err != nil {
		t.Fatalf("SearchHybrid fresh: %v", err)
	}
	if len(fresh) != 1 || !strings.Contains(fresh[0].Body, "quartz777") {
		t.Errorf("expected replacement fact quartz777, got %+v", fresh)
	}
}

func TestRemoveFactFromRAG_ForgetAndSupersedeCleanFTSPostings(t *testing.T) {
	m := newRAGStore(t)
	ctx := context.Background()

	id1, err := m.Write(Fact{
		SourceMode: "dev",
		Kind:       "note",
		Body:       "ephemeral token cobalt888 before forget",
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := m.Forget(id1); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	// Next insert into empty rag_documents reuses rowid=1.
	if _, err := m.Write(Fact{
		SourceMode: "dev",
		Kind:       "note",
		Body:       "replacement token obsidian444 after forget",
	}); err != nil {
		t.Fatalf("Write replacement: %v", err)
	}

	stale, err := m.SearchHybrid(ctx, "cobalt888", 5)
	if err != nil {
		t.Fatalf("SearchHybrid stale: %v", err)
	}
	if len(stale) != 0 {
		t.Errorf("forgotten token cobalt888 leaked into FTS after rowid reuse: %+v", stale)
	}
	fresh, err := m.SearchHybrid(ctx, "obsidian444", 5)
	if err != nil {
		t.Fatalf("SearchHybrid fresh: %v", err)
	}
	if len(fresh) != 1 || !strings.Contains(fresh[0].Body, "obsidian444") {
		t.Errorf("expected replacement fact obsidian444, got %+v", fresh)
	}
}
