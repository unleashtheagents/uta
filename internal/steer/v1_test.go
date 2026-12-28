package steer

import (
	"strings"
	"testing"
	"time"
)

func TestContext_ParseCheckAndFormat(t *testing.T) {
	src := `agent fn review(spec: Text) -> Text
  costs <= 20000 tokens
  prompt """
  Review against spec:
  ${spec}
  """

mission spec_check {
  budget 100k tokens, $1, 5min
  context brief = load("docs/SPEC.md")
  let out = review(brief)
  emit out
}
`
	prog := parseOK(t, src)
	if diags := Check(prog, src); HasErrors(diags) {
		t.Fatalf("check failed: %s", renderAll(diags))
	}
	for _, d := range Check(prog, src) {
		t.Errorf("unexpected warning: %s", d.Error())
	}
	cs, ok := prog.Mission.Stmts[0].(*ContextStmt)
	if !ok || cs.Name != "brief" || cs.Path != "docs/SPEC.md" {
		t.Fatalf("stmt[0] = %#v, want ContextStmt(brief, docs/SPEC.md)", prog.Mission.Stmts[0])
	}
	if decls := prog.Mission.ContextDecls(); len(decls) != 1 || decls[0].Name != "brief" {
		t.Fatalf("ContextDecls = %+v", decls)
	}

	formatted := Format(prog)
	if !strings.Contains(formatted, `  context brief = load("docs/SPEC.md")`+"\n") {
		t.Errorf("formatted missing canonical context stmt:\n%s", formatted)
	}
	if twice := Format(parseOK(t, formatted)); formatted != twice {
		t.Errorf("Format not idempotent:\n%s\nvs\n%s", formatted, twice)
	}
}

func TestContext_DirectPromptSlotInterpolation(t *testing.T) {
	src := `agent fn summarize(topic: Text) -> Text
  prompt """
  Summarize ${topic} using:
  ${brief}
  """

mission m {
  budget 20k tokens
  context brief = load("SPEC.md")
  emit summarize("architecture")
}
`
	prog := parseOK(t, src)
	diags := Check(prog, src)
	if HasErrors(diags) {
		t.Fatalf("check failed: %s", renderAll(diags))
	}
	for _, d := range diags {
		t.Errorf("unexpected warning (context used via prompt slot must mark brief used): %s", d.Error())
	}

	// Calling summarize() BEFORE `context brief = load(...)` must fail static check.
	early := `agent fn summarize(topic: Text) -> Text
  prompt """${topic}: ${brief}"""

mission m {
  budget 20k tokens
  let early = summarize("arch")
  context brief = load("SPEC.md")
  emit early
}
`
	earlyProg := parseOK(t, early)
	if joined := renderAll(Check(earlyProg, early)); !strings.Contains(joined, "before `context brief = load(...)` is in scope") {
		t.Errorf("expected out-of-order context slot error, got:\n%s", joined)
	}
}

func TestContext_StaticChecksRejectDuplicateAndInvalidPaths(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "empty path",
			body: `  context brief = load("")` + "\n" + `  emit brief`,
			want: "load path must not be empty",
		},
		{
			name: "whitespace path",
			body: `  context brief = load("   ")` + "\n" + `  emit brief`,
			want: "load path must not be empty",
		},
		{
			name: "unix absolute",
			body: `  context brief = load("/etc/hosts")` + "\n" + `  emit brief`,
			want: "must be relative",
		},
		{
			name: "windows drive",
			body: `  context brief = load("C:/Users/admin/notes.md")` + "\n" + `  emit brief`,
			want: "must be relative",
		},
		{
			name: "dotdot escape",
			body: `  context brief = load("../outside.md")` + "\n" + `  emit brief`,
			want: "escapes the mission working directory",
		},
		{
			name: "nested dotdot escape",
			body: `  context brief = load("sub/../../outside.md")` + "\n" + `  emit brief`,
			want: "escapes the mission working directory",
		},
		{
			name: "current directory",
			body: `  context brief = load(".")` + "\n" + `  emit brief`,
			want: "must name a file",
		},
		{
			name: "duplicate context",
			body: `  context brief = load("A.md")` + "\n" + `  context brief = load("B.md")` + "\n" + `  emit brief`,
			want: `binding "brief" already declared`,
		},
		{
			name: "duplicate with let",
			body: `  let brief = "inline"` + "\n" + `  context brief = load("A.md")` + "\n" + `  emit brief`,
			want: `binding "brief" already declared`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := "mission m {\n  budget 10k tokens\n" + tc.body + "\n}\n"
			prog := parseOK(t, src)
			diags := Check(prog, src)
			if !HasErrors(diags) {
				t.Fatalf("expected check error containing %q, got none", tc.want)
			}
			if joined := renderAll(diags); !strings.Contains(joined, tc.want) {
				t.Errorf("diags = %s, want substring %q", joined, tc.want)
			}
		})
	}
}

