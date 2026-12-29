package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/policy"
	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

const (
	// StatusAwaitingPlanApproval marks a run paused in Plan Studio awaiting operator approval.
	StatusAwaitingPlanApproval = "awaiting_plan_approval"
	// StatusAwaitingBreakpoint marks a run paused before a DAG node breakpoint.
	StatusAwaitingBreakpoint = "awaiting_breakpoint"

	trajectoryKindStatePatched trajectory.Kind = "state_patched"

	maxPlanComments     = 64
	maxPlanCommentBytes = 4096
)

// ErrPlanCancelled is returned to Supervisor.Run via RunRequest.ApprovePlan
// when an operator cancels a proposed plan in Web Plan Studio.
var ErrPlanCancelled = errors.New("plan cancelled by operator in Plan Studio")

// PlanStudioComment is an inline review comment attached either to a specific
// subtask (SubtaskID != "") or to the entire plan (SubtaskID == "").
type PlanStudioComment struct {
	SubtaskID string `json:"subtask_id,omitempty"`
	Author    string `json:"author,omitempty"`
	Body      string `json:"body"`
}

// UnmarshalJSON accepts either a structured object ({subtask_id, author, body|text})
// or a plain JSON string ("please include unit tests").
func (c *PlanStudioComment) UnmarshalJSON(data []byte) error {
	var rawStr string
	if err := json.Unmarshal(data, &rawStr); err == nil {
		c.Body = rawStr
		return nil
	}
	var obj struct {
		SubtaskID string `json:"subtask_id"`
		Author    string `json:"author"`
		Body      string `json:"body"`
		Text      string `json:"text"`
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}
	c.SubtaskID = obj.SubtaskID
	c.Author = obj.Author
	c.Body = firstNonEmptyStr(obj.Body, obj.Text)
	return nil
}

// PlanStudioSubtask is the operator-editable representation of a DAG subtask
// served by GET /api/runs/{id}/plan and accepted by POST /api/runs/{id}/plan.
type PlanStudioSubtask struct {
	ID           string              `json:"id"`
	Title        string              `json:"title,omitempty"`
	Description  string              `json:"description"`
	Prompt       string              `json:"prompt,omitempty"`
	Worker       string              `json:"worker,omitempty"`
	Needs        []string            `json:"needs,omitempty"`
	FilesTouched []string            `json:"files_touched,omitempty"`
	VerifyCmd    string              `json:"verify_cmd,omitempty"`
	RetryGate    bool                `json:"retry_gate,omitempty"`
	Isolation    string              `json:"isolation,omitempty"`
	Comments     []PlanStudioComment `json:"comments,omitempty"`
}

// PendingPlanSnapshot is the JSON payload returned by GET /api/runs/{id}/plan.
type PendingPlanSnapshot struct {
	SessionID        string              `json:"session_id"`
	Status           string              `json:"status"`
	Goal             string              `json:"goal"`
	DefaultWorker    string              `json:"default_worker"`
	CreatedAt        time.Time           `json:"created_at"`
	Subtasks         []PlanStudioSubtask `json:"subtasks"`
	Comments         []PlanStudioComment `json:"comments"`
	AvailableWorkers []string            `json:"available_workers"`
}

type planDecision struct {
	approved bool
	plan     engine.Plan
	err      error
}

type pendingPlanEntry struct {
	sessionID        string
	goal             string
	defaultWorker    string
	availableWorkers []string
	createdAt        time.Time
	proposed         engine.Plan
	decisionCh       chan planDecision
	decided          bool
}

type pendingPlanRegistry struct {
	mu      sync.Mutex
	entries map[string]*pendingPlanEntry
}

func newPendingPlanRegistry() *pendingPlanRegistry {
	return &pendingPlanRegistry{entries: map[string]*pendingPlanEntry{}}
}

func (r *pendingPlanRegistry) Put(entry *pendingPlanEntry) {
	if r == nil || entry == nil || entry.sessionID == "" {
		return
	}
	r.mu.Lock()
	r.entries[entry.sessionID] = entry
	r.mu.Unlock()
}

