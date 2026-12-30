package cli

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/codegen"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/policy"
	"github.com/moznion/go-sqletch/internal/template"
	"github.com/moznion/go-sqletch/runtime"
)

// The tree-bind property (testing.md §7.6): a statement composed at run
// time from a woven template and a caller-built @filter-tree returns
// exactly the rows its logical parameters ask for.
//
// The expectation is computed here, in Go, from the fixture's rows and
// the LOGICAL values: the tenant, the template's own parameters and each
// leaf's arguments. It never looks at the composed SQL or at the bind
// plan. Every value is drawn separately, so a plan that hands one
// parameter's value to another placeholder (the policy's included)
// returns other rows than expected.

// ---- three-valued logic over nullable integers ----

type tv uint8

const (
	tvFalse tv = iota
	tvTrue
	tvUnknown
)

type nint struct {
	v     int64
	valid bool
}

func nv(v int64) nint { return nint{v, true} }

func tvOf(b bool) tv {
	if b {
		return tvTrue
	}
	return tvFalse
}

func cmpN(a, b nint, f func(x, y int64) bool) tv {
	if !a.valid || !b.valid {
		return tvUnknown
	}
	return tvOf(f(a.v, b.v))
}

func eqN(a, b nint) tv { return cmpN(a, b, func(x, y int64) bool { return x == y }) }
func gtN(a, b nint) tv { return cmpN(a, b, func(x, y int64) bool { return x > y }) }
func ltN(a, b nint) tv { return cmpN(a, b, func(x, y int64) bool { return x < y }) }

func andTV(a, b tv) tv {
	switch {
	case a == tvFalse || b == tvFalse:
		return tvFalse
	case a == tvTrue && b == tvTrue:
		return tvTrue
	}
	return tvUnknown
}

func orTV(a, b tv) tv {
	switch {
	case a == tvTrue || b == tvTrue:
		return tvTrue
	case a == tvFalse && b == tvFalse:
		return tvFalse
	}
	return tvUnknown
}

// ---- the fixture, as Go values ----

type orderRow struct{ id, tenant, acc, k, v nint }

// fixtureOrders mirrors leakData. TestTreeBinds_FixtureMirror compares it
// with the engine's table.
func fixtureOrders() []orderRow {
	var out []orderRow
	id := int64(1)
	null := nint{}
	for _, tenant := range []int64{1, 2} {
		for _, acc := range []nint{nv(1), nv(2), null} {
			for _, k := range []nint{nv(0), nv(1), null} {
				for _, v := range []int64{0, 1} {
					out = append(out, orderRow{nv(id), nv(tenant), acc, k, nv(v)})
					id++
				}
			}
		}
	}
	return out
}

var fixtureAccIDs = []int64{1, 2, 3}

// ---- templates ----

// treeRow is what a predicate sees: a row of orders (every column NULL
// on the null-extended side of the join), or a group's aggregates.
type treeRow struct {
	h                   orderRow
	count, maxID, minID nint
	sumV                nint
	groupK              nint
}

type treePred struct {
	name, body string
	arity      int // distinct parameters, in first-occurrence order
	eval       func(r treeRow, a []nint) tv
}

var rowPreds = []treePred{
	{"eqk", "h.k = :a", 1, func(r treeRow, a []nint) tv { return eqN(r.h.k, a[0]) }},
	{"rng", "h.id > :lo AND h.id < :hi", 2, func(r treeRow, a []nint) tv { return andTV(gtN(r.h.id, a[0]), ltN(r.h.id, a[1])) }},
	{"alt", "h.acc_id = :x OR h.id = :y", 2, func(r treeRow, a []nint) tv { return orTV(eqN(r.h.acc, a[0]), eqN(r.h.id, a[1])) }},
	// One parameter, two placeholders: the leaf carries one argument.
	{"twice", "h.v = :z OR h.id = :z", 1, func(r treeRow, a []nint) tv { return orTV(eqN(r.h.v, a[0]), eqN(r.h.id, a[0])) }},
	{"nul", "h.k IS NULL", 0, func(r treeRow, _ []nint) tv { return tvOf(!r.h.k.valid) }},
	// First occurrence order differs from the order of the bounds.
	{"rev", "h.id < :top AND h.id > :bot", 2, func(r treeRow, a []nint) tv { return andTV(ltN(r.h.id, a[0]), gtN(r.h.id, a[1])) }},
}

var groupPreds = []treePred{
	{"many", "count(*) > :n", 1, func(r treeRow, a []nint) tv { return gtN(r.count, a[0]) }},
	{"span", "max(h.id) > :m AND min(h.id) < :w", 2, func(r treeRow, a []nint) tv { return andTV(gtN(r.maxID, a[0]), ltN(r.minID, a[1])) }},
	{"pair", "count(*) = :c OR sum(h.v) = :c", 1, func(r treeRow, a []nint) tv { return orTV(eqN(r.count, a[0]), eqN(r.sumV, a[0])) }},
	{"nogroup", "h.k IS NULL", 0, func(r treeRow, _ []nint) tv { return tvOf(!r.groupK.valid) }},
}

