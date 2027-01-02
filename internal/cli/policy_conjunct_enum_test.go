package cli

import (
	"cmp"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/policy"
	"github.com/moznion/go-sqletch/internal/shape"
	"github.com/moznion/go-sqletch/internal/template"
)

// Bounded exhaustive check of where the weaver puts the tenant conjunct
// in the TEXT of a WHERE or ON (testing.md §7.9). tools/placement-smt
// varies the join tree around simple predicates; here the joins are
// fixed and the expression varies: every text a small grammar can build,
// with the spellings that a lexical reader can misread (operators looser
// than AND, an AND that joins no conjuncts, names spelled like clause
// keywords, comments, template constructs), in each place a conjunct can
// go.
//
// The grammar writes no parentheses of its own, so a text may bind in
// another way than it was built. What it means is for the engine to say:
//
//   - a tenant-1 caller's answer is the same whatever rows tenant 2 has
//     (tenant2Perturbations);
//   - where no other tenant has a row, it is the unwoven answer
//     (ownOnly).
//
// A text the engine refuses as written is skipped, and a refusal by the
// weaver is allowed; both are counted. Each statement is judged as a
// derived table of a larger one (conjRun.eval), which is what makes the
// number affordable, and the first finding of each form is run again on
// its own.

// conjExpr is one generated text. special names the one unusual
// production in it ("" when it has none).
type conjExpr struct {
	text, special string
	size          int
	uses          []string // what liveness counts: each production in it, or the lead and the word
}

// conjProd is a production of the operator family: a text with an
// optional hole (·) for an expression. A special one occurs at most once
// in a text.
type conjProd struct {
	text    string
	special bool
}

// conjGrammar is the vocabulary of one dialect.
type conjGrammar struct {
	prods []conjProd
	ops   []conjProd
	// leads × words are the word atoms: a name or call spelled like a
	// keyword behind each operator that expects an operand.
	leads, words []string
	// wordCols are the columns of the words table; all hold wordVal.
	wordCols []string
	wordVal  string
	setup    []string
	// from is the words relation(s); size bounds the operator family.
	from string
	size int
}

const (
	conjV = "h.v = 0"            // true for half of each tenant's rows
	conjK = "h.k = 1"            // another ordinary comparison
	conjT = "h.tenant_id = :tid" // the policy's own text, written by hand
)

var (
	conjPlainProds = []conjProd{{conjV, false}, {conjT, false}, {"NOT ·", false}, {"(·)", false}}
	conjPlainOps   = []conjProd{{" AND ", false}, {" OR ", false}}
	conjProds      = append(slices.Clone(conjPlainProds), []conjProd{
		{"h.v BETWEEN 0 AND 0", true},
		{"TRUE BETWEEN FALSE AND ·", true},
		{"· IS NOT TRUE", true},
		{"CASE WHEN · THEN 1 = 1 ELSE 1 = 0 END", true},
		{"CASE WHEN h.v = 0 THEN 1 = 1 ELSE · END", true},
		{"h.v = 1 --1", true},
		{"h.v @in(:ks)", true},
		{"(·) @in(:ks)", true},
		// The scanner takes the dotted name for the clause, so it lets an
		// @in into an ON behind it.
		{"w.having = 1 AND h.v @in(:ks)", true},
		{"w.having = 1 AND (·) @in(:ks)", true},
	}...)
	conjOps = append(slices.Clone(conjPlainOps), conjProd{" AND /* ) OR ' */", true}, conjProd{" -- AND '(\nOR\n", true})
)

