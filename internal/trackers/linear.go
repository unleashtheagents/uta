package trackers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
)

const defaultLinearAPIURL = "https://api.linear.app/graphql"

var (
	linearURLRe   = regexp.MustCompile(`^https?://[^/]+/[^/]+/issue/([A-Za-z][A-Za-z0-9_]*-[1-9][0-9]*)(?:[/?#].*)?$`)
	linearIdentRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*-[1-9][0-9]*$`)
	linearUUIDRe  = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

// LinearTracker implements Tracker using the Linear GraphQL API.
type LinearTracker struct {
	team   string
	apiURL string
	apiKey string
	client *http.Client
}

// NewLinearTracker constructs a Linear GraphQL tracker adapter.
func NewLinearTracker(cfg TrackerConfig) *LinearTracker {
	apiURL := strings.TrimSpace(cfg.BaseURL)
	if apiURL == "" {
		apiURL = strings.TrimSpace(os.Getenv("LINEAR_API_URL"))
	}
	if apiURL == "" {
		apiURL = defaultLinearAPIURL
	}
	apiKey := strings.TrimSpace(cfg.Token)
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("LINEAR_API_KEY"))
	}
	return &LinearTracker{
		team:   strings.TrimSpace(cfg.Repo),
		apiURL: apiURL,
		apiKey: apiKey,
		client: httpClientOrDefault(cfg.HTTPClient),
	}
}

func (l *LinearTracker) Name() string { return "linear" }

func (l *LinearTracker) requireAuth() error {
	if l.apiKey == "" {
		return fmt.Errorf("linear tracker: %w: set LINEAR_API_KEY", ErrAuthMissing)
	}
	return nil
}

func parseLinearRef(ref string) (string, error) {
	s := strings.TrimSpace(ref)
	if s == "" {
		return "", fmt.Errorf("linear tracker: %w: empty reference", ErrInvalidRef)
	}
	if m := linearURLRe.FindStringSubmatch(s); m != nil {
		return strings.ToUpper(m[1]), nil
	}
	if linearIdentRe.MatchString(s) {
		return strings.ToUpper(s), nil
	}
	if linearUUIDRe.MatchString(s) {
		return s, nil
	}
	return "", fmt.Errorf("linear tracker: %w: %q (expected identifier like ENG-123, UUID, or Linear issue URL)", ErrInvalidRef, ref)
}

type linearGraphQLRequest struct {
	Query     string         `json:"query"`
	Variables map[string]any `json:"variables,omitempty"`
}

type linearGraphQLError struct {
	Message string `json:"message"`
}

type linearGraphQLResponse struct {
	Data   json.RawMessage      `json:"data"`
	Errors []linearGraphQLError `json:"errors"`
}

func (l *LinearTracker) doGraphQL(ctx context.Context, query string, vars map[string]any, out any, op string) error {
	rawReq, err := json.Marshal(linearGraphQLRequest{Query: query, Variables: vars})
	if err != nil {
		return fmt.Errorf("linear %s: marshal request: %w", op, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.apiURL, bytes.NewReader(rawReq))
	if err != nil {
		return fmt.Errorf("linear %s: build request: %w", op, err)
	}
	req.Header.Set("Authorization", l.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgentHeader)

	resp, err := l.client.Do(req)
	if err != nil {
		return fmt.Errorf("linear %s: request failed: %w", op, err)
	}
	defer resp.Body.Close()

	data, err := readBoundedBody(resp.Body)
	if err != nil {
		return fmt.Errorf("linear %s: read response: %w", op, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return formatHTTPError("linear", op, resp.StatusCode, data)
	}

	var envelope linearGraphQLResponse
	if err := json.Unmarshal(data, &envelope); err != nil {
		return fmt.Errorf("linear %s: decode response: %w", op, err)
	}
	if len(envelope.Errors) > 0 {
		msgs := make([]string, 0, len(envelope.Errors))
		for _, e := range envelope.Errors {
			if m := strings.TrimSpace(e.Message); m != "" {
				msgs = append(msgs, m)
			}
		}
		joined := strings.Join(msgs, "; ")
		if strings.Contains(strings.ToLower(joined), "not found") {
			return fmt.Errorf("linear %s: %w: %s", op, ErrNotFound, joined)
		}
		return fmt.Errorf("linear %s: graphql error: %s", op, joined)
	}
	if out != nil && len(bytes.TrimSpace(envelope.Data)) > 0 {
		if err := json.Unmarshal(envelope.Data, out); err != nil {
			return fmt.Errorf("linear %s: decode data: %w", op, err)
		}
	}
	return nil
}

type linearIssueNode struct {
	ID          string `json:"id"`
	Identifier  string `json:"identifier"`
	Title       string `json:"title"`
	Description string `json:"description"`
	URL         string `json:"url"`
	UpdatedAt   string `json:"updatedAt"`
	State       *struct {
		Name string `json:"name"`
	} `json:"state"`
	Creator *struct {
		Name  string `json:"name"`
		Email string `json:"email"`
	} `json:"creator"`
	Labels *struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
	Comments *struct {
		Nodes []struct {
			Body      string `json:"body"`
			CreatedAt string `json:"createdAt"`
			User      *struct {
				Name string `json:"name"`
			} `json:"user"`
		} `json:"nodes"`
	} `json:"comments"`
}

func linearNodeToWorkItem(n linearIssueNode) WorkItem {
	ref := strings.TrimSpace(n.Identifier)
	if ref == "" {
		ref = strings.TrimSpace(n.ID)
	}
	var author string
	if n.Creator != nil {
		author = strings.TrimSpace(n.Creator.Name)
		if author == "" {
			author = strings.TrimSpace(n.Creator.Email)
		}
	}
	var state string
	if n.State != nil {
		state = strings.TrimSpace(n.State.Name)
	}
	var labels []string
	if n.Labels != nil {
		labels = make([]string, 0, len(n.Labels.Nodes))
		for _, lb := range n.Labels.Nodes {
			if name := strings.TrimSpace(lb.Name); name != "" {
				labels = append(labels, name)
			}
		}
	}
	var comments []WorkComment
	if n.Comments != nil {
		comments = make([]WorkComment, 0, len(n.Comments.Nodes))
		for _, c := range n.Comments.Nodes {
			cAuthor := ""
			if c.User != nil {
				cAuthor = strings.TrimSpace(c.User.Name)
			}
			comments = append(comments, WorkComment{
				Author:    cAuthor,
				Body:      c.Body,
				CreatedAt: parseFlexibleTime(c.CreatedAt),
			})
		}
	}
	return WorkItem{
		Tracker:   "linear",
		Ref:       ref,
		ID:        strings.TrimSpace(n.ID),
		Title:     n.Title,
		Body:      n.Description,
		Author:    author,
		Labels:    labels,
		URL:       n.URL,
		State:     state,
		Comments:  comments,
		UpdatedAt: parseFlexibleTime(n.UpdatedAt),
	}
}

const linearFetchIssueQuery = `query Issue($id: String!) {
  issue(id: $id) {
    id
    identifier
    title
    description
    url
    updatedAt
    state { name }
    creator { name email }
    labels { nodes { name } }
    comments(first: 50) {
      nodes {
        body
        createdAt
        user { name }
      }
    }
  }
}`

// FetchItem fetches a Linear issue by identifier (e.g. ENG-123), UUID, or URL.
func (l *LinearTracker) FetchItem(ctx context.Context, ref string) (*WorkItem, error) {
	if err := l.requireAuth(); err != nil {
		return nil, err
	}
	id, err := parseLinearRef(ref)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Issue *linearIssueNode `json:"issue"`
	}
	if err := l.doGraphQL(ctx, linearFetchIssueQuery, map[string]any{"id": id}, &resp, "fetch_issue"); err != nil {
		return nil, err
	}
	if resp.Issue == nil {
		return nil, fmt.Errorf("linear fetch_issue: %w: %s", ErrNotFound, id)
	}
	item := linearNodeToWorkItem(*resp.Issue)
	return &item, nil
}

const linearListLabeledQuery = `query LabeledIssues($first: Int!, $filter: IssueFilter) {
  issues(first: $first, filter: $filter) {
    nodes {
      id
      identifier
      title
      description
      url
      updatedAt
      state { name }
      creator { name email }
      labels { nodes { name } }
    }
  }
}`

// ListLabeled lists active Linear issues matching label (and optional team key).
func (l *LinearTracker) ListLabeled(ctx context.Context, label string, limit int) ([]WorkItem, error) {
	if err := l.requireAuth(); err != nil {
		return nil, err
	}
	lim := normalizeLimit(limit)
	filter := map[string]any{
		"state": map[string]any{
			"type": map[string]any{
				"nin": []string{"completed", "canceled"},
			},
		},
	}
	if strings.TrimSpace(label) != "" {
		filter["labels"] = map[string]any{
			"name": map[string]any{
				"eqIgnoreCase": strings.TrimSpace(label),
			},
		}
	}
	if l.team != "" {
		filter["team"] = map[string]any{
			"key": map[string]any{
				"eqIgnoreCase": l.team,
			},
		}
	}

	var resp struct {
		Issues struct {
			Nodes []linearIssueNode `json:"nodes"`
		} `json:"issues"`
	}
	vars := map[string]any{
		"first":  lim,
		"filter": filter,
	}
	if err := l.doGraphQL(ctx, linearListLabeledQuery, vars, &resp, "list_labeled"); err != nil {
		return nil, err
	}
	items := make([]WorkItem, 0, len(resp.Issues.Nodes))
	for _, n := range resp.Issues.Nodes {
		items = append(items, linearNodeToWorkItem(n))
		if len(items) >= lim {
			break
		}
	}
	return items, nil
}

const linearResolveIDQuery = `query ResolveIssueID($id: String!) {
  issue(id: $id) { id }
}`

const linearCommentMutation = `mutation CreateComment($issueId: String!, $body: String!) {
  commentCreate(input: { issueId: $issueId, body: $body }) {
    success
  }
}`

// PostComment creates a comment on a Linear issue. If ref is an identifier such
// as ENG-123, its UUID is resolved automatically before calling commentCreate.
func (l *LinearTracker) PostComment(ctx context.Context, ref, body string) error {
	if err := l.requireAuth(); err != nil {
		return err
	}
	id, err := parseLinearRef(ref)
	if err != nil {
		return err
	}
	if strings.TrimSpace(body) == "" {
		return fmt.Errorf("linear post_comment: comment body must not be empty")
	}

	issueUUID := id
	if !linearUUIDRe.MatchString(id) {
		var resolved struct {
			Issue *struct {
				ID string `json:"id"`
			} `json:"issue"`
		}
		if err := l.doGraphQL(ctx, linearResolveIDQuery, map[string]any{"id": id}, &resolved, "resolve_issue_id"); err != nil {
			return err
		}
		if resolved.Issue == nil || strings.TrimSpace(resolved.Issue.ID) == "" {
			return fmt.Errorf("linear post_comment: %w: %s", ErrNotFound, id)
		}
		issueUUID = resolved.Issue.ID
	}

	var resp struct {
		CommentCreate struct {
			Success bool `json:"success"`
		} `json:"commentCreate"`
	}
	vars := map[string]any{
		"issueId": issueUUID,
		"body":    body,
	}
	if err := l.doGraphQL(ctx, linearCommentMutation, vars, &resp, "post_comment"); err != nil {
		return err
	}
	if !resp.CommentCreate.Success {
		return fmt.Errorf("linear post_comment: commentCreate returned success=false")
	}
	return nil
}
