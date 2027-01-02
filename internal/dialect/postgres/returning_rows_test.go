package postgres

import (
	"slices"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
)

func TestReturningItems(t *testing.T) {
	type item = dialect.ReturningItem
	for _, tc := range []struct {
		sql  string
		want []item
	}{
		{"INSERT INTO t (id) VALUES (1) RETURNING old.v, new.v, v, t.v",
			[]item{{Old: true}, {New: true}, {}, {}}},
		{"INSERT INTO t (id) VALUES (1) RETURNING old.*, *, new.*",
			[]item{{Star: true, Old: true}, {Star: true, AllRelations: true}, {Star: true, New: true}}},
		{"INSERT INTO t (id) VALUES (1) RETURNING (old).v, (new).*, (old.v), old",
			[]item{{Old: true}, {Star: true, New: true}, {Old: true}, {Old: true}}},
		// A whole row, whatever reads it.
		{"INSERT INTO t (id) VALUES (1) RETURNING v(old), (old::t).v, row_to_json(old), old IS NULL, new",
			[]item{{Old: true}, {Old: true}, {Old: true}, {Old: true}, {New: true}}},
		{"DELETE FROM t RETURNING v(new), to_jsonb(new) ->> 'v', (SELECT x.v FROM (SELECT new.*) AS x), f(1, g(new))",
			[]item{{New: true}, {New: true}, {New: true}, {New: true}}},
		{`INSERT INTO t (id) VALUES (1) RETURNING "old".v, "OLD".v, public.old.v`,
			[]item{{Old: true}, {}, {}}},
		{"DELETE FROM t RETURNING coalesce(new.v, old.v), (SELECT new.v), new.v::text",
			[]item{{Old: true, New: true}, {New: true}, {New: true}}},
		{"UPDATE t SET v = 1 RETURNING old.v AS new, new.v AS old",
			[]item{{Old: true}, {New: true}}},

		// A column of that name is reported unless it is qualified.
		{"INSERT INTO t (id) VALUES (1) RETURNING old, t.old, t.new",
			[]item{{Old: true}, {}, {}}},

		// A relation of the statement takes the name.
		{"INSERT INTO t AS old (id) VALUES (1) RETURNING old.v, new.v",
			[]item{{}, {New: true}}},
		{"INSERT INTO t AS old (id) VALUES (1) RETURNING v(old), (old::t).v, old",
			[]item{{}, {}, {}}},
		{"DELETE FROM t USING s AS new RETURNING v(new), new",
			[]item{{}, {}}},
		{"DELETE FROM t AS new RETURNING old.v, new.v",
			[]item{{Old: true}, {}}},
		{"DELETE FROM t USING new RETURNING new.v",
			[]item{{}}},
		{"UPDATE t SET v = 1 FROM s AS old JOIN (SELECT 1 AS v) AS new ON true RETURNING old.v, new.v",
			[]item{{}, {}}},
		// One hidden by a join group's alias does not.
		{"DELETE FROM t USING (s AS new CROSS JOIN s AS z) AS g RETURNING new.v",
			[]item{{New: true}}},

		{"INSERT INTO t (id) VALUES (1)", nil},
		{"SELECT old.v FROM t AS x", nil},
		{"WITH m AS (INSERT INTO t (id) VALUES (1) RETURNING old.v) SELECT v FROM m", nil},
	} {
		tr, err := Frontend{}.Parse(tc.sql)
		if err != nil {
			t.Fatalf("%s: %v", tc.sql, err)
		}
		got := tr.(dialect.ReturningRows).ReturningItems()
		for i := range got {
			if got[i].AllRelations && tc.sql[got[i].Loc] != '*' {
				t.Errorf("%s: Loc %d is not the star", tc.sql, got[i].Loc)
			}
			got[i].Loc = 0
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n got %+v\nwant %+v", tc.sql, got, tc.want)
		}
	}
}

// PostgreSQL 18 can give the two rows other names. The bundled parser rejects
// the clause, so no statement reaches the analyzer with a row under a name
// ReturningItems does not know.
func TestReturningWithAliasesIsRejected(t *testing.T) {
	for _, sql := range []string{
		"INSERT INTO t (id) VALUES (1) RETURNING WITH (OLD AS o, NEW AS n) o.v",
		"DELETE FROM t RETURNING WITH (NEW AS n) n.v",
	} {
		if _, err := (Frontend{}).Parse(sql); err == nil {
			t.Errorf("%s: parsed; ReturningItems must learn the aliases first", sql)
		}
	}
}
