package policy

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/template"
)

// relationOutcome is what one model did, for the liveness counts.
type relationOutcome struct {
	weaverRefused bool
	refused       int // policies that refused the query (SQLETCH134)
	applied       int // policies woven into it
	exempt        int // policies an opt-out exempted
	badOptOut     int // SQLETCH126
	clean         bool
}

// weaverMayRefuse are the forms in which the weaver cannot place a
// conjunct for a designated relation and says so (SQLETCH125): the
// target of a DELETE inside a CTE, the target of a row-modifying
// conflict arm, and a read in an INSERT's SELECT body; on MySQL also a
// read in a subquery, which only PostgreSQL weaves. In every other
// form a refusal by the weaver is a failure, so an implementation that
// refuses everything does not pass.
var weaverMayRefuse = map[int]bool{formDeleteCTE: true, formUpsert: true, formInsertSelect: true}

// checkRelationCoverage judges one model on three layers.
//
// Catalog: the closures the catalog holds (inheritance ancestors, what
// each view reads, unknown reads) equal the model's, and do not depend
// on OIDs, on the order of tables or edges, or on a repeated edge.
//
// Policy: for every policy, the query is refused with SQLETCH134 exactly
// when a governed use names an undesignated relation that returns rows
// of a designated one (D(P) ∩ D(T) ≠ ∅, or a view over such a relation,
// or a relation the catalog cannot answer for); an opt-out is honored
// exactly when the policy applies; nothing else is reported.
//
// Both directions are compared, so neither "never refuses" nor "always
// refuses" passes.
func checkRelationCoverage(t *testing.T, m relModel) relationOutcome {
	t.Helper()
	var out relationOutcome
	fail := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("%s\nmodel:\n%s", fmt.Sprintf(format, args...), m)
	}

	// ---- catalog layer ----
	// The MySQL catalog is the snapshot's: what shares rows there is a
	// table option only the snapshot reads, so a hand-written catalog
	// could not show one that leaves it out.
	snapshot := func() *cache.Catalog {
		if m.mysql {
			return m.aged(mysqlSnapshot(t, m))
		}
		return m.catalog(false)
	}
	cat, shuffled := snapshot(), m.catalog(true)
	if m.age == ageCurrent {
		if got, want := factsOf(cat), m.facts(); !reflect.DeepEqual(got, want) {
			fail("the catalog's closures differ from the model's:\n got %+v\nwant %+v", got, want)
		}
	}
	if a, b := factsOf(cat), factsOf(shuffled); !reflect.DeepEqual(a, b) {
		fail("the catalog depends on OIDs or on the order of tables and edges:\n%+v\n%+v", a, b)
	}
	if m.age == ageCurrent && len(cat.Inherits) > 0 {
		// Recording the same edges again changes nothing.
		before, _ := json.Marshal(cat)
		again := snapshot()
		direct := map[cache.RelName][]cache.RelName{}
		for _, in := range again.Inherits {
			direct[in.Child] = in.Parents
		}
		version := again.Inheritance
		again.SetInherits(direct)
		again.Inheritance = version
		if after, _ := json.Marshal(again); string(before) != string(after) {
			fail("recording the inheritance twice changes the catalog:\n%s\n%s", before, after)
		}
	}

	// ---- policy layer ----
	pols := m.policies()
	src := m.source()
	f, diags := template.NewScanner(m.profile()).ScanFile("model.sql", []byte(src))
	if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
		fail("the model's template does not scan: %+v", diags)
	}
	q := f.Queries[0]
	if vd := Validate(m.profile(), m.frontend(), pols, "sqletch.yaml"); len(vd) != 0 {
		fail("the model's policies are invalid: %+v", vd)
	}

	verdicts := make([]modelVerdict, len(m.pols))
	anyApplies := false
	for i, p := range m.pols {
		verdicts[i] = m.verdict(p)
		anyApplies = anyApplies || (verdicts[i].applies && m.optOut != i+1)
	}

	res := Weave(m.profile(), m.frontend(), pols, q)
	if diagnostics.HasErrors(res.Diags) {
		for _, d := range res.Diags {
			if d.Code != diagnostics.CodePolicyUnweavable {
				fail("the weaver reports %s: %s", d.Code, d.Message)
			}
		}
		if mayRefuse := weaverMayRefuse[m.form] || (m.mysql && m.form == formExists); !mayRefuse || !anyApplies {
			fail("the weaver refuses a query it must weave or leave alone: %+v", res.Diags)
		}
		out.weaverRefused = true
		return out
	}

	want := m.wantReports()
	for i, v := range verdicts {
		switch {
		case m.optOut == i+1 && (v.applies || v.refuse):
			out.exempt++
		case m.optOut != i+1 && v.refuse:
			out.refused++
		}
		if v.applies && m.optOut != i+1 {
			out.applied++
		}
	}
	out.badOptOut = len(want) - out.refused
	out.clean = len(want) == 0

	// An opted-out policy contributes no conjunct. The enforcement pass
	// skips such a policy, so its reports cannot show a predicate woven
	// for it: the weaver's own record is read. A policy that applies only
	// through the catalog (a view, a child) has no entry at all.
	// Every other policy that applies by name stays woven.
	conjuncts := map[string]int{}
	for _, w := range res.Woven {
		conjuncts[w.Policy.Name] += len(w.Conjuncts)
	}
	for i, p := range m.pols {
		switch n := conjuncts[p.name]; {
		case m.optOut == i+1 && n > 0:
			fail("policy %s is opted out and the weaver records %d conjunct(s) for it", p.name, n)
		case m.optOut != i+1 && verdicts[i].applies && n == 0:
			fail("policy %s applies, is not opted out, and the weaver records no conjunct for it", p.name)
		}
	}

	// Once per catalog. One report per policy, each naming its policy,
	// in order: the lists are compared as they are, not sorted. Both
	// equal the model's, so they equal each other, and the reports do not
	// change with OIDs or the order of tables and edges.
	for i, c := range []*cache.Catalog{cat, shuffled} {
		if got := relationDiags(t, m, pols, res.Query, c); !slices.Equal(got, want) {
			fail("catalog %d: enforcement reports %q, the model wants %q", i, got, want)
		}
	}
	return out
}

