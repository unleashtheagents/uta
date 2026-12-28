package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/lsp"
	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/steer"
	"github.com/unleashtheagents/uta/internal/store"
)

// The steer program below fails Check with `unknown function "gret"` on
// line 5 (1-based) — line 4 in the protocol's zero-based positions.
const brokenSteerSrc = `agent fn greet(name: Text) -> Text
  prompt """hello ${name}"""
mission m {
  budget 10k tokens
  emit gret("world")
}`

func TestSteerDiagnostics_BrokenProgram(t *testing.T) {
	diags := steerDiagnostics("file:///broken.steer", brokenSteerSrc)
	if len(diags) == 0 {
		t.Fatal("no diagnostics for a broken program")
	}
	d := diags[0]
	if !strings.Contains(d.Message, `unknown function "gret"`) {
		t.Errorf("message = %q", d.Message)
	}
	if d.Range.Start.Line != 4 {
		t.Errorf("line = %d, want 4 (zero-based)", d.Range.Start.Line)
	}
	if d.Severity != lsp.SeverityError || d.Source != "steer" {
		t.Errorf("diagnostic = %+v", d)
	}
}

// misformattedSteerSrc parses and checks clean but is not canonical:
// the budget is spelled 10000 (fmt writes 10k) and the declarations are
// not separated by a blank line.
const misformattedSteerSrc = `agent fn greet(name: Text) -> Text
  prompt """hello ${name}"""
mission m {
  budget 10000 tokens
  emit greet("world")
}`

// canonicalSteer is what `uta mission fmt` would produce for src; tests
// compare against it rather than a hand-written literal so they assert
// "matches fmt" instead of re-encoding the formatter's choices.
func canonicalSteer(t *testing.T, src string) string {
	t.Helper()
	prog, pd := steer.Parse("t.steer", src)
	if pd != nil {
		t.Fatalf("fixture no longer parses: %s", pd.Render())
	}
	return steer.Format(prog)
}

func TestSteerFormat(t *testing.T) {
	out, ok := steerFormat("file:///m.steer", misformattedSteerSrc)
	if !ok {
		t.Fatal("format refused a clean program")
	}
	if want := canonicalSteer(t, misformattedSteerSrc); out != want {
		t.Errorf("formatted:\n%s\nwant:\n%s", out, want)
	}
	if out == misformattedSteerSrc {
		t.Error("fixture is already canonical; the test proves nothing")
	}

	if _, ok := steerFormat("file:///b.steer", "not a steer program"); ok {
		t.Error("format accepted a program with parse errors")
	}
	if _, ok := steerFormat("file:///c.steer", "// note\n"+misformattedSteerSrc); ok {
		t.Error("format accepted a program with // comments, which it would drop")
	}

	out, ok = steerFormat("file:///s.steer", "#!/usr/bin/env uta\n"+misformattedSteerSrc)
	if !ok || !strings.HasPrefix(out, "#!/usr/bin/env uta\n") {
		t.Errorf("shebang not preserved: ok=%v out=%q", ok, out)
	}
}

func TestSteerDiagnostics_CleanProgramAndParseError(t *testing.T) {
	clean := strings.Replace(brokenSteerSrc, "gret", "greet", 1)
	if diags := steerDiagnostics("file:///ok.steer", clean); len(diags) != 0 {
		t.Errorf("clean program produced diagnostics: %+v", diags)
	}
	if diags := steerDiagnostics("file:///garbage.steer", "not a steer program"); len(diags) != 1 {
		t.Errorf("parse error should yield exactly one diagnostic, got %+v", diags)
	}
}

// lspFrame / readLSPFrame mirror the base-protocol framing the lsp package
// speaks; kept local so the test exercises the wire, not the internals.
func lspFrame(body string) string {
	return fmt.Sprintf("Content-Length: %d\r\n\r\n%s", len(body), body)
}

