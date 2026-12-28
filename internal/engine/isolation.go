package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/workspace"
)

// Isolation modes: where a subtask's worker and gate run.
const (
	// IsolationNone runs every subtask in the run's working directory.
	IsolationNone = "none"
	// IsolationWorktree gives every subtask its own git worktree of the
	// working directory and merges its changes back when it succeeds.
	IsolationWorktree = "worktree"
	// IsolationAuto enables worktree isolation automatically whenever a plan
	// fans out >=2 subtasks (or runs a speculative race), while keeping
	// 1-subtask / direct runs zero-overhead in the working directory.
	IsolationAuto = "auto"
)

// What to do when a subtask's changes collide with changes that reached the
// working directory while it ran.
const (
	// ConflictRetry re-runs the subtask on a fresh workspace that already
	// holds the colliding changes.
	ConflictRetry = "retry"
	// ConflictReferee invokes the AI Merge Referee (synthesizer role) to
	// reconcile conflicting files inside the workspace and re-verify its gate.
	ConflictReferee = "referee"
	// ConflictFail fails the subtask.
	ConflictFail = "fail"
)

// Which workspaces stay on disk after their subtask ends.
const (
	KeepNever     = "never"
	KeepOnFailure = "on_failure"
	KeepAlways    = "always"
)

// Isolation configures per-subtask workspace isolation for a run.
//
// Without it, parallel subtasks share one working directory: they see each
// other's half-finished edits, one worker's stray file can break another's
// gate, and racing workers overwrite each other. With Mode "worktree" each
// subtask works in a private checkout, its gate runs there, and only a
// successful subtask's changes reach the working directory — where the
// subtasks that depend on it then find them.
type Isolation struct {
	// Mode is "" or "none" (shared working directory) or "worktree".
	// SubtaskSpec.Isolation overrides it per subtask.
	Mode string
	// BaseDir is where workspaces are created; it must lie outside the
	// working directory. Empty uses a directory under the system temp dir.
	BaseDir string
	// Setup lists shell commands run in every fresh workspace before its
	// worker starts: install dependencies, link a cache, copy a local
	// config. They see UTA_MAIN_WORKDIR (the run's working directory) and
	// UTA_WORKSPACE (the workspace).
	Setup []string
	// Include lists git pathspecs, relative to the working directory, of
	// ignored paths to carry into every workspace and merge back.
	Include []string
	// Exclude lists git pathspecs, relative to the working directory, that
	// are never carried in or merged back.
	Exclude []string
	// OnConflict is "retry" (the default) or "fail".
	OnConflict string
	// ConflictRetries caps the re-runs under "retry". Zero means one.
	ConflictRetries int
	// Keep is "on_failure" (the default), "never" or "always".
	Keep string
}

// Enabled reports whether subtasks are isolated by default.
func (i Isolation) Enabled() bool {
	return i.Mode == IsolationWorktree || i.Mode == IsolationAuto
}

// Validate rejects values the engine does not know.
func (i Isolation) Validate() error {
	switch i.Mode {
	case "", IsolationNone, IsolationWorktree, IsolationAuto:
	default:
		return fmt.Errorf("isolation: unknown mode %q (expected %q, %q or %q)", i.Mode, IsolationNone, IsolationWorktree, IsolationAuto)
	}
	switch i.OnConflict {
	case "", ConflictRetry, ConflictReferee, ConflictFail:
	default:
		return fmt.Errorf("isolation: unknown on_conflict %q (expected %q, %q or %q)", i.OnConflict, ConflictRetry, ConflictReferee, ConflictFail)
	}
	switch i.Keep {
	case "", KeepNever, KeepOnFailure, KeepAlways:
	default:
		return fmt.Errorf("isolation: unknown keep %q (expected %q, %q or %q)", i.Keep, KeepNever, KeepOnFailure, KeepAlways)
	}
	if i.ConflictRetries < 0 {
		return errors.New("isolation: conflict_retries must be >= 0")
	}
	return nil
}

func (i Isolation) conflictRetries() int {
	if i.OnConflict == ConflictFail {
		return 0
	}
	if i.ConflictRetries > 0 {
		return i.ConflictRetries
	}
	return 1
}

