package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// MaxStatePatchEntries caps the number of keys per patch map (or breakpoints).
	MaxStatePatchEntries = 64
	// MaxStatePatchKeyBytes caps whiteboard key length.
	MaxStatePatchKeyBytes = 128
	// MaxStatePatchValueBytes caps any single patched output, prompt, or whiteboard value.
	MaxStatePatchValueBytes = 512 * 1024
	// MaxStatePatchTotalBytes caps the combined size of all keys and values in a StatePatches payload.
	MaxStatePatchTotalBytes = 2 * 1024 * 1024
)

// BlobPutFunc abstracts content-addressed blob persistence (e.g. (*store.Blobs).Put).
type BlobPutFunc func(data []byte, ext string) (string, error)

// StatePatches carries operator-supplied counterfactual overrides applied when
// forking a session or resuming past a node breakpoint.
type StatePatches struct {
	SubtaskOutputs map[string]string `json:"subtask_outputs,omitempty"`
	SubtaskPrompts map[string]string `json:"subtask_prompts,omitempty"`
	WhiteboardKV   map[string]string `json:"whiteboard_kv,omitempty"`
}

// StatePatchRecord records tamper-evident provenance for a single counterfactual
// override persisted into the session trajectory ledger.
type StatePatchRecord struct {
	Kind         string    `json:"kind"` // "subtask_output" | "subtask_prompt" | "whiteboard_kv"
	Target       string    `json:"target"`
	OriginalHash string    `json:"original_hash,omitempty"`
	PatchedRef   string    `json:"patched_ref,omitempty"`
	PatchedHash  string    `json:"patched_hash"`
	OriginalLen  int       `json:"original_len"`
	PatchedLen   int       `json:"patched_len"`
	AppliedAt    time.Time `json:"applied_at"`
}

// IsEmpty reports whether no state overrides are present.
func (p StatePatches) IsEmpty() bool {
	return len(p.SubtaskOutputs) == 0 && len(p.SubtaskPrompts) == 0 && len(p.WhiteboardKV) == 0
}

// Clone returns a deep copy of p so callers can mutate maps safely without
// aliasing shared state.
func (p StatePatches) Clone() StatePatches {
	return StatePatches{
		SubtaskOutputs: cloneStringMap(p.SubtaskOutputs),
		SubtaskPrompts: cloneStringMap(p.SubtaskPrompts),
		WhiteboardKV:   cloneStringMap(p.WhiteboardKV),
	}
}

// Merge returns a deep-copied StatePatches combining p with other (keys in
// other overwrite matching keys in p).
func (p StatePatches) Merge(other StatePatches) StatePatches {
	out := p.Clone()
	if len(other.SubtaskOutputs) > 0 {
		if out.SubtaskOutputs == nil {
			out.SubtaskOutputs = make(map[string]string, len(other.SubtaskOutputs))
		}
		for k, v := range other.SubtaskOutputs {
			out.SubtaskOutputs[k] = v
		}
	}
	if len(other.SubtaskPrompts) > 0 {
		if out.SubtaskPrompts == nil {
			out.SubtaskPrompts = make(map[string]string, len(other.SubtaskPrompts))
		}
		for k, v := range other.SubtaskPrompts {
			out.SubtaskPrompts[k] = v
		}
	}
	if len(other.WhiteboardKV) > 0 {
		if out.WhiteboardKV == nil {
			out.WhiteboardKV = make(map[string]string, len(other.WhiteboardKV))
		}
		for k, v := range other.WhiteboardKV {
			out.WhiteboardKV[k] = v
		}
	}
	return out
}

