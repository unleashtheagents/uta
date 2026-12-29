package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/mattn/go-isatty"

	"github.com/unleashtheagents/uta/internal/engine"
)

// PlanStudioOptions configures an interactive Director Plan Studio session,
// including metadata used when exporting the edited DAG to .uta/plans/<slug>.md
// via the studio's `s` / `save` command.
type PlanStudioOptions struct {
	DefaultWorker string
	Available     []string
	RepoDir       string               // target repository root for `.uta/plans/<slug>.md` (defaults to cwd)
	Artifact      *engine.PlanArtifact // optional pre-populated plan artifact metadata
	Goal          string               // fallback goal when Artifact is nil
	SavePath      string               // optional explicit file path override when saving without a slug arg
	ApproveLabel  string               // prompt label for Enter/y (default: "unleash")
	RawIn         io.Reader            // optional underlying TTY reader when in is already wrapped in *bufio.Reader
}

// RunPlanStudio launches the interactive Director Plan Studio DAG editor so an
// operator can inspect, edit prompts/titles, append subtasks, reassign workers,
// attach/clear verification gates, drop subtasks, or save the DAG to
// `.uta/plans/<slug>.md` before execution.
func RunPlanStudio(ctx context.Context, in io.Reader, errw io.Writer, defaultWorker string, available []string, plan engine.Plan) (engine.Plan, error) {
	edited, _, err := RunPlanStudioWithOptions(ctx, in, errw, plan, PlanStudioOptions{
		DefaultWorker: defaultWorker,
		Available:     available,
	})
	return edited, err
}

// runPlanStudio preserves the package-internal entrypoint used by `uta run`
// and `uta shell`.
func runPlanStudio(ctx context.Context, in io.Reader, errw io.Writer, defaultWorker string, available []string, plan engine.Plan) (engine.Plan, error) {
	return RunPlanStudio(ctx, in, errw, defaultWorker, available, plan)
}