const (
	tmplWhere = iota
	tmplJoin
	tmplHaving
	numTreeTemplates
)

// treeTemplate returns the template text. The template's own parameters
// stand before the tree, inside the join's ON, and after the tree, so a
// leaf's values sit between other binds; :skip occurs twice.
func treeTemplate(kind int, required bool) (src string, preds []treePred) {
	bang := ""
	if required {
		bang = "!"
	}
	block := func(preds []treePred) string {
		var b strings.Builder
		b.WriteString("  AND @filter-tree" + bang + "(scope)\n")
		for _, p := range preds {
			b.WriteString("@predicate(" + p.name + ")\n" + p.body + "\n")
		}
		return b.String() + "@end\n"
	}
	switch kind {
	case tmplJoin:
		return "SELECT a.id AS aid, h.id AS hid FROM acc AS a LEFT JOIN orders AS h ON h.acc_id = a.id AND h.v = :jv\n" +
			"WHERE a.id <> :skip AND a.id + 100 <> :skip\n" + block(rowPreds), rowPreds
	case tmplHaving:
		return "SELECT h.k AS g, count(*) AS n FROM orders AS h WHERE h.id <> :skip AND h.id + 100 <> :skip\n" +
			"GROUP BY h.k HAVING TRUE\n" + block(groupPreds), groupPreds
	default:
		return "SELECT h.id AS id FROM orders AS h WHERE h.id <> :skip AND h.id + 100 <> :skip\n" +
			block(rowPreds) + "ORDER BY h.id LIMIT :lim", rowPreds
	}
}

// treeBindPolicies: the policy's parameter once, beside a second
// disjunct, and twice.
func treeBindPolicies(d leakDialect, variant int) []policy.Policy {
	pred := []string{
		"{}.tenant_id = :tid",
		"{}.tenant_id = :tid OR {}.tenant_id = -1",
		"{}.tenant_id = :tid AND {}.tenant_id + 0 = :tid",
	}[variant%3]
	return []policy.Policy{{Name: "tenant", Tables: []string{d.rename("orders")}, Predicate: pred,
		ParamName: "tid", ParamType: d.paramType}}
}

// ---- the logical tree ----

type treeOp uint8

const (
	tZero treeOp = iota // runtime.Tree{}: no tree supplied
	tTrue               // Unscoped()
	tLeaf
	tAnd
	tOr
	tEmptyOr // norm only: an Or left without operands
)

type mtree struct {
	op   treeOp
	pred int
	args []int64
	kids []*mtree
}

// build makes the runtime value with the public constructors.
func (m *mtree) build() runtime.Tree {
	switch m.op {
	case tZero:
		return runtime.Tree{}
	case tTrue:
		return runtime.Unscoped()
	case tLeaf:
		args := make([]any, len(m.args))
		for i, a := range m.args {
			args[i] = a
		}
		return runtime.NewLeaf(int16(m.pred), args...)
	}
	kids := make([]runtime.Tree, len(m.kids))
	for i, k := range m.kids {
		kids[i] = k.build()
	}
	if m.op == tAnd {
		return runtime.And(kids...)
	}
	return runtime.Or(kids...)
}

// norm applies what the constructors document: a zero tree drops out of a
// combination, an And left without operands is the zero tree, an Or left
// without operands matches nothing (tEmptyOr: no statement, an error), a
// combination of one is that one. nil = the zero tree.
func (m *mtree) norm() *mtree {
	switch m.op {
	case tZero:
		return nil
	case tTrue, tLeaf:
		return m
	}
	var kids []*mtree
	for _, k := range m.kids {
		if n := k.norm(); n != nil {
			kids = append(kids, n)
		}
	}
	switch len(kids) {
	case 0:
		if m.op == tOr {
			return &mtree{op: tEmptyOr}
		}
		return nil
	case 1:
		return kids[0]
	}
	return &mtree{op: m.op, kids: kids}
}

// emptyOr reports whether a normalized tree holds an Or without operands.
func (m *mtree) emptyOr() bool {
	return m.op == tEmptyOr || slices.ContainsFunc(m.kids, (*mtree).emptyOr)
}

func (m *mtree) size() (nodes, depth int) {
	nodes, depth = 1, 1
	for _, k := range m.kids {
		n, d := k.size()
		nodes += n
		depth = max(depth, d+1)
	}
	return nodes, depth
}

// defect is the first leaf, in preorder, the predicate table refuses.
func (m *mtree) defect(preds []treePred) error {
	if m.op == tLeaf {
		if m.pred < 0 || m.pred >= len(preds) {
			return runtime.ErrTreePredicate
		}
		if len(m.args) != preds[m.pred].arity {
			return runtime.ErrTreeArity
		}
	}
	for _, k := range m.kids {
		if err := k.defect(preds); err != nil {
			return err
		}
	}
	return nil
}

