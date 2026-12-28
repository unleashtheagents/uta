// Package ghpr wraps the GitHub CLI (gh) for pull request inspection, CI check
// logs, review thread synchronization, and stacked pull request workflows.
// Everything goes through `gh`, so authentication, enterprise hosts and
// repository selection are whatever the user has already set up.
package ghpr

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Runner runs gh with args in dir and returns its standard output. A
// non-zero exit is returned as *ExitError, with the output still included:
// `gh pr checks` reports failing and pending checks through its exit code.
type Runner func(ctx context.Context, dir string, args ...string) ([]byte, error)

// ExitError is a gh invocation that exited with a non-zero status.
type ExitError struct {
	Code   int
	Stderr string
}

func (e *ExitError) Error() string {
	msg := strings.TrimSpace(e.Stderr)
	if msg == "" {
		return fmt.Sprintf("gh exited with status %d", e.Code)
	}
	return fmt.Sprintf("gh exited with status %d: %s", e.Code, msg)
}

// Exec is the Runner that calls the real gh binary.
func Exec(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.Bytes(), nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return stdout.Bytes(), &ExitError{Code: ee.ExitCode(), Stderr: stderr.String()}
	}
	if errors.Is(err, exec.ErrNotFound) {
		return nil, errors.New("the GitHub CLI (gh) is not installed or not on PATH; see https://cli.github.com")
	}
	return nil, err
}

// Client asks gh about one repository.
type Client struct {
	// Dir is the working copy gh is run in.
	Dir string
	// Run executes gh; nil means Exec.
	Run Runner
}

func (c *Client) run(ctx context.Context, args ...string) ([]byte, error) {
	if c.Run != nil {
		return c.Run(ctx, c.Dir, args...)
	}
	return Exec(ctx, c.Dir, args...)
}

// PR is a pull request as far as uta needs it.
type PR struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
	Title  string `json:"title"`
	// State is OPEN, CLOSED or MERGED.
	State       string `json:"state"`
	HeadRefName string `json:"headRefName"`
	HeadRefOid  string `json:"headRefOid"`
	// IsCrossRepository is true for a pull request from a fork.
	IsCrossRepository bool `json:"isCrossRepository"`
}

// NormalizeSelector maps "" and "current" to "", which tells gh to operate on
// the pull request of the checked-out branch.
func NormalizeSelector(selector string) string {
	s := strings.TrimSpace(selector)
	if strings.EqualFold(s, "current") {
		return ""
	}
	return s
}

// View returns the pull request selector names: a number, a URL or a branch.
// An empty selector (or "current") means the pull request of the current branch.
func (c *Client) View(ctx context.Context, selector string) (*PR, error) {
	selector = NormalizeSelector(selector)
	args := []string{"pr", "view"}
	if selector != "" {
		args = append(args, selector)
	}
	args = append(args, "--json", "number,url,title,state,headRefName,headRefOid,isCrossRepository")
	out, err := c.run(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("gh pr view: %w", err)
	}
	var pr PR
	if err := json.Unmarshal(out, &pr); err != nil {
		return nil, fmt.Errorf("gh pr view: unexpected output: %w", err)
	}
	return &pr, nil
}

// Buckets gh sorts check states into.
const (
	BucketPass    = "pass"
	BucketFail    = "fail"
	BucketPending = "pending"
	BucketSkip    = "skipping"
	BucketCancel  = "cancel"
)

// Check is one CI check of a pull request.
type Check struct {
	Name     string `json:"name"`
	State    string `json:"state"`
	Bucket   string `json:"bucket"`
	Link     string `json:"link"`
	Workflow string `json:"workflow"`
}

// Label names the check for a person: "workflow / name" when both exist.
func (c Check) Label() string {
	if c.Workflow != "" && c.Workflow != c.Name {
		return c.Workflow + " / " + c.Name
	}
	return c.Name
}

// Checks returns the checks of the pull request's latest commit. No checks
// at all is an empty list, not an error.
func (c *Client) Checks(ctx context.Context, number int) ([]Check, error) {
	out, err := c.run(ctx, "pr", "checks", fmt.Sprint(number), "--json", "name,state,bucket,link,workflow")
	var ee *ExitError
	if err != nil && !errors.As(err, &ee) {
		return nil, fmt.Errorf("gh pr checks: %w", err)
	}
	if len(bytes.TrimSpace(out)) == 0 {
		// gh prints nothing on stdout when the branch has no checks (it says
		// so on stderr and exits 1), and when the call itself failed.
		if ee != nil && !strings.Contains(strings.ToLower(ee.Stderr), "no checks reported") {
			return nil, fmt.Errorf("gh pr checks: %w", ee)
		}
		return nil, nil
	}
	var checks []Check
	if jerr := json.Unmarshal(out, &checks); jerr != nil {
		if ee != nil {
			return nil, fmt.Errorf("gh pr checks: %w", ee)
		}
		return nil, fmt.Errorf("gh pr checks: unexpected output: %w", jerr)
	}
	sort.SliceStable(checks, func(i, j int) bool { return checks[i].Label() < checks[j].Label() })
	return checks, nil
}