// RunPlanStudioWithOptions runs the interactive Director Plan Studio with full
// options and returns the edited plan, the last path saved via `s`/`save` (if
// any), and any cancellation error.
func RunPlanStudioWithOptions(ctx context.Context, in io.Reader, errw io.Writer, plan engine.Plan, opts PlanStudioOptions) (engine.Plan, string, error) {
	if len(plan.Subtasks) == 0 {
		return plan, "", nil
	}
	ttyIn := opts.RawIn
	if ttyIn == nil {
		ttyIn = in
	}
	if f, ok := ttyIn.(*os.File); ok {
		resuppress := restoreEchoDuring(f)
		defer resuppress()
	}

	br, ok := in.(*bufio.Reader)
	if !ok {
		br = bufio.NewReader(in)
	}
	defaultWorker := opts.DefaultWorker
	available := opts.Available
	approveLabel := strings.TrimSpace(opts.ApproveLabel)
	if approveLabel == "" {
		approveLabel = "unleash"
	}

	var savedPath string
	renderPlanStudioTable(errw, defaultWorker, plan)

	for {
		fmt.Fprintf(errw, "  [Enter/y] %s  [e id] edit  [a title] add  [w id=agent] worker  [g id=cmd] gate  [x id] drop  [s [slug]] save  [n] cancel > ", approveLabel)

		type readRes struct {
			line string
			err  error
		}
		ch := make(chan readRes, 1)
		go func() {
			line, err := br.ReadString('\n')
			ch <- readRes{line: line, err: err}
		}()

		var raw string
		select {
		case <-ctx.Done():
			fmt.Fprintln(errw)
			return plan, savedPath, ctx.Err()
		case r := <-ch:
			if r.err != nil && r.line == "" {
				return plan, savedPath, context.Canceled
			}
			raw = strings.TrimSpace(r.line)
		}

		lower := strings.ToLower(raw)
		switch {
		case raw == "" || lower == "y" || lower == "yes" || lower == "go" || lower == "run" || lower == "unleash":
			return plan, savedPath, nil
		case lower == "n" || lower == "no" || lower == "q" || lower == "quit" || lower == "cancel":
			return plan, savedPath, context.Canceled
		case lower == "?" || lower == "help":
			fmt.Fprintln(errw, "  commands:")
			fmt.Fprintf(errw, "    Enter / y          approve plan and %s\n", approveLabel)
			fmt.Fprintln(errw, "    e s1               edit subtask s1 title/prompt in $VISUAL/$EDITOR")
			fmt.Fprintln(errw, "    e s1=<prompt>      replace subtask s1 prompt inline")
			fmt.Fprintln(errw, "    a <title>          append a new subtask inline (or: a <title> :: <prompt>)")
			fmt.Fprintln(errw, "    w s1=codex         assign subtask s1 (or *=codex for all) to provider")
			fmt.Fprintln(errw, "    g s2=go test ./... attach/replace verification gate (g s2=none clears)")
			fmt.Fprintln(errw, "    x s3               remove subtask s3 and clean up dependency edges")
			fmt.Fprintln(errw, "    s [slug]           export current DAG plan to .uta/plans/<slug>.md (alias: save)")
			fmt.Fprintln(errw, "    n                  cancel run")
		case lower == "s" || lower == "save" || strings.HasPrefix(lower, "s ") || strings.HasPrefix(lower, "save "):
			var slugArg string
			if strings.HasPrefix(lower, "save ") {
				slugArg = strings.TrimSpace(raw[len("save "):])
			} else if strings.HasPrefix(lower, "s ") {
				slugArg = strings.TrimSpace(raw[len("s "):])
			}
			path, art, err := ExportPlanStudioArtifact(plan, opts, slugArg)
			if err != nil {
				fmt.Fprintf(errw, "  save error: %v\n", err)
				continue
			}
			savedPath = path
			if opts.Artifact != nil && art != nil {
				opts.Artifact.Slug = art.Slug
			}
			fmt.Fprintf(errw, "  saved plan artifact -> %s\n", path)
		case lower == "e" || strings.HasPrefix(lower, "e "):
			if lower == "e" {
				fmt.Fprintln(errw, "  usage: e <subtask-id>  or  e <subtask-id>=<new prompt>")
				continue
			}
			spec := strings.TrimSpace(raw[2:])
			if id, newPrompt, hasEq := strings.Cut(spec, "="); hasEq {
				id, newPrompt = strings.TrimSpace(id), strings.TrimSpace(newPrompt)
				if id == "" || newPrompt == "" {
					fmt.Fprintln(errw, "  usage: e <subtask-id>  or  e <subtask-id>=<new prompt>")
					continue
				}
				idx := findSubtaskIndex(plan.Subtasks, id)
				if idx < 0 {
					fmt.Fprintf(errw, "  unknown subtask %q\n", id)
					continue
				}
				plan.Subtasks[idx].Prompt = newPrompt
				if strings.TrimSpace(plan.Subtasks[idx].Title) == "" {
					plan.Subtasks[idx].Title = truncateRunes(newPrompt, 60)
				}
				renderPlanStudioTable(errw, defaultWorker, plan)
				continue
			}

			id := spec
			if id == "" {
				fmt.Fprintln(errw, "  usage: e <subtask-id>  or  e <subtask-id>=<new prompt>")
				continue
			}
			idx := findSubtaskIndex(plan.Subtasks, id)
			if idx < 0 {
				fmt.Fprintf(errw, "  unknown subtask %q\n", id)
				continue
			}
			dispID := subtaskDisplayID(plan.Subtasks[idx], idx)
			editor := resolveStudioEditor()
			if editor == "" || !isTTYReader(ttyIn) {
				fmt.Fprintf(errw, "  $EDITOR unavailable on non-TTY or unset; use inline edit: e %s=<new prompt>\n", dispID)
				continue
			}
			updated, err := editSubtaskWithEditor(ctx, editor, ttyIn, errw, plan.Subtasks[idx])
			if err != nil {
				fmt.Fprintf(errw, "  editor error: %v (fallback: e %s=<new prompt>)\n", err, dispID)
				continue
			}
			plan.Subtasks[idx] = updated
			renderPlanStudioTable(errw, defaultWorker, plan)
		case lower == "a" || strings.HasPrefix(lower, "a "):
			if lower == "a" {
				fmt.Fprintln(errw, "  usage: a <title>  (or: a <title> :: <prompt>)")
				continue
			}
			spec := strings.TrimSpace(raw[2:])
			if spec == "" {
				fmt.Fprintln(errw, "  usage: a <title>  (or: a <title> :: <prompt>)")
				continue
			}
			title, prompt := spec, spec
			if tPart, pPart, hasSep := strings.Cut(spec, "::"); hasSep {
				title = strings.TrimSpace(tPart)
				prompt = strings.TrimSpace(pPart)
				if prompt == "" {
					prompt = title
				}
			}
			if title == "" {
				fmt.Fprintln(errw, "  usage: a <title>  (or: a <title> :: <prompt>)")
				continue
			}
			newID := nextSubtaskID(plan.Subtasks)
			plan.Subtasks = append(plan.Subtasks, engine.SubtaskSpec{
				ID:     newID,
				Title:  title,
				Prompt: prompt,
			})
			renderPlanStudioTable(errw, defaultWorker, plan)
		case strings.HasPrefix(lower, "w "):
			spec := strings.TrimSpace(raw[2:])
			id, target, ok := strings.Cut(spec, "=")
			id, target = strings.TrimSpace(id), strings.TrimSpace(target)
			if !ok || id == "" || target == "" {
				fmt.Fprintln(errw, "  usage: w <subtask-id|*>=<provider>  (e.g. w s1=codex)")
				continue
			}
			if len(available) > 0 && !containsString(available, target) {
				fmt.Fprintf(errw, "  provider %q is not among detected providers (%s)\n", target, strings.Join(available, ", "))
				continue
			}
			matched := 0
			for i := range plan.Subtasks {
				dispID := subtaskDisplayID(plan.Subtasks[i], i)
				if id == "*" || strings.EqualFold(dispID, id) {
					plan.Subtasks[i].Worker = target
					matched++
				}
			}
			if matched == 0 {
				fmt.Fprintf(errw, "  unknown subtask %q\n", id)
				continue
			}
			renderPlanStudioTable(errw, defaultWorker, plan)
		case strings.HasPrefix(lower, "g "):
			spec := strings.TrimSpace(raw[2:])
			id, cmdStr, ok := strings.Cut(spec, "=")
			id, cmdStr = strings.TrimSpace(id), strings.TrimSpace(cmdStr)
			if !ok || id == "" || cmdStr == "" {
				fmt.Fprintln(errw, "  usage: g <subtask-id|*>=<shell-cmd|none>  (e.g. g s2=go test ./...)")
				continue
			}
			matched := 0
			for i := range plan.Subtasks {
				dispID := subtaskDisplayID(plan.Subtasks[i], i)
				if id == "*" || strings.EqualFold(dispID, id) {
					if strings.EqualFold(cmdStr, "none") || cmdStr == "-" {
						plan.Subtasks[i].Gate = nil
					} else {
						plan.Subtasks[i].Gate = &engine.Gate{
							Cmd:           cmdStr,
							RetryProducer: true,
							MaxRetries:    2,
						}
					}
					matched++
				}
			}
			if matched == 0 {
				fmt.Fprintf(errw, "  unknown subtask %q\n", id)
				continue
			}
			renderPlanStudioTable(errw, defaultWorker, plan)
		case strings.HasPrefix(lower, "x ") || strings.HasPrefix(lower, "d "):
			targetID := strings.TrimSpace(raw[2:])
			if targetID == "" {
				fmt.Fprintln(errw, "  usage: x <subtask-id>")
				continue
			}
			if len(plan.Subtasks) <= 1 {
				fmt.Fprintln(errw, "  cannot drop the last remaining subtask (press n to cancel)")
				continue
			}
			kept := make([]engine.SubtaskSpec, 0, len(plan.Subtasks))
			removed := ""
			for i, st := range plan.Subtasks {
				dispID := subtaskDisplayID(st, i)
				if strings.EqualFold(dispID, targetID) {
					removed = dispID
					continue
				}
				kept = append(kept, st)
			}
			if removed == "" {
				fmt.Fprintf(errw, "  unknown subtask %q\n", targetID)
				continue
			}
			for i := range kept {
				if len(kept[i].Needs) == 0 {
					continue
				}
				filtered := kept[i].Needs[:0]
				for _, dep := range kept[i].Needs {
					if !strings.EqualFold(dep, removed) {
						filtered = append(filtered, dep)
					}
				}
				kept[i].Needs = filtered
			}
			plan.Subtasks = kept
			renderPlanStudioTable(errw, defaultWorker, plan)
		default:
			fmt.Fprintf(errw, "  unrecognized action %q — press ? for help or Enter to %s\n", raw, approveLabel)
		}
	}
}