// Validate enforces clean key formats, per-map entry limits, per-value byte
// caps, and an aggregate payload cap.
func (p StatePatches) Validate() error {
	if len(p.SubtaskOutputs) > MaxStatePatchEntries {
		return fmt.Errorf("state_patches.subtask_outputs has %d entries (max %d)", len(p.SubtaskOutputs), MaxStatePatchEntries)
	}
	if len(p.SubtaskPrompts) > MaxStatePatchEntries {
		return fmt.Errorf("state_patches.subtask_prompts has %d entries (max %d)", len(p.SubtaskPrompts), MaxStatePatchEntries)
	}
	if len(p.WhiteboardKV) > MaxStatePatchEntries {
		return fmt.Errorf("state_patches.whiteboard_kv has %d entries (max %d)", len(p.WhiteboardKV), MaxStatePatchEntries)
	}

	totalBytes := 0
	for k, v := range p.SubtaskOutputs {
		if !isValidSubtaskID(k) {
			return fmt.Errorf("state_patches.subtask_outputs has invalid subtask id %q (allowed: A-Z a-z 0-9 . _ -, max 64)", k)
		}
		if len(v) > MaxStatePatchValueBytes {
			return fmt.Errorf("state_patches.subtask_outputs[%q] exceeds max size (%d > %d bytes)", k, len(v), MaxStatePatchValueBytes)
		}
		totalBytes += len(k) + len(v)
	}
	for k, v := range p.SubtaskPrompts {
		if !isValidSubtaskID(k) {
			return fmt.Errorf("state_patches.subtask_prompts has invalid subtask id %q (allowed: A-Z a-z 0-9 . _ -, max 64)", k)
		}
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("state_patches.subtask_prompts[%q] must not be empty", k)
		}
		if len(v) > MaxStatePatchValueBytes {
			return fmt.Errorf("state_patches.subtask_prompts[%q] exceeds max size (%d > %d bytes)", k, len(v), MaxStatePatchValueBytes)
		}
		totalBytes += len(k) + len(v)
	}
	for k, v := range p.WhiteboardKV {
		if !isValidWhiteboardPatchKey(k) {
			return fmt.Errorf("state_patches.whiteboard_kv has invalid key %q", k)
		}
		if len(v) > MaxStatePatchValueBytes {
			return fmt.Errorf("state_patches.whiteboard_kv[%q] exceeds max size (%d > %d bytes)", k, len(v), MaxStatePatchValueBytes)
		}
		totalBytes += len(k) + len(v)
	}
	if totalBytes > MaxStatePatchTotalBytes {
		return fmt.Errorf("state_patches total payload size exceeds limit (%d > %d bytes)", totalBytes, MaxStatePatchTotalBytes)
	}
	return nil
}

// ApplyToSubtasks returns a cloned slice of specs with any matching
// SubtaskPrompts overrides applied without mutating the input slice.
func (p StatePatches) ApplyToSubtasks(specs []SubtaskSpec) []SubtaskSpec {
	if len(specs) == 0 {
		return nil
	}
	out := make([]SubtaskSpec, len(specs))
	for i, sp := range specs {
		cloned := cloneSubtaskSpec(sp)
		if patched, ok := p.SubtaskPrompts[cloned.ID]; ok && strings.TrimSpace(patched) != "" {
			cloned.Prompt = patched
		}
		out[i] = cloned
	}
	return out
}

// ApplyToOutcomes returns a cloned outcomes map with SubtaskOutputs overrides
// applied in deterministic key order. When blobPut is non-nil, each patched
// output is persisted content-addressed and its reference recorded on the
// returned StatePatchRecord slice.
func (p StatePatches) ApplyToOutcomes(outcomes map[string]SubtaskOutcome, blobPut BlobPutFunc) (map[string]SubtaskOutcome, []StatePatchRecord, error) {
	out := make(map[string]SubtaskOutcome, len(outcomes)+len(p.SubtaskOutputs))
	for k, v := range outcomes {
		out[k] = v
	}
	if len(p.SubtaskOutputs) == 0 {
		return out, nil, nil
	}

	keys := sortedMapKeys(p.SubtaskOutputs)
	records := make([]StatePatchRecord, 0, len(keys))
	now := time.Now().UTC()

	for _, specID := range keys {
		patchedVal := p.SubtaskOutputs[specID]
		orig, existed := out[specID]
		origHash := ""
		if existed && orig.Result != "" {
			origHash = sha256HexString(orig.Result)
		}
		patchedHash := sha256HexString(patchedVal)

		var patchedRef string
		if blobPut != nil {
			ref, err := blobPut([]byte(patchedVal), "txt")
			if err != nil {
				return nil, nil, fmt.Errorf("persist patched output for %q: %w", specID, err)
			}
			patchedRef = ref
		}

		updated := orig
		if !existed {
			updated = SubtaskOutcome{
				ID:    specID,
				Title: specID,
			}
		}
		updated.Result = patchedVal
		updated.Failed = false
		updated.Skipped = false
		out[specID] = updated

		records = append(records, StatePatchRecord{
			Kind:         "subtask_output",
			Target:       specID,
			OriginalHash: origHash,
			PatchedRef:   patchedRef,
			PatchedHash:  patchedHash,
			OriginalLen:  len(orig.Result),
			PatchedLen:   len(patchedVal),
			AppliedAt:    now,
		})
	}
	return out, records, nil
}

