package cli

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/unleashtheagents/uta/internal/ghpr"
)

func registerWebP2Routes(
	serverCtx context.Context,
	mux *http.ServeMux,
	app *App,
	hub *webNotifyHub,
	errOut io.Writer,
	activeRuns *webActiveRunRegistry,
	ghRun ghpr.Runner,
) {
	if activeRuns == nil {
		activeRuns = newWebActiveRunRegistry()
	}

	mux.HandleFunc("GET /api/runs/active", func(w http.ResponseWriter, r *http.Request) {
		writeJSONRedacted(w, http.StatusOK, map[string]any{
			"runs": activeRuns.list(),
		})
	})
	mux.HandleFunc("POST /api/runs", func(w http.ResponseWriter, r *http.Request) {
		handleWebRunLaunch(serverCtx, w, r, app, hub, errOut, activeRuns)
	})
	mux.HandleFunc("POST /api/runs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		handleWebRunCancel(w, r, app, hub, activeRuns)
	})
	mux.HandleFunc("POST /api/missions/check", handleWebMissionCheck)

	mux.HandleFunc("GET /api/worktrees", func(w http.ResponseWriter, r *http.Request) {
		handleWebWorktreesList(w, r, app)
	})
	mux.HandleFunc("GET /api/worktrees/{id}/diff", func(w http.ResponseWriter, r *http.Request) {
		handleWebWorktreeDiff(w, r, app)
	})
	mux.HandleFunc("POST /api/worktrees/{id}/integrate", func(w http.ResponseWriter, r *http.Request) {
		handleWebWorktreeIntegrate(w, r, app, hub)
	})
	mux.HandleFunc("POST /api/worktrees/{id}/discard", func(w http.ResponseWriter, r *http.Request) {
		handleWebWorktreeDiscard(w, r, app, hub)
	})
	mux.HandleFunc("GET /api/sessions/{id}/checkpoints", func(w http.ResponseWriter, r *http.Request) {
		handleWebSessionCheckpoints(w, r, app)
	})

	mux.HandleFunc("GET /api/prs", func(w http.ResponseWriter, r *http.Request) {
		handleWebPRsList(w, r, app, ghRun)
	})
	mux.HandleFunc("GET /api/prs/{num}", func(w http.ResponseWriter, r *http.Request) {
		handleWebPRDetail(w, r, app, ghRun)
	})
	mux.HandleFunc("POST /api/prs/{num}/reply", func(w http.ResponseWriter, r *http.Request) {
		handleWebPRReply(w, r, app, ghRun)
	})

	mux.HandleFunc("GET /api/ag-ui/stream", func(w http.ResponseWriter, r *http.Request) {
		handleWebAGUIStream(serverCtx, w, r, app, hub)
	})
}

func webWorkdir(app *App) string {
	if app != nil && strings.TrimSpace(app.ProjectRoot) != "" {
		return app.ProjectRoot
	}
	wd, _ := os.Getwd()
	return wd
}
