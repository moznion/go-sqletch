package template

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
)

var (
	tailPG     = []dialect.LexerProfile{postgres.Profile{}}
	tailMySQL  = []dialect.LexerProfile{mysql.Profile{}}
	tailSQLite = []dialect.LexerProfile{sqlite.Profile{}}
	tailAll    = []dialect.LexerProfile{postgres.Profile{}, mysql.Profile{}, sqlite.Profile{}}
)

// The tail half of the separator discipline: the skeleton token after a
// guarded fragment's end marker must not be able to extend the
// fragment's last node. Otherwise the text attaches to the fragment
// when the guard is on and to the item before it when the guard is off,
// and both shapes are valid SQL with different meanings.
func TestScan_GuardTail_Rejected(t *testing.T) {
	const (
		where  = "-- name: Q :many\nSELECT id FROM t WHERE a = 1\n@if-present(x)\n  AND b = :x\n@endif\n"
		having = "-- name: Q :many\nSELECT a FROM t GROUP BY a HAVING count(*) > 1\n@if-present(x)\n  AND max(b) = :x\n@endif\n"
		join   = "-- name: Q :many\nSELECT t.id FROM t\nJOIN u ON u.id = t.id\n@if-present(x)\nLEFT JOIN v ON v.id = u.id AND v.x = :x\n@endif\n"
		bare   = "-- name: Q :many\nSELECT t.id FROM t\n@if-present(x)\nCROSS JOIN v\n@endif\n"
		set    = "-- name: Q :exec\nUPDATE t SET a = 1\n@if-present(b)\n  , b = :b\n@endif\n"
	)
	tests := []struct {
		name     string
		profiles []dialect.LexerProfile
		src      string
	}{
		{"conjunct: IS NOT TRUE", tailAll, where + "IS NOT TRUE\nORDER BY id;"},
		{"conjunct: comparison", tailAll, where + "= 0\nORDER BY id;"},
		{"conjunct: OR", tailAll, where + "OR c = 1;"},
		{"conjunct: arithmetic", tailAll, where + "+ 1;"},
		{"conjunct: COLLATE", tailAll, where + "COLLATE \"C\";"},
		{"conjunct: cast", tailPG, where + "::text = '1';"},
		{"conjunct: tail on the marker's line", tailAll, "-- name: Q :many\nSELECT id FROM t WHERE a = 1 @if-present(x) AND b = :x @endif IS NOT TRUE ORDER BY id;"},
		{"conjunct: tail after a comment", tailAll, where + "-- note\n/* note */ IS NULL;"},
		{"conjunct: @when block", tailAll, "-- name: Q :many\nSELECT id FROM t WHERE a = 1\n@when(m = 'a')\n  AND b = 2\n@end\nIS NOT TRUE;"},
		{"conjunct: inline @in", tailAll, where + "@in(:ids);"},
		// A construct that can emit nothing does not end the fragment:
		// in the shapes where it is empty the text behind it follows
		// the fragment directly.
		{"conjunct: IS NOT TRUE behind a @choose with an empty @default", tailAll, where + "@choose(c)\n@case(byid)\nORDER BY id\n@default\n@end\nIS NOT TRUE\nLIMIT 10;"},
		{"conjunct: IS NOT TRUE behind an @order-by without @default", tailAll, where + "@order-by(sort)\n@key(a)\nid\n@end\nIS NOT TRUE\nLIMIT 10;"},
		{"conjunct: IS NOT TRUE behind an @order-by with an empty @default", tailAll, where + "@order-by(sort)\n@key(a)\nid\n@default\n@end\nIS NOT TRUE\nLIMIT 10;"},
		{"conjunct: IS NOT TRUE behind two empty constructs", tailAll, where + "@choose(c)\n@case(byid)\nORDER BY id\n@default\n@end\n@choose(d)\n@case(one)\nLIMIT 1\n@default\n@end\nIS NOT TRUE;"},
		{"conjunct: inline @in after a second fragment", tailAll, where + "@if-present(y)\n  AND c = :y\n@endif\n@in(:ids);"},
		{"conjunct: quoted identifier spelled AND", tailPG, where + "\"AND\" c = 1;"},
		{"conjunct: quoted identifier spelled AND", tailMySQL, where + "`AND` c = 1;"},
		{"conjunct: string spelled AND", tailAll, where + "'AND';"},
		// Keywords are recognized over ASCII only: dotless i is a letter
		// of an identifier to every engine.
		{"conjunct: non-ASCII look-alike of LIMIT", tailAll, where + "l\u0131m\u0131t 1;"},
		{"HAVING conjunct: IS NOT TRUE", tailAll, having + "IS NOT TRUE;"},
		{"join: ON continues", tailAll, join + "AND u.flag = 1\nORDER BY t.id;"},
		{"join: OR", tailAll, join + "OR u.flag = 1;"},
		{"join: arithmetic", tailAll, join + "+ 1;"},
		{"join: a second ON", tailAll, join + "ON u.flag = 1;"},
		{"join: alias", tailAll, bare + "w WHERE t.id = 1;"},
		{"join: AS alias", tailAll, bare + "AS w;"},
		// A word the dialect does not reserve is a table alias after a
		// relation name.
		{"join: unreserved OFFSET after a relation name", tailMySQL, bare + "offset;"},
		{"join: unreserved OFFSET after a relation name", tailSQLite, bare + "offset;"},
		{"join: unreserved WINDOW after a relation name", tailSQLite, bare + "window;"},
		{"join: unreserved FULL after a relation name", tailMySQL, bare + "full JOIN w ON w.id = t.id;"},
		{"join: STRAIGHT_JOIN after a relation name", tailPG, bare + "straight_join;"},
		{"SET item: arithmetic", tailAll, set + "+ 10\nWHERE id = 1;"},
		{"SET item: concatenation", tailAll, set + "|| 'x' WHERE id = 1;"},
		{"SET item: AND", tailAll, set + "AND c = 1 WHERE id = 1;"},
		{"SET item: tail on the marker's line", tailAll, "-- name: Q :exec\nUPDATE t SET a = 1 @if-present(b) , b = :b @endif + 10 WHERE id = 1;"},
		{"INSERT value: arithmetic", tailAll, "-- name: Q :exec\nINSERT INTO t (a\n@if-present(b)\n, b\n@endif\n) VALUES (1\n@if-present(b)\n, :b\n@endif\n+ 1);"},
		{"INSERT value: concatenation", tailAll, "-- name: Q :exec\nINSERT INTO t (a\n@if-present(b)\n, b\n@endif\n) VALUES (1\n@if-present(b)\n, :b\n@endif\n|| 'x');"},
		{"INSERT column: text before the paren", tailAll, "-- name: Q :exec\nINSERT INTO t (a\n@if-present(b)\n, b\n@endif\nc) VALUES (1\n@if-present(b)\n, :b\n@endif\n);"},
		{"@filter-tree: inline @in", tailAll, "-- name: Q :many\nSELECT 1 FROM t WHERE TRUE\n  AND @filter-tree(s)\n@predicate(x)\nt.a = :a\n@end\n@in(:ids);"},
	}
	for _, tt := range tests {
		for _, p := range tt.profiles {
			t.Run(tt.name+"/"+profileName(p), func(t *testing.T) {
				_, diags := NewScanner(p).ScanFile("test.sql", []byte(tt.src))
				if !hasCode(diags, diagnostics.CodeConjunctNeedsAnd) {
					t.Errorf("want %s, got %+v\n%s", diagnostics.CodeConjunctNeedsAnd, diags, tt.src)
				}
			})
		}
	}
}