// SavePlanStudioDAG exports an edited Plan Studio DAG directly to
// `<repoDir>/.uta/plans/<slug>.md` (deriving a safe slug from goal or the first
// subtask when slug is empty).
func SavePlanStudioDAG(repoDir, slug, goal, defaultWorker string, plan engine.Plan) (string, *engine.PlanArtifact, error) {
	return ExportPlanStudioArtifact(plan, PlanStudioOptions{
		DefaultWorker: defaultWorker,
		RepoDir:       repoDir,
		Goal:          goal,
	}, slug)
}

// ExportPlanStudioArtifact converts the current Plan Studio DAG (merged with
// any existing PlanArtifact metadata in opts) into a PlanArtifact and saves it
// to `.uta/plans/<slug>.md` (or opts.SavePath when slugOverride is empty).
func ExportPlanStudioArtifact(plan engine.Plan, opts PlanStudioOptions, slugOverride string) (string, *engine.PlanArtifact, error) {
	repoDir := strings.TrimSpace(opts.RepoDir)
	if repoDir == "" {
		if opts.Artifact != nil && strings.TrimSpace(opts.Artifact.RepoDir) != "" {
			repoDir = strings.TrimSpace(opts.Artifact.RepoDir)
		} else {
			cwd, err := os.Getwd()
			if err != nil {
				return "", nil, fmt.Errorf("resolve working directory: %w", err)
			}
			repoDir = cwd
		}
	}

	var art engine.PlanArtifact
	if opts.Artifact != nil {
		art = *opts.Artifact
		if len(opts.Artifact.Questions) > 0 {
			art.Questions = append([]engine.GrillAnswer(nil), opts.Artifact.Questions...)
		}
		if len(opts.Artifact.Constraints) > 0 {
			art.Constraints = append([]string(nil), opts.Artifact.Constraints...)
		}
		if len(opts.Artifact.AcceptanceCriteria) > 0 {
			art.AcceptanceCriteria = append([]string(nil), opts.Artifact.AcceptanceCriteria...)
		}
		if len(opts.Artifact.VerifyCommands) > 0 {
			art.VerifyCommands = append([]string(nil), opts.Artifact.VerifyCommands...)
		}
	}
	if strings.TrimSpace(art.Goal) == "" {
		art.Goal = strings.TrimSpace(opts.Goal)
	}
	if strings.TrimSpace(art.Goal) == "" && len(plan.Subtasks) > 0 {
		art.Goal = strings.TrimSpace(plan.Subtasks[0].Title)
		if art.Goal == "" {
			art.Goal = strings.TrimSpace(plan.Subtasks[0].Prompt)
		}
	}
	if strings.TrimSpace(art.PlannerWorker) == "" {
		art.PlannerWorker = strings.TrimSpace(opts.DefaultWorker)
	}
	if strings.TrimSpace(art.RepoDir) == "" {
		art.RepoDir = repoDir
	}
	if art.CreatedAt.IsZero() {
		art.CreatedAt = time.Now().UTC().Truncate(time.Second)
	}

	art.Subtasks = engine.CloneSubtaskSpecs(plan.Subtasks)

	// Merge subtask gate commands into VerifyCommands without duplicates.
	seenVerify := make(map[string]bool, len(art.VerifyCommands))
	for _, vc := range art.VerifyCommands {
		seenVerify[strings.TrimSpace(vc)] = true
	}
	for _, st := range art.Subtasks {
		if st.Gate != nil {
			cmd := strings.TrimSpace(st.Gate.Cmd)
			if cmd != "" && !seenVerify[cmd] {
				art.VerifyCommands = append(art.VerifyCommands, cmd)
				seenVerify[cmd] = true
			}
		}
	}

	slugOverride = strings.TrimSpace(slugOverride)
	if slugOverride != "" {
		art.Slug = slugOverride
		path, err := engine.SavePlanArtifact(repoDir, &art)
		return path, &art, err
	}
	if strings.TrimSpace(opts.SavePath) != "" {
		path, err := engine.SavePlanArtifactToPath(opts.SavePath, &art)
		return path, &art, err
	}
	path, err := engine.SavePlanArtifact(repoDir, &art)
	return path, &art, err
}

