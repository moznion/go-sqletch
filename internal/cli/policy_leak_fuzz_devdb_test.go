//go:build devdb

package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	gomysqlclient "github.com/go-mysql-org/go-mysql/client"
	"github.com/jackc/pgx/v5"

	"github.com/moznion/go-sqletch/internal/ast"
	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/template"
)

// The server dialects of FuzzPolicyWeaveNoLeak_SQLite (see
// policy_leak_fuzz_test.go): the same generator and property, against a
// real PostgreSQL / MySQL. They exist because the server dialects reach
// what SQLite cannot — RIGHT/FULL joins (the D2a wrong-join class),
// MySQL multi-table UPDATE and its operand prefixes — and because each
// dialect's lexer profile drives the weaver's scanners differently.
//
// Fuzzing runs several worker processes, each executing this setup, so
// every process works in its own schema (PostgreSQL) / database (MySQL)
// on the shared server: concurrent workers never see — or lock — each
// other's rows. SQLETCH_TEST_DSN / SQLETCH_TEST_MYSQL_DSN select an
// existing server (as in the rest of the devdb suite); without one each
// process starts a container, so run locally with a small -parallel.

var postgresLeakDialect = leakDialect{
	name:        "postgres",
	paramType:   "bigint",
	opCols:      []string{"mod", "interval", "escape"},
	rightJoin:   true,
	fullJoin:    true,
	updateFrom:  true,
	deleteUsing: true,
	stackedOn:   true,
	rlsRole:     "leak_rls_" + leakRunID,
}

// leakRunID names what this process creates in the database. Roles are
// cluster-wide and two containers can share a process id, so the id
// carries random bytes: no run finds, or drops, another run's role.
var leakRunID = func() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return fmt.Sprintf("%d_%x", os.Getpid(), b)
}()

type pgLeakEngine struct {
	ctx  context.Context
	conn *pgx.Conn
}

func (e pgLeakEngine) query(sql string, args []any) ([]string, [][]string, error) {
	rows, err := e.conn.Query(e.ctx, sql, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var cols []string
	for _, fd := range rows.FieldDescriptions() {
		cols = append(cols, fd.Name)
	}
	var out [][]string
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, nil, err
		}
		row := make([]string, len(vals))
		for i, v := range vals {
			if v == nil {
				row[i] = nullCell
			} else {
				row[i] = fmt.Sprint(v)
			}
		}
		out = append(out, row)
	}
	return cols, out, rows.Err()
}

func (e pgLeakEngine) exec(sql string, args []any) error {
	_, err := e.conn.Exec(e.ctx, sql, args...)
	return err
}

func newPostgresLeakEngine(tb testing.TB) leakEngine {
	tb.Helper()
	return newPostgresLeakEngineAt(tb, os.Getenv("SQLETCH_TEST_DSN"))
}

// newPostgresLeakEngineAt connects to dsn (empty: a container, as its
// superuser) and builds the fixture there.
func newPostgresLeakEngineAt(tb testing.TB, dsn string) leakEngine {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	tb.Cleanup(cancel)
	// No SchemaSQL: nothing is reset; this process confines itself to
	// its own schema below.
	conn, cleanup, err := devdb.Acquire(ctx, devdb.Config{DSN: dsn, AllowDestructive: true})
	if err != nil {
		tb.Fatalf("acquire PostgreSQL: %v", err)
	}
	tb.Cleanup(cleanup)
	return newPostgresLeakEngineOn(tb, ctx, conn)
}

