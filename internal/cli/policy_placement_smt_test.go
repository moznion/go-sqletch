package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/policy"
	"github.com/moznion/go-sqletch/internal/template"
)

// The SMT check (tools/placement-smt, docs/development/testing.md §7.4)
// judges where the weaver puts a tenant conjunct in a join tree. The
// solver must judge the weaver itself, never a restatement of its
// rules, so this file is the bridge: it weaves the solver's FROM
// clauses with policy.Weave and reports where each conjunct landed.
//
// A case is `SELECT 1 AS one FROM <from> WHERE TRUE`. Relations are
// `O AS r0`, `P AS r1`, …; O is the designated table; join n's ON
// predicate is the marker `n=n`, which names the join in the woven text.

var (
	smtOnRe    = regexp.MustCompile(`\b(\d+)=(\d+)((?: AND \(r\d+\.tid = \?\))+)`)
	smtConjRe  = regexp.MustCompile(`\(r(\d+)\.tid = \?\)`)
	smtWhereRe = regexp.MustCompile(` WHERE ((?:\(r\d+\.tid = \?\) AND )*)TRUE$`)
)

// smtDialects are the dialects whose join grammar the model is checked
// against a real engine for (testing.md §7.4). MySQL is not among them.
var smtDialects = []string{"postgres", "sqlite"}

type smtCase struct {
	From     string `json:"from"`
	Explicit bool   `json:"explicit"` // every nested right operand is parenthesized
}

// smtPlacement weaves one case. placement maps a relation index to
// "WHERE" or to the number of the join whose ON clause received the
// conjunct; status is "woven", "refused" (the weaver gave a
// diagnostic), or "skip" (the dialect does not parse the FROM clause).
// A woven text smtReadPlacement cannot describe exactly is a test
// failure: an unexplained conjunct must never be dropped silently.
func smtPlacement(t *testing.T, dialectName string, c smtCase) (placement map[string]string, status string) {
	t.Helper()
	drv := driverFor(config.Config{Dialect: dialectName})
	pol := []policy.Policy{{Name: "tenant", Tables: []string{"O", "o"}, Predicate: "{}.tid = :tid", ParamName: "tid", ParamType: "bigint"}}
	if dialectName == "postgres" {
		pol[0].Tables = []string{"o"} // unquoted names fold
	}
	sql := "SELECT 1 AS one FROM " + c.From + " WHERE TRUE"
	// SQLite has no unparenthesized nested right operand
	// (a LEFT JOIN b JOIN c ON p ON q).
	if _, err := drv.frontend.Parse(sql); err != nil || (dialectName == "sqlite" && !c.Explicit) {
		return nil, "skip"
	}
	f, diags := template.NewScanner(drv.profile).ScanFile("t.sql", []byte("-- name: Q :many\n"+sql+"\n"))
	if diagnostics.HasErrors(diags) {
		t.Fatalf("scan %s: %+v", sql, diags)
	}
	w := policy.Weave(drv.profile, drv.frontend, pol, f.Queries[0])
	if len(w.Diags) != 0 {
		return nil, "refused"
	}
	r, err := ast.Render(drv.profile, w.Query, nil)
	if err != nil {
		t.Fatal(err)
	}
	placement, err = smtReadPlacement(c.From, strings.ReplaceAll(strings.TrimSpace(r.SQL), "$1", "?"))
	if err != nil {
		t.Fatalf("%s: %v", dialectName, err)
	}
	return placement, "woven"
}