func readLSPFrame(br *bufio.Reader) ([]byte, error) {
	length := -1
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		if v, ok := strings.CutPrefix(line, "Content-Length:"); ok {
			if length, err = strconv.Atoi(strings.TrimSpace(v)); err != nil {
				return nil, err
			}
		}
	}
	if length < 0 {
		return nil, fmt.Errorf("frame missing Content-Length")
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(br, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// TestMissionLsp_DidOpenBrokenProgram drives the actual `uta mission lsp`
// command over an in-memory pipe: initialize, didOpen a broken program,
// and assert the published diagnostic's position and message.
func TestMissionLsp_DidOpenBrokenProgram(t *testing.T) {
	cmd := newMissionLspCmd()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	cmd.SetIn(inR)
	cmd.SetOut(outW)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{})

	done := make(chan error, 1)
	go func() {
		err := cmd.Execute()
		outW.Close()
		done <- err
	}()
	br := bufio.NewReader(outR)

	send := func(v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if _, err := io.WriteString(inW, lspFrame(string(b))); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	recv := func(v any) {
		t.Helper()
		payload, err := readLSPFrame(br)
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		if err := json.Unmarshal(payload, v); err != nil {
			t.Fatalf("unmarshal %s: %v", payload, err)
		}
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}})
	var initResp struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
	}
	recv(&initResp)
	if initResp.ID != 1 || len(initResp.Result) == 0 {
		t.Fatalf("initialize response = %+v", initResp)
	}

	send(map[string]any{"jsonrpc": "2.0", "method": "initialized"})
	send(map[string]any{
		"jsonrpc": "2.0", "method": "textDocument/didOpen",
		"params": map[string]any{
			"textDocument": map[string]any{
				"uri": "file:///broken.steer", "languageId": "steer", "version": 1, "text": brokenSteerSrc,
			},
		},
	})
	var pub struct {
		Method string `json:"method"`
		Params struct {
			URI         string           `json:"uri"`
			Diagnostics []lsp.Diagnostic `json:"diagnostics"`
		} `json:"params"`
	}
	recv(&pub)
	if pub.Method != "textDocument/publishDiagnostics" || pub.Params.URI != "file:///broken.steer" {
		t.Fatalf("publish = %+v", pub)
	}
	if len(pub.Params.Diagnostics) == 0 {
		t.Fatal("no diagnostics published for a broken program")
	}
	d := pub.Params.Diagnostics[0]
	if d.Range.Start.Line != 4 || !strings.Contains(d.Message, `unknown function "gret"`) {
		t.Errorf("diagnostic = %+v", d)
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "shutdown"})
	var shutResp struct {
		ID int `json:"id"`
	}
	recv(&shutResp)
	if shutResp.ID != 2 {
		t.Fatalf("shutdown response id = %d", shutResp.ID)
	}
	send(map[string]any{"jsonrpc": "2.0", "method": "exit"})
	if err := <-done; err != nil {
		t.Fatalf("mission lsp: %v", err)
	}
	inW.Close()
}

// TestMissionLsp_Formatting drives `uta mission lsp` over the wire: a
// misformatted mission comes back as one whole-document edit in fmt's
// canonical shape, a syntactically broken one answers null.
func TestMissionLsp_Formatting(t *testing.T) {
	cmd := newMissionLspCmd()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	cmd.SetIn(inR)
	cmd.SetOut(outW)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{})

	done := make(chan error, 1)
	go func() {
		err := cmd.Execute()
		outW.Close()
		done <- err
	}()
	br := bufio.NewReader(outR)

	send := func(v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if _, err := io.WriteString(inW, lspFrame(string(b))); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	recv := func(v any) {
		t.Helper()
		payload, err := readLSPFrame(br)
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		if err := json.Unmarshal(payload, v); err != nil {
			t.Fatalf("unmarshal %s: %v", payload, err)
		}
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}})
	var initResp struct {
		Result struct {
			Capabilities struct {
				DocumentFormattingProvider bool `json:"documentFormattingProvider"`
			} `json:"capabilities"`
		} `json:"result"`
	}
	recv(&initResp)
	if !initResp.Result.Capabilities.DocumentFormattingProvider {
		t.Fatal("initialize response does not advertise documentFormattingProvider")
	}

	send(map[string]any{
		"jsonrpc": "2.0", "method": "textDocument/didOpen",
		"params": map[string]any{
			"textDocument": map[string]any{
				"uri": "file:///m.steer", "languageId": "steer", "version": 1, "text": misformattedSteerSrc,
			},
		},
	})
	var pub struct {
		Method string `json:"method"`
	}
	recv(&pub) // the didOpen publishDiagnostics, discarded
	if pub.Method != "textDocument/publishDiagnostics" {
		t.Fatalf("after didOpen got %q, want publishDiagnostics", pub.Method)
	}

	send(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "textDocument/formatting",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": "file:///m.steer"},
			"options":      map[string]any{"tabSize": 2, "insertSpaces": true},
		},
	})
	var fmtResp struct {
		ID     int            `json:"id"`
		Result []lsp.TextEdit `json:"result"`
	}
	recv(&fmtResp)
	if fmtResp.ID != 2 || len(fmtResp.Result) != 1 {
		t.Fatalf("formatting response = %+v, want one edit", fmtResp)
	}
	edit := fmtResp.Result[0]
	if want := canonicalSteer(t, misformattedSteerSrc); edit.NewText != want {
		t.Errorf("newText:\n%s\nwant:\n%s", edit.NewText, want)
	}
	// The edit must span the whole 6-line document (zero-based end 5:1,
	// after the closing brace).
	if edit.Range.Start != (lsp.Position{}) || edit.Range.End != (lsp.Position{Line: 5, Character: 1}) {
		t.Errorf("edit range = %+v", edit.Range)
	}

	// Break the document; formatting must now answer null.
	send(map[string]any{
		"jsonrpc": "2.0", "method": "textDocument/didChange",
		"params": map[string]any{
			"textDocument":   map[string]any{"uri": "file:///m.steer", "version": 2},
			"contentChanges": []map[string]any{{"text": "mission {"}},
		},
	})
	recv(&pub) // the didChange publishDiagnostics, discarded
	send(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "textDocument/formatting",
		"params": map[string]any{"textDocument": map[string]any{"uri": "file:///m.steer"}},
	})
	var nullResp struct {
		ID     int             `json:"id"`
		Result json.RawMessage `json:"result"`
	}
	recv(&nullResp)
	if nullResp.ID != 3 || string(nullResp.Result) != "null" {
		t.Fatalf("formatting a broken program = %+v, want null result", nullResp)
	}

	send(map[string]any{"jsonrpc": "2.0", "method": "exit"})
	if err := <-done; err != nil {
		t.Fatalf("mission lsp: %v", err)
	}
	inW.Close()
}

