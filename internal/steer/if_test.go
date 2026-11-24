package steer

import (
	"strings"
	"testing"
)

const ifPrelude = `
agent fn plan(goal: Text) -> Text
  prompt """
  Plan: ${goal}
  """

agent fn deploy(plan: Text) -> Text
  prompt """
  Deploy: ${plan}
  """

agent fn report(plan: Text) -> Text
  prompt """
  Report: ${plan}
  """
`

func ifProgram(body string) string {
	return ifPrelude + "\nmission release {\n  budget 20k tokens\n" + body + "\n}\n"
}

func mustParse(t *testing.T, src string) *Program {
	t.Helper()
	prog, d := Parse("test.steer", src)
	if d != nil {
		t.Fatalf("parse: %s", d.Render())
	}
	return prog
}

func checkErrors(t *testing.T, src string) []string {
	t.Helper()
	prog := mustParse(t, src)
	var out []string
	for _, d := range Check(prog, src) {
		if !d.Warning {
			out = append(out, d.Msg)
		}
	}
	return out
}

func checkWarnings(t *testing.T, src string) []string {
	t.Helper()
	prog := mustParse(t, src)
	var out []string
	for _, d := range Check(prog, src) {
		if d.Warning {
			out = append(out, d.Msg)
		}
	}
	return out
}

func TestIf_ParsesIfElseAndBoundGate(t *testing.T) {
	src := ifProgram(`
  let p = plan("ship it")
  let decision = gate choose "Ship or hold?" of ["ship", "hold"] within 2h
  if decision == "ship" {
    let out = deploy(p)
    emit out
  } else if decision != "hold" {
    emit p
  } else {
    let r = report(p)
    emit r
  }`)
	prog := mustParse(t, src)
	stmts := prog.Mission.Stmts
	if len(stmts) != 3 {
		t.Fatalf("statements = %d, want 3", len(stmts))
	}
	g, ok := stmts[1].(*GateStmt)
	if !ok || g.Bind != "decision" || len(g.Options) != 2 || g.Within == 0 {
		t.Fatalf("statement 2 = %#v, want a gate choose bound to decision", stmts[1])
	}
	is, ok := stmts[2].(*IfStmt)
	if !ok {
		t.Fatalf("statement 3 = %T", stmts[2])
	}
	if is.Negate || is.Left.(*Ident).Name != "decision" || is.Right.(*StringLit).Value != "ship" || len(is.Then) != 2 {
		t.Errorf("if = %+v", is)
	}
	nested, ok := is.Else[0].(*IfStmt)
	if !ok || len(is.Else) != 1 || !nested.Negate || len(nested.Then) != 1 || len(nested.Else) != 2 {
		t.Fatalf("else if = %#v", is.Else)
	}
	if errs := checkErrors(t, src); len(errs) != 0 {
		t.Fatalf("check errors: %v", errs)
	}
	// Calls in both branches belong to the mission's plan.
	var names []string
	for _, c := range prog.Mission.Calls() {
		names = append(names, c.Name)
	}
	if got := strings.Join(names, ","); got != "plan,deploy,report" {
		t.Errorf("calls = %s", got)
	}
}

func TestIf_ParseErrors(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`  let p = plan("x")` + "\n" + `  if p = "a" { emit p }`, "compares with '==' or '!='"},
		{`  let p = plan("x")` + "\n" + `  if p { emit p }`, "expected '==' or '!='"},
		{`  let p = plan("x")` + "\n" + `  if plan("y") == "a" { emit p }`, "bind the call first"},
		{`  let p = plan("x")` + "\n" + `  if p == "a" { }`, "if block is empty"},
		{`  let p = plan("x")` + "\n" + `  if p == "a" { emit p } else { }`, "else block is empty"},
		{`  let p = plan("x")` + "\n" + `  if p == "a" { emit p`, "missing '}'"},
		{`  let p = plan("x")` + "\n" + `  if p ! "a" { emit p }`, "only '!=' is valid"},
		{`  let p = plan("x")` + "\n" + `  if p == "a" { var q = p }`, "mutable bindings"},
		{`  let d = gate human "ok?"`, "gate human has no value to bind"},
	} {
		_, d := Parse("test.steer", ifProgram(tc.body))
		if d == nil || !strings.Contains(d.Msg, tc.want) {
			t.Errorf("%q: diag = %v, want it to contain %q", tc.body, d, tc.want)
		}
	}
}