// Every layout that ends the fragment's node stays accepted.
func TestScan_GuardTail_Accepted(t *testing.T) {
	const (
		where = "-- name: Q :many\nSELECT id FROM t WHERE a = 1\n@if-present(x)\n  AND b = :x\n@endif\n"
		join  = "-- name: Q :many\nSELECT t.id FROM t\nJOIN u ON u.id = t.id\n@if-present(x)\nLEFT JOIN v ON v.id = u.id AND v.x = :x\n@endif\n"
		bare  = "-- name: Q :many\nSELECT t.id FROM t\n@if-present(x)\nCROSS JOIN v\n@endif\n"
		set   = "-- name: Q :exec\nUPDATE t SET a = 1\n@if-present(b)\n  , b = :b\n@endif\n"
	)
	tests := []struct {
		name     string
		profiles []dialect.LexerProfile
		src      string
	}{
		{"conjunct: end of statement", tailAll, where + ";"},
		{"conjunct: end of file", tailAll, where},
		{"conjunct: next conjunct", tailAll, where + "  AND c = 1\nORDER BY id;"},
		{"conjunct: lower-case and", tailAll, where + "  and c = 1;"},
		{"conjunct: ORDER BY", tailAll, where + "ORDER BY id\nLIMIT 10;"},
		{"conjunct: GROUP BY, HAVING", tailAll, where + "GROUP BY id HAVING count(*) > 1;"},
		{"conjunct: LIMIT", tailAll, where + "LIMIT 10;"},
		{"conjunct: clause behind a @choose with an empty @default", tailAll, where + "@choose(c)\n@case(byid)\nORDER BY id\n@default\n@end\nLIMIT 10;"},
		{"conjunct: clause behind an @order-by without @default", tailAll, where + "@order-by(sort)\n@key(a)\nid\n@end\nLIMIT 10;"},
		// A @choose that emits a clause in every shape ends the fragment;
		// what follows it belongs to that clause.
		{"conjunct: @choose that always emits", tailAll, where + "@choose(c)\n@case(byid)\nORDER BY id\n@default\nORDER BY a\n@end\nLIMIT 10;"},
		{"conjunct: comments first", tailAll, where + "-- note\n/* note */\nORDER BY id;"},
		{"conjunct: on the marker's line", tailAll, "-- name: Q :many\nSELECT id FROM t WHERE a = 1 @if-present(x) AND b = :x @endif ORDER BY id;"},
		{"conjunct: another fragment", tailAll, where + "@if-present(y)\n  AND c = :y\n@endif\nORDER BY id;"},
		{"conjunct: @when block", tailAll, "-- name: Q :many\nSELECT id FROM t WHERE a = 1\n@when(m = 'a')\n  AND b = 2\n@end\nORDER BY id;"},
		{"conjunct: @order-by", tailAll, where + "@order-by(sort)\n@key(id) id\n@end\nLIMIT 10;"},
		{"conjunct: @choose over ORDER BY", tailAll, where + "@choose(sort)\n@case(a)\nORDER BY a\n@case(b)\nORDER BY b\n@end\n;"},
		{"conjunct: set operation", tailAll, where + "UNION ALL\nSELECT id FROM u WHERE c = 1\n@if-present(y)\n  AND d = :y\n@endif\nORDER BY 1;"},
		{"conjunct: locking clause", tailPG, where + "FOR UPDATE;"},
		{"conjunct: LOCK IN SHARE MODE", tailMySQL, where + "LOCK IN SHARE MODE;"},
		{"conjunct: WINDOW", tailAll, where + "WINDOW w AS (ORDER BY id);"},
		{"conjunct: RETURNING", tailPG, "-- name: Q :many\nDELETE FROM t WHERE a = 1\n@if-present(x)\n  AND b = :x\n@endif\nRETURNING id;"},
		{"conjunct: ON CONFLICT", tailPG, "-- name: Q :exec\nINSERT INTO u (id) SELECT id FROM t WHERE a = 1\n@if-present(x)\n  AND b = :x\n@endif\nON CONFLICT DO NOTHING;"},
		{"HAVING conjunct: ORDER BY", tailAll, "-- name: Q :many\nSELECT a FROM t GROUP BY a HAVING count(*) > 1\n@if-present(x)\n  AND max(b) = :x\n@endif\nORDER BY a;"},
		{"join: WHERE", tailAll, join + "WHERE t.id = 1;"},
		{"join: next join", tailAll, join + "JOIN w ON w.id = t.id\nWHERE t.id = 1;"},
		{"join: next LEFT JOIN", tailAll, join + "LEFT JOIN w ON w.id = t.id;"},
		{"join: another fragment", tailAll, join + "@if-present(y)\nJOIN w ON w.id = :y\n@endif\nWHERE t.id = 1;"},
		{"join: ORDER BY", tailAll, join + "ORDER BY t.id;"},
		{"join: end of statement", tailAll, join + ";"},
		// A comma ends a FROM item in every dialect: it binds looser
		// than any join, so it extends neither a join qualification nor
		// a relation name.
		{"join: comma", tailAll, join + ", w;"},
		{"join: comma, then a join", tailAll, join + ", w JOIN z ON z.id = w.id\nWHERE t.id = 1;"},
		{"join: comma after USING", tailAll, "-- name: Q :many\nSELECT t.id FROM t\n@if-present(x)\nJOIN v USING (id)\n@endif\n, w;"},
		{"join: comma after a relation name", tailAll, bare + ", w WHERE t.id = 1;"},
		{"join: comma on the marker's line", tailMySQL, "-- name: Q :many\nSELECT t.id FROM t @if-present(x) JOIN w ON w.z = :x @endif , u LIMIT 3;"},
		{"join: relation name, then WHERE", tailAll, bare + "WHERE t.id = 1;"},
		{"join: relation name, then a reserved clause keyword", tailAll, bare + "ORDER BY t.id\nLIMIT 1;"},
		{"join: relation name, then OFFSET where it is reserved", tailPG, bare + "OFFSET 1;"},
		// After a join qualification no identifier can follow, so the
		// word is the clause keyword whether reserved or not.
		{"join: qualification, then an unreserved clause keyword", tailSQLite, join + "WINDOW w AS (ORDER BY t.id);"},
		{"SET item: WHERE", tailAll, set + "WHERE id = 1;"},
		{"SET item: next item", tailAll, set + "  , c = 2\nWHERE id = 1;"},
		{"SET item: another fragment", tailAll, set + "@if-present(c)\n  , c = :c\n@endif\nWHERE id = 1;"},
		{"SET item: FROM", tailPG, set + "FROM u WHERE u.id = t.id;"},
		{"SET item: RETURNING", tailPG, set + "RETURNING id;"},
		{"SET item: conflict arm", tailPG, "-- name: Q :exec\nINSERT INTO t (id, a) VALUES (1, 2)\nON CONFLICT (id) DO UPDATE SET a = 1\n@if-present(b)\n  , b = :b\n@endif\nWHERE t.id = 1;"},
		{"INSERT pair", tailAll, "-- name: Q :exec\nINSERT INTO t (a\n@if-present(b)\n, b\n@endif\n) VALUES (1\n@if-present(b)\n, :b\n@endif\n);"},
	}
	for _, tt := range tests {
		for _, p := range tt.profiles {
			t.Run(tt.name+"/"+profileName(p), func(t *testing.T) {
				_, diags := NewScanner(p).ScanFile("test.sql", []byte(tt.src))
				if len(diags) != 0 {
					t.Errorf("unexpected diagnostics:\n%s", renderAll(diags, tt.src))
				}
			})
		}
	}
}

func profileName(p dialect.LexerProfile) string {
	switch p.(type) {
	case mysql.Profile:
		return "mysql"
	case sqlite.Profile:
		return "sqlite"
	default:
		return "postgres"
	}
}
