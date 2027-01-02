package cli

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/cache"
	"github.com/moznion/go-sqletch/internal/codegen"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/policy"
	"github.com/moznion/go-sqletch/internal/shape"
	"github.com/moznion/go-sqletch/internal/template"
	"github.com/moznion/go-sqletch/runtime"
)

// Templates whose verification renderings all prepare while another
// shape that a call can reach fails, or means something else. `check`
// has to refuse each of them, and the engine shows why: the case is dead
// unless a shape breaks when it is run. The neighbouring forms that are
// sound in every shape stay accepted, and every shape of them prepares.
type shapeCase struct {
	name     string
	dialects []string
	src      string
	// code is the one diagnostic code of a refused template; empty for
	// an accepted one.
	code diagnostics.Code
	// means is what the shape without any optional part (and with the
	// @default of each @choose that has one) has to return,
	// for a refused template whose shapes all prepare: the case is dead
	// unless that shape returns other rows.
	means string
}

var shapeAll = []string{"postgres", "mysql", "sqlite"}

func shapeSchema(d string) []string {
	out := []string{
		"CREATE TABLE sh_docs (id INTEGER NOT NULL PRIMARY KEY, org_id INTEGER NOT NULL)",
		"CREATE TABLE sh_tags (id INTEGER NOT NULL PRIMARY KEY, doc_id INTEGER NOT NULL, label INTEGER NOT NULL)",
		"CREATE TABLE sh_members (org_id INTEGER NOT NULL, user_id INTEGER NOT NULL)",
		// tenant_id and zone are in these three tables only.
		"CREATE TABLE sh_orgs (oid INTEGER NOT NULL, tenant_id INTEGER NOT NULL)",
		"CREATE TABLE sh_files (fid INTEGER NOT NULL, tenant_id INTEGER NOT NULL)",
		"CREATE TABLE sh_zones (zid INTEGER NOT NULL, zone INTEGER NOT NULL)",
		"INSERT INTO sh_orgs (oid, tenant_id) VALUES (1, 1), (2, 2)",
		"INSERT INTO sh_files (fid, tenant_id) VALUES (10, 1), (20, 2)",
		"INSERT INTO sh_zones (zid, zone) VALUES (1, 1)",
		"INSERT INTO sh_docs (id, org_id) VALUES (1, 1), (2, 1), (3, 2)",
		"INSERT INTO sh_tags (id, doc_id, label) VALUES (1, 1, 1), (2, 3, 1)",
		"INSERT INTO sh_members (org_id, user_id) VALUES (1, 1), (2, 2)",
	}
	left := `"left"`
	if d == "mysql" {
		left = "`left`"
		out = append(out, "CREATE TABLE sh_notes (nid INTEGER NOT NULL, doc_id INTEGER NOT NULL, body VARCHAR(100), FULLTEXT (body))")
	}
	out = append(out, "CREATE TABLE sh_kw (id INTEGER NOT NULL PRIMARY KEY, "+left+" INTEGER NOT NULL)")
	if d == "sqlite" {
		out = append(out, `ALTER TABLE sh_kw ADD COLUMN "like" INTEGER`)
		out = append(out, "CREATE INDEX "+left+" ON sh_docs (org_id)")
		out = append(out, "CREATE TABLE sh_gen (gid INTEGER NOT NULL, zone INTEGER GENERATED ALWAYS AS (gid) VIRTUAL)",
			"CREATE VIEW sh_tag_view AS SELECT label FROM sh_tags")
	}
	if d == "postgres" {
		out = append(out,
			"DROP SCHEMA IF EXISTS sh_archive, sh_store CASCADE",
			"CREATE SCHEMA sh_archive",
			"CREATE SCHEMA sh_store",
			"CREATE TABLE sh_store.sh_plain (id INTEGER NOT NULL)",
			"CREATE TABLE sh_plain (id INTEGER NOT NULL)",
			"CREATE TABLE sh_archive.sh_plain (id INTEGER NOT NULL, tenant_id INTEGER NOT NULL)",
			"CREATE TABLE sh_notes (nid INTEGER NOT NULL, tenant_id INTEGER NOT NULL)",
			"CREATE TABLE sh_archive.sh_notes (nid INTEGER NOT NULL)",
			"CREATE TABLE sh_func (id INTEGER NOT NULL)",
			"INSERT INTO sh_func (id) VALUES (1), (2)",
			"CREATE FUNCTION sh_func(integer) RETURNS SETOF integer LANGUAGE sql AS 'SELECT 1'")
	}
	return out
}

type shapeLab struct {
	name   string
	drv    driver
	eng    leakEngine
	oracle dialect.Oracle
	cat    *cache.Catalog
	// rename gives the tables (PostgreSQL: the schemas that the templates
	// state) this process's names.
	rename func(string) string
}

var (
	shapeTableRe = regexp.MustCompile(`\bsh_[a-z]+`)
	// shapeSchemaRe matches the schemas of shapeSchema.
	shapeSchemaRe = regexp.MustCompile(`\bsh_(archive|store)\b`)
	shapeParamRe  = regexp.MustCompile(`:([a-z_]+)`)
)

// source adds the header and, where the protocol does not type
// parameters, an annotation for each.
func (l *shapeLab) source(body string) string {
	var b strings.Builder
	b.WriteString("-- name: Q :many\n")
	if l.drv.annotationsRequired {
		var seen []string
		for _, m := range shapeParamRe.FindAllStringSubmatch(body, -1) {
			if !slices.Contains(seen, m[1]) {
				seen = append(seen, m[1])
				fmt.Fprintf(&b, "-- @param %s: %s\n", m[1], map[string]string{"mysql": "int", "sqlite": "integer"}[l.name])
			}
		}
	}
	return l.rename(b.String() + body + "\n")
}

// check runs the template through what `check` does. Every verification
// rendering has to prepare: otherwise the engine refuses the template
// already, and the case says nothing about the rules.
func (l *shapeLab) check(t *testing.T, src string) (*template.QueryTemplate, []diagnostics.Diagnostic) {
	t.Helper()
	f, diags := template.NewScanner(l.drv.profile).ScanFile("q.sql", []byte(src))
	if len(f.Queries) != 1 {
		t.Fatalf("scan: %+v\n%s", diags, src)
	}
	wres, rs, d, err := scanChecks(l.drv, nil, f.Queries[0], 4096, false)
	if err != nil {
		t.Fatal(err)
	}
	if !diagnostics.HasErrors(diags) { // as in the pipeline
		diags = append(diags, d...)
	}
	descs := make([]dialect.Desc, len(rs))
	for i, r := range rs {
		if descs[i], err = l.oracle.Describe(context.Background(), r.SQL); err != nil {
			t.Fatalf("dead case: the verification rendering %s does not prepare: %v\n%s", r.Shape, err, r.SQL)
		}
	}
	if !diagnostics.HasErrors(diags) {
		if _, d, err = resolvedChecks(l.drv, l.name, nil, wres.Query, rs, descs, policy.NewCatalogRelations(l.drv.profile, l.cat), nil, false); err != nil {
			t.Fatal(err)
		}
		diags = append(diags, d...)
	}
	return f.Queries[0], diags
}

// brokenLeaf judges a call that passes one predicate of a @filter-tree
// alone, composed by the runtime: shape.Enumerate does not vary trees. It
// must prepare with the parameter types of the maximal rendering, which
// the constructors' argument types come from.
func (l *shapeLab) brokenLeaf(t *testing.T, q *template.QueryTemplate, tree *template.FilterTree) (string, error) {
	t.Helper()
	rs, err := ast.Renderings(l.drv.profile, q)
	if err != nil {
		t.Fatal(err)
	}
	desc, err := l.oracle.Describe(context.Background(), rs[0].SQL)
	if err != nil {
		return rs[0].SQL, err
	}
	verified := map[string]string{}
	for i, p := range desc.Params {
		if name := rs[0].ParamsSeq[i]; verified[name] == "" {
			verified[name] = p.Name
		}
	}
	for i, pr := range tree.Predicates {
		leaf := runtime.NewLeaf(int16(i), make([]any, len(pr.Params))...)
		sql, binds, err := runtime.ComposeTree(codegen.BuildFrags(l.drv.profile, q), runtime.ShapeKey{}, leaf, runtime.DefaultTreeCaps)
		if err != nil {
			t.Fatal(err)
		}
		if desc, err = l.oracle.Describe(context.Background(), sql); err != nil {
			return sql, err
		}
		for j, p := range desc.Params {
			if !binds[j].FromTree {
				continue
			}
			if name := pr.Params[binds[j].Idx]; verified[name] != p.Name {
				return sql, fmt.Errorf("the server types :%s as %s, the maximal rendering as %s", name, p.Name, verified[name])
			}
		}
	}
	return "", nil
}

