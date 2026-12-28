package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mattn/go-isatty"

	"github.com/unleashtheagents/uta/internal/trajectory"
)

type subtaskLane struct {
	specID    string
	title     string
	worker    string
	startedAt time.Time
	lastTool  string
}

var ttySpinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// Renderer subscribes to the trajectory bus and writes a friendly,
// multi-lane progress log to stderr. Color is enabled iff stderr is a TTY
// and neither --no-color nor NO_COLOR disable it.
type Renderer struct {
	w        io.Writer
	color    bool
	isTTY    bool
	mu       sync.Mutex
	phase    string
	started  time.Time
	doneSubs int
	// lastSession is the most recent session id announced to the user.
	// Handoff chains reuse one renderer across sessions, so each new id
	// gets its own line.
	lastSession string
	// Live usage accumulated from subtask_completed payloads, surfaced in
	// the final "Done" line so spend is visible without `uta perf`.
	tokensIn  int64
	tokensOut int64
	usdCents  int64
	exactUSD  float64
	// running tracks in-flight subtask ids; assistant text streams as
	// prose only while exactly one is running (multi-lane milestones otherwise).
	running map[string]bool
	// lanes maps runtime subtask UUID -> spec metadata for parallel lane callouts.
	lanes     map[string]subtaskLane
	planTotal int
	// streaming is true while assistant prose is being written inline on a
	// gutter line; the next dot, tool call or interjection closes it.
	streaming bool
	// width is the terminal column count (0 when not a terminal). Gutter
	// prose and diffs are wrapped to it so no renderer-owned line ever
	// soft-wraps in the terminal. widthFn optionally overrides terminal size
	// lookup (used in unit tests to simulate terminal resizes).
	width   int
	widthFn func() int
	// streamCol tracks the current column on the open gutter line.
	streamCol int
	// TTY spinner / live lane heartbeat state (active only when isTTY is true).
	heartbeatInterval time.Duration
	spinIdx           int
	spinnerShown      bool
	lastEventAt       time.Time
}

const (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiDim    = "\x1b[2m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiRed    = "\x1b[31m"
	ansiCyan   = "\x1b[36m"
)

// NewRenderer constructs a progress renderer. forceNoColor overrides
// auto-detection; pass true when --no-color is set.
func NewRenderer(w io.Writer, forceNoColor bool) *Renderer {
	color := !forceNoColor
	if os.Getenv("NO_COLOR") != "" {
		color = false
	}
	isTTY := false
	if f, ok := w.(*os.File); ok {
		if isatty.IsTerminal(f.Fd()) {
			isTTY = true
		} else {
			color = false
		}
	}
	return &Renderer{
		w:                 w,
		color:             color,
		isTTY:             isTTY,
		started:           time.Now(),
		width:             termWidth(w),
		heartbeatInterval: time.Second,
	}
}

// Subscribe attaches to bus and renders events as they arrive. On an
// interactive TTY, a periodic heartbeat updates the spinner and active lane
// elapsed timers while workers think silently. The returned channel closes
// when the bus is shut down and the renderer has drained.
func (r *Renderer) Subscribe(bus *trajectory.Bus) <-chan struct{} {
	done := make(chan struct{})
	ch := bus.Subscribe(256)
	r.mu.Lock()
	useHeartbeat := r.isTTY && r.heartbeatInterval > 0
	interval := r.heartbeatInterval
	r.mu.Unlock()

	go func() {
		defer close(done)
		if !useHeartbeat {
			for ev := range ch {
				r.handle(ev)
			}
			r.finish()
			return
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case ev, ok := <-ch:
				if !ok {
					r.finish()
					return
				}
				r.handle(ev)
			case now := <-ticker.C:
				r.heartbeatTickAt(now)
			}
		}
	}()
	return done
}

// FormatActiveLanes returns a plain-text status summary of currently running
// subtask lanes, including workers, active tools, completion count, and live
// per-lane elapsed durations (e.g. "2 active (1/3 done): [s1 @claude 1.4s] [s2 @codex · run_command 0.8s]").
// Returns "" when no subtasks are in flight.
func (r *Renderer) FormatActiveLanes() string {
	return r.formatActiveLanesAt(time.Now())
}

func (r *Renderer) formatActiveLanesAt(now time.Time) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.formatActiveLanesLocked(now)
}

