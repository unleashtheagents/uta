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

const defaultGitLabURL = "https://gitlab.com"

var (
	glURLIssueRe = regexp.MustCompile(`^https?://[^/]+/(.+?)/-/issues/([1-9][0-9]*)(?:[/?#].*)?$`)
	glProjRefRe  = regexp.MustCompile(`^(.+?)#([1-9][0-9]*)$`)
	glNumOnlyRe  = regexp.MustCompile(`^#?([1-9][0-9]*)$`)
)

// GitLabTracker implements Tracker using the GitLab REST API v4.
type GitLabTracker struct {
	repo    string
	apiBase string
	token   string
	client  *http.Client
}

// NewGitLabTracker constructs a GitLab REST API v4 tracker adapter.
func NewGitLabTracker(cfg TrackerConfig) *GitLabTracker {
	base := strings.TrimSpace(cfg.BaseURL)
	if base == "" {
		base = strings.TrimSpace(os.Getenv("GITLAB_URL"))
	}
	if base == "" {
		base = defaultGitLabURL
	}
	base = strings.TrimRight(base, "/")
	if !strings.HasSuffix(base, "/api/v4") {
		base += "/api/v4"
	}

	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		token = strings.TrimSpace(os.Getenv("GITLAB_TOKEN"))
	}
	return &GitLabTracker{
		repo:    strings.Trim(strings.TrimSpace(cfg.Repo), "/"),
		apiBase: base,
		token:   token,
		client:  httpClientOrDefault(cfg.HTTPClient),
	}
}

func (g *GitLabTracker) Name() string { return "gitlab" }

func (g *GitLabTracker) requireAuth() error {
	if g.token == "" {
		return fmt.Errorf("gitlab tracker: %w: set GITLAB_TOKEN", ErrAuthMissing)
	}
	return nil
}

func validateGitLabProject(project string) (string, error) {
	p := strings.Trim(strings.TrimSpace(project), "/")
	if p == "" {
		return "", fmt.Errorf("gitlab tracker: %w: project path or ID is required", ErrInvalidRef)
	}
	for _, seg := range strings.Split(p, "/") {
		if hasUnsafePathSegment(seg) {
			return "", fmt.Errorf("gitlab tracker: %w: unsafe project path %q", ErrInvalidRef, project)
		}
	}
	return p, nil
}

func (g *GitLabTracker) parseRef(ref string) (project string, iid int, err error) {
	s := strings.TrimSpace(ref)
	if s == "" {
		return "", 0, fmt.Errorf("gitlab tracker: %w: empty reference", ErrInvalidRef)
	}
	if m := glURLIssueRe.FindStringSubmatch(s); m != nil {
		p, pErr := validateGitLabProject(m[1])
		if pErr != nil {
			return "", 0, pErr
		}
		n, convErr := strconv.Atoi(m[2])
		if convErr != nil || n <= 0 {
			return "", 0, fmt.Errorf("gitlab tracker: %w: %q", ErrInvalidRef, ref)
		}
		return p, n, nil
	}
	if m := glProjRefRe.FindStringSubmatch(s); m != nil {
		p, pErr := validateGitLabProject(m[1])
		if pErr != nil {
			return "", 0, pErr
		}
		n, convErr := strconv.Atoi(m[2])
		if convErr != nil || n <= 0 {
			return "", 0, fmt.Errorf("gitlab tracker: %w: %q", ErrInvalidRef, ref)
		}
		return p, n, nil
	}
	if m := glNumOnlyRe.FindStringSubmatch(s); m != nil {
		p, pErr := validateGitLabProject(g.repo)
		if pErr != nil {
			return "", 0, fmt.Errorf("gitlab tracker: %w: issue number %q requires repo/project", ErrInvalidRef, ref)
		}
		n, convErr := strconv.Atoi(m[1])
		if convErr != nil || n <= 0 {
			return "", 0, fmt.Errorf("gitlab tracker: %w: %q", ErrInvalidRef, ref)
		}
		return p, n, nil
	}
	return "", 0, fmt.Errorf("gitlab tracker: %w: %q (expected group/project#42, GitLab URL, or #42 with repo configured)", ErrInvalidRef, ref)
}

func (g *GitLabTracker) doJSON(ctx context.Context, method, endpoint string, reqBody any, out any, op string) error {
	var bodyReader *bytes.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("gitlab %s: marshal request: %w", op, err)
		}
		bodyReader = bytes.NewReader(raw)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return fmt.Errorf("gitlab %s: build request: %w", op, err)
	}
	req.Header.Set("PRIVATE-TOKEN", g.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgentHeader)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := g.client.Do(req)
	if err != nil {
		return fmt.Errorf("gitlab %s: request failed: %w", op, err)
	}
	defer resp.Body.Close()

	data, err := readBoundedBody(resp.Body)
	if err != nil {
		return fmt.Errorf("gitlab %s: read response: %w", op, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return formatHTTPError("gitlab", op, resp.StatusCode, data)
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("gitlab %s: decode response: %w", op, err)
		}
	}
	return nil
}