// wantReports is what the specification asks the enforcement pass to
// report for the model's query, as "<code> <policy>". The order is the
// pass's: the annotations first, then one refusal per policy in the
// order the policies are declared.
func (m relModel) wantReports() []string {
	var want []string
	if m.optOut == len(m.pols)+1 {
		want = append(want, "SQLETCH126 no_such_policy")
	}
	for i, p := range m.pols {
		if v := m.verdict(p); m.optOut == i+1 && !v.applies && !v.refuse {
			want = append(want, "SQLETCH126 "+p.name)
		}
	}
	for i, p := range m.pols {
		if m.optOut != i+1 && m.verdict(p).refuse {
			want = append(want, "SQLETCH134 "+p.name)
		}
	}
	return want
}

// relationDiags runs the catalog-aware enforcement on the woven query
// and returns "<code> <policy>" per diagnostic, in the order reported.
func relationDiags(t *testing.T, m relModel, pols []Policy, q *template.QueryTemplate, cat *cache.Catalog) []string {
	t.Helper()
	r, err := ast.Render(m.profile(), q, nil)
	if err != nil {
		t.Fatalf("render: %v\nmodel:\n%s", err, m)
	}
	tree, err := m.frontend().Parse(r.SQL)
	if err != nil {
		t.Fatalf("the woven statement does not parse: %v\n%s\nmodel:\n%s", err, r.SQL, m)
	}
	diags := EnforceWithCatalog(m.profile(), m.frontend(), pols, q, tree, r, cat)
	// Relations read once and used again give the same reports: using
	// them changes nothing in them.
	rel := NewCatalogRelations(m.profile(), cat)
	for range 2 {
		if again := EnforceWithRelations(m.profile(), m.frontend(), pols, q, tree, r, rel); !reflect.DeepEqual(again, diags) {
			t.Fatalf("shared relations report\n%+v\na fresh read of the catalog reports\n%+v\nmodel:\n%s", again, diags, m)
		}
	}
	var out []string
	for _, d := range diags {
		name := "?"
		for _, cand := range append(policyNames(pols), "no_such_policy") {
			if strings.Contains(d.Message, `"`+cand+`"`) {
				name = cand
			}
		}
		out = append(out, string(d.Code)+" "+name)
	}
	return out
}

