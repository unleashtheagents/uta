package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/limits"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/steer"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

const (
	maxRunSubtasks  = 64
	runStartTimeout = 3 * time.Second
	// DefaultMaxConcurrentRuns caps concurrent supervisor runs / live forks
	// launched through the web control plane.
	DefaultMaxConcurrentRuns = 8
)

func (s *Server) registerRunRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/runs/active", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"runs": s.activeRuns.List(),
		})
	})
	mux.HandleFunc("POST /api/runs", s.handleRunLaunch)
	mux.HandleFunc("POST /api/runs/{id}/cancel", s.handleRunCancel)
	mux.HandleFunc("POST /api/missions/check", handleMissionCheck)
}

// ---------------------------------------------------------------------------
// Usage Guard Fallback

type usageGuardAdapter struct{ *limits.Guard }

func (g usageGuardAdapter) BeforeCall(ctx context.Context, name string) error {
	return g.Guard.BeforeCall(ctx, name)
}

func (g usageGuardAdapter) AfterCall(ctx context.Context, rec engine.UsageRecord) {
	g.Guard.AfterCall(ctx, limits.Entry{
		Ts: rec.Ts, Provider: rec.Provider, Role: string(rec.Role), SessionID: rec.SessionID,
		TokensIn: rec.TokensIn, TokensOut: rec.TokensOut, USDCents: rec.USDCents, USD: rec.USD,
	})
}

func (s *Server) resolveUsageGuard() engine.UsageHook {
	if s.deps.Usage != nil {
		return s.deps.Usage
	}
	if strings.TrimSpace(s.deps.GlobalHome) == "" {
		return nil
	}
	cfg, err := limits.Load(limits.File(s.deps.GlobalHome))
	if err != nil {
		fmt.Fprintln(s.errOut(), "warn: spend limits:", err)
	}
	return usageGuardAdapter{&limits.Guard{
		Config: cfg,
		Ledger: &limits.Ledger{Path: limits.LedgerFile(s.deps.GlobalHome)},
	}}
}

// ---------------------------------------------------------------------------
// Active Run Registry

// ActiveRun describes an in-flight supervisor run managed by this server.
type ActiveRun struct {
	SessionID     string    `json:"session_id"`
	Goal          string    `json:"goal"`
	Worker        string    `json:"worker"`
	Mode          string    `json:"mode,omitempty"`
	PrivacyShield string    `json:"privacy_shield,omitempty"`
	Status        string    `json:"status,omitempty"`
	StartedAt     time.Time `json:"started_at"`
	cancel        context.CancelFunc
}

// RunLaunchRequest is the JSON payload accepted by POST /api/runs.
type RunLaunchRequest struct {
	Goal          string   `json:"goal"`
	Mode          string   `json:"mode"`
	Worker        string   `json:"worker"`
	MaxSubtasks   int      `json:"max_subtasks"`
	Isolate       bool     `json:"isolate"`
	ReviewPlan    bool     `json:"review_plan"`
	PauseBefore   []string `json:"pause_before"`
	PrivacyShield string   `json:"privacy_shield"`
}

// ActiveRunRegistry tracks active runs and enforces a concurrency semaphore cap.
type ActiveRunRegistry struct {
	mu   sync.Mutex
	runs map[string]*ActiveRun
	sem  chan struct{}
}

// NewActiveRunRegistry constructs an ActiveRunRegistry with DefaultMaxConcurrentRuns.
func NewActiveRunRegistry() *ActiveRunRegistry {
	return NewActiveRunRegistryWithLimit(DefaultMaxConcurrentRuns)
}

// NewActiveRunRegistryWithLimit constructs an ActiveRunRegistry with a custom concurrency limit.
func NewActiveRunRegistryWithLimit(limit int) *ActiveRunRegistry {
	if limit <= 0 {
		limit = DefaultMaxConcurrentRuns
	}
	return &ActiveRunRegistry{
		runs: map[string]*ActiveRun{},
		sem:  make(chan struct{}, limit),
	}
}

// AcquireSlot attempts non-blocking acquisition of a concurrent-run semaphore slot.
func (reg *ActiveRunRegistry) AcquireSlot() bool {
	if reg == nil || reg.sem == nil {
		return true
	}
	select {
	case reg.sem <- struct{}{}:
		return true
	default:
		return false
	}
}

// ReleaseSlot releases a previously acquired concurrent-run slot.
func (reg *ActiveRunRegistry) ReleaseSlot() {
	if reg == nil || reg.sem == nil {
		return
	}
	select {
	case <-reg.sem:
	default:
	}
}

