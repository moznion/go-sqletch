package postgres

import (
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// Every position in which an ORDER BY or GROUP BY item reads a result
// column that is a bare parameter, and the neighbors that read something
// else. A case marks each expected item with «»; the marks are removed
// before parsing.
func TestUntypedOutputRefs(t *testing.T) {
	tests := []struct {
		name  string
		sql   string
		param int // of every marked item
	}{
		{name: "name", sql: "SELECT $1 AS v FROM t ORDER BY «v»", param: 1},
		{name: "name with direction and nulls", sql: "SELECT $1 AS v FROM t ORDER BY «v» DESC NULLS LAST", param: 1},
		{name: "name in parentheses", sql: "SELECT $1 AS v FROM t ORDER BY («v»)", param: 1},
		{name: "second sort item", sql: "SELECT t.a, $1 AS v FROM t ORDER BY t.a, «v»", param: 1},
		{name: "position", sql: "SELECT t.a, $1 AS v FROM t ORDER BY «2»", param: 1},
		{name: "position in parentheses", sql: "SELECT $1 AS v FROM t ORDER BY («1»)", param: 1},
		{name: "the placeholder number is reported", sql: "SELECT $1::int AS a, $2 AS v FROM t ORDER BY «v»", param: 2},
		{name: "unaliased parameter by position", sql: "SELECT $1 FROM t ORDER BY «1»", param: 1},
		{name: "group by name", sql: "SELECT $1 AS v FROM t GROUP BY «v»", param: 1},
		{name: "group by position", sql: "SELECT $1 AS v FROM t GROUP BY «1»", param: 1},
		{name: "rollup", sql: "SELECT $1 AS v FROM t GROUP BY ROLLUP («v»)", param: 1},
		{name: "grouping sets", sql: "SELECT $1 AS v, t.a FROM t GROUP BY GROUPING SETS ((«v»), (t.a))", param: 1},
		{name: "implicit name of an unaliased parameter", sql: `SELECT $1 FROM t ORDER BY «"?column?"»`, param: 1},
		{name: "implicit name in group by", sql: `SELECT $1 FROM t GROUP BY «"?column?"»`, param: 1},
		{name: "implicit name as a Unicode-escaped identifier", sql: `SELECT $1 FROM t ORDER BY «U&"?column?"»`, param: 1},
		{name: "implicit name with escapes", sql: `SELECT $1 FROM t ORDER BY «U&"\003Fcolumn\003F"»`, param: 1},
		{name: "row without ROW in group by", sql: "SELECT $1 AS v FROM t GROUP BY («v», t.a)", param: 1},
		{name: "position in a row", sql: "SELECT $1 AS v FROM t GROUP BY (t.a, «1»)", param: 1},
		{name: "row in a row", sql: "SELECT $1 AS v FROM t GROUP BY ((«v», t.a), t.b)", param: 1},
		{name: "row in rollup", sql: "SELECT $1 AS v FROM t GROUP BY ROLLUP ((«v», t.a))", param: 1},
		{name: "row in grouping sets", sql: "SELECT $1 AS v FROM t GROUP BY GROUPING SETS ((«v», t.a))", param: 1},
		{name: "row in cube", sql: "SELECT $1 AS v FROM t GROUP BY CUBE ((«1», t.a))", param: 1},
		{name: "grouping set in grouping sets", sql: "SELECT $1 AS v FROM t GROUP BY GROUPING SETS (ROLLUP («v»), (t.a, «1»))", param: 1},
		{name: "group by and order by", sql: "SELECT $1 AS v FROM t GROUP BY «v» ORDER BY «v»", param: 1},
		{name: "position behind a star", sql: "SELECT t.*, $1 AS v FROM t ORDER BY «2»", param: 1},
		{name: "position behind a qualified star of a row", sql: "SELECT (t).*, $1 AS v FROM t ORDER BY «7»", param: 1},

		{name: "insert from a query", sql: "INSERT INTO t (a) SELECT $1 AS v FROM t ORDER BY «v»", param: 1},
		{name: "insert from a query by position", sql: "INSERT INTO t (a, b) SELECT t.a, $1 FROM t ORDER BY «2»", param: 1},

		{name: "insert of values", sql: "INSERT INTO t (a) VALUES ($1) RETURNING $1 AS v"},
		{name: "insert from a set operation", sql: "INSERT INTO t (a) SELECT $1 AS v FROM t UNION ALL SELECT t.a FROM t ORDER BY v"},
		{name: "explicit ROW in group by reads the FROM clause", sql: "SELECT $1 AS v FROM t GROUP BY ROW(v, t.a)"},
		{name: "explicit ROW in a row", sql: "SELECT $1 AS v FROM t GROUP BY (ROW(v, 1), t.a)"},
		{name: "row in order by reads the FROM clause", sql: "SELECT $1 AS v FROM t ORDER BY (v, t.a)"},
		{name: "position in a row in order by", sql: "SELECT $1 AS v FROM t ORDER BY (1, t.a)"},
		{name: "implicit name of an aliased parameter", sql: `SELECT $1 AS v FROM t ORDER BY "?column?"`},
		{name: "implicit name of another expression", sql: `SELECT $1::text, t.a + 1 FROM t ORDER BY "?column?"`},
		{name: "cast parameter", sql: "SELECT $1::text AS v FROM t ORDER BY v"},
		{name: "parameter in an expression", sql: "SELECT coalesce($1, t.a) AS v FROM t ORDER BY v"},
		{name: "another result column", sql: "SELECT $1 AS v, t.a AS w FROM t ORDER BY w"},
		{name: "qualified name", sql: "SELECT $1 AS v FROM t ORDER BY t.v"},
		{name: "expression over the name", sql: "SELECT $1 AS v FROM t ORDER BY v || 'x'"},
		{name: "collated name", sql: `SELECT $1 AS v FROM t ORDER BY v COLLATE "C"`},
		{name: "position of another column", sql: "SELECT t.a, $1 AS v FROM t ORDER BY 1"},
		{name: "position before a star", sql: "SELECT t.a, t.*, $1 AS v FROM t ORDER BY 1"},
		{name: "star without a parameter behind it", sql: "SELECT $1::text AS v, t.* FROM t ORDER BY 3"},
		{name: "position out of range", sql: "SELECT $1 AS v FROM t ORDER BY 2"},
		{name: "not an integer", sql: "SELECT $1 AS v FROM t ORDER BY 1.0, 'v', NULL"},
		{name: "limit is no output reference", sql: "SELECT $1 AS v FROM t LIMIT $1::bigint"},
		{name: "window order by reads the FROM clause", sql: "SELECT $1 AS v, row_number() OVER (ORDER BY v) FROM t"},
		{name: "subquery order by is not the statement's", sql: "SELECT (SELECT $1 AS v ORDER BY v) FROM t"},
		{name: "set operation", sql: "SELECT $1 AS v FROM t UNION ALL SELECT t.a FROM t ORDER BY v"},
		{name: "update", sql: "UPDATE t SET a = $1 RETURNING $1 AS v"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sql, want, ends := unmark(tc.sql)
			tree, err := Frontend{}.Parse(sql)
			if err != nil {
				t.Fatal(err)
			}
			var got []int
			for _, ref := range tree.(dialect.UntypedOutputReader).UntypedOutputRefs() {
				got = append(got, ref.Loc)
				// Every item of this table that is not a plain name or a
				// position spells the implicit name.
				want := ""
				if strings.ContainsAny(sql[ref.Loc:ref.Loc+1], `"Uu`) {
					want = `"?column?"`
				}
				if ref.ImplicitName != want {
					t.Errorf("item at %d: ImplicitName = %q, want %q", ref.Loc, ref.ImplicitName, want)
				}
				if ref.End != ends[ref.Loc] {
					t.Errorf("item at %d ends at %d (%q), want %d (%q)", ref.Loc, ref.End, sql[ref.Loc:max(ref.Loc, ref.End)], ends[ref.Loc], sql[ref.Loc:ends[ref.Loc]])
				}
				if ref.Param != tc.param {
					t.Errorf("item at %d: parameter $%d, want $%d", ref.Loc, ref.Param, tc.param)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("items at %v, want %v\n%s", got, want, sql)
			}
		})
	}
}

// unmark removes the «» marks and returns the offset of every marked
// text in the result, and where each ends.
func unmark(s string) (sql string, locs []int, ends map[int]int) {
	var b []byte
	ends = map[int]int{}
	for i := 0; i < len(s); {
		switch {
		case len(s)-i >= 2 && s[i:i+2] == "«":
			locs = append(locs, len(b))
			i += 2
		case len(s)-i >= 2 && s[i:i+2] == "»":
			ends[locs[len(locs)-1]] = len(b)
			i += 2
		default:
			b = append(b, s[i])
			i++
		}
	}
	return string(b), locs, ends
}
