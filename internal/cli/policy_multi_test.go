package cli

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/policy"
	"github.com/moznion/go-sqletch/internal/template"
)

// The policy-set property (testing.md §7.7): with several policies
// declared, a query's rows, the rows it changes, and its diagnostics are
// those of every policy judged on its own, and they do not depend on the
// order of the declarations.
//
// The expectation is computed in Go from the fixture's rows: each policy
// is a Go predicate, and whether it governs a template follows from the
// table it names and the statement kinds it lists. Every permutation of
// the declarations is then run and compared with that one expectation.

type accRow struct{ id, k, g nint }

// fixtureAcc mirrors leakData's acc rows.
func fixtureAcc() []accRow {
	return []accRow{{nv(1), nv(0), nv(0)}, {nv(2), nv(1), nv(1)}, {nv(3), nv(1), nint{}}}
}

type multiVals struct{ tid, pv, pg, pk, skip int64 }

// poolPolicy is one policy the generator can declare: its predicates are
// independent of each other and each has its own parameter (or none).
type poolPolicy struct {
	name, table, pred, param string
	ord                      func(o orderRow, v multiVals) bool
	acc                      func(a accRow, v multiVals) bool
}

var policyPool = []poolPolicy{
	{name: "tenant", table: "orders", pred: "{}.tenant_id = :tid", param: "tid",
		ord: func(o orderRow, v multiVals) bool { return o.tenant.v == v.tid }},
	{name: "flag", table: "orders", pred: "{}.v = :pv", param: "pv",
		ord: func(o orderRow, v multiVals) bool { return o.v.v == v.pv }},
	{name: "keyed", table: "orders", pred: "{}.k IS NOT NULL",
		ord: func(o orderRow, _ multiVals) bool { return o.k.valid }},
	{name: "grp", table: "acc", pred: "{}.g = :pg", param: "pg",
		acc: func(a accRow, v multiVals) bool { return a.g.valid && a.g.v == v.pg }},
	{name: "akind", table: "acc", pred: "{}.k = :pk", param: "pk",
		acc: func(a accRow, v multiVals) bool { return a.k.valid && a.k.v == v.pk }},
}

var kindSets = [][]dialect.StmtKind{
	nil, // select, update, delete
	{dialect.StmtSelect},
	{dialect.StmtUpdate, dialect.StmtDelete},
	{dialect.StmtDelete},
	{dialect.StmtSelect, dialect.StmtUpdate},
}

func kindIn(set []dialect.StmtKind, k dialect.StmtKind) bool {
	if set == nil {
		return k == dialect.StmtSelect || k == dialect.StmtUpdate || k == dialect.StmtDelete
	}
	return slices.Contains(set, k)
}

type multiTemplate struct {
	sql  string
	kind dialect.StmtKind
	// reads and target name the tables the statement uses.
	reads  []string
	target string
	// hidden: a table is read where the weaver may refuse to weave
	// (a subquery); a refusal is then accepted instead of rows.
	hidden bool
}

var multiTemplates = []multiTemplate{
	{sql: "SELECT h.id AS id FROM orders AS h WHERE h.id <> :skip", kind: dialect.StmtSelect, reads: []string{"orders"}},
	{sql: "SELECT h.id AS hid, a.id AS aid FROM orders AS h JOIN acc AS a ON a.id = h.acc_id WHERE h.id <> :skip", kind: dialect.StmtSelect, reads: []string{"orders", "acc"}},
	{sql: "SELECT a.id AS aid, h.id AS hid FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id WHERE a.id <> :skip", kind: dialect.StmtSelect, reads: []string{"orders", "acc"}},
	{sql: "UPDATE orders SET v = v + 10 WHERE id <> :skip", kind: dialect.StmtUpdate, target: "orders"},
	{sql: "DELETE FROM orders WHERE id <> :skip", kind: dialect.StmtDelete, target: "orders"},
	{sql: "DELETE FROM acc WHERE id <> :skip", kind: dialect.StmtDelete, target: "acc"},
	{sql: "SELECT h.id AS id FROM orders AS h WHERE h.id <> :skip AND h.acc_id IN (SELECT a.id FROM acc AS a)", kind: dialect.StmtSelect, reads: []string{"orders", "acc"}, hidden: true},
	{sql: "SELECT a.id AS id FROM acc AS a WHERE a.id <> :skip", kind: dialect.StmtSelect, reads: []string{"acc"}},
	{sql: "UPDATE acc SET k = k + 10 WHERE id <> :skip", kind: dialect.StmtUpdate, target: "acc"},
	{sql: "INSERT INTO acc (id, k, g) VALUES (:skip + 100, 0, 0)", kind: dialect.StmtInsert, target: "acc"},
}

