// Package hitl is the human-in-the-loop signature gate. For high-stakes
// actions, uta pauses and asks a human for [y/N] before letting the
// orchestration proceed.
//
// Two flows:
//
//   - Synchronous (TTY): when stdin is a terminal, the gate prints the
//     prompt + detail to stderr and reads y/N from stdin. v1 single-approver.
//
//   - Asynchronous (file-drop): when stdin is /dev/null or otherwise not a
//     TTY, the gate writes a `pending.json` under
//     <state>/.uta/hitl/<session>/<action>.pending.json and blocks until
//     a sibling `<action>.approved` or `<action>.denied` file appears.
//     The `uta hitl approve <session> [--action <id>]` command writes that
//     marker.
//
// The gate is library-shaped — no flag parsing, no global state — so the
// supervisor can call it from event-drain goroutines without coupling to
// cobra or os.Args. Tests inject a deterministic Approver via the
// Approver interface.
//
// Out of scope for v1: multi-signature (two humans approve) and per-trigger
// approver routing. Single-approver only.
package hitl

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/mattn/go-isatty"
)

// Request is a single human-approval ask.
type Request struct {
	SessionID  string      `json:"session_id"`
	SubtaskID  string      `json:"subtask_id,omitempty"`
	Action     string      `json:"action"`           // logical name: "tool_call" | "budget_threshold" | ...
	Severity   string      `json:"severity"`         // info|low|medium|high|critical
	PromptText string      `json:"prompt"`           // shown to the human verbatim
	Detail     interface{} `json:"detail,omitempty"` // marshaled into JSON for the pending file
	// Options, when set, turns the ask from yes/no into a choice: the
	// answer names one of them (a steer `gate choose`).
	Options []string `json:"options,omitempty"`
	// Deadline is an optional RFC3339 expiration timestamp for async requests.
	Deadline string `json:"deadline,omitempty"`
}

// Pending is the on-disk shape of a HITL pending request — the formal
// schema for `<session-dir>/<action-id>.pending.json` and the
// `<session-dir>/pending.json` "newest pending" pointer. External tools
// (the `uta hitl approve` command, dashboards) read and parse this struct.
// Adding fields here without bumping the consumer is safe; removing or
// renaming fields is not.
type Pending struct {
	ActionID    string          `json:"action_id"`
	SessionID   string          `json:"session_id"`
	SubtaskID   string          `json:"subtask_id,omitempty"`
	Action      string          `json:"action"`
	Severity    string          `json:"severity,omitempty"`
	Prompt      string          `json:"prompt,omitempty"`
	Detail      json.RawMessage `json:"detail,omitempty"`
	RequestedAt string          `json:"requested_at"`
	// Deadline is the RFC3339 instant after which the request no longer
	// accepts an answer (`gate human "…" within 24h`). Empty = no deadline.
	Deadline string `json:"deadline,omitempty"`
	// Options lists the allowed choices when the request came from a
	// `gate choose "…" of […]` statement. Empty for standard y/N gates.
	Options []string `json:"options,omitempty"`
}

// Decision is the outcome the supervisor consumes.
type Decision struct {
	Approved bool   `json:"approved"`
	Reason   string `json:"reason,omitempty"`
	Approver string `json:"approver"` // "tty" | "async" | "test"
	ActionID string `json:"action_id"`
	// Option is the choice made when the request listed Options. Empty when
	// the approver only said yes.
	Option string `json:"option,omitempty"`
}

// Approver asks a human and reports back. Implementations:
//   - *Gate: production TTY + file-drop hybrid
//   - StaticApprover: deterministic test double
type Approver interface {
	Request(ctx context.Context, r Request) (Decision, error)
}

