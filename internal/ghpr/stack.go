package ghpr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	nonAlnumRe = regexp.MustCompile(`[^a-zA-Z0-9]+`)
	prURLNumRe = regexp.MustCompile(`/pull/(\d+)`)
)

// GitRunner executes git in dir and returns trimmed combined output.
type GitRunner func(ctx context.Context, dir string, args ...string) (string, error)

// ExecGit runs the git binary in dir with prompts, auto-gc, and optional locks
// disabled so automated rebases never block or leave background daemons running.
func ExecGit(ctx context.Context, dir string, args ...string) (string, error) {
	full := append([]string{"-c", "advice.detachedHead=false", "-c", "gc.auto=0"}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_EDITOR=true",
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

// WaveTask is the minimal DAG subtask shape needed to plan stacked PR waves.
type WaveTask struct {
	ID    string
	Title string
	Needs []string
}

// WaveTaskSummary persists the outcome of one completed task inside a wave so
// `uta pr stack resume` can inject upstream dependency outcomes into later
// waves without re-executing already-completed waves.
type WaveTaskSummary struct {
	ID     string `json:"id"`
	Title  string `json:"title,omitempty"`
	Result string `json:"result,omitempty"`
}

// StackWave is one topological wave in a stacked PR workflow.
type StackWave struct {
	Index         int                        `json:"index"`
	Name          string                     `json:"name"`
	Branch        string                     `json:"branch"`
	BaseBranch    string                     `json:"base_branch"`
	BaseOID       string                     `json:"base_oid,omitempty"`
	HeadOID       string                     `json:"head_oid,omitempty"`
	TaskIDs       []string                   `json:"task_ids"`
	PRNumber      int                        `json:"pr_number,omitempty"`
	PRURL         string                     `json:"pr_url,omitempty"`
	PRState       string                     `json:"pr_state,omitempty"`
	SessionID     string                     `json:"session_id,omitempty"`
	Status        string                     `json:"status,omitempty"` // "" | "pending" | "committed" | "pushed" | "completed"
	Pushed        bool                       `json:"pushed,omitempty"`
	TaskSummaries map[string]WaveTaskSummary `json:"task_summaries,omitempty"`
}

// IsCompleted reports whether the wave has finished end-to-end (PR opened or
// already merged/closed).
func (w StackWave) IsCompleted() bool {
	return strings.EqualFold(w.Status, "completed") ||
		w.PRNumber > 0 ||
		strings.TrimSpace(w.PRURL) != "" ||
		strings.EqualFold(w.PRState, "MERGED") ||
		strings.EqualFold(w.PRState, "CLOSED")
}

// IsPushed reports whether the wave's branch has already been pushed to origin.
func (w StackWave) IsPushed() bool {
	return w.Pushed || strings.EqualFold(w.Status, "pushed") || w.IsCompleted()
}

// Stack persists the branch chain and PR metadata for a stacked DAG workflow
// at .uta/pr-stacks/<id>.json.
type Stack struct {
	ID         string      `json:"id"`
	Goal       string      `json:"goal"`
	Workflow   string      `json:"workflow,omitempty"`
	Worker     string      `json:"worker,omitempty"`
	PRTitle    string      `json:"pr_title,omitempty"`
	VerifyCmd  string      `json:"verify_cmd,omitempty"`
	Draft      bool        `json:"draft,omitempty"`
	BaseBranch string      `json:"base_branch"`
	BaseTip    string      `json:"base_tip,omitempty"`
	CreatedAt  time.Time   `json:"created_at"`
	UpdatedAt  time.Time   `json:"updated_at"`
	Waves      []StackWave `json:"waves"`
}

// HasDirtyWorkingTree reports whether `git status --porcelain` output contains
// any uncommitted user changes, ignoring untracked `.uta/` metadata files.
func HasDirtyWorkingTree(statusPorcelain string) bool {
	for _, raw := range strings.Split(statusPorcelain, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "?? ") {
			path := strings.TrimSpace(strings.TrimPrefix(line, "?? "))
			path = strings.Trim(path, `"`)
			if path == ".uta" || strings.HasPrefix(path, ".uta/") {
				continue
			}
		}
		return true
	}
	return false
}

// CreatePROpts configures gh pr create.
type CreatePROpts struct {
	Title string
	Body  string
	Base  string
	Head  string
	Draft bool
}

// CascadeStep describes one branch rebase/retarget performed (or planned)
// during a stack sync.
type CascadeStep struct {
	WaveIndex     int    `json:"wave_index"`
	Branch        string `json:"branch"`
	OldBaseBranch string `json:"old_base_branch"`
	NewBaseBranch string `json:"new_base_branch"`
	OldBaseOID    string `json:"old_base_oid"`
	NewBaseOID    string `json:"new_base_oid"`
	OldHeadOID    string `json:"old_head_oid"`
	NewHeadOID    string `json:"new_head_oid"`
	Rebased       bool   `json:"rebased"`
	Retargeted    bool   `json:"retargeted"`
}

// Slugify converts arbitrary text into a lowercase hyphenated identifier
// suitable for git branch components and stack filenames.
func Slugify(s string) string {
	slug := strings.ToLower(nonAlnumRe.ReplaceAllString(s, "-"))
	slug = strings.Trim(slug, "-")
	if len(slug) > 40 {
		slug = strings.TrimRight(slug[:40], "-")
	}
	return slug
}

// SanitizeStackID normalizes a stack identifier into a safe cross-platform
// filename stem.
func SanitizeStackID(id string) string {
	s := Slugify(id)
	if s == "" {
		return "stack"
	}
	return s
}

// PlanWaves validates a DAG of tasks and partitions them into topological waves,
// assigning chained branches of the form uta/<slug>/01-<wave> -> 02-<wave>.
func PlanWaves(slug, baseBranch string, tasks []WaveTask) (*Stack, error) {
	baseBranch = strings.TrimSpace(baseBranch)
	if baseBranch == "" {
		return nil, errors.New("base branch is required")
	}
	if len(tasks) == 0 {
		return nil, errors.New("workflow has no subtasks to stack")
	}
	if err := validateWaveDAG(tasks); err != nil {
		return nil, err
	}

	stackID := SanitizeStackID(slug)
	scheduled := make(map[string]bool, len(tasks))
	var waves []StackWave

	for len(scheduled) < len(tasks) {
		var batch []WaveTask
		for _, t := range tasks {
			if scheduled[t.ID] {
				continue
			}
			ready := true
			for _, dep := range t.Needs {
				if !scheduled[dep] {
					ready = false
					break
				}
			}
			if ready {
				batch = append(batch, t)
			}
		}
		if len(batch) == 0 {
			return nil, errors.New("DAG planning stuck: no runnable wave found")
		}
		for _, t := range batch {
			scheduled[t.ID] = true
		}

		waveNum := len(waves) + 1
		wName := waveSlug(batch, waveNum)
		branch := fmt.Sprintf("uta/%s/%02d-%s", stackID, waveNum, wName)
		parent := baseBranch
		if len(waves) > 0 {
			parent = waves[len(waves)-1].Branch
		}
		ids := make([]string, len(batch))
		for i, t := range batch {
			ids[i] = t.ID
		}
		waves = append(waves, StackWave{
			Index:      waveNum,
			Name:       wName,
			Branch:     branch,
			BaseBranch: parent,
			TaskIDs:    ids,
		})
	}

	now := time.Now().UTC()
	return &Stack{
		ID:         stackID,
		BaseBranch: baseBranch,
		CreatedAt:  now,
		UpdatedAt:  now,
		Waves:      waves,
	}, nil
}

func waveSlug(batch []WaveTask, waveNum int) string {
	parts := make([]string, 0, len(batch))
	for _, t := range batch {
		s := Slugify(t.ID)
		if s == "" {
			s = Slugify(t.Title)
		}
		if s != "" {
			parts = append(parts, s)
		}
	}
	joined := strings.Join(parts, "-")
	if len(joined) > 32 {
		joined = strings.TrimRight(joined[:32], "-")
	}
	if joined == "" {
		return fmt.Sprintf("wave-%02d", waveNum)
	}
	return joined
}

func validateWaveDAG(tasks []WaveTask) error {
	idx := make(map[string]int, len(tasks))
	for i, t := range tasks {
		if strings.TrimSpace(t.ID) == "" {
			return fmt.Errorf("subtask %d has empty id", i)
		}
		if _, dup := idx[t.ID]; dup {
			return fmt.Errorf("duplicate subtask id %q", t.ID)
		}
		idx[t.ID] = i
	}
	for _, t := range tasks {
		for _, dep := range t.Needs {
			if _, ok := idx[dep]; !ok {
				return fmt.Errorf("subtask %q needs %q which does not exist", t.ID, dep)
			}
		}
	}

	color := make(map[string]int, len(tasks))
	var dfs func(id string, path []string) error
	dfs = func(id string, path []string) error {
		switch color[id] {
		case 1:
			return fmt.Errorf("cycle: %s -> %s", strings.Join(append(path, id), " -> "), id)
		case 2:
			return nil
		}
		color[id] = 1
		for _, dep := range tasks[idx[id]].Needs {
			if err := dfs(dep, append(path, id)); err != nil {
				return err
			}
		}
		color[id] = 2
		return nil
	}
	for _, t := range tasks {
		if err := dfs(t.ID, nil); err != nil {
			return err
		}
	}
	return nil
}

// StacksDir returns the .uta/pr-stacks directory inside workdir.
func StacksDir(workdir string) string {
	return filepath.Join(workdir, ".uta", "pr-stacks")
}

// StackPath returns the path to .uta/pr-stacks/<id>.json inside workdir.
func StackPath(workdir, stackID string) string {
	return filepath.Join(StacksDir(workdir), SanitizeStackID(stackID)+".json")
}

// SaveStack atomically writes st to .uta/pr-stacks/<id>.json.
func SaveStack(workdir string, st *Stack) error {
	if st == nil || strings.TrimSpace(st.ID) == "" {
		return errors.New("stack id is required")
	}
	st.ID = SanitizeStackID(st.ID)
	now := time.Now().UTC()
	if st.CreatedAt.IsZero() {
		st.CreatedAt = now
	}
	st.UpdatedAt = now

	dir := StacksDir(workdir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create pr-stacks dir: %w", err)
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("encode stack %s: %w", st.ID, err)
	}
	data = append(data, '\n')

	dst := StackPath(workdir, st.ID)
	tmpFile, err := os.CreateTemp(dir, st.ID+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp stack %s: %w", st.ID, err)
	}
	tmp := tmpFile.Name()
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("write stack %s: %w", st.ID, err)
	}
	if err := tmpFile.Chmod(0o644); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("chmod stack %s: %w", st.ID, err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close stack %s: %w", st.ID, err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("commit stack %s: %w", st.ID, err)
	}
	return nil
}