func TestContext_TopLevelRejectedWithGuidance(t *testing.T) {
	src := `context brief = load("SPEC.md")
mission m {
  budget 10k tokens
  emit brief
}`
	_, d := Parse("t.steer", src)
	if d == nil || !strings.Contains(d.Msg, "inside the mission block") {
		t.Fatalf("diag = %v, want inside-mission guidance", d)
	}
}

func TestRecall_ParseCheckAndFormatRoundTrip(t *testing.T) {
	src := `agent fn synthesize(notes: Text) -> Text
  prompt """Synthesize:\n${notes}"""

mission mem_demo {
  budget 40k tokens
  let a = recall "rate limiter"
  let b = recall "auth middleware" max_age 30d top 5
  let c = recall a top 2 max_age 12h
  emit synthesize(b)
  if c != "" {
    emit c
  }
}
`
	prog := parseOK(t, src)
	diags := Check(prog, src)
	if HasErrors(diags) {
		t.Fatalf("check failed: %s", renderAll(diags))
	}

	bLet := prog.Mission.Stmts[1].(*LetStmt)
	rec, ok := bLet.Expr.(*RecallExpr)
	if !ok {
		t.Fatalf("stmt[1].Expr = %#v, want RecallExpr", bLet.Expr)
	}
	if rec.Top != 5 || rec.MaxAge != 30*24*time.Hour {
		t.Errorf("recall = top %d max_age %v, want 5 / 720h", rec.Top, rec.MaxAge)
	}

	formatted := Format(prog)
	for _, want := range []string{
		`  let a = recall "rate limiter"` + "\n",
		`  let b = recall "auth middleware" top 5 max_age 30d` + "\n",
		`  let c = recall a top 2 max_age 12h` + "\n",
	} {
		if !strings.Contains(formatted, want) {
			t.Errorf("formatted missing %q:\n%s", want, formatted)
		}
	}
	if twice := Format(parseOK(t, formatted)); formatted != twice {
		t.Errorf("Format not idempotent:\n%s\nvs\n%s", formatted, twice)
	}
}

func TestRecall_ParseAndCheckErrors(t *testing.T) {
	parseCases := []struct {
		expr string
		want string
	}{
		{`recall "q" top 0`, "at least 1"},
		{`recall "q" top 2 top 3`, "duplicate 'top'"},
		{`recall "q" max_age 7d max_age 1d`, "duplicate 'max_age'"},
		{`recall "q" max_age 5years`, "unknown max_age unit"},
		{`recall 42`, "expected a query string or binding"},
	}
	for _, tc := range parseCases {
		src := "mission m {\n  budget 10k tokens\n  let x = " + tc.expr + "\n  emit x\n}\n"
		if _, d := Parse("t.steer", src); d == nil || !strings.Contains(d.Msg, tc.want) {
			t.Errorf("%q: diag = %v, want %q", tc.expr, d, tc.want)
		}
	}

	emptyQuery := "mission m {\n  budget 10k tokens\n  let x = recall \"   \"\n  emit x\n}\n"
	prog := parseOK(t, emptyQuery)
	if joined := renderAll(Check(prog, emptyQuery)); !strings.Contains(joined, "recall query must not be empty") {
		t.Errorf("expected empty recall query error, got:\n%s", joined)
	}
}

