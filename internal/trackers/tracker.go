// Package trackers provides multi-tracker issue adapters (GitHub, GitLab,
// Linear, Jira) plus inbound Slack webhook/slash-command verification and
// OWASP ASI01 untrusted-content fencing.
package trackers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/policy"
	"github.com/unleashtheagents/uta/internal/redact"
)

const (
	defaultHTTPTimeout = 20 * time.Second
	maxResponseBytes   = 4 << 20 // 4 MiB
	defaultListLimit   = 20
	maxListLimit       = 100
	userAgentHeader    = "uta-trackers/1.0"
)

var (
	// ErrAuthMissing is returned when required tracker credentials or endpoint
	// configuration are missing or rejected with HTTP 401.
	ErrAuthMissing = errors.New("trackers: authentication credentials missing")

	// ErrUnsupportedTracker is returned by ResolveTracker for unknown names.
	ErrUnsupportedTracker = errors.New("trackers: unsupported tracker")

	// ErrInvalidRef is returned when a work item reference cannot be parsed
	// or contains unsafe characters.
	ErrInvalidRef = errors.New("trackers: invalid work item reference")

	// ErrNotFound is returned when the requested work item does not exist.
	ErrNotFound = errors.New("trackers: work item not found")
)

// WorkComment represents a single discussion comment or note on a WorkItem.
type WorkComment struct {
	Author    string    `json:"author,omitempty"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at,omitempty"`
}

// WorkItem is the normalized representation of an issue, ticket, or inbound
// command across supported trackers.
type WorkItem struct {
	Tracker   string        `json:"tracker"`
	Ref       string        `json:"ref"`
	ID        string        `json:"id"`
	Title     string        `json:"title"`
	Body      string        `json:"body"`
	Author    string        `json:"author,omitempty"`
	Labels    []string      `json:"labels,omitempty"`
	URL       string        `json:"url,omitempty"`
	State     string        `json:"state,omitempty"`
	Comments  []WorkComment `json:"comments,omitempty"`
	UpdatedAt time.Time     `json:"updated_at,omitempty"`
}

// Tracker is the common interface implemented by external issue-tracker adapters.
type Tracker interface {
	Name() string
	FetchItem(ctx context.Context, ref string) (*WorkItem, error)
	ListLabeled(ctx context.Context, label string, limit int) ([]WorkItem, error)
	PostComment(ctx context.Context, ref, body string) error
}

// TrackerConfig provides optional overrides for tracker construction. Unset
// fields fall back to each tracker's standard environment variables.
type TrackerConfig struct {
	// Repo scopes tracker operations: "owner/repo" for GitHub, "group/project"
	// or project ID for GitLab, team key for Linear, or project key for Jira.
	Repo string `json:"repo,omitempty" yaml:"repo,omitempty"`

	// BaseURL overrides the API endpoint (useful for self-hosted instances and
	// httptest.Server unit tests).
	BaseURL string `json:"base_url,omitempty" yaml:"base_url,omitempty"`

	// Token overrides the API token/key environment variable.
	Token string `json:"-" yaml:"-"`

	// Email overrides JIRA_EMAIL for Jira Basic authentication.
	Email string `json:"email,omitempty" yaml:"email,omitempty"`

	// HTTPClient overrides the default net/http client.
	HTTPClient *http.Client `json:"-" yaml:"-"`
}

// SupportedTrackers returns the canonical names accepted by ResolveTracker.
func SupportedTrackers() []string {
	return []string{"github", "gitlab", "linear", "jira"}
}

// ResolveTracker returns a Tracker implementation for name using cfg.
func ResolveTracker(name string, cfg TrackerConfig) (Tracker, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "github", "gh":
		return NewGitHubTracker(cfg), nil
	case "gitlab", "gl":
		return NewGitLabTracker(cfg), nil
	case "linear":
		return NewLinearTracker(cfg), nil
	case "jira":
		return NewJiraTracker(cfg), nil
	default:
		return nil, fmt.Errorf("%w: %q (supported: %s)", ErrUnsupportedTracker, name, strings.Join(SupportedTrackers(), ", "))
	}
}

