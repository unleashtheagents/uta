// Package memory is uta's institutional-memory layer — salient takeaways
// produced by one run that future runs (possibly in another mode) should
// consider when planning. Facts live in the same SQLite database the rest
// of uta uses; this package owns reads, bi-temporal supersession, hybrid
// retrieval, and sleep-time consolidation ("dreaming") over institutional_facts.
package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"
)

// ErrFactNotFound is returned when Get, Supersede, or Forget targets a
// non-existent fact ID.
var ErrFactNotFound = errors.New("memory: fact not found")

// Fact is one row in institutional_facts. ID is assigned by SQLite on
// insert; callers populate the rest. Tags is the source-of-truth slice;
// the store serializes it space-joined for persistence.
//
// Bi-temporal fields (migration 0011):
//   - ValidFrom:    when the fact became true (defaults to CreatedAt on Write)
//   - ValidUntil:   nil while active; non-nil once superseded or forgotten
//   - SupersededBy: ID of the replacement fact when superseded, else nil
//   - Confidence:   (0, 1] certainty weight (defaults to 1.0 when 0)
//   - GitCommit:    optional commit SHA active when the fact was recorded
type Fact struct {
	ID              int64      `json:"id"`
	SourceMode      string     `json:"source_mode,omitempty"`
	SourceSessionID string     `json:"source_session_id,omitempty"`
	Kind            string     `json:"kind"`
	Body            string     `json:"body"`
	CreatedAt       time.Time  `json:"created_at"`
	Tags            []string   `json:"tags,omitempty"`
	ValidFrom       time.Time  `json:"valid_from"`
	ValidUntil      *time.Time `json:"valid_until,omitempty"`
	SupersededBy    *int64     `json:"superseded_by,omitempty"`
	Confidence      float64    `json:"confidence"`
	GitCommit       string     `json:"git_commit,omitempty"`
}

// Active reports whether the fact is currently valid (not superseded or forgotten).
func (f Fact) Active() bool { return f.ValidUntil == nil }

// ValidAt reports whether the fact was valid at point-in-time timestamp t
// (valid_from <= t && (valid_until == nil || valid_until > t)).
func (f Fact) ValidAt(t time.Time) bool {
	if f.ValidFrom.After(t) {
		return false
	}
	if f.ValidUntil != nil && !f.ValidUntil.After(t) {
		return false
	}
	return true
}

// ListOptions controls fact enumeration and aggregate queries. The zero
// value restricts results to currently active facts (valid_until IS NULL).
// When AsOf is non-zero, only facts valid at that exact timestamp
// (valid_from <= AsOf AND (valid_until IS NULL OR valid_until > AsOf)) are
// returned.
type ListOptions struct {
	IncludeHistorical bool
	AsOf              time.Time
	SourceMode        string
	Kind              string
	Limit             int
	Since             time.Time
}

// SearchOptions controls retrieval filtering in TopRelevantWithOptions and
// SearchHybridWithOptions. The zero value returns active facts across all
// modes. When AsOf is non-zero, retrieval evaluates the bi-temporal snapshot
// valid at that timestamp.
type SearchOptions struct {
	IncludeHistorical bool
	AsOf              time.Time
	SourceMode        string
	MinConfidence     float64
}

// Store is a thin wrapper around the shared SQLite handle. It's
// intentionally tiny — callers (engine, CLI) own the *sql.DB and pass it
// in so the memory layer doesn't have to know how the database was
// opened.
type Store struct {
	DB *sql.DB
	// Embedder, when non-nil, enables the vector half of the RAG index
	// (see rag.go). Nil keeps retrieval FTS5/BM25-only — fully
	// functional, zero external dependencies. Set by CLI wiring from
	// NewEmbedderFromEnv.
	Embedder Embedder
}

// New wraps an open *sql.DB with no embedder (FTS-only RAG). The caller
// is responsible for keeping the database alive. Tests use this so no
// environment variable can make them call a real embedding API.
func New(db *sql.DB) *Store { return &Store{DB: db} }

