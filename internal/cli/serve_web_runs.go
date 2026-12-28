package cli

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
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/profile"
	"github.com/unleashtheagents/uta/internal/steer"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

const (
	maxWebRunSubtasks           = 64
	webRunStartTimeout          = 3 * time.Second
	defaultMaxConcurrentWebRuns = 8
)

// ---------------------------------------------------------------------------
// Active run registry

type webActiveRun struct {
	SessionID string    `json:"session_id"`
	Goal      string    `json:"goal"`
	Worker    string    `json:"worker"`
	Mode      string    `json:"mode,omitempty"`
	StartedAt time.Time `json:"started_at"`
	cancel    context.CancelFunc
}

type webActiveRunRegistry struct {
	mu   sync.Mutex
	runs map[string]*webActiveRun
	sem  chan struct{}
}

func newWebActiveRunRegistry() *webActiveRunRegistry {
	return newWebActiveRunRegistryWithLimit(defaultMaxConcurrentWebRuns)
}

func newWebActiveRunRegistryWithLimit(limit int) *webActiveRunRegistry {
	if limit <= 0 {
		limit = defaultMaxConcurrentWebRuns
	}
	return &webActiveRunRegistry{
		runs: map[string]*webActiveRun{},
		sem:  make(chan struct{}, limit),
	}
}

