package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	pg_query "github.com/pganalyze/pg_query_go/v6"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

// Every path on which text of the project or of the database reaches the
// terminal escapes its control characters (design 07 §3). One project
// carries them in a file name, a comment, a quoted identifier, the
// schema and the committed explain data.
const termEsc = "\x1b]52;c;ZXZpbA==\x07\u202e\u009b2J"

// rawControls returns what of s a terminal would act on.
func rawControls(s string) string {
	var out strings.Builder
	for i, r := range s {
		if r == utf8.RuneError && !strings.HasPrefix(s[i:], "\ufffd") || r != '\n' && r != '\t' &&
			(unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Bidi_Control, r)) {
			out.WriteRune(r)
		}
	}
	return out.String()
}

func TestTerminalOutput_IsEscaped(t *testing.T) {
	const (
		schema = "CREATE TABLE users (id INTEGER PRIMARY KEY, status TEXT NOT NULL);\n"
		sound  = "-- name: ListUsers :many\nSELECT \"u" + termEsc + "\".id /* " + termEsc + " */ FROM users AS \"u" + termEsc + "\";\n"
	)
	allow := RunOptions{AllowDestructive: true}
	ctx := context.Background()
	for _, tc := range []struct {
		name          string
		schema, query string
		run           func(t *testing.T, cfgPath string, out, errW *bytes.Buffer) int
		code          int
	}{
		{
			name: "diagnostic of check", schema: schema,
			query: "-- name: ListUsers :many\nSELECT id /* " + termEsc + " */ FROM users WHERE id = $1;\n",
			run: func(t *testing.T, cfgPath string, out, errW *bytes.Buffer) int {
				return Check(ctx, cfgPath, false, false, allow, out, errW)
			},
			code: ExitDiagnostics,
		},
		{
			name: "database error of generate", schema: schema + "CREATE TABLE \"a" + termEsc + "\" (id INTEGER);\nCREATE TABLE \"a" + termEsc + "\" (id INTEGER);\n",
			query: sound,
			run: func(t *testing.T, cfgPath string, out, errW *bytes.Buffer) int {
				return Generate(ctx, cfgPath, false, allow, out, errW)
			},
			code: ExitEnvironment,
		},
		{
			name: "environment error under --json", schema: schema + "CREATE TABLE \"a" + termEsc + "\" (id INTEGER);\nCREATE TABLE \"a" + termEsc + "\" (id INTEGER);\n",
			query: sound,
			run: func(t *testing.T, cfgPath string, out, errW *bytes.Buffer) int {
				return Generate(ctx, cfgPath, true, allow, out, errW)
			},
			code: ExitEnvironment,
		},
		{
			name: "explain after generate", schema: schema, query: sound,
			run: func(t *testing.T, cfgPath string, out, errW *bytes.Buffer) int {
				if code := Generate(ctx, cfgPath, false, allow, out, errW); code != ExitOK {
					t.Fatalf("generate: exit %d\n%q", code, errW.String())
				}
				return Explain(ctx, cfgPath, nil, ExplainOptions{}, out, errW)
			},
		},
		{
			name: "explain of planted data", schema: schema, query: sound,
			run: func(t *testing.T, cfgPath string, out, errW *bytes.Buffer) int {
				const e = `\u001b[2J\u202e\r`
				for _, target := range []string{"gen", "gen2" + termEsc} {
					dir := filepath.Join(filepath.Dir(cfgPath), ".sqletch", "explain", target)
					if err := os.MkdirAll(dir, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, "Q.json"), []byte(`{"name":"Q`+e+`","guards":["g`+e+`"],"chooses":["c`+e+`"],"shape_count":"1`+e+`","params":["p`+e+`"],"columns":["c`+e+`"],
"policies":[{"name":"p`+e+`","status":"opted_out","reason":"r`+e+`"},{"name":"w`+e+`","status":"woven","conjuncts":["x`+e+`"]}],"maximal_sql":"SELECT 1 `+e+` x"}`), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				return Explain(ctx, cfgPath, nil, ExplainOptions{}, out, errW)
			},
		},
		{
			name: "explain --enumerate", schema: schema, query: sound,
			run: func(t *testing.T, cfgPath string, out, errW *bytes.Buffer) int {
				return Explain(ctx, cfgPath, nil, ExplainOptions{Enumerate: true}, out, errW)
			},
		},
		{
			name: "plan of explain --analyze", schema: schema, query: sound,
			run: func(t *testing.T, cfgPath string, out, errW *bytes.Buffer) int {
				return Explain(ctx, cfgPath, nil, ExplainOptions{Analyze: true, AllowDestructive: true}, out, errW)
			},
		},
		{
			name: "database error of explain --analyze", schema: schema,
			query: "-- name: ListUsers :many\nSELECT \"c" + termEsc + "\".id FROM users AS u;\n",
			run: func(t *testing.T, cfgPath string, out, errW *bytes.Buffer) int {
				return Explain(ctx, cfgPath, nil, ExplainOptions{Analyze: true, AllowDestructive: true}, out, errW)
			},
			code: ExitDiagnostics,
		},
		{
			name: "file name of fmt --check", schema: schema,
			query: "-- name: ListUsers :many\nSELECT id FROM users WHERE TRUE @if-present(s) AND status = :s @endif;\n",
			run: func(t *testing.T, cfgPath string, out, errW *bytes.Buffer) int {
				return Fmt(cfgPath, true, out, errW)
			},
			code: ExitDiagnostics,
		},
		{
			name: "diagnostic of fmt", schema: schema,
			query: "-- name: ListUsers :many\nSELECT id /* " + termEsc + " */ FROM users WHERE id = $1;\n",
			run: func(t *testing.T, cfgPath string, out, errW *bytes.Buffer) int {
				return Fmt(cfgPath, true, out, errW)
			},
			code: ExitDiagnostics,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := writeSQLiteProject(t, dir, "3", "dev.sqlite3")
			if err := os.Remove(filepath.Join(dir, "queries", "q.sql")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "queries", "q"+termEsc+".sql"), []byte(tc.query), 0o644); err != nil {
				t.Skipf("the file system refuses the name: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "db", "schema.sql"), []byte(tc.schema), 0o644); err != nil {
				t.Fatal(err)
			}
			var out, errW bytes.Buffer
			if code := tc.run(t, cfgPath, &out, &errW); code != tc.code {
				t.Fatalf("exit %d, want %d\n%q\n%q", code, tc.code, out.String(), errW.String())
			}
			printed := out.String() + errW.String()
			if raw := rawControls(printed); raw != "" {
				t.Errorf("raw control characters %q in the output:\n%q", raw, printed)
			}
			// The text got there, so the absence above says something.
			if !strings.Contains(printed, `\x1b`) || !strings.Contains(printed, `\u202e`) {
				t.Errorf("the output does not show the escaped text:\n%q", printed)
			}
		})
	}
}

