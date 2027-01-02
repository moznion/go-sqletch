package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// Column encryption (design 28) through the real pipeline. Every case is a
// query file of one project, so one run judges them all; the generated
// package of the accepted cases is compiled.

const (
	encUse    = diagnostics.CodeEncryptedUse
	encRecord = diagnostics.CodeEncryptedRecord
)

type encCase struct {
	name string // the query's name
	kind string // annotation
	sql  string
	code diagnostics.Code // "" = accepted
}

// encryptionCases hold on every dialect. users is (id, tenant_id, email
// encrypted, note encrypted as bytes, nick), posts (id, user_id, title).
var encryptionCases = []encCase{
	{"Insert", ":exec", "INSERT INTO users (id, tenant_id, email, note, nick) VALUES (:id, :tenant_id, :email, :note, :nick)", ""},
	{"InsertNull", ":exec", "INSERT INTO users (id, tenant_id, email) VALUES (:id, :tenant_id, NULL)", ""},
	{"InsertWithout", ":exec", "INSERT INTO users (id, tenant_id) VALUES (:id, :tenant_id)", ""},
	{"InsertRows", ":exec", "INSERT INTO users (id, tenant_id, email) VALUES (:id, :tenant_id, :email), (:id2, :tenant_id2, :email2)", ""},
	{"InsertNoRecord", ":exec", "INSERT INTO users (tenant_id, email) VALUES (:tenant_id, :email)", encRecord},
	{"InsertComputedRecord", ":exec", "INSERT INTO users (id, tenant_id, email) VALUES (:id + 1, :tenant_id, :email)", encRecord},
	{"InsertConstantRecord", ":exec", "INSERT INTO users (id, tenant_id, email) VALUES (1, :tenant_id, :email)", encRecord},
	{"InsertLiteral", ":exec", "INSERT INTO users (id, tenant_id, email) VALUES (:id, :tenant_id, 'a@example.com')", encUse},
	{"InsertExpression", ":exec", "INSERT INTO users (id, tenant_id, email) VALUES (:id, :tenant_id, COALESCE(:email, NULL))", encUse},
	{"InsertUnlisted", ":exec", "INSERT INTO users VALUES (:id, :tenant_id, :email, :note, :nick)", encUse},
	{"InsertSelect", ":exec", "INSERT INTO users (id, tenant_id, email) SELECT p.id, p.user_id, :email FROM posts AS p", encUse},
	{"InsertParamTwice", ":exec", "INSERT INTO users (id, tenant_id, email, note) VALUES (:id, :tenant_id, :email, :email)", encUse},
	{"CopyOut", ":exec", "INSERT INTO archive (id, body) SELECT u.id, u.email FROM users AS u", encUse},

	{"Update", ":execrows", "UPDATE users SET email = :email WHERE id = :id AND tenant_id = :tenant_id", ""},
	{"UpdatePatch", ":execrows", "UPDATE users SET nick = nick\n@if-present(email)\n , email = :email\n@endif\nWHERE id = :id AND tenant_id = :tenant_id", ""},
	{"UpdatePatchNotNull", ":execrows", "UPDATE mails2 SET n = n\n@if-present(email)\n , email = :email\n@endif\nWHERE id = :id", ""},
	{"GetNotNull", ":one", "SELECT email FROM mails2 WHERE id = :id", ""},
	{"UpdateNull", ":execrows", "UPDATE users SET email = NULL WHERE nick = :nick", ""},
	{"UpdateOther", ":execrows", "UPDATE users SET nick = :nick WHERE id = :id", ""},
	{"UpdateNoRecord", ":execrows", "UPDATE users SET email = :email WHERE id = :id", encRecord},
	{"UpdateOr", ":execrows", "UPDATE users SET email = :email WHERE id = :id OR tenant_id = :tenant_id", encRecord},
	{"UpdateRange", ":execrows", "UPDATE users SET email = :email WHERE id >= :id AND tenant_id = :tenant_id", encRecord},
	{"UpdateOptionalRecord", ":execrows", "UPDATE users SET email = :email WHERE id = :id\n@if-present(tenant_id)\n AND tenant_id = :tenant_id\n@endif", encRecord},
	{"UpdateRecord", ":execrows", "UPDATE users SET tenant_id = :to WHERE id = :id", encRecord},
	{"UpdateCopy", ":execrows", "UPDATE users SET email = note WHERE id = :id AND tenant_id = :tenant_id", encUse},
	{"UpdateSearch", ":execrows", "UPDATE users SET nick = :nick WHERE email = :email", encUse},
	{"Delete", ":execrows", "DELETE FROM users WHERE id = :id", ""},
	{"DeleteSearch", ":execrows", "DELETE FROM users WHERE email = :email", encUse},

	{"Get", ":one", "SELECT id, tenant_id, email, note, nick FROM users WHERE id = :id", ""},
	{"GetMaybe", ":maybe-one", "SELECT u.email FROM users AS u WHERE u.id = :id AND u.tenant_id = :tenant_id", ""},
	{"List", ":many", "SELECT u.id, u.tenant_id, u.email AS mail FROM users AS u WHERE u.email IS NOT NULL ORDER BY u.id", ""},
	{"ListStar", ":many", "SELECT * FROM users WHERE tenant_id = :tenant_id ORDER BY id", ""},
	{"ListJoin", ":many", "SELECT p.title, u.id, u.tenant_id, u.email FROM posts AS p LEFT JOIN users AS u ON u.id = p.user_id ORDER BY p.id", ""},
	{"CountUsers", ":one", "SELECT u.id FROM users AS u WHERE EXISTS (SELECT 1 FROM posts AS p WHERE p.user_id = u.id)", ""},
	{"GetNoRecord", ":many", "SELECT id, email FROM users ORDER BY id", encRecord},
	{"Search", ":many", "SELECT id, tenant_id, email FROM users WHERE email = :email", encUse},
	{"SearchOnly", ":many", "SELECT id FROM users WHERE email = :email", encUse},
	{"SearchOptional", ":many", "SELECT id FROM users WHERE TRUE\n@if-present(email)\n AND email = :email\n@endif", encUse},
	{"SearchIn", ":many", "SELECT p.id FROM posts AS p WHERE p.user_id IN (SELECT u.id FROM users AS u WHERE u.email LIKE 'a%')", encUse},
	{"Sort", ":many", "SELECT id, tenant_id, email FROM users ORDER BY email", encUse},
	{"SortOrdinal", ":many", "SELECT id, tenant_id, email FROM users ORDER BY 3", encUse},
	{"SortOrdinalParens", ":many", "SELECT id, tenant_id, email FROM users ORDER BY (3)", encUse},
	{"GroupOrdinalParens", ":many", "SELECT email FROM users WHERE id = :id AND tenant_id = :tenant_id GROUP BY ((1))", encUse},
	{"SortOtherOrdinal", ":many", "SELECT id, tenant_id, email FROM users ORDER BY (1)", ""},
	{"SortExpression", ":many", "SELECT id, tenant_id, email FROM users ORDER BY (3+0)", ""},
	{"SortAlias", ":many", "SELECT id, tenant_id, email AS mail FROM users ORDER BY mail", encUse},
	{"Distinct", ":many", "SELECT DISTINCT id, tenant_id, email FROM users", encUse},
	{"Group", ":many", "SELECT email FROM users GROUP BY email", encUse},
	{"Length", ":many", "SELECT id, tenant_id, length(email) AS n FROM users", encUse},
	{"Union", ":many", "SELECT email FROM users UNION ALL SELECT note FROM users", encUse},
	{"UnionSecond", ":many", "SELECT m.email FROM mails AS m UNION ALL SELECT email FROM users", encUse},
	{"UnionSearch", ":many", "SELECT m.id FROM mails AS m UNION ALL SELECT id FROM users WHERE email = :email", encUse},
	{"UnionStar", ":many", "SELECT * FROM mails UNION ALL SELECT * FROM mails2", encUse},
	{"UnionOthers", ":many", "SELECT id FROM users UNION ALL SELECT m.id FROM mails AS m ORDER BY id", ""},
	{"UnionStarFirst", ":many", "SELECT * FROM mails2 UNION ALL SELECT * FROM mails", encUse},
	{"Derived", ":many", "SELECT x.id, x.tenant_id, x.email FROM (SELECT id, tenant_id, email FROM users) AS x", encUse},
	{"DerivedStar", ":many", "SELECT x.id FROM (SELECT * FROM users) AS x", encUse},
	{"Scalar", ":many", "SELECT p.id, (SELECT u.email FROM users AS u WHERE u.id = p.user_id) AS mail FROM posts AS p", encUse},
	{"SelfJoin", ":many", "SELECT a.id, a.tenant_id, b.email FROM users AS a JOIN users AS b ON b.id = a.id", encUse},
	{"Using", ":many", "SELECT a.id FROM users AS a JOIN mails AS m USING (email)", encUse},
	{"ThroughView", ":many", "SELECT v.id, v.email FROM users_v AS v", encUse},
	{"Rotate", ":execrows", "UPDATE users SET email = :new WHERE id = :id AND tenant_id = :tenant_id AND email = :old", ""},
}