func (reg *webActiveRunRegistry) acquireSlot() bool {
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

func (reg *webActiveRunRegistry) releaseSlot() {
	if reg == nil || reg.sem == nil {
		return
	}
	select {
	case <-reg.sem:
	default:
	}
}

func (reg *webActiveRunRegistry) register(run *webActiveRun) {
	if reg == nil || run == nil || run.SessionID == "" {
		return
	}
	reg.mu.Lock()
	reg.runs[run.SessionID] = run
	reg.mu.Unlock()
}

func (reg *webActiveRunRegistry) unregister(sessionID string) {
	if reg == nil || sessionID == "" {
		return
	}
	reg.mu.Lock()
	delete(reg.runs, sessionID)
	reg.mu.Unlock()
}

func (reg *webActiveRunRegistry) cancel(sessionID string) bool {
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

func (reg *webActiveRunRegistry) list() []webActiveRun {
	if reg == nil {
		return []webActiveRun{}
	}
	reg.mu.Lock()
	out := make([]webActiveRun, 0, len(reg.runs))
	for _, r := range reg.runs {
		if r == nil {
			continue
		}
		out = append(out, webActiveRun{
			SessionID: r.SessionID,
			Goal:      r.Goal,
			Worker:    r.Worker,
			Mode:      r.Mode,
			StartedAt: r.StartedAt,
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

func handleWebRunLaunch(
	serverCtx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	app *App,
	hub *webNotifyHub,
	errOut io.Writer,
	activeRuns *webActiveRunRegistry,
) {
	if !isSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	var req struct {
		Goal        string `json:"goal"`
		Mode        string `json:"mode"`
		Worker      string `json:"worker"`
		MaxSubtasks int    `json:"max_subtasks"`
		Isolate     bool   `json:"isolate"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	goal := strings.TrimSpace(req.Goal)
	if goal == "" {
		writeJSONError(w, http.StatusBadRequest, "goal is required")
		return
	}
	if req.MaxSubtasks < 0 || req.MaxSubtasks > maxWebRunSubtasks {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("max_subtasks must be between 0 and %d", maxWebRunSubtasks))
		return
	}
	if app == nil || app.Registry == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "no provider registry available")
		return
	}

	dets := app.Registry.DetectAll(r.Context())
	avail := availableProviders(app.Registry.Names(), dets)
	worker := strings.TrimSpace(req.Worker)
	if worker != "" {
		if !containsString(avail, worker) {
			writeJSONError(w, http.StatusServiceUnavailable, fmt.Sprintf("provider %q is unavailable", worker))
			return
		}
	} else {
		worker = defaultWorker(avail)
		if worker == "" {
			writeJSONError(w, http.StatusServiceUnavailable, "no available providers detected")
			return
		}
	}

	var modeProf *profile.MissionProfile
	modeName := strings.TrimSpace(req.Mode)
	if modeName != "" {
		profiles, _ := profile.LoadAll(app.GlobalHome, app.ProjectRoot)
		found, err := profile.Find(profiles, modeName)
		if err != nil || found == nil {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("unknown mode %q", modeName))
			return
		}
		modeProf = found
	}

	if !activeRuns.acquireSlot() {
		writeJSONError(w, http.StatusTooManyRequests, "maximum concurrent web runs reached; cancel or wait for an active run to finish")
		return
	}

	workdir := webWorkdir(app)
	bus := trajectory.NewBus()
	rec := trajectory.NewRecorder(app.Store)
	var memStore *memory.Store
	var wbStore *whiteboard.Store
	if app.Store != nil && app.Store.DB != nil {
		memStore = memory.NewFromEnv(app.Store.DB)
		wbStore = whiteboard.New(app.Store.DB)
	}
	usage := app.Usage
	if usage == nil && app.GlobalHome != "" {
		usage = loadUsageGuard(app.GlobalHome, errOut)
	}
	sup := engine.New(engine.Deps{
		Store:      app.Store,
		Blobs:      app.Blobs,
		Recorder:   rec,
		Bus:        bus,
		Registry:   app.Registry,
		Memory:     memStore,
		Whiteboard: wbStore,
		Usage:      usage,
	})

	runCtx, cancelRun := context.WithCancel(serverCtx)
	runReq := engine.RunRequest{
		Goal:        goal,
		WorkerName:  worker,
		ModeName:    modeName,
		Surface:     principal.SurfaceWeb,
		MaxSubtasks: req.MaxSubtasks,
		Workdir:     workdir,
		Env:         app.ProjectSubtaskEnv(),
		HITL:        &hitl.Gate{StateDir: app.StateDir, ForceAsync: true, Stderr: io.Discard},
	}
	if req.Isolate {
		runReq.Isolation = engine.Isolation{Mode: engine.IsolationWorktree}
	}

	preamble, err := applyOrchestrationPreamble(runCtx, orchestrationPreambleConfig{
		App:           app,
		Bus:           bus,
		Recorder:      rec,
		Cancel:        cancelRun,
		Workdir:       workdir,
		Mode:          modeProf,
		ModePreloaded: true,
		HITL:          runReq.HITL,
		ErrOut:        errOut,
	}, forRunRequest(&runReq))
	if err != nil {
		cancelRun()
		bus.Shutdown()
		activeRuns.releaseSlot()
		writeJSONError(w, http.StatusInternalServerError, "orchestration setup failed: "+err.Error())
		return
	}

	effMode := ""
	if modeProf != nil {
		effMode = modeProf.Name
	}

	subCh := bus.Subscribe(64)
	sessionIDCh := make(chan string, 1)
	earlyErrCh := make(chan error, 1)
	var (
		sidOnce   sync.Once
		stateMu   sync.Mutex
		startedAt = time.Now().UTC()
		createdID string
		finished  bool
	)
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
				activeRuns.register(&webActiveRun{
					SessionID: id,
					Goal:      goal,
					Worker:    worker,
					Mode:      effMode,
					StartedAt: startedAt,
					cancel:    cancelRun,
				})
			}
			sessionIDCh <- id
		})
	}

	go func() {
		for ev := range subCh {
			if ev.SessionID != "" {
				recordSID(ev.SessionID)
			}
			hub.notify()
		}
	}()

	go func() {
		defer func() {
			stateMu.Lock()
			finished = true
			sid := createdID
			stateMu.Unlock()
			if sid != "" {
				activeRuns.unregister(sid)
			}
			preamble.Close()
			cancelRun()
			bus.Shutdown()
			activeRuns.releaseSlot()
			hub.notify()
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
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"ok":         true,
			"session_id": sid,
			"status":     "running",
			"mode":       effMode,
			"worker":     worker,
		})
	case rerr := <-earlyErrCh:
		writeJSONError(w, http.StatusInternalServerError, "run launch failed: "+rerr.Error())
	case <-time.After(webRunStartTimeout):
		cancelRun()
		writeJSONError(w, http.StatusServiceUnavailable, "timed out waiting for run session to start")
	}
}

func handleWebRunCancel(
	w http.ResponseWriter,
	r *http.Request,
	app *App,
	hub *webNotifyHub,
	activeRuns *webActiveRunRegistry,
) {
	if !isSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	rawID := strings.TrimSpace(r.PathValue("id"))
	if !isSafeHITLID(rawID) {
		writeJSONError(w, http.StatusBadRequest, "invalid session id")
		return
	}
	targetID := rawID
	if !activeRuns.cancel(targetID) {
		if app != nil && app.Store != nil {
			if resolved, err := app.Store.ResolveSessionID(rawID); err == nil {
				targetID = resolved
				if activeRuns.cancel(targetID) {
					hub.notify()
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
	hub.notify()
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":         true,
		"session_id": targetID,
		"status":     "cancelling",
	})
}

// ---------------------------------------------------------------------------
// Steer Static Check

type webSteerDiag struct {
	Severity string `json:"severity"`
	Message  string `json:"message"`
	Line     int    `json:"line,omitempty"`
	Col      int    `json:"col,omitempty"`
}

func handleWebMissionCheck(w http.ResponseWriter, r *http.Request) {
	if !isSameOriginLocalRequest(r) {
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
		out := []webSteerDiag{{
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
	out := make([]webSteerDiag, 0, len(diags))
	errCount, warnCount := 0, 0
	for _, d := range diags {
		sev := "error"
		if d.Warning {
			sev = "warning"
			warnCount++
		} else {
			errCount++
		}
		out = append(out, webSteerDiag{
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
