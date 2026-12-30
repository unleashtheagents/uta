package trackers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
)

var (
	jiraKeyRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*-[1-9][0-9]*$`)
	jiraURLRe = regexp.MustCompile(`^https?://[^/]+/browse/([A-Za-z][A-Za-z0-9_]*-[1-9][0-9]*)(?:[/?#].*)?$`)
)

// JiraTracker implements Tracker using the Jira Cloud/Server REST API v3 with
// HTTP Basic authentication and Atlassian Document Format (ADF) conversion.
type JiraTracker struct {
	project string
	baseURL string
	email   string
	token   string
	client  *http.Client
}

// NewJiraTracker constructs a Jira REST API v3 tracker adapter.
func NewJiraTracker(cfg TrackerConfig) *JiraTracker {
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = strings.TrimSpace(os.Getenv("JIRA_BASE_URL"))
	}
	email := strings.TrimSpace(cfg.Email)
	if email == "" {
		email = strings.TrimSpace(os.Getenv("JIRA_EMAIL"))
	}
	token := strings.TrimSpace(cfg.Token)
	if token == "" {
		token = strings.TrimSpace(os.Getenv("JIRA_API_TOKEN"))
	}
	return &JiraTracker{
		project: strings.TrimSpace(cfg.Repo),
		baseURL: strings.TrimRight(baseURL, "/"),
		email:   email,
		token:   token,
		client:  httpClientOrDefault(cfg.HTTPClient),
	}
}

func (j *JiraTracker) Name() string { return "jira" }

func (j *JiraTracker) requireAuth() error {
	var missing []string
	if j.baseURL == "" {
		missing = append(missing, "JIRA_BASE_URL")
	}
	if j.email == "" {
		missing = append(missing, "JIRA_EMAIL")
	}
	if j.token == "" {
		missing = append(missing, "JIRA_API_TOKEN")
	}
	if len(missing) > 0 {
		return fmt.Errorf("jira tracker: %w: set %s", ErrAuthMissing, strings.Join(missing, ", "))
	}
	return nil
}

func parseJiraRef(ref string) (string, error) {
	s := strings.TrimSpace(ref)
	if s == "" {
		return "", fmt.Errorf("jira tracker: %w: empty reference", ErrInvalidRef)
	}
	if m := jiraURLRe.FindStringSubmatch(s); m != nil {
		return strings.ToUpper(m[1]), nil
	}
	if jiraKeyRe.MatchString(s) {
		return strings.ToUpper(s), nil
	}
	return "", fmt.Errorf("jira tracker: %w: %q (expected key like PROJ-123 or Jira browse URL)", ErrInvalidRef, ref)
}

func (j *JiraTracker) doJSON(ctx context.Context, method, endpoint string, reqBody any, out any, op string) error {
	var bodyReader *bytes.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("jira %s: marshal request: %w", op, err)
		}
		bodyReader = bytes.NewReader(raw)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
	if err != nil {
		return fmt.Errorf("jira %s: build request: %w", op, err)
	}
	creds := base64.StdEncoding.EncodeToString([]byte(j.email + ":" + j.token))
	req.Header.Set("Authorization", "Basic "+creds)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgentHeader)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := j.client.Do(req)
	if err != nil {
		return fmt.Errorf("jira %s: request failed: %w", op, err)
	}
	defer resp.Body.Close()

	data, err := readBoundedBody(resp.Body)
	if err != nil {
		return fmt.Errorf("jira %s: read response: %w", op, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return formatHTTPError("jira", op, resp.StatusCode, data)
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("jira %s: decode response: %w", op, err)
		}
	}
	return nil
}

type jiraUser struct {
	DisplayName  string `json:"displayName"`
	EmailAddress string `json:"emailAddress"`
}

type jiraComment struct {
	Author  *jiraUser       `json:"author"`
	Body    json.RawMessage `json:"body"`
	Created string          `json:"created"`
}