const encryptionYAML = `
encryption:
  columns:
    - column: users.email
      purpose: account.email.v1
      key_name: pii
      record: [tenant_id, id]
    - column: mails2.email
      purpose: mail.v1
      key_name: pii
      record: [id]
    - column: users.note
      purpose: account.note.v1
      key_name: pii
      record: [tenant_id, id]
      type: bytes
  raw_queries: [Rotate]
`

// encryptionFiles returns the project: schema with %[1]s for the integer
// type and %[2]s for the binary one, hints for a Tier 2 dialect.
func encryptionFiles(yaml, integer, binary, text string, annotate bool, cases []encCase) map[string]string {
	files := map[string]string{
		"sqletch.yaml": yaml + encryptionYAML,
		"db/schema.sql": fmt.Sprintf(`CREATE TABLE users (id %[1]s PRIMARY KEY, tenant_id %[1]s NOT NULL, email %[2]s, note %[2]s, nick %[3]s);
CREATE TABLE posts (id %[1]s PRIMARY KEY, user_id %[1]s NOT NULL, title %[3]s);
CREATE TABLE archive (id %[1]s PRIMARY KEY, body %[2]s);
CREATE TABLE mails (id %[1]s PRIMARY KEY, n %[1]s, email %[2]s);
CREATE TABLE mails2 (id %[1]s PRIMARY KEY, n %[1]s, email %[2]s NOT NULL);
CREATE VIEW users_v AS SELECT id, email FROM users;
`, integer, binary, text),
	}
	for _, c := range cases {
		var b strings.Builder
		fmt.Fprintf(&b, "-- name: %s %s\n", c.name, c.kind)
		if annotate {
			for _, p := range [][2]string{{"id", integer}, {"id2", integer}, {"tenant_id", integer}, {"tenant_id2", integer}, {"to", integer},
				{"email", binary}, {"email2", binary}, {"note", binary}, {"new", binary}, {"old", binary}, {"nick", text}} {
				if containsParam(c.sql, p[0]) {
					fmt.Fprintf(&b, "-- @param %s: %s\n", p[0], p[1])
				}
			}
			if strings.Contains(c.sql, " AS n ") {
				b.WriteString("-- @column n: " + integer + "\n")
			}
			if c.name == "Scalar" {
				b.WriteString("-- @column mail: " + binary + "\n")
			}
		}
		files["queries/"+c.name+".sql"] = b.String() + c.sql + ";\n"
	}
	return files
}

