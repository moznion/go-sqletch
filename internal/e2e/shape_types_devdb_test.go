//go:build devdb

package e2e_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

const shapeTypesSchema = `
CREATE TYPE severity AS ENUM ('low', 'high');
CREATE TABLE users (
    id       bigint PRIMARY KEY,
    email    text NOT NULL,
    status   text NOT NULL,
    due_on   date NOT NULL,
    severity severity NOT NULL
);
CREATE TABLE organization_users (
    user_id         bigint NOT NULL,
    organization_id bigint NOT NULL,
    joined_at       timestamptz NOT NULL
);
`

// shapeTypeCases are templates in which PostgreSQL infers a parameter's
// type from whichever fragments are present, or in which two blocks only
// fit together in some combinations. codes is what plain generate must
// report; the variants without codes are the fix, and check --exhaustive
// must agree with them.
var shapeTypeCases = []struct {
	name, sql string
	codes     []diagnostics.Code
}{
	{"result column falls back to text", `SELECT u.id, :as_of AS as_of
FROM users AS u
@if-present(organization_id)
JOIN organization_users AS ou
  ON ou.user_id = u.id AND ou.organization_id = :organization_id AND ou.joined_at <= :as_of
@endif
ORDER BY u.id;`, []diagnostics.Code{diagnostics.CodeColumnAgreement, diagnostics.CodeParamAgreement}},
	{"result column, cast", `SELECT u.id, :as_of::timestamptz AS as_of
FROM users AS u
@if-present(organization_id)
JOIN organization_users AS ou
  ON ou.user_id = u.id AND ou.organization_id = :organization_id AND ou.joined_at <= :as_of::timestamptz
@endif
ORDER BY u.id;`, nil},
	{"parameter narrows to int4", `SELECT u.id FROM users AS u
WHERE TRUE
@if-present(status)
  AND (u.id >= :min OR u.status = :status)
@endif
  AND :min > 5
ORDER BY u.id;`, []diagnostics.Code{diagnostics.CodeParamAgreement}},
	{"parameter narrows, cast", `SELECT u.id FROM users AS u
WHERE TRUE
@if-present(status)
  AND (u.id >= :min::bigint OR u.status = :status)
@endif
  AND :min::bigint > 5
ORDER BY u.id;`, nil},
	// The dangerous one: nothing fails at run time, the comparison just
	// happens under another type and returns other rows.
	{"comparison silently changes to date", `SELECT u.id FROM users AS u
@if-present(organization_id)
JOIN organization_users AS ou
  ON ou.user_id = u.id AND ou.organization_id = :organization_id AND ou.joined_at <= :at
@endif
WHERE u.due_on < :at
ORDER BY u.id;`, []diagnostics.Code{diagnostics.CodeParamAgreement}},
	{"comparison, cast", `SELECT u.id FROM users AS u
@if-present(organization_id)
JOIN organization_users AS ou
  ON ou.user_id = u.id AND ou.organization_id = :organization_id AND ou.joined_at <= :at::timestamptz
@endif
WHERE u.due_on < :at::timestamptz
ORDER BY u.id;`, nil},
	{"every occurrence has the same type", `SELECT u.id FROM users AS u
WHERE u.id >= :min
@if-present(status)
  AND (u.id = :min OR u.status = :status)
@endif
ORDER BY u.id;`, nil},
	{"parameter without a type", `SELECT u.id FROM users AS u
WHERE TRUE
@if-present(status)
  AND (u.id >= :min OR u.status = :status)
@endif
  AND :min IS NOT NULL
ORDER BY u.id;`, []diagnostics.Code{diagnostics.CodeIndeterminateParam}},
	{"projection case outside a GROUP BY case", `SELECT
@choose(proj)
@case(status)
u.status
@case(email)
u.email
@end
 AS v, count(*) AS n
FROM users AS u
@choose(grp)
@case(both)
GROUP BY u.status, u.email
@case(status_only)
GROUP BY u.status
@end
;`, []diagnostics.Code{diagnostics.CodeOracleFailure}},
	{"projection cases inside every GROUP BY case", `SELECT
@choose(proj)
@case(status)
u.status
@case(email)
u.email
@end
 AS v, count(*) AS n
FROM users AS u
@choose(grp)
@case(both)
GROUP BY u.status, u.email
@case(more)
GROUP BY u.status, u.email, u.due_on
@end
;`, nil},
	{"ORDER BY default outside a GROUP BY case", `SELECT count(*) AS n
FROM users AS u
@choose(grp)
@case(both)
GROUP BY u.status, u.email
@case(status_only)
GROUP BY u.status
@end
@order-by(sort)
@key(status)
u.status
@default
ORDER BY u.email
@end
;`, []diagnostics.Code{diagnostics.CodeOracleFailure}},
	{"DISTINCT projection cases sorted by the output column", `SELECT DISTINCT
@choose(proj)
@case(status)
u.status
@case(email)
u.email
@case(both)
u.status || u.email
@end
 AS v
FROM users AS u
@choose(sort)
@case(v)
ORDER BY v
@case(status)
ORDER BY 1
@end
;`, nil},
	// One of the two joins is always there, so :at always is a
	// timestamptz; no call reaches the shape without both.
	{"complementary @when joins", `SELECT u.id FROM users AS u
@when(joined = true)
JOIN organization_users AS a ON a.user_id = u.id AND a.joined_at <= :at
@end
@when(joined = false)
JOIN organization_users AS b ON b.user_id = u.id AND b.joined_at > :at
@end
WHERE u.due_on < :at
ORDER BY u.id;`, nil},
	{"@when with a value that neither names", `SELECT u.id FROM users AS u
@when(mode = 'a')
JOIN organization_users AS a ON a.user_id = u.id AND a.joined_at <= :at
@end
@when(mode = 'b')
JOIN organization_users AS b ON b.user_id = u.id AND b.joined_at > :at
@end
WHERE u.due_on < :at
ORDER BY u.id;`, []diagnostics.Code{diagnostics.CodeParamAgreement}},
	// The enum's OID differs between the committed cache and the reset
	// database; comparing the two would report SQLETCH211 here.
	{"user-defined type after a reset", `SELECT u.id, u.severity FROM users AS u
WHERE TRUE
@if-present(severity)
  AND u.severity = :severity
@endif
ORDER BY u.id;`, nil},
}