func (i Isolation) keeps(failed bool) bool {
	switch i.Keep {
	case KeepAlways:
		return true
	case KeepNever:
		return false
	}
	return failed
}

// validSubtaskIsolation reports whether v is a legal SubtaskSpec.Isolation.
func validSubtaskIsolation(v string) bool {
	return v == "" || v == IsolationNone || v == IsolationWorktree
}

// ErrWorkspace wraps a failure to create, set up or merge back a subtask's
// workspace.
var ErrWorkspace = errors.New("workspace isolation")

// ErrWorkspaceConflict wraps the failure of a subtask whose changes could
// not be reconciled with the working directory.
var ErrWorkspaceConflict = errors.New("workspace conflict")

// errRaceWon is the cancellation cause handed to the losers of a race.
var errRaceWon = errors.New("race won")

// errRaceLost is returned for a racer that finished after another one had
// already started merging its result.
var errRaceLost = errors.New("race lost: a sibling's result was merged first")

// orchestratorStateExcludes keeps uta's own state directory (database,
// blobs, HITL markers) out of every workspace, at any depth.
var orchestratorStateExcludes = []string{":(top,glob)**/" + paths.ProjectStateName + "/**"}

// orchestratorCarried lists the files inside or beside that state directory
// which workers read from their working directory — rules, skills, agent
// definitions, hooks and the MCP server list — and which are often
// untracked or ignored. They travel with the workspace.
var orchestratorCarried = []string{
	paths.ProjectStateName + "/rules",
	paths.ProjectStateName + "/skills",
	paths.ProjectStateName + "/agents",
	paths.ProjectStateName + "/hooks.json",
	".mcp.json",
}

// isolation is one run's workspace manager and policy.
type isolation struct {
	cfg      Isolation
	mgr      *workspace.Manager
	nextSlot atomic.Int64
}

func (iso *isolation) appliesTo(spec SubtaskSpec) bool {
	switch spec.Isolation {
	case IsolationNone:
		return false
	case IsolationWorktree:
		return true
	}
	return iso.cfg.Enabled()
}

type isolationCtxKey struct{}

func withIsolation(ctx context.Context, iso *isolation) context.Context {
	return context.WithValue(ctx, isolationCtxKey{}, iso)
}

func isolationFromContext(ctx context.Context) *isolation {
	iso, _ := ctx.Value(isolationCtxKey{}).(*isolation)
	return iso
}

// integrationAdmitKey carries a per-subtask admission check consulted right
// before a workspace is merged back. The race strategy uses it so that only
// the first racer to finish reaches the working directory.
type integrationAdmitKey struct{}

func withIntegrationAdmit(ctx context.Context, admit func() bool) context.Context {
	return context.WithValue(ctx, integrationAdmitKey{}, admit)
}

func integrationAdmitFromContext(ctx context.Context) func() bool {
	admit, _ := ctx.Value(integrationAdmitKey{}).(func() bool)
	return admit
}

// isolationNeeded reports whether any subtask of the plan runs isolated.
func isolationNeeded(req RunRequest, plan Plan) bool {
	if req.Isolation.Mode == IsolationAuto {
		if len(plan.Subtasks) < 2 && !strings.EqualFold(req.Strategy, "race") {
			for _, spec := range plan.Subtasks {
				if spec.Isolation == IsolationWorktree {
					return true
				}
			}
			return false
		}
		if workspace.CheckGit(context.Background()) != nil {
			return false
		}
	}
	if req.Isolation.Enabled() {
		for _, spec := range plan.Subtasks {
			if spec.Isolation != IsolationNone {
				return true
			}
		}
		return false
	}
	for _, spec := range plan.Subtasks {
		if spec.Isolation == IsolationWorktree {
			return true
		}
	}
	return false
}