// smtReadPlacement reads, from the woven statement of a case, where the
// conjunct of each designated occurrence landed. The solver judges the
// query this map describes, so the map must describe the woven text
// exactly: every conjunct is read, a relation has one conjunct in one
// place, and the text rebuilt from the map equals the woven text. Any
// difference is an error, never a best guess.
func smtReadPlacement(from, woven string) (map[string]string, error) {
	placement := map[string]string{}
	// place records one conjunct; a second one for the same relation
	// would overwrite the first, and the solver would judge a query
	// with one conjunct where the weaver wrote two.
	place := func(rel, where string) error {
		if prev, dup := placement[rel]; dup {
			return fmt.Errorf("relation r%s has a conjunct in two places (%s and %s):\n%s", rel, smtPlace(prev), smtPlace(where), woven)
		}
		placement[rel] = where
		return nil
	}
	rebuilt := from
	for _, m := range smtOnRe.FindAllStringSubmatch(woven, -1) {
		for _, cj := range smtConjRe.FindAllStringSubmatch(m[3], -1) {
			if err := place(cj[1], m[1]); err != nil {
				return nil, err
			}
		}
		rebuilt = regexp.MustCompile(`\b`+m[1]+`=`+m[2]+`\b`).ReplaceAllString(rebuilt, m[1]+"="+m[2]+m[3])
	}
	wm := smtWhereRe.FindStringSubmatch(woven)
	if wm == nil {
		return nil, fmt.Errorf("woven text has no recognizable WHERE clause:\n%s", woven)
	}
	for _, cj := range smtConjRe.FindAllStringSubmatch(wm[1], -1) {
		if err := place(cj[1], "WHERE"); err != nil {
			return nil, err
		}
	}
	if want := "SELECT 1 AS one FROM " + rebuilt + " WHERE " + wm[1] + "TRUE"; want != woven {
		return nil, fmt.Errorf("the placements %v do not account for the woven text:\n got %s\nwant %s", placement, woven, want)
	}
	if n := strings.Count(from, "O AS r"); len(placement) != n {
		return nil, fmt.Errorf("%d designated occurrences, %d conjuncts: %s", n, len(placement), woven)
	}
	return placement, nil
}

func smtPlace(p string) string {
	if p == "WHERE" {
		return "the WHERE clause"
	}
	return "the ON clause of join " + p
}

// A woven text the placement map cannot describe exactly is refused.
// The first case is the dangerous one: a conjunct in a LEFT JOIN's ON
// and again in WHERE discards the null-extended rows, and a map with
// one entry per relation would hide the second conjunct from the solver.
func TestSMTPlacement_ReadRefusesWhatItCannotDescribe(t *testing.T) {
	const from = "P AS r0 LEFT JOIN O AS r1 ON 0=0"
	ok := "SELECT 1 AS one FROM P AS r0 LEFT JOIN O AS r1 ON 0=0 AND (r1.tid = ?) WHERE TRUE"
	if pl, err := smtReadPlacement(from, ok); err != nil || len(pl) != 1 || pl["1"] != "0" {
		t.Fatalf("well-formed woven text: %v, %v", pl, err)
	}
	for _, tc := range []struct{ name, from, woven, want string }{
		{"ON and WHERE", from,
			"SELECT 1 AS one FROM P AS r0 LEFT JOIN O AS r1 ON 0=0 AND (r1.tid = ?) WHERE (r1.tid = ?) AND TRUE",
			"two places (the ON clause of join 0 and the WHERE clause)"},
		{"two ON clauses", "P AS r0 LEFT JOIN O AS r1 ON 0=0 LEFT JOIN Q AS r2 ON 1=1",
			"SELECT 1 AS one FROM P AS r0 LEFT JOIN O AS r1 ON 0=0 AND (r1.tid = ?) LEFT JOIN Q AS r2 ON 1=1 AND (r1.tid = ?) WHERE TRUE",
			"two places (the ON clause of join 0 and the ON clause of join 1)"},
		{"twice in one ON", from,
			"SELECT 1 AS one FROM P AS r0 LEFT JOIN O AS r1 ON 0=0 AND (r1.tid = ?) AND (r1.tid = ?) WHERE TRUE",
			"two places (the ON clause of join 0 and the ON clause of join 0)"},
		{"twice in WHERE", "O AS r0",
			"SELECT 1 AS one FROM O AS r0 WHERE (r0.tid = ?) AND (r0.tid = ?) AND TRUE",
			"two places (the WHERE clause and the WHERE clause)"},
		{"no conjunct", from,
			"SELECT 1 AS one FROM P AS r0 LEFT JOIN O AS r1 ON 0=0 WHERE TRUE",
			"1 designated occurrences, 0 conjuncts"},
		{"conjunct in an unknown shape", from,
			"SELECT 1 AS one FROM P AS r0 LEFT JOIN O AS r1 ON (r1.tid = ?) AND 0=0 WHERE TRUE",
			"do not account for the woven text"},
		{"conjunct for an undesignated relation", from,
			"SELECT 1 AS one FROM P AS r0 LEFT JOIN O AS r1 ON 0=0 AND (r1.tid = ?) WHERE (r0.tid = ?) AND TRUE",
			"1 designated occurrences, 2 conjuncts"},
		{"no WHERE", from,
			"SELECT 1 AS one FROM P AS r0 LEFT JOIN O AS r1 ON 0=0 AND (r1.tid = ?)",
			"no recognizable WHERE clause"},
	} {
		pl, err := smtReadPlacement(tc.from, tc.woven)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, %v; want an error containing %q", tc.name, pl, err, tc.want)
		}
	}
}

