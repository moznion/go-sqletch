// Package maporder reports loops over a map whose result can depend on
// the iteration order.
//
// sqletch promises byte-identical output for identical input (renderings,
// cache JSON, generated Go, composed SQL, the order of diagnostics). Go
// randomizes map iteration, so a loop over a map must either produce a
// result that no order can change or be followed by a sort. This
// analyzer accepts the loops it can prove harmless and reports every
// other one; a loop that is harmless for a reason the analyzer cannot
// see carries a mark with that reason:
//
//	//maporder:ok the sink is a set
//	for k := range m { ... }
//
// See README.md for the accepted forms and the limits.
package maporder

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"regexp"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// Analyzer is the map-order check.
var Analyzer = &analysis.Analyzer{
	Name: "maporder",
	Doc:  "reports loops over a map whose result can depend on the iteration order",
	Run:  run,
}

const mark = "//maporder:ok"

// sortName matches the functions and methods taken as sorting their
// argument: sort.Strings, sort.Slice, slices.SortFunc, diagnostics.Sort, …
var sortName = regexp.MustCompile(`(?i)sort`)

func run(pass *analysis.Pass) (any, error) {
	for _, file := range pass.Files {
		name := pass.Fset.Position(file.Pos()).Filename
		if strings.HasSuffix(name, "_test.go") || ast.IsGenerated(file) {
			continue
		}
		checkFile(pass, file)
	}
	return nil, nil
}

// markAt is one //maporder:ok comment.
type markAt struct {
	pos    token.Pos
	reason string
	used   bool
}

func checkFile(pass *analysis.Pass, file *ast.File) {
	marks := map[int]*markAt{} // by line
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			rest, ok := strings.CutPrefix(c.Text, mark)
			if !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t') {
				continue
			}
			marks[pass.Fset.Position(c.Pos()).Line] = &markAt{pos: c.Pos(), reason: strings.TrimSpace(rest)}
		}
	}

	// funcs is the stack of enclosing function bodies.
	var funcs []*ast.BlockStmt
	var stack []ast.Node
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			switch top.(type) {
			case *ast.FuncDecl, *ast.FuncLit:
				funcs = funcs[:len(funcs)-1]
			}
			return true
		}
		stack = append(stack, n)
		switch n := n.(type) {
		case *ast.FuncDecl:
			funcs = append(funcs, n.Body)
		case *ast.FuncLit:
			funcs = append(funcs, n.Body)
		case *ast.RangeStmt:
			if !overMap(pass.TypesInfo, n.X) || len(funcs) == 0 {
				break
			}
			line := pass.Fset.Position(n.Pos()).Line
			m := marks[line]
			if m == nil {
				m = marks[line-1]
			}
			if m != nil {
				m.used = true
			}
			why := (&loop{info: pass.TypesInfo, rs: n, fn: funcs[len(funcs)-1]}).check()
			switch {
			case m == nil && why != "":
				pass.Reportf(n.Pos(), "range over map %s: %s; sort the keys first, or mark the loop %s <reason>",
					types.ExprString(n.X), why, mark)
			case m != nil && why == "":
				pass.Reportf(n.Pos(), "%s marks a loop that needs no mark", mark)
			case m != nil && m.reason == "":
				pass.Reportf(n.Pos(), "%s needs a reason", mark)
			}
		}
		return true
	})

	for _, m := range marks {
		if !m.used {
			pass.Reportf(m.pos, "%s is not on a range over a map", mark)
		}
	}
}