func (r *Renderer) formatActiveLanesLocked(now time.Time) string {
	if len(r.running) == 0 {
		return ""
	}
	type activeEntry struct {
		sortKey string
		text    string
	}
	entries := make([]activeEntry, 0, len(r.running))
	for subID := range r.running {
		lane := r.lanes[subID]
		idLabel := lane.specID
		if idLabel == "" {
			idLabel = shortID(subID)
		}
		var parts []string
		parts = append(parts, idLabel)
		if lane.worker != "" {
			parts = append(parts, "@"+lane.worker)
		}
		if lane.lastTool != "" {
			parts = append(parts, "· "+lane.lastTool)
		}
		if !lane.startedAt.IsZero() {
			dur := now.Sub(lane.startedAt)
			if dur < 0 {
				dur = 0
			}
			parts = append(parts, formatLaneDuration(dur))
		}
		entries = append(entries, activeEntry{
			sortKey: idLabel + "\x00" + subID,
			text:    "[" + strings.Join(parts, " ") + "]",
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].sortKey < entries[j].sortKey
	})

	formatted := make([]string, len(entries))
	for i, e := range entries {
		formatted[i] = e.text
	}
	if r.planTotal > 1 {
		return fmt.Sprintf("%d active (%d/%d done): %s", len(entries), r.doneSubs, r.planTotal, strings.Join(formatted, " "))
	}
	return fmt.Sprintf("%d active: %s", len(entries), strings.Join(formatted, " "))
}

func formatLaneDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	mins := int(d / time.Minute)
	secs := int((d % time.Minute) / time.Second)
	return fmt.Sprintf("%dm%02ds", mins, secs)
}

func (r *Renderer) heartbeatTickAt(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.heartbeatTickLocked(now)
}

func (r *Renderer) refreshWidthLocked() {
	if r.widthFn != nil {
		if cols := r.widthFn(); cols > 0 {
			r.width = cols
		}
		return
	}
	if r.isTTY {
		if cols := termWidth(r.w); cols > 0 {
			r.width = cols
		}
	}
}

func (r *Renderer) heartbeatTickLocked(now time.Time) {
	if !r.isTTY || r.phase == "" || r.streaming {
		return
	}
	if r.heartbeatInterval > 0 && !r.lastEventAt.IsZero() && now.Sub(r.lastEventAt) < r.heartbeatInterval/2 {
		return
	}
	r.refreshWidthLocked()
	frame := ttySpinnerFrames[r.spinIdx%len(ttySpinnerFrames)]
	r.spinIdx++

	summary := r.formatActiveLanesLocked(now)
	if summary == "" && !r.started.IsZero() {
		summary = formatLaneDuration(now.Sub(r.started))
	}

	plainPhase := r.phase + "…"
	if r.width > 16 && summary != "" {
		budget := r.width - 6 - len([]rune(plainPhase))
		if budget > 8 {
			summary = truncateRunes(summary, budget)
		} else {
			summary = ""
		}
	}

	if summary != "" {
		fmt.Fprintf(r.w, "\r\x1b[2K  %s %s %s", r.cyan(frame), r.dim(plainPhase), r.dim(summary))
	} else {
		fmt.Fprintf(r.w, "\r\x1b[2K  %s %s", r.cyan(frame), r.dim(plainPhase))
	}
	r.spinnerShown = true
}

// clearSpinnerLocked erases an in-place TTY heartbeat line and restores the
// static phase prompt before permanent output is written.
func (r *Renderer) clearSpinnerLocked() {
	if !r.spinnerShown {
		return
	}
	r.spinnerShown = false
	if r.phase != "" {
		fmt.Fprintf(r.w, "\r\x1b[2K  %s ", r.dim(r.phase+"…"))
	} else {
		fmt.Fprint(r.w, "\r\x1b[2K")
	}
}

// ShowGoal prints a leading "→ Goal: ..." line. Call once before the run starts.
func (r *Renderer) ShowGoal(goal, worker string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	one := strings.ReplaceAll(strings.TrimSpace(goal), "\n", " ")
	if len(one) > 96 {
		one = one[:95] + "…"
	}
	fmt.Fprintf(r.w, "%s %s\n", r.cyan("→"), r.bold(one))
	fmt.Fprintf(r.w, "%s\n", r.dim(fmt.Sprintf("  worker=%s", worker)))
}

func (r *Renderer) c(s, code string) string {
	if !r.color {
		return s
	}
	return code + s + ansiReset
}

func (r *Renderer) green(s string) string  { return r.c(s, ansiGreen) }
func (r *Renderer) red(s string) string    { return r.c(s, ansiRed) }
func (r *Renderer) yellow(s string) string { return r.c(s, ansiYellow) }
func (r *Renderer) cyan(s string) string   { return r.c(s, ansiCyan) }
func (r *Renderer) bold(s string) string   { return r.c(s, ansiBold) }
func (r *Renderer) dim(s string) string    { return r.c(s, ansiDim) }

