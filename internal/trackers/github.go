package trackers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
)

const defaultGitHubBaseURL = "https://api.github.com"

var (
	ghOwnerRepoIssueRe = regexp.MustCompile(`^([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)(?:#|/issues/)([1-9][0-9]*)$`)
	ghURLIssueRe       = regexp.MustCompile(`^https?://[^/]+/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)/issues/([1-9][0-9]*)(?:[/?#].*)?$`)
	ghNumOnlyRe        = regexp.MustCompile(`^#?([1-9][0-9]*)$`)
)

// GitHubTracker implements Tracker using the GitHub REST API v3.
type GitHubTracker struct {
	repo    string
	baseURL string
	token   string
	client  *http.Client
}

// NewGitHubTracker constructs a GitHub REST API v3 tracker adapter.
func NewGitHubTracker(cfg TrackerConfig) *GitHubTracker {
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = strings.TrimSpace(os.Getenv("GITHUB_API_URL"))
	}
	if baseURL == "" {
		baseURL = defaultGitHubBaseURL
	}
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		token = strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	}
	return &GitHubTracker{
		repo:    strings.TrimSpace(cfg.Repo),
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		client:  httpClientOrDefault(cfg.HTTPClient),
	}
}

func (g *GitHubTracker) Name() string { return "github" }

func (g *GitHubTracker) requireAuth() error {
	if g.token == "" {
		return fmt.Errorf("github tracker: %w: set GITHUB_TOKEN", ErrAuthMissing)
	}
	return nil
}

func (g *GitHubTracker) parseRepo(repo string) (string, string, error) {
	parts := strings.Split(strings.TrimSpace(repo), "/")
	if len(parts) != 2 || hasUnsafePathSegment(parts[0]) || hasUnsafePathSegment(parts[1]) {
		return "", "", fmt.Errorf("github tracker: %w: expected owner/repo, got %q", ErrInvalidRef, repo)
	}
	return parts[0], parts[1], nil
}

func (g *GitHubTracker) parseRef(ref string) (owner, repo string, number int, err error) {
	s := strings.TrimSpace(ref)
	if s == "" {
		return "", "", 0, fmt.Errorf("github tracker: %w: empty reference", ErrInvalidRef)
	}
	if m := ghURLIssueRe.FindStringSubmatch(s); m != nil {
		n, convErr := strconv.Atoi(m[3])
		if convErr != nil || n <= 0 || hasUnsafePathSegment(m[1]) || hasUnsafePathSegment(m[2]) {
			return "", "", 0, fmt.Errorf("github tracker: %w: %q", ErrInvalidRef, ref)
		}
		return m[1], m[2], n, nil
	}
	if m := ghOwnerRepoIssueRe.FindStringSubmatch(s); m != nil {
		n, convErr := strconv.Atoi(m[3])
		if convErr != nil || n <= 0 || hasUnsafePathSegment(m[1]) || hasUnsafePathSegment(m[2]) {
			return "", "", 0, fmt.Errorf("github tracker: %w: %q", ErrInvalidRef, ref)
		}
		return m[1], m[2], n, nil
	}
	if m := ghNumOnlyRe.FindStringSubmatch(s); m != nil {
		if g.repo == "" {
			return "", "", 0, fmt.Errorf("github tracker: %w: issue number %q requires repo (owner/repo)", ErrInvalidRef, ref)
		}
		o, r, rErr := g.parseRepo(g.repo)
		if rErr != nil {
			return "", "", 0, rErr
		}
		n, convErr := strconv.Atoi(m[1])
		if convErr != nil || n <= 0 {
			return "", "", 0, fmt.Errorf("github tracker: %w: %q", ErrInvalidRef, ref)
		}
		return o, r, n, nil
	}
	return "", "", 0, fmt.Errorf("github tracker: %w: %q (expected owner/repo#42, URL, or #42 with repo configured)", ErrInvalidRef, ref)
}

func (g *GitHubTracker) doJSON(ctx context.Context, method, endpoint string, reqBody any, out any, op string) error {
	var bodyReader *bytes.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("github %s: marshal request: %w", op, err)
		}
		bodyReader = bytes.NewReader(raw)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return fmt.Errorf("github %s: build request: %w", op, err)
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", userAgentHeader)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := g.client.Do(req)
	if err != nil {
		return fmt.Errorf("github %s: request failed: %w", op, err)
	}
	defer resp.Body.Close()

	data, err := readBoundedBody(resp.Body)
	if err != nil {
		return fmt.Errorf("github %s: read response: %w", op, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return formatHTTPError("github", op, resp.StatusCode, data)
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("github %s: decode response: %w", op, err)
		}
	}
	return nil
}

type ghUser struct {
	Login string `json:"login"`
}

type ghLabel struct {
	Name string `json:"name"`
}