// LoadStack reads .uta/pr-stacks/<id>.json from workdir.
func LoadStack(workdir, stackID string) (*Stack, error) {
	if strings.TrimSpace(stackID) == "" {
		return nil, errors.New("stack id is required")
	}
	path := StackPath(workdir, stackID)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("load stack %q: %w", stackID, err)
	}
	var st Stack
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("parse stack %q: %w", stackID, err)
	}
	return &st, nil
}

// ListStacks loads all recorded stacks under .uta/pr-stacks, newest first.
func ListStacks(workdir string) ([]*Stack, error) {
	entries, err := os.ReadDir(StacksDir(workdir))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var stacks []*Stack
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(StacksDir(workdir), e.Name()))
		if rerr != nil {
			continue
		}
		var st Stack
		if json.Unmarshal(data, &st) != nil || st.ID == "" {
			continue
		}
		stacks = append(stacks, &st)
	}
	sort.Slice(stacks, func(i, j int) bool {
		if !stacks[i].UpdatedAt.Equal(stacks[j].UpdatedAt) {
			return stacks[i].UpdatedAt.After(stacks[j].UpdatedAt)
		}
		return stacks[i].ID < stacks[j].ID
	})
	return stacks, nil
}

// ResolveStack selects a stack by explicit stackID, by matching currentBranch
// against a wave branch, or when only one stack exists in workdir.
func ResolveStack(workdir, stackID, currentBranch string) (*Stack, error) {
	if strings.TrimSpace(stackID) != "" {
		return LoadStack(workdir, stackID)
	}
	stacks, err := ListStacks(workdir)
	if err != nil {
		return nil, err
	}
	if len(stacks) == 0 {
		return nil, errors.New("no PR stacks found in .uta/pr-stacks")
	}
	currentBranch = strings.TrimSpace(currentBranch)
	if currentBranch != "" {
		for _, st := range stacks {
			for _, w := range st.Waves {
				if w.Branch == currentBranch {
					return st, nil
				}
			}
		}
	}
	if len(stacks) == 1 {
		return stacks[0], nil
	}
	ids := make([]string, len(stacks))
	for i, st := range stacks {
		ids[i] = st.ID
	}
	return nil, fmt.Errorf("multiple PR stacks found (%s); specify a stack id", strings.Join(ids, ", "))
}