type jiraIssue struct {
	ID     string `json:"id"`
	Key    string `json:"key"`
	Fields struct {
		Summary     string          `json:"summary"`
		Description json.RawMessage `json:"description"`
		Labels      []string        `json:"labels"`
		Updated     string          `json:"updated"`
		Status      *struct {
			Name string `json:"name"`
		} `json:"status"`
		Reporter *jiraUser `json:"reporter"`
		Comment  *struct {
			Comments []jiraComment `json:"comments"`
		} `json:"comment"`
	} `json:"fields"`
}

func (j *JiraTracker) toWorkItem(iss jiraIssue) WorkItem {
	var author string
	if iss.Fields.Reporter != nil {
		author = strings.TrimSpace(iss.Fields.Reporter.DisplayName)
		if author == "" {
			author = strings.TrimSpace(iss.Fields.Reporter.EmailAddress)
		}
	}
	var state string
	if iss.Fields.Status != nil {
		state = strings.TrimSpace(iss.Fields.Status.Name)
	}
	var comments []WorkComment
	if iss.Fields.Comment != nil {
		comments = make([]WorkComment, 0, len(iss.Fields.Comment.Comments))
		for _, c := range iss.Fields.Comment.Comments {
			cAuthor := ""
			if c.Author != nil {
				cAuthor = strings.TrimSpace(c.Author.DisplayName)
				if cAuthor == "" {
					cAuthor = strings.TrimSpace(c.Author.EmailAddress)
				}
			}
			comments = append(comments, WorkComment{
				Author:    cAuthor,
				Body:      ExtractADFText(c.Body),
				CreatedAt: parseFlexibleTime(c.Created),
			})
		}
	}
	id := strings.TrimSpace(iss.ID)
	if id == "" {
		id = iss.Key
	}
	return WorkItem{
		Tracker:   "jira",
		Ref:       iss.Key,
		ID:        id,
		Title:     iss.Fields.Summary,
		Body:      ExtractADFText(iss.Fields.Description),
		Author:    author,
		Labels:    iss.Fields.Labels,
		URL:       fmt.Sprintf("%s/browse/%s", j.baseURL, iss.Key),
		State:     state,
		Comments:  comments,
		UpdatedAt: parseFlexibleTime(iss.Fields.Updated),
	}
}

// FetchItem fetches a Jira issue by key (e.g. PROJ-123) or browse URL and
// extracts plain text from its ADF description and comments.
func (j *JiraTracker) FetchItem(ctx context.Context, ref string) (*WorkItem, error) {
	if err := j.requireAuth(); err != nil {
		return nil, err
	}
	key, err := parseJiraRef(ref)
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s/rest/api/3/issue/%s?fields=summary,description,labels,status,reporter,updated,comment",
		j.baseURL, url.PathEscape(key))

	var iss jiraIssue
	if err := j.doJSON(ctx, http.MethodGet, endpoint, nil, &iss, "fetch_issue"); err != nil {
		return nil, err
	}
	if iss.Key == "" {
		iss.Key = key
	}
	item := j.toWorkItem(iss)
	return &item, nil
}

func escapeJQLString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}

// ListLabeled queries Jira REST v3 JQL search for unfinished issues with label.
func (j *JiraTracker) ListLabeled(ctx context.Context, label string, limit int) ([]WorkItem, error) {
	if err := j.requireAuth(); err != nil {
		return nil, err
	}
	lim := normalizeLimit(limit)
	var clauses []string
	if j.project != "" {
		clauses = append(clauses, fmt.Sprintf(`project = "%s"`, escapeJQLString(j.project)))
	}
	if strings.TrimSpace(label) != "" {
		clauses = append(clauses, fmt.Sprintf(`labels = "%s"`, escapeJQLString(strings.TrimSpace(label))))
	}
	clauses = append(clauses, `statusCategory != Done`)
	jql := strings.Join(clauses, " AND ") + " ORDER BY updated DESC"

	q := url.Values{}
	q.Set("jql", jql)
	q.Set("maxResults", strconv.Itoa(lim))
	q.Set("fields", "summary,description,labels,status,reporter,updated")
	endpoint := fmt.Sprintf("%s/rest/api/3/search?%s", j.baseURL, q.Encode())

	var resp struct {
		Issues []jiraIssue `json:"issues"`
	}
	if err := j.doJSON(ctx, http.MethodGet, endpoint, nil, &resp, "list_labeled"); err != nil {
		return nil, err
	}
	items := make([]WorkItem, 0, len(resp.Issues))
	for _, iss := range resp.Issues {
		items = append(items, j.toWorkItem(iss))
		if len(items) >= lim {
			break
		}
	}
	return items, nil
}