// Paper No. 02 Open Question Q5: recalled memory NEVER carries @k > 0 or
// @{Lens} verification refinements unless explicitly passed through a judge.
func TestRecall_Q5NeverCarriesRefinementWithoutJudge(t *testing.T) {
	base := `agent fn refute(lens: Text, claim: Text) -> Text
  prompt """Refute via ${lens}: ${claim}"""

agent fn apply_verified(notes: Text@{Security}) -> Text
  prompt """Apply verified notes: ${notes}"""

mission q5 {
  budget 50k tokens
  let facts = recall "rate limiter" top 3 max_age 30d
  BODY
}
`
	// 1. Passing recalled binding directly to Text@{Security} fails with Q5 note.
	unjudgedBinding := strings.Replace(base, "BODY", "emit apply_verified(facts)", 1)
	p1 := parseOK(t, unjudgedBinding)
	d1 := Check(p1, unjudgedBinding)
	if !HasErrors(d1) {
		t.Fatal("recalled memory must not satisfy Text@{Security} without judge")
	}
	if joined := renderAll(d1); !strings.Contains(joined, "Paper No. 02 Q5") || !strings.Contains(joined, "@0 (unjudged)") {
		t.Errorf("diags = %s, want Q5 explanation and @0 (unjudged)", joined)
	}

	// 2. Passing inline recall expression directly to Text@1 also fails with Q5 note.
	inlineSrc := strings.Replace(base, "Text@{Security}", "Text@1", 1)
	inlineSrc = strings.Replace(inlineSrc, "  let facts = recall \"rate limiter\" top 3 max_age 30d\n  BODY",
		`  emit apply_verified(recall "rate limiter" top 3)`, 1)
	p2 := parseOK(t, inlineSrc)
	d2 := Check(p2, inlineSrc)
	if !HasErrors(d2) || !strings.Contains(renderAll(d2), "Paper No. 02 Q5") {
		t.Fatalf("inline recall must fail @1 check with Q5 diagnostic, got:\n%s", renderAll(d2))
	}

	// 3. Re-judging recalled memory upgrades it to @{Security} and passes Check!
	judged := strings.Replace(base, "BODY",
		`let verified = judge facts by refute("Security") require 1 of 1`+"\n  emit apply_verified(verified)", 1)
	p3 := parseOK(t, judged)
	if d3 := Check(p3, judged); HasErrors(d3) {
		t.Fatalf("judged recall should satisfy Text@{Security}, got:\n%s", renderAll(d3))
	}
}

func TestInspectAndParseResilient(t *testing.T) {
	src := `type Finding {
  title: Text
  severity: Text
}

agent fn scan(dim: Text, brief: Text) -> [Finding]
  costs <= 40k tokens
  prompt """Scan ${dim} against ${brief}"""

agent fn refute(lens: Text, f: Text) -> Text
  prompt """Refute ${lens}: ${f}"""

mission inspect_me {
  policy dev
  budget 100k tokens
  context brief = load("SPEC.md")
  let facts = recall "rate limit" top 3 max_age 7d
  let raw = scan("security", brief)
  let checked = judge raw by refute("Security") require 1 of 1
  with cap "Bash(git push *)" from policy release {
    if facts != "" {
      let inner = checked
      emit inner
    } else {
      emit checked
    }
  }
}
`
	prog := parseOK(t, src)
	info := Inspect(prog, src)

	bChecked := info.ResolveBinding("checked", 21)
	if bChecked == nil || bChecked.TypeString() != "[Finding]@{Security}" {
		t.Fatalf("checked binding = %+v, want [Finding]@{Security}", bChecked)
	}
	bFacts := info.ResolveBinding("facts", 21)
	if bFacts == nil || !bFacts.FromRecall || bFacts.TypeString() != "Text" {
		t.Fatalf("facts binding = %+v, want recalled Text (@0)", bFacts)
	}
	bBrief := info.ResolveBinding("brief", 21)
	if bBrief == nil || bBrief.Kind != "context" || bBrief.ContextPath != "SPEC.md" {
		t.Fatalf("brief binding = %+v", bBrief)
	}
	if bInner := info.ResolveBinding("inner", 23); bInner == nil || bInner.TypeString() != "[Finding]@{Security}" {
		t.Errorf("inner inside then-branch = %+v, want [Finding]@{Security}", bInner)
	}
	if bInnerOut := info.ResolveBinding("inner", 25); bInnerOut != nil {
		t.Errorf("inner leaked into else-branch: %+v", bInnerOut)
	}
	caps := info.ActiveCapRaises(22)
	if len(caps) != 1 || caps[0].Cap != "Bash(git push *)" || caps[0].Policy != "release" {
		t.Errorf("ActiveCapRaises(22) = %+v", caps)
	}

	// Half-typed line inside an if-block still parses via ParseResilient.
	halfTyped := strings.Replace(src, "emit inner", "emit ", 1)
	if _, d := Parse("t.steer", halfTyped); d == nil {
		t.Fatal("fixture should fail strict Parse")
	}
	recovered := ParseResilient("t.steer", halfTyped, 22) // 0-based line 22 == 1-based line 23 ("emit ")
	if recovered == nil || recovered.Mission == nil {
		t.Fatal("ParseResilient failed to recover half-typed mission line")
	}
}