// overMap reports whether a range over x visits the elements of a map:
// x is a map, or one of the iterators maps.Keys, maps.Values, maps.All.
func overMap(info *types.Info, x ast.Expr) bool {
	if t := info.TypeOf(x); t != nil {
		if _, ok := t.Underlying().(*types.Map); ok {
			return true
		}
	}
	call, ok := ast.Unparen(x).(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	fn, ok := info.Uses[sel.Sel].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "maps" {
		return false
	}
	switch fn.Name() {
	case "Keys", "Values", "All":
		return true
	}
	return false
}

// loop checks one range over a map.
type loop struct {
	info *types.Info
	rs   *ast.RangeStmt
	fn   *ast.BlockStmt // body of the enclosing function
	why  string         // first reason the order can matter
	// appended are the slices the loop appends to and that live longer
	// than one iteration: each must be sorted after the loop.
	appended []ast.Expr
}

// check returns why the loop's result can depend on the order, or "".
func (l *loop) check() string {
	l.stmts(l.rs.Body.List, 0)
	l.writers()
	if l.why != "" {
		return l.why
	}
	for _, s := range l.appended {
		if !l.sortedAfter(s) {
			return fmt.Sprintf("appends to %s, which this function does not sort afterwards", types.ExprString(s))
		}
	}
	return ""
}

func (l *loop) fail(format string, args ...any) {
	if l.why == "" {
		l.why = fmt.Sprintf(format, args...)
	}
}

// stmts walks statements of the body. depth counts the enclosing
// statements inside the loop that an unlabeled break would leave.
func (l *loop) stmts(list []ast.Stmt, depth int) {
	for _, s := range list {
		l.stmt(s, depth)
	}
}

func (l *loop) stmt(s ast.Stmt, depth int) {
	switch s := s.(type) {
	case nil, *ast.EmptyStmt, *ast.DeclStmt:
	case *ast.BlockStmt:
		l.stmts(s.List, depth)
	case *ast.LabeledStmt:
		l.stmt(s.Stmt, depth)
	case *ast.IfStmt:
		l.stmt(s.Init, depth)
		if l.isMinMax(s) {
			return
		}
		l.stmt(s.Body, depth)
		l.stmt(s.Else, depth)
	case *ast.SwitchStmt:
		l.stmt(s.Init, depth)
		l.clauses(s.Body, depth+1)
	case *ast.TypeSwitchStmt:
		l.stmt(s.Init, depth)
		l.clauses(s.Body, depth+1)
	case *ast.ForStmt:
		l.stmt(s.Init, depth)
		l.stmt(s.Post, depth+1)
		l.stmt(s.Body, depth+1)
	case *ast.RangeStmt:
		l.stmt(s.Body, depth+1)
	case *ast.BranchStmt:
		switch {
		case s.Tok == token.CONTINUE && s.Label == nil:
		case s.Tok == token.BREAK && s.Label == nil && depth > 0:
		case s.Tok == token.FALLTHROUGH:
		default:
			l.fail("leaves the loop with %s", s.Tok)
		}
	case *ast.ReturnStmt:
		for _, r := range s.Results {
			if l.usesLocal(r) {
				l.fail("returns a value that depends on the element reached first")
			}
		}
	case *ast.IncDecStmt:
		l.assign(s.X, nil, s.Tok)
	case *ast.AssignStmt:
		for i, lhs := range s.Lhs {
			var rhs ast.Expr
			if len(s.Rhs) == len(s.Lhs) {
				rhs = s.Rhs[i]
			}
			l.assign(lhs, rhs, s.Tok)
		}
	case *ast.ExprStmt:
		l.effect(s.X)
	case *ast.SendStmt:
		l.fail("sends on a channel")
	case *ast.GoStmt:
		l.fail("starts a goroutine")
	case *ast.DeferStmt:
		l.fail("defers a call")
	default:
		l.fail("contains a statement the check does not know (%T)", s)
	}
}

func (l *loop) clauses(body *ast.BlockStmt, depth int) {
	for _, c := range body.List {
		if cc, ok := c.(*ast.CaseClause); ok {
			l.stmts(cc.Body, depth)
		}
	}
}

// assign checks one assignment target. rhs is nil when the statement
// has no value for this target alone (x++, a, b = f()).
func (l *loop) assign(lhs, rhs ast.Expr, tok token.Token) {
	lhs = ast.Unparen(lhs)
	if id, ok := lhs.(*ast.Ident); ok && id.Name == "_" {
		return
	}
	if l.perIteration(lhs) {
		return
	}
	// A map element: each key is written by the elements that produce
	// it, whatever the order.
	if ix, ok := lhs.(*ast.IndexExpr); ok && isMap(l.info.TypeOf(ix.X)) {
		return
	}
	name := types.ExprString(lhs)
	switch tok {
	case token.INC, token.DEC, token.ADD_ASSIGN, token.SUB_ASSIGN, token.MUL_ASSIGN,
		token.OR_ASSIGN, token.AND_ASSIGN, token.XOR_ASSIGN:
		// Commutative and associative on integers only: strings
		// concatenate in order and floats round in order.
		if isInteger(l.info.TypeOf(lhs)) {
			return
		}
	case token.ASSIGN, token.DEFINE:
		if rhs == nil {
			break
		}
		rhs = ast.Unparen(rhs)
		if tv, ok := l.info.Types[rhs]; ok && (tv.Value != nil || tv.IsNil()) {
			return // the same constant from every element
		}
		switch r := rhs.(type) {
		case *ast.BinaryExpr:
			// x = x || cond, x = x && cond
			if (r.Op == token.LOR || r.Op == token.LAND) && (same(r.X, lhs) || same(r.Y, lhs)) {
				return
			}
		case *ast.CallExpr:
			switch l.builtin(r) {
			case "append":
				if len(r.Args) > 0 && same(r.Args[0], lhs) {
					l.appended = append(l.appended, lhs)
					return
				}
			case "max", "min":
				for _, a := range r.Args {
					if same(a, lhs) {
						return
					}
				}
			}
		}
	}
	l.fail("assigns %s", name)
}

// isMinMax reports whether s is `if a < b { b = a }` (any comparison):
// a running minimum or maximum, the same for every order.
func (l *loop) isMinMax(s *ast.IfStmt) bool {
	cond, ok := ast.Unparen(s.Cond).(*ast.BinaryExpr)
	if !ok || s.Else != nil || len(s.Body.List) != 1 {
		return false
	}
	switch cond.Op {
	case token.LSS, token.GTR, token.LEQ, token.GEQ:
	default:
		return false
	}
	as, ok := s.Body.List[0].(*ast.AssignStmt)
	if !ok || as.Tok != token.ASSIGN || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
		return false
	}
	if !isOrdered(l.info.TypeOf(as.Lhs[0])) {
		return false
	}
	return (same(as.Lhs[0], cond.X) && same(as.Rhs[0], cond.Y)) ||
		(same(as.Lhs[0], cond.Y) && same(as.Rhs[0], cond.X))
}

