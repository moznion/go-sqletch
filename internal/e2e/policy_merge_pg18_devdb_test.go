//go:build devdb

package e2e_test

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/diagnostics"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
	"github.com/moznion/go-sqletch/internal/policy"
	"github.com/moznion/go-sqletch/internal/template"
)

// PostgreSQL 17 and later accept MERGE … RETURNING as a WITH body. It
// writes its target's rows whatever the outer statement is, so a policy
// that covers the action refuses it (design 14 §D6). The statement runs
// here to show that the server accepts the form and that it reaches
// another tenant's row.
func TestPolicyMergeInWith_Postgres18(t *testing.T) {
	conn, ctx := acquireCastTotalityPG18(t, `
CREATE TABLE orders (id bigint PRIMARY KEY, tenant_id bigint NOT NULL, amount int NOT NULL);
CREATE TABLE incoming (id bigint PRIMARY KEY, amount int NOT NULL);
INSERT INTO orders VALUES (1, 1, 10), (2, 2, 20);
INSERT INTO incoming VALUES (2, 99);`)
	const body = `WITH m AS (MERGE INTO orders AS o USING incoming AS i ON o.id = i.id
  WHEN MATCHED THEN UPDATE SET amount = i.amount RETURNING o.id)
SELECT m.id FROM m`

	pol := policy.Policy{Name: "tenant_scope", Tables: []string{"orders"}, Predicate: "{}.tenant_id = :tenant_id",
		ParamName: "tenant_id", ParamType: "bigint", Kinds: []dialect.StmtKind{dialect.StmtUpdate, dialect.StmtDelete}}
	f, diags := template.NewScanner(postgres.Profile{}).ScanFile("q.sql", []byte("-- name: Q :many\n"+body+"\n"))
	if diagnostics.HasErrors(diags) || len(f.Queries) != 1 {
		t.Fatalf("scan: %+v", diags)
	}
	res := policy.Weave(postgres.Profile{}, postgres.Frontend{}, []policy.Policy{pol}, f.Queries[0])
	if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodePolicyUnweavable {
		t.Errorf("want one SQLETCH125, got %+v", res.Diags)
	}

	if _, err := conn.Exec(ctx, body); err != nil {
		t.Fatalf("the server refuses the statement: %v", err)
	}
	var amount int
	if err := conn.QueryRow(ctx, "SELECT amount FROM orders WHERE tenant_id = 2").Scan(&amount); err != nil {
		t.Fatal(err)
	}
	if amount != 99 {
		t.Errorf("tenant 2's amount = %d, want 99: the statement no longer shows the write", amount)
	}
}
