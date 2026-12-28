package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/ghpr"
)

func TestPRs_UnavailableAndMocked(t *testing.T) {
	// Unavailable gh -> 200 {available:false, prs:[]} (never 500).
	unavailDeps, _ := newTestDeps(t)
	unavailDeps.GHRunner = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		return nil, errors.New("gh not authenticated")
	}
	hUnavail := NewHandler(unavailDeps)
	rec := doWebReq(t, hUnavail, http.MethodGet, "/api/prs", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/prs unavailable = %d, want 200", rec.Code)
	}
	var unavailResp struct {
		Available bool         `json:"available"`
		Error     string       `json:"error"`
		PRs       []PRListItem `json:"prs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &unavailResp); err != nil {
		t.Fatalf("decode unavailable prs: %v", err)
	}
	if unavailResp.Available || unavailResp.Error == "" || unavailResp.PRs == nil || len(unavailResp.PRs) != 0 {
		t.Fatalf("unexpected unavailable prs payload: %+v", unavailResp)
	}

	// Mocked PR list, detail (with redaction), and reply validation.
	secret := webTestRedactionFixtureToken()
	var capturedReplyBody string
	mockDeps, _ := newTestDeps(t)
	mockDeps.GHRunner = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "pr" && args[1] == "list" {
			return []byte(`[{"number":42,"title":"Add p2","state":"OPEN","url":"https://github.com/org/repo/pull/42","headRefName":"feat/p2","baseRefName":"main","statusCheckRollup":[{"status":"COMPLETED","conclusion":"SUCCESS"}]}]`), nil
		}
		if len(args) >= 2 && args[0] == "pr" && args[1] == "view" {
			return []byte(`{"number":42,"title":"Add p2","state":"OPEN","url":"https://github.com/org/repo/pull/42","headRefName":"feat/p2","baseRefName":"main","headRefOid":"abc123","isCrossRepository":false}`), nil
		}
		if len(args) >= 2 && args[0] == "pr" && args[1] == "checks" {
			return []byte(`[{"name":"ci","state":"SUCCESS","bucket":"pass","link":"https://github.com/org/repo/actions/runs/1","workflow":"test"}]`), nil
		}
		if len(args) >= 2 && args[0] == "api" && args[1] == "graphql" {
			for _, a := range args {
				if strings.HasPrefix(a, "body=") {
					capturedReplyBody = strings.TrimPrefix(a, "body=")
					return []byte(`{"data":{"addPullRequestReviewThreadReply":{"comment":{"id":"c1","url":"https://github.com/org/repo/pull/42#r1"}}}}`), nil
				}
			}
			return []byte(`{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[{"id":"PRRT_1","isResolved":false,"isOutdated":false,"path":"a.go","line":10,"comments":{"nodes":[{"id":"c0","body":"leak ` + secret + `","author":{"login":"alice"}}]}}]}}}}}`), nil
		}
		return nil, errors.New("unexpected gh args: " + strings.Join(args, " "))
	}

	hMock := NewHandler(mockDeps)

	listRec := doWebReq(t, hMock, http.MethodGet, "/api/prs", "", "")
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/prs mocked = %d: %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Available bool         `json:"available"`
		PRs       []PRListItem `json:"prs"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode prs list: %v", err)
	}
	if !listResp.Available || len(listResp.PRs) != 1 || listResp.PRs[0].ChecksSummary != "1 pass" {
		t.Fatalf("unexpected mocked prs list: %+v", listResp)
	}

	badNum := doWebReq(t, hMock, http.MethodGet, "/api/prs/0", "", "")
	if badNum.Code != http.StatusBadRequest {
		t.Fatalf("GET /api/prs/0 = %d, want 400", badNum.Code)
	}

	detailRec := doWebReq(t, hMock, http.MethodGet, "/api/prs/42", "", "")
	if detailRec.Code != http.StatusOK {
		t.Fatalf("GET /api/prs/42 = %d: %s", detailRec.Code, detailRec.Body.String())
	}
	if strings.Contains(detailRec.Body.String(), secret) {
		t.Fatalf("PR detail leaked secret in review thread")
	}
	var detailResp struct {
		Available     bool                `json:"available"`
		Number        int                 `json:"number"`
		HeadRef       string              `json:"head_ref"`
		BaseRef       string              `json:"base_ref"`
		Checks        []ghpr.Check        `json:"checks"`
		ReviewThreads []ghpr.ReviewThread `json:"review_threads"`
	}
	if err := json.Unmarshal(detailRec.Body.Bytes(), &detailResp); err != nil {
		t.Fatalf("decode PR detail: %v", err)
	}
	if !detailResp.Available || detailResp.Number != 42 || len(detailResp.Checks) != 1 || len(detailResp.ReviewThreads) != 1 {
		t.Fatalf("unexpected PR detail: %+v", detailResp)
	}

	// Reply validation.
	if r := doWebReq(t, hMock, http.MethodPost, "/api/prs/42/reply", `{"thread_id":"","body":"done"}`, ""); r.Code != http.StatusBadRequest {
		t.Fatalf("empty thread_id reply = %d, want 400", r.Code)
	}
	if r := doWebReq(t, hMock, http.MethodPost, "/api/prs/42/reply", `{"thread_id":"PRRT_1","body":"  "}`, ""); r.Code != http.StatusBadRequest {
		t.Fatalf("empty body reply = %d, want 400", r.Code)
	}

	// Valid reply (also redacts secret before passing to gh).
	okReply := doWebReq(t, hMock, http.MethodPost, "/api/prs/42/reply", `{"thread_id":"PRRT_1","body":"Fixed (`+secret+`)"}`, "")
	if okReply.Code != http.StatusOK {
		t.Fatalf("valid reply = %d: %s", okReply.Code, okReply.Body.String())
	}
	if strings.Contains(capturedReplyBody, secret) {
		t.Fatalf("reply sent unredacted secret to gh: %q", capturedReplyBody)
	}
}