type multiAnnot struct {
	optOut bool
	name   string
}

type multiCase struct {
	tmpl    int
	pols    []int // indexes into policyPool, distinct
	kinds   []int // per declared policy: index into kindSets
	require []bool
	annots  []multiAnnot
	vals    multiVals
}

func decodeMultiCase(data []byte) multiCase {
	pos := 0
	next := func() int {
		if pos >= len(data) {
			return 0
		}
		pos++
		return int(data[pos-1])
	}
	c := multiCase{tmpl: next() % len(multiTemplates)}
	n := 1 + next()%3
	for range n {
		b := next()
		p := b % len(policyPool)
		for slices.Contains(c.pols, p) {
			p = (p + 1) % len(policyPool)
		}
		c.pols = append(c.pols, p)
		c.kinds = append(c.kinds, (b>>3)%len(kindSets))
		c.require = append(c.require, next()%8 == 0)
	}
	for range []int{0, 0, 1, 2}[next()%4] {
		b := next()
		a := multiAnnot{optOut: b&1 != 0}
		// Mostly a declared policy; else one of the pool that may not
		// be declared, or a name no policy has.
		switch sel := (b >> 1) % 16; {
		case sel < 11:
			a.name = policyPool[c.pols[sel%len(c.pols)]].name
		case sel < 15:
			a.name = policyPool[sel%len(policyPool)].name
		default:
			a.name = "nopol"
		}
		if !slices.Contains(c.annots, a) {
			c.annots = append(c.annots, a)
		}
	}
	v := next()
	c.vals = multiVals{tid: int64(1 + v&1), pv: int64(v >> 1 & 1), pg: int64(v >> 2 & 1), pk: int64(v >> 3 & 1), skip: int64(next() % 40)}
	return c
}

func (c multiCase) source() string {
	var b strings.Builder
	b.WriteString("-- name: Q :many\n")
	for _, a := range c.annots {
		if a.optOut {
			b.WriteString("-- @policy-optout: " + a.name + " (generated)\n")
		} else {
			b.WriteString("-- @policy-apply: " + a.name + "\n")
		}
	}
	return b.String() + multiTemplates[c.tmpl].sql + "\n"
}

// policies builds the declarations in the given order of c.pols.
func (c multiCase) policies(d leakDialect, order []int) []policy.Policy {
	var out []policy.Policy
	for _, i := range order {
		pp := policyPool[c.pols[i]]
		p := policy.Policy{Name: pp.name, Tables: []string{d.rename(pp.table)}, Predicate: pp.pred,
			Kinds: kindSets[c.kinds[i]], RequireAnnotation: c.require[i]}
		if pp.param != "" {
			p.ParamName, p.ParamType = pp.param, d.paramType
		}
		out = append(out, p)
	}
	return out
}

func (c multiCase) String() string {
	var b strings.Builder
	for i, p := range c.pols {
		fmt.Fprintf(&b, "policy %s on %s: %s kinds=%v require_annotation=%t\n", policyPool[p].name, policyPool[p].table,
			policyPool[p].pred, kindSets[c.kinds[i]], c.require[i])
	}
	return fmt.Sprintf("%svalues %+v\n%s", b.String(), c.vals, c.source())
}

func (c multiCase) annotated(name string, optOut bool) bool {
	return slices.Contains(c.annots, multiAnnot{optOut: optOut, name: name})
}

// applies: the policy names a table the statement uses, in a kind it
// lists. The templates read tables only in SELECTs, and write one table.
func (c multiCase) applies(i int) bool {
	t := multiTemplates[c.tmpl]
	pp := policyPool[c.pols[i]]
	return (t.target == pp.table || slices.Contains(t.reads, pp.table)) && kindIn(kindSets[c.kinds[i]], t.kind)
}

// active: the policy restricts this query's rows.
func (c multiCase) active(i int) bool {
	return c.applies(i) && !c.annotated(policyPool[c.pols[i]].name, true)
}