// broken returns the first shape that does not prepare, with the
// engine's error, or that returns other result columns than the first
// one (rule R2).
func (l *shapeLab) broken(t *testing.T, q *template.QueryTemplate) (string, error) {
	t.Helper()
	for _, it := range q.Items {
		if tree, ok := it.(*template.FilterTree); ok && l.name == "postgres" {
			if sql, err := l.brokenLeaf(t, q, tree); err != nil {
				return sql, err
			}
		}
	}
	keys, truncated := shape.Enumerate(q, 4096)
	if truncated {
		t.Fatal("the case has too many shapes")
	}
	var first []string
	for i, k := range keys {
		r, err := ast.RenderShape(l.drv.profile, q, k.Guards, k.Selection(), k.OrderSelection(), k.InSelection())
		if err != nil {
			t.Fatal(err)
		}
		desc, err := l.oracle.Describe(context.Background(), r.SQL)
		if err != nil {
			return r.SQL, err
		}
		var cols []string
		for _, c := range desc.Columns {
			cols = append(cols, fmt.Sprintf("%s (type %d)", c.Name, c.Type.OID))
		}
		if i == 0 {
			first = cols
		} else if !slices.Equal(cols, first) {
			return r.SQL, fmt.Errorf("the shape returns columns %v, another one %v", cols, first)
		}
	}
	return "", nil
}

func (l *shapeLab) rows(t *testing.T, sql string, seq []string) [][]string {
	t.Helper()
	_, rows, err := l.eng.query(sql, leakArgs(seq))
	if err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
	return rows
}

