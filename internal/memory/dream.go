package memory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/redact"
)

const (
	defaultDreamSince       = 7 * 24 * time.Hour
	defaultDreamMaxSessions = 100
)

// CompleteFunc executes a single LLM completion for sleep-time memory
// consolidation (for example via RoleCompact on Nebius Nemotron or another
// configured provider). When nil, Dream runs deterministic offline
// consolidation only.
type CompleteFunc func(ctx context.Context, prompt string) (string, error)

// EmitFunc optionally records or publishes an observability event (such as
// "memory_dream_completed") without coupling package memory to engine or
// trajectory packages.
type EmitFunc func(kind string, payload map[string]any)

// DreamDeps bundles the dependencies for Dream.
type DreamDeps struct {
	Store     *Store
	Complete  CompleteFunc
	Emit      EmitFunc
	GitCommit string
}

// DreamOptions configures a single Dream consolidation pass.
type DreamOptions struct {
	Since       time.Duration
	Now         time.Time
	ModeName    string
	DryRun      bool
	MaxSessions int
}

// DreamMergeAction describes a cluster of duplicate/near-duplicate facts
// consolidated into one canonical fact.
type DreamMergeAction struct {
	SourceIDs  []int64  `json:"source_ids"`
	Kind       string   `json:"kind"`
	Body       string   `json:"body"`
	Tags       []string `json:"tags,omitempty"`
	Confidence float64  `json:"confidence,omitempty"`
	SourceMode string   `json:"source_mode,omitempty"`
	NewFactID  int64    `json:"new_fact_id,omitempty"`
}

// DreamSupersedeAction describes an outdated fact superseded by an updated fact.
type DreamSupersedeAction struct {
	OldID      int64    `json:"old_id"`
	Kind       string   `json:"kind"`
	Body       string   `json:"body"`
	Tags       []string `json:"tags,omitempty"`
	Confidence float64  `json:"confidence,omitempty"`
	SourceMode string   `json:"source_mode,omitempty"`
	NewFactID  int64    `json:"new_fact_id,omitempty"`
}

// DreamNewFact describes a new institutional fact distilled from recent
// trajectories or gate recoveries.
type DreamNewFact struct {
	Kind            string   `json:"kind"`
	Body            string   `json:"body"`
	Tags            []string `json:"tags,omitempty"`
	Confidence      float64  `json:"confidence,omitempty"`
	SourceMode      string   `json:"source_mode,omitempty"`
	SourceSessionID string   `json:"source_session_id,omitempty"`
	FactID          int64    `json:"fact_id,omitempty"`
}

