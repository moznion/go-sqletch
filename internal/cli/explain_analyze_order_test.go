package cli

import (
	"bytes"
	"cmp"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// `explain --analyze` resets the dev database, so every mistake that
// shows without one is reported first, as generate and check do.
func TestExplainAnalyze_ChecksBeforeTheReset(t *testing.T) {
	const query = "-- name: ListUsers :many\n-- @param status: text\nSELECT u.id FROM users AS u WHERE u.status = :status;\n"
	for _, tc := range []struct {
		name    string
		names   []string
		query   string
		second  string // a second template file
		config  string // appended to sqletch.yaml
		want    string
		planned bool
	}{
		{name: "no such query", names: []string{"ListUser"}, query: query, want: "no matching queries"},
		{name: "one of two names", names: []string{"ListUsers", "ListUser"}, query: query, want: "no matching queries: ListUser\n"},
		{name: "each missing name once", names: []string{"b", "ListUsers", "a", "b"}, query: query, want: "no matching queries: b, a\n"},
		{name: "scan error", query: query + "\nSELECT 1;\n", want: string(diagnostics.CodeMultipleStatements)},
		{
			name:  "a second statement in a construct",
			query: "-- name: ListUsers :many\nSELECT u.id FROM users AS u\n@choose(sort)\n@case(id)\nORDER BY u.id; DELETE FROM users\n@default\nORDER BY u.status\n@end\n",
			want:  "SQLETCH1",
		},
		{
			name:   "invalid policy",
			query:  query,
			config: "policies:\n  - name: p\n    tables: [users]\n    predicate: \"{}.status = \"\n",
			want:   string(diagnostics.CodePolicyInvalid),
		},
		{
			name:   "a query the policy cannot scope",
			query:  "-- name: ListUsers :many\n-- @column n: integer\nSELECT (SELECT count(*) FROM users) AS n;\n",
			config: "policies:\n  - name: p\n    tables: [users]\n    predicate: \"{}.status = :t\"\n    param: {name: t, type: text}\n",
			want:   string(diagnostics.CodePolicyUnweavable),
		},
		{name: "a name in two files of a target", query: query, second: query, want: string(diagnostics.CodeDuplicateQueryName)},
		{name: "another name in two files", names: []string{"Other"}, query: query + "-- name: Other :many\nSELECT u.id FROM users AS u;\n", second: query, planned: true},
		{name: "a sound project", names: []string{"ListUsers"}, query: query, planned: true},
		{name: "a repeated name", names: []string{"ListUsers", "ListUsers"}, query: query, planned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := writeSQLiteProject(t, dir, "3", "dev.sqlite3")
			if err := os.WriteFile(filepath.Join(dir, "queries", "q.sql"), []byte(tc.query), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.second != "" {
				if err := os.WriteFile(filepath.Join(dir, "queries", "r.sql"), []byte(tc.second), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			yaml, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cfgPath, append(yaml, tc.config...), 0o644); err != nil {
				t.Fatal(err)
			}
			db := filepath.Join(dir, "dev.sqlite3")
			seedSQLiteFile(t, db)

			var out, errW bytes.Buffer
			code := Explain(context.Background(), cfgPath, tc.names, ExplainOptions{Analyze: true, AllowDestructive: true}, &out, &errW)
			if kept := sqliteFileHasTable(t, db, "keep"); kept == tc.planned {
				t.Errorf("the database's own table kept = %v, want %v", kept, !tc.planned)
			}
			if tc.planned {
				if code != ExitOK || !strings.Contains(out.String(), "-- "+cmp.Or(strings.Join(tc.names[:1], ""), "ListUsers")+" shape ") {
					t.Errorf("exit %d\n%s%s", code, out.String(), errW.String())
				}
				return
			}
			if code != ExitDiagnostics || !strings.Contains(errW.String(), tc.want) {
				t.Errorf("exit %d, want %d with %q\n%s", code, ExitDiagnostics, tc.want, errW.String())
			}
			if out.Len() != 0 {
				t.Errorf("plans were printed:\n%s", out.String())
			}
		})
	}
}

// A misspelled name is reported although another query has an error as well:
// one of the two alone would cost the user a second run. Plain explain reads
// what generate wrote, so it has no such error to report.
func TestExplain_MissingNameBesideAnError(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeSQLiteProject(t, dir, "3", "dev.sqlite3")
	if err := os.WriteFile(filepath.Join(dir, "queries", "q.sql"), []byte(
		"-- name: ListUsers :many\n-- @column n: integer\nSELECT (SELECT count(*) FROM users) AS n;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	yaml, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	yaml = append(yaml, "policies:\n  - name: p\n    tables: [users]\n    predicate: \"{}.status = :t\"\n    param: {name: t, type: text}\n"...)
	if err := os.WriteFile(cfgPath, yaml, 0o644); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "dev.sqlite3")
	seedSQLiteFile(t, db)
	for _, opts := range []ExplainOptions{{Analyze: true, AllowDestructive: true}, {Enumerate: true}} {
		var out, errW bytes.Buffer
		code := Explain(context.Background(), cfgPath, []string{"ListUser", "ListUsers"}, opts, &out, &errW)
		got := errW.String()
		if code != ExitDiagnostics || out.Len() != 0 || !strings.Contains(got, string(diagnostics.CodePolicyUnweavable)) ||
			strings.Count(got, "sqletch: no matching queries: ListUser\n") != 1 {
			t.Errorf("%+v: exit %d, want %d with both errors and no report\n%s%s", opts, code, ExitDiagnostics, out.String(), got)
		}
		if !sqliteFileHasTable(t, db, "keep") {
			t.Errorf("%+v: the database was reset", opts)
		}
	}
}

// Every mode of explain refuses a list of names that is not met in full,
// and prints nothing: a part of the report would hide the misspelled name.
func TestExplain_EveryNamedQueryMustExist(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeSQLiteProject(t, dir, "3", "dev.sqlite3")
	if err := os.WriteFile(filepath.Join(dir, "queries", "q.sql"), []byte(
		"-- name: ListUsers :many\nSELECT u.id FROM users AS u;\n\n-- name: CountUsers :many\nSELECT u.id FROM users AS u WHERE u.id = 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errW bytes.Buffer
	if code := Generate(context.Background(), cfgPath, false, RunOptions{AllowDestructive: true}, &out, &errW); code != ExitOK {
		t.Fatalf("generate: exit %d\n%s", code, errW.String())
	}
	for _, opts := range []ExplainOptions{{}, {Enumerate: true}} {
		for _, tc := range []struct {
			names   []string
			missing string
		}{
			{nil, ""},
			{[]string{"ListUsers", "CountUsers", "ListUsers"}, ""},
			{[]string{"ListUsers", "ListUser"}, "ListUser"},
			{[]string{"ListUser"}, "ListUser"},
		} {
			out.Reset()
			errW.Reset()
			code := Explain(context.Background(), cfgPath, tc.names, opts, &out, &errW)
			if tc.missing == "" {
				if code != ExitOK || !strings.Contains(out.String(), "ListUsers") || !strings.Contains(out.String(), "CountUsers") {
					t.Errorf("%+v %q: exit %d\n%s%s", opts, tc.names, code, out.String(), errW.String())
				}
				continue
			}
			if want := "sqletch: no matching queries: " + tc.missing + "\n"; code != ExitDiagnostics || errW.String() != want || out.Len() != 0 {
				t.Errorf("%+v %q: exit %d, want %d with %q and no report\n%s%s", opts, tc.names, code, ExitDiagnostics, want, out.String(), errW.String())
			}
		}
	}
}