const richSteerLSPSrc = `type Finding {
  title: Text
  blocking: Bool
}

agent fn scan(lens: Text) -> [Finding]
  worker claude
  costs <= 45k tokens
  prompt """
  Scan ${lens} against ${brief}.
  """

agent fn refute(lens: Text, findings: Text) -> Text
  prompt """
  [${lens}] Refute ${findings}
  """

agent fn apply(findings: [Finding@{Security, Repro}], history: Text) -> Text
  costs <= 25k tokens
  prompt """
  Apply ${findings} with ${history}
  """

mission audit {
  policy dev
  budget 200k tokens, $2, 10min

  context brief = load("SPEC.md")
  let facts = recall "auth token" top 3 max_age 30d
  let raw = scan("security")
  let verified = judge raw
    by refute("Security"), refute("Repro")
    require 2 of 2
  with cap "Bash(git push *)" from policy release {
    let pushed = scan("release")
    emit pushed
  }
  emit apply(verified, facts)
}
`

func seedLSPTelemetryStore(t *testing.T, dbPath string) *store.Store {
	t.Helper()
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	now := time.Now()
	if err := st.CreateSession(store.Session{
		ID:        "sess-lsp-telemetry",
		Goal:      "mission audit (audit.steer)",
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: now,
	}); err != nil {
		_ = st.Close()
		t.Fatalf("CreateSession: %v", err)
	}

	samples := []struct {
		id     string
		specID string
		title  string
		inTok  int64
		outTok int64
		cents  int64
	}{
		{"sub-1", "c1-scan", `scan("a")`, 6000, 4000, 4},
		{"sub-2", "p1.b1.c1-scan", `scan("b")`, 8000, 6000, 6},
		{"sub-3", "p1.b2.c1-scan", `scan("c")`, 10000, 8000, 8},
		{"sub-4", "c2-scan", `scan("d")`, 12000, 10000, 10},
		{"sub-5", "c3-scan", `scan("e")`, 25000, 15000, 25},
	}
	for i, s := range samples {
		ts := now.Add(time.Duration(i) * time.Second)
		metaBytes, _ := json.Marshal(map[string]any{
			"tokens_in":  s.inTok,
			"tokens_out": s.outTok,
			"usd_cents":  s.cents,
		})
		sub := store.Subtask{
			ID:          s.id,
			SessionID:   "sess-lsp-telemetry",
			Ord:         i,
			SpecID:      s.specID,
			Title:       s.title,
			Worker:      "claude",
			Status:      "completed",
			StartedAt:   &ts,
			CompletedAt: &ts,
			ResultText:  "ok",
			MetaJSON:    string(metaBytes),
		}
		if err := st.CreateSubtask(sub); err != nil {
			_ = st.Close()
			t.Fatalf("CreateSubtask(%s): %v", s.id, err)
		}
		if err := st.UpdateSubtask(sub); err != nil {
			_ = st.Close()
			t.Fatalf("UpdateSubtask(%s): %v", s.id, err)
		}
	}

	// Recovered replay subtask must not skew p50/p95 telemetry.
	recMeta, _ := json.Marshal(map[string]any{
		"tokens_in":      int64(900000),
		"tokens_out":     int64(900000),
		"usd_cents":      int64(9999),
		"recovered_from": "sub-1",
	})
	recSub := store.Subtask{
		ID:          "sub-recovered",
		SessionID:   "sess-lsp-telemetry",
		Ord:         len(samples),
		SpecID:      "c1-scan",
		Title:       `scan("a") (recovered)`,
		Worker:      "claude",
		Status:      "completed",
		StartedAt:   &now,
		CompletedAt: &now,
		MetaJSON:    string(recMeta),
	}
	if err := st.CreateSubtask(recSub); err != nil {
		_ = st.Close()
		t.Fatalf("CreateSubtask(recovered): %v", err)
	}
	if err := st.UpdateSubtask(recSub); err != nil {
		_ = st.Close()
		t.Fatalf("UpdateSubtask(recovered): %v", err)
	}
	return st
}