// Gate is the production HITLGate. It auto-detects TTY (synchronous prompt)
// and falls back to the file-drop flow when stdin is not a terminal.
type Gate struct {
	// StateDir is the directory under which pending/approved/denied files
	// are written. Final path: <StateDir>/hitl/<session>/<action>.*.
	// Required for the async flow.
	StateDir string

	// Stdin / Stderr override the defaults (os.Stdin / os.Stderr). Tests
	// inject buffers; the CLI leaves them nil.
	Stdin  io.Reader
	Stderr io.Writer

	// ForceAsync skips TTY detection. Used to verify the file-drop flow
	// from tests even when the test process happens to inherit a TTY.
	ForceAsync bool

	// AsyncPoll is the polling interval for the file-drop loop. 0 picks a
	// sensible default (500ms).
	AsyncPoll time.Duration

	// stderrMu serializes writes to Stderr when multiple concurrent Request
	// calls share the same Gate instance.
	stderrMu sync.Mutex
}

func (g *Gate) fprintfStderr(w io.Writer, format string, args ...any) {
	if w == nil {
		return
	}
	g.stderrMu.Lock()
	defer g.stderrMu.Unlock()
	fmt.Fprintf(w, format, args...)
}

// Request implements Approver. Returns the decision (or a ctx.Err()
// wrapping context.Canceled when the supervisor cancels mid-prompt).
func (g *Gate) Request(ctx context.Context, r Request) (Decision, error) {
	if g == nil {
		return Decision{}, errors.New("nil gate")
	}
	actionID := uuid.NewString()
	r.Action = strings.TrimSpace(r.Action)
	if r.Action == "" {
		r.Action = "hitl"
	}
	stderr := g.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	stdin := g.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}

	if !g.ForceAsync && isTerminal(stdin) {
		return g.runTTY(ctx, r, stdin, stderr, actionID)
	}
	return g.runAsync(ctx, r, stderr, actionID)
}

// runTTY prompts to stderr and reads one line from stdin. A bare "y"
// or "yes" (case-insensitive) approves; anything else (including empty
// input or EOF) denies. Returns ctx.Err() if cancellation arrives while
// we're waiting on the reader.
func (g *Gate) runTTY(ctx context.Context, r Request, stdin io.Reader, stderr io.Writer, actionID string) (Decision, error) {
	fmt.Fprintf(stderr, "\n[uta:hitl] action=%s severity=%s\n", actionID, dashIfEmpty(r.Severity))
	if r.PromptText != "" {
		fmt.Fprintln(stderr, r.PromptText)
	}
	if r.Detail != nil {
		if b, err := json.MarshalIndent(r.Detail, "", "  "); err == nil {
			fmt.Fprintln(stderr, "--- detail ---")
			fmt.Fprintln(stderr, string(b))
		}
	}
	if len(r.Options) > 0 {
		for i, opt := range r.Options {
			fmt.Fprintf(stderr, "  %d) %s\n", i+1, opt)
		}
		fmt.Fprint(stderr, "Choose an option by name or number, or n to refuse: ")
	} else {
		fmt.Fprint(stderr, "Approve? [y/N]: ")
	}

	resuppress := restoreEchoDuring(stdin)
	defer resuppress()

	type readResult struct {
		line string
		err  error
	}
	ch := make(chan readResult, 1)
	go func() {
		br := bufio.NewReader(stdin)
		line, err := br.ReadString('\n')
		ch <- readResult{line: line, err: err}
	}()

	select {
	case <-ctx.Done():
		return Decision{Approver: "tty", ActionID: actionID, Reason: "cancelled"}, ctx.Err()
	case res := <-ch:
		if res.err != nil && res.err != io.EOF {
			return Decision{Approver: "tty", ActionID: actionID, Reason: "stdin error: " + res.err.Error()}, nil
		}
		if len(r.Options) > 0 {
			if opt, ok := matchOption(strings.TrimSpace(res.line), r.Options); ok {
				return Decision{Approved: true, Approver: "tty", ActionID: actionID, Option: opt}, nil
			}
			return Decision{Approver: "tty", ActionID: actionID, Reason: "no option chosen at TTY prompt"}, nil
		}
		ans := strings.ToLower(strings.TrimSpace(res.line))
		if ans == "y" || ans == "yes" {
			return Decision{Approved: true, Approver: "tty", ActionID: actionID}, nil
		}
		return Decision{Approver: "tty", ActionID: actionID, Reason: "denied at TTY prompt"}, nil
	}
}

