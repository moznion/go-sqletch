package mysql

import (
	"reflect"
	"slices"
	"strings"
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

// The table list of a multi-table DELETE names relations of its FROM
// clause, in both spellings.
func TestColumnRefs_DeletedRelations(t *testing.T) {
	type refs = []dialect.ColRef
	rel := func(loc int, fields ...string) dialect.ColRef {
		return dialect.ColRef{Fields: fields, Relation: true, Loc: loc}
	}
	for sql, want := range map[string]refs{
		"DELETE u.*, o FROM users AS u JOIN orgs AS o ON true":         {rel(7, "u"), rel(12, "o")},
		"DELETE LOW_PRIORITY QUICK `o` FROM users AS u JOIN orgs AS o": {rel(26, "o")},
		"DELETE FROM u, db.orgs.* USING users AS u JOIN db.orgs":       {rel(12, "u"), rel(18, "db", "orgs")},
		"DELETE /* a, b */ o FROM orgs AS o":                           {rel(18, "o")},
		"DELETE FROM orgs WHERE id = 1":                                nil,
	} {
		if got := relationRefs(parse(t, sql)); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: relation refs = %+v, want %+v", sql, got, want)
		}
	}
}

// In `DELETE FROM … USING …` the relations stand behind USING; the names
// in front of it only refer to them.
func TestRelations_DeleteUsing(t *testing.T) {
	for _, sql := range []string{
		"DELETE FROM o, u USING ^orgs AS o JOIN ^users AS u ON u.org_id = o.id",
		"DELETE FROM orgs, users USING ^orgs JOIN ^users USING (org_id) WHERE orgs.id = 1",
		"DELETE QUICK FROM db.orgs.*, `users` USING db.^orgs, ^`users`",
		"DELETE FROM o /* using */ USING (^orgs AS o JOIN ^users AS u ON true)",
		"DELETE FROM db.using USING db.^using",
		"DELETE orgs, users FROM ^orgs JOIN ^users USING (org_id)",
		"DELETE FROM ^orgs WHERE id = 1",
	} {
		var want, got []int
		plain := sql
		for i := strings.IndexByte(plain, '^'); i >= 0; i = strings.IndexByte(plain, '^') {
			want = append(want, i)
			plain = plain[:i] + plain[i+1:]
		}
		for _, r := range parse(t, plain).Relations() {
			got = append(got, r.Loc)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: relations at %v, want %v", plain, got, want)
		}
	}
}

// DEFAULT(col) and MATCH (a, b) hold column names for which the parser
// keeps no offset of their own; each is reported where it is written.
func TestColumnRefs_NamesInsideDefaultAndMatch(t *testing.T) {
	for _, sql := range []string{
		"SELECT 1 FROM n WHERE DEFAULT(^body) IS NULL",
		"SELECT 1 FROM n WHERE default /* ( */ ( ^n.body ) = ^id",
		"SELECT 1 FROM n WHERE 'é' <> DEFAULT(^`db`.`n` . `body`)",
		"SELECT 1 FROM n WHERE MATCH(^n.title, ^n.body) AGAINST ('x, (y')",
		"SELECT 1 FROM n WHERE MATCH /* a, b */ (^title /* , */ ,^`a,b`, -- )\n ^db.n.body) AGAINST ('x' IN BOOLEAN MODE)",
		"SELECT 1 FROM n WHERE (MATCH(^a) AGAINST ('x')) AND (MATCH(^b, ^a) AGAINST ('y'))",
		"SELECT 1 FROM n WHERE COALESCE(DEFAULT(^a), DEFAULT(^b)) = 1",
		"UPDATE n SET a = DEFAULT(^b) WHERE ^c = DEFAULT(^a)",
		"INSERT INTO n (a) VALUES (1) ON DUPLICATE KEY UPDATE a = DEFAULT(^b)",
	} {
		var want, got []int
		plain := sql
		for i := strings.IndexByte(plain, '^'); i >= 0; i = strings.IndexByte(plain, '^') {
			want = append(want, i)
			plain = plain[:i] + plain[i+1:]
		}
		for _, cr := range parse(t, plain).ColumnRefs() {
			got = append(got, cr.Loc)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: columns at %v, want %v", plain, got, want)
		}
	}
}