func policyNames(pols []Policy) []string {
	var out []string
	for _, p := range pols {
		out = append(out, p.Name)
	}
	return out
}

// ---- the fixed cases ----

type fixedRelationCase struct {
	name string
	m    relModel
	want []string // "<code> <policy>", in the order reported
}

func plainTable(parents ...int) modelRel { return modelRel{kind: relPlain, parents: parents} }
func viewOver(reads ...int) modelRel     { return modelRel{view: true, reads: reads} }

// named gives the relations their default names (t<i>, v<i>).
func named(rels ...modelRel) []modelRel {
	for i := range rels {
		prefix := "t"
		if rels[i].view {
			prefix = "v"
		}
		if rels[i].name == "" {
			rels[i].schema, rels[i].name = "public", prefix+fmt.Sprint(i)
		}
	}
	return rels
}

func onePolicy(designated ...int) []modelPolicy {
	return []modelPolicy{{name: "pol0", designated: designated}}
}

func fixedRelationCases() []fixedRelationCase {
	const refused = "SQLETCH134 pol0"
	// 0 = P, 1 = Q, 2 = C inherits both, 3 = a view over Q.
	diamond := named(plainTable(), plainTable(), plainTable(0, 1), viewOver(1))
	// 0 = P, 1 = C1, 2 = C2: two children of one parent.
	siblings := named(plainTable(), plainTable(0), plainTable(0))
	// 0 parent, 1 child, 2 grandchild, 3 view over the grandchild, 4 view
	// over that view, 5 view over the parent, 6 view over that view.
	chain := named(plainTable(), plainTable(0), plainTable(1), viewOver(2), viewOver(3), viewOver(0), viewOver(5))
	// 0 partitioned parent, 1 its partition, 2 an unrelated table.
	partitioned := named(modelRel{kind: relPartitioned}, modelRel{kind: relPartition, parents: []int{0}}, plainTable())
	// 0 parent, 1 child, 2 a view over the child.
	childView := named(plainTable(), plainTable(0), viewOver(1))

	sel := func(rels []modelRel, pols []modelPolicy, r int) relModel {
		return relModel{rels: rels, pols: pols, form: formSelect, r: r, s: 0}
	}
	// MySQL: 0 and 1 = MERGE tables, 2 = a member of 0, 3 = a member of
	// both, 4 = a MERGE table without members, 5 = an ordinary table, 6 = a
	// view over 0, 7 = a view over that view, 8 = a view over member 2.
	merges := named(modelRel{kind: relMerge}, modelRel{kind: relMerge}, plainTable(0), plainTable(0, 1),
		modelRel{kind: relMerge}, plainTable(), viewOver(0), viewOver(6), viewOver(2))
	// The same, but member 3 declares its columns in the other order, so
	// both MERGE tables mix its columns.
	mixed := slices.Clone(merges)
	mixed[3].swapped = true
	// Every table the other way round: nothing is mixed.
	turned := slices.Clone(merges)
	for i := range turned {
		turned[i].swapped = !turned[i].view
	}
	my := func(m relModel) relModel { m.mysql = true; return m }
	aged := func(m relModel, age catalogAge) relModel { m.age = age; return m }

	return []fixedRelationCase{
		// C inherits P and Q, only P designated: Q returns C's rows.
		{"shared child: the other parent", sel(diamond, onePolicy(0), 1), []string{refused}},
		{"shared child: a view over the other parent", sel(diamond, onePolicy(0), 3), []string{refused}},
		{"shared child: the child itself", sel(diamond, onePolicy(0), 2), []string{refused}},
		// P's children C1 and C2, only C1 designated: C2 holds other rows.
		{"siblings: the other child is not refused", sel(siblings, onePolicy(1), 2), nil},
		{"siblings: the common parent is refused", sel(siblings, onePolicy(1), 0), []string{refused}},
		// Parent, child, grandchild and views, in both directions.
		{"chain: parent designated, grandchild read", sel(chain, onePolicy(0), 2), []string{refused}},
		{"chain: parent designated, view of a view of the grandchild read", sel(chain, onePolicy(0), 4), []string{refused}},
		{"chain: grandchild designated, parent read", sel(chain, onePolicy(2), 0), []string{refused}},
		{"chain: grandchild designated, view of a view of the parent read", sel(chain, onePolicy(2), 6), []string{refused}},
		{"chain: grandchild designated, child read", sel(chain, onePolicy(2), 1), []string{refused}},
		// A partitioned parent carries no inheritance mark of its own.
		{"partition of a designated partitioned table", sel(partitioned, onePolicy(0), 1), []string{refused}},
		{"partitioned parent of a designated partition", sel(partitioned, onePolicy(1), 0), []string{refused}},
		{"table beside a partitioned hierarchy", sel(partitioned, onePolicy(0), 2), nil},
		{"partition, catalog without the inheritance record", aged(sel(partitioned, onePolicy(0), 1), ageNoInheritance), []string{refused}},
		// An old catalog that holds view reads and no inheritance: the
		// child and the view over it are treated alike.
		{"old catalog: the child", aged(sel(childView, onePolicy(0), 1), ageNoInheritance), []string{refused}},
		{"old catalog: the view over the child", aged(sel(childView, onePolicy(0), 2), ageNoInheritance), []string{refused}},
		{"old catalog: the designated table stays readable", aged(sel(childView, onePolicy(0), 0), ageNoInheritance), nil},
		{"catalog without view reads: the view", aged(sel(childView, onePolicy(0), 2), ageNoViewReads), []string{refused}},
		{"catalog without view reads: the child", aged(sel(childView, onePolicy(0), 1), ageNoViewReads), []string{refused}},
		// Every policy is judged: the first refusal does not end the pass.
		{"two policies refuse the same read", sel(siblings, []modelPolicy{{name: "pol0", designated: []int{0}}, {name: "pol1", designated: []int{0}}}, 1),
			[]string{refused, "SQLETCH134 pol1"}},
		// A read inside a statement that writes is governed by select too.
		{"read in an INSERT's SELECT body", relModel{rels: siblings, pols: onePolicy(1), form: formInsertSelect, r: 0, s: 0}, []string{refused}},
		{"read in a DELETE's USING", relModel{rels: siblings, pols: []modelPolicy{{name: "pol0", designated: []int{1}, kinds: []dialect.StmtKind{dialect.StmtSelect}}},
			form: formDeleteUsing, r: 0, s: 2}, []string{refused}},
		{"plain INSERT into a child touches no existing row", relModel{rels: siblings, pols: onePolicy(0), form: formInsert, r: 1}, nil},
		// What a view reads is unknown as soon as a view below it is.
		{"view over a view with unknown reads", sel(named(plainTable(), plainTable(), modelRel{view: true, reads: []int{1}, unknown: true}, viewOver(2)), onePolicy(0), 3),
			[]string{refused}},
		{"constant view", sel(named(plainTable(), viewOver()), onePolicy(0), 1), nil},
		// An opt-out is honored where the policy applies only through the
		// shared rows, and reported where it does not apply at all.
		{"opt-out of a refused read", relModel{rels: siblings, pols: onePolicy(0), form: formSelect, r: 1, optOut: 1}, nil},
		{"opt-out where the policy does not apply", relModel{rels: siblings, pols: onePolicy(1), form: formSelect, r: 2, optOut: 1},
			[]string{"SQLETCH126 pol0"}},
		// An UPDATE of a table two policies designate, one of them opted
		// out: that one adds no conjunct, the other one stays woven.
		{"opt-out of one of two policies on an UPDATE target", relModel{rels: siblings,
			pols: []modelPolicy{{name: "pol0", designated: []int{0}}, {name: "pol1", designated: []int{0}}}, form: formUpdate, r: 0, optOut: 1}, nil},
		// A MERGE table returns its members' rows under its own name.
		{"merge: member designated, MERGE table read", my(sel(merges, onePolicy(2), 0)), []string{refused}},
		{"merge: member designated, view over the MERGE table read", my(sel(merges, onePolicy(2), 6)), []string{refused}},
		{"merge: member designated, view of a view of the MERGE table read", my(sel(merges, onePolicy(2), 7)), []string{refused}},
		{"merge: MERGE table designated, member read", my(sel(merges, onePolicy(0), 2)), []string{refused}},
		{"merge: MERGE table designated, view over the member read", my(sel(merges, onePolicy(0), 8)), []string{refused}},
		{"merge: two MERGE tables share a member", my(sel(merges, onePolicy(0), 1)), []string{refused}},
		{"merge: the other member is not refused", my(sel(merges, onePolicy(2), 3)), nil},
		{"merge: a MERGE table without the designated member", my(sel(merges, onePolicy(2), 1)), nil},
		{"merge: a MERGE table without members", my(sel(merges, onePolicy(0), 4)), nil},
		{"merge: an ordinary table", my(sel(merges, onePolicy(0), 5)), nil},
		{"merge: MERGE table updated", my(relModel{rels: merges, pols: onePolicy(2), form: formUpdate, r: 0}), []string{refused}},
		{"merge: both designated", my(sel(merges, onePolicy(0, 2), 0)), nil},
		{"mixed columns: the MERGE table read", my(sel(mixed, onePolicy(0, 2, 3), 0)), []string{refused}},
		{"mixed columns: a MERGE table of one member read", my(sel(mixed, onePolicy(1, 3), 1)), []string{refused}},
		{"mixed columns: the member read", my(sel(mixed, onePolicy(0, 2, 3), 3)), nil},
		{"mixed columns: designated view over the view read", my(sel(mixed, onePolicy(0, 2, 3, 6, 7), 7)), []string{refused}},
		{"mixed columns: designated view over a member read", my(sel(mixed, onePolicy(0, 2, 3, 8), 8)), nil},
		{"mixed columns: MERGE table updated", my(relModel{rels: mixed, pols: onePolicy(0, 2, 3), form: formUpdate, r: 0}), []string{refused}},
		{"mixed columns: MERGE table deleted from", my(relModel{rels: mixed, pols: onePolicy(0, 2, 3), form: formDelete, r: 0}), []string{refused}},
		{"every table in the other order", my(sel(turned, onePolicy(0, 2, 3), 0)), nil},
	}
}