func (r *pendingPlanRegistry) Get(sessionID string) (*pendingPlanEntry, bool) {
	if r == nil || sessionID == "" {
		return nil, false
	}
	r.mu.Lock()
	ent, ok := r.entries[sessionID]
	r.mu.Unlock()
	return ent, ok
}

func (r *pendingPlanRegistry) Remove(sessionID string) {
	if r == nil || sessionID == "" {
		return
	}
	r.mu.Lock()
	delete(r.entries, sessionID)
	r.mu.Unlock()
}

func (r *pendingPlanRegistry) Resolve(sessionID string, dec planDecision) bool {
	if r == nil || sessionID == "" {
		return false
	}
	r.mu.Lock()
	ent, ok := r.entries[sessionID]
	if !ok || ent == nil || ent.decided {
		r.mu.Unlock()
		return false
	}
	ent.decided = true
	delete(r.entries, sessionID)
	ch := ent.decisionCh
	r.mu.Unlock()

	select {
	case ch <- dec:
	default:
	}
	return true
}

func (r *pendingPlanRegistry) Snapshot(sessionID string) (PendingPlanSnapshot, bool) {
	if r == nil || sessionID == "" {
		return PendingPlanSnapshot{}, false
	}
	r.mu.Lock()
	ent, ok := r.entries[sessionID]
	if !ok || ent == nil || ent.decided {
		r.mu.Unlock()
		return PendingPlanSnapshot{}, false
	}
	subtasks := make([]PlanStudioSubtask, len(ent.proposed.Subtasks))
	for i, sp := range ent.proposed.Subtasks {
		verifyCmd := ""
		retryGate := false
		if sp.Gate != nil {
			verifyCmd = sp.Gate.Cmd
			retryGate = sp.Gate.RetryProducer
		}
		needs := append([]string(nil), sp.Needs...)
		if needs == nil {
			needs = []string{}
		}
		files := append([]string(nil), sp.FilesTouched...)
		worker := sp.Worker
		if worker == "" {
			worker = ent.defaultWorker
		}
		subtasks[i] = PlanStudioSubtask{
			ID:           sp.ID,
			Title:        sp.Title,
			Description:  sp.Prompt,
			Prompt:       sp.Prompt,
			Worker:       worker,
			Needs:        needs,
			FilesTouched: files,
			VerifyCmd:    verifyCmd,
			RetryGate:    retryGate,
			Isolation:    sp.Isolation,
			Comments:     []PlanStudioComment{},
		}
	}
	avail := append([]string(nil), ent.availableWorkers...)
	if avail == nil {
		avail = []string{}
	}
	snap := PendingPlanSnapshot{
		SessionID:        ent.sessionID,
		Status:           StatusAwaitingPlanApproval,
		Goal:             ent.goal,
		DefaultWorker:    ent.defaultWorker,
		CreatedAt:        ent.createdAt,
		Subtasks:         subtasks,
		Comments:         []PlanStudioComment{},
		AvailableWorkers: avail,
	}
	r.mu.Unlock()
	return snap, true
}

// ---------------------------------------------------------------------------
// Breakpoint Registry

type breakpointRegistry struct {
	mu    sync.Mutex
	gates map[string]*engine.BreakpointGate
}

func newBreakpointRegistry() *breakpointRegistry {
	return &breakpointRegistry{gates: map[string]*engine.BreakpointGate{}}
}

func (r *breakpointRegistry) Put(sessionID string, gate *engine.BreakpointGate) {
	if r == nil || sessionID == "" || gate == nil {
		return
	}
	r.mu.Lock()
	r.gates[sessionID] = gate
	r.mu.Unlock()
}

func (r *breakpointRegistry) Get(sessionID string) (*engine.BreakpointGate, bool) {
	if r == nil || sessionID == "" {
		return nil, false
	}
	r.mu.Lock()
	g, ok := r.gates[sessionID]
	r.mu.Unlock()
	return g, ok
}

func (r *breakpointRegistry) Remove(sessionID string) {
	if r == nil || sessionID == "" {
		return
	}
	r.mu.Lock()
	delete(r.gates, sessionID)
	r.mu.Unlock()
}

