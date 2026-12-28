package web

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/hitl"
	"github.com/unleashtheagents/uta/internal/improve"
	"github.com/unleashtheagents/uta/internal/limits"
	"github.com/unleashtheagents/uta/internal/memory"
	"github.com/unleashtheagents/uta/internal/otel"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/skills"
	"github.com/unleashtheagents/uta/internal/state"
	"github.com/unleashtheagents/uta/internal/store"
	"github.com/unleashtheagents/uta/internal/trajectory"
	"github.com/unleashtheagents/uta/internal/whiteboard"
)

func (s *Server) registerGovernanceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/dash", s.handleDash)
	mux.HandleFunc("GET /api/providers", s.handleProviders)
	mux.HandleFunc("GET /api/hitl/pending", s.handleHITLPending)
	mux.HandleFunc("POST /api/hitl/action", s.handleHITLAction)
	mux.HandleFunc("POST /api/hitl/callback", s.handleHITLCallback)
	mux.HandleFunc("GET /api/replay", s.handleReplay)
	mux.HandleFunc("GET /api/cost", s.handleCost)
	mux.HandleFunc("GET /api/memory/facts", s.handleMemoryFacts)
	mux.HandleFunc("POST /api/memory/facts/{id}/supersede", s.handleMemorySupersede)
	mux.HandleFunc("DELETE /api/memory/facts/{id}", s.handleMemoryDelete)
	mux.HandleFunc("GET /api/whiteboard", s.handleWhiteboardList)
	mux.HandleFunc("PUT /api/whiteboard/{key}", s.handleWhiteboardPut)
	mux.HandleFunc("GET /api/ideas", s.handleIdeas)
	mux.HandleFunc("GET /api/nebius", s.handleNebius)
	mux.HandleFunc("GET /api/skills", s.handleSkills)
}

// ---------------------------------------------------------------------------
// Dashboard overview (GET /api/dash)

type dashThread struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	Mode            string    `json:"mode,omitempty"`
	Active          bool      `json:"active"`
	ActiveSessionID string    `json:"active_session_id,omitempty"`
	LastUsedAt      time.Time `json:"last_used_at,omitempty"`
}

func loadDashThreads(stateDir string) (string, []dashThread) {
	threads := []dashThread{}
	if strings.TrimSpace(stateDir) == "" {
		return "", threads
	}
	idx, err := state.Load(stateDir)
	if err != nil || idx == nil {
		return "", threads
	}
	for _, t := range idx.Threads {
		if t == nil {
			continue
		}
		threads = append(threads, dashThread{
			ID:              t.ID,
			Name:            t.Name,
			Mode:            t.Mode,
			Active:          t.ID != "" && t.ID == idx.ActiveThread,
			ActiveSessionID: t.ActiveSessionID,
			LastUsedAt:      t.LastUsedAt,
		})
	}
	return idx.ActiveThread, threads
}

func normalizeTagPrefix(tagKey string) string {
	if tagKey == "" {
		tagKey = "mode"
	}
	return strings.ToLower(tagKey) + ":"
}

func ideaMatchesMode(idea *improve.Idea, prefix, mode string) bool {
	for _, tag := range idea.Tags {
		lo := strings.ToLower(tag)
		if !strings.HasPrefix(lo, prefix) {
			continue
		}
		if strings.TrimSpace(lo[len(prefix):]) == mode {
			return true
		}
	}
	return false
}

func groupIdeasByMode(ideas []*improve.Idea, tagKey string) map[string]map[string]int {
	prefix := normalizeTagPrefix(tagKey)
	groups := map[string]map[string]int{}
	addToGroup := func(group, status string) {
		m, ok := groups[group]
		if !ok {
			m = map[string]int{}
			groups[group] = m
		}
		m[status]++
	}
	for _, idea := range ideas {
		if idea == nil {
			continue
		}
		matched := false
		for _, tag := range idea.Tags {
			lo := strings.ToLower(tag)
			if strings.HasPrefix(lo, prefix) {
				group := strings.TrimSpace(tag[len(prefix):])
				if group == "" {
					group = "(empty)"
				}
				addToGroup(group, idea.Status)
				matched = true
				break
			}
		}
		if !matched {
			addToGroup("(untagged)", idea.Status)
		}
	}
	return groups
}

var dashReservedKeys = map[string]bool{
	"active_thread":  true,
	"threads":        true,
	"sessions":       true,
	"alerts":         true,
	"cost_24h":       true,
	"ideas":          true,
	"ideas_by_mode":  true,
	"retrospectives": true,
	"panes":          true,
	"summary":        true,
}

func (s *Server) collectDefaultDashData() *DashData {
	d := &DashData{Panes: map[string]any{}}
	if s.deps.Store != nil {
		if stats, err := s.deps.Store.ModeStats(20); err == nil {
			d.Stats = stats
		}
		if alerts, err := s.deps.Store.ListSentinelAlertsSince(time.Now().Add(-24*time.Hour), 20); err == nil {
			d.Alerts = alerts
		}
		board := improve.NewBoard(s.deps.Store)
		if ideas, err := board.List(improve.ListOptions{Limit: 500, Newest: true}); err == nil {
			d.Ideas = ideas
		}
		if buckets, err := s.deps.Store.CostRollups(time.Now().Add(-24*time.Hour), ""); err == nil {
			d.CostBuckets24h = buckets
		}
	}
	if retros, err := improve.ListRetrospectives(s.deps.ProjectRoot); err == nil {
		d.Retros = retros
	}
	return d
}