// Each fixed case is stored as fuzz bytes. The bytes must decode to the
// structure the case means, or the seed would test something else.
func TestPolicyRelationCoverage_FixedCases(t *testing.T) {
	for _, c := range fixedRelationCases() {
		t.Run(c.name, func(t *testing.T) {
			if got := decodeRelModel(encodeRelModel(c.m)); !reflect.DeepEqual(got, c.m) {
				t.Fatalf("the seed decodes to another model:\n got %+v\nwant %+v", got, c.m)
			}
			// The expectation written by hand, the model's, and the
			// implementation's: all three agree.
			if model := c.m.wantReports(); !slices.Equal(model, c.want) {
				t.Fatalf("the model expects %q, the case says %q\n%s", model, c.want, c.m)
			}
			checkRelationCoverage(t, c.m)
			// Changing OIDs and the order of edges alone changes nothing
			// about the model either.
			other := c.m
			other.perm = 201
			checkRelationCoverage(t, other)
		})
	}
}

// The structure the first fixed case is about, stated without the
// model's own helpers.
func TestPolicyRelationCoverage_FixedCaseStructure(t *testing.T) {
	m := fixedRelationCases()[0].m
	src := m.rowSources()
	if src[0] != 0b101 || src[1] != 0b110 || src[2] != 0b100 {
		t.Fatalf("row sources %03b %03b %03b: P and Q must each return their own row and C's, C only its own", src[0], src[1], src[2])
	}
	if s := m.shape(); !s.multipleInheritance || !s.sharedChild {
		t.Fatalf("the case is not seen as multiple inheritance with a shared child: %+v", s)
	}
}