// newPostgresLeakEngineOn builds the fixture as the user of conn. That
// user needs CREATE on the database and, for the row-level-security
// oracle, CREATEROLE.
func newPostgresLeakEngineOn(tb testing.TB, ctx context.Context, conn *pgx.Conn) leakEngine {
	tb.Helper()
	schema := "leak_" + leakRunID
	eng := pgLeakEngine{ctx: ctx, conn: conn}
	q := func(s string) string { return `"` + s + `"` }
	run := func(stmts ...string) {
		tb.Helper()
		for _, s := range stmts {
			if err := eng.exec(s, nil); err != nil {
				tb.Fatalf("%s: %v", s, err)
			}
		}
	}
	// Each cleanup is registered as soon as its resource exists, so a
	// later statement that fails leaves nothing behind.
	run("CREATE SCHEMA " + schema)
	tb.Cleanup(func() { _ = eng.exec("DROP SCHEMA IF EXISTS "+schema+" CASCADE", nil) })
	run("SET search_path TO " + schema)
	run(leakSchema(postgresLeakDialect, q)...)
	run(leakData(postgresLeakDialect, q)...)
	// The independent oracle (rlsDiff): a role without BYPASSRLS, for
	// which PostgreSQL itself scopes orders to tenant 1. The session
	// user owns the tables (or is a superuser), so row-level security
	// does not apply to it and every other check sees all rows. Tables
	// created later in this schema (nums) are readable through the
	// default privileges.
	role := postgresLeakDialect.rlsRole
	run("CREATE ROLE " + role + " NOLOGIN NOSUPERUSER NOBYPASSRLS")
	// Registered after the schema's cleanup, so it runs first: the
	// role's privileges go, then the role, then the schema.
	// Roles are cluster-wide: one left behind must be visible, so a
	// failed cleanup fails the test.
	tb.Cleanup(func() {
		for _, stmt := range []string{"DROP OWNED BY " + role, "DROP ROLE " + role} {
			if err := eng.exec(stmt, nil); err != nil {
				tb.Errorf("cleanup of the row-level-security role: %s: %v", stmt, err)
			}
		}
	})
	run(
		// PostgreSQL 16 makes the creator a member WITH SET FALSE, so a
		// user that is not a superuser could not SET ROLE to its own
		// role (observeRLS) without this grant.
		"GRANT "+role+" TO CURRENT_USER WITH SET TRUE",
		"GRANT USAGE ON SCHEMA "+schema+" TO "+role,
		"GRANT ALL ON ALL TABLES IN SCHEMA "+schema+" TO "+role,
		"ALTER DEFAULT PRIVILEGES IN SCHEMA "+schema+" GRANT ALL ON TABLES TO "+role,
		"ALTER TABLE orders ENABLE ROW LEVEL SECURITY",
		"CREATE POLICY tenant ON orders USING (tenant_id = 1)",
	)
	return eng
}

type mysqlLeakEngine struct{ conn *gomysqlclient.Conn }

func (e mysqlLeakEngine) query(sql string, args []any) ([]string, [][]string, error) {
	res, err := e.conn.Execute(sql, args...)
	if err != nil {
		return nil, nil, err
	}
	defer res.Close()
	if res.Resultset == nil {
		return nil, nil, nil
	}
	var cols []string
	for _, f := range res.Fields {
		// go-mysql result bytes alias pooled buffers: clone anything
		// kept past res.Close().
		cols = append(cols, strings.Clone(string(f.Name)))
	}
	var out [][]string
	for r := range res.RowNumber() {
		row := make([]string, len(cols))
		for c := range cols {
			if null, _ := res.IsNull(r, c); null {
				row[c] = nullCell
				continue
			}
			s, err := res.GetString(r, c)
			if err != nil {
				return nil, nil, err
			}
			row[c] = strings.Clone(s)
		}
		out = append(out, row)
	}
	return cols, out, nil
}

func (e mysqlLeakEngine) exec(sql string, args []any) error {
	res, err := e.conn.Execute(sql, args...)
	if err == nil {
		res.Close()
	}
	return err
}

// mysqlLeakDialectFor is mysqlLeakDialect confined to this process's
// tables (the test user cannot create a database per worker).
func mysqlLeakDialectFor() leakDialect {
	d := mysqlLeakDialect
	d.tableSuffix = fmt.Sprintf("p%d", os.Getpid())
	return d
}

func newMySQLLeakEngine(tb testing.TB) leakEngine {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	tb.Cleanup(cancel)
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{
		DSN:              os.Getenv("SQLETCH_TEST_MYSQL_DSN"),
		AllowDestructive: true,
		ServerVersion:    "8.4",
	})
	if err != nil {
		tb.Fatalf("acquire MySQL: %v", err)
	}
	tb.Cleanup(cleanup)
	eng := mysqlLeakEngine{conn: conn}
	d := mysqlLeakDialectFor()
	q := func(s string) string { return "`" + s + "`" }
	drop := d.rename("DROP TABLE IF EXISTS orders, acc")
	for _, s := range append(append([]string{drop}, leakSchema(d, q)...), leakData(d, q)...) {
		if err := eng.exec(s, nil); err != nil {
			tb.Fatalf("%s: %v", s, err)
		}
	}
	tb.Cleanup(func() { _ = eng.exec(drop, nil) })
	return eng
}

