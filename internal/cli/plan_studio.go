package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/unleashtheagents/uta/internal/engine"
)

// runPlanStudio renders the AI Director's proposed DAG plan and lets an
// operator interactively approve, reassign workers, attach/clear verification
// gates, or drop subtasks before any worker tokens or worktrees are spent.
func runPlanStudio(ctx context.Context, in io.Reader, errw io.Writer, defaultWorker string, available []string, plan engine.Plan) (engine.Plan, error) {
	if len(plan.Subtasks) == 0 {
		return plan, nil
	}
	if f, ok := in.(*os.File); ok {
		resuppress := restoreEchoDuring(f)
		defer resuppress()
	}

	br := bufio.NewReader(in)
	renderPlanStudioTable(errw, defaultWorker, plan)

	for {
		fmt.Fprint(errw, "  [Enter/y] unleash  [w id=agent] worker  [g id=cmd] gate  [x id] drop  [n] cancel > ")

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
			return plan, ctx.Err()
		case r := <-ch:
			if r.err != nil && r.line == "" {
				return plan, context.Canceled
			}
			raw = strings.TrimSpace(r.line)
		}

		lower := strings.ToLower(raw)
		switch {
		case raw == "" || lower == "y" || lower == "yes" || lower == "go" || lower == "run" || lower == "unleash":
			return plan, nil
		case lower == "n" || lower == "no" || lower == "q" || lower == "quit" || lower == "cancel":
			return plan, context.Canceled
		case lower == "?" || lower == "help":
			fmt.Fprintln(errw, "  commands:")
			fmt.Fprintln(errw, "    Enter / y          approve plan and start execution")
			fmt.Fprintln(errw, "    w s1=codex         assign subtask s1 (or *=codex for all) to provider")
			fmt.Fprintln(errw, "    g s2=go test ./... attach/replace verification gate (g s2=none clears)")
			fmt.Fprintln(errw, "    x s3               remove subtask s3 and clean up dependency edges")
			fmt.Fprintln(errw, "    n                  cancel run")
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
				if id == "*" || strings.EqualFold(plan.Subtasks[i].ID, id) {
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
				if id == "*" || strings.EqualFold(plan.Subtasks[i].ID, id) {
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
			for _, st := range plan.Subtasks {
				if strings.EqualFold(st.ID, targetID) {
					removed = st.ID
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
			fmt.Fprintf(errw, "  unrecognized action %q — press ? for help or Enter to unleash\n", raw)
		}
	}
}

func renderPlanStudioTable(w io.Writer, defaultWorker string, plan engine.Plan) {
	fmt.Fprintf(w, "\n  ┌─ Director Plan Studio (%d subtask(s)) ─────────────────────────────\n", len(plan.Subtasks))
	for i, st := range plan.Subtasks {
		id := st.ID
		if id == "" {
			id = fmt.Sprintf("s%d", i+1)
		}
		worker := st.Worker
		if worker == "" {
			worker = defaultWorker
		}
		title := strings.TrimSpace(st.Title)
		if title == "" {
			title = truncateRunes(strings.ReplaceAll(strings.TrimSpace(st.Prompt), "\n", " "), 60)
		}
		line := fmt.Sprintf("  │ [%s] @%-8s %s", id, worker, title)
		if len(st.Needs) > 0 {
			line += fmt.Sprintf("  (needs: %s)", strings.Join(st.Needs, ", "))
		}
		fmt.Fprintln(w, line)
		if len(st.FilesTouched) > 0 {
			fmt.Fprintf(w, "  │      files: %s\n", strings.Join(st.FilesTouched, ", "))
		}
		if st.Gate != nil && strings.TrimSpace(st.Gate.Cmd) != "" {
			fmt.Fprintf(w, "  │      gate:  %s\n", strings.TrimSpace(st.Gate.Cmd))
		}
	}
	fmt.Fprintln(w, "  └─────────────────────────────────────────────────────────────────────")
}