func containsParam(sql, name string) bool {
	for rest := sql; ; {
		i := strings.Index(rest, ":"+name)
		if i < 0 {
			return false
		}
		rest = rest[i+1+len(name):]
		if rest == "" || !strings.ContainsAny(rest[:1], "0123456789_") {
			return true
		}
	}
}

// judgeEncryption runs the cases and compares each file's errors.
func judgeEncryption(t *testing.T, cfg config.Config, cases []encCase) {
	t.Helper()
	res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{AllowDestructive: true})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]diagnostics.Diagnostic{}
	for _, d := range res.Diags {
		if d.Severity == diagnostics.Error {
			name := strings.TrimSuffix(filepath.Base(d.Span.File), ".sql")
			got[name] = append(got[name], d)
		}
	}
	for _, c := range cases {
		want := c.code
		ds := got[c.name]
		delete(got, c.name)
		if want == "" {
			if len(ds) > 0 {
				t.Errorf("%s: want accepted, got %+v", c.name, ds)
			}
			continue
		}
		if len(ds) == 0 {
			t.Errorf("%s: want %s, got accepted", c.name, want)
		}
		for _, d := range ds {
			if d.Code != want {
				t.Errorf("%s: want only %s, got %+v", c.name, want, d)
			}
		}
	}
	for name, ds := range got {
		t.Errorf("unexpected findings at %s: %+v", name, ds)
	}
}

func accepted(cases []encCase) []encCase {
	var out []encCase
	for _, c := range cases {
		if c.code == "" {
			out = append(out, c)
		}
	}
	return out
}

// buildGenerated generates the project and compiles it inside this module,
// whose go.mod has every import of generated code.
func buildGenerated(t *testing.T, cfg config.Config) {
	t.Helper()
	res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{AllowDestructive: true})
	if err != nil || diagnostics.HasErrors(res.Diags) {
		t.Fatalf("generate: %v %+v", err, res.Diags)
	}
	pkg, err := os.MkdirTemp(".", "enc_build_")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(pkg) })
	src, _ := filepath.Glob(filepath.Join(cfg.Dir, "gen", "*.go"))
	for _, f := range src {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pkg, filepath.Base(f)), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("go", "vet", "./"+filepath.Base(pkg)).CombinedOutput(); err != nil {
		t.Fatalf("generated code does not compile: %v\n%s", err, out)
	}
}