func FuzzPolicyWeaveNoLeak_Postgres(f *testing.F) {
	for _, s := range slices.Concat(leakSeeds(), nestedLeakSeeds(), sublinkLeakSeeds(), joinTreeRaw()) {
		f.Add(s)
	}
	for _, s := range columnListSeeds() {
		f.Add(s)
	}
	eng := newPostgresLeakEngine(f)
	f.Fuzz(func(t *testing.T, raw []byte) {
		checkNoLeak(t, postgresLeakDialect, eng, raw)
	})
}

func FuzzPolicyWeaveNoLeak_MySQL(f *testing.F) {
	for _, s := range slices.Concat(leakSeeds(), mysqlLeakSeeds(), joinTreeRaw()) {
		f.Add(s)
	}
	eng := newMySQLLeakEngine(f)
	f.Fuzz(func(t *testing.T, raw []byte) {
		checkNoLeak(t, mysqlLeakDialectFor(), eng, raw)
	})
}

// The nested seeds must stay usable on PostgreSQL (woven, not refused)
// and their unwoven queries must read tenant 2 — otherwise the
// nested-core property (design 14 §14) is checked vacuously.
func TestPolicyWeaveNoLeak_NestedSeedsAreLive(t *testing.T) {
	eng := newPostgresLeakEngine(t)
	d := postgresLeakDialect
	for i, raw := range nestedLeakSeeds() {
		lc := newLeakGen(raw, d).generate()
		if !checkNoLeak(t, d, eng, raw) {
			t.Errorf("nested seed %d is not usable (refused or unrunnable):\n%s", i, lc.src)
			continue
		}
		drv := driverFor(config.Config{Dialect: d.name})
		fl, _ := template.NewScanner(drv.profile).ScanFile("q.sql", []byte(lc.src))
		r, err := ast.Render(drv.profile, fl.Queries[0], nil)
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		cols, rows, err := eng.query(r.SQL, leakArgs(r.ParamsSeq))
		if err != nil {
			t.Fatalf("unwoven query fails: %v\n%s", err, r.SQL)
		}
		readsT2 := false
		for _, row := range rows {
			for j, c := range cols {
				if strings.HasPrefix(c, "s") && row[j] == "T2" {
					readsT2 = true
				}
			}
		}
		if !readsT2 {
			t.Errorf("nested seed %d never reads tenant 2 unwoven; its leak check is vacuous:\n%s", i, lc.src)
		}
	}
}

// The sublink seeds must stay usable on PostgreSQL (woven, not refused)
// and their unwoven queries must be influenced by tenant 2's rows —
// otherwise the influence oracle (design 14 §15.7) judges them
// vacuously.
func TestPolicyWeaveNoLeak_SublinkSeedsAreLive(t *testing.T) {
	eng := newPostgresLeakEngine(t)
	d := postgresLeakDialect
	for i, raw := range sublinkLeakSeeds() {
		lc := newLeakGen(raw, d).generate()
		if !lc.influence {
			t.Fatalf("sublink seed %d is not judged by the influence oracle:\n%s", i, lc.src)
		}
		if !checkNoLeak(t, d, eng, raw) {
			t.Errorf("sublink seed %d is not usable (refused or unrunnable):\n%s", i, lc.src)
			continue
		}
		drv := driverFor(config.Config{Dialect: d.name})
		fl, _ := template.NewScanner(drv.profile).ScanFile("q.sql", []byte(lc.src))
		r, err := ast.Render(drv.profile, fl.Queries[0], nil)
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		pert, err := tenant2Influence(t, d, eng, r.SQL, leakArgs(r.ParamsSeq))
		if err != nil {
			t.Fatalf("unwoven query fails: %v\n%s", err, r.SQL)
		}
		if pert == "" {
			t.Errorf("sublink seed %d is never influenced by tenant 2 unwoven; its leak check is vacuous:\n%s", i, lc.src)
		}
	}
}