// effect checks a call made as a statement.
func (l *loop) effect(x ast.Expr) {
	call, ok := ast.Unparen(x).(*ast.CallExpr)
	if !ok {
		return // a receive or another expression without an order
	}
	switch l.builtin(call) {
	case "delete", "panic", "clear":
		return
	}
	// Sorting a value of this iteration changes nothing outside it.
	// Every other call is taken to write somewhere: the check does not
	// read the callee.
	callee := ast.Unparen(call.Fun)
	if sortName.MatchString(types.ExprString(callee)) && len(call.Args) > 0 && l.perIteration(call.Args[0]) {
		return
	}
	l.fail("calls %s for its effect", types.ExprString(callee))
}

// perIteration reports whether x names a value that belongs to one
// iteration: a variable declared inside the loop (the key and the
// element included), something reached through one, or the element of
// the ranged map at the loop's key.
func (l *loop) perIteration(x ast.Expr) bool {
	for {
		switch e := ast.Unparen(x).(type) {
		case *ast.Ident:
			return l.local(l.info.ObjectOf(e))
		case *ast.SelectorExpr:
			x = e.X
		case *ast.StarExpr:
			x = e.X
		case *ast.UnaryExpr:
			x = e.X
		case *ast.SliceExpr:
			x = e.X
		case *ast.IndexExpr:
			if key, ok := l.rs.Key.(*ast.Ident); ok && same(e.X, l.rs.X) && same(e.Index, key) {
				return true
			}
			x = e.X
		default:
			return false
		}
	}
}

func (l *loop) local(obj types.Object) bool {
	return obj != nil && obj.Pos() >= l.rs.Pos() && obj.Pos() < l.rs.End()
}

// usesLocal reports whether x mentions a variable declared in the loop.
func (l *loop) usesLocal(x ast.Expr) bool {
	found := false
	ast.Inspect(x, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if _, isVar := l.info.ObjectOf(id).(*types.Var); isVar && l.local(l.info.ObjectOf(id)) {
				found = true
			}
		}
		return !found
	})
	return found
}

// sortedAfter reports whether the enclosing function, after the loop,
// passes s to a function whose name says it sorts.
func (l *loop) sortedAfter(s ast.Expr) bool {
	if l.perIteration(s) {
		return true
	}
	found := false
	ast.Inspect(l.fn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || found || call.Pos() < l.rs.End() {
			return !found
		}
		var name string
		switch f := ast.Unparen(call.Fun).(type) {
		case *ast.Ident:
			name = f.Name
		case *ast.SelectorExpr:
			name = types.ExprString(f)
		case *ast.IndexExpr: // explicit instantiation
			name = types.ExprString(f.X)
		}
		if !sortName.MatchString(name) {
			return true
		}
		for _, a := range call.Args {
			if same(a, s) {
				found = true
			}
		}
		return !found
	})
	return found
}

// writers reports calls, wherever they stand in the body, that are
// handed a writer living longer than one iteration: `_, err :=
// fmt.Fprintln(w, k)` is no statement call, and writes in map order.
func (l *loop) writers() {
	ast.Inspect(l.rs.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || l.why != "" {
			return l.why == ""
		}
		operands := call.Args
		if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
			if s := l.info.Selections[sel]; s != nil && s.Kind() == types.MethodVal {
				operands = append([]ast.Expr{sel.X}, operands...)
			}
		}
		for _, x := range operands {
			if isWriter(l.info.TypeOf(x)) && !l.perIteration(x) {
				l.fail("writes to %s", types.ExprString(ast.Unparen(x)))
			}
		}
		return true
	})
}

// isWriter reports whether t, or a pointer to it, has a Write method
// (io.Writer, strings.Builder, bytes.Buffer, hash.Hash, …).
func isWriter(t types.Type) bool {
	if t == nil {
		return false
	}
	if _, ok := t.Underlying().(*types.Pointer); !ok {
		if _, ok := t.Underlying().(*types.Interface); !ok {
			t = types.NewPointer(t)
		}
	}
	obj, _, _ := types.LookupFieldOrMethod(t, false, nil, "Write")
	_, ok := obj.(*types.Func)
	return ok
}

// builtin returns the name of the builtin function call calls, or "".
func (l *loop) builtin(call *ast.CallExpr) string {
	if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok {
		if b, ok := l.info.Uses[id].(*types.Builtin); ok {
			return b.Name()
		}
	}
	return ""
}

func same(a, b ast.Expr) bool {
	return types.ExprString(ast.Unparen(a)) == types.ExprString(ast.Unparen(b))
}

func isMap(t types.Type) bool {
	if t == nil {
		return false
	}
	_, ok := t.Underlying().(*types.Map)
	return ok
}

func isInteger(t types.Type) bool {
	if t == nil {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsInteger != 0
}

func isOrdered(t types.Type) bool {
	if t == nil {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsOrdered != 0
}
