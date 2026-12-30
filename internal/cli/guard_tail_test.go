package cli

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

// Text after a guarded fragment's end marker that extends the fragment's
// last node: the scanner refuses it (SQLETCH008), and the engine shows
// why. Each case is run in both shapes with the diagnostic set aside;
// the two shapes are valid SQL that mean different things.
type guardTailCase struct {
	name     string
	dialects []string
	src      string
	// post reads the row a DML case writes, inside its transaction. The
	// fragment sets another column, so the value must not depend on the
	// guard. Without post the case is a SELECT whose fragment can only
	// remove rows (a conjunct) or keep them (a LEFT JOIN on a key): every
	// row of the guard-on shape must be one of the guard-off shape.
	post string
}

var guardTailAll = []string{"postgres", "mysql", "sqlite"}

var guardTailCases = []guardTailCase{
	{
		// PostgreSQL parses `a = 1 IS NOT TRUE` as a = (1 IS NOT TRUE):
		// a type error, so R1 never sees a second shape there.
		name: "conjunct followed by IS NOT TRUE", dialects: []string{"mysql", "sqlite"},
		src: "SELECT id FROM gt_t WHERE a = 1\n@if-present(x)\n  AND b = :x\n@endif\nIS NOT TRUE\nORDER BY id",
	},
	{
		name: "conjunct followed by a comparison", dialects: []string{"mysql", "sqlite"},
		src: "SELECT id FROM gt_t WHERE a = 1\n@if-present(x)\n  AND b = :x\n@endif\n= 0\nORDER BY id",
	},
	{
		name: "join followed by more of an ON", dialects: guardTailAll,
		src: "SELECT gt_t.id FROM gt_t\nJOIN gt_u ON gt_u.id = gt_t.id\n@if-present(x)\nLEFT JOIN gt_v ON gt_v.id = gt_u.id AND gt_v.x = :x\n@endif\nAND gt_u.flag = 1\nORDER BY gt_t.id",
	},
	{
		name: "SET item followed by arithmetic", dialects: guardTailAll,
		src:  "UPDATE gt_t SET a = 1\n@if-present(b)\n  , b = :b\n@endif\n+ 10\nWHERE id = 1",
		post: "SELECT a FROM gt_t WHERE id = 1",
	},
}

func guardTailSchema() []string {
	return []string{
		"CREATE TABLE gt_t (id INTEGER PRIMARY KEY, a INTEGER NOT NULL, b INTEGER NOT NULL)",
		"CREATE TABLE gt_u (id INTEGER PRIMARY KEY, flag INTEGER NOT NULL)",
		"CREATE TABLE gt_v (id INTEGER PRIMARY KEY, x INTEGER NOT NULL)",
		"CREATE TABLE gt_e (id INTEGER PRIMARY KEY)", // stays empty
		"INSERT INTO gt_t (id, a, b) VALUES (1, 1, 1), (2, 1, 2), (3, 2, 1), (4, 2, 2)",
		"INSERT INTO gt_u (id, flag) VALUES (1, 1), (2, 0), (3, 1), (4, 0)",
		"INSERT INTO gt_v (id, x) VALUES (1, 1), (2, 1)",
	}
}

// checkGuardTailCases runs guardTailCases on one engine. rename gives
// the tables this process's names.
func checkGuardTailCases(t *testing.T, name string, eng leakEngine, rename func(string) string) {
	t.Helper()
	drv := driverFor(config.Config{Dialect: name})
	for _, tc := range guardTailCases {
		if !slices.Contains(tc.dialects, name) {
			continue
		}
		t.Run(name+"/"+tc.name, func(t *testing.T) {
			f, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte("-- name: Q :many\n"+rename(tc.src)+"\n"))
			if len(diags) != 1 || diags[0].Code != diagnostics.CodeConjunctNeedsAnd {
				t.Fatalf("want exactly one %s, got %+v", diagnostics.CodeConjunctNeedsAnd, diags)
			}
			// The reason for the refusal, from the engine.
			shape := func(guards uint64) [][]string {
				t.Helper()
				r, err := ast.RenderShape(drv.profile, f.Queries[0], guards, nil, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := eng.exec("BEGIN", nil); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := eng.exec("ROLLBACK", nil); err != nil {
						t.Fatal(err)
					}
				}()
				_, rows, err := eng.query(r.SQL, leakArgs(r.ParamsSeq))
				if err != nil {
					t.Fatalf("counterexample is dead: %v\n%s", err, r.SQL)
				}
				if tc.post != "" {
					if _, rows, err = eng.query(rename(tc.post), nil); err != nil {
						t.Fatal(err)
					}
				}
				return rows
			}
			off, on := shape(0), shape(1)
			if tc.post != "" {
				if slices.EqualFunc(off, on, slices.Equal[[]string]) {
					t.Fatalf("counterexample is dead: both shapes write %v", on)
				}
				return
			}
			kept := func(row []string) bool {
				return slices.ContainsFunc(off, func(o []string) bool { return slices.Equal(o, row) })
			}
			if len(on) == 0 || !slices.ContainsFunc(on, func(row []string) bool { return !kept(row) }) {
				t.Fatalf("counterexample is dead: guard off %v, guard on %v", off, on)
			}
		})
	}
}

