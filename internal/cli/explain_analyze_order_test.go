package cli

import (
	"bytes"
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
		config  string // appended to sqletch.yaml
		want    string
		planned bool
	}{
		{name: "no such query", names: []string{"ListUser"}, query: query, want: "no matching queries"},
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
		{name: "a sound project", names: []string{"ListUsers"}, query: query, planned: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := writeSQLiteProject(t, dir, "3", "dev.sqlite3")
			if err := os.WriteFile(filepath.Join(dir, "queries", "q.sql"), []byte(tc.query), 0o644); err != nil {
				t.Fatal(err)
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
				if code != ExitOK || !strings.Contains(out.String(), "-- ListUsers shape ") {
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