func (m *mtree) eval(preds []treePred, r treeRow) tv {
	switch m.op {
	case tTrue:
		return tvTrue
	case tEmptyOr:
		return tvFalse // never executed: wantErr refuses the tree
	case tLeaf:
		args := make([]nint, len(m.args))
		for i, a := range m.args {
			args[i] = nv(a)
		}
		return preds[m.pred].eval(r, args)
	}
	out := tvTrue
	if m.op == tOr {
		out = tvFalse
	}
	for _, k := range m.kids {
		if m.op == tAnd {
			out = andTV(out, k.eval(preds, r))
		} else {
			out = orTV(out, k.eval(preds, r))
		}
	}
	return out
}

func (m *mtree) String() string {
	switch m.op {
	case tZero:
		return "Tree{}"
	case tTrue:
		return "Unscoped()"
	case tLeaf:
		return fmt.Sprintf("p%d%v", m.pred, m.args)
	}
	var parts []string
	for _, k := range m.kids {
		parts = append(parts, k.String())
	}
	return map[treeOp]string{tAnd: "And", tOr: "Or"}[m.op] + "(" + strings.Join(parts, ", ") + ")"
}

// ---- a generated case ----

type treeCase struct {
	kind     int
	required bool
	variant  int
	tid      int64
	skip     int64
	jv, lim  int64
	tree     *mtree
}

const (
	treeGenMaxDepth = 10 // past the cap of 8 on purpose
	treeGenMaxNodes = 40 // past the cap of 32 on purpose
)

func decodeTreeCase(data []byte) treeCase {
	pos := 0
	next := func() int {
		if pos >= len(data) {
			return 0
		}
		pos++
		return int(data[pos-1])
	}
	c := treeCase{kind: next() % numTreeTemplates}
	flags := next()
	c.required = flags&1 != 0
	c.variant = (flags >> 1) % 3
	c.tid = int64(1 + (flags>>3)%2)
	// :skip occurs twice, as `<> :skip` and as `+ 100 <> :skip`. A value
	// up to 39 can exclude a row through the first occurrence only, one
	// from 101 through the second only (orders has ids 1 to 36, acc 1 to
	// 3), so both ranges are drawn. Only a key the query can return shows
	// a lost bind: the tenant's own half of orders (1 to 18, 19 to 36), or
	// one of acc's three in the join. Three of four draws for the second
	// occurrence name such a key; the rest name any id, which mostly must
	// change nothing.
	sb := next()
	c.skip = int64(sb % 40)
	if sb >= 160 {
		k := int64(sb - 160)
		switch {
		case k >= 72:
			c.skip = 101 + k%36
		case c.kind == tmplJoin:
			c.skip = 101 + k%3
		default:
			c.skip = 101 + (c.tid-1)*18 + k%18
		}
	}
	c.jv = int64(next() % 2)
	c.lim = int64(1 + next()%40)
	_, preds := treeTemplate(c.kind, c.required)
	budget := treeGenMaxNodes
	var gen func(depth int) *mtree
	gen = func(depth int) *mtree {
		budget--
		b := next()
		op := b % 16
		switch {
		case op == 0:
			return &mtree{op: tZero}
		case op == 1:
			return &mtree{op: tTrue}
		case op >= 8 && depth < treeGenMaxDepth && budget > 0:
			m := &mtree{op: tAnd}
			if op >= 12 {
				m.op = tOr
			}
			for range 1 + (b>>4)%3 {
				if budget <= 0 {
					break
				}
				kid := gen(depth + 1)
				m.kids = append(m.kids, kid)
				// The same value used twice in one combination.
				if next()%8 == 0 && budget > 0 {
					budget--
					m.kids = append(m.kids, kid)
				}
			}
			return m
		}
		m := &mtree{op: tLeaf, pred: (b >> 4) % len(preds)}
		arity := preds[m.pred].arity
		switch next() % 96 {
		case 0:
			m.pred = len(preds) // a predicate the query does not declare
			arity = 0
		case 1:
			arity++ // one argument too many
		case 2:
			arity = max(0, arity-1) // one too few (same for a nullary one)
		}
		for range arity {
			m.args = append(m.args, int64(next()%40))
		}
		return m
	}
	c.tree = gen(1)
	return c
}

func (c treeCase) String() string {
	return fmt.Sprintf("template %d required=%t policy variant %d tid=%d skip=%d jv=%d lim=%d\ntree %s",
		c.kind, c.required, c.variant, c.tid, c.skip, c.jv, c.lim, c.tree)
}

// wantErr is the error the caller must get instead of a statement.
func (c treeCase) wantErr(preds []treePred) error {
	n := c.tree.norm()
	if n == nil {
		if c.required {
			return runtime.ErrFilterRequired
		}
		return nil
	}
	if nodes, depth := n.size(); nodes > runtime.DefaultTreeCaps.MaxNodes || depth > runtime.DefaultTreeCaps.MaxDepth {
		return runtime.ErrTreeTooLarge
	}
	if n.emptyOr() {
		return runtime.ErrTreeEmptyOr
	}
	return n.defect(preds)
}