// CandidateSkill surfaces a verified trajectory pattern suitable for
// `uta skills crystallize`.
type CandidateSkill struct {
	Slug        string   `json:"slug"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	SessionIDs  []string `json:"session_ids,omitempty"`
	GateCmd     string   `json:"gate_cmd,omitempty"`
	Rationale   string   `json:"rationale,omitempty"`
}

// GateRecovery captures a failed-then-repaired verification gate sequence
// observed on a session trajectory.
type GateRecovery struct {
	SessionID   string `json:"session_id"`
	SubtaskID   string `json:"subtask_id,omitempty"`
	Goal        string `json:"goal,omitempty"`
	ModeName    string `json:"mode_name,omitempty"`
	GateCmd     string `json:"gate_cmd"`
	FailureTail string `json:"failure_tail,omitempty"`
	Resolution  string `json:"resolution,omitempty"`
}

// DreamReport summarizes what a Dream pass discovered and (unless DryRun)
// persisted.
type DreamReport struct {
	DryRun             bool                   `json:"dry_run"`
	Since              string                 `json:"since"`
	ScannedSessions    int                    `json:"scanned_sessions"`
	ScannedFacts       int                    `json:"scanned_facts"`
	GateRecoveries     int                    `json:"gate_recoveries"`
	Merged             []DreamMergeAction     `json:"merged,omitempty"`
	Superseded         []DreamSupersedeAction `json:"superseded,omitempty"`
	NewFacts           []DreamNewFact         `json:"new_facts,omitempty"`
	CandidateSkills    []CandidateSkill       `json:"candidate_skills,omitempty"`
	ReindexedDocuments int                    `json:"reindexed_documents"`
	EmbeddedDocuments  int                    `json:"embedded_documents"`
}

type dreamSessionSummary struct {
	ID        string
	Goal      string
	Status    string
	ModeName  string
	CreatedAt time.Time
}

type llmDreamResponse struct {
	Merge           []DreamMergeAction     `json:"merge"`
	Supersede       []DreamSupersedeAction `json:"supersede"`
	NewFacts        []DreamNewFact         `json:"new_facts"`
	CandidateSkills []CandidateSkill       `json:"candidate_skills"`
}

// Dream executes a sleep-time consolidation pass over recent sessions,
// gate_failed -> gate_passed trajectories, and active institutional facts.
// Duplicate merges, stale-fact supersessions, and newly distilled facts are
// committed in a single SQLite transaction (skipped when opts.DryRun is true),
// followed by a RAG index rebuild.
func Dream(ctx context.Context, deps DreamDeps, opts DreamOptions) (*DreamReport, error) {
	if deps.Store == nil || deps.Store.DB == nil {
		return nil, errors.New("memory: dream requires an initialised Store")
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	since := opts.Since
	if since <= 0 {
		since = defaultDreamSince
	}
	maxSessions := opts.MaxSessions
	if maxSessions <= 0 {
		maxSessions = defaultDreamMaxSessions
	}
	cutoff := now.Add(-since)

	allActive, err := deps.Store.List(ListOptions{SourceMode: opts.ModeName})
	if err != nil {
		return nil, fmt.Errorf("memory: dream load facts: %w", err)
	}
	// Sort ascending by ID for deterministic clustering and prompt rendering.
	sort.Slice(allActive, func(i, j int) bool { return allActive[i].ID < allActive[j].ID })

	activeByID := make(map[int64]Fact, len(allActive))
	scannedFacts := 0
	for _, f := range allActive {
		activeByID[f.ID] = f
		if !f.CreatedAt.Before(cutoff) {
			scannedFacts++
		}
	}

	sessions, err := scanDreamSessions(ctx, deps.Store.DB, cutoff, opts.ModeName, maxSessions)
	if err != nil {
		return nil, fmt.Errorf("memory: dream scan sessions: %w", err)
	}
	recoveries, err := scanGateRecoveries(ctx, deps.Store.DB, sessions)
	if err != nil {
		return nil, fmt.Errorf("memory: dream scan gate recoveries: %w", err)
	}

	offlineMerges, offlineNewFacts, offlineSkills := buildOfflineDreamPlan(allActive, recoveries, cutoff)

	report := &DreamReport{
		DryRun:          opts.DryRun,
		Since:           since.String(),
		ScannedSessions: len(sessions),
		ScannedFacts:    scannedFacts,
		GateRecoveries:  len(recoveries),
	}

	claimed := map[int64]bool{}
	skillBySlug := map[string]CandidateSkill{}
	addSkill := func(cs CandidateSkill) {
		slug := dreamSlug(cs.Slug, cs.Name)
		if slug == "" {
			return
		}
		cs.Slug = slug
		if strings.TrimSpace(cs.Name) == "" {
			cs.Name = slug
		}
		cs.Name, _ = redact.String(strings.TrimSpace(cs.Name))
		cs.Description, _ = redact.String(strings.TrimSpace(cs.Description))
		cs.Rationale, _ = redact.String(strings.TrimSpace(cs.Rationale))
		cs.GateCmd, _ = redact.String(strings.TrimSpace(cs.GateCmd))
		if existing, ok := skillBySlug[slug]; ok {
			existing.SessionIDs = mergeUniqueStrings(existing.SessionIDs, cs.SessionIDs)
			skillBySlug[slug] = existing
			return
		}
		skillBySlug[slug] = cs
	}

	if deps.Complete != nil && (len(allActive) > 0 || len(sessions) > 0 || len(recoveries) > 0) {
		prompt := renderDreamPrompt(allActive, sessions, recoveries)
		raw, cerr := deps.Complete(ctx, prompt)
		if cerr != nil {
			return nil, fmt.Errorf("memory: dream completion failed: %w", cerr)
		}
		parsed, perr := parseLLMDreamResponse(raw)
		if perr != nil {
			return nil, fmt.Errorf("memory: dream parse response: %w", perr)
		}
		for _, m := range parsed.Merge {
			validIDs := filterUnclaimedIDs(m.SourceIDs, activeByID, claimed)
			body, _ := redact.String(strings.TrimSpace(m.Body))
			if len(validIDs) < 2 || body == "" {
				continue
			}
			first := activeByID[validIDs[0]]
			kind := strings.TrimSpace(m.Kind)
			if kind == "" {
				kind = first.Kind
			}
			mode := m.SourceMode
			if mode == "" {
				mode = first.SourceMode
			}
			tags := m.Tags
			if len(tags) == 0 {
				tags = unionFactTags(validIDs, activeByID)
			} else {
				tags = NormalizeTags(tags)
			}
			conf := clampConfidence(m.Confidence, boostMergedConfidence(validIDs, activeByID))
			for _, id := range validIDs {
				claimed[id] = true
			}
			report.Merged = append(report.Merged, DreamMergeAction{
				SourceIDs:  validIDs,
				Kind:       kind,
				Body:       body,
				Tags:       tags,
				Confidence: conf,
				SourceMode: mode,
			})
		}

		for _, sup := range parsed.Supersede {
			oldFact, ok := activeByID[sup.OldID]
			if !ok || claimed[sup.OldID] {
				continue
			}
			body, _ := redact.String(strings.TrimSpace(sup.Body))
			if body == "" {
				continue
			}
			kind := strings.TrimSpace(sup.Kind)
			if kind == "" {
				kind = oldFact.Kind
			}
			mode := sup.SourceMode
			if mode == "" {
				mode = oldFact.SourceMode
			}
			tags := sup.Tags
			if len(tags) == 0 {
				tags = oldFact.Tags
			} else {
				tags = NormalizeTags(tags)
			}
			conf := clampConfidence(sup.Confidence, oldFact.Confidence)
			claimed[sup.OldID] = true
			report.Superseded = append(report.Superseded, DreamSupersedeAction{
				OldID:      sup.OldID,
				Kind:       kind,
				Body:       body,
				Tags:       tags,
				Confidence: conf,
				SourceMode: mode,
			})
		}

		for _, nf := range parsed.NewFacts {
			body, _ := redact.String(strings.TrimSpace(nf.Body))
			if body == "" {
				continue
			}
			kind := strings.TrimSpace(nf.Kind)
			if kind == "" {
				kind = "dream_insight"
			}
			mode := nf.SourceMode
			if mode == "" {
				mode = opts.ModeName
			}
			report.NewFacts = append(report.NewFacts, DreamNewFact{
				Kind:            kind,
				Body:            body,
				Tags:            NormalizeTags(nf.Tags),
				Confidence:      clampConfidence(nf.Confidence, 0.85),
				SourceMode:      mode,
				SourceSessionID: strings.TrimSpace(nf.SourceSessionID),
			})
		}

		for _, cs := range parsed.CandidateSkills {
			addSkill(cs)
		}
	}

	// Reconcile deterministic offline duplicate merges for any remaining
	// unclaimed facts so exact/near-duplicates are consolidated even without
	// an LLM worker (or if the LLM omitted a cluster).
	for _, m := range offlineMerges {
		validIDs := filterUnclaimedIDs(m.SourceIDs, activeByID, claimed)
		if len(validIDs) < 2 {
			continue
		}
		for _, id := range validIDs {
			claimed[id] = true
		}
		m.SourceIDs = validIDs
		m.Body, _ = redact.String(m.Body)
		report.Merged = append(report.Merged, m)
	}

	if deps.Complete == nil {
		for _, nf := range offlineNewFacts {
			nf.Body, _ = redact.String(nf.Body)
			report.NewFacts = append(report.NewFacts, nf)
		}
	}
	for _, cs := range offlineSkills {
		addSkill(cs)
	}

	if len(skillBySlug) > 0 {
		slugs := make([]string, 0, len(skillBySlug))
		for s := range skillBySlug {
			slugs = append(slugs, s)
		}
		sort.Strings(slugs)
		for _, s := range slugs {
			report.CandidateSkills = append(report.CandidateSkills, skillBySlug[s])
		}
	}

	if !opts.DryRun && (len(report.Merged) > 0 || len(report.Superseded) > 0 || len(report.NewFacts) > 0) {
		if err := applyDreamPlanTx(ctx, deps.Store.DB, now, strings.TrimSpace(deps.GitCommit), report); err != nil {
			return nil, err
		}
		indexed, embedded, err := deps.Store.Reindex(ctx)
		if err != nil {
			return nil, fmt.Errorf("memory: dream reindex: %w", err)
		}
		report.ReindexedDocuments = indexed
		report.EmbeddedDocuments = embedded
	}

	if deps.Emit != nil {
		deps.Emit("memory_dream_completed", map[string]any{
			"dry_run":             report.DryRun,
			"since":               report.Since,
			"scanned_sessions":    report.ScannedSessions,
			"scanned_facts":       report.ScannedFacts,
			"gate_recoveries":     report.GateRecoveries,
			"merged":              len(report.Merged),
			"superseded":          len(report.Superseded),
			"new_facts":           len(report.NewFacts),
			"candidate_skills":    len(report.CandidateSkills),
			"reindexed_documents": report.ReindexedDocuments,
		})
	}

	return report, nil
}

func scanDreamSessions(ctx context.Context, db *sql.DB, cutoff time.Time, modeName string, limit int) ([]dreamSessionSummary, error) {
	q := `SELECT id, goal, status, COALESCE(mode_name, ''), created_at
	        FROM sessions
	       WHERE created_at >= ?`
	args := []any{cutoff.UnixNano()}
	if modeName != "" {
		q += ` AND COALESCE(mode_name, '') = ?`
		args = append(args, modeName)
	}
	q += fmt.Sprintf(` ORDER BY created_at DESC LIMIT %d`, limit)

	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []dreamSessionSummary
	for rows.Next() {
		var s dreamSessionSummary
		var ns int64
		if err := rows.Scan(&s.ID, &s.Goal, &s.Status, &s.ModeName, &ns); err != nil {
			return nil, err
		}
		s.CreatedAt = time.Unix(0, ns)
		out = append(out, s)
	}
	return out, rows.Err()
}

func scanGateRecoveries(ctx context.Context, db *sql.DB, sessions []dreamSessionSummary) ([]GateRecovery, error) {
	if len(sessions) == 0 {
		return nil, nil
	}
	var recoveries []GateRecovery
	for _, sess := range sessions {
		subResults := map[string]string{}
		subRows, err := db.QueryContext(ctx,
			`SELECT id, title, COALESCE(result_text, '') FROM subtasks WHERE session_id = ?`, sess.ID)
		if err != nil {
			return nil, err
		}
		for subRows.Next() {
			var id, title, resText string
			if err := subRows.Scan(&id, &title, &resText); err != nil {
				subRows.Close()
				return nil, err
			}
			summary := strings.TrimSpace(resText)
			if summary == "" {
				summary = strings.TrimSpace(title)
			}
			subResults[id] = summary
		}
		if err := subRows.Err(); err != nil {
			subRows.Close()
			return nil, err
		}
		subRows.Close()

		evRows, err := db.QueryContext(ctx,
			`SELECT COALESCE(subtask_id, ''), kind, payload_json
			   FROM trajectory_events
			  WHERE session_id = ? AND kind IN ('gate_failed', 'gate_passed')
			  ORDER BY seq ASC`, sess.ID)
		if err != nil {
			return nil, err
		}
		type rawEv struct {
			subID   string
			kind    string
			payload string
		}
		var evs []rawEv
		for evRows.Next() {
			var e rawEv
			if err := evRows.Scan(&e.subID, &e.kind, &e.payload); err != nil {
				evRows.Close()
				return nil, err
			}
			evs = append(evs, e)
		}
		if err := evRows.Err(); err != nil {
			evRows.Close()
			return nil, err
		}
		evRows.Close()

		type failKey struct {
			subID string
			cmd   string
		}
		pending := map[failKey]string{}
		for _, e := range evs {
			cmd, tail := parseGatePayload(e.payload)
			key := failKey{subID: e.subID, cmd: cmd}
			switch e.kind {
			case "gate_failed":
				if _, exists := pending[key]; !exists {
					pending[key] = tail
				}
			case "gate_passed":
				failTail, ok := pending[key]
				if !ok {
					// Also match session-level gate retries where subtask_id was empty on one side.
					altKey := failKey{subID: "", cmd: cmd}
					failTail, ok = pending[altKey]
					if ok {
						delete(pending, altKey)
					}
				} else {
					delete(pending, key)
				}
				if !ok {
					continue
				}
				resText := subResults[e.subID]
				if resText == "" {
					resText = sess.Goal
				}
				cleanFail, _ := redact.String(compactDreamText(failTail, 240))
				cleanRes, _ := redact.String(compactDreamText(resText, 240))
				cleanGoal, _ := redact.String(compactDreamText(sess.Goal, 160))
				cleanCmd, _ := redact.String(strings.TrimSpace(cmd))
				recoveries = append(recoveries, GateRecovery{
					SessionID:   sess.ID,
					SubtaskID:   e.subID,
					Goal:        cleanGoal,
					ModeName:    sess.ModeName,
					GateCmd:     cleanCmd,
					FailureTail: cleanFail,
					Resolution:  cleanRes,
				})
			}
		}
	}
	return recoveries, nil
}

func parseGatePayload(raw string) (cmd, tail string) {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return "", ""
	}
	if v, ok := m["cmd"].(string); ok {
		cmd = strings.TrimSpace(v)
	}
	for _, k := range []string{"stderr_tail", "stdout_tail", "err", "error", "output"} {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			tail = strings.TrimSpace(v)
			break
		}
	}
	return cmd, tail
}

func buildOfflineDreamPlan(active []Fact, recoveries []GateRecovery, cutoff time.Time) ([]DreamMergeAction, []DreamNewFact, []CandidateSkill) {
	visited := make([]bool, len(active))
	activeByID := make(map[int64]Fact, len(active))
	existingRecoverySessions := map[string]bool{}
	for _, f := range active {
		activeByID[f.ID] = f
		if f.Kind == "gate_recovery" && f.SourceSessionID != "" {
			existingRecoverySessions[f.SourceSessionID] = true
		}
	}

	var merges []DreamMergeAction
	for i := 0; i < len(active); i++ {
		if visited[i] {
			continue
		}
		cluster := []int{i}
		hasRecent := !active[i].CreatedAt.Before(cutoff)
		for j := i + 1; j < len(active); j++ {
			if visited[j] {
				continue
			}
			if factsAreNearDuplicate(active[i], active[j]) {
				cluster = append(cluster, j)
				if !active[j].CreatedAt.Before(cutoff) {
					hasRecent = true
				}
			}
		}
		if len(cluster) < 2 || !hasRecent {
			continue
		}
		ids := make([]int64, 0, len(cluster))
		bestBody := active[cluster[0]].Body
		bestCreated := active[cluster[0]].CreatedAt
		for _, idx := range cluster {
			visited[idx] = true
			f := active[idx]
			ids = append(ids, f.ID)
			// Prefer a substantially richer body, or the newer phrasing on similar length.
			if len(f.Body) > len(bestBody)+16 || (len(f.Body)+16 >= len(bestBody) && f.CreatedAt.After(bestCreated)) {
				bestBody = f.Body
				bestCreated = f.CreatedAt
			}
		}
		merges = append(merges, DreamMergeAction{
			SourceIDs:  ids,
			Kind:       active[i].Kind,
			SourceMode: active[i].SourceMode,
			Body:       bestBody,
			Tags:       unionFactTags(ids, activeByID),
			Confidence: boostMergedConfidence(ids, activeByID),
		})
	}

	var newFacts []DreamNewFact
	var skills []CandidateSkill
	for _, rec := range recoveries {
		slug := dreamSlug(rec.Goal, rec.GateCmd)
		if slug != "" {
			desc := "Verified repair workflow"
			if rec.Goal != "" {
				desc = fmt.Sprintf("Verified workflow for %s", compactDreamText(rec.Goal, 96))
			}
			if rec.GateCmd != "" {
				desc += fmt.Sprintf(" (verified by %s)", compactDreamText(rec.GateCmd, 48))
			}
			skills = append(skills, CandidateSkill{
				Slug:        slug,
				Name:        slug,
				Description: desc,
				SessionIDs:  []string{rec.SessionID},
				GateCmd:     rec.GateCmd,
				Rationale:   "Session repaired a failing verification gate and passed cleanly",
			})
		}
		if !existingRecoverySessions[rec.SessionID] {
			existingRecoverySessions[rec.SessionID] = true
			body := fmt.Sprintf("Gate %q recovery", nonEmptyDream(rec.GateCmd, "verification"))
			if rec.FailureTail != "" {
				body += ": failure (" + rec.FailureTail + ")"
			}
			if rec.Resolution != "" {
				body += " resolved via " + rec.Resolution
			}
			newFacts = append(newFacts, DreamNewFact{
				Kind:            "gate_recovery",
				Body:            body,
				Tags:            TokenizeGoal(rec.Goal + " " + rec.GateCmd),
				Confidence:      0.85,
				SourceMode:      rec.ModeName,
				SourceSessionID: rec.SessionID,
			})
		}
	}

	return merges, newFacts, skills
}

func factsAreNearDuplicate(a, b Fact) bool {
	if a.SourceMode != b.SourceMode || a.Kind != b.Kind {
		return false
	}
	normA := canonicalFactText(a.Body)
	normB := canonicalFactText(b.Body)
	if normA != "" && normA == normB {
		return true
	}
	toksA := tokenize(a.Body)
	toksB := tokenize(b.Body)
	if len(toksA) < 2 || len(toksB) < 2 {
		return false
	}
	if hasNegation(toksA) != hasNegation(toksB) {
		return false
	}
	return jaccardTokens(toksA, toksB) >= 0.80
}

func canonicalFactText(s string) string {
	return strings.Join(tokenize(s), " ")
}

func hasNegation(tokens []string) bool {
	for _, t := range tokens {
		switch t {
		case "not", "never", "dont", "cannot", "avoid", "disable", "disabled", "off", "false", "without":
			return true
		}
	}
	return false
}

func jaccardTokens(a, b []string) float64 {
	setA := make(map[string]struct{}, len(a))
	for _, t := range a {
		setA[t] = struct{}{}
	}
	setB := make(map[string]struct{}, len(b))
	for _, t := range b {
		setB[t] = struct{}{}
	}
	inter := 0
	union := len(setA)
	for t := range setB {
		if _, ok := setA[t]; ok {
			inter++
		} else {
			union++
		}
	}
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func applyDreamPlanTx(ctx context.Context, db *sql.DB, now time.Time, gitCommit string, report *DreamReport) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("memory: begin dream tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	nowNs := now.UnixNano()
	insertTxFact := func(mode, sessionID, kind, body string, tags []string, conf float64) (int64, error) {
		norm, normTags, err := normalizeFactForWrite(Fact{
			SourceMode:      mode,
			SourceSessionID: sessionID,
			Kind:            kind,
			Body:            body,
			CreatedAt:       now,
			ValidFrom:       now,
			Tags:            tags,
			Confidence:      conf,
			GitCommit:       gitCommit,
		})
		if err != nil {
			return 0, err
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO institutional_facts
			   (source_mode, source_session_id, kind, body, created_at, tags, valid_from, valid_until, superseded_by, confidence, git_commit)
			 VALUES (?, ?, ?, ?, ?, ?, ?, NULL, NULL, ?, ?)`,
			norm.SourceMode,
			nullable(norm.SourceSessionID),
			norm.Kind,
			norm.Body,
			nowNs,
			strings.Join(normTags, " "),
			nowNs,
			norm.Confidence,
			norm.GitCommit,
		)
		if err != nil {
			return 0, err
		}
		return res.LastInsertId()
	}

	for i := range report.Merged {
		m := &report.Merged[i]
		newID, err := insertTxFact(m.SourceMode, "", m.Kind, m.Body, m.Tags, m.Confidence)
		if err != nil {
			return fmt.Errorf("memory: dream insert merged fact: %w", err)
		}
		m.NewFactID = newID
		for _, srcID := range m.SourceIDs {
			if _, err := tx.ExecContext(ctx,
				`UPDATE institutional_facts SET valid_until = ?, superseded_by = ? WHERE id = ? AND valid_until IS NULL`,
				nowNs, newID, srcID,
			); err != nil {
				return fmt.Errorf("memory: dream mark merged source %d: %w", srcID, err)
			}
		}
	}

	for i := range report.Superseded {
		sup := &report.Superseded[i]
		newID, err := insertTxFact(sup.SourceMode, "", sup.Kind, sup.Body, sup.Tags, sup.Confidence)
		if err != nil {
			return fmt.Errorf("memory: dream insert superseding fact: %w", err)
		}
		sup.NewFactID = newID
		if _, err := tx.ExecContext(ctx,
			`UPDATE institutional_facts SET valid_until = ?, superseded_by = ? WHERE id = ? AND valid_until IS NULL`,
			nowNs, newID, sup.OldID,
		); err != nil {
			return fmt.Errorf("memory: dream mark superseded fact %d: %w", sup.OldID, err)
		}
	}

	for i := range report.NewFacts {
		nf := &report.NewFacts[i]
		newID, err := insertTxFact(nf.SourceMode, nf.SourceSessionID, nf.Kind, nf.Body, nf.Tags, nf.Confidence)
		if err != nil {
			return fmt.Errorf("memory: dream insert new fact: %w", err)
		}
		nf.FactID = newID
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("memory: commit dream tx: %w", err)
	}
	committed = true
	return nil
}

