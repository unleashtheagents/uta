package memory

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// DreamReport summarizes a background memory consolidation ("dreaming") pass.
type DreamReport struct {
	Scanned   int  `json:"scanned"`
	Merged    int  `json:"merged"`
	Deleted   int  `json:"deleted"`
	Remaining int  `json:"remaining"`
	DryRun    bool `json:"dry_run"`
}

// Dream consolidates redundant or near-duplicate institutional facts in SQLite:
// within each fact Kind, newest entries absorb duplicate/high-overlap (>= 0.85
// token Jaccard similarity) older facts' tags, and the redundant older rows
// plus their RAG index mirrors are pruned.
func (s *Store) Dream(ctx context.Context, dryRun bool) (DreamReport, error) {
	if s == nil || s.DB == nil {
		return DreamReport{DryRun: dryRun}, nil
	}
	rows, err := s.DB.QueryContext(ctx,
		`SELECT id, COALESCE(source_mode, ''), COALESCE(source_session_id, ''), kind, body, created_at, COALESCE(tags, '')
		   FROM institutional_facts
		  ORDER BY created_at DESC, id DESC`,
	)
	if err != nil {
		return DreamReport{}, fmt.Errorf("memory dream: query facts: %w", err)
	}
	var facts []Fact
	for rows.Next() {
		var f Fact
		var createdNs int64
		var tagsStr string
		if err := rows.Scan(&f.ID, &f.SourceMode, &f.SourceSessionID, &f.Kind, &f.Body, &createdNs, &tagsStr); err != nil {
			rows.Close()
			return DreamReport{}, err
		}
		f.CreatedAt = time.Unix(0, createdNs)
		if strings.TrimSpace(tagsStr) != "" {
			f.Tags = strings.Fields(tagsStr)
		}
		facts = append(facts, f)
	}
	if err := rows.Close(); err != nil {
		return DreamReport{}, err
	}

	type keeper struct {
		fact      Fact
		normBody  string
		wordSet   map[string]struct{}
		dirtyTags bool
	}
	var keepers []keeper
	var dropIDs []int64

	for _, f := range facts {
		norm := normalizeFactBody(f.Body)
		ws := bodyTokenSet(norm)
		merged := false
		for i := range keepers {
			if keepers[i].fact.Kind != f.Kind {
				continue
			}
			if keepers[i].normBody == norm || jaccardSimilarity(keepers[i].wordSet, ws) >= 0.85 {
				combined := NormalizeTags(append(append([]string{}, keepers[i].fact.Tags...), f.Tags...))
				if len(combined) > len(keepers[i].fact.Tags) {
					keepers[i].fact.Tags = combined
					keepers[i].dirtyTags = true
				}
				dropIDs = append(dropIDs, f.ID)
				merged = true
				break
			}
		}
		if !merged {
			keepers = append(keepers, keeper{
				fact:     f,
				normBody: norm,
				wordSet:  ws,
			})
		}
	}

	rep := DreamReport{
		Scanned:   len(facts),
		Merged:    len(dropIDs),
		Deleted:   len(dropIDs),
		Remaining: len(keepers),
		DryRun:    dryRun,
	}
	if dryRun || len(dropIDs) == 0 {
		return rep, nil
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return rep, err
	}
	defer func() { _ = tx.Rollback() }()

	for _, k := range keepers {
		if !k.dirtyTags {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE institutional_facts SET tags = ? WHERE id = ?`,
			strings.Join(k.fact.Tags, " "), k.fact.ID,
		); err != nil {
			return rep, err
		}
	}
	for _, id := range dropIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM institutional_facts WHERE id = ?`, id); err != nil {
			return rep, err
		}
		ref := fmt.Sprintf("fact:%d", id)
		// Clean external-content FTS5 and vec0 entries before deleting the
		// backing rag_documents rows so stale terms/vectors don't linger.
		type ragRow struct {
			id   int64
			body string
		}
		var doomed []ragRow
		if rrows, rerr := tx.QueryContext(ctx, `SELECT id, body FROM rag_documents WHERE ref = ?`, ref); rerr == nil {
			for rrows.Next() {
				var rr ragRow
				if serr := rrows.Scan(&rr.id, &rr.body); serr == nil {
					doomed = append(doomed, rr)
				}
			}
			_ = rrows.Close()
		}
		for _, rr := range doomed {
			_, _ = tx.ExecContext(ctx, `INSERT INTO rag_fts(rag_fts, rowid, body) VALUES('delete', ?, ?)`, rr.id, rr.body)
			_, _ = tx.ExecContext(ctx, `DELETE FROM rag_vec WHERE rowid = ?`, rr.id)
			_, _ = tx.ExecContext(ctx, `DELETE FROM rag_documents WHERE id = ?`, rr.id)
		}
	}
	if err := tx.Commit(); err != nil {
		return rep, err
	}
	return rep, nil
}

func normalizeFactBody(s string) string {
	var b strings.Builder
	lastSpace := true
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func bodyTokenSet(norm string) map[string]struct{} {
	words := strings.Fields(norm)
	out := make(map[string]struct{}, len(words))
	for _, w := range words {
		if len(w) >= 2 {
			out[w] = struct{}{}
		}
	}
	return out
}

func jaccardSimilarity(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for k := range a {
		if _, ok := b[k]; ok {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union <= 0 {
		return 0
	}
	return float64(inter) / float64(union)
}