// The liveness guard per server dialect: the generator must stay inside
// what each pipeline accepts and each engine reads, or the fuzz target
// passes vacuously.
func TestPolicyWeaveNoLeak_ServerGeneratorsAreLive(t *testing.T) {
	for _, tc := range []struct {
		d   leakDialect
		eng func(testing.TB) leakEngine
	}{
		{postgresLeakDialect, newPostgresLeakEngine},
		{mysqlLeakDialectFor(), newMySQLLeakEngine},
	} {
		t.Run(tc.d.name, func(t *testing.T) {
			eng := tc.eng(t)
			usable := 0
			const n = 300
			for i := range n {
				raw := []byte{byte(i), byte(i * 7), byte(i * 13), byte(i * 31), byte(i * 61), byte(i * 3), byte(i * 11), byte(i * 17)}
				if checkNoLeak(t, tc.d, eng, raw) {
					usable++
				}
			}
			if usable < n/3 {
				t.Errorf("only %d/%d generated cases were usable on %s", usable, n, tc.d.name)
			}
			t.Logf("%s: usable %d/%d", tc.d.name, usable, n)
			checkJoinTreeSeeds(t, tc.d, eng)
			checkOnEndCases(t, tc.d, eng)
			checkReservedClauseWords(t, tc.d, eng)
			forms := []string{"NATURAL", "USING", "CROSS JOIN", "stacked ON", "parentheses",
				"operator-like column", "guarded join"}
			if len(tc.d.onless) > 0 {
				forms = append(forms, "no qualification")
			}
			checkJoinTreesLive(t, tc.d, eng, forms...)
		})
	}
}

// Counterexample for design 14 §11.11 (aliased join groups). The
// alias of `(… JOIN …) AS j` hides the member names, so the conjunct a
// pre-§11.11 weaver spliced — `o.tenant_id = $1`, exactly the spelling
// below — resolved to the OUTER `o` in a LATERAL subquery or a
// correlated sublink (§15), and the inner orders stayed unscoped: tenant
// 2's rows (the only ones with secret 'T2') decide the tenant-1 answer. Each shape must now be refused (SQLETCH125), never
// woven.
func TestPolicyWeave_JoinAliasHidden_Counterexample(t *testing.T) {
	eng := newPostgresLeakEngine(t)
	d := postgresLeakDialect
	drv := driverFor(config.Config{Dialect: d.name})
	for _, tc := range []struct{ name, template, preFixWoven string }{
		{
			name:        "correlated sublink",
			template:    "SELECT o.id AS r FROM orders AS o WHERE EXISTS (SELECT 1 FROM (orders AS o JOIN acc AS a ON a.id = o.acc_id) AS j WHERE j.secret = 'T2')",
			preFixWoven: "SELECT o.id AS r FROM orders AS o WHERE (o.tenant_id = $1) AND EXISTS (SELECT 1 FROM (orders AS o JOIN acc AS a ON a.id = o.acc_id) AS j WHERE (o.tenant_id = $1) AND j.secret = 'T2')",
		},
		{
			name:        "LATERAL subquery",
			template:    "SELECT o.id AS r, l.c AS c FROM orders AS o, LATERAL (SELECT count(*) AS c FROM (orders AS o JOIN acc AS a ON a.id = o.acc_id) AS j) AS l",
			preFixWoven: "SELECT o.id AS r, l.c AS c FROM orders AS o, LATERAL (SELECT count(*) AS c FROM (orders AS o JOIN acc AS a ON a.id = o.acc_id) AS j WHERE (o.tenant_id = $1)) AS l WHERE (o.tenant_id = $1)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The pre-fix weave's tenant-1 answer changes when tenant 2's
			// rows are deleted (in a rolled-back transaction).
			args := []any{int64(1)}
			_, base, err := eng.query(tc.preFixWoven, args)
			if err != nil {
				t.Fatalf("pre-fix woven query fails: %v", err)
			}
			if err := eng.exec("BEGIN", nil); err != nil {
				t.Fatal(err)
			}
			if err := eng.exec("DELETE FROM orders WHERE tenant_id = 2", nil); err != nil {
				t.Fatal(err)
			}
			_, after, qerr := eng.query(tc.preFixWoven, args)
			if err := eng.exec("ROLLBACK", nil); err != nil {
				t.Fatal(err)
			}
			if qerr != nil {
				t.Fatal(qerr)
			}
			if fmt.Sprint(base) == fmt.Sprint(after) {
				t.Fatalf("counterexample is dead: tenant 2 no longer influences the pre-fix weave\n%s", tc.preFixWoven)
			}
			fl, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte("-- name: Q :many\n"+tc.template+"\n"))
			if diagnostics.HasErrors(diags) || len(fl.Queries) != 1 {
				t.Fatalf("scan: %+v", diags)
			}
			_, _, diags, err = scanChecks(drv, leakPolicies(d, 0), fl.Queries[0], 0, false)
			if err != nil {
				t.Fatal(err)
			}
			refused := false
			for _, dg := range diags {
				refused = refused || dg.Code == diagnostics.CodePolicyUnweavable
			}
			if !refused {
				t.Fatalf("want SQLETCH125, got %+v", diags)
			}
		})
	}
}

