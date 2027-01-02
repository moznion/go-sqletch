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
	"maps"
	"slices"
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

// The standard library's functions and methods that sort their argument
// in place. The other names of these packages do not: sort.Search…,
// slices.IsSorted, slices.Sorted (which returns a new slice).
var (
	sortPkgSorters   = map[string]bool{"Strings": true, "Ints": true, "Float64s": true, "Slice": true, "SliceStable": true, "Sort": true, "Stable": true}
	slicesPkgSorters = map[string]bool{"Sort": true, "SortFunc": true, "SortStableFunc": true}
)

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
	// alone: nothing but white space stands before the comment on its
	// line. Only such a mark belongs to the loop on the next line; a
	// mark behind code belongs to that code.
	alone bool
}

func checkFile(pass *analysis.Pass, file *ast.File) {
	// The file as it is on disk: a //line directive renames positions,
	// not the file to read.
	src, _ := pass.ReadFile(pass.Fset.File(file.Pos()).Name())
	marks := map[int]*markAt{} // by line
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			rest, ok := strings.CutPrefix(c.Text, mark)
			if !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t') {
				continue
			}
			at := pass.Fset.Position(c.Pos())
			marks[at.Line] = &markAt{pos: c.Pos(), reason: strings.TrimSpace(rest), alone: aloneOnLine(src, at.Offset)}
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
			// The mark at the end of the `for` line, or alone on the
			// line above it.
			m := marks[line]
			if m != nil && m.pos < n.Pos() {
				m = nil
			}
			if above := marks[line-1]; m == nil && above != nil && above.alone {
				m = above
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

// aloneOnLine reports whether only white space stands between the start
// of the line and offset. Without the source it answers no.
func aloneOnLine(src []byte, offset int) bool {
	if offset > len(src) || src == nil {
		return false
	}
	for i := offset - 1; i >= 0 && src[i] != '\n'; i-- {
		if src[i] != ' ' && src[i] != '\t' && src[i] != '\r' {
			return false
		}
	}
	return true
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
	return ok && isFunc(info, call.Fun, "maps", "Keys", "Values", "All")
}

// isFunc reports whether fun names one of the package's functions.
func isFunc(info *types.Info, fun ast.Expr, pkg string, names ...string) bool {
	fun = ast.Unparen(fun)
	switch f := fun.(type) { // explicit instantiation
	case *ast.IndexExpr:
		fun = ast.Unparen(f.X)
	case *ast.IndexListExpr:
		fun = ast.Unparen(f.X)
	}
	var id *ast.Ident
	switch f := fun.(type) {
	case *ast.Ident: // import . "maps"
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	default:
		return false
	}
	fn, ok := info.Uses[id].(*types.Func)
	return ok && fn.Pkg() != nil && fn.Pkg().Path() == pkg && slices.Contains(names, fn.Name())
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
	// aliases are the variables of the loop that name a value living
	// outside it: `p := h` for a pointer, map, slice or interface h of
	// the function. A write through one leaves the iteration.
	aliases map[types.Object]bool
	// entries holds the variables of the loop that are given the entry of
	// another map at the loop's key (holdsEntry).
	entries map[types.Object]bool
	// asked holds the maps that the running question of sharesEntries has
	// reached.
	asked map[string]bool
	// entryCopies are the variables of the loop that hold what an entry
	// of a map held, with the names of that map: `prev := out[x]`, and every
	// variable assigned from an expression that reads one. A value built
	// from one accumulates into the entry like a value that reads the
	// entry itself.
	entryCopies map[types.Object]map[string]bool
	// given holds, per variable of the function, what it is given anywhere:
	// the path (`dst := out`, `x := v`), or nil for anything else. names
	// follows it.
	given map[types.Object][]ast.Expr
	// keyState caches keyUnchanged: 0 unknown, 1 unchanged, 2 changed.
	keyState int
}

// check returns why the loop's result can depend on the order, or "".
func (l *loop) check() string {
	l.findGiven() // names, which findAliases asks, reads it
	l.findAliases()
	l.findEntryCopies()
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
	if id, ok := lhs.(*ast.Ident); ok && l.local(l.info.ObjectOf(id)) {
		return // the variable itself, whatever it names
	}
	if l.perIteration(lhs) {
		return
	}
	if ix, ok := lhs.(*ast.IndexExpr); ok && isMap(l.info.TypeOf(ix.X)) {
		// At the loop's own key every element writes an entry of its
		// own. At another key several elements can meet: a value that
		// does not read the entry replaces it (the last one wins, a
		// limit README.md names), one that reads it is judged like any
		// other accumulation below.
		plain := tok == token.ASSIGN || tok == token.DEFINE
		if l.isLoopKey(ix.Index) || plain && (rhs == nil || !l.readsEntry(rhs, ix)) {
			return
		}
		if call, ok := ast.Unparen(rhs).(*ast.CallExpr); ok && l.builtin(call) == "append" && len(call.Args) > 0 && l.readsEntry(call.Args[0], ix) {
			l.fail("appends to the map element %s, which several elements can share", types.ExprString(lhs))
			return
		}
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
	if sorted := l.sorted(call); len(sorted) > 0 && l.perIteration(sorted[0]) {
		return
	}
	l.fail("calls %s for its effect", types.ExprString(callee))
}

// perIteration reports whether x names a value that belongs to one
// iteration: a variable declared inside the loop (the key and the
// element included), something reached through one, or the element of
// the ranged map at the loop's key, unless the body puts a value from
// outside there. A part of the entry of another map at that key is one
// too, but not what a field or an element of the entry refers to
// (recs[k].parent.children): several entries can share it.
func (l *loop) perIteration(x ast.Expr) bool {
	whole := unwrapped(x)
	behind := false // x goes on behind a reference below the entry
	for {
		part := ast.Unparen(x)
		switch part.(type) {
		case *ast.SelectorExpr, *ast.IndexExpr:
			if _, root := l.entry(part); !root {
				behind = behind || part != whole && isReference(l.info.TypeOf(part))
			}
		}
		switch e := part.(type) {
		case *ast.Ident:
			obj := l.info.ObjectOf(e)
			return l.local(obj) && !l.aliases[obj] && !(behind && l.entries[obj])
		case *ast.SelectorExpr:
			x = e.X
		case *ast.StarExpr:
			x = e.X
		case *ast.UnaryExpr:
			x = e.X
		case *ast.SliceExpr:
			x = e.X
		case *ast.TypeAssertExpr:
			x = e.X
		case *ast.IndexExpr:
			if same(e.X, l.rs.X) && l.isLoopKey(e.Index) {
				return !l.sharesEntries(e.X)
			}
			if _, ok := l.entry(e); ok && part != whole {
				return !behind && !l.sharesEntries(e.X)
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

// sorts reports whether fun is taken as sorting its argument in place:
// one of the standard library's sorters, or a function or method of
// another package whose own name starts with "sort" (sortNames,
// diagnostics.Sort). The check does not read the callee.
func (l *loop) sorts(fun ast.Expr) bool {
	fun = ast.Unparen(fun)
	switch f := fun.(type) { // explicit instantiation
	case *ast.IndexExpr:
		fun = ast.Unparen(f.X)
	case *ast.IndexListExpr:
		fun = ast.Unparen(f.X)
	}
	var id *ast.Ident
	switch f := fun.(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	default:
		return false
	}
	if fn, ok := l.info.Uses[id].(*types.Func); ok && fn.Pkg() != nil {
		switch fn.Pkg().Path() {
		case "sort":
			return sortPkgSorters[fn.Name()]
		case "slices":
			return slicesPkgSorters[fn.Name()]
		}
	}
	return strings.HasPrefix(id.Name, "sort") || strings.HasPrefix(id.Name, "Sort")
}

// sorted returns what a call that sorts (see sorts) is handed: its
// arguments, or the receiver of a method that has none and returns
// nothing (keys.Sort(); keys.Sorted() returns a copy).
// sort.StringSlice(keys) and sort.Reverse(…) stand for the slice in them.
func (l *loop) sorted(call *ast.CallExpr) []ast.Expr {
	if !l.sorts(call.Fun) {
		return nil
	}
	operands := slices.Clone(call.Args)
	if len(operands) == 0 {
		if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
			if m := l.info.Selections[sel]; m != nil && m.Kind() == types.MethodVal && l.info.Types[call].IsVoid() {
				operands = append(operands, sel.X)
			}
		}
	}
	for i := range operands {
		operands[i] = l.sliceBehind(operands[i])
	}
	return operands
}

// sliceBehind looks through sort.Reverse and through conversions that
// keep the elements where they are: from one slice type to another.
func (l *loop) sliceBehind(x ast.Expr) ast.Expr {
	for {
		x = ast.Unparen(x)
		call, ok := x.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return x
		}
		converts := l.info.Types[call.Fun].IsType() &&
			isValue[*types.Slice](l.info.TypeOf(call)) && isValue[*types.Slice](l.info.TypeOf(call.Args[0]))
		if !converts && !isFunc(l.info, call.Fun, "sort", "Reverse") {
			return x
		}
		x = call.Args[0]
	}
}

// isLoopKey reports whether x is the key variable of the loop and
// still holds the map's key (keyUnchanged). A range over maps.Values has
// none: two elements can have one value.
func (l *loop) isLoopKey(x ast.Expr) bool {
	if call, ok := ast.Unparen(l.rs.X).(*ast.CallExpr); ok && isFunc(l.info, call.Fun, "maps", "Values") {
		return false
	}
	key, ok := l.rs.Key.(*ast.Ident)
	id, ok2 := ast.Unparen(x).(*ast.Ident)
	if !ok || !ok2 {
		return false
	}
	obj := l.info.ObjectOf(key)
	return obj != nil && obj == l.info.ObjectOf(id) && l.keyUnchanged(obj)
}

// keyUnchanged reports whether the body leaves the key's value alone:
// no assignment (=, op=, ++, --) to the variable or to a part of its
// value (a field, an array element), no nested range that assigns one,
// no address taken, also not by slicing an array or by calling a method
// with a pointer receiver. A key the body rewrites (`k = normalize(k)`,
// `k.ID = 0`) can be the same for two elements.
func (l *loop) keyUnchanged(key types.Object) bool {
	if l.keyState != 0 {
		return l.keyState == 1
	}
	// is: e is the key variable or a part of the value it holds. What a
	// pointer in the key points to is no part of the key.
	var is func(e ast.Expr) bool
	is = func(e ast.Expr) bool {
		switch p := ast.Unparen(e).(type) {
		case *ast.Ident:
			return l.info.ObjectOf(p) == key
		case *ast.SelectorExpr:
			return isValue[*types.Struct](l.info.TypeOf(p.X)) && is(p.X)
		case *ast.IndexExpr:
			return isValue[*types.Array](l.info.TypeOf(p.X)) && is(p.X)
		}
		return false
	}
	changed := false
	ast.Inspect(l.rs.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			changed = changed || slices.ContainsFunc(n.Lhs, is)
		case *ast.IncDecStmt:
			changed = changed || is(n.X)
		case *ast.RangeStmt:
			changed = changed || n.Tok == token.ASSIGN && (n.Key != nil && is(n.Key) || n.Value != nil && is(n.Value))
		case *ast.UnaryExpr:
			changed = changed || n.Op == token.AND && is(n.X)
		case *ast.SelectorExpr:
			// k.Sort() of a method on *T is (&k).Sort().
			if m := l.info.Selections[n]; m != nil && m.Kind() == types.MethodVal {
				recv := m.Obj().(*types.Func).Signature().Recv()
				changed = changed || isValue[*types.Pointer](recv.Type()) && !isValue[*types.Pointer](l.info.TypeOf(n.X)) && is(n.X)
			}
		case *ast.SliceExpr:
			// k[:] of an array is &k.
			changed = changed || isValue[*types.Array](l.info.TypeOf(n.X)) && is(n.X)
		}
		return !changed
	})
	l.keyState = 1
	if changed {
		l.keyState = 2
	}
	return !changed
}

// findGiven collects what each variable of the function is given:
// `dst := out`, `var dst = s.out`, `x = v`, `dst, ok := all[k]`. A value
// that a call returns is taken as another one.
func (l *loop) findGiven() {
	l.given = map[types.Object][]ast.Expr{}
	bind := func(lhs, rhs ast.Expr) {
		id, ok := ast.Unparen(lhs).(*ast.Ident)
		if !ok {
			return
		}
		if obj := l.info.ObjectOf(id); obj != nil {
			l.given[obj] = append(l.given[obj], l.path(rhs))
		}
	}
	root := ast.Node(l.rs.Body)
	if l.fn != nil {
		root = l.fn
	}
	ast.Inspect(root, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				switch {
				case len(n.Lhs) == len(n.Rhs):
					bind(lhs, n.Rhs[i])
				case i == 0:
					bind(lhs, n.Rhs[0])
				default:
					bind(lhs, nil)
				}
			}
		case *ast.ValueSpec:
			for i, name := range n.Names {
				switch {
				case len(n.Names) == len(n.Values):
					bind(name, n.Values[i])
				case len(n.Values) == 1 && i == 0:
					bind(name, n.Values[0])
				case len(n.Values) == 1:
					bind(name, nil)
				}
			}
		case *ast.IncDecStmt:
			bind(n.X, nil)
		case *ast.RangeStmt:
			if n.Key != nil {
				bind(n.Key, nil)
			}
			if n.Value != nil {
				bind(n.Value, nil)
			}
		case *ast.UnaryExpr:
			// Through its address the variable can be given anything.
			if n.Op == token.AND {
				bind(n.X, nil)
			}
		}
		return true
	})
}