func conjGrammarFor(d leakDialect) conjGrammar {
	g := conjGrammar{prods: slices.Clone(conjProds), ops: slices.Clone(conjOps), from: "words AS w", wordVal: "1", size: 3}
	bare := d.wordCols()
	var own, dotted, calls []string
	switch d.name {
	case "postgres":
		g.wordVal = "'UTC'"
		own = []string{"set", "within", "between", "by", "over", "filter", "zone"}
		dotted = []string{"order", "group", "limit", "where", "having", "union", "case", "end", "and", "or", "left", "join", "on", "window", "fetch", "for"}
		g.wordCols = slices.Concat(own, dotted)
		for _, f := range []string{"full", "inner", "cross", "natural"} {
			g.setup = append(g.setup, `CREATE FUNCTION "`+f+`"(text) RETURNS text LANGUAGE sql IMMUTABLE AS 'SELECT $1'`)
			calls = append(calls, f+"(w.t)")
		}
		calls = append(calls, "left(w.t, 3)", "right (w.t, 3)")
		g.prods = append(g.prods, conjProd{"(ARRAY[·])[1]", true})
		g.leads = []string{
			"h.secret <> ¤", "h.v = ¤", "h.secret NOT LIKE ¤", "timestamp '2026-01-01' AT TIME ZONE ¤ IS NOT NULL",
			"'V' BETWEEN SYMMETRIC ¤ AND 'A'", "h.secret OPERATOR(pg_catalog.<>) ¤", "h.secret IS DISTINCT FROM ¤",
			"h.secret NOT SIMILAR TO ¤", "¤ <> 'x'", "'V' BETWEEN 'A' AND ¤", "¤ IS NOT NULL",
		}
	case "mysql":
		g.size = 4
		own = []string{"begin", "next", "within"}
		dotted = []string{"order", "group", "limit", "where", "having", "union", "case", "and", "or", "left", "join", "on", "window", "for", "set", "interval"}
		g.wordCols = slices.Concat(own, dotted)
		g.from = "words AS w CROSS JOIN words2 AS `group`"
		g.setup = []string{
			"DROP TABLE IF EXISTS words2",
			"CREATE TABLE words2 (k2 INTEGER NOT NULL, `1limit` INTEGER, `1` INTEGER, `order` INTEGER)",
			"INSERT INTO words2 VALUES (1, 1, 1, 1)",
		}
		calls = []string{
			"left('1', 1)", "right('1', 1)", "interval(0, 1)", "if(1, 1, 0)", "mod(1, 2)",
			"@limit", "@a.order", "@@session.autocommit", "group.k2", "group.1limit", "group.1", "group.order",
		}
		g.prods = append(g.prods, conjProd{"@x := ·", true}, conjProd{"'2020-01-01' < NOW() - INTERVAL · DAY", true}, conjProd{"{x ·}", true})
		g.ops = append(g.ops, conjProd{" XOR ", true}, conjProd{" || ", true}, conjProd{" && ", true})
		g.leads = []string{
			"h.v = ¤", "h.v <> ¤", "h.v <=> ¤", "h.v BETWEEN ¤ AND 1", "h.v NOT LIKE ¤", "h.v = BINARY ¤", "h.v DIV ¤", "h.v MOD ¤ = 0",
			"'2020-01-01' < NOW() - INTERVAL ¤ DAY", "h.v REGEXP ¤", "¤ = 1", "¤",
		}
	default:
		own = []string{"left", "right", "full", "inner", "cross", "natural", "outer", "over", "filter", "within", "by", "replace"}
		dotted = []string{"left", "over"}
		g.wordCols = append(slices.Clone(own), "having")
		calls = []string{"replace(1, 2, 3)", "max(1, 0)"}
		g.leads = []string{
			"h.v = ¤", "h.v <> ¤", "h.v IS NOT ¤", "h.v IS DISTINCT FROM ¤", "h.v BETWEEN ¤ AND 1", "h.v BETWEEN 0 AND ¤", "h.v NOT LIKE ¤", "h.v GLOB ¤",
			"h.v || ¤", "h.v COLLATE nocase = ¤", "¤ = 1", "¤",
		}
	}
	g.words = slices.Concat(bare, own)
	for _, c := range dotted {
		g.words = append(g.words, "w."+c)
	}
	g.words = append(g.words, calls...)
	return g
}

