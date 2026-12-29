package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const maxRaceRecordBytes = 8 << 20 // 8 MiB safety cap per persisted race JSON file

// RaceCandidate mirrors the JSON schema persisted in <stateDir>/races/<id>.json
// by Best-of-N tournaments (`uta race`).
type RaceCandidate struct {
	ID             string   `json:"id"`
	Worker         string   `json:"worker"`
	Model          string   `json:"model,omitempty"`
	WorktreePath   string   `json:"worktree_path,omitempty"`
	Branch         string   `json:"branch,omitempty"`
	Status         string   `json:"status"`
	Output         string   `json:"output,omitempty"`
	DiffStat       string   `json:"diff_stat,omitempty"`
	DiffUnified    string   `json:"diff_unified,omitempty"`
	ChangedFiles   []string `json:"changed_files,omitempty"`
	VerifyPassed   bool     `json:"verify_passed"`
	VerifyOutput   string   `json:"verify_output,omitempty"`
	VerifyTampered bool     `json:"verify_tampered,omitempty"`
	JudgeScore     float64  `json:"judge_score,omitempty"`
	JudgeRationale string   `json:"judge_rationale,omitempty"`
	TokensIn       int      `json:"tokens_in,omitempty"`
	TokensOut      int      `json:"tokens_out,omitempty"`
	CostUSD         float64  `json:"cost_usd,omitempty"`
	LatencyMs       int64    `json:"latency_ms,omitempty"`
	Error           string   `json:"error,omitempty"`
	WorktreeCleaned bool     `json:"worktree_cleaned,omitempty"`
	DiffTruncated   bool     `json:"diff_truncated,omitempty"`
	TamperDetails   []string `json:"tamper_details,omitempty"`
}

