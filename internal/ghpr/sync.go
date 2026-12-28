package ghpr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

const reviewThreadsMaxPages = 20

const reviewThreadsQuery = `query($owner: String!, $repo: String!, $number: Int!, $after: String) {
  repository(owner: $owner, name: $repo) {
    pullRequest(number: $number) {
      reviewThreads(first: 100, after: $after) {
        pageInfo {
          hasNextPage
          endCursor
        }
        nodes {
          id
          isResolved
          isOutdated
          path
          line
          startLine
          originalLine
          comments(first: 50) {
            nodes {
              id
              databaseId
              body
              diffHunk
              createdAt
              url
              author {
                login
              }
            }
          }
        }
      }
    }
  }
}`

const replyThreadMutation = `mutation($threadId: ID!, $body: String!) {
  addPullRequestReviewThreadReply(input: {pullRequestReviewThreadId: $threadId, body: $body}) {
    comment {
      id
      url
    }
  }
}`

// GeneralThreadPath is the group key used for review threads that have no file
// path attached.
const GeneralThreadPath = "(general)"

// ReviewComment is one comment inside a pull request review thread.
type ReviewComment struct {
	ID         string `json:"id"`
	DatabaseID int64  `json:"databaseId,omitempty"`
	Author     string `json:"author"`
	Body       string `json:"body"`
	DiffHunk   string `json:"diffHunk,omitempty"`
	CreatedAt  string `json:"createdAt,omitempty"`
	URL        string `json:"url,omitempty"`
}

// ReviewThread is an unresolved pull request review thread anchored to a file.
type ReviewThread struct {
	ID           string          `json:"id"`
	Path         string          `json:"path"`
	Line         int             `json:"line"`
	StartLine    int             `json:"startLine,omitempty"`
	OriginalLine int             `json:"originalLine,omitempty"`
	DiffHunk     string          `json:"diffHunk,omitempty"`
	IsOutdated   bool            `json:"isOutdated,omitempty"`
	Reviewer     string          `json:"reviewer"`
	Body         string          `json:"body"`
	Comments     []ReviewComment `json:"comments,omitempty"`
}

// FileThreadGroup groups unresolved review threads targeting the same file.
type FileThreadGroup struct {
	Path    string         `json:"path"`
	Threads []ReviewThread `json:"threads"`
}

type gqlError struct {
	Message string `json:"message"`
}

type gqlAuthor struct {
	Login string `json:"login"`
}

type gqlCommentNode struct {
	ID         string     `json:"id"`
	DatabaseID int64      `json:"databaseId"`
	Body       string     `json:"body"`
	DiffHunk   string     `json:"diffHunk"`
	CreatedAt  string     `json:"createdAt"`
	URL        string     `json:"url"`
	Author     *gqlAuthor `json:"author"`
}

type gqlCommentList struct {
	Nodes []gqlCommentNode `json:"nodes"`
}

type gqlThreadNode struct {
	ID           string         `json:"id"`
	IsResolved   bool           `json:"isResolved"`
	IsOutdated   bool           `json:"isOutdated"`
	Path         string         `json:"path"`
	Line         *int           `json:"line"`
	StartLine    *int           `json:"startLine"`
	OriginalLine *int           `json:"originalLine"`
	DiffHunk     string         `json:"diffHunk"`
	Comments     gqlCommentList `json:"comments"`
}

type gqlPageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

type gqlThreadConn struct {
	PageInfo gqlPageInfo     `json:"pageInfo"`
	Nodes    []gqlThreadNode `json:"nodes"`
}

type gqlPRNode struct {
	ReviewThreads gqlThreadConn `json:"reviewThreads"`
}

type gqlRepoNode struct {
	PullRequest *gqlPRNode `json:"pullRequest"`
}

type gqlThreadsData struct {
	Repository *gqlRepoNode `json:"repository"`
}

type gqlThreadsResp struct {
	Data   gqlThreadsData `json:"data"`
	Errors []gqlError     `json:"errors"`
}

type gqlReplyComment struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

type gqlReplyPayload struct {
	Comment *gqlReplyComment `json:"comment"`
}

type gqlReplyData struct {
	AddPullRequestReviewThreadReply *gqlReplyPayload `json:"addPullRequestReviewThreadReply"`
}

