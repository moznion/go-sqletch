//go:build devdb

package cli

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/devdb"
)

func serverYAML(dialect, version, dsn string) string {
	return "version: 1\ndialect: " + dialect + "\nserver_version: \"" + version + "\"\ndatabase:\n  dsn: '" + dsn +
		"'\nschema:\n  files: [db/schema.sql]\ntargets:\n  - queries: [queries/*.sql]\n    output:\n      package: gen\n      path: gen\n"
}

// PostgreSQL types the parameters itself, so the cases carry no
// annotations. The forms below have no counterpart elsewhere.
var encryptionPostgresCases = append([]encCase{
	{"WholeRow", ":many", "SELECT u.id, u AS r FROM users AS u", encUse},
	{"UnionRow", ":many", "SELECT u FROM users AS u UNION ALL SELECT x FROM users AS x", encUse},
	{"RowJSON", ":many", "SELECT u.id, to_jsonb(u) AS j FROM users AS u", encUse},
	{"AliasList", ":many", "SELECT u.a, u.b, u.c FROM users AS u(a, b, c)", encUse},
	{"Cast", ":many", "SELECT id, tenant_id, email::text AS mail FROM users", encUse},
	{"InsertCast", ":exec", "INSERT INTO users (id, tenant_id, email) VALUES (:id, :tenant_id, :email::bytea)", encUse},
	{"ModifyingCte", ":many", "WITH x AS (UPDATE users SET email = NULL WHERE id = :id RETURNING id) SELECT x.id FROM x", encUse},
	{"PartitionWrite", ":exec", "INSERT INTO events_1 (id, secret) VALUES (:id, :secret)", encUse},
	{"PartitionDeclared", ":exec", "INSERT INTO events_2 (id, secret) VALUES (:id, :secret)", ""},
	{"PartitionedInsert", ":exec", "INSERT INTO events (id, secret) VALUES (:id, :secret)", ""},
	{"PartitionedGet", ":many", "SELECT id, secret FROM events ORDER BY id", ""},
	{"UuidRecord", ":one", "SELECT token FROM sessions WHERE id = :id AND label = :label", ""},
	{"UuidInsert", ":exec", "INSERT INTO sessions (id, label, token) VALUES (:id, :label, :token)", ""},
	// A sign makes an expression of a number here, not a position.
	{"SortSigned", ":many", "SELECT id, tenant_id, email FROM users ORDER BY +(3)", ""},
	// InsertExpression types its parameter as text.
}, without(encryptionSQLiteCases, "InsertExpression", "SortOrdinalPlus", "SortOrdinalSigns", "GroupOrdinalPlus",
	"UpdateRowid", "UpdateRowidUnderscore", "UpdateRowidOid", "UpdateRowidRow", "UpsertRowid", "InsertRowidToo", "InsertRowidOnly", "InsertRowidPlain")...)

func TestEncryption_PostgresServer(t *testing.T) {
	dsn, cleanup, err := devdb.AcquireDSN(context.Background(), devdb.Config{DSN: os.Getenv("SQLETCH_TEST_DSN"), AllowDestructive: true, ServerVersion: "16"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	project := func(cases []encCase) map[string]string {
		files := encryptionFiles(serverYAML("postgres", "16", dsn), "bigint", "bytea", "text", false, cases)
		files["db/schema.sql"] += "CREATE TABLE events (id bigint NOT NULL, secret bytea) PARTITION BY RANGE (id);\n" +
			"CREATE TABLE events_1 PARTITION OF events FOR VALUES FROM (0) TO (100);\n" +
			"CREATE TABLE events_2 PARTITION OF events FOR VALUES FROM (100) TO (200);\n" +
			"CREATE TABLE sessions (id uuid, label text, token bytea NOT NULL, PRIMARY KEY (id, label));\n"
		files["sqletch.yaml"] = strings.Replace(files["sqletch.yaml"], "  columns:\n", "  columns:\n"+
			"    - {column: events.secret, purpose: event.secret.v1, key_name: pii, record: [id]}\n"+
			"    - {column: events_2.secret, purpose: event.secret.v1, key_name: pii, record: [id]}\n"+
			"    - {column: sessions.token, purpose: session.token.v1, key_name: pii, record: [id, label]}\n", 1)
		return files
	}
	judgeEncryption(t, writeOfflineProject(t, project(encryptionPostgresCases)), encryptionPostgresCases)
	buildGenerated(t, writeOfflineProject(t, project(accepted(encryptionPostgresCases))))
}

func TestEncryption_MySQLServer(t *testing.T) {
	dsn, cleanup, err := devdb.AcquireMySQLDSN(context.Background(), devdb.Config{DSN: os.Getenv("SQLETCH_TEST_MYSQL_DSN"), AllowDestructive: true, ServerVersion: "8.4"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	cases := append([]encCase{
		{"UpdateJoin", ":execrows", "UPDATE users AS u JOIN posts AS p ON p.user_id = u.id SET u.email = :email WHERE u.id = :id AND u.tenant_id = :tenant_id", ""},
		{"UpdateJoinOther", ":execrows", "UPDATE users AS u JOIN posts AS p ON p.user_id = u.id SET u.email = :email WHERE p.id = :id AND u.tenant_id = :tenant_id", encRecord},
		{"UpdateJoinTwo", ":execrows", "UPDATE users AS u JOIN posts AS p ON p.user_id = u.id SET u.email = :email, p.title = 'x' WHERE u.id = :id AND u.tenant_id = :tenant_id", encUse},
	}, withoutUnions(encryptionMySQLCases)...)
	files := encryptionFiles(serverYAML("mysql", "8.4", dsn), "BIGINT", "VARBINARY(500)", "VARCHAR(20)", true, cases)
	judgeEncryption(t, writeOfflineProject(t, files), cases)
}
