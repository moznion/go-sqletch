package mysql

import (
	"strings"

	"github.com/pingcap/tidb/pkg/parser/ast"

	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/runtime"
)

// schemaModes follows the SET statements of the schema inputs, which run on
// one session. The builder parses every statement under the default sql_mode,
// and a server with a mode of runtime.MySQLParseModes reads the statements
// after the SET differently, so sql_mode may only get a value that certainly
// has none of them.
type schemaModes struct {
	// saved holds the ASCII-lowered names of the user variables that certainly
	// have such a value: a dump saves sql_mode in one and restores it.
	saved map[string]bool
}

// apply takes the effect of one SET statement and reports whether sql_mode
// certainly keeps the parse of the statements after it.
func (m *schemaModes) apply(s *ast.SetStmt) bool {
	ok := true
	assigned := map[string]bool{}
	// The server evaluates a variable before the statement assigns it.
	for _, v := range s.Variables {
		safe := m.safe(v.Value)
		switch {
		case !v.IsSystem:
			assigned[v.Name] = safe
		case dialect.ASCIILower(v.Name) == "sql_mode":
			// GLOBAL too: DEFAULT and @@GLOBAL.sql_mode read it later.
			ok = ok && safe
		}
	}
	nested := nestedAssignments{}
	s.Accept(&nested)
	for _, name := range nested.names {
		m.assign(name, false)
	}
	for _, v := range s.Variables {
		if !v.IsSystem {
			m.assign(v.Name, assigned[v.Name])
		}
	}
	return ok
}

// assign records a user variable's value. The server compares the names
// without case, by a collation: a name outside ASCII can be any saved one.
func (m *schemaModes) assign(name string, safe bool) {
	for i := range len(name) {
		if name[i] >= 0x80 {
			m.saved = nil
			return
		}
	}
	if m.saved == nil {
		m.saved = map[string]bool{}
	}
	m.saved[dialect.ASCIILower(name)] = safe
}

// safe reports whether an assigned value, taken as a sql_mode, certainly has
// no mode that changes the parse.
func (m *schemaModes) safe(e ast.ExprNode) bool {
	switch v := e.(type) {
	case *ast.DefaultExpr:
		return true
	case *ast.VariableExpr:
		name := dialect.ASCIILower(v.Name)
		if v.Value != nil {
			return false
		}
		return v.IsSystem && name == "sql_mode" || !v.IsSystem && m.saved[name]
	case *ast.FuncCallExpr: // some dumps restore IFNULL(@OLD_SQL_MODE, '')
		return v.Schema.O == "" && dialect.ASCIILower(v.FnName.O) == "ifnull" &&
			len(v.Args) == 2 && m.safe(v.Args[0]) && m.safe(v.Args[1])
	case *ast.ColumnNameExpr: // SET sql_mode = ansi
		return v.Name.Table.O == "" && safeModes(v.Name.Name.O)
	case ast.ValueExpr:
		s, ok := v.GetValue().(string)
		return ok && safeModes(s) || v.GetValue() == int64(0) || v.GetValue() == uint64(0)
	}
	return false
}

func safeModes(value string) bool {
	for _, mode := range strings.Split(dialect.ASCIIUpper(value), ",") {
		// The server ignores trailing spaces. ANSI has four of the modes.
		mode = strings.TrimRight(mode, " ")
		if mode == "ANSI" || len(runtime.MySQLParseModesIn(mode)) > 0 {
			return false
		}
		for i := range len(mode) {
			if mode[i] >= 0x80 { // can equal an ASCII letter in the server's collation
				return false
			}
		}
	}
	return true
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