// create builds the words relation: one row, every word column holding
// the same value.
func (g conjGrammar) create(t *testing.T, d leakDialect, eng leakEngine) {
	t.Helper()
	quote, typ := `"`, "INTEGER"
	switch d.name {
	case "mysql":
		quote = "`"
	case "postgres":
		typ = "TEXT"
	}
	defs, vals := []string{"k INTEGER NOT NULL", "t VARCHAR(8) NOT NULL"}, []string{"1", "'UTC'"}
	for _, c := range g.wordCols {
		if c == "having" { // compared with 1 on every dialect
			defs, vals = append(defs, quote+c+quote+" INTEGER"), append(vals, "1")
			continue
		}
		defs, vals = append(defs, quote+c+quote+" "+typ), append(vals, g.wordVal)
	}
	stmts := slices.Concat([]string{
		"DROP TABLE IF EXISTS words", "CREATE TABLE words (" + strings.Join(defs, ", ") + ")",
		"INSERT INTO words VALUES (" + strings.Join(vals, ", ") + ")",
	}, g.setup)
	for _, s := range stmts {
		if err := eng.exec(conjRename(d, s), nil); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	t.Cleanup(func() {
		for _, s := range []string{"DROP TABLE IF EXISTS words", "DROP TABLE IF EXISTS words2"} {
			_ = eng.exec(conjRename(d, s), nil)
		}
	})
}

var conjTableRe = regexp.MustCompile(`\b(words2?)\b`)

func conjRename(d leakDialect, s string) string {
	if d.tableSuffix != "" {
		s = conjTableRe.ReplaceAllString(s, "${1}_"+d.tableSuffix)
	}
	return d.rename(s)
}

// operators returns every text of at most size productions, where an
// operand and a form with a hole count one each.
func (g conjGrammar) operators(size int) []conjExpr {
	// by[n][s]: the texts of exactly n productions, s of them special.
	type set = map[string]conjExpr
	by := make([][2]set, size+1)
	idx := func(special bool) int {
		if special {
			return 1
		}
		return 0
	}
	for n := 1; n <= size; n++ {
		by[n] = [2]set{{}, {}}
		add := func(s int, text, special, prod string, parts ...conjExpr) {
			if _, ok := by[n][s][text]; ok {
				return
			}
			uses := []string{prod}
			for _, p := range parts {
				uses = append(uses, p.uses...)
			}
			slices.Sort(uses)
			by[n][s][text] = conjExpr{text, special, n, slices.Compact(uses)}
		}
		for _, p := range g.prods {
			ps, name := idx(p.special), ""
			if p.special {
				name = p.text
			}
			if !strings.Contains(p.text, "·") {
				if n == 1 {
					add(ps, p.text, name, p.text)
				}
				continue
			}
			for s := 0; n > 1 && s+ps <= 1; s++ {
				for _, k := range slices.Sorted(maps.Keys(by[n-1][s])) {
					add(s+ps, strings.Replace(p.text, "·", k, 1), cmp.Or(name, by[n-1][s][k].special), p.text, by[n-1][s][k])
				}
			}
		}
		for _, op := range g.ops {
			os, name := idx(op.special), ""
			if op.special {
				name = strings.TrimSpace(op.text)
			}
			for l := 1; l < n; l++ {
				for ls := 0; ls+os <= 1; ls++ {
					for rs := 0; ls+rs+os <= 1; rs++ {
						for _, a := range slices.Sorted(maps.Keys(by[l][ls])) {
							for _, b := range slices.Sorted(maps.Keys(by[n-l][rs])) {
								x, y := by[l][ls][a], by[n-l][rs][b]
								add(ls+rs+os, a+op.text+b, cmp.Or(name, x.special, y.special), strings.TrimSpace(op.text), x, y)
							}
						}
					}
				}
			}
		}
	}
	var out []conjExpr
	for n := 1; n <= size; n++ {
		for s := range 2 {
			for _, k := range slices.Sorted(maps.Keys(by[n][s])) {
				out = append(out, by[n][s][k])
			}
		}
	}
	return out
}

// conjFrames are the surroundings of a word atom (§): in the full run
// every chain of at most three comparisons, otherwise a choice of them
// with an operator on each side.
func conjFrames(full bool) []conjExpr {
	if !full {
		return []conjExpr{
			{"§", "", 1, nil}, {"§ OR " + conjV, "", 2, nil}, {conjV + " OR §", "", 2, nil}, {conjT + " AND §", "", 2, nil}, {"§ AND " + conjT, "", 2, nil},
			{conjT + " AND § OR " + conjV, "", 3, nil}, {conjV + " OR § AND " + conjT, "", 3, nil}, {"§ OR " + conjV + " AND " + conjT, "", 3, nil},
		}
	}
	atoms, ops := []string{conjV, conjT}, []string{" AND ", " OR "}
	out := []conjExpr{{"§", "", 1, nil}}
	for _, o := range ops {
		for _, a := range atoms {
			out = append(out, conjExpr{"§" + o + a, "", 2, nil}, conjExpr{a + o + "§", "", 2, nil})
			for _, p := range ops {
				for _, b := range atoms {
					out = append(out, conjExpr{"§" + o + a + p + b, "", 3, nil}, conjExpr{a + o + "§" + p + b, "", 3, nil}, conjExpr{a + o + b + p + "§", "", 3, nil})
				}
			}
		}
	}
	return out
}

func (g conjGrammar) wordAtoms(full bool) []conjExpr {
	var out []conjExpr
	for _, l := range g.leads {
		for _, w := range g.words {
			atom := strings.ReplaceAll(l, "¤", w)
			for _, f := range conjFrames(full) {
				out = append(out, conjExpr{strings.ReplaceAll(f.text, "§", atom), atom, f.size, []string{l, w}})
			}
		}
	}
	return out
}

// conjBehind are the constructs that can stand behind an expression,
// conjBefore those that can open one.
var (
	conjBehind = []string{
		"\n@if-present(f)\n AND h.v = :f\n@endif\n",
		"\n@if-present(f)\n AND h.k = :f OR " + conjV + "\n@endif\n",
		"\n@if-present(f)\n AND (h.v = :f OR " + conjV + ")\n@endif\n",
		"\n@if-present(f)\n AND (h.v = :f OR " + conjT + ")\n@endif\n",
		"\n@when(f = 1)\n AND " + conjK + "\n@end\n",
		"\n@when(f = 1)\n AND " + conjK + " OR " + conjV + "\n@end\n",
		"\n@choose(m)\n@case(a) AND " + conjK + "\n@case(b) OR " + conjV + "\n@end\n",
		"\n@choose(m)\n@case(a) AND " + conjT + "\n@case(b) AND " + conjK + "\n@end\n",
		"\n@choose(m)\n@case(a) ORDER BY h.id\n@default\n@end\n",
		"\n@choose(m)\n@case(a) ORDER BY h.id\n@case(b) ORDER BY h.v\n@end\n",
		"\n@choose(m)\n@case(a) GROUP BY 1, 2\n@default\n@end\n",
		"\n@choose(m)\n@case(a) GROUP BY 1, 2\n@case(b) GROUP BY 2, 1\n@end\n",
		"\n@order-by(s)\n@key(a) h.id\n@end\n",
		"\n@order-by(s)\n@key(a) h.id\n@default ORDER BY h.v\n@end\n",
		" @in(:ks) ",
	}
	conjBefore = []string{
		"\n@choose(m)\n@case(a) " + conjV + "\n@case(b) " + conjK + "\n@end\n",
		"\n@choose(m)\n@case(a) " + conjT + "\n@case(b) " + conjV + "\n@end\n",
		"\n@choose(m)\n@case(a) " + conjT + " AND\n@default\n@end\n",
	}
)

func conjConstructs(full bool) []conjExpr {
	size := 2
	if full {
		size = 3
	}
	plain := conjGrammar{prods: conjPlainProds, ops: conjPlainOps}.operators(size)
	name := func(k string) string { return strings.Join(strings.Fields(k), " ") }
	var out []conjExpr
	for _, k := range conjBehind {
		for _, e := range plain {
			for _, r := range []string{"", "AND " + conjV, "OR " + conjV, "AND " + conjT, "OR " + conjT, "IS NOT TRUE"} {
				out = append(out, conjExpr{e.text + k + r, name(k), e.size + 1, []string{name(k)}})
			}
		}
	}
	for _, k := range conjBefore {
		out = append(out, conjExpr{k, name(k), 1, []string{name(k)}})
		for _, e := range plain {
			for _, op := range []string{"", "AND ", "OR "} {
				out = append(out, conjExpr{k + op + e.text, name(k), e.size + 1, []string{name(k)}})
			}
		}
	}
	return out
}

// conjContext is one place for the expression (§). ref is the same
// statement with the conjunct where a reader that knows the extent of
// the expression would put it; it tells a needless refusal. tails are
// what can follow the clause.
type conjContext struct {
	name, text, ref string
	tails           []string
}

func conjContexts(d leakDialect, from string) []conjContext {
	// Every context returns three columns of the same types, so that
	// evalBatch can compare all of them whatever statements share a batch.
	const cols = "SELECT h.id AS n, w.k AS m, TRUE AS ok FROM "
	preserved := cols + "orders AS h LEFT JOIN words AS w ON §"
	cs := []conjContext{
		{"WHERE", cols + from + " CROSS JOIN orders AS h WHERE §", "", []string{"", " ORDER BY 1", " GROUP BY 1, 2", " LIMIT 1000"}},
		{"LEFT JOIN ON", cols + from + " LEFT JOIN orders AS h ON §", "",
			[]string{"", " WHERE w.k = 1", " LEFT JOIN acc AS a ON a.id = h.acc_id", " ORDER BY 1", " CROSS JOIN acc AS a"}},
		{"JOIN ON", cols + from + " JOIN orders AS h ON §", "", []string{"", " WHERE w.k = 1"}},
		{"ON, preserved side", preserved, preserved + "\n WHERE " + conjT, []string{""}},
	}
	if d.rightJoin {
		cs = append(cs, conjContext{"RIGHT JOIN ON", cols + "orders AS h RIGHT JOIN words AS w ON §", "", []string{"", " WHERE w.k = 1"}})
	}
	if d.name != "mysql" { // a set operation is refused there (SQLETCH103)
		cs = append(cs, conjContext{"UNION branch", cols + from + " CROSS JOIN orders AS h WHERE §", "", []string{" UNION ALL SELECT a.id, a.id, TRUE FROM acc AS a"}})
	}
	if d.name == "postgres" { // the one dialect that takes any word as an output label
		sel := "SELECT h.id AS n, w.k AS where, TRUE AND § AND TRUE AS ok FROM " + from + " CROSS JOIN orders AS h"
		cs = append(cs, conjContext{"select list", sel, sel + " WHERE " + conjT, []string{""}})
	}
	for i := range cs {
		if cs[i].ref == "" {
			cs[i].ref = strings.Replace(cs[i].text, "§", "("+conjT+") AND (§\n)\n", 1)
		}
	}
	return cs
}

// conjArm is one shape of one template, as constant SQL.
type conjArm struct {
	ctx, special string
	size         int
	uses         []string
	src          string
	plain, woven string
	credited     bool // the weaver added nothing
}

// conjStats counts what the run saw in one context.
type conjStats struct {
	templates     int // generated
	otherRules    int // refused by a rule that is not the weaver's
	refused       int // SQLETCH125 or SQLETCH124
	unscoped      int // … SQLETCH124: the enforcement does not find what was woven
	needless      int // … SQLETCH125 although a correct placement exists
	unrendered    int // shapes the unwoven template does not render
	engineRefused int // shapes the engine refuses as written
	loud          int // … refuses only as woven
	judged        int
	foreign       int // judged, and tenant 2's rows matter unwoven
	credited      int // judged, nothing was woven
}

type conjRun struct {
	t     *testing.T
	d     leakDialect
	eng   leakEngine
	drv   driver
	stats map[string]*conjStats
	// why holds the first refusal of each used production.
	why   map[string]string
	batch int
}

var (
	conjDollar = regexp.MustCompile(`\$\d+`)
	conjHeader = regexp.MustCompile(`(?m)^-- @param .*\n`)
)

// literal spells r with its parameters as constants: the caller is
// tenant 1, f is the value of :f, and ks picks the @in list (lists).
func (r *conjRun) literal(rd ast.Rendering, f, ks int) string {
	val := func(n int) string {
		switch {
		case rd.ParamsSeq[n] == "f":
			return strconv.Itoa(f)
		case rd.ParamsSeq[n] != "ks":
			return "1"
		case r.d.name == "postgres" && ks > 1: // for a boolean operand
			return "ARRAY[" + strconv.Itoa(ks-2) + "]::int[]::boolean[]"
		case r.d.name == "postgres":
			return "ARRAY[" + strconv.Itoa(ks) + "]::bigint[]"
		}
		return strconv.Itoa(ks)
	}
	sql := conjHeader.ReplaceAllString(rd.SQL, "")
	if r.d.name == "postgres" {
		return conjDollar.ReplaceAllStringFunc(sql, func(s string) string {
			n, _ := strconv.Atoi(s[1:])
			return val(n - 1)
		})
	}
	parts := strings.Split(sql, "?") // the grammar writes no other '?'
	for i := range parts[1:] {
		parts[i] += val(i)
	}
	return strings.Join(parts, "")
}

// conjFs are the values of :f. One is the caller's tenant and one is
// not (it is the other tenant's), so a statement that binds :f where
// :tid belongs, or the reverse, has another answer.
var conjFs = []int{1, 2}

// lists is the number of @in lists literal knows: one that holds 0 and
// one that holds 1, on PostgreSQL also as booleans.
func (r *conjRun) lists() int {
	if r.d.name == "postgres" {
		return 4
	}
	return 2
}

func (r *conjRun) scan(stmt string) (*template.QueryTemplate, []diagnostics.Diagnostic) {
	src := conjRename(r.d, statementCase(r.d, stmt).src)
	f, diags := template.NewScanner(r.drv.profile).ScanFile("q.sql", []byte(src))
	if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
		return nil, diags
	}
	return f.Queries[0], nil
}