// RegisterBreakpointGate attaches an engine.BreakpointGate to sessionID so
// GET/POST /api/runs/{id}/breakpoint and SSE breakpoint events stay live.
func (s *Server) RegisterBreakpointGate(sessionID string, gate *engine.BreakpointGate) {
	if s == nil || sessionID == "" || gate == nil {
		return
	}
	s.wireBreakpointGate(sessionID, gate)
	s.breakpoints.Put(sessionID, gate)
}

// UnregisterBreakpointGate detaches the BreakpointGate for sessionID when the run completes.
func (s *Server) UnregisterBreakpointGate(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	s.breakpoints.Remove(sessionID)
}

// BreakpointGate looks up the registered engine.BreakpointGate for sessionID.
func (s *Server) BreakpointGate(sessionID string) (*engine.BreakpointGate, bool) {
	if s == nil || sessionID == "" {
		return nil, false
	}
	return s.breakpoints.Get(sessionID)
}

func (s *Server) wireBreakpointGate(sessionID string, gate *engine.BreakpointGate) {
	if gate == nil {
		return
	}
	gate.SetOnStateChange(func(state string, snap *engine.BreakpointSnapshot) {
		switch state {
		case StatusAwaitingBreakpoint:
			s.setSessionStatus(sessionID, StatusAwaitingBreakpoint)
			s.activeRuns.SetStatus(sessionID, StatusAwaitingBreakpoint)
			payload := map[string]any{
				"session_id": sessionID,
				"status":     StatusAwaitingBreakpoint,
			}
			if snap != nil {
				payload["breakpoint"] = snap
				payload["spec_id"] = snap.SpecID
			}
			s.hub.BroadcastEvent("breakpoint_hit", sessionID, payload)
		case "running":
			s.setSessionStatus(sessionID, "running")
			s.activeRuns.SetStatus(sessionID, "running")
			s.hub.BroadcastEvent("breakpoint_resolved", sessionID, map[string]any{
				"session_id": sessionID,
				"status":     "running",
				"action":     string(engine.BreakpointContinue),
			})
		case "aborted", "cancelled":
			s.hub.BroadcastEvent("breakpoint_resolved", sessionID, map[string]any{
				"session_id": sessionID,
				"status":     state,
				"action":     string(engine.BreakpointAbort),
			})
		}
	})
}

// ---------------------------------------------------------------------------
// Plan Studio ApprovePlan Hook & Route Handlers

func (s *Server) registerPlanStudioRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/runs/{id}/plan", s.handleRunPlanGet)
	mux.HandleFunc("POST /api/runs/{id}/plan", s.handleRunPlanDecision)
	mux.HandleFunc("GET /api/runs/{id}/breakpoint", s.handleRunBreakpointGet)
	mux.HandleFunc("POST /api/runs/{id}/breakpoint", s.handleRunBreakpointAction)
}