// PostComment posts a Jira REST v3 comment encoded in Atlassian Document Format.
func (j *JiraTracker) PostComment(ctx context.Context, ref, body string) error {
	if err := j.requireAuth(); err != nil {
		return err
	}
	key, err := parseJiraRef(ref)
	if err != nil {
		return err
	}
	if strings.TrimSpace(body) == "" {
		return fmt.Errorf("jira post_comment: comment body must not be empty")
	}
	endpoint := fmt.Sprintf("%s/rest/api/3/issue/%s/comment", j.baseURL, url.PathEscape(key))
	payload := map[string]any{
		"body": BuildADFDocument(body),
	}
	return j.doJSON(ctx, http.MethodPost, endpoint, payload, nil, "post_comment")
}

// adfNode models an Atlassian Document Format node for recursive extraction.
type adfNode struct {
	Type    string         `json:"type"`
	Text    string         `json:"text"`
	Attrs   map[string]any `json:"attrs"`
	Content []adfNode      `json:"content"`
}

// ExtractADFText extracts readable plain text from either a Jira REST v3
// Atlassian Document Format (ADF) JSON object or a legacy plain JSON string.
func ExtractADFText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return strings.TrimSpace(s)
		}
		return ""
	}
	var root adfNode
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return ""
	}
	var b strings.Builder
	writeADFNode(&b, root)
	return strings.TrimSpace(b.String())
}

func writeADFNode(b *strings.Builder, n adfNode) {
	switch n.Type {
	case "text":
		b.WriteString(n.Text)
	case "hardBreak":
		b.WriteByte('\n')
	case "mention":
		if text, ok := n.Attrs["text"].(string); ok && text != "" {
			b.WriteString(text)
		}
	case "inlineCard", "blockCard":
		if u, ok := n.Attrs["url"].(string); ok && u != "" {
			b.WriteString(u)
		}
	case "emoji":
		if text, ok := n.Attrs["text"].(string); ok && text != "" {
			b.WriteString(text)
		} else if sn, ok := n.Attrs["shortName"].(string); ok && sn != "" {
			b.WriteString(sn)
		}
	case "codeBlock":
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
			b.WriteByte('\n')
		}
		for _, child := range n.Content {
			writeADFNode(b, child)
		}
		b.WriteByte('\n')
	case "listItem":
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
			b.WriteByte('\n')
		}
		b.WriteString("- ")
		for _, child := range n.Content {
			writeADFNode(b, child)
		}
		if !strings.HasSuffix(b.String(), "\n") {
			b.WriteByte('\n')
		}
	case "paragraph", "heading", "blockquote":
		for _, child := range n.Content {
			writeADFNode(b, child)
		}
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
			b.WriteByte('\n')
		}
	default:
		for _, child := range n.Content {
			writeADFNode(b, child)
		}
	}
}

// BuildADFDocument constructs a valid Jira REST v3 Atlassian Document Format
// payload from plain text, splitting blank-line-separated paragraphs.
func BuildADFDocument(text string) map[string]any {
	blocks := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n\n")
	content := make([]map[string]any, 0, len(blocks))
	for _, blk := range blocks {
		blk = strings.TrimSpace(blk)
		if blk == "" {
			continue
		}
		content = append(content, map[string]any{
			"type": "paragraph",
			"content": []map[string]any{
				{"type": "text", "text": blk},
			},
		})
	}
	if len(content) == 0 {
		content = append(content, map[string]any{
			"type": "paragraph",
			"content": []map[string]any{
				{"type": "text", "text": text},
			},
		})
	}
	return map[string]any{
		"type":    "doc",
		"version": 1,
		"content": content,
	}
}