type diagKey struct {
	code   diagnostics.Code
	start  int
	policy string
}

func (k diagKey) String() string { return fmt.Sprintf("%s@%d/%s", k.code, k.start, k.policy) }

// reportedPolicy is the policy a diagnostic's message names (in quotes).
func reportedPolicy(message string) string {
	names := []string{"nopol"}
	for _, pp := range policyPool {
		names = append(names, pp.name)
	}
	for _, n := range names {
		if strings.Contains(message, strconv.Quote(n)) {
			return n
		}
	}
	return "?"
}

// wantDiags are the reports the annotation rules ask for (design 14 §12),
// as (code, position, policy): position = the annotation's index for
// SQLETCH126, -1 (the query's header) for SQLETCH127; the policy is the
// one the annotation names, or the one that asks for an annotation.
func (c multiCase) wantDiags() []diagKey {
	declared := func(name string) (int, bool) {
		for i, p := range c.pols {
			if policyPool[p].name == name {
				return i, true
			}
		}
		return 0, false
	}
	var out []diagKey
	for ai, a := range c.annots {
		i, ok := declared(a.name)
		switch {
		case !ok:
			out = append(out, diagKey{diagnostics.CodePolicyBadOptOut, ai, a.name})
		case !a.optOut && c.annotated(a.name, true):
			out = append(out, diagKey{diagnostics.CodePolicyBadOptOut, ai, a.name})
		case !c.applies(i):
			out = append(out, diagKey{diagnostics.CodePolicyBadOptOut, ai, a.name})
		}
	}
	for i, p := range c.pols {
		name := policyPool[p].name
		if c.require[i] && c.applies(i) && !c.annotated(name, true) && !c.annotated(name, false) {
			out = append(out, diagKey{diagnostics.CodePolicyUnannotated, -1, name})
		}
	}
	return out
}

// wantResult is the query's rows (a SELECT) or the two tables after it
// ran (anything else), computed from the fixture.
func (c multiCase) wantResult() []string {
	v := c.vals
	okOrd := func(o orderRow) bool {
		for i, p := range c.pols {
			if pp := policyPool[p]; pp.ord != nil && c.active(i) && !pp.ord(o, v) {
				return false
			}
		}
		return true
	}
	okAcc := func(a accRow) bool {
		for i, p := range c.pols {
			if pp := policyPool[p]; pp.acc != nil && c.active(i) && !pp.acc(a, v) {
				return false
			}
		}
		return true
	}
	orders, accs := fixtureOrders(), fixtureAcc()
	cell := func(n nint) string {
		if !n.valid {
			return nullCell
		}
		return strconv.FormatInt(n.v, 10)
	}
	var out []string
	switch c.tmpl {
	case 0:
		for _, o := range orders {
			if o.id.v != v.skip && okOrd(o) {
				out = append(out, cell(o.id))
			}
		}
	case 1:
		for _, o := range orders {
			for _, a := range accs {
				if o.acc.valid && o.acc.v == a.id.v && o.id.v != v.skip && okOrd(o) && okAcc(a) {
					out = append(out, cell(o.id)+"|"+cell(a.id))
				}
			}
		}
	case 2:
		for _, a := range accs {
			if a.id.v == v.skip || !okAcc(a) {
				continue
			}
			matched := false
			for _, o := range orders {
				if o.acc.valid && o.acc.v == a.id.v && okOrd(o) {
					matched = true
					out = append(out, cell(a.id)+"|"+cell(o.id))
				}
			}
			if !matched {
				out = append(out, cell(a.id)+"|"+nullCell)
			}
		}
	case 6:
		for _, o := range orders {
			in := false
			for _, a := range accs {
				in = in || (o.acc.valid && o.acc.v == a.id.v && okAcc(a))
			}
			if in && o.id.v != v.skip && okOrd(o) {
				out = append(out, cell(o.id))
			}
		}
	case 7:
		for _, a := range accs {
			if a.id.v != v.skip && okAcc(a) {
				out = append(out, cell(a.id))
			}
		}
	default:
		var no []orderRow
		for _, o := range orders {
			hit := o.id.v != v.skip && okOrd(o)
			switch {
			case c.tmpl == 3 && hit:
				o.v.v += 10
			case c.tmpl == 4 && hit:
				continue
			}
			no = append(no, o)
		}
		var na []accRow
		for _, a := range accs {
			hit := a.id.v != v.skip && okAcc(a)
			switch {
			case c.tmpl == 5 && hit:
				continue
			case c.tmpl == 8 && hit:
				a.k.v += 10
			}
			na = append(na, a)
		}
		if c.tmpl == 9 {
			na = append(na, accRow{nv(v.skip + 100), nv(0), nv(0)})
		}
		for _, o := range no {
			out = append(out, "o|"+cell(o.id)+"|"+cell(o.tenant)+"|"+cell(o.acc)+"|"+cell(o.k)+"|"+cell(o.v))
		}
		for _, a := range na {
			out = append(out, "a|"+cell(a.id)+"|"+cell(a.k)+"|"+cell(a.g))
		}
	}
	slices.Sort(out)
	return out
}