// NewFromEnv wraps an open *sql.DB and resolves the embedder from the
// environment (UTA_EMBEDDER / GEMINI_API_KEY / OPENAI_API_KEY /
// NEBIUS_API_KEY / OLLAMA_HOST). This is the constructor CLI commands use.
func NewFromEnv(db *sql.DB) *Store { return &Store{DB: db, Embedder: NewEmbedderFromEnv()} }

func normalizeFactForWrite(f Fact) (Fact, []string, error) {
	f.Kind = strings.TrimSpace(f.Kind)
	if f.Kind == "" {
		return f, nil, fmt.Errorf("memory: kind is required")
	}
	f.Body = strings.TrimSpace(f.Body)
	if f.Body == "" {
		return f, nil, fmt.Errorf("memory: body is required")
	}
	if f.CreatedAt.IsZero() {
		f.CreatedAt = time.Now()
	}
	if f.ValidFrom.IsZero() {
		f.ValidFrom = f.CreatedAt
	}
	if f.Confidence == 0 {
		f.Confidence = 1.0
	}
	if math.IsNaN(f.Confidence) || math.IsInf(f.Confidence, 0) || f.Confidence < 0 || f.Confidence > 1.0 {
		return f, nil, fmt.Errorf("memory: confidence must be in (0, 1], got %v", f.Confidence)
	}
	f.GitCommit = strings.TrimSpace(f.GitCommit)
	tags := NormalizeTags(f.Tags)
	f.Tags = tags
	return f, tags, nil
}

