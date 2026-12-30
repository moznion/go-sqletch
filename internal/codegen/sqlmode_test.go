package codegen

import (
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/dialect/sqlite"
	"github.com/moznion/go-sqletch/internal/template"
	"github.com/moznion/go-sqletch/runtime"
)

// generateIds generates a one-query package for a dialect.
func generateIds(t *testing.T, name string, opts Options, tm dialect.TypeMap, profile dialect.LexerProfile) (map[string][]byte, []diagnostics.Diagnostic) {
	t.Helper()
	f, ds := template.NewScanner(profile).ScanFile("t.sql", []byte("-- name: "+name+" :many\nSELECT t.id FROM t;\n"))
	if len(ds) != 0 {
		t.Fatal(ds)
	}
	q := f.Queries[0]
	ref := dialect.TypeRef{OID: 20}
	if byName, ok := tm.(interface {
		TypeByName(string) (dialect.TypeRef, bool)
	}); ok && opts.Style == runtime.StyleQuestion {
		if r, ok := byName.TypeByName("bigint"); ok {
			ref = r
		} else {
			ref, _ = byName.TypeByName("integer")
		}
	}
	return Generate(opts, tm, []QueryInput{{
		Q: q, Frags: BuildFrags(profile, q),
		Columns:  []dialect.ColumnDesc{{Name: "id", Type: ref}},
		Nullable: []bool{false}, ParamTypes: map[string]dialect.TypeRef{},
	}})
}

// TestGenerate_CheckSQLMode: a MySQL package carries CheckSQLMode, which
// reads the session's sql_mode through the Queries' own DBTX and leaves
// the judgment to the runtime; it is not part of Querier, and the
// generated module compiles.
func TestGenerate_CheckSQLMode(t *testing.T) {
	files, diags := generateIds(t, "Ids", Options{Package: "gen", Style: runtime.StyleQuestion, Explain: runtime.ExplainMySQL}, mysql.TypeMap{}, mysql.Profile{})
	if diagnostics.HasErrors(diags) {
		t.Fatal(diags)
	}
	db := string(files["db.gen.go"])
	body := strings.Join(methodBody(t, db, "CheckSQLMode"), "\n")
	if want := "return runtime.CheckMySQLSQLMode(q.db.QueryRowContext(ctx, runtime.MySQLSQLModeQuery))"; strings.TrimSpace(body) != want {
		t.Errorf("CheckSQLMode body = %q, want %q", body, want)
	}
	if !strings.Contains(db, "func (q *Queries) CheckSQLMode(ctx context.Context) error {") {
		t.Errorf("CheckSQLMode signature missing:\n%s", db)
	}
	if strings.Contains(string(files["querier.gen.go"]), "CheckSQLMode") {
		t.Errorf("CheckSQLMode must stay out of Querier (mock compatibility):\n%s", files["querier.gen.go"])
	}
	// Opt-in and explicit: no other generated code calls it.
	for name, src := range files {
		if n := strings.Count(string(src), "CheckSQLMode"); name != "db.gen.go" && n != 0 {
			t.Errorf("%s mentions CheckSQLMode", name)
		}
	}
	if n := strings.Count(db, "CheckSQLMode("); n != 1 {
		t.Errorf("db.gen.go has %d CheckSQLMode( occurrences, want only the declaration", n)
	}
	buildGenerated(t, map[string]map[string][]byte{"gen": files})
}

// PostgreSQL and SQLite have no sql_mode: their packages get nothing.
func TestGenerate_CheckSQLMode_MySQLOnly(t *testing.T) {
	for _, c := range []struct {
		name    string
		opts    Options
		tm      dialect.TypeMap
		profile dialect.LexerProfile
	}{
		{"postgres", Options{Package: "gen"}, postgres.TypeMap{}, postgres.Profile{}},
		{"sqlite", Options{Package: "gen", Style: runtime.StyleQuestion, Explain: runtime.ExplainSQLite}, sqlite.TypeMap{}, sqlite.Profile{}},
	} {
		files, diags := generateIds(t, "Ids", c.opts, c.tm, c.profile)
		if diagnostics.HasErrors(diags) {
			t.Fatalf("%s: %v", c.name, diags)
		}
		for name, src := range files {
			for _, banned := range []string{"CheckSQLMode", "sql_mode", "SQLMode"} {
				if strings.Contains(string(src), banned) {
					t.Errorf("%s %s must not carry %q", c.name, name, banned)
				}
			}
		}
	}
}

// A query named like the fixed method would declare it twice.
func TestGenerate_CheckSQLModeNameReserved(t *testing.T) {
	for _, c := range []struct {
		name    string
		opts    Options
		tm      dialect.TypeMap
		profile dialect.LexerProfile
	}{
		{"mysql", Options{Package: "gen", Style: runtime.StyleQuestion, Explain: runtime.ExplainMySQL}, mysql.TypeMap{}, mysql.Profile{}},
		// The reservation is the union over dialects, like every other
		// fixed method's.
		{"postgres", Options{Package: "gen"}, postgres.TypeMap{}, postgres.Profile{}},
	} {
		files, diags := generateIds(t, "CheckSQLMode", c.opts, c.tm, c.profile)
		if !hasCode(diags, diagnostics.CodeInvalidColumnIdentifier) {
			t.Errorf("%s: query CheckSQLMode collides with the generated method (want SQLETCH307), got %+v", c.name, diags)
		}
		if len(files["db.gen.go"]) != 0 {
			t.Errorf("%s: no db.gen.go may be written for a colliding package", c.name)
		}
	}
}