// PlanApprovalHook returns an engine.RunRequest.ApprovePlan callback backed by
// this server's pendingPlans gate. It waits for sessionIDFn to resolve the
// created session ID, transitions the session to awaiting_plan_approval, emits
// a live SSE `plan_pending` event, and blocks cleanly without busy polling
// until POST /api/runs/{id}/plan approves/cancels or ctx is cancelled.
func (s *Server) PlanApprovalHook(
	sessionIDFn func(ctx context.Context) (string, error),
	goal, defaultWorker string,
	availableWorkers []string,
) func(ctx context.Context, plan engine.Plan) (engine.Plan, error) {
	return func(ctx context.Context, proposed engine.Plan) (engine.Plan, error) {
		sid, err := sessionIDFn(ctx)
		if err != nil {
			return engine.Plan{}, err
		}
		if sid == "" {
			return engine.Plan{}, errors.New("plan studio: session id unavailable")
		}

		clonedSubtasks := make([]engine.SubtaskSpec, len(proposed.Subtasks))
		copy(clonedSubtasks, proposed.Subtasks)
		entry := &pendingPlanEntry{
			sessionID:        sid,
			goal:             goal,
			defaultWorker:    defaultWorker,
			availableWorkers: append([]string(nil), availableWorkers...),
			createdAt:        time.Now().UTC(),
			proposed:         engine.Plan{Subtasks: clonedSubtasks},
			decisionCh:       make(chan planDecision, 1),
		}
		s.pendingPlans.Put(entry)
		s.setSessionStatus(sid, StatusAwaitingPlanApproval)
		s.activeRuns.SetStatus(sid, StatusAwaitingPlanApproval)

		snap, _ := s.pendingPlans.Snapshot(sid)
		s.hub.BroadcastEvent("plan_pending", sid, map[string]any{
			"session_id":        sid,
			"status":            StatusAwaitingPlanApproval,
			"goal":              goal,
			"subtasks_count":    len(snap.Subtasks),
			"subtasks":          snap.Subtasks,
			"available_workers": snap.AvailableWorkers,
		})

		select {
		case dec := <-entry.decisionCh:
			if !dec.approved {
				err := dec.err
				if err == nil {
					err = ErrPlanCancelled
				}
				s.hub.BroadcastEvent("plan_resolved", sid, map[string]any{
					"session_id": sid,
					"action":     "cancel",
					"status":     "cancelled",
				})
				return engine.Plan{}, err
			}
			s.setSessionStatus(sid, "running")
			s.activeRuns.SetStatus(sid, "running")
			s.hub.BroadcastEvent("plan_resolved", sid, map[string]any{
				"session_id":     sid,
				"action":         "approve",
				"status":         "running",
				"subtasks_count": len(dec.plan.Subtasks),
			})
			return dec.plan, nil

		case <-ctx.Done():
			s.pendingPlans.Remove(sid)
			s.hub.BroadcastEvent("plan_resolved", sid, map[string]any{
				"session_id": sid,
				"action":     "cancel",
				"status":     "cancelled",
			})
			return engine.Plan{}, ctx.Err()
		}
	}
}

func (s *Server) resolveRunOrSessionID(rawID string) (string, bool) {
	id := strings.TrimSpace(rawID)
	if id == "" {
		return "", false
	}
	if _, ok := s.pendingPlans.Get(id); ok {
		return id, true
	}
	if _, ok := s.breakpoints.Get(id); ok {
		return id, true
	}
	if s.deps.Store != nil {
		if resolved, err := s.deps.Store.ResolveSessionID(id); err == nil && resolved != "" {
			return resolved, true
		}
	}
	return id, false
}

func (s *Server) handleRunPlanGet(w http.ResponseWriter, r *http.Request) {
	rawID := strings.TrimSpace(r.PathValue("id"))
	if !isSafeID(rawID) {
		writeJSONError(w, http.StatusBadRequest, "invalid session id")
		return
	}
	resolvedID, _ := s.resolveRunOrSessionID(rawID)
	snap, ok := s.pendingPlans.Snapshot(resolvedID)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "no pending plan awaiting approval for this session")
		return
	}
	writeJSONRedacted(w, http.StatusOK, snap)
}

