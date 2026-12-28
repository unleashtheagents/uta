package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/unleashtheagents/uta/internal/ghpr"
	"github.com/unleashtheagents/uta/internal/redact"
)

func (s *Server) registerPRRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/prs", s.handlePRsList)
	mux.HandleFunc("GET /api/prs/{num}", s.handlePRDetail)
	mux.HandleFunc("POST /api/prs/{num}/reply", s.handlePRReply)
}

// PRListItem describes a pull request summary returned by GET /api/prs.
type PRListItem struct {
	Number            int    `json:"number"`
	Title             string `json:"title"`
	State             string `json:"state"`
	URL               string `json:"url"`
	HeadRef           string `json:"head_ref"`
	BaseRef           string `json:"base_ref"`
	ChecksSummary     string `json:"checks_summary,omitempty"`
	UnresolvedThreads *int   `json:"unresolved_threads,omitempty"`
}

func (s *Server) newGHClient() *ghpr.Client {
	return &ghpr.Client{
		Dir: s.workdir(),
		Run: s.deps.GHRunner,
	}
}

func (s *Server) execGH(ctx context.Context, args ...string) ([]byte, error) {
	if s.deps.GHRunner != nil {
		return s.deps.GHRunner(ctx, s.workdir(), args...)
	}
	return ghpr.Exec(ctx, s.workdir(), args...)
}

func summarizeCheckRollup(rollup []struct {
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	State      string `json:"state"`
}) string {
	if len(rollup) == 0 {
		return ""
	}
	pass, fail, pending := 0, 0, 0
	for _, c := range rollup {
		conc := strings.ToUpper(strings.TrimSpace(c.Conclusion))
		st := strings.ToUpper(strings.TrimSpace(c.State))
		status := strings.ToUpper(strings.TrimSpace(c.Status))
		switch {
		case conc == "SUCCESS" || st == "SUCCESS":
			pass++
		case conc == "FAILURE" || conc == "CANCELLED" || conc == "TIMED_OUT" || conc == "ERROR" || st == "FAILURE" || st == "ERROR":
			fail++
		case conc == "SKIPPED" || conc == "NEUTRAL":
			// ignore neutral/skipped in compact badge
		case status == "IN_PROGRESS" || status == "QUEUED" || st == "PENDING" || conc == "":
			pending++
		}
	}
	parts := []string{}
	if fail > 0 {
		parts = append(parts, fmt.Sprintf("%d fail", fail))
	}
	if pending > 0 {
		parts = append(parts, fmt.Sprintf("%d pending", pending))
	}
	if pass > 0 {
		parts = append(parts, fmt.Sprintf("%d pass", pass))
	}
	return strings.Join(parts, " · ")
}

func (s *Server) handlePRsList(w http.ResponseWriter, r *http.Request) {
	out, err := s.execGH(r.Context(),
		"pr", "list", "--state", "all", "--limit", "25",
		"--json", "number,title,state,url,headRefName,baseRefName,statusCheckRollup",
	)
	if err != nil {
		msg, _ := redact.String(err.Error())
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"available": false,
			"error":     msg,
			"prs":       []PRListItem{},
		})
		return
	}
	var raw []struct {
		Number            int    `json:"number"`
		Title             string `json:"title"`
		State             string `json:"state"`
		URL               string `json:"url"`
		HeadRefName       string `json:"headRefName"`
		BaseRefName       string `json:"baseRefName"`
		StatusCheckRollup []struct {
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			State      string `json:"state"`
		} `json:"statusCheckRollup"`
	}
	if jerr := json.Unmarshal(out, &raw); jerr != nil {
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"available": false,
			"error":     "unexpected gh output: " + jerr.Error(),
			"prs":       []PRListItem{},
		})
		return
	}
	prs := make([]PRListItem, 0, len(raw))
	for _, p := range raw {
		prs = append(prs, PRListItem{
			Number:        p.Number,
			Title:         p.Title,
			State:         p.State,
			URL:           p.URL,
			HeadRef:       p.HeadRefName,
			BaseRef:       p.BaseRefName,
			ChecksSummary: summarizeCheckRollup(p.StatusCheckRollup),
		})
	}
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"available": true,
		"prs":       prs,
	})
}