// ApplyToOutcomeSlice applies SubtaskOutputs overrides to an ordered slice of
// SubtaskOutcome values, preserving existing slice order and appending any
// newly injected spec IDs in deterministic sorted order.
func (p StatePatches) ApplyToOutcomeSlice(outcomes []SubtaskOutcome, blobPut BlobPutFunc) ([]SubtaskOutcome, []StatePatchRecord, error) {
	byID := make(map[string]SubtaskOutcome, len(outcomes))
	order := make([]string, 0, len(outcomes))
	for _, o := range outcomes {
		if o.ID != "" {
			if _, seen := byID[o.ID]; !seen {
				order = append(order, o.ID)
			}
			byID[o.ID] = o
		}
	}
	updatedMap, records, err := p.ApplyToOutcomes(byID, blobPut)
	if err != nil {
		return nil, nil, err
	}
	seen := make(map[string]bool, len(order))
	out := make([]SubtaskOutcome, 0, len(updatedMap))
	for _, id := range order {
		seen[id] = true
		out = append(out, updatedMap[id])
	}
	var extra []string
	for id := range updatedMap {
		if !seen[id] {
			extra = append(extra, id)
		}
	}
	sort.Strings(extra)
	for _, id := range extra {
		out = append(out, updatedMap[id])
	}
	return out, records, nil
}

// BuildPromptPatchRecords produces tamper-evident StatePatchRecord entries for
// SubtaskPrompts overrides, optionally persisting each patched prompt via blobPut.
func (p StatePatches) BuildPromptPatchRecords(origSpecs []SubtaskSpec, blobPut BlobPutFunc) ([]StatePatchRecord, error) {
	if len(p.SubtaskPrompts) == 0 {
		return nil, nil
	}
	origByID := make(map[string]SubtaskSpec, len(origSpecs))
	for _, sp := range origSpecs {
		origByID[sp.ID] = sp
	}
	keys := sortedMapKeys(p.SubtaskPrompts)
	records := make([]StatePatchRecord, 0, len(keys))
	now := time.Now().UTC()
	for _, specID := range keys {
		patchedPrompt := p.SubtaskPrompts[specID]
		origPrompt := origByID[specID].Prompt
		origHash := ""
		if origPrompt != "" {
			origHash = sha256HexString(origPrompt)
		}
		var patchedRef string
		if blobPut != nil {
			ref, err := blobPut([]byte(patchedPrompt), "txt")
			if err != nil {
				return nil, fmt.Errorf("persist patched prompt for %q: %w", specID, err)
			}
			patchedRef = ref
		}
		records = append(records, StatePatchRecord{
			Kind:         "subtask_prompt",
			Target:       specID,
			OriginalHash: origHash,
			PatchedRef:   patchedRef,
			PatchedHash:  sha256HexString(patchedPrompt),
			OriginalLen:  len(origPrompt),
			PatchedLen:   len(patchedPrompt),
			AppliedAt:    now,
		})
	}
	return records, nil
}

// BuildWhiteboardPatchRecords produces tamper-evident StatePatchRecord entries
// for WhiteboardKV overrides in deterministic key order.
func (p StatePatches) BuildWhiteboardPatchRecords() []StatePatchRecord {
	if len(p.WhiteboardKV) == 0 {
		return nil
	}
	keys := sortedMapKeys(p.WhiteboardKV)
	records := make([]StatePatchRecord, 0, len(keys))
	now := time.Now().UTC()
	for _, k := range keys {
		v := p.WhiteboardKV[k]
		records = append(records, StatePatchRecord{
			Kind:        "whiteboard_kv",
			Target:      k,
			PatchedHash: sha256HexString(v),
			PatchedLen:  len(v),
			AppliedAt:   now,
		})
	}
	return records
}