// checkJoinTailWords pins the words the scanner accepts after a guarded
// join that ends in a relation name: none may be read as that
// relation's alias.
func checkJoinTailWords(t *testing.T, name string, eng leakEngine, rename func(string) string) {
	t.Helper()
	drv := driverFor(config.Config{Dialect: name})
	words := []string{"JOIN", "INNER", "LEFT", "RIGHT", "CROSS", "NATURAL", "WHERE"}
	for _, w := range []string{"GROUP", "HAVING", "WINDOW", "ORDER", "LIMIT", "OFFSET", "FETCH", "FOR",
		"UNION", "INTERSECT", "EXCEPT", "RETURNING"} {
		if dialect.ClauseKeywordIsReserved(drv.profile, w) {
			words = append(words, w)
		}
	}
	for _, w := range words {
		src := "-- name: Q :many\nSELECT 1 AS one FROM gt_t\n@if-present(x)\nCROSS JOIN gt_v\n@endif\n" + strings.ToLower(w) + "\n"
		if _, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte(src)); len(diags) != 0 {
			t.Errorf("%s/%s: the scanner refuses the word: %+v", name, w, diags)
		}
		sql := rename("SELECT 1 AS one FROM gt_t CROSS JOIN gt_v " + strings.ToLower(w))
		if _, _, err := eng.query(sql, nil); err == nil {
			t.Errorf("%s: %s is read as an alias, so it can follow a guarded join only after ON/USING:\n%s", name, w, sql)
		}
	}
}

// checkJoinTailComma pins the one non-keyword the scanner accepts after
// a guarded join: a comma. It ends the FROM item in both shapes,
// whether the fragment ends in a join qualification or in a relation
// name, so each shape returns the rows of the statement that spells
// that grouping with parentheses. The table after the comma is empty
// in half of the cases: if the comma joined it to the fragment's
// relation instead (the LEFT JOIN's right side), rows would survive.
func checkJoinTailComma(t *testing.T, name string, eng leakEngine, rename func(string) string) {
	t.Helper()
	drv := driverFor(config.Config{Dialect: name})
	rows := func(sql string) [][]string {
		t.Helper()
		_, rows, err := eng.query(rename(sql), nil)
		if err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
		return rows
	}
	const sel = "SELECT gt_t.id AS id FROM "
	for _, tc := range []struct{ from, body string }{
		{"gt_t JOIN gt_u ON gt_u.id = gt_t.id", "LEFT JOIN gt_v ON gt_v.id = gt_u.id"},
		{"gt_t", "JOIN gt_v USING (id)"},
		{"gt_t", "CROSS JOIN gt_v"},
	} {
		for _, next := range []string{"gt_e", "gt_u AS w"} {
			src := "-- name: Q :many\n" + sel + tc.from + "\n@if-present(x)\n" + tc.body + "\n@endif\n, " + next + " ORDER BY 1\n"
			f, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte(rename(src)))
			if len(diags) != 0 {
				t.Errorf("%s: the scanner refuses a comma after %q: %+v", name, tc.body, diags)
				continue
			}
			for guards, grouped := range []string{tc.from, tc.from + " " + tc.body} {
				r, err := ast.RenderShape(drv.profile, f.Queries[0], uint64(guards), nil, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				_, got, err := eng.query(r.SQL, leakArgs(r.ParamsSeq))
				if err != nil {
					t.Fatalf("%s: %v\n%s", name, err, r.SQL)
				}
				if strings.Contains(grouped, " JOIN ") {
					grouped = "(" + grouped + ")" // PostgreSQL refuses parentheses around one table
				}
				want := rows(sel + grouped + " CROSS JOIN " + next + " ORDER BY 1")
				if !slices.EqualFunc(got, want, slices.Equal[[]string]) {
					t.Errorf("%s: the comma does not end the FROM item: got %v, want %v\n%s", name, got, want, r.SQL)
				}
				if (len(got) == 0) != (next == "gt_e") {
					t.Errorf("%s: the case is dead: %d rows\n%s", name, len(got), r.SQL)
				}
			}
		}
	}
	// The other reading keeps rows, so the cases above tell them apart.
	if got := rows(sel + "gt_t JOIN gt_u ON gt_u.id = gt_t.id LEFT JOIN (gt_v CROSS JOIN gt_e) ON gt_v.id = gt_u.id ORDER BY 1"); len(got) == 0 {
		t.Errorf("%s: the regrouped statement returns no rows either: the comma cases prove nothing", name)
	}
}

func TestGuardTail_Counterexample_SQLite(t *testing.T) {
	conn, cleanup, err := devdb.AcquireSQLite(context.Background(), devdb.Config{
		SchemaSQL: []string{strings.Join(guardTailSchema(), ";\n") + ";"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	eng := sqliteLeakEngine{conn}
	same := func(s string) string { return s }
	checkGuardTailCases(t, "sqlite", eng, same)
	checkJoinTailWords(t, "sqlite", eng, same)
	checkJoinTailComma(t, "sqlite", eng, same)
}