func (s *Server) buildDashEnvelope(data *DashData, tagKey string) map[string]any {
	activeThread, threads := loadDashThreads(s.deps.StateDir)
	statsMap := data.Stats
	if statsMap == nil {
		statsMap = map[string]*store.ModeStat{}
	}
	alerts := data.Alerts
	if alerts == nil {
		alerts = []store.SentinelAlertRow{}
	}
	costBuckets := data.CostBuckets24h
	if costBuckets == nil {
		costBuckets = []store.CostBucket{}
	}
	ideas := data.Ideas
	if ideas == nil {
		ideas = []*improve.Idea{}
	}
	retros := data.Retros
	if retros == nil {
		retros = []improve.RetrospectiveFile{}
	}

	panes := map[string]any{}
	if existing, ok := data.Panes["panes"].(map[string]any); ok {
		panes = existing
	} else {
		for k, v := range data.Panes {
			if !dashReservedKeys[k] {
				panes[k] = v
			}
		}
	}

	totalSessions := 0
	for _, ms := range statsMap {
		if ms != nil {
			totalSessions += ms.TotalSessions
		}
	}
	projName := s.deps.ProjectName
	if projName == "" {
		projName = "Global Scope"
	}

	envelope := map[string]any{
		"active_thread":  activeThread,
		"threads":        threads,
		"sessions":       statsMap,
		"alerts":         alerts,
		"cost_24h":       costBuckets,
		"ideas":          ideas,
		"ideas_by_mode":  groupIdeasByMode(ideas, tagKey),
		"retrospectives": retros,
		"panes":          panes,
		"summary": map[string]any{
			"sessions_total": totalSessions,
			"ideas_total":    len(ideas),
			"alerts_24h":     len(alerts),
			"project_name":   projName,
			"version":        s.version(),
		},
	}
	for name, pane := range panes {
		if !dashReservedKeys[name] {
			envelope[name] = pane
		}
	}
	return envelope
}

func (s *Server) handleDash(w http.ResponseWriter, r *http.Request) {
	modeFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))
	tagKey := r.URL.Query().Get("tag_key")

	if s.deps.DashBuilder != nil {
		res, err := s.deps.DashBuilder(modeFilter, tagKey)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if modeFilter != "" {
			writeJSONRedacted(w, http.StatusOK, res)
			return
		}
		if dd, ok := res.(*DashData); ok && dd != nil {
			writeJSONRedacted(w, http.StatusOK, s.buildDashEnvelope(dd, tagKey))
			return
		}
		writeJSONRedacted(w, http.StatusOK, res)
		return
	}

	data := s.collectDefaultDashData()
	writeJSONRedacted(w, http.StatusOK, s.buildDashEnvelope(data, tagKey))
}

// ---------------------------------------------------------------------------
// Providers (GET /api/providers)

