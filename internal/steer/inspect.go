package steer

import (
	"fmt"
	"sort"
	"strings"
)

// BindingInfo describes one declared binding (let, context, gate choose,
// par-for loop variable, or agent fn parameter) along with its statically
// inferred type, @k / @{Lens} verification refinement, and lexical scope.
type BindingInfo struct {
	Name        string
	Kind        string // "let", "context", "gate_choose", "par_var", "param"
	Pos         Pos    // 1-based position of the identifier
	StmtPos     Pos    // 1-based position of the enclosing declaration
	BaseType    string // e.g. "[Finding]", "Report", "Text"
	Refine      int
	Lenses      []string
	FromRecall  bool
	ContextPath string
	Choices     []string
	CalledFn    string // agent fn name when bound directly from a call (or retry of a call)
	StartLine   int    // 1-based inclusive first line where binding is visible
	EndLine     int    // 1-based inclusive last line where binding is visible
}

// TypeString renders BaseType with any static @k or @{Lens} refinement
// (for example "[Finding]@{Security}", "[Finding]@2", or "Text").
func (b BindingInfo) TypeString() string {
	return FormatRefinedType(b.BaseType, b.Refine, b.Lenses)
}

// FormatRefinedType combines a base steer type with a static verification
// refinement level and optional standing lens set.
func FormatRefinedType(baseType string, refine int, lenses []string) string {
	if baseType == "" {
		baseType = "Text"
	}
	if len(lenses) > 0 {
		return baseType + "@{" + strings.Join(lenses, ", ") + "}"
	}
	if refine > 0 {
		return fmt.Sprintf("%s@%d", baseType, refine)
	}
	return baseType
}

// FormatAgentSignature renders the header of an agent fn declaration.
func FormatAgentSignature(fn *AgentFn) string {
	if fn == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("agent fn ")
	b.WriteString(fn.Name)
	b.WriteByte('(')
	for i, p := range fn.Params {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(p.Name)
		b.WriteString(": ")
		b.WriteString(p.TypeString())
	}
	b.WriteString(") -> ")
	b.WriteString(fn.ReturnType)
	return b.String()
}

// FormatTokenCeiling formats a token count using steer's canonical k-suffix.
func FormatTokenCeiling(n int64) string {
	return formatTokenCount(n)
}

// CapScope records the line span of a `with cap ... from policy ...` block.
type CapScope struct {
	Stmt      *WithStmt
	StartLine int
	EndLine   int
}

// AgentScope records the line span of an `agent fn` declaration and its prompt.
type AgentScope struct {
	Fn              *AgentFn
	StartLine       int
	EndLine         int
	PromptStartLine int
	PromptEndLine   int
}

// Analysis holds static type, refinement, capability, and scope metadata for
// editor tooling (`uta mission lsp`).
type Analysis struct {
	Prog             *Program
	MissionStartLine int
	MissionEndLine   int
	Bindings         []BindingInfo
	CapScopes        []CapScope
	AgentScopes      []AgentScope
}

