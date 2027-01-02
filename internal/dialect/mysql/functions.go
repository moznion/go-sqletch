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

// specialForms are the functions in functionArity whose own syntax the
// parser turns into another number of arguments than the text has
// (`TRIM(BOTH 'x' FROM s)`, `ADDDATE(d, 1)`), so the number is not
// checked.
var specialForms = map[string]bool{"trim": true, "adddate": true, "subdate": true, "weight_string": true}

// keywordCalls are the names that the parser gives to a syntax of its
// own (`DATE '2020-01-01'`, `x MEMBER OF (…)`, `EXTRACT(YEAR FROM d)`).
// No plain argument list follows them in a statement that the server
// takes, so functionArity does not have them.
var keywordCalls = map[string]bool{
	ast.CharFunc: true, ast.Convert: true, ast.DateAdd: true, ast.DateLiteral: true, ast.DateSub: true, ast.Extract: true,
	ast.GetFormat: true, ast.InsertFunc: true, ast.JSONMemberOf: true, ast.Position: true, ast.TimeLiteral: true,
	ast.TimestampAdd: true, ast.TimestampDiff: true, ast.TimestampLiteral: true,
}

// checkCall holds a function call to what the server's prepare checks:
// the function exists and takes that number of arguments. The schema
// inputs of the native backend cannot create a function, so a name that
// is no built-in one is unknown to it. It is refused (SQLETCH214) and
// not reported as the server's error: a loadable function, or a built-in
// one of another server version, can have it.
func checkCall(call *ast.FuncCallExpr) error {
	name := dialect.ASCIILower(call.FnName.O) // never TiDB's FnName.L: see builtinCall
	pos := call.OriginTextPosition()
	mask, known := functionArity[name]
	if call.Schema.O != "" || !known && !keywordCalls[name] {
		written := call.FnName.O
		if call.Schema.O != "" {
			written = call.Schema.O + "." + written
		}
		return &dialect.NativeUnsupportedError{Pos: pos,
			Construct: fmt.Sprintf("the function %q (no built-in function of MySQL 8.4)", written),
			Hint:      "correct the name, or switch to database.oracle: \"server\" for a stored or loadable function"}
	}
	if !known || specialForms[name] {
		return nil
	}
	n := len(call.Args)
	if n >= probedArity {
		n = probedArity - 2 + (n-probedArity)%2
	}
	if mask&(1<<n) == 0 {
		return &dialect.OracleError{Pos: pos,
			Msg: fmt.Sprintf("incorrect parameter count in the call to function %q (%d)", name, len(call.Args))}
	}
	return nil
}

// checkAggregate refuses the aggregates that only TiDB has. The grammar
// fixes the arguments of the others.
func checkAggregate(call *ast.AggregateFuncExpr) error {
	name := dialect.ASCIILower(call.F)
	if _, known := functionArity[name]; known {
		return nil
	}
	return &dialect.NativeUnsupportedError{Pos: call.OriginTextPosition(),
		Construct: fmt.Sprintf("the aggregate %q (no aggregate of MySQL 8.4)", name),
		Hint:      "use an aggregate of MySQL"}
}