func (s *Server) handleProviders(w http.ResponseWriter, r *http.Request) {
	s.provCache.mu.Lock()
	if s.provCache.cached == nil || time.Since(s.provCache.cachedAt) >= providerCacheTTL {
		var (
			rows []ProviderInfo
			err  error
		)
		if s.deps.ProvidersBuilder != nil {
			rows, err = s.deps.ProvidersBuilder(r.Context())
			if err != nil {
				s.provCache.mu.Unlock()
				writeJSONError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if rows == nil {
				rows = []ProviderInfo{}
			}
		} else if s.deps.Registry != nil {
			dets := s.deps.Registry.DetectAll(r.Context())
			rows = make([]ProviderInfo, 0, len(dets))
			for _, name := range s.deps.Registry.Names() {
				d := dets[name]
				caps := make([]string, 0, len(d.Capabilities))
				for _, c := range d.Capabilities {
					caps = append(caps, string(c))
				}
				info := ProviderInfo{
					Name:         name,
					Available:    d.Available,
					Version:      d.Version,
					BinaryPath:   d.BinaryPath,
					Capabilities: caps,
					Notes:        d.Notes,
				}
				if d.Err != nil {
					info.Error = d.Err.Error()
				}
				rows = append(rows, info)
			}
		} else {
			rows = []ProviderInfo{}
		}
		s.provCache.cached = rows
		s.provCache.cachedAt = time.Now()
	}
	out := s.provCache.cached
	s.provCache.mu.Unlock()
	writeJSONRedacted(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// HITL Pending, Action & Signed Webhook Callback

func matchHITLOption(answer string, options []string) (string, bool) {
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return "", false
	}
	for _, opt := range options {
		if opt == answer {
			return opt, true
		}
	}
	for i, opt := range options {
		if answer == strconv.Itoa(i+1) {
			return opt, true
		}
	}
	return "", false
}

func listPendingNonNil(stateDir string) ([]*hitl.Pending, error) {
	if strings.TrimSpace(stateDir) == "" {
		return []*hitl.Pending{}, nil
	}
	pending, err := hitl.ListPending(stateDir)
	if err != nil {
		return nil, err
	}
	if pending == nil {
		return []*hitl.Pending{}, nil
	}
	return pending, nil
}

func hitlPendingDigest(pending []*hitl.Pending) string {
	if len(pending) == 0 {
		return ""
	}
	keys := make([]string, 0, len(pending))
	for _, p := range pending {
		if p == nil {
			continue
		}
		keys = append(keys, fmt.Sprintf("%s:%s:%s:%s", p.SessionID, p.ActionID, p.RequestedAt, strings.Join(p.Options, ",")))
	}
	sort.Strings(keys)
	return strings.Join(keys, ";")
}

// findPendingHITLAction looks up one specific pending action by direct
// per-action file read (hitl.ReadPendingAction) so concurrent HITL gates in
// the same session never clobber or hide each other, falling back to
// hitl.ListPending for legacy pending.json-only layouts.
func findPendingHITLAction(stateDir, sessionID, actionID string) (*hitl.Pending, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, nil
	}
	sessionDir := hitl.SessionDir(stateDir, sessionID)
	p, err := hitl.ReadPendingAction(sessionDir, actionID)
	if err != nil {
		return nil, err
	}
	if p != nil {
		if strings.TrimSpace(p.SessionID) == "" {
			p.SessionID = sessionID
		}
		if p.SessionID == sessionID {
			return p, nil
		}
	}
	pendingList, err := listPendingNonNil(stateDir)
	if err != nil {
		return nil, err
	}
	for _, item := range pendingList {
		if item != nil && item.SessionID == sessionID && item.ActionID == actionID {
			return item, nil
		}
	}
	return nil, nil
}

func (s *Server) maybeAutoResumeSuspended(sessionID, actionID string) bool {
	if s == nil || s.deps.Store == nil || strings.TrimSpace(actionID) == "" {
		return false
	}
	if s.ctx.Err() != nil {
		return false
	}
	sr, err := s.deps.Store.GetSuspendedRunByAction(actionID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			fmt.Fprintf(s.errOut(), "warn: lookup suspended run for action %s: %v\n", actionID, err)
		}
		return false
	}
	if sessionID != "" && sr.SessionID != sessionID {
		return false
	}
	canBuiltIn := s.deps.Registry != nil && s.deps.Blobs != nil && (sr.Kind == "dag" || sr.Kind == "reflector")
	if s.deps.ResumeSuspended == nil && !canBuiltIn {
		return false
	}

	s.resumeMu.Lock()
	if _, already := s.resuming[sr.SessionID]; already {
		s.resumeMu.Unlock()
		return false
	}
	if !s.activeRuns.AcquireSlot() {
		s.resumeMu.Unlock()
		fmt.Fprintf(s.errOut(), "warn: hitl auto-resume skipped for session %s: maximum concurrent runs reached\n", sr.SessionID)
		return false
	}
	s.resuming[sr.SessionID] = struct{}{}
	s.resumeWG.Add(1)
	s.resumeMu.Unlock()

	go func(run store.SuspendedRun) {
		runCtx, cancelRun := context.WithCancel(s.ctx)
		defer func() {
			cancelRun()
			s.activeRuns.Unregister(run.SessionID)
			s.activeRuns.ReleaseSlot()
			s.resumeMu.Lock()
			delete(s.resuming, run.SessionID)
			s.resumeMu.Unlock()
			s.hub.Notify()
			s.resumeWG.Done()
		}()

		s.activeRuns.Register(&ActiveRun{
			SessionID: run.SessionID,
			Goal:      fmt.Sprintf("resuming suspended %s run", run.Kind),
			StartedAt: time.Now().UTC(),
			cancel:    cancelRun,
		})
		s.hub.Notify()

		var rerr error
		if s.deps.ResumeSuspended != nil {
			rerr = s.deps.ResumeSuspended(runCtx, run)
		} else {
			rerr = s.defaultResumeSuspended(runCtx, run)
		}
		if rerr != nil {
			var susp *engine.ErrRunSuspended
			if !errors.As(rerr, &susp) && !errors.Is(rerr, context.Canceled) {
				fmt.Fprintf(s.errOut(), "warn: hitl auto-resume (%s %s): %v\n", run.Kind, run.SessionID, rerr)
			}
		}
	}(sr)
	return true
}

func (s *Server) defaultResumeSuspended(ctx context.Context, run store.SuspendedRun) error {
	bus := trajectory.NewBus()
	otelExp, oerr := otel.StartStreamExporterFromEnv(bus)
	if oerr != nil {
		fmt.Fprintln(s.errOut(), "warn: otel stream exporter:", oerr)
	}
	subCh := bus.Subscribe(64)
	subDone := make(chan struct{})
	go func() {
		defer close(subDone)
		for range subCh {
			s.hub.Notify()
		}
	}()
	defer func() {
		if otelExp != nil {
			flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = otelExp.Close(flushCtx)
			cancel()
		}
		bus.Shutdown()
		<-subDone
	}()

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

	var stateMeta struct {
		Workdir string `json:"workdir"`
	}
	_ = json.Unmarshal([]byte(run.StateJSON), &stateMeta)
	fallbackWorkdir := ""
	if strings.TrimSpace(stateMeta.Workdir) == "" {
		fallbackWorkdir = s.workdir()
	}

	gate := &hitl.Gate{StateDir: s.deps.StateDir, ForceAsync: true, Stderr: io.Discard}
	switch run.Kind {
	case "dag":
		_, err := sup.ResumeDAG(ctx, run.SessionID, &engine.RunRequest{
			Workdir:       fallbackWorkdir,
			Env:           s.deps.SubtaskEnv,
			Surface:       principal.SurfaceWeb,
			HITL:          gate,
			HITLStateDir:  s.deps.StateDir,
			SuspendOnHITL: true,
		})
		return err
	case "reflector":
		_, err := sup.ResumeReflector(ctx, run.SessionID, &engine.ReflectorRequest{
			Workdir:       fallbackWorkdir,
			Env:           s.deps.SubtaskEnv,
			Surface:       principal.SurfaceWeb,
			HITL:          gate,
			HITLStateDir:  s.deps.StateDir,
			SuspendOnHITL: true,
		})
		return err
	default:
		return fmt.Errorf("unsupported suspended run kind %q", run.Kind)
	}
}