// Register records an active run by session ID.
func (reg *ActiveRunRegistry) Register(run *ActiveRun) {
	if reg == nil || run == nil || run.SessionID == "" {
		return
	}
	reg.mu.Lock()
	reg.runs[run.SessionID] = run
	reg.mu.Unlock()
}

// Unregister removes a completed or cancelled run.
func (reg *ActiveRunRegistry) Unregister(sessionID string) {
	if reg == nil || sessionID == "" {
		return
	}
	reg.mu.Lock()
	delete(reg.runs, sessionID)
	reg.mu.Unlock()
}

// SetStatus updates the lifecycle status of an active run (e.g.
// "running", "awaiting_plan_approval", "awaiting_breakpoint").
func (reg *ActiveRunRegistry) SetStatus(sessionID, status string) {
	if reg == nil || sessionID == "" {
		return
	}
	reg.mu.Lock()
	if run, ok := reg.runs[sessionID]; ok && run != nil {
		run.Status = status
	}
	reg.mu.Unlock()
}

// Cancel invokes the cancel function for sessionID if currently active.
func (reg *ActiveRunRegistry) Cancel(sessionID string) bool {
	if reg == nil || sessionID == "" {
		return false
	}
	reg.mu.Lock()
	run, ok := reg.runs[sessionID]
	var fn context.CancelFunc
	if ok && run != nil {
		fn = run.cancel
	}
	reg.mu.Unlock()
	if !ok || fn == nil {
		return false
	}
	fn()
	return true
}

// List returns active runs sorted newest-first.
func (reg *ActiveRunRegistry) List() []ActiveRun {
	if reg == nil {
		return []ActiveRun{}
	}
	reg.mu.Lock()
	out := make([]ActiveRun, 0, len(reg.runs))
	for _, r := range reg.runs {
		if r == nil {
			continue
		}
		out = append(out, ActiveRun{
			SessionID:     r.SessionID,
			Goal:          r.Goal,
			Worker:        r.Worker,
			Mode:          r.Mode,
			PrivacyShield: r.PrivacyShield,
			Status:        r.Status,
			StartedAt:     r.StartedAt,
		})
	}
	reg.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.After(out[j].StartedAt)
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out
}

// ---------------------------------------------------------------------------
// Active Run Launch & Cancel

