package policy

import (
	"fmt"

	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// mergeColumns judges every MERGE table of the catalog (design 14 §11.51).
// The server maps its columns to a member's by position and compares only
// how they are stored, so a conjunct on a column of the MERGE table scopes
// the member's rows only when the member has the same column there, with the
// same type and collation: ENUM('b','a') reads the 'a' of ENUM('a','b') as
// 'b'. The types are compared as the server prints them. The result
// says, per MERGE table, why that is not shown for a member; a table whose
// columns all agree is not in it. Every column counts, not only those the
// predicate names: the predicate is SQL text, and a view between the query
// and the MERGE table can give a column another name.
func mergeColumns(profile dialect.LexerProfile, cat *cache.Catalog, byName map[cache.RelName]*cache.Table) map[cache.RelName]string {
	if !dialect.HasMergeTables(profile) {
		return nil
	}
	fold := dialect.ColumnFold(profile)
	out := map[cache.RelName]string{}
	for _, in := range cat.Inherits { // sorted by child: a stable order
		for _, par := range in.Parents {
			if _, found := out[par]; found {
				continue
			}
			if why := memberColumns(fold, par, in.Child, byName[par], byName[in.Child]); why != "" {
				out[par] = why
			}
		}
	}
	return out
}

// memberColumns says why the columns of MERGE table m and of its member t
// are not shown to be the same at every position, or returns "".
func memberColumns(fold func(string) string, mName, tName cache.RelName, m, t *cache.Table) string {
	if t == nil {
		return fmt.Sprintf("its member \"%s.%s\" is not in the schema snapshot", tName.Schema, tName.Name)
	}
	if m == nil {
		return "it is not in the schema snapshot"
	}
	// The server opens no MERGE table whose member has another number of
	// columns: with none hidden here, equal lengths show all of t's too.
	if m.ColumnsHidden {
		return fmt.Sprintf("the snapshot account may not see every column of %q", mName.Name)
	}
	for i := range max(len(m.Cols), len(t.Cols), 1) {
		// The snapshot leaves out a column the account has no right on.
		if i >= len(m.Cols) || i >= len(t.Cols) || int(m.Cols[i].Att) != i+1 || int(t.Cols[i].Att) != i+1 {
			return fmt.Sprintf("the snapshot does not show column %d of it and of its member %q", i+1, tName.Name)
		}
		if a, b := m.Cols[i].Name, t.Cols[i].Name; fold(a) != fold(b) {
			return fmt.Sprintf("column %d of %q is %q, and that of its member %q is %q", i+1, mName.Name, a, tName.Name, b)
		}
		if a, b := declaredType(m.Cols[i]), declaredType(t.Cols[i]); a != b {
			return fmt.Sprintf("column %d of %q is %s, and that of its member %q is %s", i+1, mName.Name, a, tName.Name, b)
		}
	}
	return ""
}

func declaredType(c cache.Column) string {
	if c.Collation == "" {
		return c.TypeName
	}
	return c.TypeName + " COLLATE " + c.Collation
}

// mergeColumnsRead reports the first MERGE table in mergeColumns whose rows
// relation c, which the policy designates, returns: c itself, or one that
// view c reads. A view of unknown reads may read any of them.
func (rel *CatalogRelations) mergeColumnsRead(c relCandidate) (viewRead, bool) {
	if len(rel.mergeColumns) == 0 {
		return viewRead{}, false
	}
	if why, ok := rel.mergeColumns[c.name]; ok {
		return viewRead{view: c.name.Name, columns: why}, true
	}
	if c.tbl == nil || !c.tbl.IsView {
		return viewRead{}, false
	}
	if !rel.cat.HasViewReads(dialect.ViewReadsVersion(rel.profile)) || c.tbl.ReadsUnknown {
		for _, in := range rel.cat.Inherits {
			for _, par := range in.Parents {
				if why, ok := rel.mergeColumns[par]; ok {
					return viewRead{view: c.name.Name, dep: par.Name, throughView: true, unknown: true, columns: why}, true
				}
			}
		}
	}
	for _, r := range c.tbl.Reads {
		if why, ok := rel.mergeColumns[r]; ok {
			return viewRead{view: c.name.Name, dep: r.Name, throughView: true, columns: why}, true
		}
	}
	return viewRead{}, false
}