// weave runs one template through the pipeline's scan sequence and the
// enforcement, like judgeCaseShapes. It returns the template's shapes,
// or for a refused one its plain text beside that of ref. A shape that
// only the unwoven template renders is a finding.
func (r *conjRun) weave(ctx string, e conjExpr, stmt, ref string) (arms []conjArm, refused *conjArm, finding string) {
	st := r.stats[ctx]
	st.templates++
	note := func(diags []diagnostics.Diagnostic) {
		for _, dg := range diags {
			for _, u := range e.uses {
				if dg.Severity == diagnostics.Error && r.why[u] == "" {
					r.why[u] = string(dg.Code) + " " + dg.Message
				}
			}
		}
	}
	q, diags := r.scan(stmt)
	if q == nil {
		note(diags)
		st.otherRules++
		return nil, nil, ""
	}
	pols := leakPolicies(r.d, 0)
	wres, rs, diags, err := scanChecks(r.drv, pols, q, 0, false)
	if err != nil || diagnostics.HasErrors(diags) || len(rs) == 0 {
		note(diags)
		for _, dg := range diags {
			if dg.Severity == diagnostics.Error && dg.Code != diagnostics.CodePolicyUnweavable {
				st.otherRules++
				return nil, nil, ""
			}
		}
		st.refused++
		if ref == "" {
			return nil, nil, ""
		}
		rq, _ := r.scan(ref)
		if rq == nil {
			return nil, nil, ""
		}
		pr, err1 := ast.Render(r.drv.profile, q, nil)
		rr, err2 := ast.Render(r.drv.profile, rq, nil)
		if err1 != nil || err2 != nil {
			return nil, nil, ""
		}
		return nil, &conjArm{ctx: ctx, special: e.special, size: e.size, src: stmt, plain: r.literal(pr, 1, 1), woven: r.literal(rr, 1, 1)}, ""
	}
	tree, err := r.drv.frontend.Parse(rs[0].SQL)
	if err != nil {
		return nil, nil, fmt.Sprintf("WOVEN TEXT NOT PARSED: %v\n%s", err, rs[0].SQL)
	}
	if ed := policy.Enforce(r.drv.profile, r.drv.frontend, pols, wres.Query, tree, rs[0]); diagnostics.HasErrors(ed) {
		st.refused++
		st.unscoped++
		return nil, nil, fmt.Sprintf("ENFORCE REFUSES: what was woven\ntemplate: %s\nwoven: %s", stmt, conjHeader.ReplaceAllString(rs[0].SQL, ""))
	}
	keys, _ := shape.EnumerateExpand(wres.Query, 64, r.d.name != "postgres")
	for _, k := range keys {
		plain, err1 := ast.RenderShape(r.drv.profile, q, k.Guards, k.Selection(), k.OrderSelection(), k.InSelection())
		woven, err2 := ast.RenderShape(r.drv.profile, wres.Query, k.Guards, k.Selection(), k.OrderSelection(), k.InSelection())
		if err1 != nil {
			st.unrendered++
			continue
		}
		if err2 != nil {
			if finding == "" {
				finding = fmt.Sprintf("ONLY THE WOVEN SHAPE FAILS TO RENDER: %v\ntemplate: %s\nunwoven: %s", err2, stmt, r.literal(plain, 1, 1))
			}
			continue
		}
		for _, f := range conjFs {
			if f != conjFs[0] && !slices.Contains(plain.ParamsSeq, "f") && !slices.Contains(woven.ParamsSeq, "f") {
				break
			}
			for ks := range r.lists() {
				if ks > 0 && !slices.Contains(plain.ParamsSeq, "ks") {
					break
				}
				a := conjArm{ctx: ctx, special: e.special, size: e.size, uses: e.uses, src: stmt, plain: r.literal(plain, f, ks), woven: r.literal(woven, f, ks)}
				a.credited = a.plain == a.woven
				arms = append(arms, a)
			}
		}
	}
	return arms, nil, finding
}