// Inspect computes static type, refinement, scope, and capability spans over a
// parsed steer program. It tolerates semantic errors in prog and never panics.
func Inspect(prog *Program, src string) *Analysis {
	a := &Analysis{Prog: prog}
	if prog == nil {
		return a
	}
	lines := strings.Split(src, "\n")
	totalLines := max(len(lines), 1)

	for i, fn := range prog.Agents {
		endLine := totalLines
		if i+1 < len(prog.Agents) {
			endLine = max(prog.Agents[i+1].Pos.Line-1, fn.Pos.Line)
		} else if prog.Mission != nil && prog.Mission.Pos.Line > fn.Pos.Line {
			endLine = prog.Mission.Pos.Line - 1
		}
		sc := AgentScope{
			Fn:        fn,
			StartLine: fn.Pos.Line,
			EndLine:   endLine,
		}
		if fn.Prompt.Pos.Line > 0 {
			sc.PromptStartLine = fn.Prompt.Pos.Line
			sc.PromptEndLine = promptEndLine(lines, fn.Prompt.Pos.Line, endLine)
		}
		a.AgentScopes = append(a.AgentScopes, sc)
		for _, p := range fn.Params {
			a.Bindings = append(a.Bindings, BindingInfo{
				Name:      p.Name,
				Kind:      "param",
				Pos:       p.Pos,
				StmtPos:   fn.Pos,
				BaseType:  p.Type,
				Refine:    p.Refine,
				Lenses:    append([]string(nil), p.Lenses...),
				StartLine: fn.Pos.Line,
				EndLine:   endLine,
			})
		}
	}

	if prog.Mission == nil {
		return a
	}
	m := prog.Mission
	a.MissionStartLine = m.Pos.Line
	a.MissionEndLine = matchingBraceEndLine(lines, m.Pos.Line, 1, totalLines)

	chk := &checker{
		prog:         prog,
		lines:        lines,
		refines:      map[string]int{},
		lensSets:     map[string][]string{},
		choices:      map[string][]string{},
		recalled:     map[string]bool{},
		contextDecls: map[string]bool{},
	}
	types := map[string]string{}

	var inferType func(e Expr) string
	inferType = func(e Expr) string {
		switch x := e.(type) {
		case *CallExpr:
			if x.Name == "dedupe" && len(x.Args) == 1 {
				return inferType(x.Args[0])
			}
			if fn := prog.Agent(x.Name); fn != nil && fn.ReturnType != "" {
				return fn.ReturnType
			}
			return "Text"
		case *JudgeExpr:
			return inferType(x.Value)
		case *RetryExpr:
			return inferType(x.Expr)
		case *ParForExpr:
			saved, had := types[x.Var]
			types[x.Var] = "Text"
			bt := inferType(x.Body)
			if had {
				types[x.Var] = saved
			} else {
				delete(types, x.Var)
			}
			return bt
		case *RecallExpr:
			return "Text"
		case *Ident:
			if t := types[x.Name]; t != "" {
				return t
			}
			return "Text"
		default:
			return "Text"
		}
	}

	var walkExpr func(e Expr, scopeEnd int)
	walkExpr = func(e Expr, scopeEnd int) {
		switch x := e.(type) {
		case *ParForExpr:
			if x.Source != nil {
				walkExpr(x.Source, scopeEnd)
			}
			for _, it := range x.Items {
				walkExpr(it, scopeEnd)
			}
			bodyEnd := matchingBraceEndLine(lines, x.Pos.Line, 1, scopeEnd)
			varPos := x.VarPos
			if varPos.Line == 0 {
				varPos = x.Pos
			}
			a.Bindings = append(a.Bindings, BindingInfo{
				Name:      x.Var,
				Kind:      "par_var",
				Pos:       varPos,
				StmtPos:   x.Pos,
				BaseType:  "Text",
				StartLine: x.Pos.Line,
				EndLine:   bodyEnd,
			})
			savedRef, hadRef := chk.refines[x.Var]
			delete(chk.refines, x.Var)
			savedLens, hadLens := chk.lensSets[x.Var]
			delete(chk.lensSets, x.Var)
			savedRec, hadRec := chk.recalled[x.Var]
			delete(chk.recalled, x.Var)
			savedTyp, hadTyp := types[x.Var]
			types[x.Var] = "Text"

			walkExpr(x.Body, bodyEnd)

			if hadRef {
				chk.refines[x.Var] = savedRef
			}
			if hadLens {
				chk.lensSets[x.Var] = savedLens
			}
			if hadRec {
				chk.recalled[x.Var] = savedRec
			}
			if hadTyp {
				types[x.Var] = savedTyp
			} else {
				delete(types, x.Var)
			}
		case *JudgeExpr:
			walkExpr(x.Value, scopeEnd)
			for _, by := range x.By {
				for _, arg := range by.Args {
					walkExpr(arg, scopeEnd)
				}
			}
		case *RetryExpr:
			walkExpr(x.Expr, scopeEnd)
		case *CallExpr:
			for _, arg := range x.Args {
				walkExpr(arg, scopeEnd)
			}
		case *RecallExpr:
			walkExpr(x.Query, scopeEnd)
		}
	}

	var walkStmts func(stmts []Stmt, scopeEnd int, scoped bool)
	walkStmts = func(stmts []Stmt, scopeEnd int, scoped bool) {
		var localNames []string
		for _, st := range stmts {
			switch s := st.(type) {
			case *ContextStmt:
				np := s.NamePos
				if np.Line == 0 {
					np = s.Pos
				}
				chk.refines[s.Name] = 0
				delete(chk.lensSets, s.Name)
				delete(chk.recalled, s.Name)
				types[s.Name] = "Text"
				localNames = append(localNames, s.Name)
				a.Bindings = append(a.Bindings, BindingInfo{
					Name:        s.Name,
					Kind:        "context",
					Pos:         np,
					StmtPos:     s.Pos,
					BaseType:    "Text",
					ContextPath: s.Path,
					StartLine:   s.Pos.Line,
					EndLine:     scopeEnd,
				})
			case *LetStmt:
				walkExpr(s.Expr, scopeEnd)
				np := s.NamePos
				if np.Line == 0 {
					np = s.Pos
				}
				bt := inferType(s.Expr)
				ref := chk.refinementOf(s.Expr)
				ls := chk.lensSetOf(s.Expr)
				fromRec := chk.isRecallExpr(s.Expr)
				chk.refines[s.Name] = ref
				chk.lensSets[s.Name] = ls
				if fromRec {
					chk.recalled[s.Name] = true
				} else {
					delete(chk.recalled, s.Name)
				}
				types[s.Name] = bt
				localNames = append(localNames, s.Name)
				a.Bindings = append(a.Bindings, BindingInfo{
					Name:       s.Name,
					Kind:       "let",
					Pos:        np,
					StmtPos:    s.Pos,
					BaseType:   bt,
					Refine:     ref,
					Lenses:     append([]string(nil), ls...),
					FromRecall: fromRec,
					CalledFn:   directCalledFn(s.Expr),
					StartLine:  s.Pos.Line,
					EndLine:    scopeEnd,
				})
			case *GateStmt:
				walkExpr(s.Message, scopeEnd)
				if s.Bind != "" {
					bp := s.BindPos
					if bp.Line == 0 {
						bp = s.Pos
					}
					chk.refines[s.Bind] = 0
					delete(chk.lensSets, s.Bind)
					delete(chk.recalled, s.Bind)
					chk.choices[s.Bind] = s.Options
					types[s.Bind] = "Text"
					localNames = append(localNames, s.Bind)
					a.Bindings = append(a.Bindings, BindingInfo{
						Name:      s.Bind,
						Kind:      "gate_choose",
						Pos:       bp,
						StmtPos:   s.Pos,
						BaseType:  "Text",
						Choices:   append([]string(nil), s.Options...),
						StartLine: s.Pos.Line,
						EndLine:   scopeEnd,
					})
				}
			case *EmitStmt:
				walkExpr(s.Expr, scopeEnd)
			case *WithStmt:
				end := matchingBraceEndLine(lines, s.Pos.Line, 1, scopeEnd)
				a.CapScopes = append(a.CapScopes, CapScope{
					Stmt:      s,
					StartLine: s.Pos.Line,
					EndLine:   end,
				})
				walkStmts(s.Body, end, false)
			case *UntilStmt:
				walkStmts(s.Body, scopeEnd, false)
			case *IfStmt:
				walkExpr(s.Left, scopeEnd)
				walkExpr(s.Right, scopeEnd)
				thenEnd := matchingBraceEndLine(lines, s.Pos.Line, 1, scopeEnd)
				walkStmts(s.Then, thenEnd, true)
				if len(s.Else) > 0 {
					if nested, ok := s.Else[0].(*IfStmt); ok && len(s.Else) == 1 {
						walkStmts(s.Else, scopeEnd, true)
						_ = nested
					} else {
						openIdx := 1
						if thenEnd == s.Pos.Line {
							openIdx = 2
						}
						elseEnd := matchingBraceEndLine(lines, thenEnd, openIdx, scopeEnd)
						walkStmts(s.Else, elseEnd, true)
					}
				}
			}
		}
		if scoped {
			for _, name := range localNames {
				delete(chk.refines, name)
				delete(chk.lensSets, name)
				delete(chk.choices, name)
				delete(chk.recalled, name)
				delete(types, name)
			}
		}
	}

	walkStmts(m.Stmts, a.MissionEndLine, false)
	for _, h := range m.Handlers {
		walkStmts(h.Body, a.MissionEndLine, true)
	}
	return a
}

