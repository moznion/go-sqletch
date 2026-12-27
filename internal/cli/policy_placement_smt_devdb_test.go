//go:build devdb

package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

// TestSMTPlacement_ReplayPostgres checks the solver's SQL model against
// real PostgreSQL (testing.md §7.4): the solver's verdicts hold for the
// engine only as far as the model evaluates a join tree the way the
// engine does. $SQLETCH_SMT_REPLAY holds cases written by
// `judge.py replay`: tables with random rows, a woven or original
// statement in the weaver's textual form, and the rows the model says
// it returns. It does nothing in an ordinary test run.
func TestSMTPlacement_ReplayPostgres(t *testing.T) {
	in := os.Getenv("SQLETCH_SMT_REPLAY")
	if in == "" {
		t.Skip("set SQLETCH_SMT_REPLAY (see tools/placement-smt/README.md)")
	}
	raw, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Setup  []string `json:"setup"`
		Tables []string `json:"tables"`
		SQL    string   `json:"sql"`
		Want   [][]*int `json:"want"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	eng := newPostgresLeakEngine(t)
	render := func(rows [][]string) []string {
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			out = append(out, strings.Join(r, ","))
		}
		slices.Sort(out)
		return out
	}
	replayed, unsupported, nonEmpty, nullExtended := 0, 0, 0, 0
	for i, c := range cases {
		for _, tbl := range []string{"O", "P", "Q", "R"} {
			if err := eng.exec("DROP TABLE IF EXISTS pg_temp."+tbl, nil); err != nil {
				t.Fatal(err)
			}
		}
		for _, s := range c.Setup {
			if err := eng.exec(s, nil); err != nil {
				t.Fatalf("case %d: %s: %v", i, s, err)
			}
		}
		_, rows, err := eng.query(c.SQL, nil)
		if err != nil {
			// PostgreSQL refuses a FULL JOIN whose condition is neither
			// merge- nor hash-joinable; the model has no such limit.
			if strings.Contains(err.Error(), "FULL JOIN is only supported") {
				unsupported++
				continue
			}
			t.Fatalf("case %d: %s: %v", i, c.SQL, err)
		}
		want := make([][]string, 0, len(c.Want))
		for _, r := range c.Want {
			cells := make([]string, 0, len(r))
			for _, v := range r {
				if v == nil {
					cells = append(cells, nullCell)
					nullExtended++
				} else {
					cells = append(cells, fmt.Sprint(*v))
				}
			}
			want = append(want, cells)
		}
		replayed++
		if len(want) > 0 {
			nonEmpty++
		}
		if got, w := render(rows), render(want); !slices.Equal(got, w) {
			t.Errorf("case %d: the model and PostgreSQL disagree\n%s;\n%s;\n engine %q\n model  %q",
				i, strings.Join(c.Setup, ";\n"), c.SQL, got, w)
		}
	}
	t.Logf("%d cases replayed (%d with rows, %d null-extended cells), %d refused by PostgreSQL", replayed, nonEmpty, nullExtended, unsupported)
	// A replay that compares only empty results proves nothing.
	if replayed < len(cases)/2 || nonEmpty < replayed/2 || nullExtended < replayed/10 {
		t.Errorf("the replay is too thin to validate the model")
	}
}