// Counterexamples for the ON placement of design 14 §D2. preFixWoven is
// the query with the conjunct in the ON a scan that ignores CROSS JOIN,
// stacked ONs and NATURAL joins would pick: it either reads tenant 2's
// rows, or loses tenant 1's own rows although no other tenant exists.
// The weaver must refuse the shape, or weave it so that neither happens.
func TestPolicyWeave_OnPlacement_Counterexample(t *testing.T) {
	const c = " AND (o.tenant_id = 1)"
	cases := []struct {
		name string
		from string // <W> marks the wrong place
		// mysql: the shape exists on MySQL too.
		mysql   bool
		leaks   bool // false: loses own rows
		refused bool
	}{
		{
			name:  "CROSS JOIN nested under a FULL JOIN",
			from:  "acc AS a FULL JOIN orders AS o CROSS JOIN acc AS p ON a.id = o.acc_id<W>",
			leaks: true, refused: true,
		},
		{
			name:  "NATURAL LEFT OUTER JOIN under a FULL JOIN",
			from:  "acc AS p FULL JOIN acc AS a (aid, k, g) NATURAL LEFT OUTER JOIN orders AS o ON p.id = a.aid<W>",
			leaks: true, refused: true,
		},
		{
			name:  "NATURAL JOIN ONLY under a FULL JOIN",
			from:  "acc AS p FULL JOIN acc AS a (aid, k, g) NATURAL JOIN ONLY orders AS o ON p.id = a.aid<W>",
			leaks: true, refused: true,
		},
		{
			name:  "self-join under a parenthesized RIGHT JOIN",
			from:  "acc AS x CROSS JOIN (orders AS q RIGHT JOIN orders AS o ON q.acc_id = o.acc_id<W>) RIGHT JOIN acc AS a ON o.acc_id = a.id",
			mysql: true, leaks: true, refused: true,
		},
		{
			name:  "stacked ON under a RIGHT JOIN",
			from:  "acc AS a RIGHT JOIN acc AS p LEFT JOIN orders AS o ON o.acc_id = p.id ON a.id = p.k<W>",
			mysql: true, leaks: true,
		},
		{
			name:  "stacked ON under an INNER JOIN",
			from:  "acc AS a JOIN acc AS p LEFT JOIN orders AS o ON o.acc_id = p.id ON a.id = p.id<W>",
			mysql: true,
		},
		{
			name:  "NATURAL LEFT JOIN followed by JOIN",
			from:  "acc AS a NATURAL LEFT JOIN orders AS o JOIN acc AS p ON p.id = a.id<W>",
			mysql: true, refused: true,
		},
	}
	for _, dl := range []struct {
		d   leakDialect
		eng func(testing.TB) leakEngine
	}{
		{postgresLeakDialect, newPostgresLeakEngine},
		{mysqlLeakDialectFor(), newMySQLLeakEngine},
	} {
		t.Run(dl.d.name, func(t *testing.T) {
			eng, d := dl.eng(t), dl.d
			drv := driverFor(config.Config{Dialect: d.name})
			// answers returns the query's rows with both tenants present
			// and with tenant 1 alone.
			answers := func(t *testing.T, sql string, args []any) (both, own string) {
				t.Helper()
				_, rows, err := eng.query(sql, args)
				if err != nil {
					t.Fatalf("%v\n%s", err, sql)
				}
				both = canonRows(rows)
				perturbed(t, eng, d.rename(tenant2Perturbations[0]), func() { _, rows, err = eng.query(sql, args) })
				if err != nil {
					t.Fatalf("%v\n%s", err, sql)
				}
				return both, canonRows(rows)
			}
			for _, tc := range cases {
				if d.name == "mysql" && !tc.mysql {
					continue
				}
				t.Run(tc.name, func(t *testing.T) {
					sql := d.rename("SELECT o.secret AS s0 FROM " + strings.ReplaceAll(tc.from, "<W>", ""))
					_, want := answers(t, sql, nil)
					both, own := answers(t, d.rename("SELECT o.secret AS s0 FROM "+strings.ReplaceAll(tc.from, "<W>", c)), nil)
					if tc.leaks && both == own {
						t.Fatal("counterexample is dead: tenant 2 does not influence the wrong placement")
					}
					if !tc.leaks && own == want {
						t.Fatal("counterexample is dead: the wrong placement keeps every own row")
					}

					fl, diags := template.NewScanner(drv.profile).ScanFile("q.sql", []byte("-- name: Q :many\n"+sql+"\n"))
					if diagnostics.HasErrors(diags) || len(fl.Queries) != 1 {
						t.Fatalf("scan: %+v", diags)
					}
					_, rs, diags, err := scanChecks(drv, leakPolicies(d, 0), fl.Queries[0], 0, false)
					if err != nil {
						t.Fatal(err)
					}
					if tc.refused {
						if len(diags) != 1 || diags[0].Code != diagnostics.CodePolicyUnweavable {
							t.Fatalf("want exactly one SQLETCH125, got %+v", diags)
						}
						return
					}
					if diagnostics.HasErrors(diags) || len(rs) == 0 {
						t.Fatalf("want a woven query, got %+v", diags)
					}
					both, own = answers(t, rs[0].SQL, leakArgs(rs[0].ParamsSeq))
					if both != own {
						t.Errorf("LEAK: tenant 2's rows influence\n%s", rs[0].SQL)
					}
					if own != want {
						t.Errorf("own rows lost by\n%s", rs[0].SQL)
					}
				})
			}
		})
	}
}