type ghIssue struct {
	Number      int             `json:"number"`
	Title       string          `json:"title"`
	Body        string          `json:"body"`
	State       string          `json:"state"`
	HTMLURL     string          `json:"html_url"`
	User        ghUser          `json:"user"`
	Labels      []ghLabel       `json:"labels"`
	Comments    int             `json:"comments"`
	UpdatedAt   string          `json:"updated_at"`
	PullRequest json.RawMessage `json:"pull_request,omitempty"`
}

type ghComment struct {
	User      ghUser `json:"user"`
	Body      string `json:"body"`
	CreatedAt string `json:"created_at"`
}

func (g *GitHubTracker) toWorkItem(owner, repo string, iss ghIssue, comments []WorkComment) WorkItem {
	labels := make([]string, 0, len(iss.Labels))
	for _, l := range iss.Labels {
		if name := strings.TrimSpace(l.Name); name != "" {
			labels = append(labels, name)
		}
	}
	return WorkItem{
		Tracker:   "github",
		Ref:       fmt.Sprintf("%s/%s#%d", owner, repo, iss.Number),
		ID:        strconv.Itoa(iss.Number),
		Title:     iss.Title,
		Body:      iss.Body,
		Author:    iss.User.Login,
		Labels:    labels,
		URL:       iss.HTMLURL,
		State:     iss.State,
		Comments:  comments,
		UpdatedAt: parseFlexibleTime(iss.UpdatedAt),
	}
}

// FetchItem fetches a single GitHub issue and its comments.
func (g *GitHubTracker) FetchItem(ctx context.Context, ref string) (*WorkItem, error) {
	if err := g.requireAuth(); err != nil {
		return nil, err
	}
	owner, repo, number, err := g.parseRef(ref)
	if err != nil {
		return nil, err
	}

	issueURL := fmt.Sprintf("%s/repos/%s/%s/issues/%d", g.baseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	var iss ghIssue
	if err := g.doJSON(ctx, http.MethodGet, issueURL, nil, &iss, "fetch_issue"); err != nil {
		return nil, err
	}
	if iss.Number <= 0 {
		iss.Number = number
	}

	var comments []WorkComment
	if iss.Comments > 0 {
		commentsURL := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments?per_page=50", g.baseURL, url.PathEscape(owner), url.PathEscape(repo), number)
		var rawComments []ghComment
		if err := g.doJSON(ctx, http.MethodGet, commentsURL, nil, &rawComments, "fetch_comments"); err != nil {
			return nil, err
		}
		comments = make([]WorkComment, 0, len(rawComments))
		for _, c := range rawComments {
			comments = append(comments, WorkComment{
				Author:    c.User.Login,
				Body:      c.Body,
				CreatedAt: parseFlexibleTime(c.CreatedAt),
			})
		}
	}

	item := g.toWorkItem(owner, repo, iss, comments)
	return &item, nil
}

// ListLabeled lists open GitHub issues matching label in the configured repo.
// Pull requests returned by GitHub's issues API are automatically filtered out.
func (g *GitHubTracker) ListLabeled(ctx context.Context, label string, limit int) ([]WorkItem, error) {
	if err := g.requireAuth(); err != nil {
		return nil, err
	}
	owner, repo, err := g.parseRepo(g.repo)
	if err != nil {
		return nil, err
	}
	lim := normalizeLimit(limit)
	q := url.Values{}
	q.Set("state", "open")
	q.Set("per_page", strconv.Itoa(lim))
	if strings.TrimSpace(label) != "" {
		q.Set("labels", strings.TrimSpace(label))
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues?%s", g.baseURL, url.PathEscape(owner), url.PathEscape(repo), q.Encode())

	var raw []ghIssue
	if err := g.doJSON(ctx, http.MethodGet, endpoint, nil, &raw, "list_labeled"); err != nil {
		return nil, err
	}
	items := make([]WorkItem, 0, len(raw))
	for _, iss := range raw {
		if len(bytes.TrimSpace(iss.PullRequest)) > 0 && string(bytes.TrimSpace(iss.PullRequest)) != "null" {
			continue
		}
		items = append(items, g.toWorkItem(owner, repo, iss, nil))
		if len(items) >= lim {
			break
		}
	}
	return items, nil
}

// PostComment posts a comment to a GitHub issue.
func (g *GitHubTracker) PostComment(ctx context.Context, ref, body string) error {
	if err := g.requireAuth(); err != nil {
		return err
	}
	owner, repo, number, err := g.parseRef(ref)
	if err != nil {
		return err
	}
	if strings.TrimSpace(body) == "" {
		return fmt.Errorf("github post_comment: comment body must not be empty")
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments", g.baseURL, url.PathEscape(owner), url.PathEscape(repo), number)
	payload := map[string]string{"body": body}
	return g.doJSON(ctx, http.MethodPost, endpoint, payload, nil, "post_comment")
}