// multiRun is what one order of the declarations did.
type multiRun struct {
	diags   []string // code@position/policy, sorted
	refused bool     // the weaver or Enforce refused the query (SQLETCH125/124)
	woven   []string // name:optedOut:conjuncts, sorted
	result  []string
	ran     bool
}

func permutations(n int) [][]int {
	if n == 1 {
		return [][]int{{0}}
	}
	var out [][]int
	for _, p := range permutations(n - 1) {
		for at := 0; at <= len(p); at++ {
			q := append(append(append([]int(nil), p[:at]...), n-1), p[at:]...)
			out = append(out, q)
		}
	}
	slices.SortFunc(out, slices.Compare)
	return out
}

func runMulti(t *testing.T, d leakDialect, eng leakEngine, c multiCase, order []int) multiRun {
	t.Helper()
	drv := driverFor(config.Config{Dialect: d.name})
	src := d.rename(c.source())
	f, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte(src))
	if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
		t.Fatalf("the template does not scan: %+v\n%s", diags, src)
	}
	q := f.Queries[0]
	// Positions of the annotations, from the scanner.
	position := map[int]int{q.HeaderSpan.Start: -1}
	oi, ai := 0, 0
	for i, a := range c.annots {
		if a.optOut {
			position[q.PolicyOptOuts[oi].Span.Start] = i
			oi++
		} else {
			position[q.PolicyApplies[ai].Span.Start] = i
			ai++
		}
	}
	pols := c.policies(d, order)
	wres, rs, diags, err := scanChecks(drv, pols, q, 0, false)
	if err != nil {
		t.Fatalf("scanChecks: %v\n%s", err, c)
	}
	if len(rs) > 0 {
		tree, err := drv.frontend.Parse(rs[0].SQL)
		if err != nil {
			t.Fatalf("the woven statement does not parse: %v\n%s\n%s", err, rs[0].SQL, c)
		}
		diags = append(diags, policy.Enforce(drv.profile, drv.frontend, pols, wres.Query, tree, rs[0])...)
	}
	var run multiRun
	for _, dg := range diags {
		if dg.Severity != diagnostics.Error {
			continue
		}
		if dg.Code == diagnostics.CodePolicyUnweavable || dg.Code == diagnostics.CodePolicyUnscoped {
			run.refused = true
		}
		pos, ok := position[dg.Span.Start]
		if !ok {
			pos = 1000 + dg.Span.Start
		}
		run.diags = append(run.diags, diagKey{dg.Code, pos, reportedPolicy(dg.Message)}.String())
	}
	slices.Sort(run.diags)
	for _, w := range wres.Woven {
		run.woven = append(run.woven, fmt.Sprintf("%s:%t:%d", w.Policy.Name, w.OptedOut, len(w.Conjuncts)))
	}
	slices.Sort(run.woven)
	if len(run.diags) > 0 {
		return run
	}
	logical := map[string]any{"tid": c.vals.tid, "pv": c.vals.pv, "pg": c.vals.pg, "pk": c.vals.pk, "skip": c.vals.skip}
	args := make([]any, len(rs[0].ParamsSeq))
	for i, name := range rs[0].ParamsSeq {
		v, ok := logical[name]
		if !ok {
			t.Fatalf("the statement binds %q, which this test gives no value\n%s", name, rs[0].SQL)
		}
		args[i] = v
	}
	run.ran = true
	if multiTemplates[c.tmpl].kind == dialect.StmtSelect {
		_, rows, err := eng.query(rs[0].SQL, args)
		if err != nil {
			t.Fatalf("the woven statement fails: %v\n%s\n%s", err, rs[0].SQL, c)
		}
		for _, r := range rows {
			run.result = append(run.result, strings.Join(r, "|"))
		}
		slices.Sort(run.result)
		return run
	}
	// A statement that changes rows: the tables after it, then undone.
	if err := eng.exec("BEGIN", nil); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := eng.exec("ROLLBACK", nil); err != nil {
			t.Fatal(err)
		}
	}()
	if err := eng.exec(rs[0].SQL, args); err != nil {
		t.Fatalf("the woven statement fails: %v\n%s\n%s", err, rs[0].SQL, c)
	}
	for _, dump := range []struct{ tag, sql string }{
		{"o", "SELECT id, tenant_id, acc_id, k, v FROM orders ORDER BY id"},
		{"a", "SELECT id, k, g FROM acc ORDER BY id"},
	} {
		_, rows, err := eng.query(d.rename(dump.sql), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			run.result = append(run.result, dump.tag+"|"+strings.Join(r, "|"))
		}
	}
	slices.Sort(run.result)
	return run
}