// openIsolation prepares the workspace manager for a run.
func (s *Supervisor) openIsolation(ctx context.Context, sessionID string, req RunRequest) (*isolation, error) {
	baseDir := req.Isolation.BaseDir
	if strings.TrimSpace(baseDir) == "" {
		baseDir = filepath.Join(os.TempDir(), "uta-workspaces")
	}
	runID := sessionID
	if len(runID) > 8 {
		runID = runID[:8]
	}
	// Options.Include carries git pathspecs that are staged into snapshots AND
	// merged back into the main tree during Integrate. Copy-only .worktreeinclude
	// files are handled exclusively by workspace.ApplyWorktreeIncludeWithOptions
	// during CreateWithOptions (symlink-escape & .git protected, never merged back).
	include := append([]string(nil), req.Isolation.Include...)
	for _, p := range orchestratorCarried {
		// Next to the working directory and at the repository top: the two
		// places rule discovery reads them from.
		include = append(include, p, ":(top)"+p)
	}
	mgr, err := workspace.Open(ctx, workspace.Options{
		Root:    req.Workdir,
		BaseDir: baseDir,
		RunID:   runID,
		Exclude: append(append([]string(nil), req.Isolation.Exclude...), orchestratorStateExcludes...),
		Include: include,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrWorkspace, err)
	}
	return &isolation{cfg: req.Isolation, mgr: mgr}, nil
}

// runInWorkspace runs fn — one subtask's provider calls and gate — and
// returns its result. Without isolation fn runs on the request as given.
// With it, fn runs on a copy of the request that points at a private
// workspace; when fn succeeds the workspace's changes are merged into the
// working directory, and a merge that collides with changes made there
// meanwhile either re-runs fn on a fresh workspace (passing a note that
// names the colliding files, for the worker's prompt) or fails.
func (s *Supervisor) runInWorkspace(
	ctx context.Context, sessionID, subtaskID string, spec SubtaskSpec, req RunRequest,
	fn func(req RunRequest, note string) (provider.RunResult, error),
) (provider.RunResult, error) {
	iso := isolationFromContext(ctx)
	if iso == nil || !iso.appliesTo(spec) {
		return fn(req, "")
	}

	note := ""
	for attempt := 0; ; attempt++ {
		slot := iso.nextSlot.Add(1)
		portBase := 19000 + int(slot)*20
		workerEnv := append(append([]string(nil), req.Env...),
			"UTA_MAIN_WORKDIR="+iso.mgr.Root(),
			"UTA_WORKER_ID="+spec.ID,
			"UTA_WORKER_SLOT="+strconv.FormatInt(slot, 10),
			"UTA_WORKER_PORT_BASE="+strconv.Itoa(portBase),
		)

		// Create worktree with unified workspace bootstrap:
		//   1. Copy-only .worktreeinclude (symlink-escape & .git protected)
		//   2. Zero-copy dependency hydration (symlinks or APFS/Linux CoW clones
		//      when UTA_ISOLATION_COW=1; disabled via UTA_ISOLATION_HYDRATE_DEPS=0)
		//   3. Opt-in setup commands (sanitized git env + bounded timeout)
		ws, bRes, err := iso.mgr.CreateWithOptions(ctx, spec.ID, workspace.WorktreeBootstrapOptions{
			HydrateDeps: true,
			CoW:         workspace.CoWEnabledFromEnv(workerEnv),
			SetupCmds:   iso.cfg.Setup,
			Env:         workerEnv,
		})
		if ws != nil {
			s.emit(sessionID, subtaskID, trajectory.WorkspaceCreated, map[string]any{
				"spec_id": spec.ID, "dir": ws.Dir, "base": ws.Base, "attempt": attempt,
			})
		}
		if err != nil {
			if ws != nil {
				s.finishWorkspace(ctx, sessionID, subtaskID, spec, iso, ws, true)
			}
			if bRes.Setup != nil {
				return provider.RunResult{}, fmt.Errorf("%w: setup failed: %w", ErrWorkspace, err)
			}
			return provider.RunResult{}, fmt.Errorf("%w: %w", ErrWorkspace, err)
		}

		wreq := req
		wreq.Workdir = ws.Dir
		wreq.Env = append(append([]string(nil), workerEnv...), "UTA_WORKSPACE="+ws.Dir)
		wreq.isolated = true

		iso.mgr.MarkBaseline(ctx, ws)

		res, err := fn(wreq, note)
		if err != nil {
			s.finishWorkspace(ctx, sessionID, subtaskID, spec, iso, ws, true)
			return res, err
		}
		if admit := integrationAdmitFromContext(ctx); admit != nil && !admit() {
			iso.discard(ctx, ws)
			return res, errRaceLost
		}

		merged, ierr := iso.mgr.Integrate(ctx, ws, workspace.IntegrateOptions{
			BeforeChange: s.integrationCheckpoint(sessionID, subtaskID, iso.mgr.Top()),
		})
		var conflict *workspace.ConflictError
		if errors.As(ierr, &conflict) {
			if iso.cfg.OnConflict == ConflictReferee && ctx.Err() == nil {
				if s.resolveWorkspaceConflictsWithReferee(ctx, sessionID, subtaskID, spec, wreq, iso, ws, conflict) {
					merged, ierr = iso.mgr.Integrate(ctx, ws, workspace.IntegrateOptions{
						BeforeChange: s.integrationCheckpoint(sessionID, subtaskID, iso.mgr.Top()),
					})
					if ierr == nil {
						goto integratedOK
					}
					errors.As(ierr, &conflict)
				}
			}
			retry := attempt < iso.cfg.conflictRetries() && ctx.Err() == nil
			s.emit(sessionID, subtaskID, trajectory.WorkspaceConflict, map[string]any{
				"spec_id": spec.ID, "conflicts": conflict.Conflicts, "attempt": attempt, "retry": retry,
			})
			if retry {
				iso.discard(ctx, ws)
				note = conflictNote(conflict)
				continue
			}
			s.finishWorkspace(ctx, sessionID, subtaskID, spec, iso, ws, true)
			return res, fmt.Errorf("%w: %v", ErrWorkspaceConflict, conflict)
		}
		if ierr != nil {
			s.finishWorkspace(ctx, sessionID, subtaskID, spec, iso, ws, true)
			return res, fmt.Errorf("%w: %w", ErrWorkspace, ierr)
		}

	integratedOK:

		added, modified, deleted, autoMerged := 0, 0, 0, []string{}
		for _, c := range merged.Changes {
			switch c.Status {
			case workspace.Added:
				added++
			case workspace.Deleted:
				deleted++
			default:
				modified++
			}
			if c.Merged {
				autoMerged = append(autoMerged, c.Path)
			}
		}
		s.emit(sessionID, subtaskID, trajectory.WorkspaceIntegrated, map[string]any{
			"spec_id": spec.ID, "files": len(merged.Changes),
			"added": added, "modified": modified, "deleted": deleted,
			"changes": merged.Changes, "merged": autoMerged,
			"skipped": merged.Skipped, "left_behind": merged.LeftBehind,
		})
		s.finishWorkspace(ctx, sessionID, subtaskID, spec, iso, ws, false)
		return res, nil
	}
}