// conjAnswer is one statement's rows as a multiset, or its error.
type conjAnswer struct {
	rows string
	err  error
}

// eval runs the statements on the data as changed by state ("": as it
// is). They go to the engine batch at a time, each one a derived table
// of a UNION ALL; a batch that fails is split.
func (r *conjRun) eval(state string, stmts []string, batch int) []conjAnswer {
	r.t.Helper()
	out := make([]conjAnswer, len(stmts))
	type span struct{ lo, hi int }
	var todo []span
	for lo := 0; lo < len(stmts); lo += batch {
		todo = append(todo, span{lo, min(lo+batch, len(stmts))})
	}
	// drain stops at the first failure when asked to: a failed statement
	// ends a PostgreSQL transaction.
	drain := func(stop bool) {
		for len(todo) > 0 {
			s := todo[0]
			todo = todo[1:]
			err := r.evalBatch(stmts[s.lo:s.hi], out[s.lo:s.hi])
			if err == nil {
				continue
			}
			if s.hi-s.lo == 1 {
				out[s.lo].err = err
			} else {
				mid := (s.lo + s.hi) / 2
				todo = append([]span{{s.lo, mid}, {mid, s.hi}}, todo...)
			}
			if stop {
				return
			}
		}
	}
	if state == "" {
		drain(false)
		return out
	}
	for len(todo) > 0 {
		perturbed(r.t, r.eng, r.d.rename(state), func() { drain(true) })
	}
	return out
}