func (s *Server) handleRunPlanDecision(w http.ResponseWriter, r *http.Request) {
	if !IsSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	rawID := strings.TrimSpace(r.PathValue("id"))
	if !isSafeID(rawID) {
		writeJSONError(w, http.StatusBadRequest, "invalid session id")
		return
	}
	var req struct {
		Action   string              `json:"action"`
		Subtasks []PlanStudioSubtask `json:"subtasks,omitempty"`
		Comments []PlanStudioComment `json:"comments,omitempty"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}

	resolvedID, _ := s.resolveRunOrSessionID(rawID)
	entry, ok := s.pendingPlans.Get(resolvedID)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "no pending plan awaiting approval for this session")
		return
	}

	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "cancel":
		if !s.pendingPlans.Resolve(resolvedID, planDecision{approved: false, err: ErrPlanCancelled}) {
			writeJSONError(w, http.StatusConflict, "plan was already resolved")
			return
		}
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"ok":         true,
			"session_id": resolvedID,
			"action":     "cancel",
			"status":     "cancelled",
		})
		return

	case "approve":
		editedPlan, err := s.validateAndBuildApprovedPlan(entry, req.Subtasks, req.Comments)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !s.pendingPlans.Resolve(resolvedID, planDecision{approved: true, plan: editedPlan}) {
			writeJSONError(w, http.StatusConflict, "plan was already resolved")
			return
		}
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"ok":             true,
			"session_id":     resolvedID,
			"action":         "approve",
			"status":         "running",
			"subtasks_count": len(editedPlan.Subtasks),
		})
		return

	default:
		writeJSONError(w, http.StatusBadRequest, "action must be \"approve\" or \"cancel\"")
	}
}

func (s *Server) validateAndBuildApprovedPlan(
	entry *pendingPlanEntry,
	submitted []PlanStudioSubtask,
	topComments []PlanStudioComment,
) (engine.Plan, error) {
	if len(topComments) > maxPlanComments {
		return engine.Plan{}, fmt.Errorf("too many plan comments (max %d)", maxPlanComments)
	}
	origByID := make(map[string]engine.SubtaskSpec, len(entry.proposed.Subtasks))
	for _, sp := range entry.proposed.Subtasks {
		origByID[sp.ID] = sp
	}

	var specs []engine.SubtaskSpec
	commentsBySubtask := map[string][]PlanStudioComment{}
	var globalComments []PlanStudioComment

	for _, c := range topComments {
		body := strings.TrimSpace(c.Body)
		if body == "" {
			continue
		}
		if len(body) > maxPlanCommentBytes {
			return engine.Plan{}, fmt.Errorf("plan comment exceeds max length (%d bytes)", maxPlanCommentBytes)
		}
		clean := PlanStudioComment{
			SubtaskID: strings.TrimSpace(c.SubtaskID),
			Author:    strings.TrimSpace(c.Author),
			Body:      body,
		}
		if clean.SubtaskID == "" {
			globalComments = append(globalComments, clean)
		} else {
			commentsBySubtask[clean.SubtaskID] = append(commentsBySubtask[clean.SubtaskID], clean)
		}
	}

	if len(submitted) == 0 {
		specs = make([]engine.SubtaskSpec, len(entry.proposed.Subtasks))
		copy(specs, entry.proposed.Subtasks)
	} else {
		if len(submitted) > maxRunSubtasks {
			return engine.Plan{}, fmt.Errorf("plan has %d subtasks (max %d)", len(submitted), maxRunSubtasks)
		}
		specs = make([]engine.SubtaskSpec, 0, len(submitted))
		for i, st := range submitted {
			id := strings.TrimSpace(st.ID)
			if id == "" {
				return engine.Plan{}, fmt.Errorf("subtask %d has empty id", i)
			}
			desc := strings.TrimSpace(firstNonEmptyStr(st.Description, st.Prompt))
			if desc == "" {
				return engine.Plan{}, fmt.Errorf("subtask %q has empty description", id)
			}
			worker := strings.TrimSpace(st.Worker)
			if worker != "" {
				if err := s.validatePlanWorker(entry, worker); err != nil {
					return engine.Plan{}, fmt.Errorf("subtask %q: %w", id, err)
				}
			}
			title := strings.TrimSpace(st.Title)
			if title == "" {
				if orig, ok := origByID[id]; ok && orig.Title != "" {
					title = orig.Title
				} else {
					title = id
				}
			}

			var needs []string
			seenNeed := map[string]bool{}
			for _, dep := range st.Needs {
				d := strings.TrimSpace(dep)
				if d == "" || seenNeed[d] {
					continue
				}
				seenNeed[d] = true
				needs = append(needs, d)
			}

			spec := engine.SubtaskSpec{
				ID:           id,
				Title:        title,
				Prompt:       desc,
				Worker:       worker,
				Needs:        needs,
				FilesTouched: append([]string(nil), st.FilesTouched...),
				Isolation:    strings.TrimSpace(st.Isolation),
			}
			if orig, ok := origByID[id]; ok {
				spec.Timeout = orig.Timeout
				spec.PriorNeeds = append([]string(nil), orig.PriorNeeds...)
				if spec.Isolation == "" {
					spec.Isolation = orig.Isolation
				}
			}

			verifyCmd := strings.TrimSpace(st.VerifyCmd)
			if verifyCmd != "" {
				gate := &engine.Gate{
					Cmd:           verifyCmd,
					RetryProducer: st.RetryGate,
				}
				if orig, ok := origByID[id]; ok && orig.Gate != nil {
					gate.Timeout = orig.Gate.Timeout
					gate.MaxRetries = orig.Gate.MaxRetries
					if !st.RetryGate && orig.Gate.Cmd == verifyCmd {
						gate.RetryProducer = orig.Gate.RetryProducer
					}
				}
				spec.Gate = gate
			}

			if len(st.Comments) > maxPlanComments {
				return engine.Plan{}, fmt.Errorf("subtask %q has too many comments (max %d)", id, maxPlanComments)
			}
			for _, c := range st.Comments {
				body := strings.TrimSpace(c.Body)
				if body == "" {
					continue
				}
				if len(body) > maxPlanCommentBytes {
					return engine.Plan{}, fmt.Errorf("subtask %q comment exceeds max length (%d bytes)", id, maxPlanCommentBytes)
				}
				commentsBySubtask[id] = append(commentsBySubtask[id], PlanStudioComment{
					SubtaskID: id,
					Author:    strings.TrimSpace(c.Author),
					Body:      body,
				})
			}
			specs = append(specs, spec)
		}
	}

	// Validate DAG structure (valid IDs, non-empty prompts, existing deps, acyclicity)
	// before appending fenced review comments.
	if err := engine.ValidatePlanDAG(engine.Plan{Subtasks: specs}); err != nil {
		return engine.Plan{}, fmt.Errorf("invalid DAG plan: %w", err)
	}

	// Append inline review comments with OWASP ASI01 FenceUntrusted wrapping so
	// user/operator notes cannot inject raw control directives into workers.
	for i := range specs {
		combined := make([]PlanStudioComment, 0, len(globalComments)+len(commentsBySubtask[specs[i].ID]))
		combined = append(combined, globalComments...)
		combined = append(combined, commentsBySubtask[specs[i].ID]...)
		if len(combined) == 0 {
			continue
		}
		specs[i].Prompt = appendFencedPlanComments(specs[i].Prompt, combined)
	}

	return engine.Plan{Subtasks: specs}, nil
}

func (s *Server) validatePlanWorker(entry *pendingPlanEntry, worker string) error {
	if worker == "" || worker == entry.defaultWorker {
		return nil
	}
	if len(entry.availableWorkers) > 0 {
		if containsString(entry.availableWorkers, worker) {
			return nil
		}
		return fmt.Errorf("worker %q is not in available workers (%s)", worker, strings.Join(entry.availableWorkers, ", "))
	}
	if _, ok := s.resolveProvider(worker); ok {
		return nil
	}
	return fmt.Errorf("unknown worker %q", worker)
}

func appendFencedPlanComments(prompt string, comments []PlanStudioComment) string {
	var buf strings.Builder
	for i, c := range comments {
		cleanBody, _ := redact.String(strings.TrimSpace(c.Body))
		if cleanBody == "" {
			continue
		}
		if c.Author != "" {
			cleanAuthor, _ := redact.String(c.Author)
			fmt.Fprintf(&buf, "%d. [%s] %s\n", i+1, cleanAuthor, cleanBody)
		} else {
			fmt.Fprintf(&buf, "%d. %s\n", i+1, cleanBody)
		}
	}
	raw := strings.TrimSpace(buf.String())
	if raw == "" {
		return prompt
	}
	fenced := policy.FenceUntrusted("plan-studio-review", raw)
	return strings.TrimRight(prompt, "\n") + "\n\n## Plan Studio Review Comments\n" + fenced
}

// ---------------------------------------------------------------------------
// Node Breakpoint Endpoints (GET/POST /api/runs/{id}/breakpoint)

func (s *Server) handleRunBreakpointGet(w http.ResponseWriter, r *http.Request) {
	rawID := strings.TrimSpace(r.PathValue("id"))
	if !isSafeID(rawID) {
		writeJSONError(w, http.StatusBadRequest, "invalid session id")
		return
	}
	resolvedID, known := s.resolveRunOrSessionID(rawID)
	gate, hasGate := s.breakpoints.Get(resolvedID)
	if !hasGate {
		if !known {
			writeJSONError(w, http.StatusNotFound, "session not found")
			return
		}
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"session_id":   resolvedID,
			"active":       false,
			"state":        "idle",
			"pause_before": []string{},
		})
		return
	}
	snap, paused := gate.Current()
	pauseBefore := gate.PauseBefore()
	if pauseBefore == nil {
		pauseBefore = []string{}
	}
	resp := map[string]any{
		"session_id":   resolvedID,
		"active":       paused,
		"state":        gate.State(),
		"pause_before": pauseBefore,
	}
	if paused && snap != nil {
		resp["breakpoint"] = snap
	}
	writeJSONRedacted(w, http.StatusOK, resp)
}

func (s *Server) handleRunBreakpointAction(w http.ResponseWriter, r *http.Request) {
	if !IsSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	rawID := strings.TrimSpace(r.PathValue("id"))
	if !isSafeID(rawID) {
		writeJSONError(w, http.StatusBadRequest, "invalid session id")
		return
	}
	var req struct {
		Action       string              `json:"action"`
		StatePatches engine.StatePatches `json:"state_patches"`
		SpecID       string              `json:"spec_id,omitempty"`
		Reason       string              `json:"reason,omitempty"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}

	resolvedID, known := s.resolveRunOrSessionID(rawID)
	action := strings.ToLower(strings.TrimSpace(req.Action))

	switch action {
	case "add", "remove":
		specID := strings.TrimSpace(req.SpecID)
		if specID == "" {
			writeJSONError(w, http.StatusBadRequest, "spec_id is required for add/remove breakpoint action")
			return
		}
		gate, hasGate := s.breakpoints.Get(resolvedID)
		if !hasGate {
			if !known {
				writeJSONError(w, http.StatusNotFound, "session not found")
				return
			}
			if action == "remove" {
				writeJSONRedacted(w, http.StatusOK, map[string]any{
					"ok":           true,
					"session_id":   resolvedID,
					"action":       action,
					"pause_before": []string{},
				})
				return
			}
			gate = engine.NewBreakpointGate(nil)
			s.RegisterBreakpointGate(resolvedID, gate)
		}
		if action == "add" {
			if err := gate.AddBreakpoint(specID); err != nil {
				writeJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
		} else {
			gate.RemoveBreakpoint(specID)
		}
		pauseList := gate.PauseBefore()
		if pauseList == nil {
			pauseList = []string{}
		}
		s.hub.Notify()
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"ok":           true,
			"session_id":   resolvedID,
			"action":       action,
			"spec_id":      specID,
			"pause_before": pauseList,
		})
		return

	case string(engine.BreakpointContinue):
		gate, hasGate := s.breakpoints.Get(resolvedID)
		if !hasGate {
			writeJSONError(w, http.StatusNotFound, "no breakpoint gate registered for this session")
			return
		}
		if err := req.StatePatches.Validate(); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		var records []engine.StatePatchRecord
		if !req.StatePatches.IsEmpty() {
			var perr error
			records, perr = s.persistBreakpointPatches(resolvedID, req.StatePatches)
			if perr != nil {
				writeJSONError(w, http.StatusInternalServerError, perr.Error())
				return
			}
		}
		if err := gate.Continue(req.StatePatches); err != nil {
			if errors.Is(err, engine.ErrNoActiveBreakpoint) {
				writeJSONError(w, http.StatusConflict, "run is not currently paused at a breakpoint")
				return
			}
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if records == nil {
			records = []engine.StatePatchRecord{}
		}
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"ok":            true,
			"session_id":    resolvedID,
			"action":        "continue",
			"status":        "running",
			"patched":       !req.StatePatches.IsEmpty(),
			"patch_records": records,
		})
		return

	case string(engine.BreakpointAbort):
		gate, hasGate := s.breakpoints.Get(resolvedID)
		if !hasGate {
			writeJSONError(w, http.StatusNotFound, "no breakpoint gate registered for this session")
			return
		}
		if err := gate.Abort(req.Reason); err != nil {
			if errors.Is(err, engine.ErrNoActiveBreakpoint) {
				writeJSONError(w, http.StatusConflict, "run is not currently paused at a breakpoint")
				return
			}
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"ok":         true,
			"session_id": resolvedID,
			"action":     "abort",
			"status":     "aborted",
		})
		return

	default:
		writeJSONError(w, http.StatusBadRequest, "action must be \"continue\", \"abort\", \"add\", or \"remove\"")
	}
}