// relationCorpus is a fixed set of byte strings: the seeds and a
// deterministic sequence. No clock and no map order is involved.
func relationCorpus(n int) [][]byte {
	var out [][]byte
	for _, c := range fixedRelationCases() {
		out = append(out, encodeRelModel(c.m))
	}
	state := uint64(0x9E3779B97F4A7C15)
	for range n {
		b := make([]byte, 48)
		for i := range b {
			state = state*6364136223846793005 + 1442695040888963407
			b[i] = byte(state >> 56)
		}
		out = append(out, b)
	}
	return out
}

// The generator must keep reaching the property: models the weaver
// refuses, models with nothing to refuse and models where everything is
// refused all pass for a reason that tests nothing.
func TestPolicyRelationCoverage_GeneratorIsLive(t *testing.T) {
	var total, weaverRefused, refused, clean, applied, exempt, badOptOut int
	var shapes [14]int
	var onMySQL, mysqlRefused, mysqlClean int
	ages := map[catalogAge]int{}
	forms := map[int]int{}
	for _, data := range relationCorpus(4000) {
		m := decodeRelModel(data)
		o := checkRelationCoverage(t, m)
		total++
		ages[m.age]++
		if o.weaverRefused {
			weaverRefused++
			continue
		}
		forms[m.form]++
		if m.mysql {
			onMySQL++
			if o.refused > 0 && m.age == ageCurrent {
				mysqlRefused++
			}
			if o.clean {
				mysqlClean++
			}
		}
		if o.refused > 0 {
			refused++
		}
		if o.clean {
			clean++
		}
		if o.applied > 0 {
			applied++
		}
		if o.exempt > 0 {
			exempt++
		}
		if o.badOptOut > 0 {
			badOptOut++
		}
		s := m.shape()
		for i, b := range []bool{s.multipleInheritance, s.sharedChild, s.deepInheritance, s.partition, s.viewOverView,
			s.viewJoin, s.unknownView, s.constantView, s.twoSchemas, s.quotedName,
			s.merge, s.sharedMember, s.viewOverMerge, s.mixedColumns} {
			if b {
				shapes[i]++
			}
		}
	}
	t.Logf("MySQL models judged %d: refused %d, clean %d", onMySQL, mysqlRefused, mysqlClean)
	t.Logf("models %d: weaver refused %d, refused %d, clean %d, woven %d, exempt %d, bad opt-out %d; shapes %v; ages %v; forms %v",
		total, weaverRefused, refused, clean, applied, exempt, badOptOut, shapes, ages, forms)
	for _, c := range []struct {
		name      string
		got, want int
	}{
		{"judged by the enforcement pass", total - weaverRefused, total * 90 / 100},
		{"refused (SQLETCH134)", refused, total * 15 / 100},
		{"accepted without any report", clean, total * 15 / 100},
		{"woven", applied, total * 10 / 100},
		{"exempted by an opt-out", exempt, total * 3 / 100},
		{"inapplicable opt-out (SQLETCH126)", badOptOut, total * 3 / 100},
		{"multiple inheritance", shapes[0], total * 5 / 100},
		{"two tables sharing a descendant", shapes[1], total * 3 / 100},
		{"inheritance over two levels", shapes[2], total * 5 / 100},
		{"partitions", shapes[3], total * 5 / 100},
		{"views over views", shapes[4], total * 5 / 100},
		{"views over several relations", shapes[5], total * 5 / 100},
		{"views with unknown reads", shapes[6], total * 5 / 100},
		{"constant views", shapes[7], total * 2 / 100},
		{"a name in two schemas", shapes[8], total * 5 / 100},
		{"quoted names", shapes[9], total * 5 / 100},
		{"MySQL schemas", onMySQL, total * 10 / 100},
		{"MySQL, current catalog, refused", mysqlRefused, total * 2 / 100},
		{"MySQL, accepted without any report", mysqlClean, total * 2 / 100},
		{"MERGE tables with members", shapes[10], total * 5 / 100},
		{"MERGE tables sharing a member", shapes[11], total * 1 / 100},
		{"views over a MERGE table", shapes[12], total * 2 / 100},
		{"MERGE tables that mix columns", shapes[13], total * 1 / 100},
		{"catalogs without the inheritance record", ages[ageNoInheritance], total * 5 / 100},
		{"catalogs without view reads", ages[ageNoViewReads], total * 5 / 100},
	} {
		if c.got < c.want {
			t.Errorf("%s: %d models, want at least %d of %d", c.name, c.got, c.want, total)
		}
	}
	for form := range numForms {
		if forms[form] < total*3/100 {
			t.Errorf("form %d reached the enforcement pass %d times, want at least %d", form, forms[form], total*3/100)
		}
	}
}

