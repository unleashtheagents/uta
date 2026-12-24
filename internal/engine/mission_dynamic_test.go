package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/steer"
)

func TestRunMission_DynamicParForOverJSONRecordsAndDedupe(t *testing.T) {
	src := `
type Finding { title: Text, severity: Text }
type Verdict { title: Text, confirmed: Bool }

agent fn discover(scope: Text) -> [Finding]
  prompt """
  Discover findings in ${scope}
  """

agent fn verify(finding: Text) -> Verdict
  prompt """
  Verify ${finding}
  """

mission audit_pipeline {
  budget 50k tokens, 5min
  let raw = discover("internal/auth")
  let unique = dedupe(raw)
  let checked = par for f in unique { verify(f) }
  emit checked
}
`
	prog, perr := steer.Parse("dynamic.steer", src)
	if perr != nil {
		t.Fatalf("Parse: %v", perr)
	}
	for _, d := range steer.Check(prog, src) {
		if !d.Warning {
			t.Fatalf("Check error: %s", d)
		}
	}

	deps := newTestDeps(t)
	fp := &fakeProvider{
		name: "claude",
		run: func(_ context.Context, prompt string, _ provider.RunOptions, _ chan<- provider.Event) (provider.RunResult, error) {
			if strings.Contains(prompt, "Discover findings") {
				// Includes an exact duplicate finding to prove dedupe() collapses it before par for.
				return provider.RunResult{
					FinalText: `[
						{"title":"missing rate limit","severity":"high"},
						{"title":"missing rate limit","severity":"high"},
						{"title":"weak session cookie","severity":"medium"}
					]`,
					TokensIn: 100, TokensOut: 50,
				}, nil
			}
			var f struct {
				Title string `json:"title"`
			}
			idx := strings.Index(prompt, "{")
			if idx >= 0 {
				_ = json.NewDecoder(strings.NewReader(prompt[idx:])).Decode(&f)
			}
			b, _ := json.Marshal(map[string]any{
				"title":     f.Title,
				"confirmed": true,
			})
			return provider.RunResult{FinalText: string(b), TokensIn: 50, TokensOut: 25}, nil
		},
	}
	if err := deps.Registry.Register(fp, false); err != nil {
		t.Fatal(err)
	}

	res, err := New(deps).RunMission(context.Background(), MissionRequest{
		Program:       prog,
		SourceFile:    "dynamic.steer",
		DefaultWorker: "claude",
		Available:     []string{"claude"},
	})
	if err != nil {
		t.Fatalf("RunMission: %v", err)
	}
	var verdicts []struct {
		Title     string `json:"title"`
		Confirmed bool   `json:"confirmed"`
	}
	if err := json.Unmarshal([]byte(res.FinalAnswer), &verdicts); err != nil {
		t.Fatalf("FinalAnswer is not a valid JSON array (%v):\n%s", err, res.FinalAnswer)
	}
	if len(verdicts) != 2 || !verdicts[0].Confirmed || verdicts[1].Title != "weak session cookie" {
		t.Fatalf("unexpected verdicts: %+v", verdicts)
	}
}