func (s *Server) persistBreakpointPatches(sessionID string, patches engine.StatePatches) ([]engine.StatePatchRecord, error) {
	var blobPut engine.BlobPutFunc
	if s.deps.Blobs != nil {
		blobPut = s.deps.Blobs.Put
	}
	var records []engine.StatePatchRecord
	if len(patches.SubtaskOutputs) > 0 {
		_, outRecs, err := patches.ApplyToOutcomes(nil, blobPut)
		if err != nil {
			return nil, err
		}
		records = append(records, outRecs...)
	}
	if len(patches.SubtaskPrompts) > 0 {
		promptRecs, err := patches.BuildPromptPatchRecords(nil, blobPut)
		if err != nil {
			return nil, err
		}
		records = append(records, promptRecs...)
	}
	if len(patches.WhiteboardKV) > 0 {
		s.applyWhiteboardPatches(sessionID, patches.WhiteboardKV)
		records = append(records, patches.BuildWhiteboardPatchRecords()...)
	}
	if len(records) > 0 {
		s.recordStatePatchedEvent(sessionID, nil, "", "", records, nil)
	}
	return records, nil
}

// ---------------------------------------------------------------------------
// Shared session status, whiteboard patch, and ledger provenance helpers

func (s *Server) setSessionStatus(sessionID, status string) {
	if s.deps.Store == nil || s.deps.Store.DB == nil || sessionID == "" {
		return
	}
	_, _ = s.deps.Store.DB.Exec(`UPDATE sessions SET status = ? WHERE id = ?`, status, sessionID)
	s.hub.Notify()
}

