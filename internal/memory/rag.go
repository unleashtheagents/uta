// rag.go — hybrid retrieval over institutional memory.
//
// Two indexes over the same rag_documents rows:
//
//   - rag_fts: FTS5/BM25 keyword index. Always written, needs nothing.
//   - rag_vec: sqlite-vec vec0 KNN index. Written only when an Embedder
//     is configured; created lazily because its dimension comes from the
//     first embedding. rag_vec_meta pins (embedder, dim) so switching
//     models forces a rebuild instead of mixing vector spaces.
//
// Search fuses both lists with reciprocal rank fusion (RRF, k=60) and
// weights results by fact confidence and recency while filtering out
// superseded / forgotten facts unless historical or AsOf queries are requested.
package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Document is one indexed row.
type Document struct {
	ID        int64
	Kind      string // fact | final_answer | retrospective
	Ref       string // source identifier (fact id, session id, path)
	ModeName  string
	Body      string
	CreatedAt time.Time
}

// SearchResult pairs a document with its fused relevance score
// (higher = better) and which indexes contributed.
type SearchResult struct {
	Document
	Score      float64
	Matched    []string // "fts", "vec", "history"
	Confidence float64  `json:"confidence,omitempty"`
	Superseded bool     `json:"superseded,omitempty"`
}

// rrfK is the standard reciprocal-rank-fusion constant. 60 is the value
// from the original RRF paper and what most hybrid-search systems use.
const rrfK = 60

// perListLimit is how many candidates each index contributes before
// fusion. Wider than the caller's k so a document ranked low in one
// list can still win on the combined score.
const perListLimit = 50