// path returns x when it is one that names follows, and nil otherwise.
func (l *loop) path(x ast.Expr) ast.Expr {
	if x == nil {
		return nil
	}
	switch p := ast.Unparen(x).(type) {
	case *ast.Ident:
		if _, ok := l.info.ObjectOf(p).(*types.Nil); !ok {
			return p
		}
	case *ast.SelectorExpr, *ast.IndexExpr, *ast.BasicLit, *ast.StarExpr, *ast.TypeAssertExpr:
		return p
	case *ast.UnaryExpr:
		if p.Op == token.AND {
			return p
		}
	}
	return nil
}

// maxNames bounds the names of one path, and maxSteps the work to find
// them: every variable in it multiplies both. A set that is cut off has
// the name unknown, which shares a name with every set.
const (
	maxNames = 64
	maxSteps = 4096
	unknown  = "?"
)

// names returns every path whose value x can be, with each variable in it
// also replaced by what it was given. Two paths can name one value when
// they share a name. A variable that is given two maps in turn shares one
// with each of them, and the two maps share none.
func (l *loop) names(x ast.Expr) map[string]bool {
	steps := maxSteps
	return l.namesBelow(x, map[types.Object]bool{}, &steps)
}

func (l *loop) namesBelow(x ast.Expr, open map[types.Object]bool, steps *int) map[string]bool {
	if *steps--; *steps < 0 {
		return map[string]bool{unknown: true}
	}
	all := map[string]bool{}
	add := func(name string) {
		if len(all) >= maxNames {
			name = unknown
		}
		all[name] = true
	}
	switch p := ast.Unparen(x).(type) {
	case *ast.Ident:
		obj := l.info.ObjectOf(p)
		if obj == nil {
			add(p.Name)
			break
		}
		add(fmt.Sprintf("%s@%d", p.Name, obj.Pos()))
		given := l.given[obj]
		if open[obj] {
			break
		}
		open[obj] = true
		for _, g := range given {
			if g != nil {
				for _, name := range sortedNames(l.namesBelow(g, open, steps)) {
					add(name)
				}
			}
		}
		delete(open, obj)
	case *ast.SelectorExpr:
		if l.isPackageVar(p) {
			add(types.ExprString(p))
			break
		}
		for _, name := range sortedNames(l.namesBelow(p.X, open, steps)) {
			add(below(name, "."+p.Sel.Name))
		}
	case *ast.IndexExpr:
		index := sortedNames(l.namesBelow(p.Index, open, steps))
		for _, name := range sortedNames(l.namesBelow(p.X, open, steps)) {
			for _, i := range index {
				if i == unknown {
					name = unknown
				}
				add(below(name, "["+i+"]"))
			}
		}
	case *ast.StarExpr: // a pointer and what it points to count as one
		return l.namesBelow(p.X, open, steps)
	case *ast.TypeAssertExpr:
		return l.namesBelow(p.X, open, steps)
	case *ast.UnaryExpr:
		if p.Op == token.AND {
			return l.namesBelow(p.X, open, steps)
		}
		add(types.ExprString(p))
	default:
		add(types.ExprString(x))
	}
	return all
}