const mysqlNativeYAML = `version: 1
dialect: mysql
server_version: "8.4"
database:
  oracle: native
schema:
  files: [db/schema.sql]
targets:
  - queries: [queries/*.sql]
    output:
      package: gen
      path: gen
`

// RETURNING and the conflict arms differ between the dialects.
var encryptionSQLiteCases = append([]encCase{
	// The rowid is a second name of users.id.
	{"UpdateRowid", ":execrows", "UPDATE users SET rowid = :to WHERE id = :id", encRecord},
	{"UpdateRowidUnderscore", ":execrows", "UPDATE users SET _rowid_ = :to WHERE id = :id", encRecord},
	{"UpdateRowidOid", ":execrows", "UPDATE users SET OID = :to WHERE id = :id", encRecord},
	{"UpdateRowidRow", ":execrows", "UPDATE users SET (nick, \"RowId\") = (:nick, :to) WHERE id = :id", encRecord},
	{"UpsertRowid", ":exec", "INSERT INTO users (id, tenant_id) VALUES (:id, :tenant_id) ON CONFLICT (id) DO UPDATE SET rowid = :to", encRecord},
	{"InsertRowidToo", ":exec", "INSERT INTO users (id, rowid, tenant_id, email) VALUES (:id, :to, :tenant_id, :email)", encRecord},
	{"InsertRowidOnly", ":exec", "INSERT INTO users (rowid, tenant_id, email) VALUES (:id, :tenant_id, :email)", encRecord},
	{"InsertRowidPlain", ":exec", "INSERT INTO users (rowid, tenant_id) VALUES (:id, :tenant_id)", ""},
	{"SortOrdinalPlus", ":many", "SELECT id, tenant_id, email FROM users ORDER BY +(3)", encUse},
	{"SortOrdinalHex", ":many", "SELECT id, tenant_id, email FROM users ORDER BY 0x3", encUse},
	{"SortOrdinalSigns", ":many", "SELECT id, tenant_id, email FROM users ORDER BY -(-3)", encUse},
	{"GroupOrdinalPlus", ":many", "SELECT email FROM users WHERE id = :id AND tenant_id = :tenant_id GROUP BY +1", encUse},
	{"InsertReturning", ":one", "INSERT INTO users (id, tenant_id, email) VALUES (:id, :tenant_id, :email) RETURNING id, tenant_id, email", ""},
	{"UpdateReturningSame", ":one", "UPDATE users SET email = :email WHERE id = :id AND tenant_id = :tenant_id RETURNING email, id", ""},
	{"UpdateReturningSameMaybe", ":maybe-one", "UPDATE users SET email = :email WHERE id = :id AND tenant_id = :tenant_id RETURNING email, id", ""},
	{"UpdateReturningSameMany", ":many", "UPDATE users SET email = :email WHERE id = :id AND tenant_id = :tenant_id RETURNING email, id", ""},
	{"ExecReturning", ":exec", "UPDATE users SET nick = :nick WHERE id = :id AND tenant_id = :tenant_id RETURNING email", ""},
	{"UpdateReturning", ":many", "UPDATE users SET nick = :nick WHERE tenant_id = :tenant_id RETURNING id, email", ""},
	{"DeleteReturning", ":maybe-one", "DELETE FROM users WHERE id = :id AND tenant_id = :tenant_id RETURNING email", ""},
	{"ReturningNoRecord", ":many", "UPDATE users SET nick = :nick WHERE id = :id RETURNING email", encRecord},
	{"UpsertArm", ":exec", "INSERT INTO users (id, tenant_id, email) VALUES (:id, :tenant_id, :email) ON CONFLICT (id) DO UPDATE SET email = excluded.email", encUse},
	{"UpsertArmParam", ":exec", "INSERT INTO users (id, tenant_id, email) VALUES (:id, :tenant_id, :email) ON CONFLICT (id) DO UPDATE SET email = :email2", encUse},
	{"UpsertRecord", ":exec", "INSERT INTO users (id, tenant_id, email) VALUES (:id, :tenant_id, :email) ON CONFLICT (id) DO UPDATE SET tenant_id = excluded.tenant_id", encRecord},
	{"UpsertOther", ":exec", "INSERT INTO users (id, tenant_id, email, nick) VALUES (:id, :tenant_id, :email, :nick) ON CONFLICT (id) DO UPDATE SET nick = excluded.nick", ""},
	{"Cte", ":many", "WITH x AS (SELECT id, tenant_id, email FROM users) SELECT x.id, x.tenant_id, x.email FROM x", encUse},
	{"CteName", ":many", "WITH users AS (SELECT id, title FROM posts) SELECT users.id FROM users", encUse},
}, encryptionCases...)