// IndexDocument inserts a document into rag_documents + rag_fts, and —
// when an embedder is configured — embeds and stores its vector.
// Embedding failures are returned but the document IS already
// full-text indexed at that point; callers treat the error as a
// warning, not a rollback.
func (s *Store) IndexDocument(ctx context.Context, d Document) (int64, error) {
	if s == nil || s.DB == nil {
		return 0, errors.New("memory: store not initialised")
	}
	body := strings.TrimSpace(d.Body)
	if body == "" {
		return 0, errors.New("memory: document body is empty")
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now()
	}
	res, err := s.DB.ExecContext(ctx,
		`INSERT INTO rag_documents (kind, ref, mode_name, body, created_at) VALUES (?, ?, ?, ?, ?)`,
		d.Kind, d.Ref, d.ModeName, body, d.CreatedAt.UnixNano())
	if err != nil {
		return 0, fmt.Errorf("memory: insert rag document: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if _, err := s.DB.ExecContext(ctx,
		`INSERT INTO rag_fts(rowid, body) VALUES (?, ?)`, id, body); err != nil {
		return id, fmt.Errorf("memory: fts index: %w", err)
	}
	if s.Embedder == nil {
		return id, nil
	}
	if err := s.embedDocument(ctx, id, body); err != nil {
		return id, fmt.Errorf("memory: embed (doc %d still fts-indexed): %w", id, err)
	}
	return id, nil
}

// removeFactFromRAG deletes any active RAG index rows referencing fact:<id>.
// Because rag_fts is an external-content FTS5 table backed by rag_documents,
// the FTS5 'delete' command must run with the old body before deleting the
// rag_documents row.
func (s *Store) removeFactFromRAG(ctx context.Context, factID int64) error {
	if s == nil || s.DB == nil {
		return nil
	}
	ref := fmt.Sprintf("fact:%d", factID)
	rows, err := s.DB.QueryContext(ctx, `SELECT id, body FROM rag_documents WHERE ref = ?`, ref)
	if err != nil {
		return err
	}
	type docRow struct {
		id   int64
		body string
	}
	var docs []docRow
	for rows.Next() {
		var r docRow
		if err := rows.Scan(&r.id, &r.body); err != nil {
			rows.Close()
			return err
		}
		docs = append(docs, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(docs) == 0 {
		return nil
	}

	hasVec := s.vecTableReady(ctx)
	for _, d := range docs {
		_, _ = s.DB.ExecContext(ctx,
			`INSERT INTO rag_fts(rag_fts, rowid, body) VALUES('delete', ?, ?)`, d.id, d.body)
		if hasVec {
			_, _ = s.DB.ExecContext(ctx, `DELETE FROM rag_vec WHERE rowid = ?`, d.id)
		}
		if _, err := s.DB.ExecContext(ctx, `DELETE FROM rag_documents WHERE id = ?`, d.id); err != nil {
			return err
		}
	}
	return nil
}

// embedDocument computes the vector for one document and stores it in
// rag_vec, creating the table on first use.
func (s *Store) embedDocument(ctx context.Context, id int64, body string) error {
	vecs, err := s.Embedder.Embed(ctx, []string{body})
	if err != nil {
		return err
	}
	if len(vecs) != 1 || len(vecs[0]) == 0 {
		return errors.New("embedder returned no vector")
	}
	if err := s.ensureVecTable(ctx, len(vecs[0])); err != nil {
		return err
	}
	if _, err := s.DB.ExecContext(ctx,
		`INSERT INTO rag_vec(rowid, embedding) VALUES (?, ?)`, id, vecJSON(vecs[0])); err != nil {
		return fmt.Errorf("insert vector: %w", err)
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE rag_documents SET embedded = 1 WHERE id = ?`, id)
	return err
}

// ensureVecTable creates rag_vec with the given dimension on first use
// and pins (embedder, dim) in rag_vec_meta. A mismatch — different
// model or different dimension than what the existing vectors were
// built with — is an error telling the operator to reindex.
func (s *Store) ensureVecTable(ctx context.Context, dim int) error {
	var gotEmbedder string
	var gotDim int
	err := s.DB.QueryRowContext(ctx, `SELECT embedder, dim FROM rag_vec_meta WHERE id = 1`).
		Scan(&gotEmbedder, &gotDim)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := s.DB.ExecContext(ctx,
			fmt.Sprintf(`CREATE VIRTUAL TABLE IF NOT EXISTS rag_vec USING vec0(embedding float[%d])`, dim)); err != nil {
			return fmt.Errorf("create rag_vec: %w", err)
		}
		_, err = s.DB.ExecContext(ctx,
			`INSERT INTO rag_vec_meta (id, embedder, dim) VALUES (1, ?, ?)`, s.Embedder.Name(), dim)
		return err
	case err != nil:
		return fmt.Errorf("read rag_vec_meta: %w", err)
	}
	if gotEmbedder != s.Embedder.Name() || gotDim != dim {
		return fmt.Errorf("embedder changed (%s/%d -> %s/%d); run `uta recall --reindex` to rebuild vectors",
			gotEmbedder, gotDim, s.Embedder.Name(), dim)
	}
	return nil
}

// SearchHybrid runs BM25 + vector KNN over active memory and fuses with RRF.
// Degrades gracefully: no embedder (or embed failure) -> BM25-only; no FTS
// match -> vector-only. Returns at most k results, best first.
func (s *Store) SearchHybrid(ctx context.Context, query string, k int) ([]SearchResult, error) {
	return s.SearchHybridWithOptions(ctx, query, k, SearchOptions{})
}

// SearchHybridWithOptions runs hybrid BM25 + vector retrieval with optional
// historical fact inclusion, point-in-time AsOf snapshot, mode filtering, and
// confidence/recency weighting.
func (s *Store) SearchHybridWithOptions(ctx context.Context, query string, k int, opts SearchOptions) ([]SearchResult, error) {
	if s == nil || s.DB == nil {
		return nil, errors.New("memory: store not initialised")
	}
	query = strings.TrimSpace(query)
	if query == "" || k <= 0 {
		return nil, nil
	}

	ftsIDs, err := s.ftsCandidates(ctx, query)
	if err != nil {
		return nil, err
	}
	var vecIDs []int64
	if s.Embedder != nil && s.vecTableReady(ctx) {
		// Vector failures degrade to FTS-only — the embedder may be a
		// network service that's down; retrieval must not break.
		if ids, verr := s.vecCandidates(ctx, query); verr == nil {
			vecIDs = ids
		}
	}

	type fused struct {
		score   float64
		matched []string
	}
	scores := map[int64]*fused{}
	addList := func(ids []int64, label string) {
		for rank, id := range ids {
			f, ok := scores[id]
			if !ok {
				f = &fused{}
				scores[id] = f
			}
			f.score += 1.0 / float64(rrfK+rank+1)
			f.matched = append(f.matched, label)
		}
	}
	addList(ftsIDs, "fts")
	addList(vecIDs, "vec")

	candIDs := make([]int64, 0, len(scores))
	for id := range scores {
		candIDs = append(candIDs, id)
	}
	docs, err := s.documentsByID(ctx, candIDs)
	if err != nil {
		return nil, err
	}

	var factIDs []int64
	for _, d := range docs {
		if fid, ok := parseFactRef(d.Ref); ok {
			factIDs = append(factIDs, fid)
		}
	}
	factMeta, err := s.factMetaByIDs(ctx, factIDs)
	if err != nil {
		return nil, err
	}

	hasAsOf := !opts.AsOf.IsZero()
	evalNow := time.Now()
	if hasAsOf {
		evalNow = opts.AsOf
	}

	seenFacts := map[int64]bool{}
	var out []SearchResult
	for _, id := range candIDs {
		d, ok := docs[id]
		if !ok {
			continue
		}
		if opts.SourceMode != "" && d.ModeName != opts.SourceMode {
			continue
		}
		conf := 1.0
		superseded := false
		if fid, isFact := parseFactRef(d.Ref); isFact {
			meta, exists := factMeta[fid]
			if !exists {
				continue
			}
			if hasAsOf {
				if meta.validFrom.After(opts.AsOf) {
					continue
				}
				if meta.validUntil != nil && !meta.validUntil.After(opts.AsOf) {
					continue
				}
			} else if meta.inactive && !opts.IncludeHistorical {
				continue
			}
			superseded = meta.inactive
			if meta.confidence > 0 {
				conf = meta.confidence
			}
			seenFacts[fid] = true
		} else if hasAsOf && d.CreatedAt.After(opts.AsOf) {
			continue
		}
		if opts.MinConfidence > 0 && conf < opts.MinConfidence {
			continue
		}
		penalizeInactive := !hasAsOf && superseded
		score := applyConfidenceAndRecency(scores[id].score, conf, d.CreatedAt, evalNow, penalizeInactive)
		out = append(out, SearchResult{
			Document:   d,
			Score:      score,
			Matched:    scores[id].matched,
			Confidence: conf,
			Superseded: superseded,
		})
	}

	if opts.IncludeHistorical || hasAsOf {
		hist, herr := s.historicalFactHits(ctx, query, opts, seenFacts, evalNow)
		if herr != nil {
			return nil, herr
		}
		out = append(out, hist...)
	}

	if len(out) == 0 {
		return nil, nil
	}

	sort.SliceStable(out, func(i, j int) bool {
		if math.Abs(out[i].Score-out[j].Score) > 1e-12 {
			return out[i].Score > out[j].Score
		}
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > k {
		out = out[:k]
	}
	return out, nil
}

type factMetaRow struct {
	confidence float64
	inactive   bool
	validFrom  time.Time
	validUntil *time.Time
}

func parseFactRef(ref string) (int64, bool) {
	if !strings.HasPrefix(ref, "fact:") {
		return 0, false
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(ref, "fact:"), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func (s *Store) factMetaByIDs(ctx context.Context, ids []int64) (map[int64]factMetaRow, error) {
	out := map[int64]factMetaRow{}
	if len(ids) == 0 {
		return out, nil
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.DB.QueryContext(ctx,
		`SELECT id, confidence, created_at, valid_from, valid_until FROM institutional_facts WHERE id IN (`+placeholders+`)`,
		args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var conf float64
		var createdNs, validFromNs int64
		var vu sql.NullInt64
		if err := rows.Scan(&id, &conf, &createdNs, &validFromNs, &vu); err != nil {
			return nil, err
		}
		vf := time.Unix(0, createdNs)
		if validFromNs != 0 {
			vf = time.Unix(0, validFromNs)
		}
		var vuPtr *time.Time
		if vu.Valid {
			t := time.Unix(0, vu.Int64)
			vuPtr = &t
		}
		out[id] = factMetaRow{
			confidence: conf,
			inactive:   vu.Valid,
			validFrom:  vf,
			validUntil: vuPtr,
		}
	}
	return out, rows.Err()
}

// applyConfidenceAndRecency scales an RRF score by fact confidence and a
// gentle recency bonus (+1% max, < 62/61 RRF single-rank gap so BM25/vector
// rank order is preserved at equal confidence while RRF ties prefer fresher
// facts). Inactive historical facts receive a 0.5x discount so active
// replacements rank ahead of superseded history.
func applyConfidenceAndRecency(rrfScore, confidence float64, createdAt, now time.Time, inactive bool) float64 {
	if confidence <= 0 {
		confidence = 1.0
	}
	ageDays := 0.0
	if !createdAt.IsZero() && now.After(createdAt) {
		ageDays = now.Sub(createdAt).Hours() / 24.0
	}
	recencyFactor := 1.0 + 0.01/(1.0+ageDays)
	score := rrfScore * confidence * recencyFactor
	if inactive {
		score *= 0.5
	}
	return score
}

// historicalFactHits scans inactive facts (valid_until IS NOT NULL) whose
// active RAG entries were removed on Supersede or Forget, allowing
// SearchHybridWithOptions(..., SearchOptions{IncludeHistorical: true}) and
// point-in-time AsOf queries to surface full audit provenance.
func (s *Store) historicalFactHits(ctx context.Context, query string, opts SearchOptions, seen map[int64]bool, now time.Time) ([]SearchResult, error) {
	qTokens := tokenize(query)
	if len(qTokens) == 0 {
		return nil, nil
	}
	qSet := make(map[string]struct{}, len(qTokens))
	for _, t := range qTokens {
		qSet[t] = struct{}{}
	}

	clauses := []string{`valid_until IS NOT NULL`}
	var args []any
	if !opts.AsOf.IsZero() {
		asOfNs := opts.AsOf.UnixNano()
		clauses = append(clauses, `valid_from <= ? AND valid_until > ?`)
		args = append(args, asOfNs, asOfNs)
	}
	if opts.SourceMode != "" {
		clauses = append(clauses, `COALESCE(source_mode, '') = ?`)
		args = append(args, opts.SourceMode)
	}
	if opts.MinConfidence > 0 {
		clauses = append(clauses, `confidence >= ?`)
		args = append(args, opts.MinConfidence)
	}
	rows, err := s.DB.QueryContext(ctx,
		`SELECT id, COALESCE(source_mode, ''), kind, body, created_at, tags, confidence
		   FROM institutional_facts WHERE `+strings.Join(clauses, ` AND `),
		args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type hit struct {
		fact    Fact
		overlap int
	}
	var matches []hit
	for rows.Next() {
		var f Fact
		var createdNs int64
		var tagsStr string
		if err := rows.Scan(&f.ID, &f.SourceMode, &f.Kind, &f.Body, &createdNs, &tagsStr, &f.Confidence); err != nil {
			return nil, err
		}
		if seen[f.ID] {
			continue
		}
		f.CreatedAt = time.Unix(0, createdNs)
		docTokens := NormalizeTags([]string{f.Body, tagsStr})
		overlap := 0
		for _, tok := range docTokens {
			if _, ok := qSet[tok]; ok {
				overlap++
			}
		}
		if overlap == 0 {
			continue
		}
		matches = append(matches, hit{fact: f, overlap: overlap})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].overlap != matches[j].overlap {
			return matches[i].overlap > matches[j].overlap
		}
		return matches[i].fact.CreatedAt.After(matches[j].fact.CreatedAt)
	})

	penalizeInactive := opts.AsOf.IsZero()
	out := make([]SearchResult, 0, len(matches))
	for rank, m := range matches {
		conf := m.fact.Confidence
		if conf <= 0 {
			conf = 1.0
		}
		rrf := 1.0 / float64(rrfK+rank+1)
		score := applyConfidenceAndRecency(rrf, conf, m.fact.CreatedAt, now, penalizeInactive)
		out = append(out, SearchResult{
			Document: Document{
				ID:        -m.fact.ID,
				Kind:      m.fact.Kind,
				Ref:       fmt.Sprintf("fact:%d", m.fact.ID),
				ModeName:  m.fact.SourceMode,
				Body:      m.fact.Body,
				CreatedAt: m.fact.CreatedAt,
			},
			Score:      score,
			Matched:    []string{"history"},
			Confidence: conf,
			Superseded: true,
		})
	}
	return out, nil
}

// ftsCandidates returns rag document ids ranked by BM25 for the query.
// The query is wrapped per-token with OR so a natural-language goal
// matches without FTS5 syntax knowledge; FTS5 operators in user text
// (AND/OR/NEAR, quotes) are neutralized by tokenizing first.
func (s *Store) ftsCandidates(ctx context.Context, query string) ([]int64, error) {
	tokens := tokenize(query)
	if len(tokens) == 0 {
		return nil, nil
	}
	quoted := make([]string, len(tokens))
	for i, t := range tokens {
		quoted[i] = `"` + strings.ReplaceAll(t, `"`, ``) + `"`
	}
	match := strings.Join(quoted, " OR ")
	rows, err := s.DB.QueryContext(ctx,
		`SELECT rowid FROM rag_fts WHERE rag_fts MATCH ? ORDER BY bm25(rag_fts) LIMIT ?`,
		match, perListLimit)
	if err != nil {
		return nil, fmt.Errorf("memory: fts query: %w", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// vecCandidates embeds the query and returns rag document ids ranked by
// vector distance (nearest first).
func (s *Store) vecCandidates(ctx context.Context, query string) ([]int64, error) {
	vecs, err := s.Embedder.Embed(ctx, []string{query})
	if err != nil {
		return nil, err
	}
	if len(vecs) != 1 {
		return nil, errors.New("embedder returned no query vector")
	}
	rows, err := s.DB.QueryContext(ctx,
		`SELECT rowid FROM rag_vec WHERE embedding MATCH ? ORDER BY distance LIMIT ?`,
		vecJSON(vecs[0]), perListLimit)
	if err != nil {
		return nil, fmt.Errorf("memory: vec query: %w", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// vecTableReady reports whether rag_vec exists (created lazily on the
// first successful embed).
func (s *Store) vecTableReady(ctx context.Context) bool {
	var one int
	err := s.DB.QueryRowContext(ctx,
		`SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'rag_vec'`).Scan(&one)
	return err == nil
}

func (s *Store) documentsByID(ctx context.Context, ids []int64) (map[int64]Document, error) {
	out := map[int64]Document{}
	if len(ids) == 0 {
		return out, nil
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := s.DB.QueryContext(ctx,
		`SELECT id, kind, ref, mode_name, body, created_at FROM rag_documents WHERE id IN (`+placeholders+`)`,
		args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var d Document
		var ns int64
		if err := rows.Scan(&d.ID, &d.Kind, &d.Ref, &d.ModeName, &d.Body, &ns); err != nil {
			return nil, err
		}
		d.CreatedAt = time.Unix(0, ns)
		out[d.ID] = d
	}
	return out, rows.Err()
}

// Reindex rebuilds rag_documents (and vectors, when an embedder is
// configured) from active rows in the institutional_facts table. Returns
// (indexed, embedded) counts. Existing rag rows are dropped first —
// reindexing is idempotent and safe to run after switching embedders.
func (s *Store) Reindex(ctx context.Context) (indexed, embedded int, err error) {
	if s == nil || s.DB == nil {
		return 0, 0, errors.New("memory: store not initialised")
	}
	for _, stmt := range []string{
		`INSERT INTO rag_fts(rag_fts) VALUES('delete-all')`,
		`DELETE FROM rag_documents`,
		`DROP TABLE IF EXISTS rag_vec`,
		`DELETE FROM rag_vec_meta`,
	} {
		if _, err := s.DB.ExecContext(ctx, stmt); err != nil {
			return 0, 0, fmt.Errorf("memory: reindex reset (%s): %w", stmt, err)
		}
	}
	rows, err := s.DB.QueryContext(ctx,
		`SELECT id, COALESCE(source_mode, ''), COALESCE(source_session_id, ''), kind, body, created_at
		   FROM institutional_facts
		  WHERE valid_until IS NULL
		  ORDER BY id`)
	if err != nil {
		return 0, 0, fmt.Errorf("memory: read facts: %w", err)
	}
	defer rows.Close()
	type factRow struct {
		id      int64
		mode    string
		session string
		kind    string
		body    string
		ns      int64
	}
	var facts []factRow
	for rows.Next() {
		var f factRow
		if err := rows.Scan(&f.id, &f.mode, &f.session, &f.kind, &f.body, &f.ns); err != nil {
			return 0, 0, err
		}
		facts = append(facts, f)
	}
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	for _, f := range facts {
		id, ierr := s.IndexDocument(ctx, Document{
			Kind:      f.kind,
			Ref:       fmt.Sprintf("fact:%d", f.id),
			ModeName:  f.mode,
			Body:      f.body,
			CreatedAt: time.Unix(0, f.ns),
		})
		if ierr != nil && id == 0 {
			return indexed, embedded, ierr
		}
		indexed++
		if ierr == nil && s.Embedder != nil {
			embedded++
		}
	}
	return indexed, embedded, nil
}

// vecJSON serializes a vector in the JSON text form sqlite-vec accepts
// for both inserts and MATCH queries.
func vecJSON(v []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%g", f)
	}
	b.WriteByte(']')
	return b.String()
}