// below is the name of a part of what name names.
func below(name, part string) string {
	if name == unknown {
		return unknown
	}
	return name + part
}

func sortedNames(set map[string]bool) []string { return slices.Sorted(maps.Keys(set)) }

// isPackageVar reports whether x is a variable of another package
// (os.Stdout).
func (l *loop) isPackageVar(x *ast.SelectorExpr) bool {
	id, ok := ast.Unparen(x.X).(*ast.Ident)
	if !ok {
		return false
	}
	_, isPkg := l.info.ObjectOf(id).(*types.PkgName)
	_, isVar := l.info.ObjectOf(x.Sel).(*types.Var)
	return isPkg && isVar
}

func shareName(a, b map[string]bool) bool {
	if len(a) > 0 && b[unknown] || len(b) > 0 && a[unknown] {
		return true
	}
	for name := range a {
		if b[name] {
			return true
		}
	}
	return false
}

// findEntryCopies collects the variables of the loop whose value comes
// from an entry of a map: assigned from an expression that reads `m[…]`
// or another such variable.
func (l *loop) findEntryCopies() {
	l.entryCopies = map[types.Object]map[string]bool{}
	add := func(obj types.Object, names map[string]bool) bool {
		set := l.entryCopies[obj]
		if set == nil {
			set = map[string]bool{}
			l.entryCopies[obj] = set
		}
		before := len(set)
		maps.Copy(set, names)
		return len(set) > before
	}
	bind := func(lhs, rhs ast.Expr) bool {
		id, ok := ast.Unparen(lhs).(*ast.Ident)
		if !ok {
			return false
		}
		obj := l.info.ObjectOf(id)
		if !l.local(obj) {
			return false
		}
		changed := false
		ast.Inspect(rhs, func(n ast.Node) bool {
			switch e := n.(type) {
			case *ast.IndexExpr:
				if isMap(l.info.TypeOf(e.X)) {
					changed = add(obj, l.names(e.X)) || changed
				}
			case *ast.Ident:
				if src := l.entryCopies[l.info.ObjectOf(e)]; len(src) > 0 {
					changed = add(obj, src) || changed
				}
			}
			return true
		})
		return changed
	}
	for changed := true; changed; {
		changed = false
		ast.Inspect(l.rs.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				switch {
				case len(n.Lhs) == len(n.Rhs):
					for i := range n.Lhs {
						changed = bind(n.Lhs[i], n.Rhs[i]) || changed
					}
				case len(n.Rhs) == 1:
					for _, lhs := range n.Lhs {
						changed = bind(lhs, n.Rhs[0]) || changed
					}
				}
			case *ast.ValueSpec:
				switch {
				case len(n.Names) == len(n.Values):
					for i := range n.Names {
						changed = bind(n.Names[i], n.Values[i]) || changed
					}
				case len(n.Values) == 1:
					for _, name := range n.Names {
						changed = bind(name, n.Values[0]) || changed
					}
				}
			}
			return true
		})
	}
}