type multiOutcome struct {
	ran, refused, reported bool
	refusedReported        bool // refused, with an annotation report beside the refusal
	activeSameTable        int
	optedOut               bool
	perms                  int
}

// checkMultiPolicy runs the case under every order of its declarations
// and compares each run with the expectation.
func checkMultiPolicy(t *testing.T, d leakDialect, eng leakEngine, c multiCase) multiOutcome {
	t.Helper()
	var want []string
	for _, k := range c.wantDiags() {
		want = append(want, k.String())
	}
	slices.Sort(want)
	var wantWoven []string
	perTable := map[string]int{}
	var out multiOutcome
	hiddenActive := false
	for i, p := range c.pols {
		pp := policyPool[p]
		if !c.applies(i) {
			continue
		}
		opted := c.annotated(pp.name, true)
		out.optedOut = out.optedOut || opted
		if !opted {
			perTable[pp.table]++
			hiddenActive = hiddenActive || (multiTemplates[c.tmpl].hidden && pp.table == "acc")
		}
		wantWoven = append(wantWoven, fmt.Sprintf("%s:%t", pp.name, opted))
	}
	slices.Sort(wantWoven)
	for _, n := range perTable {
		out.activeSameTable = max(out.activeSameTable, n)
	}

	var first multiRun
	for pi, order := range permutations(len(c.pols)) {
		run := runMulti(t, d, eng, c, order)
		out.perms++
		if pi == 0 {
			first = run
		} else if !slices.Equal(run.diags, first.diags) || !slices.Equal(run.woven, first.woven) ||
			!slices.Equal(run.result, first.result) || run.ran != first.ran {
			t.Fatalf("declaration order %v changes the outcome:\n%+v\nin the order written:\n%+v\n%s", order, run, first, c)
		}
		// An opted-out policy records no conjunct, refused or not. The
		// rows cannot show this: the record is what explain reports.
		for _, w := range run.woven {
			if parts := strings.Split(w, ":"); parts[1] == "true" && parts[2] != "0" {
				t.Fatalf("order %v: policy %s is opted out and the weaver records %s conjunct(s) for it\n%s", order, parts[0], parts[2], c)
			}
		}
		if run.refused {
			// A table read where nothing can be woven: a refusal instead
			// of rows is allowed, and only there.
			if !hiddenActive {
				t.Fatalf("the query is refused (%v), and no policy restricts a table it reads in a subquery\n%s", run.diags, c)
			}
			// The refusal hides no annotation report: without the
			// refusals themselves, the reports are the expected ones.
			var rest []string
			for _, d := range run.diags {
				if !strings.HasPrefix(d, string(diagnostics.CodePolicyUnweavable)+"@") && !strings.HasPrefix(d, string(diagnostics.CodePolicyUnscoped)+"@") {
					rest = append(rest, d)
				}
			}
			if !slices.Equal(rest, want) {
				t.Fatalf("order %v: beside the refusal the query reports %v, want %v\n%s", order, rest, want, c)
			}
			out.refused = true
			out.refusedReported = out.refusedReported || len(want) > 0
			continue
		}
		if !slices.Equal(run.diags, want) {
			t.Fatalf("order %v reports %v, want %v\n%s", order, run.diags, want, c)
		}
		var woven []string
		for _, w := range run.woven {
			parts := strings.Split(w, ":")
			if parts[1] == "false" && parts[2] == "0" {
				t.Fatalf("order %v: policy %s applies, is not opted out, and has no conjunct\n%s", order, parts[0], c)
			}
			woven = append(woven, parts[0]+":"+parts[1])
		}
		if !slices.Equal(woven, wantWoven) {
			t.Fatalf("order %v: the weaver records %v, want %v\n%s", order, woven, wantWoven, c)
		}
		if len(want) > 0 {
			out.reported = true
			continue
		}
		if wantResult := c.wantResult(); !slices.Equal(run.result, wantResult) {
			t.Fatalf("order %v gives\n%q\nthe policies ask for\n%q\n%s", order, run.result, wantResult, c)
		}
		out.ran = true
	}
	return out
}

