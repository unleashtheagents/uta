package templates

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/steer"
)

func TestAll_ContainsSixCanonicalRecipes(t *testing.T) {
	want := []string{
		"pr-review",
		"bug-hunt",
		"test-gen",
		"security-audit",
		"refactor-safe",
		"council-adr",
	}
	got := Names()
	if len(got) != len(want) {
		t.Fatalf("Names() len = %d (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for i, name := range want {
		if got[i] != name {
			t.Errorf("Names()[%d] = %q, want %q", i, got[i], name)
		}
		r, ok := Lookup(name)
		if !ok {
			t.Fatalf("Lookup(%q) = false", name)
		}
		if r.Title == "" || r.Description == "" || r.OneLineCommand == "" {
			t.Errorf("recipe %q missing metadata: %+v", name, r)
		}
		if inv := r.OneLineInvocation("", FormatYAML); !strings.Contains(inv, "uta ") || !strings.Contains(inv, "run -f") {
			t.Errorf("recipe %q YAML invocation = %q, want uta run -f ...", name, inv)
		}
		if inv := r.OneLineInvocation("", FormatSteer); !strings.Contains(inv, "mission run") {
			t.Errorf("recipe %q Steer invocation = %q, want uta mission run ...", name, inv)
		}
	}
	if _, ok := Lookup("nonexistent-recipe"); ok {
		t.Errorf("Lookup(nonexistent-recipe) = true, want false")
	}
}

func TestRenderWorkflow_AllRecipesParseViaLoadWorkflow(t *testing.T) {
	workers := []string{"", "claude", "agy", "nebius", "codex", "custom-acp-agent"}
	verifyCmds := []string{"", "go test ./...", `npm test && npm run lint`}

	dir := t.TempDir()
	for _, r := range All() {
		for _, w := range workers {
			for _, v := range verifyCmds {
				label := r.Name + "/worker=" + w + "/verify=" + v
				t.Run(label, func(t *testing.T) {
					rendered, err := r.Render(FormatYAML, RenderOptions{
						Worker:    w,
						VerifyCmd: v,
					})
					if err != nil {
						t.Fatalf("Render(FormatYAML): %v", err)
					}
					path := filepath.Join(dir, r.Name+".yaml")
					if err := os.WriteFile(path, []byte(rendered), 0o644); err != nil {
						t.Fatalf("WriteFile: %v", err)
					}
					wf, err := config.LoadWorkflow(path)
					if err != nil {
						t.Fatalf("config.LoadWorkflow failed for %s:\n%v\n--- YAML ---\n%s", r.Name, err, rendered)
					}
					wantWorker := w
					if wantWorker == "" {
						wantWorker = "claude"
					}
					if wf.Defaults.Worker != wantWorker {
						t.Errorf("Defaults.Worker = %q, want %q", wf.Defaults.Worker, wantWorker)
					}
					if wf.InferStrategy() != "dag" {
						t.Errorf("InferStrategy() = %q, want dag", wf.InferStrategy())
					}
					if len(wf.Subtasks) < 3 {
						t.Errorf("len(Subtasks) = %d, want >= 3", len(wf.Subtasks))
					}
					hasGate := false
					for _, st := range wf.Subtasks {
						if st.Gate != nil && st.Gate.Cmd != "" {
							hasGate = true
							if v != "" && st.Gate.Cmd != v {
								t.Errorf("subtask %s Gate.Cmd = %q, want %q", st.ID, st.Gate.Cmd, v)
							}
						}
					}
					if !hasGate {
						t.Errorf("recipe %q has no verification gate on any subtask", r.Name)
					}
				})
			}
		}
	}
}

func TestRenderSteer_AllRecipesPassSteerParseAndCheckCleanly(t *testing.T) {
	workers := []string{"", "claude", "agy", "nebius", "custom-hyphen-worker"}

	for _, r := range All() {
		for _, w := range workers {
			t.Run(r.Name+"/worker="+w, func(t *testing.T) {
				src, err := r.Render(FormatSteer, RenderOptions{
					Worker:    w,
					VerifyCmd: "go test ./...",
				})
				if err != nil {
					t.Fatalf("Render(FormatSteer): %v", err)
				}
				prog, pd := steer.Parse(r.SteerFile, src)
				if pd != nil {
					t.Fatalf("steer.Parse(%s) failed:\n%s\n--- SOURCE ---\n%s", r.Name, pd.Render(), src)
				}
				diags := steer.Check(prog, src)
				if steer.HasErrors(diags) {
					var msgs []string
					for _, d := range diags {
						msgs = append(msgs, d.Render())
					}
					t.Fatalf("steer.Check(%s) errors:\n%s", r.Name, strings.Join(msgs, "\n"))
				}
				for _, d := range diags {
					if d.Warning {
						t.Errorf("steer.Check(%s) unexpected warning: %s", r.Name, d.Render())
					}
				}
				if w == "agy" {
					for _, fn := range prog.Agents {
						if len(fn.Workers) != 1 || fn.Workers[0] != "agy" {
							t.Errorf("agent fn %s workers = %v, want [agy]", fn.Name, fn.Workers)
						}
					}
				}
			})
		}
	}
}

func TestParseFormat(t *testing.T) {
	if f, err := ParseFormat(""); err != nil || f != FormatYAML {
		t.Errorf("ParseFormat(\"\") = (%q, %v), want (yaml, nil)", f, err)
	}
	if f, err := ParseFormat("steer"); err != nil || f != FormatSteer {
		t.Errorf("ParseFormat(\"steer\") = (%q, %v), want (steer, nil)", f, err)
	}
	if _, err := ParseFormat("xml"); err == nil {
		t.Errorf("ParseFormat(\"xml\") expected error, got nil")
	}
}