func TestCheck_InteractingShapes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{DSN: os.Getenv("SQLETCH_TEST_DSN"), AllowDestructive: true, ServerVersion: "16"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	for _, tc := range shapeTypeCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, dir, "schema.sql", shapeTypesSchema)
			writeFile(t, dir, "queries/q.sql", "-- name: Q :many\n"+tc.sql+"\n")
			writeFile(t, dir, "sqletch.yaml", `version: 1
dialect: postgres
server_version: "16"
database:
  dsn: `+dsn+`
schema:
  files: [schema.sql]
targets:
  - queries: [queries/*.sql]
    output:
      package: gen
      path: gen
cache:
  path: .sqletch/cache
`)
			configPath := filepath.Join(dir, "sqletch.yaml")
			opts := cli.RunOptions{AllowDestructive: true}
			var out, errW bytes.Buffer
			code := cli.Generate(ctx, configPath, false, opts, &out, &errW)
			if len(tc.codes) == 0 {
				if code != cli.ExitOK {
					t.Fatalf("generate: exit %d\n%s", code, errW.String())
				}
				out.Reset()
				errW.Reset()
				if code := cli.Check(ctx, configPath, true, false, opts, &out, &errW); code != cli.ExitOK {
					t.Fatalf("check --exhaustive: exit %d\n%s", code, errW.String())
				}
				return
			}
			if code != cli.ExitDiagnostics {
				t.Fatalf("generate: exit %d, want %d\n%s%s", code, cli.ExitDiagnostics, out.String(), errW.String())
			}
			t.Log(errW.String())
			for _, want := range tc.codes {
				if !strings.Contains(errW.String(), string(want)) {
					t.Errorf("missing %s:\n%s", want, errW.String())
				}
			}
		})
	}
}
