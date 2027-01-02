package mysql

import (
	"slices"
	"strings"

	"github.com/pingcap/tidb/pkg/parser/ast"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// StaleEntry reports whether a committed oracle entry has the columns of a
// `SELECT *` in the order of a parse tree that turned a right join around
// (joinsInWrittenOrder). A server lists them in the written order, and so does
// the native oracle, so no current Describe writes such an entry; the code
// generated from it scans values into the wrong fields. The caller treats a
// stale entry as a miss. cat is the catalog beside the entry, or nil.
//
// A statement with a NATURAL or USING join has no stale entry: the native
// oracle refuses it, and the server itself can list the right table of a right
// join first there.
func StaleEntry(cat *cache.Catalog, e *cache.OracleEntry) bool {
	if cat == nil || !strings.Contains(dialect.ASCIIUpper(e.RenderedSQL), "RIGHT") {
		return false
	}
	stmts, err := parseSQL(e.RenderedSQL)
	if err != nil || len(stmts) != 1 || joinsInWrittenOrder(e.RenderedSQL, stmts) {
		return false
	}
	s, ok := stmts[0].(*ast.SelectStmt)
	if !ok || s.With != nil || s.From == nil || s.Fields == nil { // a CTE can take a table's name
		return false
	}
	from, ok := writtenJoins(e.RenderedSQL)
	if !ok || mergesColumns(from.TableRefs) {
		return false
	}
	turned, ok1 := starSources(cat, s.Fields.Fields, s.From)
	written, ok2 := starSources(cat, s.Fields.Fields, from)
	return ok1 && ok2 && !slices.Equal(turned, written) &&
		slices.EqualFunc(turned, e.Columns, func(want source, c cache.EntryColumn) bool {
			return want == source{} || want == source{c.SrcRel, c.SrcAtt}
		})
}

// mergesColumns reports a NATURAL or USING join anywhere in a FROM clause.
func mergesColumns(node ast.ResultSetNode) bool {
	switch v := node.(type) {
	case *ast.Join:
		return v.NaturalJoin || len(v.Using) > 0 || mergesColumns(v.Left) || mergesColumns(v.Right)
	case *ast.TableSource:
		return mergesColumns(v.Source)
	}
	return false
}

// source is the table column a result column comes from; the zero value is a
// select item that is no star.
type source struct {
	rel uint32
	att int16
}

// starSources returns the sources of a select list's columns with the stars
// expanded over from, or ok=false when a relation is not in the catalog.
func starSources(cat *cache.Catalog, fields []*ast.SelectField, from *ast.TableRefsClause) ([]source, bool) {
	var rels []dialect.RelRef
	collectJoin(from.TableRefs, dialect.JoinBase, false, &rels)
	var out []source
	for _, f := range fields {
		if f.WildCard == nil {
			out = append(out, source{})
			continue
		}
		for _, rel := range rels {
			if q := f.WildCard.Table.O; q != "" && q != rel.Alias && (rel.Alias != "" || q != rel.Table) {
				continue
			}
			t := cat.Lookup(rel.Table)
			if t == nil || rel.Schema != "" {
				return nil, false
			}
			for _, c := range t.Cols {
				out = append(out, source{t.OID, c.Att})
			}
		}
	}
	return out, true
}