func TestParse_PostBracketListRefinementSyntax(t *testing.T) {
	src := `type Finding {
  title: Text
}

agent fn refute(lens: Text, f: Text) -> Text
  prompt """Refute ${lens}: ${f}"""

agent fn apply(findings: [Finding]@{Security, Repro}) -> Text
  prompt """Apply ${findings}"""

mission post_bracket {
  budget 30k tokens
  let raw = "[]"
  let verified = judge raw by refute("Security"), refute("Repro") require 2 of 2
  emit apply(verified)
}
`
	prog := parseOK(t, src)
	p := prog.Agent("apply").Params[0]
	if p.Type != "[Finding]" || p.Refine != 2 || strings.Join(p.Lenses, ",") != "Security,Repro" {
		t.Fatalf("param = %+v, want [Finding] @2 {Security,Repro}", p)
	}
	if diags := Check(prog, src); HasErrors(diags) {
		t.Fatalf("check failed: %s", renderAll(diags))
	}
}

func TestDynamicParFor_ParseCheckFormatAndInspect(t *testing.T) {
	src := `type Finding {
  title: Text
  severity: Text
}

type Verdict {
  title: Text
  confirmed: Bool
}

agent fn discover(scope: Text) -> [Finding]
  prompt """Discover in ${scope} using ${brief}"""

agent fn verify(finding: Text) -> Verdict
  prompt """Verify ${finding}"""

mission dynamic_v1 {
  budget 50k tokens, 5min
  context brief = load("SPEC.md")
  let past = recall "security findings" top 3 max_age 14d
  let raw = discover(past)
  let unique = dedupe(raw)
  let checked = par for f in unique {
    verify(f)
  }
  emit checked
}
`
	prog := parseOK(t, src)
	if diags := Check(prog, src); HasErrors(diags) {
		t.Fatalf("check failed: %s", renderAll(diags))
	}
	for _, d := range Check(prog, src) {
		t.Errorf("unexpected warning: %s", d.Error())
	}
	formatted := Format(prog)
	if !strings.Contains(formatted, "par for f in unique {") {
		t.Errorf("formatted missing dynamic par for:\n%s", formatted)
	}
	if twice := Format(parseOK(t, formatted)); formatted != twice {
		t.Errorf("Format not idempotent:\n%s\nvs\n%s", formatted, twice)
	}
	info := Inspect(prog, src)
	if b := info.ResolveBinding("unique", 25); b == nil || b.BaseType != "[Finding]" {
		t.Errorf("unique binding = %+v, want BaseType [Finding]", b)
	}
	if b := info.ResolveBinding("f", 24); b == nil || b.Kind != "par_var" {
		t.Errorf("par_var f = %+v", b)
	}
}