func (s *Server) handleRunLaunch(w http.ResponseWriter, r *http.Request) {
	if !IsSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	var req RunLaunchRequest
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	goal := strings.TrimSpace(req.Goal)
	if goal == "" {
		writeJSONError(w, http.StatusBadRequest, "goal is required")
		return
	}
	if req.MaxSubtasks < 0 || req.MaxSubtasks > maxRunSubtasks {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("max_subtasks must be between 0 and %d", maxRunSubtasks))
		return
	}
	privacyShield, ok := normalizePrivacyShieldMode(req.PrivacyShield)
	if !ok {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid privacy_shield %q: must be off, deterministic, or hybrid", req.PrivacyShield))
		return
	}
	pauseBefore, perr := engine.ValidatePauseBefore(req.PauseBefore)
	if perr != nil {
		writeJSONError(w, http.StatusBadRequest, perr.Error())
		return
	}
	if s.deps.Registry == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "no provider registry available")
		return
	}

	dets := s.deps.Registry.DetectAll(r.Context())
	avail := availableProviders(s.deps.Registry.Names(), dets)
	worker := strings.TrimSpace(req.Worker)
	if worker != "" {
		if !containsString(avail, worker) {
			writeJSONError(w, http.StatusServiceUnavailable, fmt.Sprintf("provider %q is unavailable", worker))
			return
		}
	} else {
		worker = s.defaultWorker(avail)
		if worker == "" {
			writeJSONError(w, http.StatusServiceUnavailable, "no available providers detected")
			return
		}
	}

	var modeProf *profile.MissionProfile
	modeName := strings.TrimSpace(req.Mode)
	if modeName != "" {
		profiles, _ := profile.LoadAll(s.deps.GlobalHome, s.deps.ProjectRoot)
		found, err := profile.Find(profiles, modeName)
		if err != nil || found == nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("unknown mode %q", modeName))
			return
		}
		modeProf = found
	}

	if !s.activeRuns.AcquireSlot() {
		writeJSONError(w, http.StatusTooManyRequests, "maximum concurrent web runs reached; cancel or wait for an active run to finish")
		return
	}

	workdir := s.workdir()
	bus := trajectory.NewBus()
	rec := trajectory.NewRecorder(s.deps.Store)
	var memStore *memory.Store
	var wbStore *whiteboard.Store
	if s.deps.Store != nil && s.deps.Store.DB != nil {
		memStore = memory.NewFromEnv(s.deps.Store.DB)
		wbStore = whiteboard.New(s.deps.Store.DB)
	}
	sup := engine.New(engine.Deps{
		Store:          s.deps.Store,
		Blobs:          s.deps.Blobs,
		Recorder:       rec,
		Bus:            bus,
		Registry:       s.deps.Registry,
		Memory:         memStore,
		Whiteboard:     wbStore,
		Usage:          s.resolveUsageGuard(),
		FallbackRouter: s.deps.FallbackRouter,
	})

	runCtx, cancelRun := context.WithCancel(s.ctx)
	runReq := engine.RunRequest{
		Goal:        goal,
		WorkerName:  worker,
		ModeName:    modeName,
		Surface:     principal.SurfaceWeb,
		MaxSubtasks: req.MaxSubtasks,
		Workdir:     workdir,
		Env:         s.deps.SubtaskEnv,
		HITL:        &hitl.Gate{StateDir: s.deps.StateDir, ForceAsync: true, Stderr: io.Discard},
	}
	if req.Isolate {
		runReq.Isolation = engine.Isolation{Mode: engine.IsolationWorktree}
	}

	cleanupRun, err := s.configureRun(runCtx, &runReq, RunConfigOptions{
		Bus:           bus,
		Recorder:      rec,
		Cancel:        cancelRun,
		Workdir:       workdir,
		Mode:          modeProf,
		HITL:          runReq.HITL,
		ErrOut:        s.errOut(),
		PrivacyShield: privacyShield,
	})
	if err != nil {
		cancelRun()
		bus.Shutdown()
		s.activeRuns.ReleaseSlot()
		writeJSONError(w, http.StatusInternalServerError, "orchestration setup failed: "+err.Error())
		return
	}

	effMode := ""
	if modeProf != nil {
		effMode = modeProf.Name
	}

	subCh := bus.Subscribe(64)
	sessionIDCh := make(chan string, 1)
	sidReady := make(chan struct{})
	earlyErrCh := make(chan error, 1)
	var (
		sidOnce   sync.Once
		stateMu   sync.Mutex
		startedAt = time.Now().UTC()
		createdID string
		finished  bool
	)
	var bpGate *engine.BreakpointGate
	if len(pauseBefore) > 0 {
		bpGate = engine.NewBreakpointGate(pauseBefore)
		runReq.BreakpointGate = bpGate
	}
	recordSID := func(id string) {
		if id == "" {
			return
		}
		sidOnce.Do(func() {
			stateMu.Lock()
			createdID = id
			stillRunning := !finished
			stateMu.Unlock()
			if stillRunning {
				s.activeRuns.Register(&ActiveRun{
					SessionID:     id,
					Goal:          goal,
					Worker:        worker,
					Mode:          effMode,
					PrivacyShield: privacyShield,
					Status:        "running",
					StartedAt:     startedAt,
					cancel:        cancelRun,
				})
				if bpGate != nil {
					s.RegisterBreakpointGate(id, bpGate)
				}
			}
			close(sidReady)
			sessionIDCh <- id
		})
	}

	if req.ReviewPlan {
		prevApprove := runReq.ApprovePlan
		planStudioHook := s.PlanApprovalHook(func(ctx context.Context) (string, error) {
			select {
			case <-sidReady:
				stateMu.Lock()
				id := createdID
				stateMu.Unlock()
				return id, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}, goal, worker, avail)
		if prevApprove != nil {
			runReq.ApprovePlan = func(ctx context.Context, p engine.Plan) (engine.Plan, error) {
				next, err := prevApprove(ctx, p)
				if err != nil {
					return engine.Plan{}, err
				}
				return planStudioHook(ctx, next)
			}
		} else {
			runReq.ApprovePlan = planStudioHook
		}
	}

	go func() {
		for ev := range subCh {
			if ev.SessionID != "" {
				recordSID(ev.SessionID)
			}
			s.hub.Notify()
		}
	}()

	go func() {
		defer func() {
			stateMu.Lock()
			finished = true
			sid := createdID
			stateMu.Unlock()
			if sid != "" {
				s.pendingPlans.Remove(sid)
				s.UnregisterBreakpointGate(sid)
				s.activeRuns.Unregister(sid)
			}
			cleanupRun()
			cancelRun()
			bus.Shutdown()
			s.activeRuns.ReleaseSlot()
			s.hub.Notify()
		}()
		res, rerr := sup.Run(runCtx, runReq)
		if res.SessionID != "" {
			recordSID(res.SessionID)
		} else if rerr != nil {
			select {
			case earlyErrCh <- rerr:
			default:
			}
		}
	}()

	select {
	case sid := <-sessionIDCh:
		resp := map[string]any{
			"ok":          true,
			"session_id":  sid,
			"status":      "running",
			"mode":        effMode,
			"worker":      worker,
			"review_plan": req.ReviewPlan,
		}
		if privacyShield != "" {
			resp["privacy_shield"] = privacyShield
		}
		if len(pauseBefore) > 0 {
			resp["pause_before"] = pauseBefore
		}
		writeJSONRedacted(w, http.StatusOK, resp)
	case rerr := <-earlyErrCh:
		writeJSONError(w, http.StatusInternalServerError, "run launch failed: "+rerr.Error())
	case <-time.After(runStartTimeout):
		cancelRun()
		writeJSONError(w, http.StatusServiceUnavailable, "timed out waiting for run session to start")
	}
}