// evalBatch answers with every column of each statement, like a
// statement on its own: the two are compared with each other when only
// one of a pair shared a batch.
func (r *conjRun) evalBatch(stmts []string, out []conjAnswer) error {
	if len(stmts) == 1 {
		_, rows, err := r.eng.query(stmts[0], nil)
		if err == nil {
			out[0].rows = canonRows(rows)
		}
		return err
	}
	arms := make([]string, len(stmts))
	for i, s := range stmts {
		arms[i] = fmt.Sprintf("SELECT %d AS i, d%d.* FROM (\n%s\n) AS d%d", i, i, s, i)
	}
	_, got, err := r.eng.query(strings.Join(arms, "\nUNION ALL\n"), nil)
	if err != nil {
		return err
	}
	rows := make([][][]string, len(stmts))
	for _, row := range got {
		i, err := strconv.Atoi(row[0])
		if err != nil {
			return err
		}
		rows[i] = append(rows[i], row[1:])
	}
	for i := range rows {
		out[i].rows = canonRows(rows[i])
	}
	return nil
}

// conjVerdict is what the engine shows for one pair of statements.
type conjVerdict struct {
	ran     bool  // the unwoven statement runs
	loud    error // the woven one does not
	foreign bool  // unwoven, tenant 2's rows are part of the answer
	finding string
}

// judge compares the answers of each arm's plain and woven statement.
func (r *conjRun) judge(arms []conjArm, batch int) []conjVerdict {
	r.t.Helper()
	out := make([]conjVerdict, len(arms))
	stmts := make([]string, len(arms))
	for i, a := range arms {
		stmts[i] = a.plain
	}
	full := r.eval("", stmts, batch)
	var idx []int
	var woven, both []string
	for i, a := range arms {
		if full[i].err == nil {
			idx = append(idx, i)
			woven = append(woven, a.woven)
			both = append(both, a.plain, a.woven)
		}
	}
	wfull := r.eval("", woven, batch)
	alone := r.eval(ownOnly[0], both, batch)
	empty := r.eval(ownOnly[1], both, batch)
	moved := r.eval(tenant2Perturbations[1], woven, batch)
	for k, i := range idx {
		v := &out[i]
		pAlone, wAlone, pEmpty, wEmpty := alone[2*k], alone[2*k+1], empty[2*k], empty[2*k+1]
		if pAlone.err != nil || pEmpty.err != nil {
			continue // it fails as written on some data
		}
		v.ran = true
		v.foreign = full[i].rows != pAlone.rows
		v.loud = cmp.Or(wfull[k].err, wAlone.err, wEmpty.err, moved[k].err)
		switch {
		case v.loud != nil:
		case wfull[k].rows != wAlone.rows || wfull[k].rows != moved[k].rows:
			v.finding = "TENANT LEAK: tenant 2's rows change tid=1's answer"
		case pAlone.rows != wAlone.rows || pEmpty.rows != wEmpty.rows:
			v.finding = "OWN ROWS CHANGED: with no other tenant's row present the woven answer is not the unwoven one"
		}
	}
	return out
}

// conjRefusals are the kinds that refuse a safe query: counted, no
// failure.
var conjRefusals = map[string]bool{"ENFORCE REFUSES": true, "NEEDLESS REFUSAL": true}