// FuzzPolicyRelationCoverage: for a generated schema (tables with
// inheritance and partitions, views over them), generated policies and
// one query, on PostgreSQL or MySQL (where MERGE tables return their
// members' rows), the query is refused exactly when it reads rows of a
// designated table under a name the policy does not designate. The
// expectation is computed from the model's direct edges by handing rows
// to parents (relation_model_test.go), never with the catalog's closures
// or the rule's helpers.
func FuzzPolicyRelationCoverage(f *testing.F) {
	for _, c := range fixedRelationCases() {
		f.Add(encodeRelModel(c.m))
	}
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		checkRelationCoverage(t, decodeRelModel(data))
	})
}

// The closures are also given edges a snapshot cannot produce: cycles.
// They must end, and still equal what handing over until nothing changes
// gives. Every graph on three nodes is tried, as inheritance and as view
// reads.
func TestCatalogClosures_EveryGraphOnThreeNodes(t *testing.T) {
	names := []cache.RelName{{Schema: "public", Name: "a"}, {Schema: "public", Name: "b"}, {Schema: "public", Name: "c"}}
	for g := range 1 << 9 {
		edge := func(from, to int) bool { return g&(1<<(from*3+to)) != 0 }
		// reach[i] = the nodes i's edges lead to, in any number of steps.
		var reach [3]uint8
		for changed := true; changed; {
			changed = false
			for i := range 3 {
				for j := range 3 {
					if !edge(i, j) {
						continue
					}
					if want := reach[i] | 1<<j | reach[j]; want != reach[i] {
						reach[i], changed = want, true
					}
				}
			}
		}
		set := func(mask uint8) []cache.RelName {
			var out []cache.RelName
			for j := range 3 {
				if mask&(1<<j) != 0 {
					out = append(out, names[j])
				}
			}
			return out
		}

		inherits := map[cache.RelName][]cache.RelName{}
		reads := map[uint32][]cache.RelName{}
		cat := &cache.Catalog{}
		views := &cache.Catalog{}
		for i := range 3 {
			cat.Tables = append(cat.Tables, cache.Table{Schema: "public", Name: names[i].Name, OID: uint32(i + 1)})
			views.Tables = append(views.Tables, cache.Table{Schema: "public", Name: names[i].Name, OID: uint32(i + 1), IsView: true})
			for j := range 3 {
				if edge(i, j) {
					inherits[names[i]] = append(inherits[names[i]], names[j])
					reads[uint32(i+1)] = append(reads[uint32(i+1)], names[j])
				}
			}
		}
		cat.SetInherits(inherits)
		got := cat.InheritedFrom()
		views.SetViewReads(reads, nil)
		for i := range 3 {
			if want := set(reach[i]); !slices.Equal(got[names[i]], want) {
				t.Fatalf("graph %09b: %s inherits from %v, want %v", g, names[i].Name, got[names[i]], want)
			}
			if want := set(reach[i]); !slices.Equal(views.Tables[i].Reads, want) {
				t.Fatalf("graph %09b: view %s reads %v, want %v", g, names[i].Name, views.Tables[i].Reads, want)
			}
		}
	}
}