// The bridge reads placements the way the solver expects. Without
// this, a change to the woven text's shape would only show up in the
// nightly run.
func TestSMTPlacement_Bridge(t *testing.T) {
	for _, tc := range []struct {
		from   string
		status string
		want   map[string]string
	}{
		{"O AS r0", "woven", map[string]string{"0": "WHERE"}},
		{"P AS r0 JOIN O AS r1 ON 0=0", "woven", map[string]string{"1": "WHERE"}},
		{"P AS r0 LEFT JOIN O AS r1 ON 0=0", "woven", map[string]string{"1": "0"}},
		{"O AS r0 LEFT JOIN O AS r1 ON 0=0", "woven", map[string]string{"0": "WHERE", "1": "0"}},
		{"P AS r0 LEFT JOIN ( O AS r1 JOIN Q AS r2 ON 1=1 ) ON 0=0", "woven", map[string]string{"1": "1"}}, // its own join's ON
		{"P AS r0 NATURAL LEFT JOIN O AS r1", "refused", nil},
		{"O AS r0 CROSS JOIN P AS r1", "woven", map[string]string{"0": "WHERE"}},
	} {
		for _, d := range smtDialects {
			got, status := smtPlacement(t, d, smtCase{From: tc.from, Explicit: true})
			if status != tc.status || len(got) != len(tc.want) {
				t.Errorf("%s %q: %s %v, want %s %v", d, tc.from, status, got, tc.status, tc.want)
				continue
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("%s %q: %v, want %v", d, tc.from, got, tc.want)
				}
			}
		}
	}
	if _, status := smtPlacement(t, "sqlite", smtCase{From: "P AS r0 LEFT JOIN O AS r1 JOIN Q AS r2 ON 1=1 ON 0=0"}); status != "skip" {
		t.Errorf("SQLite has no unparenthesized nested right operand: %s", status)
	}
}

// TestSMTPlacement_Dump writes the weaver's placements for the cases in
// $SQLETCH_SMT_CASES to $SQLETCH_SMT_PLACEMENTS: per dialect, one entry
// per case, a placement object or a status string. It is the first half
// of the SMT workflow and does nothing in an ordinary test run.
func TestSMTPlacement_Dump(t *testing.T) {
	in, out := os.Getenv("SQLETCH_SMT_CASES"), os.Getenv("SQLETCH_SMT_PLACEMENTS")
	if in == "" || out == "" {
		t.Skip("set SQLETCH_SMT_CASES and SQLETCH_SMT_PLACEMENTS (see tools/placement-smt/README.md)")
	}
	raw, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	var cases []smtCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	res := map[string][]any{}
	for _, d := range smtDialects {
		count := map[string]int{}
		for _, c := range cases {
			pl, status := smtPlacement(t, d, c)
			count[status]++
			if status == "woven" {
				res[d] = append(res[d], pl)
			} else {
				res[d] = append(res[d], status)
			}
		}
		t.Logf("%s: woven %d, refused %d, skipped %d", d, count["woven"], count["refused"], count["skip"])
		if count["woven"] == 0 {
			t.Errorf("%s: nothing was woven", d)
		}
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, b, 0o644); err != nil {
		t.Fatal(err)
	}
}