// wantRows computes the result from the fixture and the logical values.
func (c treeCase) wantRows(preds []treePred) []string {
	tree := c.tree.norm()
	pass := func(r treeRow) bool { return tree == nil || tree.eval(preds, r) == tvTrue }
	// The template's own conjuncts on a key: `<> :skip AND + 100 <> :skip`.
	keep := func(id int64) bool { return id != c.skip && id+100 != c.skip }
	var own []orderRow
	for _, o := range fixtureOrders() {
		if o.tenant.v == c.tid { // the policy
			own = append(own, o)
		}
	}
	var out []string
	switch c.kind {
	case tmplJoin:
		for _, aid := range fixtureAccIDs {
			var matches []orderRow
			for _, o := range own {
				if o.acc.valid && o.acc.v == aid && o.v.v == c.jv {
					matches = append(matches, o)
				}
			}
			if len(matches) == 0 {
				matches = []orderRow{{}} // null-extended
			}
			for _, o := range matches {
				if keep(aid) && pass(treeRow{h: o}) {
					hid := nullCell
					if o.id.valid {
						hid = strconv.FormatInt(o.id.v, 10)
					}
					out = append(out, fmt.Sprintf("%d|%s", aid, hid))
				}
			}
		}
	case tmplHaving:
		type group struct {
			k            nint
			count, sum   int64
			maxID, minID int64
		}
		var groups []*group
		for _, o := range own {
			if !keep(o.id.v) {
				continue
			}
			var g *group
			for _, cand := range groups {
				if cand.k == o.k {
					g = cand
				}
			}
			if g == nil {
				g = &group{k: o.k, maxID: o.id.v, minID: o.id.v}
				groups = append(groups, g)
			}
			g.count++
			g.sum += o.v.v
			g.maxID, g.minID = max(g.maxID, o.id.v), min(g.minID, o.id.v)
		}
		for _, g := range groups {
			r := treeRow{count: nv(g.count), maxID: nv(g.maxID), minID: nv(g.minID), sumV: nv(g.sum), groupK: g.k}
			if pass(r) {
				k := nullCell
				if g.k.valid {
					k = strconv.FormatInt(g.k.v, 10)
				}
				out = append(out, fmt.Sprintf("%s|%d", k, g.count))
			}
		}
	default:
		for _, o := range own { // ascending id
			if keep(o.id.v) && pass(treeRow{h: o}) && int64(len(out)) < c.lim {
				out = append(out, strconv.FormatInt(o.id.v, 10))
			}
		}
	}
	slices.Sort(out)
	return out
}

// treeBindOutcome is what one case did, for the liveness counts.
type treeBindOutcome struct {
	err         error
	rows        int
	leaves      int
	leafArgs    int
	repeatedArg bool // two leaves of one predicate with different arguments
}

// treeBinds holds what is built once per dialect: the woven templates'
// fragment tables and one composition cache, shared by every case the
// way a generated Queries value shares it.
type treeBinds struct {
	d     leakDialect
	eng   leakEngine
	style runtime.Style
	cache *runtime.ComposedCache
	frags map[string][]runtime.Frag
	order map[string][]string
}

func newTreeBinds(tb testing.TB, d leakDialect, eng leakEngine, style runtime.Style) *treeBinds {
	tb.Helper()
	h := &treeBinds{d: d, eng: eng, style: style, cache: runtime.NewComposedCache(64),
		frags: map[string][]runtime.Frag{}, order: map[string][]string{}}
	drv := driverFor(config.Config{Dialect: d.name})
	for kind := range numTreeTemplates {
		for _, required := range []bool{false, true} {
			for variant := range 3 {
				src, _ := treeTemplate(kind, required)
				src = d.rename(src)
				f, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte("-- name: Q :many\n"+src+"\n"))
				if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
					tb.Fatalf("template does not scan: %+v\n%s", diags, src)
				}
				wres, rs, diags, err := scanChecks(drv, treeBindPolicies(d, variant), f.Queries[0], 0, false)
				if err != nil || diagnostics.HasErrors(diags) || len(rs) == 0 {
					tb.Fatalf("template is refused, so no tree is judged: %v %+v\n%s", err, diags, src)
				}
				key := h.key(kind, required, variant)
				h.frags[key] = codegen.BuildFrags(drv.profile, wres.Query)
				h.order[key] = wres.Query.ParamOrder
			}
		}
	}
	return h
}

// fresh is h with an empty composition cache: what a new process holds.
func (h *treeBinds) fresh() *treeBinds {
	c := *h
	c.cache = runtime.NewComposedCache(64)
	return &c
}