// startPhase begins a new labeled phase. Caller must hold r.mu.
func (r *Renderer) startPhaseLocked(label string) {
	r.clearSpinnerLocked()
	if r.phase != "" {
		// Force-close any prior unclosed phase with a quiet newline.
		fmt.Fprintln(r.w)
	}
	r.phase = label
	fmt.Fprintf(r.w, "  %s ", r.dim(label+"…"))
}

func (r *Renderer) endPhaseLocked(suffixGreen, suffixDim string) {
	if r.phase == "" {
		return
	}
	r.clearSpinnerLocked()
	r.endStreamLocked()
	parts := []string{r.green("✓")}
	if suffixGreen != "" {
		parts = append(parts, r.green(suffixGreen))
	}
	if suffixDim != "" {
		parts = append(parts, r.dim(suffixDim))
	}
	fmt.Fprintf(r.w, " %s\n", strings.Join(parts, " "))
	r.phase = ""
}

func (r *Renderer) dotLocked(marker string) {
	if r.phase == "" {
		return
	}
	r.clearSpinnerLocked()
	r.endStreamLocked()
	if marker == "" {
		marker = r.dim(".")
	}
	fmt.Fprint(r.w, marker)
}

// endStreamLocked closes an open prose line and restores the phase label
// so dots keep a home. No-op when nothing is streaming.
func (r *Renderer) endStreamLocked() {
	if !r.streaming {
		return
	}
	r.streaming = false
	fmt.Fprintf(r.w, "\n  %s ", r.dim(r.phase+"…"))
}

// interjectLocked prints a full line mid-phase (budget warnings, alerts)
// without corrupting the dot stream: it breaks the current line, prints the
// message, and restarts the phase label so dots keep a home. Caller must
// hold r.mu.
func (r *Renderer) interjectLocked(line string) {
	r.clearSpinnerLocked()
	r.refreshWidthLocked()
	if r.width > 12 {
		line = truncateRunes(line, r.width-8)
	}
	if r.phase == "" {
		fmt.Fprintf(r.w, "  %s\n", line)
		return
	}
	if r.streaming {
		r.streaming = false
		fmt.Fprintln(r.w)
	}
	fmt.Fprintf(r.w, "\n  %s\n", line)
	fmt.Fprintf(r.w, "  %s ", r.dim(r.phase+"…"))
}

// streamTextLocked writes assistant prose inline on dim, gutter-marked
// lines inside the current phase. Chunks arrive as the model generates
// them, so the text flows like a terminal stream; the phase label returns
// only when something else (a dot, a tool call) interrupts. Caller must
// hold r.mu and ensure a phase is active.
func (r *Renderer) streamTextLocked(text string) {
	r.clearSpinnerLocked()
	r.refreshWidthLocked()
	const gutter = 4 // "  │ "
	// Prefer breaking at a space once past softLimit; never let the line
	// reach the terminal edge (hardLimit), even mid-word.
	softLimit := r.width - gutter - 26
	hardLimit := r.width - gutter - 2
	if r.width <= 0 {
		softLimit, hardLimit = 1<<30, 1<<30
	} else if hardLimit < 8 {
		hardLimit = 8
	}
	if softLimit < 20 {
		softLimit = hardLimit - 1
	}
	if !r.streaming {
		r.streaming = true
		r.streamCol = 0
		fmt.Fprintf(r.w, "\n  %s ", r.dim("│"))
		text = strings.TrimLeft(text, "\n")
	}
	newGutterLine := func() {
		fmt.Fprintf(r.w, "\n  %s ", r.dim("│"))
		r.streamCol = 0
	}
	var seg strings.Builder
	flush := func() {
		if seg.Len() > 0 {
			fmt.Fprint(r.w, r.dim(seg.String()))
			seg.Reset()
		}
	}
	for _, c := range text {
		switch {
		case c == '\n':
			flush()
			newGutterLine()
		case c == ' ' && r.streamCol >= softLimit:
			flush()
			newGutterLine()
		default:
			if r.streamCol >= hardLimit {
				flush()
				newGutterLine()
			}
			seg.WriteRune(c)
			r.streamCol++
		}
	}
	flush()
}