func TestIf_BindingsAreScopedToTheirBranch(t *testing.T) {
	// A name bound in one branch does not exist after the if.
	errs := checkErrors(t, ifProgram(`
  let p = plan("x")
  if p == "go" {
    let out = deploy(p)
    emit out
  }
  emit out`))
	if len(errs) != 1 || !strings.Contains(errs[0], `unknown name "out"`) {
		t.Fatalf("errors = %v", errs)
	}

	// Both branches may bind the same name.
	if errs := checkErrors(t, ifProgram(`
  let p = plan("x")
  if p == "go" {
    let out = deploy(p)
    emit out
  } else {
    let out = report(p)
    emit out
  }`)); len(errs) != 0 {
		t.Fatalf("the same name in both branches was rejected: %v", errs)
	}

	// A branch cannot rebind an outer name: bindings are immutable.
	errs = checkErrors(t, ifProgram(`
  let p = plan("x")
  if p == "go" {
    let p = deploy(p)
    emit p
  }`))
	if len(errs) != 1 || !strings.Contains(errs[0], `"p" already declared`) {
		t.Fatalf("errors = %v", errs)
	}

	// An unused binding inside a branch is reported, per branch.
	warns := checkWarnings(t, ifProgram(`
  let p = plan("x")
  if p == "go" {
    let out = deploy(p)
    emit out
  } else {
    let out = report(p)
    emit p
  }`))
	n := 0
	for _, w := range warns {
		if strings.Contains(w, `binding "out" is never used`) {
			n++
		}
	}
	if n != 1 {
		t.Errorf("unused-binding warnings for out = %d, want 1 (the else branch): %v", n, warns)
	}
}

func TestIf_ConditionChecks(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`  let p = plan("x")` + "\n" + `  if "a" == "a" { emit p }`, "compares two strings — it is always true"},
		{`  let p = plan("x")` + "\n" + `  if "a" != "a" { emit p }`, "it is always false"},
		{`  let p = plan("x")` + "\n" + `  if q == "a" { emit p }`, `unknown name "q"`},
		{`  let p = plan("x")` + "\n" + `  let d = gate choose "?" of ["ship", "hold"]` + "\n" + `  if d == "shp" { emit p }`,
			`"shp" is not an option of the gate that binds "d" (options: ship, hold)`},
		{`  let p = plan("x")` + "\n" + `  let d = gate choose "?" of ["ship", "hold"]` + "\n" + `  if "abort" != d { emit p }`,
			`"abort" is not an option`},
		{`  let p = plan("x")` + "\n" + `  let p = gate choose "?" of ["a"]` + "\n" + `  emit p`, `"p" already declared`},
	} {
		errs := checkErrors(t, ifProgram(tc.body))
		found := false
		for _, e := range errs {
			if strings.Contains(e, tc.want) {
				found = true
			}
		}
		if !found {
			t.Errorf("%q: errors = %v, want one containing %q", tc.body, errs, tc.want)
		}
	}
	// Comparing a choice with one of its options, and two bindings with
	// each other, is fine.
	if errs := checkErrors(t, ifProgram(`
  let p = plan("x")
  let q = plan("y")
  let d = gate choose "?" of ["ship", "hold"]
  if d == "hold" { emit p }
  if p != q { emit q }`)); len(errs) != 0 {
		t.Fatalf("errors = %v", errs)
	}
}

func TestIf_InsideAndAroundOtherBlocks(t *testing.T) {
	src := ifProgram(`
  policy dev
  let p = plan("x")
  until dry(2) {
    if p == "more" {
      let extra = plan(p)
      emit extra
    }
  }
  if p == "go" {
    with cap "Bash(git push *)" from policy release {
      let out = deploy(p)
      emit out
    }
  }`)
	prog := mustParse(t, src)
	if errs := checkErrors(t, src); len(errs) != 0 {
		t.Fatalf("errors = %v", errs)
	}
	// A capability raise inside an if is still found by the checker that
	// verifies raises against policies.
	if raises := prog.Mission.CapRaises(); len(raises) != 1 || raises[0].Policy != "release" {
		t.Fatalf("cap raises = %+v", raises)
	}
}

func TestIf_FormatRoundTrip(t *testing.T) {
	src := ifProgram(`
  let p = plan("ship it")
  let decision = gate choose "Ship or hold?" of ["ship", "hold"] within 2h
  if decision=="ship" { let out = deploy(p)
    emit out } else if p != "x" { emit p } else {
      let r = report(p)
      emit r
  }`)
	once := Format(mustParse(t, src))
	for _, want := range []string{
		`  let decision = gate choose "Ship or hold?" of ["ship", "hold"] within 2h` + "\n",
		`  if decision == "ship" {` + "\n" + `    let out = deploy(p)` + "\n" + `    emit out` + "\n" + `  } else if p != "x" {` + "\n",
		`  } else {` + "\n" + `    let r = report(p)` + "\n" + `    emit r` + "\n" + `  }` + "\n",
	} {
		if !strings.Contains(once, want) {
			t.Errorf("formatted source lacks:\n%s\n--- got ---\n%s", want, once)
		}
	}
	twice := Format(mustParse(t, once))
	if once != twice {
		t.Errorf("formatting is not stable:\n--- first ---\n%s\n--- second ---\n%s", once, twice)
	}
}

func TestLexer_ComparisonTokens(t *testing.T) {
	lx := newLexer("t.steer", `a == b != c = d`)
	var kinds []tokKind
	for {
		tok, d := lx.next()
		if d != nil {
			t.Fatalf("lex: %s", d.Render())
		}
		if tok.kind == tokEOF {
			break
		}
		kinds = append(kinds, tok.kind)
	}
	want := []tokKind{tokIdent, tokEq, tokIdent, tokNe, tokIdent, tokAssign, tokIdent}
	if len(kinds) != len(want) {
		t.Fatalf("tokens = %v", kinds)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Errorf("token %d = %v, want %v", i, tokNames[kinds[i]], tokNames[want[i]])
		}
	}
}