func multiCorpus(n int) [][]byte {
	out := make([][]byte, 0, n)
	state := uint64(0x9E3779B97F4A7C15)
	for range n {
		b := make([]byte, 16)
		for i := range b {
			state = state*6364136223846793005 + 1442695040888963407
			b[i] = byte(state >> 56)
		}
		out = append(out, b)
	}
	return out
}

func checkMultiCorpus(t *testing.T, d leakDialect, eng leakEngine, n int) {
	t.Helper()
	var ran, refused, refusedReported, reported, two, three, opted, mutating, perms int
	tmpls := map[int]int{}
	for _, data := range multiCorpus(n) {
		c := decodeMultiCase(data)
		o := checkMultiPolicy(t, d, eng, c)
		perms += o.perms
		switch {
		case o.refused:
			refused++
			if o.refusedReported {
				refusedReported++
			}
		case o.reported:
			reported++
		case o.ran:
			ran++
			tmpls[c.tmpl]++
			if multiTemplates[c.tmpl].kind != dialect.StmtSelect {
				mutating++
			}
			if o.activeSameTable >= 2 {
				two++
			}
			if o.activeSameTable >= 3 {
				three++
			}
			if o.optedOut {
				opted++
			}
		}
	}
	requireFixture(t, d, eng, "policy set corpus")
	t.Logf("cases %d, runs %d: executed %d (changing rows %d, two policies on one table %d, three %d, with an opt-out %d), reported %d, refused %d (with an annotation report beside the refusal %d); templates %v",
		n, perms, ran, mutating, two, three, opted, reported, refused, refusedReported, tmpls)
	for _, c := range []struct {
		name      string
		got, want int
	}{
		{"executed and compared", ran, n * 30 / 100},
		{"statements that change rows", mutating, n * 10 / 100},
		{"two policies restricting one table", two, n * 4 / 100},
		{"with an honored opt-out", opted, n * 2 / 100},
		{"annotation reports", reported, n * 20 / 100},
		{"more than one order", perms, n * 5 / 2},
		// Only a dialect that cannot weave the subquery refuses at all.
		{"refusals with an annotation report beside them", refusedReported, refused / 4},
	} {
		if c.got < c.want {
			t.Errorf("%s: %d, want at least %d of %d", c.name, c.got, c.want, n)
		}
	}
	for i := range multiTemplates {
		if tmpls[i] == 0 {
			t.Errorf("template %d was never executed", i)
		}
	}
}