// repaired is the case with every leaf of a declared predicate given the
// number of arguments the predicate takes: the tree a caller meant, of
// the same structure.
func (c treeCase) repaired() treeCase {
	_, preds := treeTemplate(c.kind, c.required)
	var fix func(m *mtree) *mtree
	fix = func(m *mtree) *mtree {
		n := &mtree{op: m.op, pred: m.pred, args: slices.Clone(m.args)}
		if m.op == tLeaf && m.pred >= 0 && m.pred < len(preds) {
			for len(n.args) < preds[m.pred].arity {
				n.args = append(n.args, 1)
			}
			n.args = n.args[:preds[m.pred].arity]
		}
		for _, k := range m.kids {
			n.kids = append(n.kids, fix(k))
		}
		return n
	}
	c.tree = fix(c.tree)
	return c
}

// checkInput judges one fuzz input from an empty cache, so that the
// input alone reproduces what it finds. The cache is first filled by the
// repaired case, then asked for the case itself, twice: a plan cached
// for a valid tree must not be served to a tree of the same structure
// that the runtime has to refuse, and a plan the case itself cached must
// give the same rows again.
func (h *treeBinds) checkInput(t *testing.T, data []byte) {
	t.Helper()
	f := h.fresh()
	c := decodeTreeCase(data)
	f.check(t, c.repaired())
	f.check(t, c)
	f.check(t, c)
}

func (h *treeBinds) key(kind int, required bool, variant int) string {
	return fmt.Sprintf("Q%d_%t_%d", kind, required, variant)
}

// check composes the case the way generated code does — through the
// shared composition cache, then ResolveArgs — runs it, and compares the
// rows with wantRows.
func (h *treeBinds) check(t *testing.T, c treeCase) treeBindOutcome {
	t.Helper()
	_, preds := treeTemplate(c.kind, c.required)
	key := h.key(c.kind, c.required, c.variant)
	frags := h.frags[key]
	tree := c.tree.build()
	var out treeBindOutcome

	sql, binds, err := h.cache.GetTreeStyle(h.style, key, frags, runtime.ShapeKey{}, tree, runtime.DefaultTreeCaps)
	// The cache must not change the answer.
	sql2, binds2, err2 := runtime.ComposeTreeStyle(h.style, frags, runtime.ShapeKey{}, tree, runtime.DefaultTreeCaps)
	if (err == nil) != (err2 == nil) || sql != sql2 || !slices.Equal(binds, binds2) {
		t.Fatalf("the cached composition differs from a fresh one:\n%v\n%s\n%v\n%v\n%s\n%v\n%s", err, sql, binds, err2, sql2, binds2, c)
	}
	// The one step that generated code does itself, before it composes:
	// a required tree that is the zero value is refused
	// (codegen.writePreamble emits this test).
	if c.required && tree.IsZero() {
		err = runtime.ErrFilterRequired
	}
	want := c.wantErr(preds)
	if want != nil || err != nil {
		if !errors.Is(err, want) || want == nil {
			t.Fatalf("composition returns %v, want %v\n%s", err, want, c)
		}
		out.err = want
		return out
	}

	logical := map[string]any{"tid": c.tid, "skip": c.skip, "jv": c.jv, "lim": c.lim}
	for _, name := range []string{"tid", "skip"} {
		if !slices.Contains(h.order[key], name) {
			t.Fatalf("the woven template has no parameter %q: %v", name, h.order[key])
		}
	}
	vals := make([]any, len(h.order[key]))
	for i, name := range h.order[key] {
		// Generated code passes nil in the slots of the tree itself and
		// of the predicates' parameters: those values come from the
		// tree. A plan that reads one of these slots binds NULL.
		vals[i] = logical[name]
	}
	args := runtime.ResolveArgs(binds, vals, runtime.TreeArgs(tree))
	_, rows, err := h.eng.query(sql, args)
	if err != nil {
		t.Fatalf("the composed statement fails: %v\n%s\nargs %v\n%s", err, sql, args, c)
	}
	got := make([]string, len(rows))
	for i, r := range rows {
		got[i] = strings.Join(r, "|")
	}
	slices.Sort(got)
	if wantRows := c.wantRows(preds); !slices.Equal(got, wantRows) {
		t.Fatalf("the statement returns\n%q\nthe logical parameters ask for\n%q\n%s\nargs %v\n%s", got, wantRows, sql, args, c)
	}
	out.rows = len(got)
	seen := map[int][]int64{}
	var walk func(m *mtree)
	walk = func(m *mtree) {
		if m.op == tLeaf {
			out.leaves++
			out.leafArgs += len(m.args)
			if prev, ok := seen[m.pred]; ok && !slices.Equal(prev, m.args) {
				out.repeatedArg = true
			}
			seen[m.pred] = m.args
		}
		for _, k := range m.kids {
			walk(k)
		}
	}
	if n := c.tree.norm(); n != nil {
		walk(n)
	}
	return out
}

// ---- fixed cases ----

func leaf(pred int, args ...int64) *mtree { return &mtree{op: tLeaf, pred: pred, args: args} }
func all(kids ...*mtree) *mtree           { return &mtree{op: tAnd, kids: kids} }
func anyOf(kids ...*mtree) *mtree         { return &mtree{op: tOr, kids: kids} }