func writeTestProfile(t *testing.T, dir, name, body string) string {
	t.Helper()
	profDir := filepath.Join(dir, ".uta", "profiles")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}
	full := filepath.Join(profDir, name+".yaml")
	if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return full
}

func posOfSubstring(t *testing.T, src, lineMatch, target string) lsp.Position {
	t.Helper()
	for i, raw := range strings.Split(src, "\n") {
		ln := strings.TrimRight(raw, "\r")
		if !strings.Contains(ln, lineMatch) {
			continue
		}
		idx := strings.Index(ln, target)
		if idx < 0 {
			t.Fatalf("target %q not found on line %d (%q)", target, i, ln)
		}
		return lsp.Position{Line: i, Character: lsp.ByteToUTF16Offset(ln, idx)}
	}
	t.Fatalf("line matching %q not found", lineMatch)
	return lsp.Position{}
}

func TestMissionLsp_HoverRefinementCapsAndTelemetry(t *testing.T) {
	projDir := t.TempDir()
	writeTestProfile(t, projDir, "dev", "name: dev\nallowed_tools:\n  - Read\n  - Grep\ndenied_tools:\n  - \"Bash(rm -rf *)\"\n")
	writeTestProfile(t, projDir, "release", "name: release\nallowed_tools:\n  - Read\n  - Grep\n  - \"Bash(git push *)\"\n")

	st := seedLSPTelemetryStore(t, filepath.Join(t.TempDir(), "telemetry.db"))
	t.Cleanup(func() { _ = st.Close() })

	state := newSteerLSPWithDB(st.DB, "", projDir)
	defer state.Close()
	uri := lsp.PathToURI(filepath.Join(projDir, "audit.steer"))

	// 1. Hover over judged binding `verified`: shows `[Finding]@{Security, Repro}` + `@2` + lenses.
	hVerified := state.hover(uri, richSteerLSPSrc, posOfSubstring(t, richSteerLSPSrc, "emit apply(verified, facts)", "verified"))
	if hVerified == nil {
		t.Fatal("expected hover over verified binding")
	}
	if !strings.Contains(hVerified.Contents.Value, "[Finding]@{Security, Repro}") &&
		!strings.Contains(hVerified.Contents.Value, "[Finding]@{Repro, Security}") {
		t.Errorf("verified hover missing [Finding]@{Security, Repro} (in either order):\n%s", hVerified.Contents.Value)
	}
	if !strings.Contains(hVerified.Contents.Value, "{Security, Repro}") &&
		!strings.Contains(hVerified.Contents.Value, "{Repro, Security}") {
		t.Errorf("verified hover missing {Security, Repro} (in either order):\n%s", hVerified.Contents.Value)
	}
	for _, want := range []string{"`@2`", "policy dev"} {
		if !strings.Contains(hVerified.Contents.Value, want) {
			t.Errorf("verified hover missing %q:\n%s", want, hVerified.Contents.Value)
		}
	}

	// 2. Hover over recalled binding `facts`: shows `@0` and Paper No. 02 Q5 provenance note.
	hFacts := state.hover(uri, richSteerLSPSrc, posOfSubstring(t, richSteerLSPSrc, "emit apply(verified, facts)", "facts"))
	if hFacts == nil {
		t.Fatal("expected hover over recalled facts binding")
	}
	for _, want := range []string{"`Text`", "`@0`", "Paper No. 02 Q5"} {
		if !strings.Contains(hFacts.Contents.Value, want) {
			t.Errorf("facts hover missing %q:\n%s", want, hFacts.Contents.Value)
		}
	}

	// 3. Hover over `context brief`: shows `load("SPEC.md")` and `@0`.
	hBrief := state.hover(uri, richSteerLSPSrc, posOfSubstring(t, richSteerLSPSrc, `context brief = load("SPEC.md")`, "brief"))
	if hBrief == nil {
		t.Fatal("expected hover over context brief")
	}
	for _, want := range []string{`load("SPEC.md")`, "`Text`", "`@0`"} {
		if !strings.Contains(hBrief.Contents.Value, want) {
			t.Errorf("brief hover missing %q:\n%s", want, hBrief.Contents.Value)
		}
	}

	// 4. Hover over `scan("release")` inside `with cap`: shows costs ceiling, active caps + raise, and p50/p95 telemetry.
	hScan := state.hover(uri, richSteerLSPSrc, posOfSubstring(t, richSteerLSPSrc, `let pushed = scan("release")`, "scan"))
	if hScan == nil {
		t.Fatal("expected hover over scan call")
	}
	for _, want := range []string{
		"costs <= 45k tokens",
		"Read",
		"Grep",
		"Bash(git push *)",
		"Bash(rm -rf *)",
		"n=5",
		"p50 `18k tokens` (`$0.08`)",
		"p95 `40k tokens` (`$0.25`)",
	} {
		if !strings.Contains(hScan.Contents.Value, want) {
			t.Errorf("scan hover missing %q:\n%s", want, hScan.Contents.Value)
		}
	}

	// 5. Hover over `Finding` record type and `policy dev`.
	hType := state.hover(uri, richSteerLSPSrc, posOfSubstring(t, richSteerLSPSrc, "agent fn scan", "Finding"))
	if hType == nil || !strings.Contains(hType.Contents.Value, "JSON Schema enforced") {
		t.Errorf("type hover = %+v", hType)
	}
	hPol := state.hover(uri, richSteerLSPSrc, posOfSubstring(t, richSteerLSPSrc, "policy dev", "dev"))
	if hPol == nil || !strings.Contains(hPol.Contents.Value, "Read") || !strings.Contains(hPol.Contents.Value, "Bash(rm -rf *)") {
		t.Errorf("policy hover = %+v", hPol)
	}
}