// Summary counts checks by outcome.
type Summary struct {
	Pass, Fail, Pending, Skipped int
	// Failed lists the failing and cancelled checks.
	Failed []Check
}

// Total is the number of checks seen.
func (s Summary) Total() int { return s.Pass + s.Fail + s.Pending + s.Skipped }

// Settled reports whether no check is still running.
func (s Summary) Settled() bool { return s.Pending == 0 }

// Summarize sorts checks into outcomes. A cancelled check counts as failed:
// it did not show that the commit is good. An unknown bucket counts as
// pending, so a state this code does not know is never read as a pass.
func Summarize(checks []Check) Summary {
	var s Summary
	for _, c := range checks {
		switch c.Bucket {
		case BucketPass:
			s.Pass++
		case BucketFail, BucketCancel:
			s.Fail++
			s.Failed = append(s.Failed, c)
		case BucketSkip:
			s.Skipped++
		default:
			s.Pending++
		}
	}
	return s
}

var runLink = regexp.MustCompile(`/actions/runs/(\d+)(?:/job/(\d+))?`)

// RunID extracts the GitHub Actions run id, and the job id when present,
// from a check's link. Both are empty for a check that is not an Actions job.
func RunID(link string) (run, job string) {
	m := runLink.FindStringSubmatch(link)
	if m == nil {
		return "", ""
	}
	return m[1], m[2]
}

// FailedLog returns the log of the failed steps of an Actions run, or of one
// job of it when job is set.
func (c *Client) FailedLog(ctx context.Context, run, job string) (string, error) {
	if run == "" {
		return "", errors.New("no Actions run id")
	}
	args := []string{"run", "view", run, "--log-failed"}
	if job != "" {
		args = append(args, "--job", job)
	}
	out, err := c.run(ctx, args...)
	if err != nil && len(bytes.TrimSpace(out)) == 0 {
		return "", fmt.Errorf("gh run view --log-failed: %w", err)
	}
	return string(out), nil
}

// Tail returns at most max bytes from the end of s, cut at a line boundary.
func Tail(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := s[len(s)-max:]
	if i := strings.IndexByte(cut, '\n'); i >= 0 && i < len(cut)-1 {
		cut = cut[i+1:]
	}
	return "...(earlier output cut)...\n" + cut
}

var logPrefix = regexp.MustCompile(`^[^\t]*\t[^\t]*\t\d{4}-\d{2}-\d{2}T[0-9:.]+Z `)

// CleanLog strips what `gh run view --log` puts in front of every line (job
// name, step name and a timestamp), which costs a model context and tells it
// nothing. Lines without that prefix are kept as they are.
func CleanLog(log string) string {
	lines := strings.Split(log, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(logPrefix.ReplaceAllString(line, ""), "\r")
	}
	return strings.Join(lines, "\n")
}

// ThreadFingerprint returns a stable digest of a review thread's current state
// (ID, location, and every comment's ID, timestamp, author, and body). Poll
// loops use it to skip unchanged threads they already handled while
// re-surfacing threads that receive new replies or edited comments.
func ThreadFingerprint(t ReviewThread) string {
	h := sha256.New()
	writeField := func(s string) {
		_, _ = h.Write([]byte(strconv.Itoa(len(s))))
		_, _ = h.Write([]byte{':'})
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{'\n'})
	}
	writeField(t.ID)
	writeField(t.Path)
	writeField(strconv.Itoa(t.Line))
	writeField(strconv.FormatBool(t.IsOutdated))
	if len(t.Comments) > 0 {
		for _, cm := range t.Comments {
			writeField(cm.ID)
			writeField(cm.CreatedAt)
			writeField(cm.Author)
			writeField(cm.Body)
		}
	} else {
		writeField(t.Reviewer)
		writeField(t.Body)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// FilterNewThreads returns unresolved review threads whose current fingerprint
// differs from seen[thread.ID]. It does not mutate seen so callers mark threads
// handled only after addressing them successfully.
func FilterNewThreads(threads []ReviewThread, seen map[string]string) []ReviewThread {
	if len(threads) == 0 {
		return nil
	}
	out := make([]ReviewThread, 0, len(threads))
	for _, t := range threads {
		if seen != nil && seen[t.ID] == ThreadFingerprint(t) {
			continue
		}
		out = append(out, t)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