func renderDreamPrompt(facts []Fact, sessions []dreamSessionSummary, recoveries []GateRecovery) string {
	var b strings.Builder
	b.WriteString("You are the sleep-time memory consolidation pass ('memory dreaming') for uta.\n")
	b.WriteString("Analyze active institutional facts, recent sessions, and gate_failed -> gate_passed recoveries.\n")
	b.WriteString("Return ONLY valid JSON matching this exact schema (no prose outside JSON):\n")
	b.WriteString(`{
  "merge": [{"source_ids": [1, 2], "kind": "lint_rule", "body": "merged takeaway", "tags": ["tag1"], "confidence": 0.95, "source_mode": "dev"}],
  "supersede": [{"old_id": 3, "kind": "note", "body": "updated takeaway", "tags": ["tag1"], "confidence": 0.9, "source_mode": "dev"}],
  "new_facts": [{"kind": "gate_recovery", "body": "new takeaway", "tags": ["tag1"], "confidence": 0.85, "source_mode": "dev", "source_session_id": ""}],
  "candidate_skills": [{"slug": "kebab-name", "name": "kebab-name", "description": "one-line summary", "session_ids": ["..."], "gate_cmd": "go test ./...", "rationale": "why this should be crystallized"}]
}` + "\n\n")

	b.WriteString("## Active Facts\n")
	if len(facts) == 0 {
		b.WriteString("(none)\n")
	}
	for _, f := range facts {
		cleanBody, _ := redact.String(compactDreamText(f.Body, 300))
		fmt.Fprintf(&b, "- id=%d mode=%q kind=%q conf=%.2f tags=%v: %s\n",
			f.ID, f.SourceMode, f.Kind, f.Confidence, f.Tags, cleanBody)
	}

	b.WriteString("\n## Recent Sessions\n")
	if len(sessions) == 0 {
		b.WriteString("(none)\n")
	}
	for _, s := range sessions {
		cleanGoal, _ := redact.String(compactDreamText(s.Goal, 200))
		fmt.Fprintf(&b, "- session=%s mode=%q status=%s goal=%q\n",
			s.ID, s.ModeName, s.Status, cleanGoal)
	}

	b.WriteString("\n## Gate Recoveries (gate_failed -> gate_passed)\n")
	if len(recoveries) == 0 {
		b.WriteString("(none)\n")
	}
	for _, r := range recoveries {
		fmt.Fprintf(&b, "- session=%s mode=%q cmd=%q failure=%q resolution=%q\n",
			r.SessionID, r.ModeName, r.GateCmd, r.FailureTail, r.Resolution)
	}
	return b.String()
}