func TestMissionLsp_DefinitionSymbolsAndPolicyYAML(t *testing.T) {
	projDir := t.TempDir()
	devPath := writeTestProfile(t, projDir, "dev", "name: dev\nallowed_tools:\n  - Read\n")
	relPath := writeTestProfile(t, projDir, "release", "name: release\nallowed_tools:\n  - Read\n  - \"Bash(git push *)\"\n")

	state := newSteerLSPWithDB(nil, "", projDir)
	defer state.Close()
	uri := lsp.PathToURI(filepath.Join(projDir, "audit.steer"))

	// Jump to `type Finding`.
	wantTypePos := posOfSubstring(t, richSteerLSPSrc, "type Finding {", "Finding")
	typeLocs := state.definition(uri, richSteerLSPSrc, posOfSubstring(t, richSteerLSPSrc, "agent fn scan", "Finding"))
	if len(typeLocs) != 1 || typeLocs[0].URI != uri || typeLocs[0].Range.Start != wantTypePos {
		t.Errorf("type definition = %+v, want line/col %+v", typeLocs, wantTypePos)
	}

	// Jump to `agent fn scan`.
	wantFnPos := posOfSubstring(t, richSteerLSPSrc, "agent fn scan(", "scan")
	fnLocs := state.definition(uri, richSteerLSPSrc, posOfSubstring(t, richSteerLSPSrc, `let raw = scan("security")`, "scan"))
	if len(fnLocs) != 1 || fnLocs[0].URI != uri || fnLocs[0].Range.Start != wantFnPos {
		t.Errorf("agent fn definition = %+v, want %+v", fnLocs, wantFnPos)
	}

	// Jump to `context brief` from inside an `agent fn` prompt `${brief}`.
	wantBriefPos := posOfSubstring(t, richSteerLSPSrc, `context brief = load("SPEC.md")`, "brief")
	ctxLocs := state.definition(uri, richSteerLSPSrc, posOfSubstring(t, richSteerLSPSrc, "Scan ${lens} against ${brief}.", "brief"))
	if len(ctxLocs) != 1 || ctxLocs[0].URI != uri || ctxLocs[0].Range.Start != wantBriefPos {
		t.Errorf("prompt context definition = %+v, want %+v", ctxLocs, wantBriefPos)
	}

	// Jump to `let verified` from `emit apply(verified, facts)`.
	wantLetPos := posOfSubstring(t, richSteerLSPSrc, "let verified = judge raw", "verified")
	letLocs := state.definition(uri, richSteerLSPSrc, posOfSubstring(t, richSteerLSPSrc, "emit apply(verified, facts)", "verified"))
	if len(letLocs) != 1 || letLocs[0].URI != uri || letLocs[0].Range.Start != wantLetPos {
		t.Errorf("let definition = %+v, want %+v", letLocs, wantLetPos)
	}

	// Jump to `.uta/profiles/dev.yaml` and `.uta/profiles/release.yaml`.
	devLocs := state.definition(uri, richSteerLSPSrc, posOfSubstring(t, richSteerLSPSrc, "policy dev", "dev"))
	if len(devLocs) != 1 {
		t.Fatalf("policy dev definition = %+v, want 1 location", devLocs)
	}
	gotDevPath, ok := lsp.URIToPath(devLocs[0].URI)
	if !ok || filepath.Clean(gotDevPath) != filepath.Clean(devPath) {
		t.Errorf("policy dev path = %q (uri %q), want %q", gotDevPath, devLocs[0].URI, devPath)
	}

	relLocs := state.definition(uri, richSteerLSPSrc, posOfSubstring(t, richSteerLSPSrc, "from policy release", "release"))
	if len(relLocs) != 1 {
		t.Fatalf("policy release definition = %+v, want 1 location", relLocs)
	}
	gotRelPath, ok := lsp.URIToPath(relLocs[0].URI)
	if !ok || filepath.Clean(gotRelPath) != filepath.Clean(relPath) {
		t.Errorf("policy release path = %q (uri %q), want %q", gotRelPath, relLocs[0].URI, relPath)
	}
}