// readsEntry reports whether the value x is built from what the map of
// target holds: it reads the entry itself, also under another name of
// the map or of the index, or a variable of the loop that was given an
// entry of that map.
func (l *loop) readsEntry(x ast.Expr, target *ast.IndexExpr) bool {
	names, index := l.names(target.X), l.names(target.Index)
	found := false
	ast.Inspect(x, func(n ast.Node) bool {
		switch e := n.(type) {
		case *ast.Ident:
			found = found || shareName(l.entryCopies[l.info.ObjectOf(e)], names)
		case *ast.IndexExpr:
			found = found || same(e, target) ||
				isMap(l.info.TypeOf(e.X)) && shareName(l.names(e.X), names) &&
					(same(e.Index, target.Index) || shareName(l.names(e.Index), index))
		case ast.Expr:
			found = found || same(e, target)
		}
		return !found
	})
	return found
}

// holdsEntry reports whether x is the entry at the loop's key of a map
// other than the ranged one, or a variable that was given such an entry.
func (l *loop) holdsEntry(x ast.Expr) bool {
	if ix, ok := l.entry(x); ok {
		return !same(ix.X, l.rs.X)
	}
	id, ok := unwrapped(x).(*ast.Ident)
	return ok && l.entries[l.info.ObjectOf(id)]
}