func directCalledFn(e Expr) string {
	for {
		switch x := e.(type) {
		case *CallExpr:
			return x.Name
		case *RetryExpr:
			e = x.Expr
		default:
			return ""
		}
	}
}

// ResolveBinding returns the innermost binding named name visible at line1
// (1-based), or nil if none is in scope.
func (a *Analysis) ResolveBinding(name string, line1 int) *BindingInfo {
	if a == nil {
		return nil
	}
	var best *BindingInfo
	for i := range a.Bindings {
		b := &a.Bindings[i]
		if b.Name != name {
			continue
		}
		if line1 < b.StartLine || line1 > b.EndLine {
			continue
		}
		if best == nil {
			best = b
			continue
		}
		// Prefer narrower lexical span (for example par_var or branch-local let),
		// breaking ties toward the latest declaration at or before line1.
		bestSpan := best.EndLine - best.StartLine
		curSpan := b.EndLine - b.StartLine
		if curSpan < bestSpan || (curSpan == bestSpan && b.StartLine >= best.StartLine) {
			best = b
		}
	}
	return best
}

// ResolveMissionContext finds a mission-level context binding by name
// regardless of line, used when resolving ${slot} inside an agent fn prompt.
func (a *Analysis) ResolveMissionContext(name string) *BindingInfo {
	if a == nil {
		return nil
	}
	for i := range a.Bindings {
		b := &a.Bindings[i]
		if b.Kind == "context" && b.Name == name {
			return b
		}
	}
	return nil
}