func TestMissionLsp_CompletionKeywordsDeclsAndScopedBindings(t *testing.T) {
	const completionSrc = `type Finding {
  title: Text
}

agent fn scan(lens: Text) -> [Finding]
  prompt """${lens}"""

mission comp {
  budget 50k tokens
  context brief = load("SPEC.md")
  let facts = recall "auth" top 2
  let choice = gate choose "Pick?" of ["yes", "no"]
  if choice == "yes" {
    let branch_only = scan("sec")
    emit 
  }
  emit facts
}
`
	state := newSteerLSPWithDB(nil, "", "")
	defer state.Close()

	// 1. Inside the `if` branch on an incomplete `emit ` line: branch_only + outer bindings + fns + types + keywords.
	inBranchPos := posOfSubstring(t, completionSrc, "    emit ", "emit ")
	inBranchPos.Character += len("emit ")
	items := state.completion("file:///comp.steer", completionSrc, inBranchPos)
	labels := map[string]int{}
	for _, it := range items {
		labels[it.Label] = it.Kind
	}
	for _, want := range []string{"branch_only", "brief", "facts", "choice", "scan", "Finding", "context", "recall", "max_age"} {
		if _, ok := labels[want]; !ok {
			t.Errorf("in-branch completion missing %q (got %v)", want, labels)
		}
	}

	// 2. Outside the `if` block (`emit facts`): `branch_only` must not leak out of its branch scope.
	outPos := posOfSubstring(t, completionSrc, "  emit facts", "facts")
	outItems := state.completion("file:///comp.steer", completionSrc, outPos)
	for _, it := range outItems {
		if it.Label == "branch_only" {
			t.Errorf("branch-scoped binding %q leaked into outer completion", it.Label)
		}
	}

	// 3. Prefix filter (`rec` -> `recall`, excluding unrelated keywords).
	prefSrc := strings.Replace(completionSrc, "    emit ", "    let more = rec", 1)
	prefPos := posOfSubstring(t, prefSrc, "    let more = rec", "rec")
	prefPos.Character += len("rec")
	prefItems := state.completion("file:///comp.steer", prefSrc, prefPos)
	foundRecall := false
	for _, it := range prefItems {
		if it.Label == "recall" {
			foundRecall = true
		}
		if it.Label == "budget" {
			t.Errorf("prefix 'rec' should not match %q", it.Label)
		}
	}
	if !foundRecall {
		t.Errorf("prefix 'rec' did not complete 'recall': %+v", prefItems)
	}
}

