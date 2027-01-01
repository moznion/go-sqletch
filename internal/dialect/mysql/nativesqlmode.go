package mysql

import (
	"strings"

	"github.com/pingcap/tidb/pkg/parser/ast"

	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/runtime"
)

// savedModes holds the ASCII-lowered names of the user variables that a schema
// uses for one thing only: every assignment to one, anywhere in the inputs, is
// `@v = @@sql_mode`, the way a dump saves the mode it restores later.
//
// Whatever runs before a restore, such a variable is then NULL, which the
// server refuses as a sql_mode, or a mode the session had. So the order of the
// statements, and whether the server skips one in a version-gated comment,
// decide nothing, and no value is followed.
type savedModes map[string]bool

func findSavedModes(stmts []ast.StmtNode) savedModes {
	saved := savedModes{}
	assign := func(name string, save bool) {
		name = dialect.ASCIILower(name)
		if before, seen := saved[name]; seen {
			save = save && before
		}
		saved[name] = save
	}
	for _, stmt := range stmts {
		s, ok := stmt.(*ast.SetStmt)
		if !ok {
			continue
		}
		for _, v := range s.Variables {
			// SET NAMES arrives as an assignment to SetNAMES: that only
			// takes a name away.
			if !v.IsSystem {
				assign(v.Name, isSystemSQLMode(v.Value))
			}
		}
		nested := nestedAssignments{}
		s.Accept(&nested)
		for _, name := range nested.names {
			assign(name, false)
		}
	}
	for name := range saved {
		// The server compares the names by a collation, in which a letter
		// outside ASCII can equal one inside: no name is certain then.
		if !isASCII(name) {
			return nil
		}
	}
	return saved
}

// keepsParse reports whether sql_mode certainly has no mode of
// runtime.MySQLParseModes after a SET statement. The builder parses every
// statement under the default sql_mode, and a server with such a mode reads the
// statements after the SET differently.
//
// The accepted values are a closed list: a constant without such a mode, the
// session's or the server's own sql_mode, and a saved one.
func (saved savedModes) keepsParse(s *ast.SetStmt) bool {
	for _, v := range s.Variables {
		// GLOBAL too: DEFAULT and @@GLOBAL.sql_mode read it later.
		if v.IsSystem && dialect.ASCIILower(v.Name) == "sql_mode" &&
			!isConstantMode(v.Value) && !isSystemSQLMode(v.Value) && !saved.restores(v.Value) {
			return false
		}
	}
	return true
}

// restores reports `@v`, or `IFNULL(@v, 'constant')` as some tools write it.
func (saved savedModes) restores(e ast.ExprNode) bool {
	if f, ok := e.(*ast.FuncCallExpr); ok {
		if f.Schema.O != "" || dialect.ASCIILower(f.FnName.O) != "ifnull" || len(f.Args) != 2 || !isConstantMode(f.Args[1]) {
			return false
		}
		e = f.Args[0]
	}
	v, ok := e.(*ast.VariableExpr)
	return ok && !v.IsSystem && v.Value == nil && saved[dialect.ASCIILower(v.Name)]
}

func isSystemSQLMode(e ast.ExprNode) bool {
	v, ok := e.(*ast.VariableExpr)
	return ok && v.IsSystem && v.Value == nil && dialect.ASCIILower(v.Name) == "sql_mode"
}

// isConstantMode reports DEFAULT, 0, and a name or string that has no mode
// changing the parse.
func isConstantMode(e ast.ExprNode) bool {
	switch v := e.(type) {
	case *ast.DefaultExpr:
		return true
	case *ast.ColumnNameExpr: // SET sql_mode = ansi
		return v.Name.Table.O == "" && keepingModes(v.Name.Name.O)
	case ast.ValueExpr:
		switch value := v.GetValue().(type) {
		case string:
			return keepingModes(value)
		case int64:
			return value == 0
		case uint64:
			return value == 0
		}
	}
	return false
}

func keepingModes(value string) bool {
	if !isASCII(value) { // can equal an ASCII name in the server's collation
		return false
	}
	for _, mode := range strings.Split(dialect.ASCIIUpper(value), ",") {
		// The server ignores trailing spaces. ANSI has four of the modes.
		mode = strings.TrimRight(mode, " ")
		if mode == "ANSI" || len(runtime.MySQLParseModesIn(mode)) > 0 {
			return false
		}
	}
	return true
}

func isASCII(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r >= 0x80 })
}

// nestedAssignments collects the variables that := assigns in an expression.
type nestedAssignments struct{ names []string }

func (v *nestedAssignments) Enter(n ast.Node) (ast.Node, bool) {
	if e, ok := n.(*ast.VariableExpr); ok && !e.IsSystem && e.Value != nil {
		v.names = append(v.names, e.Name)
	}
	return n, false
}

func (v *nestedAssignments) Leave(n ast.Node) (ast.Node, bool) { return n, true }