// finishWorkspace keeps or removes a workspace once its subtask is over.
func (s *Supervisor) finishWorkspace(ctx context.Context, sessionID, subtaskID string, spec SubtaskSpec, iso *isolation, ws *workspace.Workspace, failed bool) {
	// Keeping is for work that failed on its own merits. A subtask that
	// was cut short — the run was cancelled, a sibling won the race or
	// tripped fail-fast — leaves nothing worth a directory on disk.
	cutShort := failed && errors.Is(ctx.Err(), context.Canceled)
	if (cutShort && iso.cfg.Keep != KeepAlways) || !iso.cfg.keeps(failed) {
		iso.discard(ctx, ws)
		return
	}
	reason := "kept on request"
	if failed {
		reason = "subtask failed"
	}
	s.emit(sessionID, subtaskID, trajectory.WorkspaceKept, map[string]any{
		"spec_id": spec.ID, "dir": ws.Dir, "reason": reason,
	})
}

// discard removes a workspace even when the run's context is already
// cancelled.
func (iso *isolation) discard(ctx context.Context, ws *workspace.Workspace) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_ = iso.mgr.Discard(cctx, ws)
}

// integrationCheckpoint records an undo point for every file a workspace
// merge overwrites or removes, in the same table the permissions gate uses
// for direct writes, so `uta undo` covers isolated runs too.
func (s *Supervisor) integrationCheckpoint(sessionID, subtaskID, top string) func(workspace.FileState) {
	return func(fs workspace.FileState) {
		if s.deps.Store == nil || s.deps.Blobs == nil {
			return
		}
		cp := store.FileCheckpoint{
			SessionID: sessionID, SubtaskID: subtaskID, Tool: "integrate",
			Path: fs.Path, Workdir: top, Existed: fs.Existed,
		}
		if fs.Existed {
			ref, err := s.deps.Blobs.Put(fs.Before, "checkpoint")
			if err != nil {
				s.dbErr(sessionID, subtaskID, "checkpoint_blob", err)
				return
			}
			cp.BeforeRef = ref
		}
		_, err := s.deps.Store.InsertFileCheckpoint(cp)
		s.dbErr(sessionID, subtaskID, "insert_checkpoint", err)
	}
}