func chainOf(depth int) *mtree {
	m := anyOf(leaf(4), leaf(0, 1))
	for range depth - 2 {
		m = all(m, leaf(4))
	}
	return m
}

func wideOf(nodes int) *mtree {
	m := anyOf()
	for i := range nodes - 1 {
		m.kids = append(m.kids, leaf(0, int64(i%2)))
	}
	return m
}

func fixedTreeCases() []treeCase {
	base := treeCase{tid: 1, skip: 3, jv: 1, lim: 40}
	with := func(f func(c *treeCase)) treeCase {
		c := base
		f(&c)
		return c
	}
	return []treeCase{
		with(func(c *treeCase) { c.tree = &mtree{op: tZero} }),
		with(func(c *treeCase) { c.tree = &mtree{op: tZero}; c.required = true }),
		with(func(c *treeCase) { c.tree = &mtree{op: tTrue}; c.required = true }),
		// The check that was here before: the tenant is 1 and the leaf
		// asks for k = 2, which no row has.
		with(func(c *treeCase) { c.tree = leaf(0, 2) }),
		// Several leaves of one predicate, each with its own arguments,
		// between the template's parameters. Exchanging any two values
		// changes the rows.
		with(func(c *treeCase) {
			c.tree = anyOf(leaf(1, 2, 6), leaf(1, 9, 13), all(leaf(2, 2, 17), leaf(0, 1)))
			c.lim = 7
		}),
		with(func(c *treeCase) {
			c.tree = anyOf(leaf(5, 30, 20), leaf(1, 20, 24), leaf(3, 25))
			c.tid = 2
			c.skip = 21
		}),
		with(func(c *treeCase) {
			c.tree = all(anyOf(leaf(3, 1), leaf(4)), anyOf(leaf(2, 1, 30), leaf(2, 2, 4)))
			c.variant = 2
		}),
		// The same value twice in one combination.
		with(func(c *treeCase) { l := leaf(1, 4, 15); c.tree = all(l, l, anyOf(l, leaf(4))); c.variant = 1 }),
		// The null-extended side: a comparison is unknown there, IS NULL true.
		with(func(c *treeCase) { c.kind = tmplJoin; c.tree = anyOf(leaf(4), leaf(1, 8, 11)); c.skip = 2 }),
		with(func(c *treeCase) { c.kind = tmplJoin; c.tree = all(leaf(2, 1, 9), leaf(3, 0)); c.jv = 0; c.variant = 2 }),
		with(func(c *treeCase) { c.kind = tmplHaving; c.tree = anyOf(leaf(0, 5), all(leaf(1, 10, 3), leaf(2, 3))) }),
		with(func(c *treeCase) { c.kind = tmplHaving; c.tree = all(leaf(3), leaf(2, 6)); c.tid = 2; c.variant = 1 }),
		// At the caps, and one past each.
		with(func(c *treeCase) { c.tree = chainOf(8) }),
		with(func(c *treeCase) { c.tree = chainOf(9) }),
		with(func(c *treeCase) { c.tree = wideOf(32) }),
		with(func(c *treeCase) { c.tree = wideOf(33) }),
		// A leaf the predicate table refuses.
		with(func(c *treeCase) { c.tree = anyOf(leaf(0, 1), leaf(6)) }),
		with(func(c *treeCase) { c.tree = anyOf(leaf(0, 1), leaf(1, 4)) }),
		with(func(c *treeCase) { c.tree = anyOf(leaf(0, 1), leaf(4, 9)) }),
		// The second occurrence of :skip: 101 excludes id 1 through
		// `h.id + 100 <> :skip` and nothing through `h.id <> :skip`. A plan
		// that binds another value there returns id 1.
		with(func(c *treeCase) { c.tree = &mtree{op: tTrue}; c.skip = 101 }),
		with(func(c *treeCase) { c.kind = tmplJoin; c.tree = &mtree{op: tTrue}; c.skip = 102 }),
		// Combinations without operands. Or(): matches nothing, no
		// statement. And(): the zero tree, never the opt-out.
		with(func(c *treeCase) { c.tree = &mtree{op: tOr} }),
		with(func(c *treeCase) { c.tree = &mtree{op: tOr}; c.required = true }),
		with(func(c *treeCase) { c.tree = all(leaf(0, 1), &mtree{op: tOr, kids: []*mtree{{op: tZero}}}) }),
		with(func(c *treeCase) { c.tree = &mtree{op: tAnd}; c.required = true }),
		with(func(c *treeCase) { c.tree = &mtree{op: tAnd, kids: []*mtree{{op: tZero}}} }),
	}
}

// The fixed cases say what they are about: this pins their outcomes, so
// a change of the generator or of the model does not turn them into
// something else.
func TestTreeBinds_FixedCases_SQLite(t *testing.T) {
	h := newTreeBinds(t, sqliteLeakDialect, newSQLiteLeakEngine(t), runtime.StyleQuestion)
	checkFixedTreeCases(t, h)
}

