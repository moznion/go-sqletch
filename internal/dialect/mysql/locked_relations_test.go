package mysql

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

// ColumnRefs reports the table list of the statement's own locking clause
// as relation references (R3 judges them). The parser gives the names no
// offsets, so each is located in the token stream.
func TestColumnRefs_LockedRelations(t *testing.T) {
	const from = "SELECT u.id FROM users AS u JOIN orgs AS o ON o.id = u.org_id "
	at := func(n int) int { return len(from) + n }
	cases := []struct {
		tail string
		want []dialect.ColRef
	}{
		{"FOR UPDATE OF o", []dialect.ColRef{{Fields: []string{"o"}, Relation: true, Loc: at(14)}}},
		{"FOR SHARE OF u, o SKIP LOCKED", []dialect.ColRef{
			{Fields: []string{"u"}, Relation: true, Loc: at(13)},
			{Fields: []string{"o"}, Relation: true, Loc: at(16)},
		}},
		{"FOR UPDATE OF `o` NOWAIT", []dialect.ColRef{{Fields: []string{"o"}, Relation: true, Loc: at(14)}}},
		{"FOR UPDATE OF db.o", []dialect.ColRef{{Fields: []string{"db", "o"}, Relation: true, Loc: at(17)}}},
		{"for /* of x */ update\nof -- of y\n o", []dialect.ColRef{{Fields: []string{"o"}, Relation: true, Loc: at(34)}}},
	}
	for _, c := range cases {
		t.Run(c.tail, func(t *testing.T) {
			if got := relationRefs(parse(t, from+c.tail)); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("relation refs = %+v, want %+v", got, c.want)
			}
		})
	}
}

// A locking clause without a table list names no relation, and one in a
// subquery names only that subquery's relations.
func TestColumnRefs_LockedRelations_None(t *testing.T) {
	for _, sql := range []string{
		"SELECT u.id FROM users AS u FOR UPDATE",
		"SELECT u.id FROM users AS u LOCK IN SHARE MODE",
		"SELECT u.id FROM users AS u WHERE u.id IN (SELECT o.id FROM orgs AS o FOR UPDATE OF o)",
		"SELECT d.id FROM (SELECT o.id FROM orgs AS o FOR SHARE OF o) AS d",
		"SELECT u.id FROM users AS u WHERE u.email = 'FOR UPDATE OF o'",
	} {
		if got := relationRefs(parse(t, sql)); len(got) != 0 {
			t.Errorf("%s: relation refs = %+v, want none", sql, got)
		}
	}
}

// The tree decides which names are locked; the token stream only locates
// them, and only at depth 0.
func TestLockedNameLocs(t *testing.T) {
	for sql, want := range map[string][]int{
		"SELECT 1 FROM t FOR UPDATE OF t":                              {30},
		"SELECT 1 FROM t WHERE x IN (SELECT 1 FROM s FOR UPDATE OF s)": nil,
		"SELECT 1 FROM t FOR UPDATE":                                   nil,
	} {
		if got := lockedNameLocs(sql); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: locs = %v, want %v", sql, got, want)
		}
	}
}