func (s *Server) applyWhiteboardPatches(sessionID string, kv map[string]string) {
	if len(kv) == 0 || s.deps.Store == nil || s.deps.Store.DB == nil {
		return
	}
	wb := whiteboard.New(s.deps.Store.DB)
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		val := strings.TrimSpace(kv[k])
		valJSON := val
		if !json.Valid([]byte(valJSON)) {
			b, err := json.Marshal(kv[k])
			if err != nil {
				continue
			}
			valJSON = string(b)
		}
		_, _ = wb.Set(whiteboard.Entry{
			Key:           k,
			ValueJSON:     valJSON,
			AuthorMode:    "state_patch",
			AuthorSession: sessionID,
			Ts:            time.Now().UTC(),
		})
	}
}

func (s *Server) recordStatePatchedEvent(
	sessionID string,
	rec *trajectory.Recorder,
	parentSessionID, throughSpecID string,
	records []engine.StatePatchRecord,
	pauseBefore []string,
) {
	if s.deps.Store == nil || sessionID == "" || len(records) == 0 {
		return
	}
	if _, err := s.deps.Store.GetSession(sessionID); err != nil {
		return
	}
	payloadMap := map[string]any{
		"patches":     records,
		"patch_count": len(records),
	}
	if parentSessionID != "" {
		payloadMap["parent_session_id"] = parentSessionID
	}
	if throughSpecID != "" {
		payloadMap["through_spec_id"] = throughSpecID
	}
	if len(pauseBefore) > 0 {
		payloadMap["pause_before"] = pauseBefore
	}
	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return
	}
	var seq int64
	if rec != nil {
		seq = rec.AllocSeq(sessionID)
	} else {
		var maxSeq int64
		if s.deps.Store.DB != nil {
			_ = s.deps.Store.DB.QueryRow(
				`SELECT COALESCE(MAX(seq), 0) FROM trajectory_events WHERE session_id = ?`,
				sessionID,
			).Scan(&maxSeq)
		}
		seq = maxSeq + 1
		rec = trajectory.NewRecorder(s.deps.Store)
	}
	rec.PersistSync(trajectory.Event{
		SessionID: sessionID,
		Seq:       seq,
		Ts:        time.Now().UTC(),
		Kind:      trajectoryKindStatePatched,
		Payload:   payload,
	})
	s.ledgerCache.Invalidate(sessionID)
	s.hub.Notify()
}