func (s *Server) handleRunCancel(w http.ResponseWriter, r *http.Request) {
	if !IsSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	rawID := strings.TrimSpace(r.PathValue("id"))
	if !isSafeID(rawID) {
		writeJSONError(w, http.StatusBadRequest, "invalid session id")
		return
	}
	targetID := rawID
	if !s.activeRuns.Cancel(targetID) {
		if s.deps.Store != nil {
			if resolved, err := s.deps.Store.ResolveSessionID(rawID); err == nil {
				targetID = resolved
				if s.activeRuns.Cancel(targetID) {
					s.hub.Notify()
					writeJSONRedacted(w, http.StatusOK, map[string]any{
						"ok":         true,
						"session_id": targetID,
						"status":     "cancelling",
					})
					return
				}
			}
		}
		writeJSONError(w, http.StatusNotFound, "session is not actively running under this server")
		return
	}
	s.hub.Notify()
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":         true,
		"session_id": targetID,
		"status":     "cancelling",
	})
}

// ---------------------------------------------------------------------------
// Steer Static Check

// SteerDiag describes a single syntax or semantic diagnostic from POST /api/missions/check.
type SteerDiag struct {
	Severity string `json:"severity"`
	Message  string `json:"message"`
	Line     int    `json:"line,omitempty"`
	Col      int    `json:"col,omitempty"`
}

func handleMissionCheck(w http.ResponseWriter, r *http.Request) {
	if !IsSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	var req struct {
		Source string `json:"source"`
		Name   string `json:"name"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	if strings.TrimSpace(req.Source) == "" {
		writeJSONError(w, http.StatusBadRequest, "source is required")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "mission.steer"
	} else {
		name = filepath.Base(name)
		if name == "." || name == "/" || name == "" {
			name = "mission.steer"
		}
	}

	prog, parseDiag := steer.Parse(name, req.Source)
	if parseDiag != nil {
		out := []SteerDiag{{
			Severity: "error",
			Message:  parseDiag.Msg,
			Line:     parseDiag.Pos.Line,
			Col:      parseDiag.Pos.Col,
		}}
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"ok":          true,
			"valid":       false,
			"diagnostics": out,
			"summary":     "1 error (syntax)",
		})
		return
	}

	diags := steer.Check(prog, req.Source)
	out := make([]SteerDiag, 0, len(diags))
	errCount, warnCount := 0, 0
	for _, d := range diags {
		sev := "error"
		if d.Warning {
			sev = "warning"
			warnCount++
		} else {
			errCount++
		}
		out = append(out, SteerDiag{
			Severity: sev,
			Message:  d.Msg,
			Line:     d.Pos.Line,
			Col:      d.Pos.Col,
		})
	}
	valid := !steer.HasErrors(diags)
	summary := formatSteerSummary(valid, errCount, warnCount)
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":          true,
		"valid":       valid,
		"diagnostics": out,
		"summary":     summary,
	})
}

func formatSteerSummary(valid bool, errs, warns int) string {
	plural := func(n int, word string) string {
		if n == 1 {
			return fmt.Sprintf("1 %s", word)
		}
		return fmt.Sprintf("%d %ss", n, word)
	}
	if valid {
		if warns == 0 {
			return "valid (no errors or warnings)"
		}
		return fmt.Sprintf("valid (%s)", plural(warns, "warning"))
	}
	if warns == 0 {
		return fmt.Sprintf("invalid (%s)", plural(errs, "error"))
	}
	return fmt.Sprintf("invalid (%s, %s)", plural(errs, "error"), plural(warns, "warning"))
}