// fixedMultiCases are the cases the property is about, written out.
func fixedMultiCases() []multiCase {
	v := multiVals{tid: 1, pv: 1, pg: 1, pk: 1, skip: 3}
	return []multiCase{
		// Three policies on one table, all restricting.
		{tmpl: 0, pols: []int{0, 1, 2}, kinds: []int{0, 0, 0}, require: []bool{false, false, false}, vals: v},
		// Policies on both tables of a join; one is opted out.
		{tmpl: 1, pols: []int{3, 0, 4}, kinds: []int{0, 0, 0}, require: []bool{false, false, false},
			annots: []multiAnnot{{optOut: true, name: "grp"}}, vals: v},
		// An earlier policy that does not apply (delete only) before two that do.
		{tmpl: 2, pols: []int{1, 0, 3}, kinds: []int{3, 0, 1}, require: []bool{false, false, false}, vals: v},
		// A bad annotation for the first policy, and one for the last.
		{tmpl: 0, pols: []int{3, 0, 4}, kinds: []int{0, 0, 0}, require: []bool{false, false, false},
			annots: []multiAnnot{{optOut: true, name: "grp"}, {optOut: true, name: "akind"}}, vals: v},
		// The first policy needs an annotation and has none; the second
		// has both.
		{tmpl: 4, pols: []int{0, 1}, kinds: []int{0, 0}, require: []bool{true, false},
			annots: []multiAnnot{{name: "flag"}, {optOut: true, name: "flag"}}, vals: v},
		// An update restricted by two policies, one of them for updates only.
		{tmpl: 3, pols: []int{2, 0, 1}, kinds: []int{2, 0, 1}, require: []bool{false, true, false},
			annots: []multiAnnot{{name: "tenant"}}, vals: v},
		{tmpl: 5, pols: []int{3, 4}, kinds: []int{0, 3}, require: []bool{false, false}, vals: v},
		{tmpl: 8, pols: []int{4, 3, 0}, kinds: []int{4, 0, 0}, require: []bool{false, false, false}, vals: v},
		// No policy covers an insert.
		{tmpl: 9, pols: []int{3, 4}, kinds: []int{0, 0}, require: []bool{true, true}, vals: v},
		// A table read in a subquery.
		{tmpl: 6, pols: []int{0, 3}, kinds: []int{0, 0}, require: []bool{false, false}, vals: v},
		// The same, and the policy on the outer table asks for an
		// annotation the query lacks: where the subquery's policy refuses
		// the query, the report for the other policy still comes.
		{tmpl: 6, pols: []int{3, 0}, kinds: []int{0, 0}, require: []bool{false, true}, vals: v},
		// And an annotation naming no policy beside the refusal.
		{tmpl: 6, pols: []int{0, 3}, kinds: []int{0, 0}, require: []bool{false, false},
			annots: []multiAnnot{{optOut: true, name: "nopol"}}, vals: v},
	}
}

func checkFixedMultiCases(t *testing.T, d leakDialect, eng leakEngine) {
	t.Helper()
	// What each case must come to, so that it stays the case it is.
	type want struct {
		ran, reported bool
		rows          int
	}
	wants := []want{
		{ran: true, rows: 6}, {ran: true, rows: 6}, {ran: true, rows: 6}, {reported: true}, {reported: true},
		{ran: true, rows: 39}, {ran: true, rows: 38}, {ran: true, rows: 39}, {ran: true, rows: 40}, {}, {}, {},
	}
	for i, c := range fixedMultiCases() {
		o := checkMultiPolicy(t, d, eng, c)
		w := wants[i]
		if i == 9 {
			if !o.ran && !o.refused {
				t.Errorf("case %d neither ran nor was refused\n%s", i, c)
			}
			continue
		}
		if i >= 10 {
			// Refused where the subquery cannot be woven (then with the
			// annotation report beside the refusal), reported elsewhere.
			if !o.reported && !o.refusedReported {
				t.Errorf("case %d: no annotation report was compared (%+v)\n%s", i, o, c)
			}
			continue
		}
		if o.ran != w.ran || o.reported != w.reported {
			t.Errorf("case %d: ran=%t reported=%t, want %+v\n%s", i, o.ran, o.reported, w, c)
		}
		if w.ran && len(c.wantResult()) != w.rows {
			t.Errorf("case %d: the expectation has %d rows, want %d\n%s", i, len(c.wantResult()), w.rows, c)
		}
		requireFixture(t, d, eng, c.String())
	}
}

func TestPolicySet_FixedCases_SQLite(t *testing.T) {
	checkFixedMultiCases(t, sqliteLeakDialect, newSQLiteLeakEngine(t))
}

func TestPolicySet_GeneratorIsLive_SQLite(t *testing.T) {
	checkMultiCorpus(t, sqliteLeakDialect, newSQLiteLeakEngine(t), 2000)
}

// FuzzPolicySetOrder_SQLite: with one to three policies declared, the
// rows a query returns or changes and the reports it gets are those of
// each policy judged on its own, in every order of the declarations.
func FuzzPolicySetOrder_SQLite(f *testing.F) {
	for _, data := range multiCorpus(8) {
		f.Add(data)
	}
	f.Add([]byte{})
	eng := newSQLiteLeakEngine(f)
	f.Fuzz(func(t *testing.T, data []byte) {
		checkMultiPolicy(t, sqliteLeakDialect, eng, decodeMultiCase(data))
	})
}
