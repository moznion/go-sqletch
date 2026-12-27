package sqlite

import (
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
)

// TestTopConjuncts_OperatorPrecedence pins how WHERE splits into
// conjuncts. A parser that lets an operator swallow a following AND/OR
// either refuses valid SQL (BETWEEN) or reports a disjunct as a conjunct,
// which would narrow a nullable column (NotNullConjuncts) that can be
// NULL. Each conjunct is named by its first token.
func TestTopConjuncts_OperatorPrecedence(t *testing.T) {
	cases := []struct {
		where   string
		want    []string
		notNull []string
	}{
		{"a1 BETWEEN 1 AND 2 AND b1 IS NOT NULL", []string{"a1", "b1"}, []string{"b1"}},
		{"a1 BETWEEN 1 AND 2 OR b1 IS NOT NULL", []string{"a1"}, nil},
		{"a1 NOT BETWEEN 1 AND 2 OR b1 IS NOT NULL", []string{"a1"}, nil},
		{"a1 IS NOT 1 AND b1 IS NOT NULL", []string{"a1", "b1"}, []string{"b1"}},
		{"a1 IS NOT 1 OR b1 IS NOT NULL", []string{"a1"}, nil},
		{"a1 IS NOT DISTINCT FROM 1 OR b1 IS NOT NULL", []string{"a1"}, nil},
		{"a1 NOT LIKE 'x' ESCAPE '!' AND b1 IS NOT NULL", []string{"a1", "b1"}, []string{"b1"}},
		{"a1 NOT LIKE 'x' ESCAPE '!' OR b1 IS NOT NULL", []string{"a1"}, nil},
		{"NOT a1 = 1 AND b1 IS NOT NULL", []string{"NOT", "b1"}, []string{"b1"}},
		{"NOT a1 = 1 OR b1 IS NOT NULL", []string{"NOT"}, nil},
		{"NOT b1 IS NOT NULL", []string{"NOT"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.where, func(t *testing.T) {
			const prefix = "SELECT 1 FROM t WHERE "
			sql := prefix + tc.where
			tr := parse(t, sql)
			var want []int
			for _, w := range tc.want {
				want = append(want, len(prefix)+strings.Index(tc.where, w))
			}
			if got := tr.TopConjunctLocs(); !slices.Equal(got, want) {
				t.Errorf("TopConjunctLocs = %v, want %v", got, want)
			}
			var nn []string
			for _, ref := range tr.NotNullConjuncts() {
				nn = append(nn, strings.Join(ref.Fields, "."))
			}
			if !slices.Equal(nn, tc.notNull) {
				t.Errorf("NotNullConjuncts = %v, want %v", nn, tc.notNull)
			}
		})
	}
}

// ATTACH, DETACH and VACUUM parse, but are not query statements: R1
// refuses every StmtOther (SQLETCH103).
func TestKind_MaintenanceStatementsAreOther(t *testing.T) {
	for _, sql := range []string{"ATTACH 'x.db' AS x", "DETACH x", "VACUUM", "VACUUM INTO 'x.db'"} {
		if got := parse(t, sql).Kind(); got != dialect.StmtOther {
			t.Errorf("Kind(%q) = %v, want StmtOther", sql, got)
		}
	}
}