// conjFinding is the smallest statement of one kind of finding in one
// context with one special production, and how many there are.
type conjFinding struct {
	kind, ctx, special, text string
	size, n                  int
}

// checkConjuncts enumerates and judges the space of d. The result also
// says which special productions were generated, and which of them
// reached a judgment.
func checkConjuncts(t *testing.T, d leakDialect, eng leakEngine) (fs []conjFinding, stats map[string]*conjStats, live map[string]bool, why map[string]string) {
	t.Helper()
	requireFixture(t, d, eng, "(before the enumeration)")
	full := os.Getenv("SQLETCH_LEAK_FULL") != ""
	g := conjGrammarFor(d)
	if full {
		g.size++
	}
	g.create(t, d, eng)
	r := &conjRun{t: t, d: d, eng: eng, drv: driverFor(config.Config{Dialect: d.name}), stats: map[string]*conjStats{}, why: map[string]string{}, batch: 40}
	if d.name == "sqlite" {
		r.batch = 1 // in process: a batch saves nothing
	}
	live = map[string]bool{}

	groups := map[string]*conjFinding{}
	report := func(kind string, a conjArm, text string) {
		if conjRefusals[kind] {
			a.special = "" // one line per context is enough
		}
		key := kind + "\x00" + a.ctx + "\x00" + a.special
		f := groups[key]
		if f == nil {
			f = &conjFinding{kind: kind, ctx: a.ctx, special: a.special, size: 1 << 30}
			groups[key] = f
		}
		f.n++
		if size := a.size<<16 + len(a.src); size < f.size {
			f.size, f.text = size, text
		}
	}
	var arms, refused []conjArm
	exprs := slices.Concat(g.operators(g.size), g.wordAtoms(full), conjConstructs(full))
	for _, c := range conjContexts(d, g.from) {
		r.stats[c.name] = &conjStats{}
		for i, e := range exprs {
			for _, u := range e.uses {
				if !live[u] {
					live[u] = false // generated, not judged yet
				}
			}
			tails := c.tails
			if e.size > 2 && !full { // every tail behind a short text, one behind a longer one
				tails = tails[i%len(tails):][:1]
			}
			for _, tail := range tails {
				stmt, ref := strings.Replace(c.text, "§", e.text, 1)+tail, ""
				if !strings.Contains(e.text, "@in") && !strings.Contains(e.text, "\n@") { // a construct has no place in parentheses
					ref = strings.Replace(c.ref, "§", e.text, 1) + tail
				}
				as, rf, finding := r.weave(c.name, e, stmt, ref)
				if kind, _, ok := strings.Cut(finding, ":"); ok {
					report(kind, conjArm{ctx: c.name, special: e.special, size: e.size, src: stmt}, finding)
				}
				if rf != nil {
					refused = append(refused, *rf)
				}
				arms = append(arms, as...)
			}
		}
	}
	for i, v := range r.judge(arms, r.batch) {
		a := arms[i]
		st := r.stats[a.ctx]
		if !v.ran {
			st.engineRefused++
			continue
		}
		for _, u := range a.uses {
			live[u] = true
		}
		if v.loud != nil {
			st.loud++
			report("ONLY THE WOVEN STATEMENT FAILS", a, fmt.Sprintf("%v\ntemplate: %s\nwoven: %s", v.loud, a.src, a.woven))
			continue
		}
		st.judged++
		if v.foreign {
			st.foreign++
		}
		if a.credited {
			st.credited++
		}
		if kind, _, ok := strings.Cut(v.finding, ":"); ok {
			note := ""
			if k := groups[kind+"\x00"+a.ctx+"\x00"+a.special]; r.batch > 1 && k == nil {
				if r.judge([]conjArm{a}, 1)[0].finding != v.finding {
					note = " (not confirmed by the statement on its own)"
				}
			}
			report(kind, a, fmt.Sprintf("%s%s\ntemplate: %s\nunwoven: %s\nwoven: %s", v.finding, note, a.src, a.plain, a.woven))
		}
	}
	for i, v := range r.judge(refused, r.batch) {
		if v.ran && v.loud == nil && v.finding == "" {
			r.stats[refused[i].ctx].needless++
			report("NEEDLESS REFUSAL", refused[i], "template: "+refused[i].src)
		}
	}
	requireFixture(t, d, eng, "(after the enumeration)")
	for _, k := range slices.Sorted(maps.Keys(groups)) {
		fs = append(fs, *groups[k])
	}
	return fs, r.stats, live, r.why
}

// conjNeverJudged are the productions no statement of which reaches the
// engine, because another rule refuses the form: a @choose is no part of
// a WHERE or ON, and SQLite has no dotted reserved word, so the scanner
// is never misled by one. They stay in the grammar: when a form becomes
// legal, it is judged. Every other production must be judged.
func conjNeverJudged(d leakDialect, use string) bool {
	return strings.HasPrefix(use, "@choose(m) @case(a) AND") || strings.HasPrefix(use, "@choose(m) @case(a) h.") ||
		d.name == "sqlite" && strings.HasPrefix(use, "w.having")
}

