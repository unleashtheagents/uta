package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/lsp"
	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/steer"
	"github.com/unleashtheagents/uta/internal/version"
)

func newMissionLspCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "lsp",
		Short: "serve steer diagnostics, formatting, and telemetry hover to an editor (LSP over stdio)",
		Long: `Speaks the Language Server Protocol base protocol (JSON-RPC 2.0 with
Content-Length framing) on stdin/stdout. The method surface covers push
diagnostics, formatting, and historical telemetry hover:
initialize/initialized, textDocument/didOpen, didChange (full sync),
didClose, textDocument/formatting, textDocument/hover, shutdown/exit.
Every open and every edit re-runs the same parse + static checks as
'uta mission check' and pushes textDocument/publishDiagnostics — no
tokens spent. textDocument/formatting answers with the same canonical
shape as 'uta mission fmt', as one whole-document edit — or null when
the program has parse errors or // comments the v0 formatter would drop,
the same inputs fmt refuses. textDocument/hover enriches agent fn
declarations and call sites with historical pass rate, p50/p95 tokens,
average USD cost, and p50 latency from SQLite when available.

Unlike 'uta mission check', the 'policy P' profile lookup is skipped:
it reads the filesystem, and per-keystroke diagnostics should not.

Editor setup is one stanza: register "uta mission lsp" as the language
server for *.steer files.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			srv := lsp.NewServer("uta-steer", version.Version, steerDiagnostics)
			srv.SetFormatter(steerFormat)
			telFn, closeTel := newLazySteerTelemetry(cmd.Context())
			defer closeTel()
			srv.SetTelemetry(telFn)
			return srv.Serve(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
}

func activeLSPDBPath() string {
	globalHome, err := paths.Home()
	if err != nil {
		return ""
	}
	stateDir := globalHome
	if os.Getenv("UTA_HOME") == "" {
		cwd, _ := os.Getwd()
		if root, ok := paths.FindProjectRoot(cwd); ok {
			if _, perr := config.LoadProject(root); perr == nil {
				stateDir = paths.ProjectStateDir(root)
			}
		}
	}
	return paths.DB(stateDir)
}

func newLazySteerTelemetry(ctx context.Context) (lsp.TelemetryFunc, func()) {
	type cacheEntry struct {
		tel       *lsp.FnTelemetry
		fetchedAt time.Time
	}
	const cacheTTL = 30 * time.Second
	var (
		mu    sync.Mutex
		app   *App
		cache = map[string]cacheEntry{}
	)
	telFn := func(name string) *lsp.FnTelemetry {
		mu.Lock()
		if entry, ok := cache[name]; ok && time.Since(entry.fetchedAt) < cacheTTL {
			mu.Unlock()
			return entry.tel
		}
		if app == nil {
			if dbPath := activeLSPDBPath(); dbPath != "" {
				if _, err := os.Stat(dbPath); err == nil {
					if opened, aerr := newApp(ctx); aerr == nil {
						app = opened
					}
				}
			}
		}
		var db *sql.DB
		if app != nil && app.Store != nil {
			db = app.Store.DB
		}
		mu.Unlock()
		if db == nil {
			return nil
		}
		tel := querySteerFnTelemetry(db, name)
		mu.Lock()
		cache[name] = cacheEntry{tel: tel, fetchedAt: time.Now()}
		mu.Unlock()
		return tel
	}
	closeFn := func() {
		mu.Lock()
		defer mu.Unlock()
		if app != nil {
			app.Close()
			app = nil
		}
		clear(cache)
	}
	return telFn, closeFn
}

func escapeSQLiteLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func matchesSteerFnSubtask(fnName, title, specID string) bool {
	if title == fnName || strings.HasPrefix(title, fnName+"(") {
		return true
	}
	if specID == fnName || strings.HasSuffix(specID, "-"+fnName) {
		return true
	}
	return false
}

func querySteerFnTelemetry(db *sql.DB, fnName string) *lsp.FnTelemetry {
	fnName = strings.TrimSpace(fnName)
	if db == nil || fnName == "" {
		return nil
	}
	esc := escapeSQLiteLike(fnName)
	rows, err := db.Query(
		`SELECT status, started_at, completed_at, COALESCE(meta_json, '{}'), COALESCE(title, ''), COALESCE(spec_id, '')
		 FROM subtasks
		 WHERE (
		   title = ?
		   OR title LIKE ? ESCAPE '\'
		   OR spec_id = ?
		   OR spec_id LIKE ? ESCAPE '\'
		 )
		 AND status NOT IN ('pending', 'running')
		 ORDER BY rowid DESC
		 LIMIT 500`,
		fnName, esc+"(%", fnName, "%-"+esc,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var (
		calls     int
		passed    int
		totalUSD  float64
		tokens    []int64
		durations []int64
	)
	for rows.Next() {
		var (
			status      string
			startedNs   sql.NullInt64
			completedNs sql.NullInt64
			metaRaw     string
			title       string
			specID      string
		)
		if err := rows.Scan(&status, &startedNs, &completedNs, &metaRaw, &title, &specID); err != nil {
			continue
		}
		if !matchesSteerFnSubtask(fnName, title, specID) {
			continue
		}
		if strings.HasSuffix(title, " (recovered)") {
			continue
		}
		var meta struct {
			TokensIn      int64   `json:"tokens_in"`
			TokensOut     int64   `json:"tokens_out"`
			ExactUSD      float64 `json:"exact_usd"`
			USD           float64 `json:"usd"`
			USDCents      float64 `json:"usd_cents"`
			RecoveredFrom string  `json:"recovered_from"`
		}
		if metaRaw != "" {
			_ = json.Unmarshal([]byte(metaRaw), &meta)
		}
		if meta.RecoveredFrom != "" {
			continue
		}

		calls++
		switch strings.ToLower(strings.TrimSpace(status)) {
		case "completed", "ok", "done":
			passed++
		}

		if tok := meta.TokensIn + meta.TokensOut; tok > 0 {
			tokens = append(tokens, tok)
		}

		usd := meta.ExactUSD
		if usd == 0 && meta.USD > 0 {
			usd = meta.USD
		}
		if usd == 0 && meta.USDCents > 0 {
			usd = meta.USDCents / 100.0
		}
		totalUSD += usd

		if startedNs.Valid && completedNs.Valid && completedNs.Int64 >= startedNs.Int64 {
			durMs := (completedNs.Int64 - startedNs.Int64) / int64(time.Millisecond)
			durations = append(durations, durMs)
		}
	}
	if calls == 0 {
		return nil
	}

	slices.Sort(tokens)
	slices.Sort(durations)

	return &lsp.FnTelemetry{
		Calls:         calls,
		PassRate:      float64(passed) / float64(calls),
		P50Tokens:     percentileInt64(tokens, 0.50),
		P95Tokens:     percentileInt64(tokens, 0.95),
		AvgUSD:        totalUSD / float64(calls),
		P50DurationMs: percentileInt64(durations, 0.50),
	}
}

func percentileInt64(sorted []int64, p float64) int64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(n))) - 1
	if idx < 0 {
		idx = 0
	} else if idx >= n {
		idx = n - 1
	}
	return sorted[idx]
}

// steerDiagnostics is the DiagnoseFunc behind `uta mission lsp`: the same
// parse → check pipeline as `uta mission check`, positions shifted to the
// protocol's zero-based lines and columns.
func steerDiagnostics(uri, text string) []lsp.Diagnostic {
	// URIs use '/' regardless of platform, so path (not filepath) gives
	// the bare file name steer diagnostics carry.
	prog, pd := steer.Parse(path.Base(uri), text)
	if pd != nil {
		return []lsp.Diagnostic{steerDiagToLSP(*pd)}
	}
	diags := steer.Check(prog, text)
	out := make([]lsp.Diagnostic, 0, len(diags))
	for _, d := range diags {
		out = append(out, steerDiagToLSP(d))
	}
	return out
}

// steerFormat is the FormatFunc behind `uta mission lsp`: the same
// canonical print as `uta mission fmt`, refusing the same inputs — a
// program with parse errors, or one with // comments the v0 formatter
// would drop. Like fmt, a leading #! shebang line is carried over.
func steerFormat(uri, text string) (string, bool) {
	prog, pd := steer.Parse(path.Base(uri), text)
	if pd != nil || steer.HasComments(text) {
		return "", false
	}
	out := steer.Format(prog)
	if strings.HasPrefix(text, "#!") {
		line := text
		if nl := strings.IndexByte(text, '\n'); nl >= 0 {
			line = text[:nl]
		}
		out = strings.TrimRight(line, "\r") + "\n" + out
	}
	return out, true
}

func steerDiagToLSP(d steer.Diag) lsp.Diagnostic {
	sev := lsp.SeverityError
	if d.Warning {
		sev = lsp.SeverityWarning
	}
	// steer positions are 1-based; a zero-width range at the offending
	// column is enough for editors to place the squiggle.
	pos := lsp.Position{Line: max(d.Pos.Line-1, 0), Character: max(d.Pos.Col-1, 0)}
	return lsp.Diagnostic{
		Range:    lsp.Range{Start: pos, End: pos},
		Severity: sev,
		Source:   "steer",
		Message:  d.Msg,
	}
}