// Write inserts a single fact. CreatedAt is set to time.Now() when zero,
// ValidFrom defaults to CreatedAt, and Confidence defaults to 1.0.
// Tags are normalized (lowercased, whitespace-trimmed, deduped) before
// persistence so retrieval can rely on a canonical form.
func (s *Store) Write(f Fact) (int64, error) {
	if s == nil || s.DB == nil {
		return 0, fmt.Errorf("memory: store not initialised")
	}
	norm, tags, err := normalizeFactForWrite(f)
	if err != nil {
		return 0, err
	}
	res, err := s.DB.Exec(
		`INSERT INTO institutional_facts
		   (source_mode, source_session_id, kind, body, created_at, tags, valid_from, valid_until, superseded_by, confidence, git_commit)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		norm.SourceMode,
		nullable(norm.SourceSessionID),
		norm.Kind,
		norm.Body,
		norm.CreatedAt.UnixNano(),
		strings.Join(tags, " "),
		norm.ValidFrom.UnixNano(),
		nullableTimeNs(norm.ValidUntil),
		nullableInt64(norm.SupersededBy),
		norm.Confidence,
		norm.GitCommit,
	)
	if err != nil {
		return 0, fmt.Errorf("memory: insert fact: %w", err)
	}
	id, _ := res.LastInsertId()

	if norm.ValidUntil == nil {
		// Mirror active facts into the RAG index so hybrid retrieval sees
		// them. Best-effort by design: a failed embed must not fail the
		// fact write — the fact row is the source of truth and Reindex
		// can rebuild the index at any time.
		ctx, cancel := context.WithTimeout(context.Background(), embedHTTPTimeout)
		defer cancel()
		_, _ = s.IndexDocument(ctx, Document{
			Kind:      norm.Kind,
			Ref:       fmt.Sprintf("fact:%d", id),
			ModeName:  norm.SourceMode,
			Body:      norm.Body,
			CreatedAt: norm.CreatedAt,
		})
	}
	return id, nil
}

// Get returns a single fact by ID (active or historical), or an error
// wrapping ErrFactNotFound when no row exists.
func (s *Store) Get(id int64) (Fact, error) {
	if s == nil || s.DB == nil {
		return Fact{}, fmt.Errorf("memory: store not initialised")
	}
	row := s.DB.QueryRow(
		`SELECT id, COALESCE(source_mode, ''), COALESCE(source_session_id, ''), kind, body,
		        created_at, tags, valid_from, valid_until, superseded_by, confidence, COALESCE(git_commit, '')
		   FROM institutional_facts WHERE id = ?`, id,
	)
	f, err := scanFact(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Fact{}, fmt.Errorf("%w: %d", ErrFactNotFound, id)
	}
	if err != nil {
		return Fact{}, fmt.Errorf("memory: get fact %d: %w", id, err)
	}
	return f, nil
}

// List enumerates institutional facts matching opts, ordered newest-first
// (created_at DESC, id DESC). By default only active facts (valid_until IS
// NULL) are returned; set opts.IncludeHistorical to include superseded and
// forgotten facts, or opts.AsOf for a point-in-time snapshot.
func (s *Store) List(opts ListOptions) ([]Fact, error) {
	if s == nil || s.DB == nil {
		return nil, nil
	}
	var clauses []string
	var args []any
	if !opts.AsOf.IsZero() {
		asOfNs := opts.AsOf.UnixNano()
		clauses = append(clauses, `valid_from <= ? AND (valid_until IS NULL OR valid_until > ?)`)
		args = append(args, asOfNs, asOfNs)
	} else if !opts.IncludeHistorical {
		clauses = append(clauses, `valid_until IS NULL`)
	}
	if opts.SourceMode != "" {
		clauses = append(clauses, `COALESCE(source_mode, '') = ?`)
		args = append(args, opts.SourceMode)
	}
	if strings.TrimSpace(opts.Kind) != "" {
		clauses = append(clauses, `kind = ?`)
		args = append(args, strings.TrimSpace(opts.Kind))
	}
	if !opts.Since.IsZero() {
		clauses = append(clauses, `created_at >= ?`)
		args = append(args, opts.Since.UnixNano())
	}

	q := `SELECT id, COALESCE(source_mode, ''), COALESCE(source_session_id, ''), kind, body,
	             created_at, tags, valid_from, valid_until, superseded_by, confidence, COALESCE(git_commit, '')
	        FROM institutional_facts`
	if len(clauses) > 0 {
		q += ` WHERE ` + strings.Join(clauses, ` AND `)
	}
	q += ` ORDER BY created_at DESC, id DESC`
	if opts.Limit > 0 {
		q += fmt.Sprintf(` LIMIT %d`, opts.Limit)
	}

	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("memory: list facts: %w", err)
	}
	defer rows.Close()

	var out []Fact
	for rows.Next() {
		f, err := scanFact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// Supersede atomically inserts replacement and marks oldID inactive
// (setting valid_until to replacement.ValidFrom and superseded_by to the new
// fact ID). When replacement omits Kind, SourceMode, or Tags (nil), they are
// inherited from oldID. Active RAG index entries are updated to drop oldID
// and index the replacement.
func (s *Store) Supersede(oldID int64, replacement Fact) (int64, error) {
	if s == nil || s.DB == nil {
		return 0, fmt.Errorf("memory: store not initialised")
	}
	if oldID <= 0 {
		return 0, fmt.Errorf("memory: invalid fact id %d", oldID)
	}
	if strings.TrimSpace(replacement.Body) == "" {
		return 0, fmt.Errorf("memory: replacement body is required")
	}

	tx, err := s.DB.Begin()
	if err != nil {
		return 0, fmt.Errorf("memory: begin supersede tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var oldMode, oldKind, oldTags string
	var oldValidUntil sql.NullInt64
	err = tx.QueryRow(
		`SELECT COALESCE(source_mode, ''), kind, tags, valid_until
		   FROM institutional_facts WHERE id = ?`, oldID,
	).Scan(&oldMode, &oldKind, &oldTags, &oldValidUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("%w: %d", ErrFactNotFound, oldID)
	}
	if err != nil {
		return 0, fmt.Errorf("memory: read old fact %d: %w", oldID, err)
	}
	if oldValidUntil.Valid {
		return 0, fmt.Errorf("memory: fact %d is already inactive", oldID)
	}

	if strings.TrimSpace(replacement.Kind) == "" {
		replacement.Kind = oldKind
	}
	if replacement.SourceMode == "" {
		replacement.SourceMode = oldMode
	}
	if replacement.Tags == nil {
		replacement.Tags = splitTagString(oldTags)
	}
	replacement.ValidUntil = nil
	replacement.SupersededBy = nil

	norm, tags, err := normalizeFactForWrite(replacement)
	if err != nil {
		return 0, err
	}

	res, err := tx.Exec(
		`INSERT INTO institutional_facts
		   (source_mode, source_session_id, kind, body, created_at, tags, valid_from, valid_until, superseded_by, confidence, git_commit)
		 VALUES (?, ?, ?, ?, ?, ?, ?, NULL, NULL, ?, ?)`,
		norm.SourceMode,
		nullable(norm.SourceSessionID),
		norm.Kind,
		norm.Body,
		norm.CreatedAt.UnixNano(),
		strings.Join(tags, " "),
		norm.ValidFrom.UnixNano(),
		norm.Confidence,
		norm.GitCommit,
	)
	if err != nil {
		return 0, fmt.Errorf("memory: insert replacement fact: %w", err)
	}
	newID, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}

	if _, err := tx.Exec(
		`UPDATE institutional_facts SET valid_until = ?, superseded_by = ? WHERE id = ?`,
		norm.ValidFrom.UnixNano(), newID, oldID,
	); err != nil {
		return 0, fmt.Errorf("memory: mark fact %d superseded: %w", oldID, err)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("memory: commit supersede: %w", err)
	}
	committed = true

	// Update active RAG index outside the SQLite transaction (Store.DB has
	// MaxOpenConns(1), so all post-commit index writes use s.DB cleanly).
	ctx, cancel := context.WithTimeout(context.Background(), embedHTTPTimeout)
	defer cancel()
	_ = s.removeFactFromRAG(ctx, oldID)
	_, _ = s.IndexDocument(ctx, Document{
		Kind:      norm.Kind,
		Ref:       fmt.Sprintf("fact:%d", newID),
		ModeName:  norm.SourceMode,
		Body:      norm.Body,
		CreatedAt: norm.CreatedAt,
	})
	return newID, nil
}

// Forget marks fact id inactive by stamping valid_until without hard-deleting
// the audit row, and removes its active RAG index entry. Calling Forget on an
// already-inactive fact is a no-op; calling it on a missing ID returns an
// error wrapping ErrFactNotFound.
func (s *Store) Forget(id int64) error {
	if s == nil || s.DB == nil {
		return fmt.Errorf("memory: store not initialised")
	}
	if id <= 0 {
		return fmt.Errorf("memory: invalid fact id %d", id)
	}
	nowNs := time.Now().UnixNano()
	res, err := s.DB.Exec(
		`UPDATE institutional_facts SET valid_until = COALESCE(valid_until, ?) WHERE id = ?`,
		nowNs, id,
	)
	if err != nil {
		return fmt.Errorf("memory: forget fact %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%w: %d", ErrFactNotFound, id)
	}

	ctx, cancel := context.WithTimeout(context.Background(), embedHTTPTimeout)
	defer cancel()
	_ = s.removeFactFromRAG(ctx, id)
	return nil
}

// CountsByMode returns the number of active facts grouped by source_mode. The
// empty-string key collects facts written without a profile attached.
// Used by `uta memory stats`.
func (s *Store) CountsByMode() (map[string]int, error) {
	return s.CountsByModeWithOptions(ListOptions{})
}

// CountsByModeWithOptions returns fact counts grouped by source_mode, honoring
// opts.AsOf and opts.IncludeHistorical.
func (s *Store) CountsByModeWithOptions(opts ListOptions) (map[string]int, error) {
	if s == nil || s.DB == nil {
		return map[string]int{}, nil
	}
	q := `SELECT COALESCE(source_mode, ''), COUNT(*) FROM institutional_facts`
	var args []any
	if !opts.AsOf.IsZero() {
		asOfNs := opts.AsOf.UnixNano()
		q += ` WHERE valid_from <= ? AND (valid_until IS NULL OR valid_until > ?)`
		args = append(args, asOfNs, asOfNs)
	} else if !opts.IncludeHistorical {
		q += ` WHERE valid_until IS NULL`
	}
	q += ` GROUP BY source_mode`
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("memory: counts by mode: %w", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var mode string
		var n int
		if err := rows.Scan(&mode, &n); err != nil {
			return nil, err
		}
		out[mode] = n
	}
	return out, rows.Err()
}

// Total returns the active fact count. Convenience for stats / dashboard.
func (s *Store) Total() (int, error) {
	return s.TotalWithOptions(ListOptions{})
}

// TotalWithOptions returns the fact count, honoring opts.AsOf and
// opts.IncludeHistorical.
func (s *Store) TotalWithOptions(opts ListOptions) (int, error) {
	if s == nil || s.DB == nil {
		return 0, nil
	}
	q := `SELECT COUNT(*) FROM institutional_facts`
	var args []any
	if !opts.AsOf.IsZero() {
		asOfNs := opts.AsOf.UnixNano()
		q += ` WHERE valid_from <= ? AND (valid_until IS NULL OR valid_until > ?)`
		args = append(args, asOfNs, asOfNs)
	} else if !opts.IncludeHistorical {
		q += ` WHERE valid_until IS NULL`
	}
	var n int
	if err := s.DB.QueryRow(q, args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// TopRelevant returns up to limit active facts whose tags overlap with the
// supplied query tokens, ranked by confidence-weighted tag overlap (ties
// broken by recency, then id descending). Returns nil when the query produces
// no tokens or when the table is empty — callers should treat that as "no
// relevant memory" and skip injection.
func (s *Store) TopRelevant(queryTags []string, limit int) ([]Fact, error) {
	return s.TopRelevantWithOptions(queryTags, limit, SearchOptions{})
}

// TopRelevantWithOptions runs tag-overlap retrieval with optional historical
// inclusion, point-in-time AsOf snapshot, mode filtering, and minimum
// confidence threshold.
func (s *Store) TopRelevantWithOptions(queryTags []string, limit int, opts SearchOptions) ([]Fact, error) {
	if s == nil || s.DB == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 5
	}
	tokens := NormalizeTags(queryTags)
	if len(tokens) == 0 {
		return nil, nil
	}
	tokenSet := make(map[string]struct{}, len(tokens))
	for _, t := range tokens {
		tokenSet[t] = struct{}{}
	}

	var clauses []string
	var args []any
	if !opts.AsOf.IsZero() {
		asOfNs := opts.AsOf.UnixNano()
		clauses = append(clauses, `valid_from <= ? AND (valid_until IS NULL OR valid_until > ?)`)
		args = append(args, asOfNs, asOfNs)
	} else if !opts.IncludeHistorical {
		clauses = append(clauses, `valid_until IS NULL`)
	}
	if opts.SourceMode != "" {
		clauses = append(clauses, `COALESCE(source_mode, '') = ?`)
		args = append(args, opts.SourceMode)
	}
	if opts.MinConfidence > 0 {
		clauses = append(clauses, `confidence >= ?`)
		args = append(args, opts.MinConfidence)
	}

	q := `SELECT id, COALESCE(source_mode, ''), COALESCE(source_session_id, ''), kind, body,
	             created_at, tags, valid_from, valid_until, superseded_by, confidence, COALESCE(git_commit, '')
	        FROM institutional_facts`
	if len(clauses) > 0 {
		q += ` WHERE ` + strings.Join(clauses, ` AND `)
	}

	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("memory: scan facts: %w", err)
	}
	defer rows.Close()

	type scored struct {
		fact  Fact
		score float64
	}
	var hits []scored
	for rows.Next() {
		f, err := scanFact(rows)
		if err != nil {
			return nil, err
		}
		overlap := 0
		for _, tag := range f.Tags {
			if _, ok := tokenSet[tag]; ok {
				overlap++
			}
		}
		if overlap == 0 {
			continue
		}
		conf := f.Confidence
		if conf <= 0 {
			conf = 1.0
		}
		weight := float64(overlap) * conf
		if opts.AsOf.IsZero() && f.ValidUntil != nil {
			weight *= 0.5
		}
		hits = append(hits, scored{fact: f, score: weight})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if math.Abs(hits[i].score-hits[j].score) > 1e-9 {
			return hits[i].score > hits[j].score
		}
		if !hits[i].fact.CreatedAt.Equal(hits[j].fact.CreatedAt) {
			return hits[i].fact.CreatedAt.After(hits[j].fact.CreatedAt)
		}
		return hits[i].fact.ID > hits[j].fact.ID
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	out := make([]Fact, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.fact)
	}
	return out, nil
}

type factScanner interface {
	Scan(dest ...any) error
}

func scanFact(sc factScanner) (Fact, error) {
	var f Fact
	var createdNs, validFromNs int64
	var validUntilNs, supersededBy sql.NullInt64
	var tagsStr string
	err := sc.Scan(
		&f.ID,
		&f.SourceMode,
		&f.SourceSessionID,
		&f.Kind,
		&f.Body,
		&createdNs,
		&tagsStr,
		&validFromNs,
		&validUntilNs,
		&supersededBy,
		&f.Confidence,
		&f.GitCommit,
	)
	if err != nil {
		return Fact{}, err
	}
	f.CreatedAt = time.Unix(0, createdNs)
	if validFromNs != 0 {
		f.ValidFrom = time.Unix(0, validFromNs)
	} else {
		f.ValidFrom = f.CreatedAt
	}
	if validUntilNs.Valid {
		vu := time.Unix(0, validUntilNs.Int64)
		f.ValidUntil = &vu
	}
	if supersededBy.Valid {
		sb := supersededBy.Int64
		f.SupersededBy = &sb
	}
	f.Tags = splitTagString(tagsStr)
	return f, nil
}

// NormalizeTags lowercases, trims, splits compound entries on whitespace
// or punctuation, drops short/empty tokens, and dedupes. The output is
// the canonical tag form used both for write-side persistence and for
// read-side scoring — keeping the two in sync is what makes tag overlap
// a stable retrieval signal.
func NormalizeTags(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	var out []string
	for _, raw := range in {
		for _, tok := range tokenize(raw) {
			if _, dup := seen[tok]; dup {
				continue
			}
			seen[tok] = struct{}{}
			out = append(out, tok)
		}
	}
	sort.Strings(out)
	return out
}

// TokenizeGoal extracts memory-search tokens from a planner goal. Same
// rules as NormalizeTags plus a small stop-word filter — common English
// glue words ("the", "a", "for", ...) make for noisy overlap signals.
func TokenizeGoal(goal string) []string {
	tokens := NormalizeTags([]string{goal})
	out := tokens[:0]
	for _, t := range tokens {
		if _, drop := stopWords[t]; drop {
			continue
		}
		out = append(out, t)
	}
	return out
}

// tokenize splits a free-form string into lowercase tokens at any
// non-alphanumeric boundary. Tokens shorter than two characters are
// dropped — single-letter overlap is mostly noise.
func tokenize(raw string) []string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return nil
	}
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r))
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if len(f) < 2 {
			continue
		}
		out = append(out, f)
	}
	return out
}

func splitTagString(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return strings.Fields(s)
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullableTimeNs(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return t.UnixNano()
}

func nullableInt64(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

// stopWords is a small English glue-word filter for goal tokenization.
// Conservative — we'd rather miss filtering a borderline word than drop
// a real signal (a project named "the-bar" should still be searchable).
var stopWords = map[string]struct{}{
	"the": {}, "and": {}, "for": {}, "with": {}, "from": {}, "that": {}, "this": {},
	"into": {}, "onto": {}, "are": {}, "was": {}, "were": {}, "but": {}, "not": {},
	"any": {}, "all": {}, "use": {}, "make": {}, "your": {}, "you": {}, "have": {},
	"add": {}, "new": {}, "old": {}, "get": {}, "set": {}, "run": {}, "now": {},
}