func subtaskDisplayID(st engine.SubtaskSpec, idx int) string {
	if strings.TrimSpace(st.ID) != "" {
		return st.ID
	}
	return fmt.Sprintf("s%d", idx+1)
}

func findSubtaskIndex(subtasks []engine.SubtaskSpec, id string) int {
	for i, st := range subtasks {
		if strings.EqualFold(subtaskDisplayID(st, i), id) {
			return i
		}
	}
	return -1
}

func nextSubtaskID(subtasks []engine.SubtaskSpec) string {
	used := make(map[string]bool, len(subtasks))
	maxN := len(subtasks)
	for i, st := range subtasks {
		id := strings.ToLower(strings.TrimSpace(subtaskDisplayID(st, i)))
		used[id] = true
		if strings.HasPrefix(id, "s") {
			if n, err := strconv.Atoi(id[1:]); err == nil && n > maxN {
				maxN = n
			}
		}
	}
	for n := maxN + 1; ; n++ {
		cand := fmt.Sprintf("s%d", n)
		if !used[cand] {
			return cand
		}
	}
}

func resolveStudioEditor() string {
	if v := strings.TrimSpace(os.Getenv("VISUAL")); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv("EDITOR"))
}

func isTTYReader(r io.Reader) bool {
	f, ok := r.(*os.File)
	return ok && isatty.IsTerminal(f.Fd())
}