// findAliases collects the variables of the loop that are given a
// reference to a value outside it: by `p := h`, `var p = &x`, or as the
// key or element of a nested range over such a value. A value that a
// call returns is taken as new: the check does not read the callee.
func (l *loop) findAliases() {
	l.aliases = map[types.Object]bool{}
	l.entries = map[types.Object]bool{}
	bind := func(lhs, rhs ast.Expr) (bound bool) {
		id, ok := ast.Unparen(lhs).(*ast.Ident)
		if !ok || rhs == nil {
			return false
		}
		obj := l.info.ObjectOf(id)
		if l.local(obj) && !l.entries[obj] && l.holdsEntry(rhs) {
			l.entries[obj] = true
			bound = true
		}
		if !l.local(obj) || l.aliases[obj] || !isReference(obj.Type()) || !l.outside(rhs) {
			return bound
		}
		l.aliases[obj] = true
		return true
	}
	for changed := true; changed; {
		changed = false
		ast.Inspect(l.rs.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				switch {
				case len(n.Lhs) == len(n.Rhs):
					for i := range n.Lhs {
						changed = bind(n.Lhs[i], n.Rhs[i]) || changed
					}
				case len(n.Lhs) == 2 && len(n.Rhs) == 1:
					// p, ok := x.(T) and p, ok := m[k]: a call's two
					// results are no path and bind nothing.
					changed = bind(n.Lhs[0], n.Rhs[0]) || changed
				}
			case *ast.ValueSpec:
				switch {
				case len(n.Names) == len(n.Values):
					for i := range n.Names {
						changed = bind(n.Names[i], n.Values[i]) || changed
					}
				case len(n.Names) == 2 && len(n.Values) == 1:
					changed = bind(n.Names[0], n.Values[0]) || changed
				}
			case *ast.RangeStmt:
				if n.Key != nil {
					changed = bind(n.Key, n.X) || changed
				}
				if n.Value != nil {
					changed = bind(n.Value, n.X) || changed
				}
			}
			return true
		})
	}
}