var encryptionMySQLCases = append([]encCase{
	{"UpdateRowid", ":execrows", "UPDATE users SET _ROWID = :to WHERE id = :id", encRecord},
	{"UpsertRowid", ":exec", "INSERT INTO users (id, tenant_id) VALUES (:id, :tenant_id) ON DUPLICATE KEY UPDATE _rowid = :to", encRecord},
	{"SortOrdinalPlus", ":many", "SELECT id, tenant_id, email FROM users ORDER BY +(3)", encUse},
	{"UpsertArm", ":exec", "INSERT INTO users (id, tenant_id, email) VALUES (:id, :tenant_id, :email) ON DUPLICATE KEY UPDATE email = VALUES(email)", encUse},
	{"UpsertArmParam", ":exec", "INSERT INTO users (id, tenant_id, email) VALUES (:id, :tenant_id, :email) ON DUPLICATE KEY UPDATE email = :email2", encUse},
	{"UpsertOther", ":exec", "INSERT INTO users (id, tenant_id, email, nick) VALUES (:id, :tenant_id, :email, :nick) ON DUPLICATE KEY UPDATE nick = VALUES(nick)", ""},
	{"InsertSet", ":exec", "INSERT INTO users SET id = :id, tenant_id = :tenant_id, email = :email", ""},
}, encryptionCases...)

func TestEncryption_SQLite(t *testing.T) {
	cases := encryptionSQLiteCases
	judgeEncryption(t, writeOfflineProject(t, encryptionFiles(sqliteDollarYAML, "INTEGER", "BLOB", "TEXT", true, cases)), cases)
	buildGenerated(t, writeOfflineProject(t, encryptionFiles(sqliteDollarYAML, "INTEGER", "BLOB", "TEXT", true, accepted(cases))))
}

// The native oracle has no views, no subqueries and no _rowid; the cases with those
// run against a server (TestEncryption_MySQLServer).
func TestEncryption_MySQLNative(t *testing.T) {
	cases := without(withoutUnions(encryptionMySQLCases), "InsertSelect", "CopyOut", "Using", "CountUsers", "SearchIn", "Derived", "DerivedStar", "Scalar", "ThroughView", "Length",
		"UpdateRowid", "UpsertRowid")
	project := func(cases []encCase) config.Config {
		files := encryptionFiles(mysqlNativeYAML, "BIGINT", "VARBINARY(500)", "VARCHAR(20)", true, cases)
		schema, _, _ := strings.Cut(files["db/schema.sql"], "CREATE VIEW")
		files["db/schema.sql"] = schema
		return writeOfflineProject(t, files)
	}
	judgeEncryption(t, project(cases), cases)
	buildGenerated(t, project(accepted(cases)))
}

func without(cases []encCase, names ...string) []encCase {
	return slices.DeleteFunc(slices.Clone(cases), func(c encCase) bool { return slices.Contains(names, c.name) })
}

// withoutUnions drops the cases that MySQL refuses with SQLETCH103.
func withoutUnions(cases []encCase) []encCase {
	return without(cases, "Union", "UnionSecond", "UnionSearch", "UnionStar", "UnionOthers", "UnionStarFirst")
}

// The editor reports what generate reports, from the committed cache.
func TestEncryption_OfflineParity(t *testing.T) {
	cases := []encCase{
		{"Get", ":one", "SELECT id, tenant_id, email FROM users WHERE id = :id", ""},
		{"Search", ":many", "SELECT id FROM users WHERE email = :email", encUse},
		{"GetNoRecord", ":many", "SELECT id, email FROM users ORDER BY id", encRecord},
	}
	files := encryptionFiles(sqliteDollarYAML, "INTEGER", "BLOB", "TEXT", true, cases)
	files["sqletch.yaml"] = strings.Replace(files["sqletch.yaml"], "  raw_queries: [Rotate]\n", "", 1)
	cfg := writeOfflineProject(t, files)
	judgeEncryption(t, cfg, cases)
	res, err := NewOfflineChecker(cfg).Check(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		ds := res.Diags[absClean(filepath.Join(cfg.Dir, "queries", c.name+".sql"))]
		if c.code == "" && len(ds) != 0 || c.code != "" && (len(ds) != 1 || ds[0].Code != c.code) {
			t.Errorf("%s: want %q, got %+v", c.name, c.code, ds)
		}
	}
}