func parseLLMDreamResponse(raw string) (llmDreamResponse, error) {
	var out llmDreamResponse
	cleaned := extractJSONObject(raw)
	if cleaned == "" {
		return out, errors.New("empty JSON response")
	}
	if err := json.Unmarshal([]byte(cleaned), &out); err != nil {
		return out, err
	}
	return out, nil
}

func extractJSONObject(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			s = s[nl+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end >= start {
		return s[start : end+1]
	}
	return s
}

func filterUnclaimedIDs(ids []int64, active map[int64]Fact, claimed map[int64]bool) []int64 {
	seen := map[int64]bool{}
	var out []int64
	for _, id := range ids {
		if seen[id] || claimed[id] {
			continue
		}
		if _, ok := active[id]; !ok {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func unionFactTags(ids []int64, active map[int64]Fact) []string {
	var raw []string
	for _, id := range ids {
		if f, ok := active[id]; ok {
			raw = append(raw, f.Tags...)
		}
	}
	return NormalizeTags(raw)
}

func boostMergedConfidence(ids []int64, active map[int64]Fact) float64 {
	maxConf := 0.8
	for _, id := range ids {
		if f, ok := active[id]; ok && f.Confidence > maxConf {
			maxConf = f.Confidence
		}
	}
	return math.Min(1.0, maxConf+0.05)
}

func clampConfidence(v, fallback float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		v = fallback
	}
	if v <= 0 {
		return 1.0
	}
	if v > 1.0 {
		return 1.0
	}
	return v
}

func dreamSlug(primary, secondary string) string {
	toks := TokenizeGoal(primary)
	if len(toks) == 0 {
		toks = TokenizeGoal(secondary)
	}
	if len(toks) == 0 {
		return ""
	}
	if len(toks) > 4 {
		toks = toks[:4]
	}
	return strings.Join(toks, "-")
}

func compactDreamText(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if max <= 0 || len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	return s[:max-3] + "..."
}

func mergeUniqueStrings(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	var out []string
	for _, s := range append(append([]string(nil), a...), b...) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func nonEmptyDream(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}