type gqlReplyResp struct {
	Data   gqlReplyData `json:"data"`
	Errors []gqlError   `json:"errors"`
}

// ParsePRRepo extracts the host, owner, and repository name from a pull request
// URL such as "https://github.com/owner/repo/pull/142".
func ParsePRRepo(prURL string) (host, owner, repo string, ok bool) {
	u, err := url.Parse(strings.TrimSpace(prURL))
	if err != nil || u.Host == "" {
		return "", "", "", false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 4 || parts[0] == "" || parts[1] == "" || parts[2] != "pull" {
		return "", "", "", false
	}
	if _, err := strconv.Atoi(parts[3]); err != nil {
		return "", "", "", false
	}
	return u.Host, parts[0], parts[1], true
}

// ReviewThreads fetches all unresolved review threads for pull request number
// in the repository of c.Dir, using gh's {owner}/{repo} placeholders.
func (c *Client) ReviewThreads(ctx context.Context, number int) ([]ReviewThread, error) {
	if number <= 0 {
		return nil, fmt.Errorf("invalid pull request number %d", number)
	}
	return c.reviewThreads(ctx, "", "{owner}", "{repo}", number)
}

// ReviewThreadsForPR fetches all unresolved review threads for pr, extracting
// owner/repo (and enterprise host when applicable) from pr.URL when available.
func (c *Client) ReviewThreadsForPR(ctx context.Context, pr *PR) ([]ReviewThread, error) {
	if pr == nil {
		return nil, errors.New("nil pull request")
	}
	if pr.Number <= 0 {
		return nil, fmt.Errorf("invalid pull request number %d", pr.Number)
	}
	host, owner, repo, ok := ParsePRRepo(pr.URL)
	if !ok {
		owner, repo = "{owner}", "{repo}"
	}
	return c.reviewThreads(ctx, host, owner, repo, pr.Number)
}

func (c *Client) reviewThreads(ctx context.Context, host, owner, repo string, number int) ([]ReviewThread, error) {
	var threads []ReviewThread
	after := ""
	for page := 0; page < reviewThreadsMaxPages; page++ {
		args := []string{"api", "graphql"}
		if host != "" && !strings.EqualFold(host, "github.com") {
			args = append(args, "--hostname", host)
		}
		args = append(args,
			"-F", "owner="+owner,
			"-F", "repo="+repo,
			"-F", fmt.Sprintf("number=%d", number),
		)
		if after != "" {
			args = append(args, "-F", "after="+after)
		}
		args = append(args, "-f", "query="+reviewThreadsQuery)

		out, err := c.run(ctx, args...)
		if err != nil {
			return nil, fmt.Errorf("gh api graphql: %w", err)
		}
		var resp gqlThreadsResp
		if err := json.Unmarshal(out, &resp); err != nil {
			return nil, fmt.Errorf("gh api graphql: unexpected output: %w", err)
		}
		if len(resp.Errors) > 0 {
			return nil, fmt.Errorf("gh api graphql: %s", resp.Errors[0].Message)
		}
		if resp.Data.Repository == nil || resp.Data.Repository.PullRequest == nil {
			return nil, fmt.Errorf("gh api graphql: pull request #%d not found", number)
		}

		conn := resp.Data.Repository.PullRequest.ReviewThreads
		for _, node := range conn.Nodes {
			if node.IsResolved {
				continue
			}
			t, ok := convertThreadNode(node)
			if ok {
				threads = append(threads, t)
			}
		}

		if !conn.PageInfo.HasNextPage || conn.PageInfo.EndCursor == "" || conn.PageInfo.EndCursor == after {
			break
		}
		after = conn.PageInfo.EndCursor
	}

	sortThreads(threads)
	return threads, nil
}

func convertThreadNode(node gqlThreadNode) (ReviewThread, bool) {
	comments := make([]ReviewComment, 0, len(node.Comments.Nodes))
	for _, cn := range node.Comments.Nodes {
		author := "ghost"
		if cn.Author != nil && strings.TrimSpace(cn.Author.Login) != "" {
			author = strings.TrimSpace(cn.Author.Login)
		}
		comments = append(comments, ReviewComment{
			ID:         cn.ID,
			DatabaseID: cn.DatabaseID,
			Author:     author,
			Body:       cn.Body,
			DiffHunk:   cn.DiffHunk,
			CreatedAt:  cn.CreatedAt,
			URL:        cn.URL,
		})
	}
	if len(comments) == 0 {
		return ReviewThread{}, false
	}

	line := 0
	if node.Line != nil && *node.Line > 0 {
		line = *node.Line
	} else if node.OriginalLine != nil && *node.OriginalLine > 0 {
		line = *node.OriginalLine
	}
	startLine := 0
	if node.StartLine != nil && *node.StartLine > 0 {
		startLine = *node.StartLine
	}
	origLine := 0
	if node.OriginalLine != nil && *node.OriginalLine > 0 {
		origLine = *node.OriginalLine
	}
	diffHunk := node.DiffHunk
	if diffHunk == "" {
		for _, cm := range comments {
			if cm.DiffHunk != "" {
				diffHunk = cm.DiffHunk
				break
			}
		}
	}
	cleanPath := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(node.Path), "\\", "/"), "/")

	return ReviewThread{
		ID:           node.ID,
		Path:         cleanPath,
		Line:         line,
		StartLine:    startLine,
		OriginalLine: origLine,
		DiffHunk:     diffHunk,
		IsOutdated:   node.IsOutdated,
		Reviewer:     comments[0].Author,
		Body:         comments[0].Body,
		Comments:     comments,
	}, true
}