// editSubtaskWithEditor opens st's title and prompt in editor ($VISUAL/$EDITOR)
// using a front-matter separator ("Title: ...\n---\n<prompt>") so Markdown
// headings inside the prompt survive round-tripping untouched.
func editSubtaskWithEditor(ctx context.Context, editor string, in io.Reader, errw io.Writer, st engine.SubtaskSpec) (engine.SubtaskSpec, error) {
	parts := strings.Fields(editor)
	if len(parts) == 0 {
		return st, fmt.Errorf("empty editor command")
	}

	tmp, err := os.CreateTemp("", "uta-plan-studio-*.md")
	if err != nil {
		return st, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	initialPrompt := st.Prompt
	if strings.TrimSpace(initialPrompt) == "" {
		initialPrompt = st.Title
	}
	content := fmt.Sprintf("Title: %s\n---\n%s\n", strings.TrimSpace(st.Title), initialPrompt)
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return st, err
	}
	if err := tmp.Close(); err != nil {
		return st, err
	}

	args := append(parts[1:], tmpPath)
	cmd := exec.CommandContext(ctx, parts[0], args...)
	cmd.Stdin = in
	cmd.Stdout = errw
	cmd.Stderr = errw
	if err := cmd.Run(); err != nil {
		return st, err
	}

	rawBytes, err := os.ReadFile(tmpPath)
	if err != nil {
		return st, err
	}
	return parseEditedSubtask(st, string(rawBytes)), nil
}

func parseEditedSubtask(st engine.SubtaskSpec, raw string) engine.SubtaskSpec {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	if strings.TrimSpace(normalized) == "" {
		return st
	}
	lines := strings.Split(normalized, "\n")
	sepIdx := -1
	for i, ln := range lines {
		if strings.TrimSpace(ln) == "---" {
			sepIdx = i
			break
		}
	}
	if sepIdx >= 0 {
		var newTitle string
		hasTitleHeader := false
		for _, ln := range lines[:sepIdx] {
			trimmed := strings.TrimSpace(ln)
			if strings.HasPrefix(strings.ToLower(trimmed), "title:") {
				hasTitleHeader = true
				newTitle = strings.TrimSpace(trimmed[len("title:"):])
			}
		}
		body := strings.TrimSpace(strings.Join(lines[sepIdx+1:], "\n"))
		if hasTitleHeader && newTitle != "" {
			st.Title = newTitle
		}
		if body != "" {
			st.Prompt = body
			if strings.TrimSpace(st.Title) == "" {
				st.Title = truncateRunes(strings.ReplaceAll(body, "\n", " "), 60)
			}
		} else if hasTitleHeader && newTitle != "" && strings.TrimSpace(st.Prompt) == "" {
			st.Prompt = newTitle
		}
		return st
	}

	body := strings.TrimSpace(normalized)
	st.Prompt = body
	if strings.TrimSpace(st.Title) == "" {
		first := strings.SplitN(body, "\n", 2)[0]
		st.Title = truncateRunes(strings.TrimSpace(first), 60)
	}
	return st
}