// FormatUntrustedWorkItem renders a WorkItem's untrusted fields into a
// deterministic plain-text block suitable for prompt-injection scanning or
// OWASP ASI01 fencing.
func FormatUntrustedWorkItem(item *WorkItem) string {
	if item == nil {
		return ""
	}
	var b strings.Builder
	tracker := strings.TrimSpace(item.Tracker)
	if tracker == "" {
		tracker = "unknown"
	}
	ref := strings.TrimSpace(item.Ref)
	if ref == "" {
		ref = strings.TrimSpace(item.ID)
	}
	fmt.Fprintf(&b, "Tracker: %s\n", tracker)
	if ref != "" {
		fmt.Fprintf(&b, "Ref: %s\n", ref)
	}
	if strings.TrimSpace(item.ID) != "" && item.ID != ref {
		fmt.Fprintf(&b, "ID: %s\n", strings.TrimSpace(item.ID))
	}
	if strings.TrimSpace(item.State) != "" {
		fmt.Fprintf(&b, "State: %s\n", strings.TrimSpace(item.State))
	}
	if strings.TrimSpace(item.URL) != "" {
		fmt.Fprintf(&b, "URL: %s\n", strings.TrimSpace(item.URL))
	}
	if strings.TrimSpace(item.Author) != "" {
		fmt.Fprintf(&b, "Author: %s\n", strings.TrimSpace(item.Author))
	}
	if len(item.Labels) > 0 {
		clean := make([]string, 0, len(item.Labels))
		for _, l := range item.Labels {
			if s := strings.TrimSpace(l); s != "" {
				clean = append(clean, s)
			}
		}
		if len(clean) > 0 {
			fmt.Fprintf(&b, "Labels: %s\n", strings.Join(clean, ", "))
		}
	}
	if !item.UpdatedAt.IsZero() {
		fmt.Fprintf(&b, "UpdatedAt: %s\n", item.UpdatedAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(&b, "Title: %s\n", strings.TrimSpace(item.Title))
	b.WriteString("\nBody:\n")
	if strings.TrimSpace(item.Body) == "" {
		b.WriteString("(empty)\n")
	} else {
		b.WriteString(strings.TrimSpace(item.Body) + "\n")
	}
	if len(item.Comments) > 0 {
		b.WriteString("\nComments:\n")
		for _, c := range item.Comments {
			author := strings.TrimSpace(c.Author)
			if author == "" {
				author = "unknown"
			}
			if !c.CreatedAt.IsZero() {
				fmt.Fprintf(&b, "- @%s (%s): %s\n", author, c.CreatedAt.UTC().Format(time.RFC3339), strings.TrimSpace(c.Body))
			} else {
				fmt.Fprintf(&b, "- @%s: %s\n", author, strings.TrimSpace(c.Body))
			}
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// FenceWorkItem scrubs secret-shaped strings from item using internal/redact
// and wraps all untrusted ticket title/body/comments with
// policy.FenceUntrusted("tracker:"+item.Tracker, ...) to mitigate OWASP ASI01
// prompt injection.
func FenceWorkItem(item *WorkItem) string {
	trackerName := "unknown"
	if item != nil && strings.TrimSpace(item.Tracker) != "" {
		trackerName = strings.ToLower(strings.TrimSpace(item.Tracker))
	}
	raw := FormatUntrustedWorkItem(item)
	redacted, _ := redact.String(raw)
	return policy.FenceUntrusted("tracker:"+trackerName, redacted)
}

// DetectWorkItemInjection scans an untrusted WorkItem for high-confidence
// OWASP ASI01 prompt-injection patterns.
func DetectWorkItemInjection(item *WorkItem) (bool, string) {
	if item == nil {
		return false, ""
	}
	return policy.DetectPromptInjection(FormatUntrustedWorkItem(item))
}

func httpClientOrDefault(c *http.Client) *http.Client {
	if c != nil {
		return c
	}
	return &http.Client{Timeout: defaultHTTPTimeout}
}

func normalizeLimit(limit int) int {
	if limit <= 0 {
		return defaultListLimit
	}
	if limit > maxListLimit {
		return maxListLimit
	}
	return limit
}

func readBoundedBody(r io.Reader) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	limited := io.LimitReader(r, maxResponseBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxResponseBytes {
		return nil, fmt.Errorf("response body exceeded %d bytes", maxResponseBytes)
	}
	return data, nil
}

func formatHTTPError(tracker, op string, status int, body []byte) error {
	snippet := strings.TrimSpace(string(body))
	if len(snippet) > 256 {
		snippet = snippet[:256] + "..."
	}
	snippet, _ = redact.String(snippet)
	switch status {
	case http.StatusUnauthorized:
		if snippet != "" {
			return fmt.Errorf("%s %s: %w (HTTP 401: %s)", tracker, op, ErrAuthMissing, snippet)
		}
		return fmt.Errorf("%s %s: %w (HTTP 401)", tracker, op, ErrAuthMissing)
	case http.StatusNotFound:
		if snippet != "" {
			return fmt.Errorf("%s %s: %w (HTTP 404: %s)", tracker, op, ErrNotFound, snippet)
		}
		return fmt.Errorf("%s %s: %w (HTTP 404)", tracker, op, ErrNotFound)
	default:
		if snippet != "" {
			return fmt.Errorf("%s %s: HTTP %d: %s", tracker, op, status, snippet)
		}
		return fmt.Errorf("%s %s: HTTP %d", tracker, op, status)
	}
}

func parseFlexibleTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.000-0700",
		"2006-01-02T15:04:05-0700",
		"2006-01-02T15:04:05.000Z",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func hasUnsafePathSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return true
	}
	return strings.Contains(s, "..") || strings.ContainsAny(s, " \t\r\n?#\\")
}