// What the encryption block says of the schema is SQLETCH139, at the
// configuration, in generate and in the editor; no code is written.
func TestEncryption_SchemaFindings(t *testing.T) {
	const schema = `CREATE TABLE t (id INTEGER PRIMARY KEY, ratio REAL, body BLOB, txt TEXT, preset BLOB DEFAULT x'00');
CREATE TABLE o (id INTEGER PRIMARY KEY, body BLOB);
CREATE TABLE b (id INTEGER PRIMARY KEY, x BLOB, y BLOB);
CREATE VIEW v AS SELECT id, body FROM t;
CREATE VIEW unknown AS SELECT t.id FROM t RIGHT JOIN o ON o.id = t.id;
`
	for name, c := range map[string]struct{ entry, want string }{
		"no table":     {"{column: u.body, purpose: p, key_name: k, record: [id]}", "no table or view named u"},
		"no column":    {"{column: t.nope, purpose: p, key_name: k, record: [id]}", "no column nope"},
		"not binary":   {"{column: t.txt, purpose: p, key_name: k, record: [id]}", "cannot hold a stored value"},
		"default":      {"{column: t.preset, purpose: p, key_name: k, record: [id]}", "has a default"},
		"no record":    {"{column: t.body, purpose: p, key_name: k, record: [nope]}", "no column nope to identify"},
		"float record": {"{column: t.body, purpose: p, key_name: k, record: [ratio]}", "do not identify a record"},
		"one purpose":  {"{column: t.body, purpose: p, key_name: k, record: [id]}\n    - {column: o.body, purpose: p, key_name: k, record: [id]}", "would decrypt in the other"},
		"view":         {"{column: v.body, purpose: p, key_name: k, record: [id]}", "v is a view"},
		"own record":   {"{column: b.x, purpose: p, key_name: k, record: [X]}", "record column X is encrypted itself"},
		"enc record":   {"{column: b.x, purpose: p, key_name: k, record: [y]}\n    - {column: b.y, purpose: q, key_name: k, record: [id]}", "record column y is encrypted itself"},
		"same table":   {"{column: b.x, purpose: p, key_name: k, record: [id]}\n    - {column: main.b.y, purpose: p, key_name: k, record: [id]}", "would decrypt in the other"},
		"twice":        {"{column: t.body, purpose: p, key_name: k, record: [id]}\n    - {column: main.t.body, purpose: q, key_name: k, record: [id]}", "are the same column"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := writeOfflineProject(t, map[string]string{
				"sqletch.yaml":  sqliteDollarYAML + "encryption:\n  columns:\n    - " + c.entry + "\n",
				"db/schema.sql": schema,
				"queries/q.sql": "-- name: GetT :one\n-- @param id: integer\nSELECT id FROM t WHERE id = :id;\n",
			})
			res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			off, err := NewOfflineChecker(cfg).Check(nil)
			if err != nil {
				t.Fatal(err)
			}
			for where, ds := range map[string][]diagnostics.Diagnostic{"generate": res.Diags, "editor": off.Diags[absClean(cfg.Path)]} {
				if len(ds) != 1 || ds[0].Code != diagnostics.CodeEncryptedSchema || ds[0].Span.File != cfg.Path || !strings.Contains(ds[0].Message, c.want) {
					t.Errorf("%s: want one SQLETCH139 with %q, got %+v", where, c.want, ds)
				}
			}
			if src, _ := filepath.Glob(filepath.Join(cfg.Dir, "gen", "*.go")); len(src) > 0 {
				t.Errorf("code was written: %v", src)
			}
		})
	}
}

// The hint never proposes to declare a view's column, which is refused.
func TestEncryption_ViewHint(t *testing.T) {
	files := encryptionFiles(sqliteDollarYAML, "INTEGER", "BLOB", "TEXT", true,
		[]encCase{{"ThroughView", ":many", "SELECT v.id, v.email FROM users_v AS v", encUse}})
	files["sqletch.yaml"] = strings.Replace(files["sqletch.yaml"], "  raw_queries: [Rotate]\n", "", 1)
	res, err := Run(context.Background(), writeOfflineProject(t, files), ModeGenerate, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Diags) == 0 {
		t.Fatal("accepted")
	}
	for _, d := range res.Diags {
		if strings.Contains(d.Hint, "declare") {
			t.Errorf("hint: %s", d.Hint)
		}
	}
}