func parsePositivePRNum(raw string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func (s *Server) handlePRDetail(w http.ResponseWriter, r *http.Request) {
	num, ok := parsePositivePRNum(r.PathValue("num"))
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "invalid pull request number")
		return
	}
	out, err := s.execGH(r.Context(),
		"pr", "view", strconv.Itoa(num),
		"--json", "number,title,url,state,headRefName,baseRefName,headRefOid,isCrossRepository",
	)
	if err != nil {
		msg, _ := redact.String(err.Error())
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"available":      false,
			"error":          msg,
			"number":         num,
			"checks":         []ghpr.Check{},
			"review_threads": []ghpr.ReviewThread{},
		})
		return
	}
	var view struct {
		Number            int    `json:"number"`
		Title             string `json:"title"`
		URL               string `json:"url"`
		State             string `json:"state"`
		HeadRefName       string `json:"headRefName"`
		BaseRefName       string `json:"baseRefName"`
		HeadRefOid        string `json:"headRefOid"`
		IsCrossRepository bool   `json:"isCrossRepository"`
	}
	if jerr := json.Unmarshal(out, &view); jerr != nil {
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"available":      false,
			"error":          "unexpected gh output: " + jerr.Error(),
			"number":         num,
			"checks":         []ghpr.Check{},
			"review_threads": []ghpr.ReviewThread{},
		})
		return
	}

	client := s.newGHClient()
	checks, _ := client.Checks(r.Context(), view.Number)
	if checks == nil {
		checks = []ghpr.Check{}
	}
	prObj := &ghpr.PR{
		Number:            view.Number,
		URL:               view.URL,
		Title:             view.Title,
		State:             view.State,
		HeadRefName:       view.HeadRefName,
		HeadRefOid:        view.HeadRefOid,
		IsCrossRepository: view.IsCrossRepository,
	}
	threads, _ := client.ReviewThreadsForPR(r.Context(), prObj)
	if threads == nil {
		threads = []ghpr.ReviewThread{}
	}

	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"available":      true,
		"number":         view.Number,
		"title":          view.Title,
		"url":            view.URL,
		"state":          view.State,
		"head_ref":       view.HeadRefName,
		"base_ref":       view.BaseRefName,
		"checks":         checks,
		"review_threads": threads,
	})
}

func (s *Server) handlePRReply(w http.ResponseWriter, r *http.Request) {
	if !IsSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	num, ok := parsePositivePRNum(r.PathValue("num"))
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "invalid pull request number")
		return
	}
	var req struct {
		ThreadID string `json:"thread_id"`
		Body     string `json:"body"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	threadID := strings.TrimSpace(req.ThreadID)
	body := strings.TrimSpace(req.Body)
	if threadID == "" {
		writeJSONError(w, http.StatusBadRequest, "thread_id is required")
		return
	}
	if body == "" {
		writeJSONError(w, http.StatusBadRequest, "body is required")
		return
	}
	cleanBody, _ := redact.String(body)

	client := s.newGHClient()
	commentURL, err := client.ReplyToThread(r.Context(), threadID, cleanBody)
	if err != nil {
		msg, _ := redact.String(err.Error())
		status := http.StatusBadGateway
		if strings.Contains(strings.ToLower(msg), "not installed") || strings.Contains(strings.ToLower(msg), "not on path") {
			status = http.StatusServiceUnavailable
		}
		writeJSONError(w, status, msg)
		return
	}
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":          true,
		"number":      num,
		"thread_id":   threadID,
		"comment_url": commentURL,
	})
}