// runAsync writes pending.json + <action>.pending.json and polls for the
// matching .approved / .denied marker.
func (g *Gate) runAsync(ctx context.Context, r Request, stderr io.Writer, actionID string) (Decision, error) {
	if strings.TrimSpace(g.StateDir) == "" {
		return Decision{Approver: "async", ActionID: actionID, Reason: "async approver misconfigured"},
			errors.New("hitl: StateDir is required for the async flow")
	}
	if strings.TrimSpace(r.SessionID) == "" {
		return Decision{Approver: "async", ActionID: actionID, Reason: "async approver misconfigured"},
			errors.New("hitl: SessionID is required for the async flow")
	}
	dir := SessionDir(g.StateDir, r.SessionID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Decision{Approver: "async", ActionID: actionID}, fmt.Errorf("hitl dir: %w", err)
	}
	pending := PendingPath(dir, actionID)
	var detail json.RawMessage
	if r.Detail != nil {
		raw, mErr := json.Marshal(r.Detail)
		if mErr != nil {
			return Decision{Approver: "async", ActionID: actionID}, fmt.Errorf("marshal detail: %w", mErr)
		}
		detail = raw
	}
	body, err := json.MarshalIndent(Pending{
		ActionID:    actionID,
		SessionID:   r.SessionID,
		SubtaskID:   r.SubtaskID,
		Action:      r.Action,
		Severity:    r.Severity,
		Prompt:      r.PromptText,
		Detail:      detail,
		RequestedAt: time.Now().UTC().Format(time.RFC3339),
		Deadline:    r.Deadline,
		Options:     r.Options,
	}, "", "  ")
	if err != nil {
		return Decision{Approver: "async", ActionID: actionID}, fmt.Errorf("marshal pending: %w", err)
	}
	if err := writeFileAtomic(pending, body, 0o644); err != nil {
		return Decision{Approver: "async", ActionID: actionID}, fmt.Errorf("write pending: %w", err)
	}
	// Mirror as a stable pointer for the "newest pending" lookup used by
	// `uta hitl approve <session>` without --action. The per-action file
	// is the authoritative record, so a pointer write failure is logged
	// but does not abort the request — the operator can still approve
	// with --action <id>.
	if werr := writeFileAtomic(filepath.Join(dir, "pending.json"), body, 0o644); werr != nil && stderr != nil {
		g.fprintfStderr(stderr, "[uta:hitl] warning: failed to write pending.json pointer in %s: %v (use --action %s to approve)\n", dir, werr, actionID)
	}
	defer ClearPending(dir, actionID)

	if stderr != nil {
		g.fprintfStderr(stderr, "[uta:hitl] awaiting approval — run: uta hitl approve %s --action %s\n", r.SessionID, actionID)
	}

	approved := ApprovedPath(dir, actionID)
	denied := DeniedPath(dir, actionID)

	poll := g.AsyncPoll
	if poll <= 0 {
		poll = 500 * time.Millisecond
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return Decision{Approver: "async", ActionID: actionID, Reason: "cancelled"}, ctx.Err()
		case <-ticker.C:
			if b, err := os.ReadFile(approved); err == nil {
				_ = os.Remove(approved)
				// The marker's content is the chosen option, when one was
				// given (`uta hitl approve --option X`).
				return Decision{Approved: true, Approver: "async", ActionID: actionID, Option: strings.TrimSpace(string(b))}, nil
			}
			if _, err := os.Stat(denied); err == nil {
				reason := "denied via file-drop"
				if b, rerr := os.ReadFile(denied); rerr == nil {
					if s := strings.TrimSpace(string(b)); s != "" {
						reason = s
					}
				}
				_ = os.Remove(denied)
				return Decision{Approver: "async", ActionID: actionID, Reason: reason}, nil
			}
		}
	}
}

// StaticApprover is a deterministic Approver used in tests and by
// non-interactive callers that need to bypass HITL entirely (e.g.
// `--yes`). The Calls counter is bumped on every invocation so tests can
// assert how often the gate was consulted.
type StaticApprover struct {
	Approve bool
	Reason  string
	// Option is returned as the choice for requests that list options.
	Option string
	calls  atomic.Int64
}