// unwrapped is x without the type assertions and slicings around it, which
// leave the value the same one.
func unwrapped(x ast.Expr) ast.Expr {
	for {
		switch p := ast.Unparen(x).(type) {
		case *ast.TypeAssertExpr:
			x = p.X
		case *ast.SliceExpr:
			x = p.X
		default:
			return p
		}
	}
}

// entry returns the index expression when x is the entry of a map at the
// loop's own key.
func (l *loop) entry(x ast.Expr) (*ast.IndexExpr, bool) {
	ix, ok := unwrapped(x).(*ast.IndexExpr)
	return ix, ok && isMap(l.info.TypeOf(ix.X)) && l.isLoopKey(ix.Index)
}

// outside reports whether x is a path (a name, a field, an element, an
// address) to a value that does not belong to one iteration. The entry
// of any map at the loop's own key does, unless the body puts a value
// from outside there. What a field of the entry refers to does not:
// several entries can share it.
func (l *loop) outside(x ast.Expr) bool {
	if ix, ok := l.entry(x); ok {
		return l.sharesEntries(ix.X)
	}
	// The address of a part is the part's own; its value can be a reference.
	value := ast.Unparen(x)
	if p, ok := value.(*ast.UnaryExpr); ok && p.Op == token.AND {
		value = nil
		x = p.X
	}
	behind := false // x is, or goes on behind, a reference below the entry
	for e := ast.Unparen(x); ; {
		switch e.(type) {
		case *ast.SelectorExpr, *ast.IndexExpr:
			if _, root := l.entry(e); !root {
				behind = behind || (value != nil || e != ast.Unparen(x)) && isReference(l.info.TypeOf(e))
			}
		}
		switch p := e.(type) {
		case *ast.Ident:
			if _, ok := l.info.ObjectOf(p).(*types.Var); !ok {
				return false // nil, a constant, a function
			}
			if behind && l.entries[l.info.ObjectOf(p)] {
				return true
			}
			return !l.perIteration(x)
		case *ast.SelectorExpr:
			if l.isPackageVar(p) {
				return true
			}
			e = ast.Unparen(p.X)
		case *ast.StarExpr:
			e = ast.Unparen(p.X)
		case *ast.UnaryExpr:
			if p.Op != token.AND {
				return false
			}
			e = ast.Unparen(p.X)
		case *ast.SliceExpr:
			e = ast.Unparen(p.X)
		case *ast.IndexExpr:
			if _, ok := l.entry(p); ok && !same(p.X, l.rs.X) {
				return behind || l.sharesEntries(p.X)
			}
			e = ast.Unparen(p.X)
		case *ast.TypeAssertExpr:
			e = ast.Unparen(p.X)
		default:
			return false
		}
	}
}