// CascadeRebase walks st.Waves from the base branch upward, running
// `git rebase --onto <newParentTip> <oldBaseOID> <waveBranch>` whenever an
// upstream branch has moved or an upstream wave PR has been merged. When
// dryRun is true, it computes the planned steps without modifying git refs or st.
func CascadeRebase(ctx context.Context, workdir string, st *Stack, dryRun bool, gitFn GitRunner) ([]CascadeStep, error) {
	if st == nil {
		return nil, errors.New("nil stack")
	}
	if gitFn == nil {
		gitFn = ExecGit
	}

	origBranch := ""
	persistPerWave := false
	if !dryRun {
		status, err := gitFn(ctx, workdir, "status", "--porcelain")
		if err != nil {
			return nil, fmt.Errorf("git status: %w", err)
		}
		if HasDirtyWorkingTree(status) {
			return nil, errors.New("working tree has uncommitted changes; commit or stash them before rebasing stack")
		}
		b, err := gitFn(ctx, workdir, "rev-parse", "--abbrev-ref", "HEAD")
		if err == nil && b != "" && b != "HEAD" {
			origBranch = b
		}
		defer func() {
			if origBranch != "" {
				_, _ = gitFn(ctx, workdir, "checkout", origBranch)
			}
		}()
		if strings.TrimSpace(st.ID) != "" {
			if _, statErr := os.Stat(StackPath(workdir, st.ID)); statErr == nil {
				persistPerWave = true
			}
		}
	}

	parentBranch := st.BaseBranch
	parentTip, err := gitFn(ctx, workdir, "rev-parse", "--verify", parentBranch)
	if err != nil {
		return nil, fmt.Errorf("resolve base branch %q: %w", parentBranch, err)
	}
	if !dryRun {
		st.BaseTip = parentTip
	}

	var steps []CascadeStep
	upstreamMovedInDryRun := false

	for i := range st.Waves {
		w := &st.Waves[i]
		if strings.EqualFold(w.PRState, "MERGED") {
			// Merged wave: downstream waves retarget onto parentBranch.
			continue
		}
		if strings.EqualFold(w.PRState, "CLOSED") {
			continue
		}

		headOID, err := gitFn(ctx, workdir, "rev-parse", "--verify", w.Branch)
		if err != nil {
			return steps, fmt.Errorf("resolve wave %d branch %q: %w", w.Index, w.Branch, err)
		}

		oldBaseBranch := w.BaseBranch
		retargeted := oldBaseBranch != parentBranch

		oldBaseOID := w.BaseOID
		if oldBaseOID == "" {
			mb, merr := gitFn(ctx, workdir, "merge-base", oldBaseBranch, w.Branch)
			if merr != nil {
				return steps, fmt.Errorf("merge-base %s %s: %w", oldBaseBranch, w.Branch, merr)
			}
			oldBaseOID = mb
		}

		ancestor := isGitAncestor(ctx, workdir, parentTip, w.Branch, gitFn)
		needsRebase := oldBaseOID != parentTip || !ancestor
		if dryRun && upstreamMovedInDryRun {
			needsRebase = true
		}

		if !needsRebase && !retargeted {
			if !dryRun {
				changed := w.HeadOID != headOID || w.BaseOID != parentTip
				w.HeadOID = headOID
				w.BaseOID = parentTip
				if changed && persistPerWave {
					if serr := SaveStack(workdir, st); serr != nil {
						return steps, fmt.Errorf("persist stack after wave %d: %w", w.Index, serr)
					}
				}
			}
			parentBranch = w.Branch
			parentTip = headOID
			continue
		}

		if dryRun {
			newBase := parentTip
			if upstreamMovedInDryRun {
				newBase = "<rebased:" + parentBranch + ">"
			}
			steps = append(steps, CascadeStep{
				WaveIndex:     w.Index,
				Branch:        w.Branch,
				OldBaseBranch: oldBaseBranch,
				NewBaseBranch: parentBranch,
				OldBaseOID:    oldBaseOID,
				NewBaseOID:    newBase,
				OldHeadOID:    headOID,
				Rebased:       needsRebase,
				Retargeted:    retargeted,
			})
			if needsRebase {
				upstreamMovedInDryRun = true
			}
			parentBranch = w.Branch
			parentTip = headOID
			continue
		}

		newHeadOID := headOID
		if needsRebase {
			out, rerr := gitFn(ctx, workdir, "rebase", "--onto", parentTip, oldBaseOID, w.Branch)
			if rerr != nil {
				_, _ = gitFn(ctx, workdir, "rebase", "--abort")
				return steps, fmt.Errorf("rebase wave %d (%s) onto %s failed: %w (%s)", w.Index, w.Branch, parentBranch, rerr, out)
			}
			nh, herr := gitFn(ctx, workdir, "rev-parse", "--verify", w.Branch)
			if herr != nil {
				return steps, fmt.Errorf("rev-parse %s after rebase: %w", w.Branch, herr)
			}
			newHeadOID = nh
		}

		w.BaseBranch = parentBranch
		w.BaseOID = parentTip
		w.HeadOID = newHeadOID
		if persistPerWave {
			if serr := SaveStack(workdir, st); serr != nil {
				return steps, fmt.Errorf("persist stack after wave %d: %w", w.Index, serr)
			}
		}
		steps = append(steps, CascadeStep{
			WaveIndex:     w.Index,
			Branch:        w.Branch,
			OldBaseBranch: oldBaseBranch,
			NewBaseBranch: parentBranch,
			OldBaseOID:    oldBaseOID,
			NewBaseOID:    parentTip,
			OldHeadOID:    headOID,
			NewHeadOID:    newHeadOID,
			Rebased:       needsRebase,
			Retargeted:    retargeted,
		})

		parentBranch = w.Branch
		parentTip = newHeadOID
	}

	if !dryRun {
		baseTip, berr := gitFn(ctx, workdir, "rev-parse", "--verify", st.BaseBranch)
		if berr == nil {
			st.BaseTip = baseTip
		}
		if persistPerWave {
			if serr := SaveStack(workdir, st); serr != nil {
				return steps, fmt.Errorf("persist stack after cascade: %w", serr)
			}
		}
	}
	return steps, nil
}