func checkFixedTreeCases(t *testing.T, h *treeBinds) {
	t.Helper()
	wantErrs := map[int]error{1: runtime.ErrFilterRequired, 13: runtime.ErrTreeTooLarge, 15: runtime.ErrTreeTooLarge,
		16: runtime.ErrTreePredicate, 17: runtime.ErrTreeArity, 18: runtime.ErrTreeArity,
		21: runtime.ErrTreeEmptyOr, 22: runtime.ErrTreeEmptyOr, 23: runtime.ErrTreeEmptyOr, 24: runtime.ErrFilterRequired}
	wantRows := map[int]int{0: 17, 2: 17, 3: 0, 4: 6, 12: 6, 14: 11, 19: 17, 20: 4, 25: 17}
	for i, c := range fixedTreeCases() {
		o := h.check(t, c)
		if !errors.Is(o.err, wantErrs[i]) || (wantErrs[i] == nil && o.err != nil) {
			t.Errorf("case %d: error %v, want %v\n%s", i, o.err, wantErrs[i], c)
		}
		if n, ok := wantRows[i]; ok && o.rows != n {
			t.Errorf("case %d returns %d rows, want %d\n%s", i, o.rows, n, c)
		}
		if _, isErr := wantErrs[i]; !isErr && i >= 4 && i <= 11 && o.rows == 0 {
			t.Errorf("case %d returns no row, so it shows nothing\n%s", i, c)
		}
		requireFixture(t, h.d, h.eng, c.String())
	}
	// Case 19, stated without the model: all of tenant 1's 18 orders but
	// id 1.
	if got := fixedTreeCases()[19].wantRows(rowPreds); len(got) != 17 || slices.Contains(got, "1") || !slices.Contains(got, "2") {
		t.Errorf("case 19: the expectation is %q, want tenant 1's orders without id 1", got)
	}
}

// The Go rows the expectation is computed from are the engine's rows.
func TestTreeBinds_FixtureMirror_SQLite(t *testing.T) {
	checkFixtureMirror(t, sqliteLeakDialect, newSQLiteLeakEngine(t))
}

func checkFixtureMirror(t *testing.T, d leakDialect, eng leakEngine) {
	t.Helper()
	_, rows, err := eng.query(d.rename("SELECT id, tenant_id, acc_id, k, v FROM orders ORDER BY id"), nil)
	if err != nil {
		t.Fatal(err)
	}
	cell := func(n nint) string {
		if !n.valid {
			return nullCell
		}
		return strconv.FormatInt(n.v, 10)
	}
	var want [][]string
	for _, o := range fixtureOrders() {
		want = append(want, []string{cell(o.id), cell(o.tenant), cell(o.acc), cell(o.k), cell(o.v)})
	}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Fatalf("orders holds\n%v\nthe mirror says\n%v", rows, want)
	}
	_, rows, err = eng.query(d.rename("SELECT id FROM acc ORDER BY id"), nil)
	if err != nil || fmt.Sprint(rows) != "[[1] [2] [3]]" {
		t.Fatalf("acc holds %v (%v), the mirror says ids 1, 2, 3", rows, err)
	}
}

// treeBindCorpus is a fixed set of inputs: the fixed cases are not bytes,
// so this is a deterministic sequence only.
func treeBindCorpus(n int) [][]byte {
	out := make([][]byte, 0, n)
	state := uint64(0xD1B54A32D192ED03)
	for range n {
		b := make([]byte, 96)
		for i := range b {
			state = state*6364136223846793005 + 1442695040888963407
			b[i] = byte(state >> 56)
		}
		out = append(out, b)
	}
	return out
}