type glAuthor struct {
	Username string `json:"username"`
	Name     string `json:"name"`
}

type glIssue struct {
	ID          int      `json:"id"`
	IID         int      `json:"iid"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	State       string   `json:"state"`
	WebURL      string   `json:"web_url"`
	Labels      []string `json:"labels"`
	Author      glAuthor `json:"author"`
	UpdatedAt   string   `json:"updated_at"`
}

type glNote struct {
	Body      string   `json:"body"`
	Author    glAuthor `json:"author"`
	System    bool     `json:"system"`
	CreatedAt string   `json:"created_at"`
}

func (g *GitLabTracker) toWorkItem(project string, iss glIssue, comments []WorkComment) WorkItem {
	author := strings.TrimSpace(iss.Author.Username)
	if author == "" {
		author = strings.TrimSpace(iss.Author.Name)
	}
	labels := make([]string, 0, len(iss.Labels))
	for _, l := range iss.Labels {
		if s := strings.TrimSpace(l); s != "" {
			labels = append(labels, s)
		}
	}
	return WorkItem{
		Tracker:   "gitlab",
		Ref:       fmt.Sprintf("%s#%d", project, iss.IID),
		ID:        strconv.Itoa(iss.IID),
		Title:     iss.Title,
		Body:      iss.Description,
		Author:    author,
		Labels:    labels,
		URL:       iss.WebURL,
		State:     iss.State,
		Comments:  comments,
		UpdatedAt: parseFlexibleTime(iss.UpdatedAt),
	}
}

// FetchItem fetches a single GitLab project issue and its user notes.
func (g *GitLabTracker) FetchItem(ctx context.Context, ref string) (*WorkItem, error) {
	if err := g.requireAuth(); err != nil {
		return nil, err
	}
	project, iid, err := g.parseRef(ref)
	if err != nil {
		return nil, err
	}
	encProject := url.PathEscape(project)
	issueURL := fmt.Sprintf("%s/projects/%s/issues/%d", g.apiBase, encProject, iid)

	var iss glIssue
	if err := g.doJSON(ctx, http.MethodGet, issueURL, nil, &iss, "fetch_issue"); err != nil {
		return nil, err
	}
	if iss.IID <= 0 {
		iss.IID = iid
	}

	notesURL := fmt.Sprintf("%s/projects/%s/issues/%d/notes?per_page=50&sort=asc", g.apiBase, encProject, iid)
	var rawNotes []glNote
	if err := g.doJSON(ctx, http.MethodGet, notesURL, nil, &rawNotes, "fetch_notes"); err != nil {
		return nil, err
	}
	comments := make([]WorkComment, 0, len(rawNotes))
	for _, n := range rawNotes {
		if n.System {
			continue
		}
		author := strings.TrimSpace(n.Author.Username)
		if author == "" {
			author = strings.TrimSpace(n.Author.Name)
		}
		comments = append(comments, WorkComment{
			Author:    author,
			Body:      n.Body,
			CreatedAt: parseFlexibleTime(n.CreatedAt),
		})
	}

	item := g.toWorkItem(project, iss, comments)
	return &item, nil
}

// ListLabeled lists opened GitLab issues matching label in the configured project.
func (g *GitLabTracker) ListLabeled(ctx context.Context, label string, limit int) ([]WorkItem, error) {
	if err := g.requireAuth(); err != nil {
		return nil, err
	}
	project, err := validateGitLabProject(g.repo)
	if err != nil {
		return nil, err
	}
	lim := normalizeLimit(limit)
	q := url.Values{}
	q.Set("state", "opened")
	q.Set("per_page", strconv.Itoa(lim))
	if strings.TrimSpace(label) != "" {
		q.Set("labels", strings.TrimSpace(label))
	}
	endpoint := fmt.Sprintf("%s/projects/%s/issues?%s", g.apiBase, url.PathEscape(project), q.Encode())

	var raw []glIssue
	if err := g.doJSON(ctx, http.MethodGet, endpoint, nil, &raw, "list_labeled"); err != nil {
		return nil, err
	}
	items := make([]WorkItem, 0, len(raw))
	for _, iss := range raw {
		items = append(items, g.toWorkItem(project, iss, nil))
		if len(items) >= lim {
			break
		}
	}
	return items, nil
}

// PostComment posts a note to a GitLab project issue.
func (g *GitLabTracker) PostComment(ctx context.Context, ref, body string) error {
	if err := g.requireAuth(); err != nil {
		return err
	}
	project, iid, err := g.parseRef(ref)
	if err != nil {
		return err
	}
	if strings.TrimSpace(body) == "" {
		return fmt.Errorf("gitlab post_comment: comment body must not be empty")
	}
	endpoint := fmt.Sprintf("%s/projects/%s/issues/%d/notes", g.apiBase, url.PathEscape(project), iid)
	payload := map[string]string{"body": body}
	return g.doJSON(ctx, http.MethodPost, endpoint, payload, nil, "post_comment")
}