// Request implements Approver. ActionID is generated per call so trajectory
// events still have a unique handle.
func (s *StaticApprover) Request(_ context.Context, r Request) (Decision, error) {
	s.calls.Add(1)
	if s.Approve {
		d := Decision{Approved: true, Approver: "test", ActionID: uuid.NewString()}
		if len(r.Options) > 0 {
			d.Option = s.Option
		}
		return d, nil
	}
	reason := s.Reason
	if reason == "" {
		reason = "denied by StaticApprover"
	}
	return Decision{Approver: "test", ActionID: uuid.NewString(), Reason: reason}, nil
}

// Calls returns the number of times Request has been invoked.
func (s *StaticApprover) Calls() int64 { return s.calls.Load() }

// SessionDir returns the on-disk directory uta uses for HITL artefacts of
// the given session. Exposed so the CLI's `uta hitl approve` command can
// resolve the same path the gate writes to.
func SessionDir(stateDir, sessionID string) string {
	return filepath.Join(stateDir, "hitl", sessionID)
}

// PendingPath returns the path of the per-action pending file.
func PendingPath(sessionDir, actionID string) string {
	return filepath.Join(sessionDir, actionID+".pending.json")
}

// ApprovedPath returns the path of the per-action approval marker.
func ApprovedPath(sessionDir, actionID string) string {
	return filepath.Join(sessionDir, actionID+".approved")
}

// DeniedPath returns the path of the per-action denial marker. The file's
// contents (if non-empty) are surfaced as the Decision.Reason.
func DeniedPath(sessionDir, actionID string) string {
	return filepath.Join(sessionDir, actionID+".denied")
}

// FirstPending reads <sessionDir>/pending.json and returns its action_id,
// for callers that want to approve "whatever is waiting." Empty string +
// nil error when there is no pending action.
func FirstPending(sessionDir string) (string, error) {
	p, err := ReadPending(sessionDir)
	if err != nil {
		return "", err
	}
	if p == nil {
		return "", nil
	}
	return p.ActionID, nil
}

// WritePending atomically writes <sessionDir>/<p.ActionID>.pending.json and
// refreshes the <sessionDir>/pending.json pointer without overwriting or
// hiding other concurrent per-action pending files in the same session.
func WritePending(sessionDir string, p Pending) error {
	if err := validateActionID(p.ActionID); err != nil {
		return err
	}
	if strings.TrimSpace(p.SessionID) == "" {
		return errors.New("hitl: SessionID is required")
	}
	if strings.TrimSpace(p.Action) == "" {
		p.Action = "hitl"
	}
	if strings.TrimSpace(p.RequestedAt) == "" {
		p.RequestedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		return fmt.Errorf("hitl dir: %w", err)
	}
	body, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal pending: %w", err)
	}
	if err := writeFileAtomic(PendingPath(sessionDir, p.ActionID), body, 0o644); err != nil {
		return fmt.Errorf("write pending: %w", err)
	}
	// Best-effort pointer refresh for legacy consumers; per-action file is authoritative.
	_ = writeFileAtomic(filepath.Join(sessionDir, "pending.json"), body, 0o644)
	return nil
}

// ClearPending removes <sessionDir>/<actionID>.pending.json and updates the
// legacy <sessionDir>/pending.json pointer: if it pointed to actionID, it is
// refreshed to the newest remaining pending request (or removed when none remain).
func ClearPending(sessionDir, actionID string) {
	if validateActionID(actionID) != nil {
		return
	}
	_ = os.Remove(PendingPath(sessionDir, actionID))
	ptrPath := filepath.Join(sessionDir, "pending.json")
	b, err := os.ReadFile(ptrPath)
	if err != nil {
		return
	}
	var pp Pending
	if json.Unmarshal(b, &pp) != nil || pp.ActionID != actionID {
		return
	}
	if next, nerr := readNewestPerActionPending(sessionDir); nerr == nil && next != nil {
		if body, merr := json.MarshalIndent(next, "", "  "); merr == nil {
			_ = writeFileAtomic(ptrPath, body, 0o644)
			return
		}
	}
	_ = os.Remove(ptrPath)
}