// conflictNote tells a re-run worker why it is running again.
func conflictNote(c *workspace.ConflictError) string {
	paths := c.Paths()
	const max = 20
	list := strings.Join(paths, ", ")
	if len(paths) > max {
		list = strings.Join(paths[:max], ", ") + fmt.Sprintf(", and %d more", len(paths)-max)
	}
	return "\n\n---\nYour previous attempt at this task could not be merged: while you worked, " +
		"another worker changed the same parts of these files: " + list + ". " +
		"Your working directory has been reset to the project's current state, which contains " +
		"their changes and none of yours. Do the task again on top of what is there now."
}

// resolveWorkspaceConflictsWithReferee asks the synthesizer/judge provider to
// semantically merge conflicting files in ws.Root against mainTop and verifies
// spec.Gate (when present) before re-attempting integration.
func (s *Supervisor) resolveWorkspaceConflictsWithReferee(
	ctx context.Context, sessionID, subtaskID string, spec SubtaskSpec,
	wreq RunRequest, iso *isolation, ws *workspace.Workspace, conflict *workspace.ConflictError,
) bool {
	synthName := firstNonEmpty(wreq.SynthName, wreq.WorkerName)
	referee, ok := s.deps.Registry.Get(synthName)
	if !ok || conflict == nil || len(conflict.Conflicts) == 0 {
		return false
	}
	mainTop := iso.mgr.Top()
	for _, relPath := range conflict.Paths() {
		mainBytes, merr := os.ReadFile(filepath.Join(mainTop, relPath))
		wsBytes, werr := os.ReadFile(filepath.Join(ws.Root, relPath))
		if merr != nil || werr != nil {
			return false
		}
		prompt := fmt.Sprintf(
			"You are the AI Merge Referee for uta. Two parallel subtasks edited %q concurrently.\n"+
				"Combine BOTH sets of changes cleanly with zero git conflict markers (no <<<<<<<, =======, >>>>>>>).\n"+
				"Return ONLY the complete merged file contents — no markdown code fences, no commentary.\n\n"+
				"=== CURRENT MAIN WORKSPACE (%s) ===\n%s\n\n=== PARALLEL WORKER (%s: %s) ===\n%s",
			relPath, relPath, string(mainBytes), spec.ID, spec.Title, string(wsBytes),
		)
		rctx, cancel := context.WithTimeout(withRole(ctx, provider.RoleSynthesis), subtaskTimeout(spec, wreq))
		res, rerr := s.callProvider(rctx, sessionID, subtaskID, referee, prompt, wreq)
		cancel()
		if rerr != nil || strings.TrimSpace(res.FinalText) == "" || strings.Contains(res.FinalText, "<<<<<<<") {
			return false
		}
		if err := os.WriteFile(filepath.Join(ws.Root, relPath), []byte(res.FinalText), 0o644); err != nil {
			return false
		}
	}
	if spec.Gate != nil {
		if gr := runGate(ctx, spec.Gate, ws.Dir, wreq.Env); !gr.Passed() {
			return false
		}
	}
	return true
}