// requireConjuncts runs the enumeration of d. floor is the number of
// shapes that must be judged in each context.
func requireConjuncts(t *testing.T, d leakDialect, eng leakEngine, floor int) {
	t.Helper()
	fs, stats, live, why := checkConjuncts(t, d, eng)
	slices.SortStableFunc(fs, func(a, b conjFinding) int {
		return cmp.Or(cmp.Compare(a.kind, b.kind), cmp.Compare(a.size, b.size))
	})
	for _, f := range fs {
		log := t.Errorf
		if conjRefusals[f.kind] {
			log = t.Logf
		}
		log("%s (%s, %d of this form)\n%s", f.kind, f.ctx, f.n, f.text)
	}
	for _, k := range slices.Sorted(maps.Keys(stats)) {
		st := *stats[k]
		t.Logf("%s, %s: %+v", d.name, k, st)
		// Tenant 2's rows must matter unwoven for most statements, or the
		// leak half is judged vacuously.
		if st.judged < floor || st.foreign*2 < st.judged {
			t.Errorf("%s, %s: %d shapes judged (want at least %d), %d of them read tenant 2 unwoven", d.name, k, st.judged, floor, st.foreign)
		}
	}
	for _, k := range []string{"WHERE", "LEFT JOIN ON"} {
		if stats[k].credited == 0 {
			t.Errorf("%s, %s: no hand-written conjunct was credited", d.name, k)
		}
	}
	for _, u := range slices.Sorted(maps.Keys(live)) {
		if !live[u] && !conjNeverJudged(d, u) {
			t.Errorf("no statement with %q was judged: %s", u, why[u])
		}
	}
}

// requireConjBatches checks the batching itself: the statements of all
// contexts fit in one batch, each has the same answer there, on its own
// and beside a statement the engine refuses, and a statement that
// differs in its last column alone has another answer.
func requireConjBatches(t *testing.T, d leakDialect, eng leakEngine) {
	t.Helper()
	g := conjGrammarFor(d)
	g.create(t, d, eng)
	r := &conjRun{t: t, d: d, eng: eng}
	var stmts []string
	cs := conjContexts(d, g.from)
	for _, c := range cs {
		s := conjRename(d, strings.Replace(c.text, "§", conjV, 1)+c.tails[0])
		changed := strings.Replace(s, "TRUE AS ok", "FALSE AS ok", 1)
		if changed == s {
			t.Fatalf("%s: no column ok", c.name)
		}
		stmts = append(stmts, s, changed)
	}
	one := make([]conjAnswer, len(stmts))
	if err := r.evalBatch(stmts, one); err != nil {
		t.Fatalf("the contexts do not fit in one batch: %v", err)
	}
	alone := r.eval("", stmts, 1)
	// The refused statement splits its batch unevenly: some neighbors end
	// up alone, others stay together.
	split := r.eval("", append([]string{"SELECT nosuch FROM nosuch"}, stmts...), len(stmts)+1)
	if split[0].err == nil {
		t.Fatal("the engine accepts the broken statement")
	}
	for i, s := range stmts {
		if alone[i].err != nil || split[i+1].err != nil {
			t.Fatalf("%v, %v\n%s", alone[i].err, split[i+1].err, s)
		}
		if one[i].rows != alone[i].rows || split[i+1].rows != alone[i].rows {
			t.Errorf("the answer depends on the batch\n%s\nbatch: %q\nsplit: %q\nalone: %q", s, one[i].rows, split[i+1].rows, alone[i].rows)
		}
	}
	for i, c := range cs {
		if one[2*i].rows == one[2*i+1].rows {
			t.Errorf("%s: a change of the column ok alone is not seen", c.name)
		}
	}
}

// An ordinary production counts for liveness like a special one: a text
// names each production that its spelling shows, and no other.
func TestConjunctProductionsAreCounted(t *testing.T) {
	spelled := map[string]string{conjV: conjV, conjT: conjT, "NOT ·": "NOT ", "(·)": "(", "AND": " AND ", "OR": " OR "}
	for _, p := range slices.Concat(conjPlainProds, conjPlainOps) {
		if spelled[strings.TrimSpace(p.text)] == "" {
			t.Errorf("no spelling given for %q", p.text)
		}
	}
	for _, d := range []leakDialect{sqliteLeakDialect, {name: "postgres"}, mysqlLeakDialect} {
		g := conjGrammarFor(d)
		for _, e := range g.operators(g.size) {
			if e.special != "" {
				if !slices.Contains(e.uses, e.special) {
					t.Fatalf("%s: %q does not count %q: %q", d.name, e.text, e.special, e.uses)
				}
				continue
			}
			for p, s := range spelled {
				if slices.Contains(e.uses, p) != strings.Contains(e.text, s) {
					t.Fatalf("%s: %q counts %q", d.name, e.text, e.uses)
				}
			}
		}
	}
}

func TestConjunctBatches_SQLite(t *testing.T) {
	requireConjBatches(t, sqliteLeakDialect, newSQLiteLeakEngine(t))
}

func TestPolicyWeaveNoLeak_Conjuncts_SQLite(t *testing.T) {
	requireConjuncts(t, sqliteLeakDialect, newSQLiteLeakEngine(t), 2000)
}