// ConsumeMarkers removes the .approved, .denied, and per-action .pending.json
// files for actionID and refreshes the session's pending.json pointer.
func ConsumeMarkers(sessionDir, actionID string) {
	if validateActionID(actionID) != nil {
		return
	}
	_ = os.Remove(ApprovedPath(sessionDir, actionID))
	_ = os.Remove(DeniedPath(sessionDir, actionID))
	ClearPending(sessionDir, actionID)
}

// ReadPendingAction parses <sessionDir>/<actionID>.pending.json into a *Pending.
// Returns (nil, nil) when that specific action is not pending on disk.
func ReadPendingAction(sessionDir, actionID string) (*Pending, error) {
	if err := validateActionID(actionID); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(PendingPath(sessionDir, actionID))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var p Pending
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("parse %s.pending.json: %w", actionID, err)
	}
	if strings.TrimSpace(p.ActionID) == "" {
		p.ActionID = actionID
	}
	return &p, nil
}

// ReadPending returns the newest pending request in sessionDir. It inspects
// per-action `<actionID>.pending.json` files first so concurrent pending
// requests remain discoverable even after one clears `pending.json`, and falls
// back to legacy `<sessionDir>/pending.json` when no per-action files exist.
// Returns (nil, nil) when no pending action is on disk.
func ReadPending(sessionDir string) (*Pending, error) {
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	hasPerAction := false
	for _, e := range entries {
		if !e.IsDir() && isPerActionPendingFilename(e.Name()) {
			hasPerAction = true
			break
		}
	}
	if hasPerAction {
		return readNewestPerActionPending(sessionDir)
	}
	return readLegacyPendingFile(sessionDir)
}

func readLegacyPendingFile(sessionDir string) (*Pending, error) {
	b, err := os.ReadFile(filepath.Join(sessionDir, "pending.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var p Pending
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("parse pending.json: %w", err)
	}
	return &p, nil
}

type pendingWithMeta struct {
	pending *Pending
	reqAt   time.Time
	hasReq  bool
	modTime time.Time
}

func readNewestPerActionPending(sessionDir string) (*Pending, error) {
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var (
		best     *pendingWithMeta
		firstErr error
	)
	for _, e := range entries {
		if e.IsDir() || !isPerActionPendingFilename(e.Name()) {
			continue
		}
		actionID := strings.TrimSuffix(e.Name(), ".pending.json")
		p, perr := ReadPendingAction(sessionDir, actionID)
		if perr != nil {
			if firstErr == nil {
				firstErr = perr
			}
			continue
		}
		if p == nil {
			continue
		}
		var mod time.Time
		if info, ierr := e.Info(); ierr == nil {
			mod = info.ModTime()
		}
		reqAt, hasReq := parsePendingTime(p.RequestedAt)
		cand := &pendingWithMeta{pending: p, reqAt: reqAt, hasReq: hasReq, modTime: mod}
		if best == nil || isNewerPending(cand, best) {
			best = cand
		}
	}
	if best != nil {
		return best.pending, nil
	}
	return nil, firstErr
}

func isNewerPending(a, b *pendingWithMeta) bool {
	if a.hasReq && b.hasReq && !a.reqAt.Equal(b.reqAt) {
		return a.reqAt.After(b.reqAt)
	}
	if !a.modTime.Equal(b.modTime) {
		return a.modTime.After(b.modTime)
	}
	return a.pending.ActionID > b.pending.ActionID
}

func parsePendingTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func isPerActionPendingFilename(name string) bool {
	if !strings.HasSuffix(name, ".pending.json") {
		return false
	}
	if strings.Contains(name, ".tmp.") {
		return false
	}
	stem := strings.TrimSuffix(name, ".pending.json")
	return stem != ""
}

func validateActionID(actionID string) error {
	id := strings.TrimSpace(actionID)
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\") {
		return fmt.Errorf("hitl: invalid action_id %q", actionID)
	}
	return nil
}