// usageSuffix renders the accumulated token/cost totals for the final
// summary line, or "" when nothing was recorded (provider didn't report
// usage). Caller must hold r.mu.
func (r *Renderer) usageSuffix() string {
	total := r.tokensIn + r.tokensOut
	if total == 0 && r.usdCents == 0 && r.exactUSD == 0 {
		return ""
	}
	s := fmt.Sprintf(", %s tokens", humanCount(total))
	switch {
	case r.exactUSD > 0 && r.exactUSD < 0.01:
		s += fmt.Sprintf(", ~$%.4f", r.exactUSD)
	case r.exactUSD > 0:
		s += fmt.Sprintf(", ~$%.2f", r.exactUSD)
	case r.usdCents > 0:
		s += fmt.Sprintf(", ~$%.2f", float64(r.usdCents)/100)
	}
	return s
}

// humanCount renders 12345 as "12.3k" — compact enough for a status line.
func humanCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func (r *Renderer) handle(ev trajectory.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastEventAt = time.Now()

	switch ev.Kind {
	case trajectory.GoalReceived:
		// Announce the session id up front so long runs can be followed
		// (uta trajectory <id>) or recovered without waiting for the end.
		if ev.SessionID != "" && ev.SessionID != r.lastSession {
			r.lastSession = ev.SessionID
			fmt.Fprintf(r.w, "%s\n", r.dim(fmt.Sprintf("  session=%s", shortID(ev.SessionID))))
		}
		r.startPhaseLocked("Planning")

	case trajectory.PlanProposed:
		var p struct {
			Subtasks []struct {
				ID     string   `json:"id"`
				Title  string   `json:"title"`
				Worker string   `json:"worker"`
				Needs  []string `json:"needs"`
				Gate   *struct {
					Cmd string `json:"cmd"`
				} `json:"gate"`
			} `json:"subtasks"`
			Source string `json:"source"`
		}
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			r.endPhaseLocked("", r.yellow("plan payload unparseable"))
			r.doneSubs = 0
			r.startPhaseLocked("Running subtasks")
			return
		}
		n := len(p.Subtasks)
		r.planTotal = n
		suffix := fmt.Sprintf("%d subtask", n)
		if n != 1 {
			suffix += "s"
		}
		switch p.Source {
		case "workflow-yaml":
			suffix += " (from workflow)"
		case "direct":
			suffix = "direct turn"
		}
		r.endPhaseLocked(suffix, "")
		// When multiple named subtasks are planned, render the DAG lane tree
		// up front so the operator sees every parallel lane, worker, dependency,
		// and gate before workers launch.
		if n > 1 {
			hasTitles := false
			for _, st := range p.Subtasks {
				if strings.TrimSpace(st.Title) != "" {
					hasTitles = true
					break
				}
			}
			if hasTitles {
				for i, st := range p.Subtasks {
					branch := "├─"
					if i == n-1 {
						branch = "└─"
					}
					id := st.ID
					if id == "" {
						id = fmt.Sprintf("s%d", i+1)
					}
					line := fmt.Sprintf("    %s [%s] %s", branch, id, truncateRunes(strings.TrimSpace(st.Title), 64))
					if st.Worker != "" {
						line += fmt.Sprintf(" (@%s)", st.Worker)
					}
					if len(st.Needs) > 0 {
						line += fmt.Sprintf(" ← %s", strings.Join(st.Needs, ","))
					}
					if st.Gate != nil && strings.TrimSpace(st.Gate.Cmd) != "" {
						line += fmt.Sprintf(" [gate: %s]", truncateRunes(strings.TrimSpace(st.Gate.Cmd), 32))
					}
					fmt.Fprintf(r.w, "%s\n", r.dim(line))
				}
			}
		}
		r.doneSubs = 0
		r.startPhaseLocked(fmt.Sprintf("Running %s", suffix))

	case trajectory.PlanFallback:
		r.endPhaseLocked("", r.yellow("planner output unparseable; using fallback"))
		r.startPhaseLocked("Running 1 subtask")

	case trajectory.SubtaskStarted:
		if ev.SubtaskID != "" {
			if r.running == nil {
				r.running = map[string]bool{}
			}
			r.running[ev.SubtaskID] = true
			startTs := ev.Ts
			if startTs.IsZero() {
				startTs = time.Now()
			}
			var p struct {
				SpecID string `json:"spec_id"`
				Title  string `json:"title"`
				Worker string `json:"worker"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			if r.lanes == nil {
				r.lanes = map[string]subtaskLane{}
			}
			r.lanes[ev.SubtaskID] = subtaskLane{
				specID:    p.SpecID,
				title:     p.Title,
				worker:    p.Worker,
				startedAt: startTs,
			}
		}
		r.dotLocked("")

	case trajectory.SubtaskAssistantText:
		// Single-stream case: when exactly one subtask is in flight, show
		// the worker's actual prose as it lands instead of a dot. With
		// parallel subtasks the streams would interleave, so they stay dots.
		if r.phase != "" && len(r.running) == 1 && r.running[ev.SubtaskID] {
			var p struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(ev.Payload, &p); err == nil && strings.TrimSpace(p.Text) != "" {
				r.streamTextLocked(p.Text)
				return
			}
		}
		r.dotLocked("")

	case trajectory.SubtaskToolCall:
		if r.phase == "" {
			return
		}
		var p struct {
			Tool      string `json:"tool_name"`
			Arguments string `json:"arguments"`
		}
		if err := json.Unmarshal(ev.Payload, &p); err == nil && p.Tool != "" {
			if ev.SubtaskID != "" {
				if lane, ok := r.lanes[ev.SubtaskID]; ok {
					lane.lastTool = p.Tool
					r.lanes[ev.SubtaskID] = lane
				}
			}
			if len(r.running) == 1 && r.running[ev.SubtaskID] {
				r.toolCallLocked(p.Tool, toolArgSummary(p.Arguments))
				return
			}
			if lane, ok := r.lanes[ev.SubtaskID]; ok && lane.specID != "" {
				arg := toolArgSummary(p.Arguments)
				label := fmt.Sprintf("[%s] ⚙ %s", lane.specID, p.Tool)
				if arg != "" {
					label += " " + arg
				}
				r.interjectLocked(r.dim(label))
				return
			}
		}
		r.dotLocked("")

	case trajectory.SubtaskToolResult:
		if r.phase != "" && len(r.running) == 1 && r.running[ev.SubtaskID] {
			var p struct {
				Tool    string `json:"tool_name"`
				Output  string `json:"output"`
				IsError bool   `json:"is_error"`
				Diff    string `json:"diff"`
				Path    string `json:"path"`
			}
			if err := json.Unmarshal(ev.Payload, &p); err == nil {
				switch {
				case p.Diff != "":
					r.diffLocked(p.Diff)
					return
				case p.IsError:
					// Guard verdicts (policy denials, sentinel blocks) are
					// alarms; an ordinary non-zero tool exit is routine
					// feedback the worker iterates on — render it dim so it
					// doesn't read as a run failure.
					line := "  " + p.Tool + ": " + firstLine(p.Output)
					if guardBlockedOutput(p.Output) {
						r.interjectLocked(r.red("  ✗" + line))
					} else {
						r.interjectLocked(r.dim("  ·" + line))
					}
					return
				}
			}
		}
		r.dotLocked("")

	case trajectory.SubtaskStdout:
		// A model that wrote its tool calls as text has just had that text
		// streamed to the screen; say what it was and that it is being run.
		var p struct {
			Type  string `json:"type"`
			Count int    `json:"count"`
		}
		if json.Unmarshal(ev.Payload, &p) == nil && p.Type == "text_tool_calls" {
			r.interjectLocked(r.dim(fmt.Sprintf("↳ the model wrote %d tool call(s) as text; running them", p.Count)))
			return
		}
		r.dotLocked("")

	case trajectory.GatePassed:
		var p struct {
			Cmd string `json:"cmd"`
		}
		_ = json.Unmarshal(ev.Payload, &p)
		prefix := "gate passed"
		if lane, ok := r.lanes[ev.SubtaskID]; ok && lane.specID != "" {
			prefix = fmt.Sprintf("[%s] gate passed", lane.specID)
		}
		if strings.TrimSpace(p.Cmd) != "" {
			prefix += ": " + truncateRunes(strings.TrimSpace(p.Cmd), 60)
		}
		r.interjectLocked(r.green("✓ ") + r.dim(prefix))

	case trajectory.GateFailed:
		var p struct {
			Cmd  string `json:"cmd"`
			Exit int    `json:"exit"`
		}
		_ = json.Unmarshal(ev.Payload, &p)
		prefix := fmt.Sprintf("gate exited %d", p.Exit)
		if lane, ok := r.lanes[ev.SubtaskID]; ok && lane.specID != "" {
			prefix = fmt.Sprintf("[%s] gate exited %d", lane.specID, p.Exit)
		}
		if strings.TrimSpace(p.Cmd) != "" {
			prefix += " (" + truncateRunes(strings.TrimSpace(p.Cmd), 48) + ")"
		}
		r.interjectLocked(r.yellow("⚠ " + prefix))

	case trajectory.SubtaskCompleted:
		r.doneSubs++
		lane, hasLane := r.lanes[ev.SubtaskID]
		delete(r.running, ev.SubtaskID)
		var p struct {
			SpecID    string  `json:"spec_id"`
			TokensIn  int64   `json:"tokens_in"`
			TokensOut int64   `json:"tokens_out"`
			USDCents  int64   `json:"usd_cents"`
			ExactUSD  float64 `json:"exact_usd"`
		}
		if err := json.Unmarshal(ev.Payload, &p); err == nil {
			r.tokensIn += p.TokensIn
			r.tokensOut += p.TokensOut
			r.usdCents += p.USDCents
			r.exactUSD += p.ExactUSD
		}
		if r.phase != "" && r.planTotal > 1 && hasLane && lane.title != "" {
			specID := lane.specID
			if specID == "" {
				specID = p.SpecID
			}
			label := fmt.Sprintf("[%s] %s (%d/%d)", specID, truncateRunes(lane.title, 54), r.doneSubs, r.planTotal)
			if lane.worker != "" {
				label += " @" + lane.worker
			}
			if !lane.startedAt.IsZero() {
				endTs := ev.Ts
				if endTs.IsZero() {
					endTs = time.Now()
				}
				dur := endTs.Sub(lane.startedAt)
				if dur < 0 {
					dur = 0
				}
				label += fmt.Sprintf(" (%s)", formatLaneDuration(dur))
			}
			r.interjectLocked(r.green("✓ ") + r.dim(label))
		}
		r.dotLocked(r.green("•"))

	case trajectory.SubtaskFailed:
		lane, hasLane := r.lanes[ev.SubtaskID]
		delete(r.running, ev.SubtaskID)
		if r.phase != "" && r.planTotal > 1 && hasLane && lane.specID != "" {
			var p struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(ev.Payload, &p)
			msg := fmt.Sprintf("[%s] failed", lane.specID)
			if p.Error != "" {
				msg += ": " + truncateRunes(firstLine(p.Error), 64)
			}
			r.interjectLocked(r.red("✗ " + msg))
		}
		r.dotLocked(r.red("!"))

	case trajectory.SubtaskSkipped:
		delete(r.running, ev.SubtaskID)
		r.dotLocked(r.yellow("s"))

	case trajectory.WorkspaceIntegrated:
		// An isolated subtask's changes reached the working directory.
		var p struct {
			SpecID     string   `json:"spec_id"`
			Files      int      `json:"files"`
			Merged     []string `json:"merged"`
			LeftBehind []string `json:"left_behind"`
		}
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return
		}
		if p.Files > 0 {
			line := fmt.Sprintf("⇢ %s: merged %d file(s) into the working directory", p.SpecID, p.Files)
			if n := len(p.Merged); n > 0 {
				line += fmt.Sprintf(" (%d combined with a parallel change)", n)
			}
			r.interjectLocked(r.dim(line))
		}
		if len(p.LeftBehind) > 0 {
			r.interjectLocked(r.yellow(fmt.Sprintf("⚠ %s: ignored paths were not merged back: %s (isolation.include carries them)",
				p.SpecID, strings.Join(p.LeftBehind, ", "))))
		}

	case trajectory.WorkspaceConflict:
		var p struct {
			SpecID    string `json:"spec_id"`
			Retry     bool   `json:"retry"`
			Conflicts []struct {
				Path string `json:"path"`
			} `json:"conflicts"`
		}
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return
		}
		paths := make([]string, 0, len(p.Conflicts))
		for _, c := range p.Conflicts {
			paths = append(paths, c.Path)
		}
		line := fmt.Sprintf("%s: changes collide with a parallel change in %s", p.SpecID, strings.Join(paths, ", "))
		if p.Retry {
			r.interjectLocked(r.yellow("⚠ " + line + "; re-running on the current state"))
		} else {
			r.interjectLocked(r.red("✗ " + line))
		}

	case trajectory.GateTampered:
		// A retry weakened the checks instead of fixing the code.
		var p struct {
			SpecID     string `json:"spec_id"`
			Restored   int    `json:"restored"`
			Left       int    `json:"left"`
			Error      string `json:"error"`
			Violations []struct {
				File string `json:"file"`
			} `json:"violations"`
		}
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			return
		}
		if p.Error != "" {
			r.interjectLocked(r.yellow("verify guard: " + p.Error))
			return
		}
		files := make([]string, 0, len(p.Violations))
		seenFile := map[string]bool{}
		for _, v := range p.Violations {
			if !seenFile[v.File] {
				seenFile[v.File] = true
				files = append(files, v.File)
			}
		}
		r.interjectLocked(r.yellow(fmt.Sprintf("⚑ %s: the retry weakened the checks (%d undone, %d left for the worker): %s",
			p.SpecID, p.Restored, p.Left, strings.Join(files, ", "))))

	case trajectory.WorkspaceKept:
		var p struct {
			SpecID string `json:"spec_id"`
			Dir    string `json:"dir"`
		}
		if err := json.Unmarshal(ev.Payload, &p); err == nil && p.Dir != "" {
			r.interjectLocked(r.dim(fmt.Sprintf("%s: workspace kept at %s (uta workspaces clean removes it)", p.SpecID, p.Dir)))
		}

	case trajectory.BudgetWarning:
		var p struct {
			Message string `json:"message"`
		}
		msg := "budget 80% consumed"
		if err := json.Unmarshal(ev.Payload, &p); err == nil && p.Message != "" {
			msg = p.Message
		}
		r.interjectLocked(r.yellow("⚠ " + msg))

	case trajectory.BudgetExhausted:
		var p struct {
			Message string `json:"message"`
		}
		msg := "budget exhausted"
		if err := json.Unmarshal(ev.Payload, &p); err == nil && p.Message != "" {
			msg = "budget exhausted: " + p.Message
		}
		r.interjectLocked(r.red("✗ " + msg))

	case trajectory.CapabilityGateDenied:
		// A tool call the permissions gate or the active MissionProfile's
		// capability gate denied. Name it; the full payload is in the trajectory.
		var p struct {
			Tool    string `json:"tool"`
			Summary string `json:"summary"`
			Reason  string `json:"reason"`
			Source  string `json:"source"`
		}
		if err := json.Unmarshal(ev.Payload, &p); err == nil && p.Tool != "" {
			line := fmt.Sprintf("denied %s", p.Tool)
			if p.Summary != "" {
				line += ": " + truncateRunes(p.Summary, 80)
			}
			if p.Reason != "" {
				line += " (" + truncateRunes(p.Reason, 100) + ")"
			}
			r.interjectLocked(r.yellow("⊘ " + line))
			return
		}
		r.dotLocked(r.yellow("x"))

	case trajectory.SynthesisStarted:
		r.endPhaseLocked("", "")
		r.startPhaseLocked("Synthesizing")

	case trajectory.SynthesisCompleted:
		var p struct {
			Chars int    `json:"chars"`
			Mode  string `json:"mode"`
			Error string `json:"error"`
		}
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			r.endPhaseLocked("", r.yellow("synth payload unparseable"))
			return
		}
		switch {
		case p.Error != "":
			r.endPhaseLocked("", r.yellow("synth failed; joined subtask outputs"))
		case p.Mode == "skip":
			r.endPhaseLocked("", r.dim("(skip mode)"))
		default:
			r.endPhaseLocked("", r.dim(fmt.Sprintf("%d chars", p.Chars)))
		}

	case trajectory.RunCompleted:
		r.clearSpinnerLocked()
		var p struct {
			Status   string `json:"status"`
			Subtasks int    `json:"subtasks"`
		}
		elapsed := time.Since(r.started).Round(time.Second)
		usage := r.usageSuffix()
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			fmt.Fprintf(r.w, "%s %s\n\n", r.green("✓"),
				r.bold(r.green(fmt.Sprintf("Done in %s%s", elapsed, usage))))
			return
		}
		switch p.Status {
		case "partial":
			fmt.Fprintf(r.w, "%s %s\n\n", r.yellow("◐"),
				r.bold(r.yellow(fmt.Sprintf("Partial: %d subtasks, some failed (%s%s)", p.Subtasks, elapsed, usage))))
		default:
			fmt.Fprintf(r.w, "%s %s\n\n", r.green("✓"),
				r.bold(r.green(fmt.Sprintf("Done in %s%s", elapsed, usage))))
		}

	case trajectory.RunFailed:
		r.endPhaseLocked("", "")
		fmt.Fprintf(r.w, "%s %s\n\n", r.red("✗"), r.bold(r.red("Run failed")))

	case trajectory.RunCancelled:
		r.endPhaseLocked("", "")
		fmt.Fprintf(r.w, "%s %s\n\n", r.yellow("×"), r.bold(r.yellow("Run cancelled")))
	}
}

// finish flushes any leftover state when the bus closes mid-run.
func (r *Renderer) finish() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clearSpinnerLocked()
	if r.phase != "" {
		fmt.Fprintln(r.w)
		r.phase = ""
	}
}

// toolArgSummary pulls the one argument worth showing for a tool call.
func toolArgSummary(arguments string) string {
	var args map[string]any
	if json.Unmarshal([]byte(arguments), &args) != nil {
		return ""
	}
	for _, k := range []string{"command", "path", "query", "pattern"} {
		if v, ok := args[k].(string); ok && strings.TrimSpace(v) != "" {
			return truncateRunes(strings.TrimSpace(v), 100)
		}
	}
	if v, ok := args["urls"].([]any); ok && len(v) > 0 {
		if u, ok := v[0].(string); ok {
			return truncateRunes(u, 100)
		}
	}
	// MCP and other tools: show the compact JSON so the user sees what was sent.
	if len(args) > 0 {
		if b, err := json.Marshal(args); err == nil {
			return truncateRunes(string(b), 100)
		}
	}
	return ""
}

// truncateRunes truncates s to at most n visible runes, appending "…".
// ANSI CSI escape sequences (such as "\x1b[31m" and "\x1b[0m") are preserved
// intact and do not count toward visible width; if truncation occurs while an
// ANSI style sequence is open, "\x1b[0m" is appended so color never bleeds
// into the user's terminal.
func truncateRunes(s string, n int) string {
	if n <= 0 {
		if s == "" {
			return ""
		}
		return "…"
	}
	if !strings.ContainsRune(s, '\x1b') {
		r := []rune(s)
		if len(r) <= n {
			return s
		}
		return string(r[:n]) + "…"
	}

	var out strings.Builder
	out.Grow(len(s) + len(ansiReset))
	visible := 0
	ansiOpen := false
	truncated := false

	for i := 0; i < len(s); {
		if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
				j++
			}
			if j < len(s) {
				j++
			}
			seq := s[i:j]
			if visible < n {
				out.WriteString(seq)
				if seq == ansiReset || seq == "\x1b[m" {
					ansiOpen = false
				} else if strings.HasSuffix(seq, "m") {
					ansiOpen = true
				}
			}
			i = j
			continue
		}
		ru, size := utf8.DecodeRuneInString(s[i:])
		if visible >= n {
			truncated = true
			break
		}
		out.WriteRune(ru)
		visible++
		i += size
	}
	if !truncated {
		return s
	}
	out.WriteString("…")
	if ansiOpen {
		out.WriteString(ansiReset)
	}
	return out.String()
}

// toolCallLocked prints "  ⚙ run_command go test ./..." on its own line.
func (r *Renderer) toolCallLocked(tool, arg string) {
	r.clearSpinnerLocked()
	if r.streaming {
		r.streaming = false
	}
	fmt.Fprintln(r.w)
	if arg != "" {
		fmt.Fprintf(r.w, "  %s %s %s\n", r.dim("⚙"), r.bold(tool), r.dim(arg))
	} else {
		fmt.Fprintf(r.w, "  %s %s\n", r.dim("⚙"), r.bold(tool))
	}
}

// diffLocked prints a unified diff with +/- coloring, capped so a large
// rewrite does not flood the terminal.
func (r *Renderer) diffLocked(diff string) {
	r.clearSpinnerLocked()
	r.refreshWidthLocked()
	if r.streaming {
		r.streaming = false
		fmt.Fprintln(r.w)
	}
	const maxLines = 60
	lines := strings.Split(strings.TrimRight(diff, "\n"), "\n")
	maxCol := r.width - 8 // never reach the last column: exact-width rows leave terminals in pending-wrap
	if r.width <= 0 {
		maxCol = 1 << 30
	} else if maxCol < 8 {
		maxCol = 8
	}
	for i, ln := range lines {
		if rs := []rune(ln); len(rs) > maxCol {
			ln = string(rs[:maxCol]) + "…"
		}
		if i >= maxLines {
			fmt.Fprintf(r.w, "    %s\n", r.dim(fmt.Sprintf("… %d more diff lines (/diff shows all)", len(lines)-maxLines)))
			break
		}
		switch {
		case strings.HasPrefix(ln, "+++"), strings.HasPrefix(ln, "---"):
			fmt.Fprintf(r.w, "    %s\n", r.bold(ln))
		case strings.HasPrefix(ln, "@@"):
			fmt.Fprintf(r.w, "    %s\n", r.cyan(ln))
		case strings.HasPrefix(ln, "+"):
			fmt.Fprintf(r.w, "    %s\n", r.green(ln))
		case strings.HasPrefix(ln, "-"):
			fmt.Fprintf(r.w, "    %s\n", r.red(ln))
		default:
			fmt.Fprintf(r.w, "    %s\n", r.dim(ln))
		}
	}
}

// guardBlockedOutput reports whether a failed tool result was produced by one
// of uta's guards (permissions policy, Nemotron sentinel, or the tool gate)
// rather than by the tool itself exiting non-zero.
func guardBlockedOutput(out string) bool {
	return strings.Contains(out, "denied by uta permissions") ||
		strings.Contains(out, "blocked by Nemotron sentinel") ||
		strings.Contains(out, "denied by user")
}
