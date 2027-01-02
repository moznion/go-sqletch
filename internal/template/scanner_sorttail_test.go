package template

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
)

// What the engines do with the refused layouts is cli.TestReachableShapes_*.
func TestScan_SortTail(t *testing.T) {
	const (
		orderBy   = "@order-by(s)\n@key(a) t.a\n@end"
		withDef   = "@order-by(s)\n@key(a) t.a\n@default ORDER BY t.b\n@end"
		choose    = "@choose(s)\n@case(a)\nORDER BY t.a\n@default\n@end"
		chooseAll = "@choose(s)\n@case(a)\nORDER BY t.a\n@end"
		chooseDef = "@choose(s)\n@case(a)\nORDER BY t.a\n@default\nORDER BY t.b\n@end"
		groupBy   = "@choose(s)\n@case(a)\nGROUP BY t.a\n@default\n@end"
	)
	for _, tt := range []struct {
		tail    string
		blocks  []string
		refused bool
	}{
		{"OR TRUE", []string{orderBy, withDef, choose, groupBy}, true},
		{"AND t.b = 1", []string{orderBy, withDef, choose, groupBy}, true},
		{"= FALSE", []string{orderBy, withDef, choose, groupBy}, true},
		{", t.b", []string{orderBy, withDef, choose, groupBy}, true},
		{"desc", []string{orderBy, withDef, choose}, true},
		{"/* x */ -- LIMIT\nOR TRUE", []string{orderBy, choose}, true},
		{"DESC", []string{chooseAll, chooseDef}, false},
		{"", []string{orderBy, withDef, choose, groupBy}, false},
		{"-- note", []string{orderBy, withDef, choose, groupBy}, false},
		{"limit 1", []string{orderBy, withDef, choose, groupBy}, false},
		{"/* x */ FOR UPDATE", []string{orderBy, withDef, choose, groupBy}, false},
		{"ORDER BY t.a", []string{groupBy}, false},
		{"HAVING TRUE", []string{groupBy}, false},
	} {
		for _, block := range tt.blocks {
			for _, p := range []dialect.LexerProfile{tailPG[0], tailMySQL[0], tailSQLite[0]} {
				src := "-- name: Q :many\nSELECT t.a FROM t WHERE t.a = 1\n" + block + " " + tt.tail + "\n;"
				_, diags := NewScanner(p).ScanFile("q.sql", []byte(src))
				if tt.refused && (len(diags) != 1 || diags[0].Code != diagnostics.CodeConjunctNeedsAnd) {
					t.Errorf("%s: want one %s, got %+v\n%s", profileName(p), diagnostics.CodeConjunctNeedsAnd, diags, src)
				}
				if !tt.refused && len(diags) != 0 {
					t.Errorf("%s: unexpected diagnostics:\n%s", profileName(p), renderAll(diags, src))
				}
			}
		}
	}
}