func TestMissionLsp_WindowsFileURIWireRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("UTA_HOME", home)

	// Seed UTA_HOME/uta.db and close before starting the server so Windows file locks stay clean.
	st := seedLSPTelemetryStore(t, filepath.Join(home, "uta.db"))
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	profDir := filepath.Join(home, "profiles")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}
	devProfPath := filepath.Join(profDir, "dev.yaml")
	if err := os.WriteFile(devProfPath, []byte("name: dev\nallowed_tools:\n  - Read\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profDir, "release.yaml"), []byte("name: release\nallowed_tools:\n  - Read\n  - \"Bash(git push *)\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := newMissionLspCmd()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	cmd.SetIn(inR)
	cmd.SetOut(outW)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{})

	done := make(chan error, 1)
	go func() {
		err := cmd.Execute()
		outW.Close()
		done <- err
	}()
	br := bufio.NewReader(outR)

	send := func(v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if _, err := io.WriteString(inW, lspFrame(string(b))); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	recv := func(v any) {
		t.Helper()
		payload, err := readLSPFrame(br)
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		if err := json.Unmarshal(payload, v); err != nil {
			t.Fatalf("unmarshal %s: %v", payload, err)
		}
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}})
	var initResp struct {
		Result struct {
			Capabilities struct {
				DocumentFormattingProvider bool           `json:"documentFormattingProvider"`
				HoverProvider              bool           `json:"hoverProvider"`
				DefinitionProvider         bool           `json:"definitionProvider"`
				CompletionProvider         map[string]any `json:"completionProvider"`
			} `json:"capabilities"`
		} `json:"result"`
	}
	recv(&initResp)
	caps := initResp.Result.Capabilities
	if !caps.DocumentFormattingProvider || !caps.HoverProvider || !caps.DefinitionProvider || caps.CompletionProvider == nil {
		t.Fatalf("initialize capabilities = %+v", caps)
	}

	winURI := "file:///C:/workspace/audit.steer"
	send(map[string]any{
		"jsonrpc": "2.0", "method": "textDocument/didOpen",
		"params": map[string]any{
			"textDocument": map[string]any{
				"uri": winURI, "languageId": "steer", "version": 1, "text": richSteerLSPSrc,
			},
		},
	})
	var pub struct {
		Method string `json:"method"`
		Params struct {
			URI         string           `json:"uri"`
			Diagnostics []lsp.Diagnostic `json:"diagnostics"`
		} `json:"params"`
	}
	recv(&pub)
	if pub.Method != "textDocument/publishDiagnostics" || pub.Params.URI != winURI || len(pub.Params.Diagnostics) != 0 {
		t.Fatalf("didOpen diagnostics = %+v", pub)
	}

	// Hover over `scan("security")` via JSON-RPC.
	scanPos := posOfSubstring(t, richSteerLSPSrc, `let raw = scan("security")`, "scan")
	send(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "textDocument/hover",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": winURI},
			"position":     scanPos,
		},
	})
	var hoverResp struct {
		ID     int        `json:"id"`
		Result *lsp.Hover `json:"result"`
	}
	recv(&hoverResp)
	if hoverResp.ID != 2 || hoverResp.Result == nil || !strings.Contains(hoverResp.Result.Contents.Value, "p50 `18k tokens` (`$0.08`)") {
		t.Fatalf("wire hover = %+v", hoverResp)
	}

	// Definition over `policy dev` via JSON-RPC -> resolves to global profiles/dev.yaml.
	polPos := posOfSubstring(t, richSteerLSPSrc, "policy dev", "dev")
	send(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "textDocument/definition",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": winURI},
			"position":     polPos,
		},
	})
	var defResp struct {
		ID     int            `json:"id"`
		Result []lsp.Location `json:"result"`
	}
	recv(&defResp)
	if defResp.ID != 3 || len(defResp.Result) != 1 {
		t.Fatalf("wire definition = %+v", defResp)
	}
	gotProfPath, ok := lsp.URIToPath(defResp.Result[0].URI)
	if !ok || filepath.Clean(gotProfPath) != filepath.Clean(devProfPath) {
		t.Errorf("wire definition path = %q, want %q", gotProfPath, devProfPath)
	}

	// Completion via JSON-RPC.
	compPos := posOfSubstring(t, richSteerLSPSrc, "emit apply(verified, facts)", "verified")
	send(map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "textDocument/completion",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": winURI},
			"position":     compPos,
		},
	})
	var compResp struct {
		ID     int                  `json:"id"`
		Result []lsp.CompletionItem `json:"result"`
	}
	recv(&compResp)
	if compResp.ID != 4 || len(compResp.Result) == 0 {
		t.Fatalf("wire completion = %+v", compResp)
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 5, "method": "shutdown"})
	var shutResp struct {
		ID int `json:"id"`
	}
	recv(&shutResp)
	send(map[string]any{"jsonrpc": "2.0", "method": "exit"})
	if err := <-done; err != nil {
		t.Fatalf("mission lsp: %v", err)
	}
	inW.Close()
}