// ValidatePauseBefore trims, deduplicates, and validates a list of subtask
// spec IDs configured as pre-execution node breakpoints.
func ValidatePauseBefore(specIDs []string) ([]string, error) {
	if len(specIDs) == 0 {
		return nil, nil
	}
	if len(specIDs) > MaxStatePatchEntries {
		return nil, fmt.Errorf("pause_before has %d entries (max %d)", len(specIDs), MaxStatePatchEntries)
	}
	seen := make(map[string]bool, len(specIDs))
	out := make([]string, 0, len(specIDs))
	for _, raw := range specIDs {
		id := strings.TrimSpace(raw)
		if !isValidSubtaskID(id) {
			return nil, fmt.Errorf("pause_before has invalid subtask id %q (allowed: A-Z a-z 0-9 . _ -, max 64)", raw)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

// ValidatePlanDAG verifies that plan has at least one subtask, valid unique IDs,
// non-empty prompts, existing dependency references, and no cycles.
func ValidatePlanDAG(plan Plan) error {
	if len(plan.Subtasks) == 0 {
		return errors.New("plan must contain at least one subtask")
	}
	for i, s := range plan.Subtasks {
		if !isValidSubtaskID(s.ID) {
			return fmt.Errorf("subtask %d has invalid id %q (allowed: A-Z a-z 0-9 . _ -, max 64)", i, s.ID)
		}
		if strings.TrimSpace(s.Prompt) == "" {
			return fmt.Errorf("subtask %q has empty prompt", s.ID)
		}
	}
	return validateDAG(plan)
}

// ---------------------------------------------------------------------------
// Node Breakpoint Coordinator (BreakpointGate)

// BreakpointAction enumerates operator actions on a paused node breakpoint.
type BreakpointAction string

const (
	BreakpointContinue BreakpointAction = "continue"
	BreakpointAbort    BreakpointAction = "abort"
)

var (
	// ErrBreakpointAborted is returned by BreakpointGate.WaitIfNeeded when the
	// operator aborts a paused run at a node breakpoint.
	ErrBreakpointAborted = errors.New("run aborted at node breakpoint")
	// ErrNoActiveBreakpoint is returned when Continue/Abort is invoked while no
	// node is currently paused at a breakpoint.
	ErrNoActiveBreakpoint = errors.New("no active breakpoint")
)

// BreakpointSnapshot describes the run state surfaced to Web/CLI operators
// while execution is paused right before a DAG node (`awaiting_breakpoint`).
type BreakpointSnapshot struct {
	SessionID     string           `json:"session_id,omitempty"`
	SpecID        string           `json:"spec_id"`
	Title         string           `json:"title,omitempty"`
	Worker        string           `json:"worker,omitempty"`
	Prompt        string           `json:"prompt,omitempty"`
	Needs         []string         `json:"needs,omitempty"`
	PriorOutcomes []SubtaskOutcome `json:"prior_outcomes,omitempty"`
	PausedAt      time.Time        `json:"paused_at"`
	PauseBefore   []string         `json:"pause_before,omitempty"`
}

// BreakpointDecision is returned by BreakpointGate.WaitIfNeeded when the
// operator continues (optionally supplying StatePatches) or aborts.
type BreakpointDecision struct {
	Action       BreakpointAction `json:"action"`
	StatePatches StatePatches     `json:"state_patches,omitempty"`
	Reason       string           `json:"reason,omitempty"`
}

// BreakpointGate is a thread-safe, channel-synchronized coordinator that lets
// runDAG pause cleanly before any spec_id in PauseBefore, surface
// `awaiting_breakpoint` state to Web/CLI, accept updated StatePatches or
// Continue/Abort, and release cleanly with zero busy polling.
type BreakpointGate struct {
	turn chan struct{} // capacity-1 semaphore serializing concurrent breakpoint pauses

	mu          sync.Mutex
	pauseBefore map[string]bool
	state       string // "idle" | "awaiting_breakpoint" | "aborted"
	active      *BreakpointSnapshot
	resCh       chan BreakpointDecision
	aborted     bool
	onChange    func(state string, snap *BreakpointSnapshot)
}

// NewBreakpointGate creates a BreakpointGate pre-populated with pauseBefore spec IDs.
func NewBreakpointGate(pauseBefore []string) *BreakpointGate {
	m := make(map[string]bool, len(pauseBefore))
	for _, raw := range pauseBefore {
		id := strings.TrimSpace(raw)
		if id != "" {
			m[id] = true
		}
	}
	return &BreakpointGate{
		turn:        make(chan struct{}, 1),
		pauseBefore: m,
		state:       "idle",
	}
}

// SetOnStateChange registers an optional callback invoked outside the gate's
// mutex whenever the gate enters "awaiting_breakpoint" or transitions out
// ("running", "aborted", "cancelled").
func (g *BreakpointGate) SetOnStateChange(fn func(state string, snap *BreakpointSnapshot)) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.onChange = fn
	g.mu.Unlock()
}

// ShouldPause reports whether specID is currently configured as a breakpoint.
func (g *BreakpointGate) ShouldPause(specID string) bool {
	if g == nil {
		return false
	}
	id := strings.TrimSpace(specID)
	if id == "" {
		return false
	}
	g.mu.Lock()
	ok := g.pauseBefore[id]
	g.mu.Unlock()
	return ok
}

// AddBreakpoint adds specID to the gate's PauseBefore set.
func (g *BreakpointGate) AddBreakpoint(specID string) error {
	if g == nil {
		return errors.New("breakpoint gate is nil")
	}
	id := strings.TrimSpace(specID)
	if !isValidSubtaskID(id) {
		return fmt.Errorf("invalid breakpoint spec_id %q", specID)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.pauseBefore[id] && len(g.pauseBefore) >= MaxStatePatchEntries {
		return fmt.Errorf("maximum breakpoints reached (%d)", MaxStatePatchEntries)
	}
	g.pauseBefore[id] = true
	return nil
}

// RemoveBreakpoint removes specID from the gate's PauseBefore set.
func (g *BreakpointGate) RemoveBreakpoint(specID string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	delete(g.pauseBefore, strings.TrimSpace(specID))
	g.mu.Unlock()
}

// PauseBefore returns a sorted copy of all configured breakpoint spec IDs.
func (g *BreakpointGate) PauseBefore() []string {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	out := make([]string, 0, len(g.pauseBefore))
	for id := range g.pauseBefore {
		out = append(out, id)
	}
	g.mu.Unlock()
	sort.Strings(out)
	return out
}

// State reports the gate's current lifecycle state ("idle", "awaiting_breakpoint", or "aborted").
func (g *BreakpointGate) State() string {
	if g == nil {
		return "idle"
	}
	g.mu.Lock()
	st := g.state
	g.mu.Unlock()
	return st
}

// Current returns a deep copy of the active breakpoint snapshot if paused.
func (g *BreakpointGate) Current() (*BreakpointSnapshot, bool) {
	if g == nil {
		return nil, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active == nil {
		return nil, false
	}
	cp := cloneBreakpointSnapshot(*g.active)
	cp.PauseBefore = g.pauseBeforeLocked()
	return &cp, true
}

// WaitIfNeeded blocks without busy polling when snap.SpecID is configured in
// PauseBefore, surfacing `awaiting_breakpoint` state until Continue, Abort, or
// ctx cancellation occurs. Returns immediately with BreakpointContinue when
// snap.SpecID is not a breakpoint.
func (g *BreakpointGate) WaitIfNeeded(ctx context.Context, snap BreakpointSnapshot) (BreakpointDecision, error) {
	if g == nil || !g.ShouldPause(snap.SpecID) {
		return BreakpointDecision{Action: BreakpointContinue}, nil
	}

	// Acquire the single active-breakpoint turn while respecting cancellation.
	select {
	case g.turn <- struct{}{}:
	case <-ctx.Done():
		return BreakpointDecision{Action: BreakpointAbort, Reason: ctx.Err().Error()}, ctx.Err()
	}
	defer func() { <-g.turn }()

	g.mu.Lock()
	if g.aborted {
		g.mu.Unlock()
		return BreakpointDecision{Action: BreakpointAbort, Reason: ErrBreakpointAborted.Error()}, ErrBreakpointAborted
	}
	if !g.pauseBefore[strings.TrimSpace(snap.SpecID)] {
		g.mu.Unlock()
		return BreakpointDecision{Action: BreakpointContinue}, nil
	}
	if snap.PausedAt.IsZero() {
		snap.PausedAt = time.Now().UTC()
	}
	snapCopy := cloneBreakpointSnapshot(snap)
	snapCopy.PauseBefore = g.pauseBeforeLocked()

	resCh := make(chan BreakpointDecision, 1)
	g.active = &snapCopy
	g.resCh = resCh
	g.state = "awaiting_breakpoint"
	onChange := g.onChange
	g.mu.Unlock()

	if onChange != nil {
		notifySnap := cloneBreakpointSnapshot(snapCopy)
		onChange("awaiting_breakpoint", &notifySnap)
	}

	select {
	case dec := <-resCh:
		g.mu.Lock()
		g.active = nil
		g.resCh = nil
		if dec.Action == BreakpointAbort {
			g.aborted = true
			g.state = "aborted"
		} else {
			g.state = "idle"
		}
		cb := g.onChange
		g.mu.Unlock()

		if dec.Action == BreakpointAbort {
			if cb != nil {
				cb("aborted", nil)
			}
			if dec.Reason != "" {
				return dec, fmt.Errorf("%w: %s", ErrBreakpointAborted, dec.Reason)
			}
			return dec, ErrBreakpointAborted
		}
		if cb != nil {
			cb("running", nil)
		}
		return dec, nil

	case <-ctx.Done():
		g.mu.Lock()
		g.active = nil
		g.resCh = nil
		if !g.aborted {
			g.state = "idle"
		}
		cb := g.onChange
		g.mu.Unlock()

		if cb != nil {
			cb("cancelled", nil)
		}
		return BreakpointDecision{Action: BreakpointAbort, Reason: ctx.Err().Error()}, ctx.Err()
	}
}

// Continue releases the currently paused breakpoint with optional StatePatches.
func (g *BreakpointGate) Continue(patches StatePatches) error {
	if g == nil {
		return ErrNoActiveBreakpoint
	}
	if err := patches.Validate(); err != nil {
		return err
	}
	g.mu.Lock()
	ch := g.resCh
	if ch == nil {
		g.mu.Unlock()
		return ErrNoActiveBreakpoint
	}
	g.resCh = nil
	g.mu.Unlock()

	ch <- BreakpointDecision{
		Action:       BreakpointContinue,
		StatePatches: patches.Clone(),
	}
	return nil
}

// Abort releases the currently paused breakpoint with BreakpointAbort.
func (g *BreakpointGate) Abort(reason string) error {
	if g == nil {
		return ErrNoActiveBreakpoint
	}
	g.mu.Lock()
	ch := g.resCh
	if ch == nil {
		g.mu.Unlock()
		return ErrNoActiveBreakpoint
	}
	g.resCh = nil
	g.mu.Unlock()

	ch <- BreakpointDecision{
		Action: BreakpointAbort,
		Reason: strings.TrimSpace(reason),
	}
	return nil
}

// Resolve dispatches a BreakpointDecision to Continue or Abort.
func (g *BreakpointGate) Resolve(dec BreakpointDecision) error {
	switch BreakpointAction(strings.ToLower(strings.TrimSpace(string(dec.Action)))) {
	case BreakpointContinue:
		return g.Continue(dec.StatePatches)
	case BreakpointAbort:
		return g.Abort(dec.Reason)
	default:
		return fmt.Errorf("invalid breakpoint action %q (expected continue or abort)", dec.Action)
	}
}

func (g *BreakpointGate) pauseBeforeLocked() []string {
	out := make([]string, 0, len(g.pauseBefore))
	for id := range g.pauseBefore {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// ---------------------------------------------------------------------------
// Internal helpers

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneSubtaskSpec(sp SubtaskSpec) SubtaskSpec {
	out := sp
	if len(sp.Needs) > 0 {
		out.Needs = append([]string(nil), sp.Needs...)
	}
	if len(sp.FilesTouched) > 0 {
		out.FilesTouched = append([]string(nil), sp.FilesTouched...)
	}
	if len(sp.PriorNeeds) > 0 {
		out.PriorNeeds = append([]string(nil), sp.PriorNeeds...)
	}
	if sp.Gate != nil {
		g := *sp.Gate
		if len(sp.Gate.Args) > 0 {
			g.Args = append([]string(nil), sp.Gate.Args...)
		}
		out.Gate = &g
	}
	return out
}

func cloneBreakpointSnapshot(s BreakpointSnapshot) BreakpointSnapshot {
	out := s
	if len(s.Needs) > 0 {
		out.Needs = append([]string(nil), s.Needs...)
	}
	if len(s.PriorOutcomes) > 0 {
		out.PriorOutcomes = append([]SubtaskOutcome(nil), s.PriorOutcomes...)
	}
	if len(s.PauseBefore) > 0 {
		out.PauseBefore = append([]string(nil), s.PauseBefore...)
	}
	return out
}

func sortedMapKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sha256HexString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func isValidWhiteboardPatchKey(key string) bool {
	if key == "" || len(key) > MaxStatePatchKeyBytes {
		return false
	}
	if strings.TrimSpace(key) != key {
		return false
	}
	if strings.Contains(key, "..") {
		return false
	}
	for _, r := range key {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}