func sortThreads(threads []ReviewThread) {
	sort.SliceStable(threads, func(i, j int) bool {
		if threads[i].Path != threads[j].Path {
			return threads[i].Path < threads[j].Path
		}
		if threads[i].Line != threads[j].Line {
			return threads[i].Line < threads[j].Line
		}
		return threads[i].ID < threads[j].ID
	})
}

// GroupThreadsByFile groups unresolved review threads by normalized file path,
// preserving deterministic file and line ordering.
func GroupThreadsByFile(threads []ReviewThread) []FileThreadGroup {
	if len(threads) == 0 {
		return nil
	}
	byFile := map[string][]ReviewThread{}
	for _, t := range threads {
		key := t.Path
		if key == "" {
			key = GeneralThreadPath
		}
		byFile[key] = append(byFile[key], t)
	}
	keys := make([]string, 0, len(byFile))
	for k := range byFile {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i] == GeneralThreadPath {
			return false
		}
		if keys[j] == GeneralThreadPath {
			return true
		}
		return keys[i] < keys[j]
	})

	groups := make([]FileThreadGroup, 0, len(keys))
	for _, k := range keys {
		list := byFile[k]
		sortThreads(list)
		groups = append(groups, FileThreadGroup{
			Path:    k,
			Threads: list,
		})
	}
	return groups
}

// ReplyToThread posts a reply comment to a pull request review thread via
// GitHub's addPullRequestReviewThreadReply GraphQL mutation and returns the
// created comment's URL when reported.
func (c *Client) ReplyToThread(ctx context.Context, threadID, body string) (string, error) {
	threadID = strings.TrimSpace(threadID)
	body = strings.TrimSpace(body)
	if threadID == "" {
		return "", errors.New("empty review thread id")
	}
	if body == "" {
		return "", errors.New("empty review reply body")
	}

	out, err := c.run(ctx,
		"api", "graphql",
		"-F", "threadId="+threadID,
		"-f", "body="+body,
		"-f", "query="+replyThreadMutation,
	)
	if err != nil {
		return "", fmt.Errorf("gh api graphql (reply): %w", err)
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return "", nil
	}
	var resp gqlReplyResp
	if err := json.Unmarshal(out, &resp); err != nil {
		return "", fmt.Errorf("gh api graphql (reply): unexpected output: %w", err)
	}
	if len(resp.Errors) > 0 {
		return "", fmt.Errorf("gh api graphql (reply): %s", resp.Errors[0].Message)
	}
	if resp.Data.AddPullRequestReviewThreadReply != nil && resp.Data.AddPullRequestReviewThreadReply.Comment != nil {
		return resp.Data.AddPullRequestReviewThreadReply.Comment.URL, nil
	}
	return "", nil
}