func TestMissionLsp_HoverHistoricalTelemetry(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("UTA_HOME", tmp)

	st, err := store.Open(paths.DB(tmp))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	sessID := "11111111-2222-3333-4444-555555555555"
	if err := st.CreateSession(store.Session{
		ID:        sessID,
		Goal:      "mission m",
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("create session: %v", err)
	}

	base := time.Now().Add(-time.Minute)
	rows := []struct {
		id     string
		specID string
		title  string
		status string
		tokIn  int64
		tokOut int64
		usd    float64
		durMs  int64
	}{
		{"sub-1", "c1-greet", `greet("a")`, "completed", 800, 200, 0.0010, 1500},
		{"sub-2", "c1-greet", `greet("b")`, "completed", 900, 200, 0.0015, 1800},
		{"sub-3", "c1-greet", `greet("c")`, "completed", 1000, 240, 0.0018, 2100},
		{"sub-4", "c1-greet", `greet("d")`, "completed", 1500, 500, 0.0020, 2500},
		{"sub-5", "c1-greet", `greet("e")`, "failed", 2500, 600, 0.0027, 3200},
	}
	for i, r := range rows {
		start := base.Add(time.Duration(i) * time.Second)
		end := start.Add(time.Duration(r.durMs) * time.Millisecond)
		metaBytes, _ := json.Marshal(map[string]any{
			"tokens_in":  r.tokIn,
			"tokens_out": r.tokOut,
			"exact_usd":  r.usd,
		})
		if err := st.CreateSubtask(store.Subtask{
			ID:        r.id,
			SessionID: sessID,
			Ord:       i,
			SpecID:    r.specID,
			Title:     r.title,
			PromptRef: "p",
			Worker:    "claude",
			Status:    "running",
		}); err != nil {
			t.Fatalf("create subtask %s: %v", r.id, err)
		}
		if err := st.UpdateSubtask(store.Subtask{
			ID:          r.id,
			Status:      r.status,
			StartedAt:   &start,
			CompletedAt: &end,
			ResultText:  "ok",
			MetaJSON:    string(metaBytes),
		}); err != nil {
			t.Fatalf("update subtask %s: %v", r.id, err)
		}
	}
	_ = st.Close()

	cmd := newMissionLspCmd()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	cmd.SetIn(inR)
	cmd.SetOut(outW)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{})

	done := make(chan error, 1)
	go func() {
		err := cmd.Execute()
		outW.Close()
		done <- err
	}()
	br := bufio.NewReader(outR)

	send := func(v any) {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if _, err := io.WriteString(inW, lspFrame(string(b))); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	recv := func(v any) {
		t.Helper()
		payload, err := readLSPFrame(br)
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		if err := json.Unmarshal(payload, v); err != nil {
			t.Fatalf("unmarshal %s: %v", payload, err)
		}
	}

	send(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{}})
	var initResp struct {
		Result struct {
			Capabilities struct {
				HoverProvider bool `json:"hoverProvider"`
			} `json:"capabilities"`
		} `json:"result"`
	}
	recv(&initResp)
	if !initResp.Result.Capabilities.HoverProvider {
		t.Fatal("initialize response does not advertise hoverProvider")
	}

	cleanSrc := strings.Replace(brokenSteerSrc, "gret", "greet", 1)
	send(map[string]any{
		"jsonrpc": "2.0", "method": "textDocument/didOpen",
		"params": map[string]any{
			"textDocument": map[string]any{
				"uri": "file:///m.steer", "languageId": "steer", "version": 1, "text": cleanSrc,
			},
		},
	})
	var pub struct {
		Method string `json:"method"`
	}
	recv(&pub)

	// Hover on `emit greet("world")` (line 4, character 9 -> "greet").
	send(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "textDocument/hover",
		"params": map[string]any{
			"textDocument": map[string]any{"uri": "file:///m.steer"},
			"position":     map[string]any{"line": 4, "character": 9},
		},
	})
	var hoverResp struct {
		ID     int       `json:"id"`
		Result lsp.Hover `json:"result"`
	}
	recv(&hoverResp)
	wantFooter := "**Historical Telemetry** (5 calls): pass 80% · p50 1,240 tok / p95 3,100 tok · avg $0.0018 · p50 2.1s"
	if !strings.Contains(hoverResp.Result.Contents.Value, wantFooter) {
		t.Errorf("hover markdown:\n%s\nwant substring:\n%s", hoverResp.Result.Contents.Value, wantFooter)
	}

	send(map[string]any{"jsonrpc": "2.0", "method": "exit"})
	if err := <-done; err != nil {
		t.Fatalf("mission lsp: %v", err)
	}
	inW.Close()
}
