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
	printExplain(&out, d)
	for line := range strings.Lines(out.String()) {
		if strings.HasPrefix(strings.TrimSpace(line), "::") || strings.Contains(line, "##[") {
			t.Errorf("a planted command: %q", line)
		}
	}
}