// RaceRecord mirrors the JSON schema persisted in <stateDir>/races/<id>.json.
type RaceRecord struct {
	ID            string          `json:"id"`
	Goal          string          `json:"goal"`
	BaseDir       string          `json:"base_dir,omitempty"`
	VerifyCmd     string          `json:"verify_cmd,omitempty"`
	JudgeWorker   string          `json:"judge_worker,omitempty"`
	ModeName      string          `json:"mode_name,omitempty"`
	KeepWorktrees bool            `json:"keep_worktrees,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
	CompletedAt   *time.Time      `json:"completed_at,omitempty"`
	Status        string          `json:"status"`
	RecommendedID string          `json:"recommended_id,omitempty"`
	PickedID      string          `json:"picked_id,omitempty"`
	Candidates    []RaceCandidate `json:"candidates"`
}

func (s *Server) registerRaceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/races", s.handleRacesList)
	mux.HandleFunc("GET /api/races/{id}", s.handleRaceDetail)
	mux.HandleFunc("POST /api/races/{id}/pick", s.handleRacePick)
}

func (s *Server) racesDir() string {
	if strings.TrimSpace(s.deps.StateDir) == "" {
		return ""
	}
	return filepath.Join(s.deps.StateDir, "races")
}

func isSafeRaceID(id string) bool {
	id = strings.TrimSpace(id)
	if !isSafeID(id) || len(id) > 128 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '.':
		default:
			return false
		}
	}
	return true
}

func raceFilePath(racesDir, id string) (string, error) {
	if strings.TrimSpace(racesDir) == "" {
		return "", errors.New("state directory is not configured")
	}
	if !isSafeRaceID(id) {
		return "", errors.New("invalid race id")
	}
	cleanDir := filepath.Clean(racesDir)
	target := filepath.Clean(filepath.Join(cleanDir, id+".json"))
	if !strings.HasPrefix(target, cleanDir+string(filepath.Separator)) {
		return "", errors.New("race id escapes races directory")
	}
	return target, nil
}

func readRaceRecordFile(fullPath string) (*RaceRecord, error) {
	f, err := os.Open(fullPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	limited := io.LimitReader(f, maxRaceRecordBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxRaceRecordBytes {
		return nil, fmt.Errorf("race record exceeds max size (%d bytes)", maxRaceRecordBytes)
	}
	var rec RaceRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	if rec.Candidates == nil {
		rec.Candidates = []RaceCandidate{}
	}
	if rec.CompletedAt != nil && rec.CompletedAt.IsZero() {
		rec.CompletedAt = nil
	}
	if rec.ID == "" {
		rec.ID = strings.TrimSuffix(filepath.Base(fullPath), ".json")
	}
	return &rec, nil
}

func listRaceRecords(racesDir string) ([]RaceRecord, error) {
	if strings.TrimSpace(racesDir) == "" {
		return []RaceRecord{}, nil
	}
	entries, err := os.ReadDir(racesDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []RaceRecord{}, nil
		}
		return nil, err
	}
	out := make([]RaceRecord, 0, len(entries))
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".") {
			continue
		}
		rec, rerr := readRaceRecordFile(filepath.Join(racesDir, name))
		if rerr != nil {
			continue
		}
		out = append(out, *rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID > out[j].ID
	})
	return out, nil
}

func (s *Server) handleRacesList(w http.ResponseWriter, _ *http.Request) {
	records, err := listRaceRecords(s.racesDir())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"races": records,
		"count": len(records),
	})
}

func (s *Server) handleRaceDetail(w http.ResponseWriter, r *http.Request) {
	rawID := strings.TrimSpace(r.PathValue("id"))
	if !isSafeRaceID(rawID) {
		writeJSONError(w, http.StatusBadRequest, "invalid race id")
		return
	}
	fullPath, err := raceFilePath(s.racesDir(), rawID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	rec, err := readRaceRecordFile(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSONError(w, http.StatusNotFound, "race not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSONRedacted(w, http.StatusOK, rec)
}

func (s *Server) handleRacePick(w http.ResponseWriter, r *http.Request) {
	if !IsSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	rawID := strings.TrimSpace(r.PathValue("id"))
	if !isSafeRaceID(rawID) {
		writeJSONError(w, http.StatusBadRequest, "invalid race id")
		return
	}
	var req struct {
		CandidateID   string `json:"candidate_id"`
		CleanupLosers *bool  `json:"cleanup_losers,omitempty"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	candidateID := strings.TrimSpace(req.CandidateID)
	if !isSafeID(candidateID) {
		writeJSONError(w, http.StatusBadRequest, "candidate_id is required")
		return
	}
	cleanupLosers := true
	if req.CleanupLosers != nil {
		cleanupLosers = *req.CleanupLosers
	}

	fullPath, err := raceFilePath(s.racesDir(), rawID)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	rec, err := readRaceRecordFile(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSONError(w, http.StatusNotFound, "race not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	foundCandidate := false
	for _, cand := range rec.Candidates {
		if cand.ID == candidateID {
			foundCandidate = true
			break
		}
	}
	if !foundCandidate {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("candidate %q not found in race %q", candidateID, rawID))
		return
	}

	if s.deps.PickRaceWinner == nil {
		writeJSONError(w, http.StatusNotImplemented, "race winner integration is not configured on this server")
		return
	}

	updated, err := s.deps.PickRaceWinner(r.Context(), rawID, candidateID, cleanupLosers)
	if err != nil {
		msg := err.Error()
		lower := strings.ToLower(msg)
		status := http.StatusInternalServerError
		switch {
		case strings.Contains(lower, "conflict") || strings.Contains(lower, "dirty") || strings.Contains(lower, "uncommitted"):
			status = http.StatusConflict
		case strings.Contains(lower, "not found"):
			status = http.StatusNotFound
		case strings.Contains(lower, "invalid") || strings.Contains(lower, "tamper"):
			status = http.StatusBadRequest
		}
		writeJSONError(w, status, msg)
		return
	}
	if updated == nil {
		if refreshed, rerr := readRaceRecordFile(fullPath); rerr == nil {
			updated = refreshed
		}
	}

	s.hub.Notify()
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":             true,
		"race_id":        rawID,
		"candidate_id":   candidateID,
		"cleanup_losers": cleanupLosers,
		"race":           updated,
	})
}