// No string of a committed explain file becomes a command of a CI
// runner: GitHub's takes a line for one that has "::" after nothing but
// blanks, and "##[" anywhere.
func TestExplain_PlantedCommands(t *testing.T) {
	for _, s := range []string{"x\n::error::planted", "::error::planted", "x ##[error]planted"} {
		t.Run(s, func(t *testing.T) { testPlantedCommand(t, s) })
	}
}

func testPlantedCommand(t *testing.T, s string) {
	d := explainData{
		Name: s, ShapeCount: s, Guards: []string{s}, Chooses: []string{s}, Params: []string{s}, Columns: []string{s}, MaximalSQL: s,
		Policies: []policyCoverage{{Name: s, Status: "opted_out", Reason: s}, {Name: s, Status: "woven", Conjuncts: []string{s, s}}},
	}
	var out bytes.Buffer
	printExplain(&out, postgres.Profile{}, d)
	for line := range strings.Lines(out.String()) {
		if strings.HasPrefix(strings.TrimSpace(line), "::") || strings.Contains(line, "##[") {
			t.Errorf("a planted command: %q", line)
		}
	}
}

// The SQL that explain prints stays the statement it is, so that
// `explain --enumerate > shapes.sql` can be run, and still gives a CI
// runner no command: a cast at the start of a line is legal SQL.
// PostgreSQL's parser compares the two.
func TestExplain_PrintedSQLKeepsItsMeaning(t *testing.T) {
	const query = "-- name: Casts :many\nSELECT u.id\n  ::text::bigint AS n, u.status -- a note\n\t::text::varchar AS v\n" +
		"FROM users AS u\nWHERE u.id = u.id ##vso[1]\n  AND u.status = :s\n  ::text::text;\n"
	dir := t.TempDir()
	cfgPath := writePGProject(t, dir, "")
	if err := os.WriteFile(filepath.Join(dir, "queries", "q.sql"), []byte(query), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errW bytes.Buffer
	if code := Explain(context.Background(), cfgPath, nil, ExplainOptions{Enumerate: true}, &out, &errW); code != ExitOK {
		t.Fatalf("exit %d\n%s", code, errW.String())
	}
	_, want, _ := strings.Cut(strings.Replace(query, ":s\n", "$1\n", 1), "\n")
	var summary bytes.Buffer
	printExplain(&summary, postgres.Profile{}, explainData{Name: "Casts", MaximalSQL: want})
	_, maximal, _ := strings.Cut(summary.String(), "maximal SQL:\n")
	for name, got := range map[string]string{"--enumerate": out.String(), "maximal SQL": maximal} {
		for line := range strings.Lines(got) {
			if strings.HasPrefix(strings.TrimSpace(line), "::") || strings.Contains(line, "##vso[") {
				t.Errorf("%s: a CI runner can read a command: %q", name, line)
			}
		}
		if g, w := deparsed(t, got), deparsed(t, want); g != w {
			t.Errorf("%s: the printed SQL is\n%s\nwant\n%s", name, g, w)
		}
	}

	// Inside a string or a comment nothing can be inserted without
	// changing it, so the text is escaped there, as every control
	// character is.
	for _, s := range []string{"SELECT '\n::error::x'", "SELECT 1 /*\n::error::x */", "SELECT $$\n::error::x$$", "SELECT \"\n::error::x\""} {
		if got, want := printedSQL(postgres.Profile{}, s), strings.Replace(s, "::", `\x3a:`, 1); got != want {
			t.Errorf("%q is printed as %q, want %q", s, got, want)
		}
	}
	// No command: nothing is changed.
	for _, s := range []string{"SELECT 1\n  ::int, 2\n  ::int", "SELECT a ::text::int", "SELECT '\n' ::text::int", "SELECT p ## q"} {
		if got := printedSQL(postgres.Profile{}, s); got != s {
			t.Errorf("%q is printed as %q", s, got)
		}
	}
	// What cannot be read as SQL is escaped as text.
	if got, want := printedSQL(postgres.Profile{}, "'open\n::error::x"), "'open\n\\x3a:error::x"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A form feed and a vertical tab separate tokens, so as an escape they
// would break the statement, and so would an escape in what opens a
// comment. Each dialect's parser reads the printed SQL,
// and PostgreSQL's compares it with the original.
func TestExplain_PrintedSQLKeepsItsSeparators(t *testing.T) {
	for _, tc := range []struct {
		dialect, sql, want string
	}{
		{"postgres", "SELECT\f1,\v2 AS\f\v\f x\fFROM\n\ft", "SELECT 1, 2 AS    x FROM\n t"},
		{"mysql", "SELECT\f1,\v2 AS\f\v\f x\fFROM\n\ft", "SELECT 1, 2 AS    x FROM\n t"},
		{"sqlite", "SELECT\f1, 2 AS\f\f x\fFROM\n\ft", "SELECT 1, 2 AS   x FROM\n t"}, // \v is no separator to SQLite
		// Still no command for a CI runner, which drops blanks.
		{"postgres", "SELECT a\n\f\v::text::bigint FROM t", "SELECT a\n  /**/::text::bigint FROM t"},
		// In a string, a quoted name and a comment they are text.
		{"postgres", "SELECT '\f\v', $$\f$$ AS \"\v\" /*\f*/ --\v", `SELECT '\x0c\x0b', $$\x0c$$ AS "\x0b" /*\x0c*/ -- `},
		{"mysql", "SELECT '\f', \"\v\" AS `\f` /*\f*/ -- \v", "SELECT '\\x0c', \"\\x0b\" AS `\\x0c` /*\\x0c*/ -- \\x0b"},
		// What opens a comment stays: to MySQL `#` does, and `--` with
		// whitespace behind it.
		{"mysql", "SELECT 1 ##[note]\n, 2 ##vso[x]\n, 3 ###[y]", "SELECT 1 #\\x23[note]\n, 2 #\\x23vso[x]\n, 3 #\\x23#[y]"},
		{"mysql", "SELECT 1 --\f\v\n, 2 --\v::x::", "SELECT 1 -- \\x0b\n, 2 -- ::x::"},
	} {
		drv := driverFor(config.Config{Dialect: tc.dialect})
		got := printedSQL(drv.profile, tc.sql)
		if got != tc.want {
			t.Errorf("%s: %q is printed as %q, want %q", tc.dialect, tc.sql, got, tc.want)
		}
		if strings.Contains(got, "##[") || strings.Contains(got, "##vso[") {
			t.Errorf("%s: a CI runner can read a command: %q", tc.dialect, got)
		}
		for _, sql := range []string{tc.sql, got} {
			if _, err := drv.frontend.Parse(sql); err != nil {
				t.Errorf("%s: %q: %v", tc.dialect, sql, err)
			}
		}
		if tc.dialect == "postgres" && !strings.ContainsAny(tc.sql, "'") {
			if g, w := deparsed(t, got), deparsed(t, tc.sql); g != w {
				t.Errorf("the printed SQL is\n%s\nwant\n%s", g, w)
			}
		}
	}
}

func deparsed(t *testing.T, sql string) string {
	t.Helper()
	tree, err := pg_query.Parse(sql)
	if err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
	s, err := pg_query.Deparse(tree)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