func (s *Server) handleHITLPending(w http.ResponseWriter, _ *http.Request) {
	pending, err := listPendingNonNil(s.deps.StateDir)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSONRedacted(w, http.StatusOK, pending)
}

func (s *Server) handleHITLAction(w http.ResponseWriter, r *http.Request) {
	if !IsSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	var req struct {
		SessionID string `json:"session_id"`
		ActionID  string `json:"action_id"`
		Deny      bool   `json:"deny"`
		Decision  string `json:"decision"`
		Reason    string `json:"reason"`
		Option    string `json:"option"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	isDeny := req.Deny
	if dec := strings.ToLower(strings.TrimSpace(req.Decision)); dec != "" {
		switch dec {
		case "deny", "denied", "reject", "rejected":
			isDeny = true
		case "approve", "approved", "accept", "accepted":
			isDeny = false
		default:
			writeJSONError(w, http.StatusBadRequest, "invalid decision (want approve or deny)")
			return
		}
	}
	if !isSafeID(req.SessionID) || !isSafeID(req.ActionID) {
		writeJSONError(w, http.StatusBadRequest, "invalid session_id or action_id")
		return
	}
	matched, err := findPendingHITLAction(s.deps.StateDir, req.SessionID, req.ActionID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if matched == nil {
		writeJSONError(w, http.StatusNotFound, "pending HITL action not found")
		return
	}

	sessionDir := hitl.SessionDir(s.deps.StateDir, req.SessionID)
	chosenOption := ""
	actionLabel := "approved"
	resumed := false
	if isDeny {
		actionLabel = "denied"
		reason := strings.TrimSpace(req.Reason)
		if reason == "" {
			reason = "denied via web portal"
		}
		if err := hitl.WriteDenial(sessionDir, req.ActionID, reason); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
	} else {
		if len(matched.Options) > 0 {
			opt, ok := matchHITLOption(req.Option, matched.Options)
			if !ok {
				writeJSONError(w, http.StatusBadRequest, "option must match one of the pending choices")
				return
			}
			chosenOption = opt
		} else {
			chosenOption = strings.TrimSpace(req.Option)
		}
		if chosenOption != "" {
			if err := hitl.WriteApprovalChoice(sessionDir, req.ActionID, chosenOption); err != nil {
				writeJSONError(w, http.StatusInternalServerError, err.Error())
				return
			}
		} else {
			if err := hitl.WriteApproval(sessionDir, req.ActionID); err != nil {
				writeJSONError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		resumed = s.maybeAutoResumeSuspended(req.SessionID, req.ActionID)
	}
	s.hub.Notify()
	resp := map[string]any{
		"ok":         true,
		"session_id": req.SessionID,
		"action_id":  req.ActionID,
		"action":     actionLabel,
	}
	if chosenOption != "" {
		resp["option"] = chosenOption
	}
	if resumed {
		resp["resumed"] = true
	}
	writeJSONRedacted(w, http.StatusOK, resp)
}

func (s *Server) handleHITLCallback(w http.ResponseWriter, r *http.Request) {
	secret := s.deps.HITLSecret
	if secret == "" {
		secret = os.Getenv(HITLWebhookSecretEnv)
	}
	if secret == "" || len(secret) < hitl.MinWebhookSecretBytes {
		writeJSONError(w, http.StatusServiceUnavailable, "HITL webhook callback disabled: "+HITLWebhookSecretEnv+" must be set (min 16 bytes)")
		return
	}

	var req struct {
		Token string `json:"token"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	tok := strings.TrimSpace(req.Token)
	if tok == "" {
		writeJSONError(w, http.StatusUnauthorized, "signed callback token is required")
		return
	}

	now := time.Now().UTC()
	action, err := hitl.VerifySignedAction(secret, tok, now)
	if err != nil {
		if errors.Is(err, hitl.ErrEmptySecret) || errors.Is(err, hitl.ErrWeakSecret) {
			writeJSONError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		writeJSONError(w, http.StatusUnauthorized, err.Error())
		return
	}

	if !isSafeID(action.SessionID) || !isSafeID(action.ActionID) {
		writeJSONError(w, http.StatusBadRequest, "invalid session_id or action_id in token")
		return
	}

	matched, err := findPendingHITLAction(s.deps.StateDir, action.SessionID, action.ActionID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if matched == nil {
		writeJSONError(w, http.StatusNotFound, "pending HITL action not found")
		return
	}

	claimed, err := s.claimHITLNonce(r.Context(), action.Nonce, action.ExpiresAt, now)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !claimed {
		writeJSONError(w, http.StatusConflict, "nonce already used")
		return
	}

	sessionDir := hitl.SessionDir(s.deps.StateDir, action.SessionID)
	chosenOption := ""
	resumed := false
	if action.Decision == "deny" {
		reason := strings.TrimSpace(action.Reason)
		if reason == "" {
			reason = "denied via signed webhook callback"
		}
		if err := hitl.WriteDenial(sessionDir, action.ActionID, reason); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
	} else {
		choice := strings.TrimSpace(action.Option)
		if len(matched.Options) > 0 {
			opt, ok := matchHITLOption(choice, matched.Options)
			if !ok {
				writeJSONError(w, http.StatusBadRequest, "option must match one of the pending choices")
				return
			}
			chosenOption = opt
		} else {
			chosenOption = choice
		}
		if err := hitl.WriteApprovalChoice(sessionDir, action.ActionID, chosenOption); err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		resumed = s.maybeAutoResumeSuspended(action.SessionID, action.ActionID)
	}

	s.hub.Notify()
	resp := map[string]any{
		"ok":         true,
		"session_id": action.SessionID,
		"action_id":  action.ActionID,
		"decision":   action.Decision,
	}
	if chosenOption != "" {
		resp["option"] = chosenOption
	}
	if resumed {
		resp["resumed"] = true
	}
	writeJSONRedacted(w, http.StatusOK, resp)
}

// claimHITLNonce atomically prunes expired nonces and claims nonce in SQLite
// when a Store is available so replay protection survives server restarts.
// Falls back to the bounded in-memory NonceCache when Store is nil.
func (s *Server) claimHITLNonce(ctx context.Context, nonce string, expiresAt int64, now time.Time) (bool, error) {
	if strings.TrimSpace(nonce) == "" {
		return false, nil
	}
	if s.deps.Store != nil && s.deps.Store.DB != nil {
		tx, err := s.deps.Store.DB.BeginTx(ctx, nil)
		if err != nil {
			return false, fmt.Errorf("begin hitl nonce tx: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		if _, err := tx.ExecContext(ctx, `DELETE FROM hitl_nonces WHERE expires_at <= ?`, now.Unix()); err != nil {
			return false, fmt.Errorf("prune expired hitl nonces: %w", err)
		}
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO hitl_nonces(nonce, expires_at) VALUES(?, ?)`, nonce, expiresAt)
		if err != nil {
			return false, fmt.Errorf("claim hitl nonce: %w", err)
		}
		rows, err := res.RowsAffected()
		if err != nil {
			return false, fmt.Errorf("hitl nonce rows affected: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf("commit hitl nonce tx: %w", err)
		}
		return rows > 0, nil
	}
	return s.hitlNonces.Use(nonce, time.Unix(expiresAt, 0).UTC(), now), nil
}

// ---------------------------------------------------------------------------
// Replay, Nebius, Skills

func (s *Server) handleReplay(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(r.URL.Query().Get("session"))
	if sessionID == "" {
		writeJSONError(w, http.StatusBadRequest, "missing session query parameter")
		return
	}
	resolvedID, err := s.deps.Store.ResolveSessionID(sessionID)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return
	}
	events, err := s.deps.Store.ListEvents(resolvedID, 0, 0)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if events == nil {
		events = []store.EventRow{}
	}
	writeJSONRedacted(w, http.StatusOK, events)
}

func (s *Server) handleNebius(w http.ResponseWriter, _ *http.Request) {
	if s.deps.NebiusStatus != nil {
		writeJSONRedacted(w, http.StatusOK, s.deps.NebiusStatus())
		return
	}
	writeJSONRedacted(w, http.StatusOK, map[string]any{})
}

func (s *Server) handleSkills(w http.ResponseWriter, _ *http.Request) {
	cat := skills.Discover(s.deps.ProjectRoot, s.deps.GlobalHome)
	writeJSONRedacted(w, http.StatusOK, cat)
}

// ---------------------------------------------------------------------------
// Cost & Spend Budgets (GET /api/cost)

// CostAggregate summarizes calls, tokens, and USD cents grouped by mode or provider.
type CostAggregate struct {
	Key       string `json:"key"`
	Calls     int    `json:"calls"`
	TokensIn  int64  `json:"tokens_in"`
	TokensOut int64  `json:"tokens_out"`
	USDCents  int64  `json:"usd_cents"`
}

// CostTopSession summarizes spend for a single top session in a window.
type CostTopSession struct {
	SessionID string `json:"session_id"`
	Goal      string `json:"goal"`
	ModeName  string `json:"mode_name,omitempty"`
	Worker    string `json:"worker"`
	Calls     int    `json:"calls"`
	TokensIn  int64  `json:"tokens_in"`
	TokensOut int64  `json:"tokens_out"`
	USDCents  int64  `json:"usd_cents"`
}

// BudgetProviderStatus reports per-provider spend limits and current usage.
type BudgetProviderStatus struct {
	Provider      string  `json:"provider"`
	DailyUSD      float64 `json:"daily_usd,omitempty"`
	MonthlyUSD    float64 `json:"monthly_usd,omitempty"`
	DailyTokens   int64   `json:"daily_tokens,omitempty"`
	MonthlyTokens int64   `json:"monthly_tokens,omitempty"`
	DayUSDCents   int64   `json:"day_usd_cents"`
	MonthUSDCents int64   `json:"month_usd_cents"`
	DayTokens     int64   `json:"day_tokens"`
	MonthTokens   int64   `json:"month_tokens"`
	Exceeded      string  `json:"exceeded,omitempty"`
}

func (s *Server) handleCost(w http.ResponseWriter, r *http.Request) {
	window := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("window")))
	if window == "" {
		window = "24h"
	}
	var dur time.Duration
	switch window {
	case "24h":
		dur = 24 * time.Hour
	case "7d":
		dur = 7 * 24 * time.Hour
	case "30d":
		dur = 30 * 24 * time.Hour
	default:
		writeJSONError(w, http.StatusBadRequest, "invalid window (want 24h, 7d, or 30d)")
		return
	}
	modeFilter := strings.TrimSpace(r.URL.Query().Get("mode"))
	cutoff := time.Now().Add(-dur)

	buckets, err := s.deps.Store.CostRollups(cutoff, modeFilter)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var totalCents, totalIn, totalOut int64
	modeMap := map[string]*CostAggregate{}
	provMap := map[string]*CostAggregate{}
	for _, b := range buckets {
		totalCents += b.USDCents
		totalIn += b.TokensIn
		totalOut += b.TokensOut

		mk := b.ModeName
		if mk == "" {
			mk = "(none)"
		}
		mEntry, ok := modeMap[mk]
		if !ok {
			mEntry = &CostAggregate{Key: mk}
			modeMap[mk] = mEntry
		}
		mEntry.Calls += b.Calls
		mEntry.TokensIn += b.TokensIn
		mEntry.TokensOut += b.TokensOut
		mEntry.USDCents += b.USDCents

		pk := b.Provider
		if pk == "" {
			pk = "(unknown)"
		}
		pEntry, ok := provMap[pk]
		if !ok {
			pEntry = &CostAggregate{Key: pk}
			provMap[pk] = pEntry
		}
		pEntry.Calls += b.Calls
		pEntry.TokensIn += b.TokensIn
		pEntry.TokensOut += b.TokensOut
		pEntry.USDCents += b.USDCents
	}

	sortAgg := func(m map[string]*CostAggregate) []CostAggregate {
		out := make([]CostAggregate, 0, len(m))
		for _, v := range m {
			out = append(out, *v)
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].USDCents != out[j].USDCents {
				return out[i].USDCents > out[j].USDCents
			}
			if (out[i].TokensIn + out[i].TokensOut) != (out[j].TokensIn + out[j].TokensOut) {
				return (out[i].TokensIn + out[i].TokensOut) > (out[j].TokensIn + out[j].TokensOut)
			}
			return out[i].Key < out[j].Key
		})
		return out
	}

	topSessions := queryTopCostSessions(s.deps.Store, cutoff, modeFilter, 10)
	budgetProviders := buildBudgetStatus(s.deps.GlobalHome)

	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"window":           window,
		"mode":             modeFilter,
		"total_usd_cents":  totalCents,
		"total_tokens_in":  totalIn,
		"total_tokens_out": totalOut,
		"by_mode":          sortAgg(modeMap),
		"by_provider":      sortAgg(provMap),
		"top_sessions":     topSessions,
		"budget": map[string]any{
			"providers": budgetProviders,
		},
	})
}

func queryTopCostSessions(st *store.Store, cutoff time.Time, modeFilter string, limit int) []CostTopSession {
	out := []CostTopSession{}
	if st == nil || st.DB == nil {
		return out
	}
	if limit <= 0 {
		limit = 10
	}
	q := `
SELECT
  s.id,
  s.goal,
  COALESCE(s.mode_name, '') AS mode_name,
  s.worker,
  COUNT(t.id) AS calls,
  COALESCE(SUM(CAST(json_extract(t.meta_json, '$.tokens_in')  AS INTEGER)), 0) AS tokens_in,
  COALESCE(SUM(CAST(json_extract(t.meta_json, '$.tokens_out') AS INTEGER)), 0) AS tokens_out,
  COALESCE(SUM(CAST(json_extract(t.meta_json, '$.usd_cents')  AS INTEGER)), 0) AS usd_cents
FROM subtasks t
JOIN sessions s ON s.id = t.session_id
WHERE t.completed_at IS NOT NULL
  AND t.completed_at >= ?`
	args := []any{cutoff.UnixNano()}
	if modeFilter != "" {
		q += ` AND COALESCE(s.mode_name, '') = ?`
		args = append(args, modeFilter)
	}
	q += `
GROUP BY s.id, s.goal, mode_name, s.worker
ORDER BY usd_cents DESC, (tokens_in + tokens_out) DESC
LIMIT ?`
	args = append(args, limit)

	rows, err := st.DB.Query(q, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var row CostTopSession
		if err := rows.Scan(&row.SessionID, &row.Goal, &row.ModeName, &row.Worker, &row.Calls, &row.TokensIn, &row.TokensOut, &row.USDCents); err != nil {
			continue
		}
		out = append(out, row)
	}
	return out
}

func buildBudgetStatus(globalHome string) []BudgetProviderStatus {
	out := []BudgetProviderStatus{}
	if strings.TrimSpace(globalHome) == "" {
		return out
	}
	cfg, err := limits.Load(limits.File(globalHome))
	if err != nil {
		return out
	}
	led := &limits.Ledger{Path: limits.LedgerFile(globalHome)}
	seen := map[string]bool{}
	for name := range cfg.Providers {
		seen[name] = true
	}
	if ledgerProvs, perr := led.Providers(); perr == nil {
		for _, name := range ledgerProvs {
			seen[name] = true
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)

	guard := &limits.Guard{Config: cfg, Ledger: led}
	for _, name := range names {
		st, serr := guard.StatusFor(name)
		if serr != nil {
			continue
		}
		out = append(out, BudgetProviderStatus{
			Provider:      name,
			DailyUSD:      st.Limit.DailyUSD,
			MonthlyUSD:    st.Limit.MonthlyUSD,
			DailyTokens:   st.Limit.DailyTokens,
			MonthlyTokens: st.Limit.MonthlyTokens,
			DayUSDCents:   st.Day.USDCents,
			MonthUSDCents: st.Month.USDCents,
			DayTokens:     st.Day.Tokens,
			MonthTokens:   st.Month.Tokens,
			Exceeded:      st.Exceeded(),
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// Bi-temporal Memory Facts

func parseAsOfTime(raw string) (time.Time, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, true, nil
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		return t.Add(24*time.Hour - time.Nanosecond), true, nil
	}
	return time.Time{}, false, fmt.Errorf("invalid as_of timestamp %q (use RFC3339 or YYYY-MM-DD)", raw)
}

func factValidAt(f memory.Fact, asOf time.Time) bool {
	if f.ValidFrom.After(asOf) {
		return false
	}
	if f.ValidUntil != nil && !f.ValidUntil.After(asOf) {
		return false
	}
	return true
}

func (s *Server) handleMemoryFacts(w http.ResponseWriter, r *http.Request) {
	mode := strings.TrimSpace(r.URL.Query().Get("mode"))
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	asOfRaw := strings.TrimSpace(r.URL.Query().Get("as_of"))
	asOf, hasAsOf, err := parseAsOfTime(asOfRaw)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	includeHist := hasAsOf || r.URL.Query().Get("all") == "1" || r.URL.Query().Get("include_historical") == "1"

	mem := memory.NewFromEnv(s.deps.Store.DB)
	facts := []memory.Fact{}
	if q != "" {
		hits, serr := mem.SearchHybridWithOptions(r.Context(), q, 50, memory.SearchOptions{
			IncludeHistorical: includeHist,
			SourceMode:        mode,
		})
		if serr != nil {
			writeJSONError(w, http.StatusInternalServerError, serr.Error())
			return
		}
		for _, h := range hits {
			if strings.HasPrefix(h.Document.Ref, "fact:") {
				idStr := strings.TrimPrefix(h.Document.Ref, "fact:")
				if fid, perr := strconv.ParseInt(idStr, 10, 64); perr == nil {
					if f, gerr := mem.Get(fid); gerr == nil {
						if !hasAsOf || factValidAt(f, asOf) {
							facts = append(facts, f)
						}
						continue
					}
				}
			}
			// Fallback when a RAG document has no matching fact ID (or vector/FTS hit).
			if h.Document.Body != "" {
				f := memory.Fact{
					SourceMode: h.Document.ModeName,
					Kind:       h.Document.Kind,
					Body:       h.Document.Body,
					CreatedAt:  h.Document.CreatedAt,
					ValidFrom:  h.Document.CreatedAt,
					Confidence: 1.0,
				}
				if !hasAsOf || factValidAt(f, asOf) {
					facts = append(facts, f)
				}
			}
		}
		if len(facts) == 0 {
			// Also check simple substring match over facts when FTS5 misses
			// partial terms or when historical rows are outside the active RAG index.
			all, lerr := mem.List(memory.ListOptions{
				IncludeHistorical: includeHist,
				SourceMode:        mode,
				Limit:             200,
			})
			if lerr == nil {
				loQ := strings.ToLower(q)
				for _, f := range all {
					if hasAsOf && !factValidAt(f, asOf) {
						continue
					}
					if strings.Contains(strings.ToLower(f.Body), loQ) || strings.Contains(strings.ToLower(strings.Join(f.Tags, " ")), loQ) {
						facts = append(facts, f)
					}
				}
			}
		}
	} else {
		list, lerr := mem.List(memory.ListOptions{
			IncludeHistorical: includeHist,
			SourceMode:        mode,
			Limit:             200,
		})
		if lerr != nil {
			writeJSONError(w, http.StatusInternalServerError, lerr.Error())
			return
		}
		for _, f := range list {
			if hasAsOf && !factValidAt(f, asOf) {
				continue
			}
			facts = append(facts, f)
		}
	}

	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"facts": facts,
		"mode":  mode,
		"as_of": asOfRaw,
		"query": q,
	})
}

func (s *Server) handleMemorySupersede(w http.ResponseWriter, r *http.Request) {
	if !IsSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	oldID, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || oldID <= 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid fact id")
		return
	}
	var req struct {
		Body       string   `json:"body"`
		Reason     string   `json:"reason"`
		Kind       string   `json:"kind"`
		SourceMode string   `json:"mode"`
		Confidence float64  `json:"confidence"`
		Tags       []string `json:"tags"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	body := strings.TrimSpace(req.Body)
	if body == "" {
		writeJSONError(w, http.StatusBadRequest, "body is required")
		return
	}
	cleanBody, _ := redact.String(body)
	cleanReason, _ := redact.String(strings.TrimSpace(req.Reason))

	mem := memory.NewFromEnv(s.deps.Store.DB)
	newID, err := mem.Supersede(oldID, memory.Fact{
		Kind:       strings.TrimSpace(req.Kind),
		SourceMode: strings.TrimSpace(req.SourceMode),
		Body:       cleanBody,
		Confidence: req.Confidence,
		Tags:       req.Tags,
	})
	if err != nil {
		switch {
		case errors.Is(err, memory.ErrFactNotFound):
			writeJSONError(w, http.StatusNotFound, err.Error())
		case strings.Contains(err.Error(), "already inactive"):
			writeJSONError(w, http.StatusConflict, err.Error())
		default:
			writeJSONError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	newFact, _ := mem.Get(newID)
	s.hub.Notify()
	resp := map[string]any{
		"ok":     true,
		"old_id": oldID,
		"id":     newID,
		"fact":   newFact,
	}
	if cleanReason != "" {
		resp["reason"] = cleanReason
	}
	writeJSONRedacted(w, http.StatusOK, resp)
}

func (s *Server) handleMemoryDelete(w http.ResponseWriter, r *http.Request) {
	if !IsSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(r.PathValue("id")), 10, 64)
	if err != nil || id <= 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid fact id")
		return
	}
	mem := memory.NewFromEnv(s.deps.Store.DB)
	if err := mem.Forget(id); err != nil {
		if errors.Is(err, memory.ErrFactNotFound) {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.hub.Notify()
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok": true,
		"id": id,
	})
}

// ---------------------------------------------------------------------------
// Whiteboard & Improvement Ideas

func formatWhiteboardEntry(e whiteboard.Entry) map[string]any {
	row := map[string]any{
		"id":             e.ID,
		"key":            e.Key,
		"value_json":     e.ValueJSON,
		"author_mode":    e.AuthorMode,
		"author_session": e.AuthorSession,
		"ts":             e.Ts.UTC().Format(time.RFC3339Nano),
	}
	var parsed any
	if err := json.Unmarshal([]byte(e.ValueJSON), &parsed); err == nil {
		row["value"] = parsed
	}
	return row
}

func (s *Server) handleWhiteboardList(w http.ResponseWriter, _ *http.Request) {
	wb := whiteboard.New(s.deps.Store.DB)
	entries, err := wb.List(200)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, formatWhiteboardEntry(e))
	}
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"entries": out,
	})
}

func (s *Server) handleWhiteboardPut(w http.ResponseWriter, r *http.Request) {
	if !IsSameOriginLocalRequest(r) {
		writeJSONError(w, http.StatusForbidden, "cross-origin request denied")
		return
	}
	key := strings.TrimSpace(r.PathValue("key"))
	if !isSafeID(key) {
		writeJSONError(w, http.StatusBadRequest, "invalid whiteboard key")
		return
	}
	var req struct {
		Value      json.RawMessage `json:"value"`
		Note       string          `json:"note"`
		AuthorMode string          `json:"author_mode"`
	}
	if err := decodeBoundedJSON(w, r, &req); err != nil {
		writeDecodeJSONError(w, err)
		return
	}
	trimmedVal := bytes.TrimSpace(req.Value)
	note := strings.TrimSpace(req.Note)
	if len(trimmedVal) == 0 && note == "" {
		writeJSONError(w, http.StatusBadRequest, "value or note is required")
		return
	}

	var valueJSON string
	if len(trimmedVal) == 0 {
		b, _ := json.Marshal(map[string]any{"note": note})
		valueJSON = string(b)
	} else {
		if !json.Valid(trimmedVal) {
			writeJSONError(w, http.StatusBadRequest, "value must be valid JSON")
			return
		}
		if note != "" {
			var obj map[string]any
			if err := json.Unmarshal(trimmedVal, &obj); err == nil && obj != nil {
				if _, exists := obj["note"]; !exists {
					obj["note"] = note
				}
				b, _ := json.Marshal(obj)
				valueJSON = string(b)
			} else {
				valueJSON = string(trimmedVal)
			}
		} else {
			valueJSON = string(trimmedVal)
		}
	}

	wb := whiteboard.New(s.deps.Store.DB)
	entry := whiteboard.Entry{
		Key:        key,
		ValueJSON:  valueJSON,
		AuthorMode: firstNonEmptyStr(strings.TrimSpace(req.AuthorMode), "web"),
		Ts:         time.Now(),
	}
	id, err := wb.Set(entry)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	entry.ID = id
	s.hub.Notify()
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ok":    true,
		"entry": formatWhiteboardEntry(entry),
	})
}