// TestPolicyWeaveNoLeak_RLSOracleIsLive pins rlsDiff on hand-written
// "woven" statements: the engine's row filter really applies under the
// role, a correctly scoped statement agrees with it, and a missing
// conjunct, one in WHERE where the join's ON was needed, and an unscoped
// write are each reported.
func TestPolicyWeaveNoLeak_RLSOracleIsLive(t *testing.T) {
	checkRLSOracleLive(t, newPostgresLeakEngine(t))
}

// The oracle must also work for a database user that is not a
// superuser (a SQLETCH_TEST_DSN account with CREATEROLE): such a user
// creates the role but is not allowed to SET ROLE to it by default.
// The test makes one, builds the fixture as that user and runs the
// same checks.
//
// It always runs in its own disposable container, whatever
// SQLETCH_TEST_DSN says: it creates a LOGIN account, which does not
// belong on a shared cluster, and it needs an administrator that is
// known to be allowed to create that account and to grant it CREATE on
// the database.
func TestPolicyWeaveNoLeak_RLSOracleIsLive_NonSuperuser(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	admin, cleanup, err := devdb.Acquire(ctx, devdb.Config{})
	if err != nil {
		t.Fatalf("start a PostgreSQL container: %v", err)
	}
	t.Cleanup(cleanup)
	var super bool
	if err := admin.QueryRow(ctx, "SELECT rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&super); err != nil || !super {
		t.Fatalf("the container's user must be a superuser (rolsuper=%v): %v", super, err)
	}
	// The password is independent of the account's name: role names are
	// readable by every user of a cluster (pg_roles).
	var secret [24]byte
	if _, err := rand.Read(secret[:]); err != nil {
		t.Fatal(err)
	}
	owner, password := "leak_owner_"+leakRunID, hex.EncodeToString(secret[:])
	if _, err := admin.Exec(ctx, "CREATE ROLE "+owner+" LOGIN CREATEROLE NOSUPERUSER NOBYPASSRLS PASSWORD '"+password+"'"); err != nil {
		t.Fatal(err)
	}
	// A login account left behind must be visible, so a failed cleanup
	// fails the test.
	t.Cleanup(func() {
		for _, stmt := range []string{"DROP OWNED BY " + owner, "DROP ROLE " + owner} {
			if _, err := admin.Exec(ctx, stmt); err != nil {
				t.Errorf("cleanup of the temporary login account: %s: %v", stmt, err)
			}
		}
	})
	if _, err := admin.Exec(ctx, `GRANT CREATE ON DATABASE "`+admin.Config().Database+`" TO `+owner); err != nil {
		t.Fatal(err)
	}
	// The administrator's own connection settings (host, port, TLS,
	// database), with only the credentials replaced.
	cfg := admin.Config().Copy()
	cfg.User, cfg.Password = owner, password
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect as the non-superuser: %v", err)
	}
	// Registered after the account's cleanup, so it runs before it: the
	// account cannot be dropped while its session is open.
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	eng := newPostgresLeakEngineOn(t, ctx, conn)
	if _, rows, err := eng.query("SELECT rolsuper::text FROM pg_roles WHERE rolname = current_user", nil); err != nil ||
		len(rows) != 1 || rows[0][0] != "false" {
		t.Fatalf("the fixture's user must not be a superuser: %v %v", rows, err)
	}
	checkRLSOracleLive(t, eng)
}

