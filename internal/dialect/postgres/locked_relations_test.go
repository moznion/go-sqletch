package postgres

import (
	"reflect"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
)

func relationRefs(tr dialect.Tree) []dialect.ColRef {
	var out []dialect.ColRef
	for _, cr := range tr.ColumnRefs() {
		if cr.Relation {
			out = append(out, cr)
		}
	}
	return out
}

// ColumnRefs reports the table list of the statement's own locking
// clauses as relation references, located at each name (R3 judges them).
func TestColumnRefs_LockedRelations(t *testing.T) {
	sql := "SELECT u.id FROM users AS u JOIN orgs AS o ON o.id = u.org_id FOR UPDATE OF o, u FOR SHARE OF public.x SKIP LOCKED"
	got := relationRefs(mustParse(t, sql))
	want := []dialect.ColRef{
		{Fields: []string{"o"}, Relation: true, Loc: 76},
		{Fields: []string{"u"}, Relation: true, Loc: 79},
		{Fields: []string{"public", "x"}, Relation: true, Loc: 94},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("relation refs = %+v, want %+v", got, want)
	}
	for _, cr := range got {
		if name := cr.Fields[0]; sql[cr.Loc:cr.Loc+len(name)] != name {
			t.Errorf("Loc %d is not at %q", cr.Loc, name)
		}
	}
}

// A locking clause without a table list names no relation, and one in a
// subquery names only that subquery's relations.
func TestColumnRefs_LockedRelations_None(t *testing.T) {
	for _, sql := range []string{
		"SELECT u.id FROM users AS u FOR UPDATE",
		"SELECT u.id FROM users AS u WHERE EXISTS (SELECT 1 FROM orgs AS o FOR UPDATE OF o)",
		"SELECT d.id FROM (SELECT o.id FROM orgs AS o FOR SHARE OF o) AS d",
		"UPDATE users SET org_id = 1 WHERE id IN (SELECT o.id FROM orgs AS o FOR UPDATE OF o)",
	} {
		if got := relationRefs(mustParse(t, sql)); len(got) != 0 {
			t.Errorf("%s: relation refs = %+v, want none", sql, got)
		}
	}
}