// sharesEntries reports whether the body assigns a reference from outside
// the loop to an entry of the map m: `recs[k] = h` gives every entry one h.
// The value can come from the entry of a further map, or of m itself, which
// outside asks about here again: each map is looked at once per question.
func (l *loop) sharesEntries(m ast.Expr) bool {
	if l.asked == nil {
		l.asked = map[string]bool{}
		defer func() { l.asked = nil }()
	}
	name := types.ExprString(m)
	if l.asked[name] {
		return false
	}
	l.asked[name] = true
	names := l.names(m)
	found := false
	ast.Inspect(l.rs.Body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != len(as.Rhs) {
			return !found
		}
		for i, lhs := range as.Lhs {
			ix, ok := ast.Unparen(lhs).(*ast.IndexExpr)
			if !ok || !isMap(l.info.TypeOf(ix.X)) || !isReference(l.info.TypeOf(as.Rhs[i])) || !shareName(l.names(ix.X), names) {
				continue
			}
			found = found || l.outside(as.Rhs[i])
		}
		return !found
	})
	return found
}

// mentions reports whether x reads the expression target.
func mentions(x, target ast.Expr) bool {
	found := false
	ast.Inspect(x, func(n ast.Node) bool {
		if e, ok := n.(ast.Expr); ok && same(e, target) {
			found = true
		}
		return !found
	})
	return found
}

// isReference reports whether a copy of a t still names the same
// value: a pointer, map, slice, channel or interface.
func isReference(t types.Type) bool {
	if t == nil {
		return false
	}
	switch t.Underlying().(type) {
	case *types.Pointer, *types.Map, *types.Slice, *types.Chan, *types.Interface:
		return true
	}
	return false
}

// sortedAfter reports whether the enclosing function, after the loop,
// passes s to a call that sorts (see sorts). Another name of the slice
// (`p := h` in the loop, h.names sorted after it) is not accepted: nothing
// here tells that both still are the same one.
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
		for _, a := range l.sorted(call) {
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

// isValue reports whether t is a T itself, not a pointer to one.
func isValue[T types.Type](t types.Type) bool {
	if t == nil {
		return false
	}
	_, ok := t.Underlying().(T)
	return ok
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