// ListPending walks <stateDir>/hitl/<session>/ across every session directory
// and returns all pending records. Within each session directory it enumerates
// every `<actionID>.pending.json` file (so concurrent HITL requests in the same
// session are all returned without overwriting or hiding each other), falling
// back to legacy `pending.json` only when no per-action files exist. Results
// are deduplicated by ActionID within each session; unreadable / malformed
// files are skipped silently so one corrupt file never blocks listing the rest.
// Returns (nil, nil) when <stateDir>/hitl does not exist.
func ListPending(stateDir string) ([]*Pending, error) {
	root := filepath.Join(stateDir, "hitl")
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []*Pending
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		sessionID := e.Name()
		sessionDir := filepath.Join(root, sessionID)
		items := listSessionPending(sessionDir, sessionID)
		out = append(out, items...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].SessionID != out[j].SessionID {
			return out[i].SessionID < out[j].SessionID
		}
		ti, oki := parsePendingTime(out[i].RequestedAt)
		tj, okj := parsePendingTime(out[j].RequestedAt)
		if oki && okj && !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return out[i].ActionID < out[j].ActionID
	})
	return out, nil
}

func listSessionPending(sessionDir, sessionID string) []*Pending {
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		return nil
	}
	var perActionNames []string
	for _, e := range entries {
		if !e.IsDir() && isPerActionPendingFilename(e.Name()) {
			perActionNames = append(perActionNames, e.Name())
		}
	}
	if len(perActionNames) == 0 {
		p, err := readLegacyPendingFile(sessionDir)
		if err != nil || p == nil {
			return nil
		}
		if strings.TrimSpace(p.SessionID) == "" {
			p.SessionID = sessionID
		}
		return []*Pending{p}
	}

	seen := make(map[string]bool, len(perActionNames))
	out := make([]*Pending, 0, len(perActionNames))
	for _, name := range perActionNames {
		actionID := strings.TrimSuffix(name, ".pending.json")
		p, perr := ReadPendingAction(sessionDir, actionID)
		if perr != nil || p == nil {
			continue
		}
		if strings.TrimSpace(p.SessionID) == "" {
			p.SessionID = sessionID
		}
		if seen[p.ActionID] {
			continue
		}
		seen[p.ActionID] = true
		out = append(out, p)
	}
	return out
}

// WriteApproval drops the .approved marker for an action. Used by
// `uta hitl approve` (or any external orchestrator) to unblock the gate's
// async polling loop.
func WriteApproval(sessionDir, actionID string) error {
	return WriteApprovalChoice(sessionDir, actionID, "")
}

// writeFileAtomic writes data to a sibling temp file and renames it into place
// so async pollers never observe a 0-byte truncated file mid-write.
func writeFileAtomic(dst string, data []byte, perm os.FileMode) error {
	tmp := fmt.Sprintf("%s.tmp.%s", dst, uuid.NewString())
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// WriteApprovalChoice drops the .approved marker with an optional chosen
// option payload (used by `gate choose` via `uta hitl approve --option X`).
func WriteApprovalChoice(sessionDir, actionID, option string) error {
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		return err
	}
	return writeFileAtomic(ApprovedPath(sessionDir, actionID), []byte(option), 0o644)
}

// WriteDenial drops the .denied marker with an optional reason. Empty
// reason still denies — the file's mere existence is the signal.
func WriteDenial(sessionDir, actionID, reason string) error {
	if err := os.MkdirAll(sessionDir, 0o755); err != nil {
		return err
	}
	return writeFileAtomic(DeniedPath(sessionDir, actionID), []byte(reason), 0o644)
}

// isTerminal reports whether r is a *os.File pointing at a TTY.
func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	return isatty.IsTerminal(f.Fd())
}

func dashIfEmpty(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// matchOption resolves a typed answer to one of the options: the option's
// exact text, or its 1-based number in the list.
func matchOption(answer string, options []string) (string, bool) {
	for _, opt := range options {
		if opt == answer {
			return opt, true
		}
	}
	for i, opt := range options {
		if answer == fmt.Sprint(i+1) {
			return opt, true
		}
	}
	return "", false
}