// checkTreeBindCorpus runs n generated cases and fails when too few of
// them reach the property with something to show.
func checkTreeBindCorpus(t *testing.T, h *treeBinds, n int) {
	t.Helper()
	var composed, withRows, multiLeaf, repeated, manyArgs, skipFirst, skipSecond int
	var seenFirst, seenSecond int
	errs := map[error]int{}
	kinds := map[int]int{}
	for _, data := range treeBindCorpus(n) {
		c := decodeTreeCase(data)
		o := h.check(t, c)
		if o.err != nil {
			errs[o.err]++
			continue
		}
		composed++
		kinds[c.kind]++
		// The key :skip is compared with: orders' id, or acc's in the join.
		keys := int64(36)
		if c.kind == tmplJoin {
			keys = 3
		}
		// In range is not yet a case that would show a lost bind: the
		// tenant, the tree or the join can exclude the row anyway. Seen =
		// the model's rows differ from those of the same case with a
		// :skip that matches no key.
		_, preds := treeTemplate(c.kind, c.required)
		none := c
		none.skip = 0
		seen := !slices.Equal(c.wantRows(preds), none.wantRows(preds))
		switch {
		case c.skip >= 1 && c.skip <= keys:
			skipFirst++
			if seen {
				seenFirst++
			}
		case c.skip >= 101 && c.skip <= 100+keys:
			skipSecond++
			if seen {
				seenSecond++
			}
		}
		if o.rows > 0 {
			withRows++
		}
		if o.leaves >= 2 {
			multiLeaf++
		}
		if o.repeatedArg {
			repeated++
		}
		if o.leafArgs >= 3 {
			manyArgs++
		}
	}
	requireFixture(t, h.d, h.eng, "tree bind corpus")
	t.Logf("cases %d: composed %d, with rows %d, two or more leaves %d, one predicate with different arguments %d, three or more leaf arguments %d; errors %v; templates %v",
		n, composed, withRows, multiLeaf, repeated, manyArgs, errs, kinds)
	t.Logf(":skip names a key through its first occurrence in %d cases (%d change the rows), through its second in %d (%d change the rows)",
		skipFirst, seenFirst, skipSecond, seenSecond)
	for _, c := range []struct {
		name      string
		got, want int
	}{
		{"composed and executed", composed, n * 70 / 100},
		{"returned rows", withRows, n * 30 / 100},
		{"two or more leaves", multiLeaf, n * 15 / 100},
		{"one predicate with different arguments", repeated, n * 6 / 100},
		{"three or more leaf arguments", manyArgs, n * 10 / 100},
		{"zero tree where one is required", errs[runtime.ErrFilterRequired], n * 1 / 100},
		{"tree past the caps", errs[runtime.ErrTreeTooLarge], n * 1 / 100},
		{"an Or without operands", errs[runtime.ErrTreeEmptyOr], n * 1 / 100},
		{"unknown predicate", errs[runtime.ErrTreePredicate], n * 1 / 100},
		{"wrong number of arguments", errs[runtime.ErrTreeArity], n * 2 / 100},
		{"a row excluded through the first :skip", skipFirst, n * 20 / 100},
		{"a row excluded through the second :skip", skipSecond, n * 15 / 100},
		{"rows changed by the first :skip", seenFirst, n * 3 / 100},
		{"rows changed by the second :skip", seenSecond, n * 5 / 100},
		{"WHERE template", kinds[tmplWhere], n * 10 / 100},
		{"LEFT JOIN template", kinds[tmplJoin], n * 10 / 100},
		{"HAVING template", kinds[tmplHaving], n * 10 / 100},
	} {
		if c.got < c.want {
			t.Errorf("%s: %d cases, want at least %d of %d", c.name, c.got, c.want, n)
		}
	}
}

// treeBindCacheSeeds are inputs whose tree the runtime must refuse while
// the repaired tree of the same structure is valid: a leaf without its
// argument, with one too many, and inside a combination.
var treeBindCacheSeeds = [][]byte{
	{0, 0, 0, 0, 0, 2, 2},
	{0, 0, 0, 0, 0, 2, 1, 5, 6},
	{0, 0, 0, 0, 0, 24, 2, 3, 1, 1, 2, 2, 1},
}

// Each of these inputs, alone and from an empty cache, shows a cache
// that serves a valid tree's plan to a tree it must refuse.
func TestTreeBinds_OneInputWarmsAndProbesTheCache_SQLite(t *testing.T) {
	h := newTreeBinds(t, sqliteLeakDialect, newSQLiteLeakEngine(t), runtime.StyleQuestion)
	for _, data := range treeBindCacheSeeds {
		c := decodeTreeCase(data)
		_, preds := treeTemplate(c.kind, c.required)
		if err := c.wantErr(preds); !errors.Is(err, runtime.ErrTreeArity) {
			t.Fatalf("seed %v: the case must be refused for its arity, the model says %v\n%s", data, err, c)
		}
		if err := c.repaired().wantErr(preds); err != nil {
			t.Fatalf("seed %v: the repaired case must be valid, the model says %v\n%s", data, err, c.repaired())
		}
		h.checkInput(t, data)
	}
}

func TestTreeBinds_GeneratorIsLive_SQLite(t *testing.T) {
	h := newTreeBinds(t, sqliteLeakDialect, newSQLiteLeakEngine(t), runtime.StyleQuestion)
	checkTreeBindCorpus(t, h, 3000)
}

// FuzzPolicyWeaveTreeBinds_SQLite: a woven template composed with a
// generated @filter-tree returns exactly the rows that the tenant, the
// template's parameters and every leaf's arguments ask for, computed in
// Go from the fixture; a tree the runtime must refuse is refused with
// the documented error.
func FuzzPolicyWeaveTreeBinds_SQLite(f *testing.F) {
	for _, data := range treeBindCorpus(8) {
		f.Add(data)
	}
	f.Add([]byte{})
	for _, data := range treeBindCacheSeeds {
		f.Add(data)
	}
	h := newTreeBinds(f, sqliteLeakDialect, newSQLiteLeakEngine(f), runtime.StyleQuestion)
	f.Fuzz(func(t *testing.T, data []byte) {
		h.checkInput(t, data)
	})
}