// InScopeBindings returns all bindings visible at line1 (1-based), with
// narrower scopes shadowing outer bindings of the same name.
func (a *Analysis) InScopeBindings(line1 int) []BindingInfo {
	if a == nil {
		return nil
	}
	chosen := map[string]BindingInfo{}
	for _, b := range a.Bindings {
		if line1 < b.StartLine || line1 > b.EndLine {
			continue
		}
		prev, exists := chosen[b.Name]
		if !exists {
			chosen[b.Name] = b
			continue
		}
		prevSpan := prev.EndLine - prev.StartLine
		curSpan := b.EndLine - b.StartLine
		if curSpan < prevSpan || (curSpan == prevSpan && b.StartLine >= prev.StartLine) {
			chosen[b.Name] = b
		}
	}
	out := make([]BindingInfo, 0, len(chosen))
	for _, b := range chosen {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartLine != out[j].StartLine {
			return out[i].StartLine < out[j].StartLine
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// ActiveCapRaises returns the `with cap` statements enclosing line1 (1-based),
// outermost first.
func (a *Analysis) ActiveCapRaises(line1 int) []*WithStmt {
	if a == nil {
		return nil
	}
	var out []*WithStmt
	for _, cs := range a.CapScopes {
		if line1 >= cs.StartLine && line1 <= cs.EndLine {
			out = append(out, cs.Stmt)
		}
	}
	return out
}

// EnclosingAgentFn returns the AgentScope containing line1 (1-based), or nil.
func (a *Analysis) EnclosingAgentFn(line1 int) *AgentScope {
	if a == nil {
		return nil
	}
	for i := range a.AgentScopes {
		sc := &a.AgentScopes[i]
		if line1 >= sc.StartLine && line1 <= sc.EndLine {
			return sc
		}
	}
	return nil
}

// ParseResilient parses src for editor features (hover, definition,
// completion). When the line at cursorLine0 (0-based) is half-typed and fails
// Parse, ParseResilient retries with that single line blanked out or replaced
// with a dummy statement so line numbers on every other line remain exact.
func ParseResilient(file, src string, cursorLine0 int) *Program {
	if prog, d := Parse(file, src); d == nil {
		return prog
	}
	lines := strings.Split(src, "\n")
	if cursorLine0 < 0 || cursorLine0 >= len(lines) {
		return nil
	}
	orig := lines[cursorLine0]
	for _, replacement := range []string{"", `  emit "__uta_cursor__"`} {
		lines[cursorLine0] = replacement
		patched := strings.Join(lines, "\n")
		if prog, d := Parse(file, patched); d == nil {
			lines[cursorLine0] = orig
			return prog
		}
	}
	lines[cursorLine0] = orig
	return nil
}

// Keywords returns the steer language keywords in alphabetical order.
func Keywords() []string {
	return []string{
		"agent fn",
		"budget",
		"by",
		"context",
		"costs",
		"else",
		"emit",
		"from policy",
		"gate choose",
		"gate human",
		"halt",
		"if",
		"in",
		"judge",
		"let",
		"load",
		"max_age",
		"mission",
		"of",
		"on",
		"par for",
		"policy",
		"prompt",
		"recall",
		"require",
		"retry",
		"tokens",
		"top",
		"type",
		"until dry",
		"with cap",
		"within",
		"worker",
	}
}

// matchingBraceEndLine scans lines starting at startLine1 (1-based) to find
// the nth opening '{' (1-based occurrence) on or after startLine1 and returns
// the 1-based line of its matching '}'. Falls back to fallbackEnd if unclosed.
func matchingBraceEndLine(lines []string, startLine1, openIndex, fallbackEnd int) int {
	if startLine1 < 1 || startLine1 > len(lines) {
		return fallbackEnd
	}
	inPrompt := false
	seenOpens := 0
	depth := 0
	started := false

	for lnIdx := startLine1 - 1; lnIdx < len(lines); lnIdx++ {
		ln := lines[lnIdx]
		i := 0
		for i < len(ln) {
			if inPrompt {
				if strings.HasPrefix(ln[i:], `"""`) {
					inPrompt = false
					i += 3
					continue
				}
				i++
				continue
			}
			if ln[i] == '/' && i+1 < len(ln) && ln[i+1] == '/' {
				break
			}
			if strings.HasPrefix(ln[i:], `"""`) {
				inPrompt = true
				i += 3
				continue
			}
			if ln[i] == '"' {
				i++
				for i < len(ln) && ln[i] != '"' {
					if ln[i] == '\\' {
						i++
					}
					i++
				}
				if i < len(ln) {
					i++
				}
				continue
			}
			if ln[i] == '{' {
				if !started {
					seenOpens++
					if seenOpens == openIndex {
						started = true
						depth = 1
					}
				} else {
					depth++
				}
			} else if ln[i] == '}' && started {
				depth--
				if depth == 0 {
					return lnIdx + 1
				}
			}
			i++
		}
	}
	return fallbackEnd
}

func promptEndLine(lines []string, promptStartLine1, fallbackEnd int) int {
	if promptStartLine1 < 1 || promptStartLine1 > len(lines) {
		return fallbackEnd
	}
	opened := false
	for lnIdx := promptStartLine1 - 1; lnIdx < len(lines); lnIdx++ {
		ln := lines[lnIdx]
		for i := 0; i < len(ln); {
			if strings.HasPrefix(ln[i:], `"""`) {
				if !opened {
					opened = true
					i += 3
					continue
				}
				return lnIdx + 1
			}
			i++
		}
	}
	return fallbackEnd
}
