package mysql

import (
	"fmt"

	"github.com/pingcap/tidb/pkg/parser/ast"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// probedArity is how many argument counts a mask of functionArity
// holds: bit n says that the server prepares a call with n arguments.
// probedArity arguments and more are judged by the last two bits, which
// tell a list without a limit from one that takes pairs (json_object).
const probedArity = 17

// How a function may be written besides `name(`. The server looks up a
// stored function when the name is not read as the built-in one: for
// every name that is a keyword when it is quoted, and for some (count,
// now) when anything stands in front of the parenthesis.
const (
	quotedName = 1 << (probedArity + iota) // "`name`("
	spacedName                             // "name ("
	// The aggregates that take an OVER clause, and with DISTINCT.
	windowed         // "name(x) OVER ()"
	windowedDistinct // "name(DISTINCT x) OVER ()"
	distinctArgument // "name(DISTINCT x)"
)

// maxArguments holds the functions that take a list with a limit beyond
// probedArity.
var maxArguments = map[string]int{"grouping": 64}

// specialForms are the functions in functionArity whose own syntax the
// parser turns into another number of arguments than the text has
// (`TRIM(BOTH 'x' FROM s)`, `ADDDATE(d, 1)`), so the number is not
// checked.
var specialForms = map[string]bool{"trim": true, "adddate": true, "subdate": true, "weight_string": true}

// keywordCalls are the names that the parser gives to a syntax of its
// own (`DATE '2020-01-01'`, `x MEMBER OF (…)`, `EXTRACT(YEAR FROM d)`).
// No plain argument list follows them in a statement that the server
// takes, so functionArity does not have them. false marks a name that no
// function of the server has.
var keywordCalls = map[string]bool{
	ast.CharFunc: false, ast.Convert: true, ast.DateAdd: true, ast.DateLiteral: false, ast.DateSub: true, ast.Extract: true,
	ast.GetFormat: true, ast.InsertFunc: false, ast.JSONMemberOf: false, ast.Position: true, ast.TimeLiteral: false,
	ast.TimestampAdd: true, ast.TimestampDiff: true, ast.TimestampLiteral: false,
}

// checkCall holds a function call to what the server's prepare checks:
// the function exists and takes that number of arguments. The schema
// inputs of the native backend cannot create a function, so a name that
// is no built-in one is unknown to it. It is refused (SQLETCH214) and
// not reported as the server's error: a loadable function, or a built-in
// one of another server version, can have it.
func checkCall(call *ast.FuncCallExpr, sql string) error {
	name := dialect.ASCIILower(call.FnName.O) // never TiDB's FnName.L: see builtinCall
	pos := call.OriginTextPosition()
	mask, known := functionArity[name]
	real, keyword := keywordCalls[name]
	form := writtenForm(call.FnName.O, pos, sql)
	stored := false
	switch {
	case known:
		stored = form&(quotedName|spacedName)&^int(mask) != 0
	case keyword:
		// The parser read the keyword's own syntax unless the text has the
		// name as a plain one.
		stored = form&quotedName != 0 || form != 0 && !real
	default:
		stored = true
	}
	if call.Schema.O != "" || stored {
		written := call.FnName.O
		if call.Schema.O != "" {
			written = call.Schema.O + "." + written
		}
		return &dialect.NativeUnsupportedError{Pos: pos,
			Construct: fmt.Sprintf("the call of %q (as written, no built-in function of MySQL 8.4)", written),
			Hint:      "write the name of a built-in function without quotes and directly in front of the parenthesis, or switch to database.oracle: \"server\" for a stored or loadable function"}
	}
	n := len(call.Args)
	limit, limited := maxArguments[name]
	if name == ast.InsertFunc {
		known, name, mask = true, "insert", 1<<4 // the parser takes any number
	}
	if !known || specialForms[name] {
		return nil
	}
	if n >= probedArity {
		n = probedArity - 2 + (n-probedArity)%2
	}
	if mask&(1<<n) == 0 || limited && len(call.Args) > limit {
		return &dialect.OracleError{Pos: pos,
			Msg: fmt.Sprintf("incorrect parameter count in the call to function %q (%d)", name, len(call.Args))}
	}
	return nil
}

// plainCall is the form `name(`; see quotedName.
const plainCall = 1

// writtenForm tells how the statement sql spells the name of the call at
// pos: 0 when the parser made the name up for another syntax.
func writtenForm(name string, pos int, sql string) int {
	if pos < 0 || pos >= len(sql) {
		return 0
	}
	src := []byte(sql)
	tok, err := Profile{}.NextToken(src, pos)
	if err != nil {
		return 0
	}
	form, nameEnd := plainCall, tok.End
	switch {
	case tok.Kind == dialect.KindQuotedIdent && tok.Text == "`"+name+"`":
		form = quotedName
	case tok.Text != name:
		return 0
	}
	for {
		tok, err = Profile{}.NextToken(src, tok.End)
		switch {
		case err != nil || tok.Kind == dialect.KindEOF:
			return 0
		case tok.Kind == dialect.KindLParen:
			if form == plainCall && tok.Start > nameEnd {
				form = spacedName
			}
			return form
		case tok.Kind != dialect.KindWhitespace && tok.Kind != dialect.KindLineComment && tok.Kind != dialect.KindBlockComment:
			return 0
		}
	}
}

// windowFunctions are the functions that need an OVER clause.
var windowFunctions = map[string]bool{
	ast.WindowFuncCumeDist: true, ast.WindowFuncDenseRank: true, ast.WindowFuncFirstValue: true, ast.WindowFuncLag: true,
	ast.WindowFuncLastValue: true, ast.WindowFuncLead: true, ast.WindowFuncNthValue: true, ast.WindowFuncNtile: true,
	ast.WindowFuncPercentRank: true, ast.WindowFuncRank: true, ast.WindowFuncRowNumber: true,
}

// checkAggregate refuses the aggregates that only TiDB has, and a
// spelling that names a stored function on the server. The grammar fixes
// the number of arguments.
func checkAggregate(written string, pos int, sql string) error {
	name := dialect.ASCIILower(written)
	mask, known := functionArity[name]
	if known && writtenForm(written, pos, sql)&(quotedName|spacedName)&^int(mask) == 0 {
		return nil
	}
	return &dialect.NativeUnsupportedError{Pos: pos,
		Construct: fmt.Sprintf("the aggregate %q (as written, no aggregate of MySQL 8.4)", written),
		Hint:      "use an aggregate of MySQL, written directly in front of the parenthesis"}
}

// checkWindowCall is checkAggregate for a call with an OVER clause.
func checkWindowCall(call *ast.WindowFuncExpr, sql string) error {
	name := dialect.ASCIILower(call.Name)
	if windowFunctions[name] {
		return nil
	}
	form, what := uint32(windowed), "window function"
	if call.Distinct {
		form, what = windowedDistinct, "DISTINCT in the window function"
	}
	if mask, known := functionArity[name]; known && mask&form == 0 {
		return &dialect.NativeUnsupportedError{Pos: call.OriginTextPosition(),
			Construct: fmt.Sprintf("the %s %q (MySQL 8.4 does not have it)", what, call.Name),
			Hint:      "aggregate without an OVER clause"}
	}
	return checkAggregate(call.Name, call.OriginTextPosition(), sql)
}