func (s *Server) handleIdeas(w http.ResponseWriter, r *http.Request) {
	mode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("mode")))
	board := improve.NewBoard(s.deps.Store)
	ideas, err := board.List(improve.ListOptions{Limit: 500, Newest: true})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	prefix := normalizeTagPrefix("mode")
	out := make([]map[string]any, 0, len(ideas))
	for _, idea := range ideas {
		if idea == nil {
			continue
		}
		if mode != "" && !ideaMatchesMode(idea, prefix, mode) {
			continue
		}
		tags := idea.Tags
		if tags == nil {
			tags = []string{}
		}
		meta := idea.Meta
		if meta == nil {
			meta = map[string]any{}
		}
		out = append(out, map[string]any{
			"id":           idea.ID,
			"title":        idea.Title,
			"body":         idea.Body,
			"source":       idea.Source,
			"severity":     idea.Severity,
			"status":       idea.Status,
			"created_at":   idea.CreatedAt.UTC().Format(time.RFC3339Nano),
			"updated_at":   idea.UpdatedAt.UTC().Format(time.RFC3339Nano),
			"attempts":     idea.Attempts,
			"last_session": idea.LastSession,
			"last_error":   idea.LastError,
			"summary":      idea.Summary,
			"tags":         tags,
			"meta":         meta,
		})
	}
	writeJSONRedacted(w, http.StatusOK, map[string]any{
		"ideas": out,
		"mode":  mode,
	})
}