func isGitAncestor(ctx context.Context, dir, ancestor, descendant string, gitFn GitRunner) bool {
	_, err := gitFn(ctx, dir, "merge-base", "--is-ancestor", ancestor, descendant)
	return err == nil
}

// CreatePR opens a pull request via gh pr create and returns its URL and number.
func (c *Client) CreatePR(ctx context.Context, opts CreatePROpts) (string, int, error) {
	if strings.TrimSpace(opts.Title) == "" {
		return "", 0, errors.New("pull request title is required")
	}
	args := []string{"pr", "create", "--title", opts.Title, "--body", opts.Body}
	if opts.Base != "" {
		args = append(args, "--base", opts.Base)
	}
	if opts.Head != "" {
		args = append(args, "--head", opts.Head)
	}
	if opts.Draft {
		args = append(args, "--draft")
	}
	out, err := c.run(ctx, args...)
	if err != nil {
		return "", 0, fmt.Errorf("gh pr create: %w", err)
	}
	prURL := lastNonEmptyLine(string(out))
	num := 0
	if m := prURLNumRe.FindStringSubmatch(prURL); m != nil {
		num, _ = strconv.Atoi(m[1])
	}
	return prURL, num, nil
}

// EditBase updates the base branch of an existing pull request on GitHub.
func (c *Client) EditBase(ctx context.Context, number int, base string) error {
	if number <= 0 {
		return fmt.Errorf("invalid pull request number %d", number)
	}
	if strings.TrimSpace(base) == "" {
		return errors.New("base branch is required")
	}
	if _, err := c.run(ctx, "pr", "edit", fmt.Sprint(number), "--base", base); err != nil {
		return fmt.Errorf("gh pr edit: %w", err)
	}
	return nil
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			return line
		}
	}
	return ""
}
