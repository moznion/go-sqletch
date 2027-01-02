//go:build devdb

package cli

import (
	"context"
	"fmt"
	"math/big"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/policy"
	"github.com/moznion/go-sqletch/internal/shape"
	"github.com/moznion/go-sqletch/internal/template"
)

// The claim behind sqletch is that a few verified renderings stand for
// every reachable shape. This harness tests the claim itself: it
// generates templates, puts each through what `check` does (scanChecks,
// Describe of the verification renderings, resolvedChecks), and lets
// PostgreSQL prepare, type and plan every shape of those that pass. A
// passing template with a shape that fails, or that has other types, is
// a finding; a rejected template is not.
//
// The generator aims at what single substitutions miss: few parameters
// used in many places, with and without casts, and several @choose and
// @order-by blocks around GROUP BY and DISTINCT.
//
// Left out on purpose: an unqualified column in a subquery that an
// optional join provides. R3 does not check it (a documented limit).

type shapeEngine struct {
	ctx    context.Context
	drv    driver
	oracle dialect.Oracle
	cat    *cache.Catalog
	sfx    string
	alive  func() error
}

func newShapeEngine(tb testing.TB) *shapeEngine {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	tb.Cleanup(cancel)
	conn, cleanup, err := devdb.Acquire(ctx, devdb.Config{DSN: os.Getenv("SQLETCH_TEST_DSN"), AllowDestructive: true, ServerVersion: "16"})
	if err != nil {
		tb.Fatalf("acquire PostgreSQL: %v", err)
	}
	tb.Cleanup(cleanup)

	// Fuzz workers are processes sharing one server, and the catalog
	// snapshot covers every schema, so names carry the process id.
	e := &shapeEngine{ctx: ctx, drv: driverFor(config.Config{Dialect: "postgres"}),
		oracle: postgres.NewOracle(conn), sfx: fmt.Sprintf("_p%d", os.Getpid())}
	schema := "shapefuzz" + e.sfx
	stmts := []string{"DROP SCHEMA IF EXISTS " + schema + " CASCADE", "CREATE SCHEMA " + schema, "SET search_path TO " + schema}
	for _, t := range []string{"su", "sm"} {
		stmts = append(stmts, fmt.Sprintf("CREATE TABLE %s%s (id bigint NOT NULL, uid bigint NOT NULL, i integer NOT NULL, "+
			"name text NOT NULL, status text NOT NULL, d date NOT NULL, ts timestamptz NOT NULL, num numeric NOT NULL)", t, e.sfx))
	}
	for _, s := range stmts {
		if _, err := conn.Exec(ctx, s); err != nil {
			tb.Fatalf("%s: %v", s, err)
		}
	}
	tb.Cleanup(func() { _, _ = conn.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE") })
	if e.cat, err = e.oracle.Snapshot(ctx); err != nil {
		tb.Fatal(err)
	}
	e.alive = func() error {
		_, err := conn.Exec(ctx, "SELECT 1")
		return err
	}
	return e
}

// shapeGen decodes fuzz bytes as production choices. An exhausted input
// reads as zeros, and choice 0 is always the plain form.
type shapeGen struct {
	b      []byte
	i      int
	guards int
}

func (g *shapeGen) pick(n int) int {
	if g.i >= len(g.b) {
		return 0
	}
	v := int(g.b[g.i]) % n
	g.i++
	return v
}

func (g *shapeGen) one(of ...string) string { return of[g.pick(len(of))] }

// param is one of three shared parameters, sometimes cast.
func (g *shapeGen) param() string {
	p := g.one(":p", ":p", ":q", ":r")
	if g.pick(4) == 3 {
		p += "::" + g.one("bigint", "text", "timestamptz", "date")
	}
	return p
}

func (g *shapeGen) column(rel string) string {
	return rel + "." + g.one("id", "i", "name", "d", "ts", "num", "status")
}

func (g *shapeGen) predicate(rel string) string {
	switch g.pick(8) {
	case 5:
		return g.param() + g.one(" > 5", " IS NOT NULL", " = 'x'", " < now()")
	case 6:
		return g.param() + " = " + g.param()
	case 7:
		return "coalesce(" + g.param() + ", " + g.column(rel) + ") = " + g.column(rel)
	default:
		return g.column(rel) + g.one(" = ", " < ", " >= ") + g.param()
	}
}

// guarded wraps body in @if-present or @when. The guard is bound in the
// fragment, as R9 requires; two fragments may share one.
func (g *shapeGen) guarded(body func(bind string) string) string {
	if g.pick(5) == 4 {
		when := func(cond string) string { return "@when(" + cond + ")\n" + body("TRUE") + "\n@end\n" }
		// Both values of a flag, so that one fragment is always there.
		if g.pick(2) == 1 {
			return when("flag = true") + when("flag = false")
		}
		return when(g.one("mode = 'a'", "mode = 'b'", "mode != 'a'", "flag = true"))
	}
	n := g.guards
	if n > 0 && g.pick(3) == 2 {
		n--
	} else {
		g.guards++
	}
	return fmt.Sprintf("@if-present(g%d)\n%s\n@endif\n", n, body(fmt.Sprintf("u.id = :g%d", n)))
}

func (g *shapeGen) choose(name string, alternative func(i int) string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "@choose(%s)\n", name)
	for i := range 2 + g.pick(2) {
		fmt.Fprintf(&b, "@case(c%d)\n%s\n", i, alternative(i))
	}
	b.WriteString("@end\n")
	return b.String()
}

func (g *shapeGen) template(sfx string) string {
	var b strings.Builder
	b.WriteString("-- name: Q :many\nSELECT ")
	grouped := g.pick(3) == 1
	if g.pick(4) == 3 {
		b.WriteString("DISTINCT ")
	}
	texts := func(int) string { return g.one("u.name", "u.status", "'k'::text", "max(u.name)") }
	if !grouped {
		texts = func(int) string { return g.one("u.name", "u.status", "'k'::text") }
	}
	switch g.pick(4) {
	case 1:
		b.WriteString("\n" + g.choose("proj", texts) + " AS v")
	case 2:
		b.WriteString(g.param() + " AS v")
	default:
		b.WriteString(texts(0) + " AS v")
	}
	if grouped {
		b.WriteString(", count(*) AS n")
	}
	fmt.Fprintf(&b, "\nFROM su%s AS u\n", sfx)
	for range g.pick(3) {
		b.WriteString(g.guarded(func(bind string) string {
			alias := fmt.Sprintf("m%d", g.i)
			return fmt.Sprintf("JOIN sm%s AS %s ON %s.uid = u.id AND %s AND %s", sfx, alias, alias, bind, g.predicate(alias))
		}))
	}
	b.WriteString("WHERE TRUE\n")
	for range g.pick(4) {
		if g.pick(2) == 1 {
			b.WriteString("  AND " + g.predicate("u") + "\n")
			continue
		}
		b.WriteString(g.guarded(func(bind string) string {
			return "  AND (" + bind + " OR " + g.predicate("u") + ")"
		}))
	}
	if grouped {
		groups := func(int) string {
			return "GROUP BY " + g.one("u.name, u.status", "u.name", "u.status", "u.status, u.name, u.id")
		}
		if g.pick(3) > 0 {
			b.WriteString(g.choose("grp", groups))
		} else {
			b.WriteString(groups(0) + "\n")
		}
	}
	keys := func(int) string {
		return g.one("u.name", "u.status", "v", "u.id", "count(*)", g.param()+"::text")
	}
	if !grouped {
		keys = func(int) string { return g.one("u.name", "u.status", "v", "u.id", g.param()+"::text") }
	}
	switch g.pick(4) {
	case 1:
		b.WriteString(g.choose("sort", func(i int) string { return "ORDER BY " + keys(i) }))
	case 2:
		fmt.Fprintf(&b, "@order-by(sort)\n@key(a)\n%s\n@key(b)\n%s\n", keys(0), keys(0))
		if g.pick(2) == 1 {
			b.WriteString("@default\nORDER BY " + keys(0) + "\n")
		}
		b.WriteString("@end\n")
	}
	if g.pick(3) == 2 {
		b.WriteString("LIMIT " + g.param() + "\n")
	}
	return b.String() + ";\n"
}

// accepted runs the template through check. keep selects the renderings
// that take part, so that a test can leave some out.
func (e *shapeEngine) accepted(src string, keep func(ast.Rendering) bool) (*template.QueryTemplate, []ast.Rendering, bool) {
	file, diags := template.NewScanner(e.drv.profile).ScanFile("q.sql", []byte(src))
	if diagnostics.HasErrors(diags) || len(file.Queries) != 1 {
		return nil, nil, false
	}
	wres, rs, diags, err := scanChecks(e.drv, nil, file.Queries[0], 4096, false)
	if err != nil || diagnostics.HasErrors(diags) {
		return nil, nil, false
	}
	rs = slices.DeleteFunc(rs, func(r ast.Rendering) bool { return !keep(r) })
	descs := make([]dialect.Desc, len(rs))
	for i, r := range rs {
		if descs[i], err = e.oracle.Describe(e.ctx, r.SQL); err != nil {
			return nil, nil, false
		}
	}
	_, diags, err = resolvedChecks(e.drv, "postgres", nil, wres.Query, rs, descs, policy.NewCatalogRelations(e.drv.profile, e.cat), nil, false)
	return wres.Query, rs, err == nil && !diagnostics.HasErrors(diags)
}

const shapeFuzzMaxShapes = 1024

// unsound returns what check missed in an accepted template.
func (e *shapeEngine) unsound(tb testing.TB, q *template.QueryTemplate, rs []ast.Rendering) []diagnostics.Diagnostic {
	tb.Helper()
	keys, _ := shape.Enumerate(q, shapeFuzzMaxShapes)
	_, diags, err := verifyShapes(e.ctx, e.drv, e.oracle, q, rs, keys)
	if err != nil {
		tb.Fatal(err)
	}
	return diags
}

func everyRendering(ast.Rendering) bool { return true }

func (e *shapeEngine) check(t *testing.T, raw []byte) (src string, ok bool) {
	src = (&shapeGen{b: raw}).template(e.sfx)
	q, rs, ok := e.accepted(src, everyRendering)
	if !ok {
		// Every refusal looks alike, including a lost connection.
		if err := e.alive(); err != nil {
			t.Fatalf("the engine is gone, so nothing is being checked: %v", err)
		}
		e.justified(t, src)
		return src, false
	}
	if diags := e.unsound(t, q, rs); len(diags) != 0 {
		t.Errorf("check accepts a template with a broken shape:\n%s\n%+v", src, diags)
	}
	return src, true
}

// justified is the converse of the claim: a template that check rejects
// only because of its interaction renderings must have a broken shape
// that a call can reach.
func (e *shapeEngine) justified(t *testing.T, src string) {
	q, rs, ok := e.accepted(src, func(r ast.Rendering) bool { return r.Kind != ast.RenderInteraction })
	if !ok || shape.Count(q).Cmp(big.NewInt(shapeFuzzMaxShapes)) > 0 {
		return
	}
	if len(e.unsound(t, q, rs)) == 0 {
		t.Errorf("check rejects a template although every shape works:\n%s", src)
	}
}

func shapeInput(i int) []byte {
	r := rand.New(rand.NewPCG(uint64(i), 11))
	raw := make([]byte, 96)
	for j := range raw {
		raw[j] = byte(r.UintN(256))
	}
	return raw
}

func FuzzShapesSound_Postgres(f *testing.F) {
	for i := range 64 {
		f.Add(shapeInput(i))
	}
	e := newShapeEngine(f)
	f.Fuzz(func(t *testing.T, raw []byte) { e.check(t, raw) })
}

const shapeFuzzRuns = 3000

// The same property over fixed inputs, plus the evidence that they reach
// it: accepted templates of every kind, and accepted templates that only
// the interaction renderings can judge.
func TestShapesSound_PostgresGenerated(t *testing.T) {
	e := newShapeEngine(t)
	acceptedN, interacting := 0, 0
	kinds := map[string]int{"@if-present": 0, "@when": 0, "JOIN": 0, "@choose(proj)": 0, "@choose(grp)": 0,
		"@choose(sort)": 0, "@order-by": 0, "@default": 0, "DISTINCT": 0, "LIMIT :": 0}
	for i := range shapeFuzzRuns {
		src, ok := e.check(t, shapeInput(i))
		if !ok {
			continue
		}
		acceptedN++
		for k := range kinds {
			if strings.Contains(src, k) {
				kinds[k]++
			}
		}
		if _, rs, _ := e.accepted(src, everyRendering); rs[len(rs)-1].Kind == ast.RenderInteraction {
			interacting++
		}
	}
	t.Logf("%d of %d templates accepted, %d with interactions; %v", acceptedN, shapeFuzzRuns, interacting, kinds)
	if acceptedN < shapeFuzzRuns/10 || interacting < 100 {
		t.Errorf("too few templates reach the property")
	}
	for k, n := range kinds {
		if n < 10 {
			t.Errorf("only %d accepted templates contain %s", n, k)
		}
	}
}

// Without the interaction renderings the harness must find broken
// shapes; otherwise its silence with them would mean nothing.
func TestShapesSound_PostgresFindsMissingInteractions(t *testing.T) {
	e := newShapeEngine(t)
	found := map[diagnostics.Code]int{}
	for i := range shapeFuzzRuns {
		src := (&shapeGen{b: shapeInput(i)}).template(e.sfx)
		q, rs, ok := e.accepted(src, func(r ast.Rendering) bool { return r.Kind != ast.RenderInteraction })
		if !ok {
			continue
		}
		for _, d := range e.unsound(t, q, rs) {
			found[d.Code]++
		}
	}
	t.Logf("found without interactions: %v", found)
	for _, code := range []diagnostics.Code{diagnostics.CodeIndeterminateParam, diagnostics.CodeOracleFailure,
		diagnostics.CodeColumnAgreement, diagnostics.CodeParamAgreement} {
		if found[code] == 0 {
			t.Errorf("no %s found", code)
		}
	}
}
