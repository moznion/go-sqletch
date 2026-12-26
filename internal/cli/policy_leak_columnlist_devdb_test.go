//go:build devdb

package cli

import (
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/template"
)

// The column-list generator must reach both sides of the rule: a list on
// a designated table is refused with SQLETCH125 whenever the query is
// otherwise scoped, and lists elsewhere stay usable.
func TestPolicyWeaveNoLeak_ColumnListsAreLive(t *testing.T) {
	eng := newPostgresLeakEngine(t)
	d := postgresLeakDialect
	drv := driverFor(config.Config{Dialect: d.name})
	judge := func(raw []byte) (designated, usable bool) {
		lc := newLeakGen(raw, d).generate()
		usable = checkNoLeak(t, d, eng, raw)
		if !designatedListRe.MatchString(lc.src) {
			return false, usable
		}
		fl, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte(lc.src))
		if diagnostics.HasErrors(diags) {
			t.Fatalf("scan: %+v\n%s", diags, lc.src)
		}
		_, _, diags, err := scanChecks(drv, leakPolicies(d, int(raw[0])), fl.Queries[0], 0, false)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(diags, func(d diagnostics.Diagnostic) bool { return d.Code == diagnostics.CodePolicyUnweavable }) {
			t.Errorf("a list on a designated table is not refused: %+v\n%s", diags, lc.src)
		}
		return true, usable
	}
	const refusedSeeds = 7 // columnListSeeds lists them first
	for i, raw := range columnListSeeds() {
		designated, usable := judge(raw)
		if designated != (i < refusedSeeds) || usable == designated {
			t.Errorf("seed %d: designated list %v, usable %v\n%s", i, designated, usable, newLeakGen(raw, d).generate().src)
		}
	}
	for i, want := range []string{"acc AS a(k, id)", "WITH w(s9) AS", ") AS w(s9)"} {
		if src := newLeakGen(columnListSeeds()[refusedSeeds+i], d).generate().src; !strings.Contains(src, want) {
			t.Errorf("seed %d no longer has %q:\n%s", refusedSeeds+i, want, src)
		}
	}
	const n = 400
	refused, usableElsewhere := 0, 0
	for i := range n {
		raw := []byte{columnListSel | byte(i&1), byte(i), byte(i * 7), byte(i * 13), byte(i * 31), byte(i * 61), byte(i * 3), byte(i * 11), byte(i * 17)}
		designated, usable := judge(raw)
		switch {
		case designated:
			refused++
		case usable:
			usableElsewhere++
		}
	}
	if refused < n/4 || usableElsewhere < n/20 {
		t.Errorf("of %d cases %d have a designated list and %d are usable without one; the generator drifted", n, refused, usableElsewhere)
	}
	t.Logf("designated list refused %d, usable without one %d, of %d", refused, usableElsewhere, n)
}