func checkRLSOracleLive(t *testing.T, eng leakEngine) {
	t.Helper()
	d := postgresLeakDialect
	r := func(sql string, params ...string) ast.Rendering { return ast.Rendering{SQL: sql, ParamsSeq: params} }

	all := r("SELECT o.secret AS s0 FROM orders AS o")
	o, err := observeRLS(t, d, eng, asIs, all, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(o.rows) != 18 || t2Marker(o) != "" {
		t.Fatalf("under the role orders has %d rows (marker %q), want tenant 1's 18", len(o.rows), t2Marker(o))
	}
	if _, rows, err := eng.query(all.SQL, nil); err != nil || len(rows) != 36 {
		t.Fatalf("the session user sees %d rows (%v), want all 36", len(rows), err)
	}

	const join = "SELECT a.id AS n, o.id AS m FROM acc AS a LEFT JOIN orders AS o ON o.acc_id = a.id"
	for _, tc := range []struct {
		name         string
		rows         bool
		plain, woven ast.Rendering
		want         string // "" = agreement
	}{
		{"scoped read", true, all, r("SELECT o.secret AS s0 FROM orders AS o WHERE (o.tenant_id = $1)", "tid"), ""},
		{"unscoped read", true, all, all, "returns 36 rows"},
		{"conjunct in the join's ON", true, r(join), r(join+" AND (o.tenant_id = $1)", "tid"), ""},
		{"conjunct in WHERE loses the null-extended row", true, r(join), r(join+" WHERE (o.tenant_id = $1)", "tid"), "RLS MISMATCH: the woven statement returns"},
		{"scoped subquery", true,
			r("SELECT a.id AS n FROM acc AS a WHERE a.id IN (SELECT o.acc_id FROM orders AS o WHERE o.secret = 'T2')"),
			r("SELECT a.id AS n FROM acc AS a WHERE a.id IN (SELECT o.acc_id FROM orders AS o WHERE (o.tenant_id = $1) AND o.secret = 'T2')", "tid"), ""},
		{"unscoped subquery", true,
			r("SELECT a.id AS n FROM acc AS a WHERE a.id IN (SELECT o.acc_id FROM orders AS o WHERE o.secret = 'T2')"),
			r("SELECT a.id AS n FROM acc AS a WHERE a.id IN (SELECT o.acc_id FROM orders AS o WHERE o.secret = 'T2')"), "returns 2 rows"},
		{"scoped write", false, r("UPDATE orders SET v = 9"), r("UPDATE orders SET v = 9 WHERE (tenant_id = $1)", "tid"), ""},
		{"unscoped write", false, r("UPDATE orders SET v = 9"), r("UPDATE orders SET v = 9"), "leaves other data behind"},
		{"write decided by an unscoped read", false,
			r("UPDATE acc SET k = (SELECT count(*) FROM orders)"), r("UPDATE acc SET k = (SELECT count(*) FROM orders)"), "leaves other data behind"},
	} {
		f := rlsDiff(t, d, eng, tc.plain, tc.woven, tc.rows)
		if tc.want == "" && f != "" || tc.want != "" && !strings.Contains(f, tc.want) {
			t.Errorf("%s: %q, want one containing %q", tc.name, f, tc.want)
		}
		requireFixture(t, d, eng, tc.name)
	}
}