// An unknown name in raw_queries is an error, and a package without an
// encrypted value in its queries has no trace of the feature.
func TestEncryption_RawQueriesAndUnusedColumns(t *testing.T) {
	cases := []encCase{{"Rotate", ":execrows", "UPDATE users SET email = :new WHERE id = :id AND email = :old", ""}}
	files := encryptionFiles(sqliteDollarYAML, "INTEGER", "BLOB", "TEXT", true, cases)
	cfg := writeOfflineProject(t, files)
	res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
	if err != nil || len(res.Diags) != 0 {
		t.Fatalf("%v %+v", err, res.Diags)
	}
	if _, err := os.Stat(filepath.Join(cfg.Dir, "gen", "encryption.gen.go")); err == nil {
		t.Error("encryption.gen.go for a package that encrypts nothing")
	}
	gen, err := os.ReadDir(filepath.Join(cfg.Dir, "gen"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range gen {
		b, err := os.ReadFile(filepath.Join(cfg.Dir, "gen", f.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.ToLower(string(b)), "cipher") {
			t.Errorf("%s mentions a cipher", f.Name())
		}
	}

	files["sqletch.yaml"] = strings.Replace(files["sqletch.yaml"], "[Rotate]", "[Rotate, Rotat]", 1)
	res, err = Run(context.Background(), writeOfflineProject(t, files), ModeGenerate, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodeConfigInvalid || !strings.Contains(res.Diags[0].Message, `"Rotat"`) {
		t.Errorf("want one SQLETCH301 for Rotat, got %+v", res.Diags)
	}
}

// A policy's parameter identifies the record as a hand-written one does.
func TestEncryption_PolicyParameterAsRecord(t *testing.T) {
	cases := []encCase{
		{"Get", ":one", "SELECT u.id, u.email FROM users AS u WHERE u.id = :id", ""},
		{"Set", ":execrows", "UPDATE users SET email = :email WHERE id = :id", ""},
	}
	files := encryptionFiles(sqliteDollarYAML, "INTEGER", "BLOB", "TEXT", true, cases)
	files["sqletch.yaml"] = strings.Replace(files["sqletch.yaml"], "  raw_queries: [Rotate]\n", "", 1) +
		"policies:\n  - name: tenant\n    tables: [users]\n    predicate: \"{}.tenant_id = :tenant_id\"\n    param:\n      name: tenant_id\n      type: integer\n"
	buildGenerated(t, writeOfflineProject(t, files))
}

// A write to rowid is refused only where it changes the record: not when a
// column has the name, and not when the key is no alias of the rowid.
func TestEncryption_RowidNames(t *testing.T) {
	for name, c := range map[string]struct {
		table, set string
		refused    bool
	}{
		"alias":               {"(id INTEGER PRIMARY KEY, v BLOB)", "rowid", true},
		"table constraint":    {"(id INTEGER, v BLOB, PRIMARY KEY (id))", "rowid", true},
		"declared column":     {"(id INTEGER PRIMARY KEY, rowid INTEGER, v BLOB)", "rowid", false},
		"other name":          {"(id INTEGER PRIMARY KEY, rowid INTEGER, v BLOB)", "oid", true},
		"descending key":      {"(id INTEGER PRIMARY KEY DESC, v BLOB)", "rowid", false},
		"int key":             {"(id INT PRIMARY KEY, v BLOB)", "rowid", false},
		"text key":            {"(id TEXT PRIMARY KEY, v BLOB)", "rowid", false},
		"without rowid":       {"(id INTEGER PRIMARY KEY, n INTEGER, v BLOB) WITHOUT ROWID", "n", false},
		"without rowid, name": {"(id INTEGER PRIMARY KEY, rowid INTEGER, v BLOB) WITHOUT ROWID", "rowid", false},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := Run(context.Background(), writeOfflineProject(t, map[string]string{
				"sqletch.yaml":  sqliteDollarYAML + "encryption:\n  columns:\n    - {column: t.v, purpose: p, key_name: k, record: [id]}\n",
				"db/schema.sql": "CREATE TABLE t " + c.table + ";\n",
				"queries/q.sql": "-- name: Move :exec\n-- @param to: integer\nUPDATE t SET " + c.set + " = :to;\n",
			}), ModeGenerate, RunOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !c.refused && len(res.Diags) != 0 || c.refused && (len(res.Diags) != 1 || res.Diags[0].Code != encRecord) {
				t.Errorf("refused should be %v, got %+v", c.refused, res.Diags)
			}
		})
	}
}

// A record column that can be NULL: an SQLite TEXT primary key is.
func TestEncryption_NullableRecord(t *testing.T) {
	buildGenerated(t, writeOfflineProject(t, map[string]string{
		"sqletch.yaml":  sqliteDollarYAML + "encryption:\n  columns:\n    - {column: t.v, purpose: p, key_name: k, record: [id, n]}\n",
		"db/schema.sql": "CREATE TABLE t (id TEXT PRIMARY KEY, n INTEGER, v BLOB);\n",
		"queries/q.sql": "-- name: Add :exec\n-- @param id: text\n-- @param n: integer\n-- @param v: blob\nINSERT INTO t (id, n, v) VALUES (:id, :n, :v);\n\n" +
			"-- name: List :many\nSELECT v, n, id FROM t;\n",
	}))
}

// MySQL stores the next value for an inserted 0 in an AUTO_INCREMENT column
// only, so only there is 0 no record value.
func TestEncryption_MySQLInsertedZero(t *testing.T) {
	for column, want := range map[string]string{
		"id BIGINT AUTO_INCREMENT PRIMARY KEY":     `runtime.RecordInsertedInt("id"`,
		"id BIGINT NOT NULL DEFAULT 0 PRIMARY KEY": `runtime.RecordInt("id"`,
		"id BIGINT PRIMARY KEY":                    `runtime.RecordInt("id"`,
	} {
		cfg := writeOfflineProject(t, map[string]string{
			"sqletch.yaml":  mysqlNativeYAML + "encryption:\n  columns:\n    - {column: t.v, purpose: p, key_name: k, record: [id]}\n",
			"db/schema.sql": "CREATE TABLE t (" + column + ", v VARBINARY(100));\n",
			"queries/q.sql": "-- name: Add :exec\n-- @param id: bigint\n-- @param v: varbinary\nINSERT INTO t (id, v) VALUES (:id, :v);\n",
		})
		res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
		if err != nil || len(res.Diags) != 0 {
			t.Fatalf("%s: %v %+v", column, err, res.Diags)
		}
		var src []byte
		files, _ := filepath.Glob(filepath.Join(cfg.Dir, "gen", "*.go"))
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			src = append(src, b...)
		}
		if !bytes.Contains(src, []byte(want)) {
			t.Errorf("%s: no %s in the generated code", column, want)
		}
	}
}

// A committed catalog that predates the record of shared rows cannot be
// judged: check says so, generate takes the snapshot again.
func TestEncryption_OldCatalog(t *testing.T) {
	cases := []encCase{{"Get", ":one", "SELECT id, tenant_id, email FROM users WHERE id = :id", ""}}
	files := encryptionFiles(sqliteDollarYAML, "INTEGER", "BLOB", "TEXT", true, cases)
	files["sqletch.yaml"] = strings.Replace(files["sqletch.yaml"], "  raw_queries: [Rotate]\n", "", 1)
	cfg := writeOfflineProject(t, files)
	run := func(mode Mode) []diagnostics.Diagnostic {
		res, err := Run(context.Background(), cfg, mode, RunOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return res.Diags
	}
	if ds := run(ModeGenerate); len(ds) != 0 {
		t.Fatal(ds)
	}
	path := filepath.Join(cfg.Abs(cfg.Cache.Path), "catalog.json")
	current, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old := regexp.MustCompile(`(?m)^\s*"inheritance": \d+,?\n`).ReplaceAll(current, nil)
	if bytes.Equal(old, current) {
		t.Fatal("the catalog has no inheritance record to remove")
	}
	if err := os.WriteFile(path, old, 0o644); err != nil {
		t.Fatal(err)
	}
	if ds := run(ModeCheck); len(ds) != 1 || ds[0].Code != diagnostics.CodeEncryptedSchema || !strings.Contains(ds[0].Hint, "sqletch generate") {
		t.Errorf("check: want one SQLETCH139, got %+v", ds)
	}
	if ds := run(ModeGenerate); len(ds) != 0 {
		t.Errorf("generate: %+v", ds)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, current) {
		t.Error("generate kept the old catalog")
	}
}

// Two columns whose names give one field of Ciphers.
func TestEncryption_CipherNameCollision(t *testing.T) {
	cfg := writeOfflineProject(t, map[string]string{
		"sqletch.yaml": sqliteDollarYAML + "encryption:\n  columns:\n    - {column: a.b_c, purpose: p, key_name: k, record: [id]}\n" +
			"    - {column: a_b.c, purpose: q, key_name: k, record: [id]}\n",
		"db/schema.sql": "CREATE TABLE a (id INTEGER PRIMARY KEY, b_c BLOB);\nCREATE TABLE a_b (id INTEGER PRIMARY KEY, c BLOB);\n",
		"queries/q.sql": "-- name: One :many\nSELECT id, b_c FROM a;\n\n-- name: Two :many\nSELECT id, c FROM a_b;\n",
	})
	res, err := Run(context.Background(), cfg, ModeGenerate, RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Diags) != 1 || res.Diags[0].Code != diagnostics.CodeNameCollision || !strings.Contains(res.Diags[0].Message, "ABC") {
		t.Errorf("want one SQLETCH310 for ABC, got %+v", res.Diags)
	}
}