func checkShapeCases(t *testing.T, l *shapeLab) {
	t.Helper()
	for _, tc := range shapeCases {
		if !slices.Contains(tc.dialects, l.name) {
			continue
		}
		t.Run(l.name+"/"+tc.name, func(t *testing.T) {
			src := l.source(tc.src)
			q, diags := l.check(t, src)
			sql, err := l.broken(t, q)
			if tc.code == "" {
				if len(diags) != 0 {
					t.Errorf("refused: %+v\n%s", diags, src)
				}
				if err != nil {
					t.Errorf("accepted, but a shape does not prepare: %v\n%s", err, sql)
				}
				return
			}
			switch {
			case tc.means == "" && err == nil:
				t.Errorf("dead case: every shape prepares\n%s", src)
			case tc.means != "" && err != nil:
				t.Errorf("a shape does not prepare, so the case needs no expected rows: %v\n%s", err, sql)
			case tc.means != "":
				sel, blocks := ast.CaseSelection{}, 0
				for _, it := range q.Items {
					if c, ok := it.(*template.Choose); ok {
						if c.Default != nil {
							sel[blocks] = len(c.Cases)
						}
						blocks++
					}
				}
				r, err := ast.RenderShape(l.drv.profile, q, 0, sel, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				got, want := l.rows(t, r.SQL, r.ParamsSeq), l.rows(t, l.rename(tc.means), nil)
				if slices.EqualFunc(got, want, slices.Equal[[]string]) {
					t.Errorf("dead case: the guard-off shape returns the intended rows %v\n%s", got, r.SQL)
				}
			}
			if len(diags) == 0 || slices.ContainsFunc(diags, func(d diagnostics.Diagnostic) bool { return d.Code != tc.code }) {
				t.Errorf("want only %s, got %+v\n%s", tc.code, diags, src)
			}
			for i, d := range diags {
				if slices.Contains(diags[:i], d) {
					t.Errorf("reported twice: %+v\n%s", d, src)
				}
			}
		})
	}
}

func TestReachableShapes_SQLite(t *testing.T) {
	conn, cleanup, err := devdb.AcquireSQLite(context.Background(), devdb.Config{
		SchemaSQL: []string{strings.Join(shapeSchema("sqlite"), ";\n") + ";"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	l := &shapeLab{name: "sqlite", drv: driverFor(config.Config{Dialect: "sqlite"}), eng: sqliteLeakEngine{conn},
		oracle: sqlite.NewOracle(conn), rename: func(s string) string { return s }}
	if l.cat, err = l.oracle.Snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	checkShapeCases(t, l)
}

var shapeCases = []shapeCase{
	{
		name: "an index named left behind an alias named only", dialects: []string{"sqlite"},
		src: "SELECT only.id FROM sh_docs AS only INDEXED BY left\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = only.id AND t.label = :tag\n@endif\nWHERE only.org_id = 1",
	},
	{
		name: "INDEXED BY behind an alias named only", dialects: []string{"sqlite"}, code: diagnostics.CodeConjunctNeedsAnd,
		src: "SELECT only.id FROM sh_docs AS only INDEXED BY\n@if-present(tag)\nLEFT JOIN sh_tags AS t ON t.doc_id = only.id AND t.label = :tag\n@endif",
	},
	// The text in front of a guarded join must end a FROM item: a join
	// keyword there binds to the next join when the guard is off.
	{
		name: "LEFT in front of the marker", dialects: shapeAll, code: diagnostics.CodeConjunctNeedsAnd,
		src: "SELECT d.id FROM sh_docs AS d LEFT\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\n" +
			"JOIN sh_members AS m ON m.org_id = d.org_id AND m.user_id = :uid\nORDER BY d.id",
		means: "SELECT d.id FROM sh_docs AS d JOIN sh_members AS m ON m.org_id = d.org_id AND m.user_id = 1 ORDER BY d.id",
	},
	{
		name: "LEFT OUTER in front of two guarded joins", dialects: shapeAll, code: diagnostics.CodeConjunctNeedsAnd,
		src: "SELECT d.id FROM sh_docs AS d LEFT OUTER\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\n" +
			"@if-present(tag_b)\nJOIN sh_tags AS t2 ON t2.doc_id = d.id AND t2.label = :tag_b\n@endif\n" +
			"JOIN sh_members AS m ON m.org_id = d.org_id AND m.user_id = :uid\nORDER BY d.id",
		means: "SELECT d.id FROM sh_docs AS d JOIN sh_members AS m ON m.org_id = d.org_id AND m.user_id = 1 ORDER BY d.id",
	},
	{
		name: "LEFT in front of the marker, no join behind", dialects: shapeAll, code: diagnostics.CodeConjunctNeedsAnd,
		src: "SELECT d.id FROM sh_docs AS d LEFT\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.id = :id",
	},
	// The guarded text must start the join: what stands in front of its
	// join keyword belongs to the relation before the marker.
	{
		name: "alias of the relation before the marker", dialects: shapeAll, code: diagnostics.CodeConjunctNeedsAnd,
		src: "SELECT d.id FROM sh_docs\n@if-present(tag)\nAS d JOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.id = :id",
	},
	{
		name: "bare alias of the relation before the marker", dialects: shapeAll, code: diagnostics.CodeConjunctNeedsAnd,
		src: "SELECT d.id FROM sh_docs\n@if-present(tag)\nd JOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.id = :id",
	},
	// A word that is a join keyword on another dialect.
	{
		name: "alias FULL", dialects: []string{"mysql"}, code: diagnostics.CodeNodeIncomplete,
		src: "SELECT full.id FROM sh_docs\n@if-present(tag)\nfull JOIN sh_tags AS t ON t.doc_id = full.id AND t.label = :tag\n@endif\nWHERE full.id = :id",
	},
	{
		name: "alias STRAIGHT_JOIN", dialects: []string{"postgres", "sqlite"}, code: diagnostics.CodeNodeIncomplete,
		src: "SELECT straight_join.id FROM sh_docs\n@if-present(tag)\nstraight_join JOIN sh_tags AS t ON t.doc_id = straight_join.id AND t.label = :tag\n@endif\nWHERE straight_join.id = :id",
	},
	{
		name: "function call arguments", dialects: []string{"postgres"}, code: diagnostics.CodeConjunctNeedsAnd,
		src: "SELECT count(*) AS n FROM sh_func\n@if-present(tag)\n(:tag) JOIN sh_tags AS t ON t.id = 1\n@endif\nWHERE TRUE",
		// A table and a function share the name: two rows, one row.
		means: "SELECT count(*) AS n FROM sh_func(1)",
	},
	{
		name: "two relations, one an XMLTABLE", dialects: []string{"postgres"}, code: diagnostics.CodeNodeIncomplete,
		src: "SELECT x.v FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag " +
			"CROSS JOIN XMLTABLE('/r' PASSING xml '<r>1</r>' COLUMNS v integer PATH '.') AS x\n@endif\nWHERE d.id = 1",
	},
	// MySQL takes a join without ON, and then a later ON for it: the two
	// ONs behind the block belong to both joins.
	{
		name: "the ON of the optional join behind the next join", dialects: []string{"mysql"}, code: diagnostics.CodeNodeIncomplete,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t\n@endif\nJOIN sh_members AS m ON m.user_id = 1 ON m.org_id = d.org_id\n" +
			"WHERE TRUE\n@if-present(tag)\nAND t.label = :tag\n@endif\nORDER BY d.id",
	},
	{
		name: "the ON of an optional CROSS JOIN behind the next join", dialects: []string{"mysql"}, code: diagnostics.CodeNodeIncomplete,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nCROSS JOIN sh_tags AS t\n@endif\nLEFT JOIN sh_members AS m ON m.user_id = 1 ON m.org_id = d.org_id\n" +
			"WHERE TRUE\n@if-present(tag)\nAND t.label = :tag\n@endif\nORDER BY d.id",
	},
	{
		name: "stacked ONs in front of the block", dialects: shapeAll[:2],
		src: "SELECT d.id FROM sh_docs AS d JOIN sh_docs AS e JOIN sh_members AS m ON m.org_id = e.org_id ON e.id = d.id\n@if-present(tag)\nJOIN sh_tags AS t ON t.label = :tag\n@endif\nORDER BY d.id",
	},
	{
		name: "USING inside the block", dialects: []string{"mysql", "sqlite"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nLEFT JOIN sh_tags AS t USING (id)\n@endif\nJOIN sh_members AS m ON m.org_id = d.org_id\n" +
			"WHERE TRUE\n@if-present(tag)\nAND t.label = :tag\n@endif\nORDER BY d.id",
	},
	{
		name: "USING and NATURAL inside the block", dialects: []string{"sqlite"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t USING (id)\n@endif\n@if-present(tag_b)\nNATURAL JOIN sh_docs AS d2\n@endif\n" +
			"WHERE TRUE\n@if-present(tag)\nAND t.label = :tag\n@endif\n@if-present(tag_b)\nAND d2.org_id = :tag_b\n@endif\nORDER BY d.id",
	},
	{
		name: "USING over a table name in two schemas", dialects: []string{"postgres"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT f.fid FROM sh_plain AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = :org\n@endif\nJOIN sh_files AS f USING (tenant_id)\nORDER BY f.fid",
	},
	{
		name: "USING over a table name in two schemas beside an optional table without the column", dialects: []string{"postgres"},
		src: "SELECT f.fid FROM sh_notes AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.label = :tag\n@endif\nJOIN sh_files AS f USING (tenant_id)\nORDER BY f.fid",
	},
	{
		name: "USING a generated column beside an optional CTE", dialects: []string{"sqlite"},
		src: "WITH c AS (SELECT oid FROM sh_orgs)\nSELECT z.zid FROM sh_gen AS g\n@if-present(org)\nJOIN c ON c.oid = :org\n@endif\nJOIN sh_zones AS z USING (zone)\nORDER BY z.zid",
	},
	{
		name: "USING a generated column beside an optional view", dialects: []string{"sqlite"},
		src: "SELECT z.zid FROM sh_gen AS g\n@if-present(tag)\nJOIN sh_tag_view AS t ON t.label = :tag\n@endif\nJOIN sh_zones AS z USING (zone)\nORDER BY z.zid",
	},
	{
		name: "a parenthesized star over a table name in two schemas", dialects: []string{"postgres"},
		src: "SELECT (sh_archive.sh_plain.*) FROM sh_archive.sh_plain\n@if-present(id)\nJOIN sh_store.sh_plain ON sh_archive.sh_plain.id = :id\n@endif\nORDER BY sh_archive.sh_plain.id",
	},
	// Names spelled like a join keyword, and every form of a guarded join.
	{
		name: "a name spelled LEFT ends the ON in front", dialects: shapeAll,
		src: "SELECT k.id FROM sh_docs AS d JOIN sh_kw AS k ON k.id = d.id AND d.id = k.left\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.id = :id",
	},
	{
		name: "an index spelled LEFT", dialects: []string{"sqlite"},
		src: "SELECT d.id FROM sh_docs AS d INDEXED BY left\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.org_id = :id",
	},
	{
		name: "a bare column spelled LEFT", dialects: []string{"sqlite"},
		src: "SELECT d.id FROM sh_docs AS d JOIN sh_kw AS k ON k.id = left\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.org_id = :id",
	},
	{
		name: "LIKE in front of the optional join", dialects: []string{"sqlite"}, code: diagnostics.CodeConjunctNeedsAnd,
		src: "SELECT k.id FROM sh_docs AS d JOIN sh_kw AS k ON k.id LIKE\n@if-present(tag)\nLEFT JOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.id = :id",
	},
	{
		name: "NOT GLOB in front of the optional join", dialects: []string{"sqlite"}, code: diagnostics.CodeConjunctNeedsAnd,
		src: "SELECT k.id FROM sh_docs AS d JOIN sh_kw AS k ON k.id NOT GLOB\n@if-present(tag)\nLEFT JOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.id = :id",
	},
	{
		name: "ESCAPE in front of the optional join", dialects: []string{"sqlite"}, code: diagnostics.CodeConjunctNeedsAnd,
		src: "SELECT k.id FROM sh_docs AS d JOIN sh_kw AS k ON k.id LIKE 'a' ESCAPE\n@if-present(tag)\nLEFT JOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.id = :id",
	},
	{
		name: "a column named like and LEFT in front", dialects: []string{"sqlite"}, code: diagnostics.CodeConjunctNeedsAnd,
		src: "SELECT k.id FROM sh_docs AS d JOIN sh_kw AS k ON k.id = like LEFT\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.id = :id",
	},
	{
		name: "LIKE a column spelled LEFT", dialects: []string{"sqlite"},
		src: "SELECT k.id FROM sh_docs AS d JOIN sh_kw AS k ON k.id LIKE left\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.id = :id",
	},
	{
		name: "NOT GLOB a column spelled LEFT", dialects: []string{"sqlite"},
		src: "SELECT k.id FROM sh_docs AS d JOIN sh_kw AS k ON k.id NOT GLOB left\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.id = :id",
	},
	{
		name: "MATCH a column spelled LEFT", dialects: []string{"sqlite"},
		src: "SELECT k.id FROM sh_docs AS d JOIN sh_kw AS k ON k.id MATCH left\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.id = :id",
	},
	{
		name: "REGEXP a column spelled LEFT", dialects: []string{"sqlite"},
		src: "SELECT k.id FROM sh_docs AS d JOIN sh_kw AS k ON k.id REGEXP left\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.id = :id",
	},
	{
		name: "a column named like", dialects: []string{"sqlite"},
		src: "SELECT k.id FROM sh_docs AS d JOIN sh_kw AS k ON k.id = like\n@if-present(tag)\nLEFT JOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.id = :id",
	},
	{
		name: "an alias named match", dialects: []string{"postgres"},
		src: "SELECT match.id FROM sh_docs match\n@if-present(tag)\nLEFT JOIN sh_tags AS t ON t.doc_id = match.id AND t.label = :tag\n@endif\nORDER BY match.id",
	},
	{
		name: "LEFT JOIN inside the block", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nLEFT OUTER JOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\n" +
			"JOIN sh_members AS m ON m.org_id = d.org_id AND m.user_id = :uid\nORDER BY d.id",
	},
	{
		name: "INNER JOIN after a comment and another block", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs d -- left\n@if-present(tag)\n/* x */ INNER JOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\n" +
			"@if-present(tag_b)\njoin sh_tags AS t2 ON t2.doc_id = d.id AND t2.label = :tag_b\n@endif\nORDER BY d.id",
	},
	{
		name: "an index hint in front of the optional join", dialects: []string{"mysql"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nFORCE INDEX (PRIMARY) JOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nORDER BY d.id",
	},
	{
		name: "NOT INDEXED in front of the optional join", dialects: []string{"sqlite"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nNOT INDEXED JOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nORDER BY d.id",
	},
	{
		name: "a hint word that is an alias", dialects: []string{"postgres", "sqlite"}, code: diagnostics.CodeNodeIncomplete,
		src: "SELECT count(*) AS n FROM sh_docs\n@if-present(tag)\nforce JOIN sh_tags AS t ON t.doc_id = force.id AND t.label = :tag\n@endif\nWHERE force.id > 0",
	},
	// USING and NATURAL take their left column from whatever relation has
	// it: with the optional one gone, the condition is another one.
	{
		name: "NATURAL JOIN over a column of the optional relation", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "SELECT f.fid FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\n" +
			"NATURAL JOIN sh_files AS f\nWHERE d.id = :id\nORDER BY f.fid",
		means: "SELECT fid FROM sh_files WHERE tenant_id = 1 ORDER BY fid",
	},
	{
		name: "USING a column of the optional relation", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "SELECT f.fid FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\n" +
			"JOIN sh_files AS f USING (tenant_id)\nWHERE d.id = :id\nORDER BY f.fid",
	},
	{
		// SQLite takes the first relation that has the column, without an
		// ambiguity error.
		name: "USING a column of the optional relation and a later one", dialects: []string{"sqlite"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT f.fid FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\n" +
			"JOIN sh_files AS e ON e.fid = 20\nJOIN sh_files AS f USING (tenant_id)\nWHERE d.id = :id\nORDER BY f.fid",
		means: "SELECT fid FROM sh_files WHERE tenant_id = 1 ORDER BY fid",
	},
	{
		name: "USING under another guard", dialects: []string{"mysql", "sqlite"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\n" +
			"@if-present(fid)\nJOIN sh_files AS f USING (tenant_id)\n@endif\nWHERE TRUE\n@if-present(fid)\nAND f.fid = :fid\n@endif\nORDER BY d.id",
	},
	{
		name: "USING under the same guard", dialects: []string{"mysql", "sqlite"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\n" +
			"@if-present(org)\nJOIN sh_files AS f USING (tenant_id)\n@endif\nORDER BY d.id",
	},
	{
		name: "USING and NATURAL over columns of the skeleton", dialects: shapeAll,
		src: "SELECT f.fid FROM sh_orgs AS o JOIN sh_files AS f USING (tenant_id)\n@if-present(tag)\nJOIN sh_tags AS t ON t.label = :tag\n@endif\n" +
			"NATURAL JOIN sh_files AS f2\nJOIN sh_orgs AS o2 USING (tenant_id)\nORDER BY f.fid",
	},
	{
		name: "NATURAL JOIN that shares no column with the optional join", dialects: shapeAll,
		src: "SELECT f.fid FROM sh_orgs AS o\n@if-present(tag)\nJOIN sh_tags AS t ON t.label = :tag\n@endif\nNATURAL JOIN sh_files AS f\nORDER BY f.fid",
	},
	{
		// table_info, the source of the catalog, leaves the column out.
		name: "USING a generated column of the optional relation", dialects: []string{"sqlite"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT z.zid FROM sh_docs AS d\n@if-present(org)\nJOIN sh_gen AS g ON g.gid = d.id AND g.gid = :org\n@endif\n" +
			"JOIN sh_zones AS z USING (zone)\nORDER BY z.zid",
	},
	{
		// The engine takes the first relation that has the column.
		name: "USING a generated column of the optional relation before a later table's", dialects: []string{"sqlite"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nLEFT JOIN sh_gen AS g ON g.gid = d.id AND g.gid > :org\n@endif\n" +
			"JOIN sh_zones AS e ON e.zid = 1\nJOIN sh_zones AS z USING (zone)\nORDER BY d.id",
		// The optional join that matches nothing.
		means: "SELECT d.id FROM sh_docs AS d LEFT JOIN sh_gen AS g ON FALSE JOIN sh_zones AS e ON e.zid = 1 JOIN sh_zones AS z USING (zone) ORDER BY d.id",
	},
	{
		name: "NATURAL JOIN over a generated column of the optional relation", dialects: []string{"sqlite"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nLEFT JOIN sh_gen AS g ON g.gid = d.id AND g.gid > :org\n@endif\n" +
			"JOIN (SELECT zone FROM sh_zones) AS e\nNATURAL JOIN sh_zones AS z\nORDER BY d.id",
		means: "SELECT d.id FROM sh_docs AS d LEFT JOIN sh_gen AS g ON FALSE JOIN (SELECT zone FROM sh_zones) AS e NATURAL JOIN sh_zones AS z ORDER BY d.id",
	},
	{
		name: "USING a generated column of the optional relation before unknown columns", dialects: []string{"sqlite"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nLEFT JOIN sh_gen AS g ON g.gid = d.id AND g.gid > :org\n@endif\n" +
			"JOIN (SELECT * FROM sh_zones) AS e\nJOIN sh_zones AS z USING (zone)\nORDER BY d.id",
		means: "SELECT d.id FROM sh_docs AS d LEFT JOIN sh_gen AS g ON FALSE JOIN (SELECT * FROM sh_zones) AS e JOIN sh_zones AS z USING (zone) ORDER BY d.id",
	},
	{
		// The second k is the column "k:1".
		name: "NATURAL JOIN over a repeated name of an optional CTE", dialects: []string{"sqlite"}, code: diagnostics.CodeScopeViolation,
		src: "WITH c AS (SELECT 1 AS k, 2 AS k)\nSELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN c ON c.k = :org\n@endif\n" +
			"NATURAL JOIN (SELECT 3 AS \"k:1\") AS f\nORDER BY d.id",
		means: "SELECT id FROM sh_docs WHERE id = 0",
	},
	{
		name: "a USING column of an optional CTE behind its column list", dialects: []string{"postgres"}, code: diagnostics.CodeScopeViolation,
		src: "WITH c (k) AS (SELECT oid, tenant_id FROM sh_orgs)\nSELECT f.fid FROM sh_docs AS d\n@if-present(org)\nJOIN c ON c.k = d.org_id AND c.k = :org\n@endif\n" +
			"NATURAL JOIN sh_files AS f\nWHERE d.id = :id\nORDER BY f.fid",
		means: "SELECT fid FROM sh_files WHERE tenant_id = 1 ORDER BY fid",
	},
	{
		name: "a USING column of the skeleton that the optional join merges too", dialects: []string{"mysql", "sqlite"},
		src: "SELECT f.fid FROM sh_files AS f\n@if-present(org)\nLEFT JOIN sh_orgs AS o USING (tenant_id)\n@endif\nJOIN sh_files AS f2 USING (tenant_id)\n" +
			"WHERE TRUE\n@if-present(org)\nAND o.oid = :org\n@endif\nORDER BY f.fid",
	},
	{
		name: "USING a column of a derived table in front", dialects: shapeAll,
		src: "SELECT f.fid FROM (SELECT tenant_id, oid FROM sh_orgs) AS o\n@if-present(tag)\nJOIN sh_tags AS t ON t.label = :tag\n@endif\n" +
			"JOIN sh_files AS f USING (tenant_id)\nORDER BY f.fid",
	},
	{
		name: "NATURAL JOIN of a CTE behind an optional join", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "WITH c AS (SELECT fid, tenant_id FROM sh_files)\nSELECT c.fid FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\n" +
			"NATURAL JOIN c\nWHERE d.id = :id\nORDER BY c.fid",
		means: "SELECT fid FROM sh_files WHERE tenant_id = 1 ORDER BY fid",
	},
	{
		name: "NATURAL JOIN behind an optional join of a CTE", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "WITH o AS (SELECT oid, tenant_id FROM sh_orgs)\nSELECT f.fid FROM sh_docs AS d\n@if-present(org)\nJOIN o ON o.oid = d.org_id AND o.oid = :org\n@endif\n" +
			"NATURAL JOIN sh_files AS f\nWHERE d.id = :id\nORDER BY f.fid",
		means: "SELECT fid FROM sh_files WHERE tenant_id = 1 ORDER BY fid",
	},
	{
		name: "USING behind an optional CTE without the column", dialects: shapeAll,
		src: "WITH c AS (SELECT oid FROM sh_orgs)\nSELECT f.fid FROM sh_docs AS d\n@if-present(org)\nJOIN c ON c.oid = d.org_id AND c.oid = :org\n@endif\nJOIN sh_orgs AS e ON e.oid = d.org_id\nJOIN sh_files AS f USING (tenant_id)\nORDER BY f.fid",
	},
	{
		name: "USING behind an optional star CTE, settled by a later table", dialects: []string{"postgres", "mysql"},
		src: "WITH c AS (SELECT * FROM sh_zones)\nSELECT f.fid FROM sh_docs AS d\n@if-present(org)\nJOIN c ON c.zid = d.org_id AND c.zid = :org\n@endif\nJOIN sh_orgs AS e ON e.oid = d.org_id\nJOIN sh_files AS f USING (tenant_id)\nORDER BY f.fid",
	},
	{
		name: "USING behind an optional CTE that has the column, on SQLite", dialects: []string{"sqlite"}, code: diagnostics.CodeScopeViolation,
		src:   "WITH c (oid, tenant_id) AS (SELECT zid, zone FROM sh_zones)\nSELECT f.fid FROM sh_docs AS d\n@if-present(org)\nJOIN c ON c.oid = d.org_id AND c.oid = :org\n@endif\nJOIN sh_files AS e ON e.fid = 20\nJOIN sh_files AS f USING (tenant_id)\nWHERE d.id = :id\nORDER BY f.fid",
		means: "SELECT fid FROM sh_files WHERE tenant_id = 1 ORDER BY fid",
	},
	{
		name: "USING a column of an optional CTE that hides a table", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "WITH sh_zones AS (SELECT oid, tenant_id FROM sh_orgs)\nSELECT f.fid FROM sh_docs AS d\n@if-present(org)\nJOIN sh_zones AS z ON z.oid = d.org_id AND z.oid = :org\n@endif\nJOIN sh_files AS f USING (tenant_id)\nORDER BY f.fid",
	},
	{
		name: "NATURAL JOIN of a derived table without common columns", dialects: shapeAll,
		src: "SELECT f.fid FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nNATURAL JOIN (SELECT fid FROM sh_files) AS f\nORDER BY f.fid",
	},
	{
		name: "NATURAL JOIN of a CTE without common columns", dialects: shapeAll,
		src: "WITH c AS (SELECT fid FROM sh_files)\nSELECT c.fid FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nNATURAL JOIN c\nORDER BY c.fid",
	},
	{
		name: "NATURAL JOIN of a star CTE", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src:   "WITH c AS (SELECT * FROM sh_files)\nSELECT c.fid FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nNATURAL JOIN c\nWHERE d.id = :id\nORDER BY c.fid",
		means: "SELECT fid FROM sh_files WHERE tenant_id = 1 ORDER BY fid",
	},
	{
		name: "USING behind an optional star CTE and a later table, on SQLite", dialects: []string{"sqlite"}, code: diagnostics.CodeScopeViolation,
		src:   "WITH c AS (SELECT * FROM sh_orgs)\nSELECT f.fid FROM sh_docs AS d\n@if-present(org)\nJOIN c ON c.oid = d.org_id AND c.oid = :org\n@endif\nJOIN sh_files AS e ON e.fid = 20\nJOIN sh_files AS f USING (tenant_id)\nWHERE d.id = :id\nORDER BY f.fid",
		means: "SELECT fid FROM sh_files WHERE tenant_id = 1 ORDER BY fid",
	},
	{
		name: "NATURAL JOIN behind an optional star CTE", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src:   "WITH c AS (SELECT * FROM sh_orgs)\nSELECT f.fid FROM sh_docs AS d\n@if-present(org)\nJOIN c ON c.oid = d.org_id AND c.oid = :org\n@endif\nNATURAL JOIN sh_files AS f\nWHERE d.id = :id\nORDER BY f.fid",
		means: "SELECT fid FROM sh_files WHERE tenant_id = 1 ORDER BY fid",
	},
	{
		name: "NATURAL JOIN of one of two derived tables without an alias", dialects: []string{"postgres", "sqlite"}, code: diagnostics.CodeScopeViolation,
		src:   "SELECT fid FROM (SELECT 1 AS one)\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = :org\n@endif\nNATURAL JOIN (SELECT fid, tenant_id FROM sh_files)\nORDER BY fid",
		means: "SELECT fid FROM sh_files WHERE tenant_id = 1 ORDER BY fid",
	},
	// Names that the MySQL parser keeps outside its column expressions.
	{
		name: "DELETE from the optional relation", dialects: []string{"mysql"}, code: diagnostics.CodeScopeViolation,
		src: "DELETE d, t FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.id = :id",
	},
	{
		name: "DELETE FROM the optional relation USING", dialects: []string{"mysql"}, code: diagnostics.CodeScopeViolation,
		src: "DELETE FROM d, t USING sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.id = :id",
	},
	{
		name: "DELETE FROM the other relation USING", dialects: []string{"mysql"},
		src: "DELETE FROM d USING sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.id = :id",
	},
	{
		name: "DELETE from the other relations", dialects: []string{"mysql"},
		src: "DELETE d, m.* FROM sh_docs AS d JOIN sh_members AS m ON m.org_id = d.org_id\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE d.id = :id",
	},
	{
		name: "MATCH over a column of the optional relation", dialects: []string{"mysql"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_notes AS n ON n.doc_id = d.id AND n.nid = :tag\n@endif\nWHERE MATCH(n.body) AGAINST ('x')",
	},
	{
		name: "MATCH over an unqualified column of the optional relation", dialects: []string{"mysql"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_notes AS n ON n.doc_id = d.id AND n.nid = :tag\n@endif\nWHERE MATCH(body) AGAINST ('x')",
	},
	{
		name: "MATCH under the same guard", dialects: []string{"mysql"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_notes AS n ON n.doc_id = d.id\n@endif\nWHERE TRUE\n@if-present(tag)\nAND MATCH(n.body) AGAINST (:tag)\n@endif\n",
	},
	{
		name: "DEFAULT of a column of the optional relation", dialects: []string{"mysql"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_notes AS n ON n.doc_id = d.id AND n.nid = :tag\n@endif\nWHERE DEFAULT(n.body) IS NULL",
	},
	{
		name: "DEFAULT under the same guard", dialects: []string{"mysql"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_notes AS n ON n.doc_id = d.id\n@endif\nWHERE TRUE\n@if-present(tag)\nAND COALESCE(DEFAULT(n.body), '') <> :tag\n@endif\n",
	},
	{
		name: "DEFAULT of a same-named relation inside a subquery", dialects: []string{"mysql"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_notes AS n ON n.doc_id = d.id AND n.nid = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_notes AS n WHERE DEFAULT(n.body) IS NULL AND n.doc_id = d.id)",
	},
	// A subquery's own relation t hides the optional join t only where its
	// FROM clause shows it. sh_members has no doc_id, so the engine proves
	// which one is read.
	{
		name: "subquery scope: a derived table beside the same name", dialects: []string{"postgres", "mysql"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_members AS t, (SELECT t.doc_id AS q) AS x WHERE x.q = d.id)",
	},
	{
		name: "subquery scope: a derived table joined to the same name", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_members AS t JOIN (SELECT t.doc_id AS q) AS x ON x.q = d.id)",
	},
	{
		name: "subquery scope: an ON beside the same name", dialects: []string{"postgres", "mysql"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_members AS t, sh_docs AS x JOIN sh_docs AS y ON y.id = t.doc_id)",
	},
	{
		name: "subquery scope: an ON before the same name", dialects: []string{"postgres", "mysql"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_docs AS x JOIN sh_docs AS y ON y.id = t.doc_id JOIN sh_members AS t ON TRUE)",
	},
	{
		name: "subquery scope: a subquery in an ON beside the same name", dialects: []string{"postgres", "mysql"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_members AS t, sh_docs AS x JOIN sh_docs AS y ON EXISTS (SELECT 1 WHERE y.id = t.doc_id))",
	},
	{
		name: "subquery scope: LATERAL before the same name", dialects: []string{"postgres", "mysql"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM LATERAL (SELECT t.doc_id AS q) AS x, sh_members AS t WHERE x.q = d.id)",
	},
	{
		name: "subquery scope: a function call before the same name", dialects: []string{"postgres"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM generate_series(1, t.doc_id) AS g, sh_members AS t)",
	},
	{
		name: "subquery scope: TABLESAMPLE beside the same name", dialects: []string{"postgres"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_members AS t, sh_docs AS y TABLESAMPLE SYSTEM (t.doc_id))",
	},
	{
		name: "subquery scope: LATERAL behind the same name", dialects: []string{"postgres", "mysql"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_members AS t, LATERAL (SELECT t.org_id AS q) AS x WHERE x.q = d.org_id)",
	},
	{
		name: "subquery scope: LATERAL in a join behind the same name", dialects: []string{"postgres", "mysql"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_members AS t JOIN sh_docs AS y ON y.org_id = t.org_id JOIN LATERAL (SELECT t.org_id AS q) AS x ON x.q = d.org_id)",
	},
	{
		name: "subquery scope: LATERAL in a parenthesized join behind the same name", dialects: []string{"postgres", "mysql"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_members AS t, (sh_docs AS y JOIN LATERAL (SELECT t.org_id AS q) AS x ON x.q = y.org_id))",
	},
	{
		name: "subquery scope: an ON over the same name", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_docs AS x JOIN sh_members AS t ON t.org_id = x.org_id JOIN sh_docs AS y ON y.org_id = t.org_id)",
	},
	{
		name: "subquery scope: WHERE behind a derived table", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_members AS t, (SELECT org_id FROM sh_docs) AS x WHERE x.org_id = t.org_id)",
	},
	{
		name: "subquery scope: the same name inside the derived table", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_docs AS y, (SELECT t.org_id FROM sh_members AS t) AS x WHERE x.org_id = y.org_id)",
	},
	{
		name: "subquery scope: a function call behind the same name", dialects: []string{"postgres"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_members AS t, generate_series(1, t.org_id) AS g)",
	},
	{
		name: "subquery scope: a table function of the same name", dialects: []string{"postgres"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM XMLTABLE('/r' PASSING xml '<r>1</r>' COLUMNS v integer PATH '.') AS t WHERE t.v = d.id)",
	},
	{
		name: "subquery scope: the same name in both operands of a set operation", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\n" +
			"WHERE d.id IN (SELECT t.id FROM sh_tags AS t UNION SELECT t.doc_id FROM sh_tags AS t)",
	},
	// RETURNING * is every relation of the statement on PostgreSQL, and the
	// written table alone on SQLite.
	{
		name: "UPDATE FROM the optional relation, RETURNING *", dialects: []string{"postgres"}, code: diagnostics.CodeStarExpansion,
		src: "UPDATE sh_docs AS d SET org_id = 1 FROM sh_members AS m\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = m.user_id AND t.label = :tag\n@endif\nWHERE d.id = :id RETURNING *",
	},
	{
		name: "DELETE USING the optional relation, RETURNING *", dialects: []string{"postgres"}, code: diagnostics.CodeStarExpansion,
		src: "DELETE FROM sh_docs AS d USING sh_members AS m\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = m.user_id AND t.label = :tag\n@endif\nWHERE d.id = :id RETURNING d.id AS gone, *",
	},
	{
		name: "UPDATE FROM the optional relation, RETURNING * of the written table", dialects: []string{"sqlite"},
		src: "UPDATE sh_docs AS d SET org_id = 1 FROM sh_members AS m\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = m.user_id AND t.label = :tag\n@endif\nWHERE d.id = :id RETURNING *",
	},
	{
		name: "UPDATE FROM the optional relation, RETURNING a qualified star", dialects: []string{"postgres"},
		src: "UPDATE sh_docs AS d SET org_id = 1 FROM sh_members AS m\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = m.user_id AND t.label = :tag\n@endif\nWHERE d.id = :id RETURNING d.*, m.*",
	},
	{
		name: "UPDATE without an optional relation, RETURNING *", dialects: []string{"postgres", "sqlite"},
		src: "UPDATE sh_docs AS d SET org_id = 1 FROM sh_members AS m WHERE d.id = :id RETURNING *",
	},
	// Bodies that only another rendering than the maximal one has.
	{
		name: "a later @choose case reads the optional relation", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\n@choose(sort)\n@case(id)\nORDER BY d.id\n@case(tag)\nORDER BY t.label\n@end",
	},
	{
		name: "the @default of a @choose reads the optional relation", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\n@choose(sort)\n@case(id)\nORDER BY d.id\n@default\nORDER BY t.label\n@end",
	},
	{
		name: "the @default of an @order-by reads the optional relation", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\n@order-by(sort)\n@key(id) d.id\n@default ORDER BY t.label\n@end",
	},
	{
		name: "a later projection case reads the optional relation", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id,\n@choose(pick)\n@case(org)\nd.org_id\n@case(tag)\nt.label\n@end AS v\nFROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\nORDER BY d.id",
	},
	{
		name: "two cases and the @default read the optional relation", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\n@choose(sort)\n@case(a)\nORDER BY t.label\n@case(b)\nORDER BY t.label, d.id\n@default\nORDER BY t.id\n@end",
	},
	{
		name: "every case reads the skeleton", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\n@choose(sort)\n@case(id)\nORDER BY d.id\n@case(org)\nORDER BY d.org_id\n@default\nORDER BY org_id, d.id\n@end",
	},
	{
		name: "a later case orders by a merged column", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nLEFT JOIN sh_members AS m USING (org_id)\n@endif\nWHERE TRUE\n@if-present(tag)\nAND m.user_id = :tag\n@endif\n@choose(sort)\n@case(id)\nORDER BY d.id\n@case(org)\nORDER BY org_id\n@end",
	},
	{
		name: "a reference beside the cases is reported once", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(tag)\nJOIN sh_tags AS t ON t.doc_id = d.id AND t.label = :tag\n@endif\n" +
			"WHERE t.id > 0\n@choose(sort)\n@case(id)\nORDER BY d.id\n@case(org)\nORDER BY d.org_id\n@end",
	},
	// Text behind a construct that can emit nothing: it belongs to the last
	// sort key, or to the clause in front.
	{
		name: "OR behind an @order-by", dialects: shapeAll, code: diagnostics.CodeConjunctNeedsAnd,
		src: "SELECT d.id FROM sh_docs AS d WHERE d.id = :id\n@order-by(sort)\n@key(org) d.org_id = 1\n@end OR TRUE",
	},
	{
		name: "a direction behind an @order-by", dialects: shapeAll, code: diagnostics.CodeConjunctNeedsAnd,
		src: "SELECT d.id FROM sh_docs AS d WHERE d.id = :id\n@order-by(sort)\n@key(org) d.org_id = 1\n@end ASC",
	},
	{
		name: "a direction behind an @order-by with a @default", dialects: shapeAll, code: diagnostics.CodeConjunctNeedsAnd,
		src: "SELECT d.id FROM sh_docs AS d WHERE d.id = :id\n@order-by(sort)\n@key(org) d.org_id\n@default ORDER BY d.id\n@end ASC",
	},
	{
		name: "OR behind a @choose with an empty @default", dialects: shapeAll, code: diagnostics.CodeConjunctNeedsAnd,
		src:   "SELECT d.id FROM sh_docs AS d WHERE d.id = :id\n@choose(sort)\n@case(org)\nORDER BY d.org_id = 1\n@default\n@end OR TRUE",
		means: "SELECT id FROM sh_docs WHERE id = 1",
	},
	{
		name: "OR behind a GROUP BY @choose with an empty @default", dialects: shapeAll, code: diagnostics.CodeConjunctNeedsAnd,
		src:   "SELECT d.id FROM sh_docs AS d WHERE d.id = :id\n@choose(grp)\n@case(org)\nGROUP BY d.id, d.org_id = 1\n@default\n@end OR TRUE",
		means: "SELECT id FROM sh_docs WHERE id = 1",
	},
	{
		name: "a clause behind constructs that can be empty", dialects: []string{"postgres", "mysql"},
		src: "SELECT count(*) AS n FROM sh_docs AS d WHERE d.id = :id\n@choose(grp)\n@case(org)\nGROUP BY d.org_id\n@default\n@end\n" +
			"HAVING count(*) > 0\n@order-by(sort)\n@key(n) count(*)\n@end\nLIMIT 1 OFFSET 0",
	},
	{
		name: "LIMIT behind an @order-by", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d WHERE d.id = :id\n@order-by(sort)\n@key(org) d.org_id = 1\n@end LIMIT 1",
	},
	{
		name: "LIMIT behind an ORDER BY @choose", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d WHERE d.id = :id\n@choose(sort)\n@case(org)\nORDER BY d.org_id = 1\n@default\n@end -- note\nLIMIT 1",
	},
	{
		name: "FOR UPDATE behind an @order-by", dialects: []string{"postgres", "mysql"},
		src: "SELECT d.id FROM sh_docs AS d WHERE d.id = :id\n@order-by(sort)\n@key(org) d.org_id = 1\n@end\nFOR UPDATE",
	},
	{
		name: "LOCK IN SHARE MODE behind an @order-by", dialects: []string{"mysql"},
		src: "SELECT d.id FROM sh_docs AS d WHERE d.id = :id\n@order-by(sort)\n@key(org) d.org_id = 1\n@end\nLOCK IN SHARE MODE",
	},
	{
		name: "FETCH FIRST behind an @order-by", dialects: []string{"postgres"},
		src: "SELECT d.id FROM sh_docs AS d WHERE d.id = :id\n@order-by(sort)\n@key(org) d.org_id = 1\n@end\nFETCH FIRST 1 ROW ONLY",
	},
	{
		name: "a direction behind a @choose whose cases all sort", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d WHERE d.id = :id\n@choose(sort)\n@case(org)\nORDER BY d.org_id\n@default\nORDER BY d.id\n@end DESC",
	},
	{
		name: "an INSERT … SELECT with an @order-by", dialects: []string{"mysql"},
		src: "INSERT INTO sh_members (org_id, user_id) SELECT d.id, d.org_id FROM sh_docs AS d WHERE d.id = :id\n@order-by(sort)\n@key(org) d.org_id = 1\n@end\nON DUPLICATE KEY UPDATE user_id = 1",
	},
	// Each predicate of a tree is a call of its own, with its own arguments.
	{
		name: "two predicates give a shared parameter two types", dialects: []string{"postgres"}, code: diagnostics.CodeParamAgreement,
		src: "SELECT d.id FROM sh_docs AS d WHERE d.id > 0\nAND @filter-tree(c)\n@predicate(p0)\nd.id = :v\n@predicate(p1)\nd.id::bigint = :v\n@end",
	},
	{
		name: "two predicates share a parameter of one type", dialects: []string{"postgres"},
		src: "SELECT d.id FROM sh_docs AS d WHERE d.id > 0\nAND @filter-tree(c)\n@predicate(p0)\nd.id = :v\n@predicate(p1)\nd.org_id = :v OR d.id + :v > 3\n@end",
	},
	// A name that nothing but the optional relation can have, in a subquery
	// or in no relation of the catalog.
	{
		name: "unqualified name in a subquery", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT 1 FROM sh_tags AS t WHERE t.label = tenant_id)\nORDER BY d.id",
	},
	{
		name: "unqualified name in a subquery without FROM", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND (SELECT tenant_id) = 1\nORDER BY d.id",
	},
	{
		name: "unqualified name two subqueries down", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT 1 FROM sh_tags AS t WHERE EXISTS (SELECT 1 FROM sh_zones AS z WHERE z.zone = tenant_id))\nORDER BY d.id",
	},
	{
		name: "unqualified name in a derived table of a subquery", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT 1 FROM (SELECT z.zid FROM sh_zones AS z WHERE z.zone = tenant_id) AS q)\nORDER BY d.id",
	},
	{
		name: "unqualified name in the ON of a subquery", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT 1 FROM sh_tags AS t JOIN sh_zones AS z ON z.zone = tenant_id)\nORDER BY d.id",
	},
	{
		name: "unqualified name in a UNION operand of a subquery", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND d.id IN (SELECT t.id FROM sh_tags AS t UNION SELECT z.zid FROM sh_zones AS z WHERE z.zone = tenant_id)\nORDER BY d.id",
	},
	{
		name: "WHERE of a subquery that has an alias of the name", dialects: shapeAll[:2], code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT t.id AS tenant_id FROM sh_tags AS t WHERE t.label = tenant_id)\nORDER BY d.id",
	},
	{
		name: "select list of a subquery that has an alias of the name", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT t.id AS tenant_id, tenant_id + 1 AS n FROM sh_tags AS t)\nORDER BY d.id",
	},
	{
		name: "ORDER BY expression of a subquery that has an alias of the name", dialects: []string{"postgres"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND d.id = (SELECT t.id AS tenant_id FROM sh_tags AS t ORDER BY tenant_id + 1 LIMIT 1)\nORDER BY d.id",
	},
	{
		name: "unqualified name in a LATERAL", dialects: []string{"postgres"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nCROSS JOIN LATERAL (SELECT tenant_id) AS q\nORDER BY d.id",
	},
	{
		name: "row of the optional relation in a subquery", dialects: []string{"postgres"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT 1 FROM sh_tags AS t WHERE t.label = (o).tenant_id)\nORDER BY d.id",
	},
	{
		name: "qualified name that the nearest relation does not have", dialects: shapeAll[1:], code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT 1 FROM sh_tags AS o WHERE o.tenant_id = 1)\nORDER BY d.id",
	},
	{
		name: "a name that an optional CTE states", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "WITH q AS (SELECT 1 AS score) SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN q ON d.id = :org\n@endif\nWHERE score = 1 ORDER BY d.id",
	},
	{
		name: "a name that an optional CTE states, in a subquery", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "WITH q AS (SELECT 1 AS score) SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN q ON d.id = :org\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_tags AS t WHERE t.label = score)",
	},
	{
		name: "a name of an optional CTE whose names are not stated", dialects: shapeAll[:2], code: diagnostics.CodeScopeViolation,
		src: "WITH q AS (SELECT * FROM sh_orgs) SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN q ON d.id = :org\n@endif\nWHERE tenant_id = 1",
	},
	{
		name: "alias of optional parentheses", dialects: []string{"sqlite"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN (sh_orgs) AS j ON d.id = :org\n@endif\nWHERE j.tenant_id = 1",
	},
	{
		name: "the table of the subquery has the name", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT 1 FROM sh_files AS f WHERE tenant_id = 1)\nORDER BY d.id",
	},
	{
		name: "a derived table of the subquery has the name", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT 1 FROM (SELECT * FROM sh_files) AS f WHERE tenant_id = 1)\nORDER BY d.id",
	},
	{
		name: "a CTE of the subquery's FROM has the name", dialects: shapeAll,
		src: "WITH c AS (SELECT * FROM sh_files) SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE EXISTS (SELECT 1 FROM c WHERE tenant_id = 1)",
	},
	{
		name: "a column alias list of the subquery has the name", dialects: []string{"postgres"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT 1 FROM sh_tags AS t (tenant_id) WHERE tenant_id = 1)\nORDER BY d.id",
	},
	{
		name: "a function of the subquery has the name", dialects: []string{"postgres"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT 1 FROM generate_series(1, 2) AS tenant_id WHERE tenant_id = 1)\nORDER BY d.id",
	},
	{
		name: "ORDER BY an alias of the subquery", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND d.id = (SELECT t.id AS tenant_id FROM sh_tags AS t ORDER BY tenant_id LIMIT 1)\nORDER BY d.id",
	},
	{
		name: "GROUP BY an alias of the subquery", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND d.id = (SELECT max(t.id) FROM sh_tags AS t WHERE t.id IN (SELECT t2.label AS tenant_id FROM sh_tags AS t2 GROUP BY tenant_id))\nORDER BY d.id",
	},
	{
		name: "GROUPING SETS over an alias of the subquery", dialects: []string{"postgres"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT t.label AS tenant_id FROM sh_tags AS t GROUP BY ROLLUP (tenant_id))\nORDER BY d.id",
	},
	{
		name: "HAVING an alias of the subquery", dialects: shapeAll[1:],
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT max(t.id) AS tenant_id FROM sh_tags AS t GROUP BY t.label HAVING tenant_id > 1)\nORDER BY d.id",
	},
	{
		name: "WHERE an alias of the subquery", dialects: []string{"sqlite"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT t.id AS tenant_id FROM sh_tags AS t WHERE tenant_id > 1)\nORDER BY d.id",
	},
	{
		name: "ON an alias of the subquery", dialects: []string{"sqlite"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT t.id AS tenant_id FROM sh_tags AS t JOIN sh_zones AS z ON z.zone = tenant_id)\nORDER BY d.id",
	},
	{
		name: "ORDER BY of a set operation in a subquery", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND d.id IN (SELECT f.tenant_id AS tenant_id FROM sh_files AS f UNION SELECT t.id FROM sh_tags AS t ORDER BY tenant_id)\nORDER BY d.id",
	},
	{
		name: "rowid of the subquery's table", dialects: []string{"sqlite"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT 1 FROM sh_tags AS t WHERE rowid = 1)\nORDER BY d.id",
	},
	{
		name: "qualified name that the nearest relation has", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT 1 FROM sh_tags AS o WHERE o.label = 1)\nORDER BY d.id",
	},
	{
		name: "generated column of a subquery's table with its own alias", dialects: []string{"sqlite"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT 1 FROM sh_gen AS i WHERE i.zone = 1)\nORDER BY d.id",
	},
	{
		name: "GROUP BY beside an unnamed output", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT 1 FROM sh_tags AS t GROUP BY t.id, tenant_id)\nORDER BY d.id",
	},
	{
		name: "expression in a grouping set of a subquery", dialects: []string{"postgres"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT t.label AS tenant_id FROM sh_tags AS t GROUP BY t.label, ROLLUP ((tenant_id + 1)))\nORDER BY d.id",
	},
	{
		name: "a CTE that hides a table with the name", dialects: shapeAll, code: diagnostics.CodeScopeViolation,
		src: "WITH sh_files AS (SELECT s.id, s.org_id FROM sh_docs AS s) SELECT d.id FROM sh_files AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_tags AS t WHERE t.label = tenant_id)",
	},
	{
		name: "GROUP BY a row with an alias of the subquery", dialects: []string{"postgres"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT t.label AS tenant_id, t.id FROM sh_tags AS t GROUP BY (tenant_id, t.id))\nORDER BY d.id",
	},
	{
		name: "ORDER BY the name of a cast in a subquery", dialects: []string{"postgres"},
		src: "WITH q AS (SELECT * FROM sh_orgs) SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN q ON d.id = :org\n@endif\nWHERE EXISTS (SELECT (t.id + 1)::text FROM sh_tags AS t ORDER BY text)",
	},
	{
		name: "DISTINCT ON an output alias", dialects: []string{"postgres"},
		src: "WITH q AS (SELECT * FROM sh_orgs) SELECT DISTINCT ON (n) d.id + 1 AS n FROM sh_docs AS d\n@if-present(org)\nJOIN q ON d.id = :org\n@endif\nORDER BY n",
	},
	{
		name: "ROLLUP over an output alias", dialects: []string{"postgres"},
		src: "WITH q AS (SELECT * FROM sh_orgs) SELECT d.id + 1 AS n FROM sh_docs AS d\n@if-present(org)\nJOIN q ON d.id = :org\n@endif\nGROUP BY ROLLUP (n)",
	},
	{
		name: "GROUP BY a row with an output alias", dialects: []string{"postgres"},
		src: "WITH q AS (SELECT * FROM sh_orgs) SELECT d.id + 1 AS n, d.org_id FROM sh_docs AS d\n@if-present(org)\nJOIN q ON d.id = :org\n@endif\nGROUP BY (n, d.org_id)",
	},
	{
		name: "ORDER BY the name of an aggregate", dialects: []string{"postgres"},
		src: "WITH q AS (SELECT * FROM sh_orgs) SELECT count(*) FROM sh_docs AS d\n@if-present(org)\nJOIN q ON d.id = :org\n@endif\nORDER BY count",
	},
	{
		name: "a qualified table of a subquery beside optional parentheses", dialects: []string{"sqlite"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN (sh_orgs) AS j ON d.id = :org\n@endif\nWHERE EXISTS (SELECT 1 FROM main.sh_tags WHERE main.sh_tags.label = 1)",
	},
	{
		name: "WHERE of a statement that has an alias of the name", dialects: shapeAll[:2], code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id AS tenant_id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE tenant_id = 1",
	},
	{
		name: "a subquery in WHERE of a statement that has an alias of the name", dialects: shapeAll[:2], code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id AS tenant_id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_tags AS t WHERE t.label = tenant_id)",
	},
	{
		name: "HAVING an alias beside an optional CTE of unknown columns", dialects: []string{"mysql"},
		src: "WITH q AS (SELECT * FROM sh_orgs) SELECT d.id AS n FROM sh_docs AS d\n@if-present(org)\nJOIN q ON d.id = :org\n@endif\nHAVING n = 1",
	},
	{
		name: "a LATERAL that returns the name it reads", dialects: shapeAll[:2], code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nCROSS JOIN LATERAL (SELECT tenant_id AS tenant_id) AS r\nORDER BY d.id",
	},
	{
		name: "a LATERAL before a derived table", dialects: shapeAll[:2], code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nCROSS JOIN LATERAL (SELECT tenant_id AS s) AS r JOIN (SELECT * FROM sh_tags) AS l ON TRUE\nORDER BY d.id",
	},
	{
		name: "a LATERAL behind a derived table that has the name", dialects: shapeAll[:2],
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON d.id = :org\n@endif\nJOIN (SELECT t.id AS score FROM sh_tags AS t) AS l ON TRUE CROSS JOIN LATERAL (SELECT score AS s) AS r\nORDER BY d.id",
	},
	{
		name: "an ON before a derived table", dialects: shapeAll[:2], code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nJOIN sh_tags AS t ON t.id = tenant_id JOIN (SELECT * FROM sh_tags) AS l ON TRUE\nORDER BY d.id",
	},
	{
		name: "DISTINCT ON an alias that the optional relation has", dialects: []string{"postgres"},
		src: "SELECT DISTINCT ON (tenant_id) d.id AS tenant_id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE",
	},
	{
		name: "DISTINCT ON an alias that an optional CTE states", dialects: []string{"postgres"},
		src: "WITH q AS (SELECT 1 AS n) SELECT DISTINCT ON (n) d.id + 1 AS n FROM sh_docs AS d\n@if-present(org)\nJOIN q ON d.id = :org\n@endif\nORDER BY n",
	},
	{
		name: "ORDER BY the name of an aggregate that an optional CTE states", dialects: []string{"postgres"},
		src: "WITH q AS (SELECT 1 AS count) SELECT count(*) FROM sh_docs AS d\n@if-present(org)\nJOIN q ON d.id = :org\n@endif\nORDER BY count",
	},
	{
		name: "aliases of two optional parentheses", dialects: []string{"sqlite"},
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN (sh_orgs) AS j ON j.oid = :org\n@endif\n@if-present(org)\nJOIN (sh_orgs) AS k ON k.oid = :org\n@endif\nORDER BY d.id",
	},
	{
		name: "alias of optional parentheses beside required ones", dialects: []string{"sqlite"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d JOIN (sh_tags) AS k ON k.id = d.id\n@if-present(org)\nJOIN (sh_orgs) AS j ON j.oid = :org\n@endif\nWHERE j.oid = 1",
	},
	{
		name: "a name in a subquery that one of two same-named tables has", dialects: []string{"postgres"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_plain AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = :org\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_tags AS t WHERE t.id = tenant_id)",
	},
	{
		name: "a name that an optional CTE states and one of two same-named tables has", dialects: []string{"postgres"}, code: diagnostics.CodeScopeViolation,
		src: "WITH q AS (SELECT 1 AS tenant_id) SELECT d.id FROM sh_plain AS d\n@if-present(org)\nJOIN q ON d.id = :org\n@endif\nWHERE tenant_id = 1",
	},
	{
		name: "an output alias in a named window", dialects: []string{"sqlite"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = :org\n@endif\nWHERE EXISTS (SELECT t.id AS tenant_id, row_number() OVER w FROM sh_tags AS t WINDOW w AS (ORDER BY tenant_id))",
	},
	{
		name: "a name behind parentheses with an alias", dialects: []string{"sqlite"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = :org\n@endif\nWHERE EXISTS (SELECT 1 FROM (sh_tags) AS t WHERE tenant_id = 1)",
	},
	{
		name: "parentheses with the alias of the optional join lack the column", dialects: []string{"sqlite"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = :org\n@endif\nWHERE EXISTS (SELECT 1 FROM (sh_tags) AS o WHERE o.tenant_id = 1)",
	},
	{
		name: "a generated column behind a same-named relation of a subquery", dialects: []string{"sqlite"}, code: diagnostics.CodeScopeViolation,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(id)\nJOIN sh_gen AS g ON g.gid = :id\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_tags AS g WHERE g.zone = 1)",
	},
	{
		name: "a written table with the name of a CTE", dialects: []string{"postgres"},
		src: "WITH sh_docs AS (SELECT 1 AS n), q AS (SELECT * FROM sh_orgs) UPDATE sh_docs AS d SET org_id = 1 FROM sh_tags AS t\n@if-present(id)\nJOIN q ON t.id = :id\n@endif\nWHERE org_id = 1",
	},
	{
		name: "a column named new outside RETURNING", dialects: []string{"postgres"}, code: diagnostics.CodeScopeViolation,
		src: "WITH q AS (SELECT * FROM (SELECT 1 AS new) AS i) SELECT d.id FROM sh_docs AS d\n@if-present(id)\nJOIN q ON d.id = :id\n@endif\nWHERE new = 1",
	},
	{
		name: "a name in a subquery beside an optional table without the column", dialects: []string{"postgres"},
		src: "SELECT d.nid FROM sh_notes AS d\n@if-present(tag)\nJOIN sh_tags AS g ON g.label = :tag\n@endif\nWHERE EXISTS (SELECT 1 FROM sh_docs AS t WHERE t.id = tenant_id)",
	},
	{
		name: "the subquery under the same guard", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE\n@if-present(org)\nAND EXISTS (SELECT 1 FROM sh_tags AS t WHERE t.label = tenant_id AND t.id = :org)\n@endif\nORDER BY d.id",
	},
	{
		name: "a name that only the required relation has", dialects: shapeAll,
		src: "SELECT d.id FROM sh_docs AS d\n@if-present(org)\nJOIN sh_orgs AS o ON o.oid = d.org_id AND o.oid = :org\n@endif\nWHERE TRUE AND EXISTS (SELECT 1 FROM sh_tags AS t WHERE t.doc_id = org_id)\nORDER BY d.id",
	},
}