// computeSubtaskWaves calculates the 1-indexed DAG execution wave for each
// subtask from its Needs dependencies (Wave 1 = no in-plan dependencies,
// Wave k = 1 + max(wave(dep))). Cycles are guarded so rendering never loops.
func computeSubtaskWaves(subtasks []engine.SubtaskSpec) ([]int, int) {
	n := len(subtasks)
	if n == 0 {
		return nil, 0
	}
	idxByID := make(map[string]int, n)
	for i, st := range subtasks {
		id := strings.ToLower(strings.TrimSpace(subtaskDisplayID(st, i)))
		if _, exists := idxByID[id]; !exists {
			idxByID[id] = i
		}
	}

	waves := make([]int, n)
	state := make([]uint8, n) // 0 = unvisited, 1 = visiting, 2 = resolved

	var resolve func(i int) int
	resolve = func(i int) int {
		if state[i] == 2 {
			return waves[i]
		}
		if state[i] == 1 {
			return 1
		}
		state[i] = 1
		w := 1
		for _, dep := range subtasks[i].Needs {
			if depIdx, ok := idxByID[strings.ToLower(strings.TrimSpace(dep))]; ok && depIdx != i {
				if dw := resolve(depIdx) + 1; dw > w {
					w = dw
				}
			}
		}
		waves[i] = w
		state[i] = 2
		return w
	}

	maxWave := 1
	for i := range subtasks {
		if w := resolve(i); w > maxWave {
			maxWave = w
		}
	}
	return waves, maxWave
}

func renderPlanStudioTable(w io.Writer, defaultWorker string, plan engine.Plan) {
	waves, maxWave := computeSubtaskWaves(plan.Subtasks)
	fmt.Fprintf(w, "\n  ┌─ Director Plan Studio (%d subtask(s), %d wave(s)) ───────────────────\n", len(plan.Subtasks), maxWave)
	for wv := 1; wv <= maxWave; wv++ {
		var group []int
		for i, sw := range waves {
			if sw == wv {
				group = append(group, i)
			}
		}
		if len(group) == 0 {
			continue
		}
		if len(group) > 1 {
			fmt.Fprintf(w, "  │ Wave %d (%d parallel)\n", wv, len(group))
		} else {
			fmt.Fprintf(w, "  │ Wave %d\n", wv)
		}
		for _, i := range group {
			st := plan.Subtasks[i]
			id := subtaskDisplayID(st, i)
			worker := st.Worker
			if worker == "" {
				worker = defaultWorker
			}
			title := strings.TrimSpace(st.Title)
			oneLinePrompt := strings.ReplaceAll(strings.TrimSpace(st.Prompt), "\n", " ")
			if title == "" {
				title = truncateRunes(oneLinePrompt, 60)
			}
			line := fmt.Sprintf("  │   [%s] @%-8s %s", id, worker, title)
			if len(st.Needs) > 0 {
				line += fmt.Sprintf("  (needs: %s)", strings.Join(st.Needs, ", "))
			}
			fmt.Fprintln(w, line)
			if oneLinePrompt != "" && oneLinePrompt != title {
				fmt.Fprintf(w, "  │        prompt: %s\n", truncateRunes(oneLinePrompt, 72))
			}
			if len(st.FilesTouched) > 0 {
				fmt.Fprintf(w, "  │        files:  %s\n", strings.Join(st.FilesTouched, ", "))
			}
			if st.Gate != nil && strings.TrimSpace(st.Gate.Cmd) != "" {
				fmt.Fprintf(w, "  │        gate:   %s\n", strings.TrimSpace(st.Gate.Cmd))
			}
		}
	}
	fmt.Fprintln(w, "  └─────────────────────────────────────────────────────────────────────")
}
