//go:build devdb

package e2e_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"

	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
)

// accountCase is one account of a server and the words that its warning
// holds ("" for an ordinary account: no warning).
type accountCase struct{ name, dsn, password, want string }

// runAccountCases runs the CLI with each account. The warning is one line
// per run, changes no exit code, is printed even when the schema files
// then fail, and holds no password.
func runAccountCases(t *testing.T, ctx context.Context, dialect, version string, cases []accountCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			param := "-- @param id: bigint\n"
			writeFile(t, dir, "queries/q.sql", "-- name: GetUser :one\n"+param+"SELECT u.id FROM users AS u WHERE u.id = :id;\n")
			writeFile(t, dir, "sqletch.yaml", "version: 1\ndialect: "+dialect+"\nserver_version: \""+version+"\"\ndatabase:\n  dsn: \""+tc.dsn+
				"\"\nschema:\n  files: [db/schema.sql]\ntargets:\n  - queries: [queries/*.sql]\n    output: {package: gen, path: gen}\n")
			configPath := filepath.Join(dir, "sqletch.yaml")
			opts := cli.RunOptions{AllowDestructive: true}
			for _, run := range []struct {
				name, schema string
				json         bool
				code         int
				run          func(out, errW *bytes.Buffer, json bool) int
			}{
				{"generate", "CREATE TABLE users (id bigint PRIMARY KEY);\n", false, cli.ExitOK, func(out, errW *bytes.Buffer, json bool) int {
					return cli.Generate(ctx, configPath, json, opts, out, errW)
				}},
				{"explain", "CREATE TABLE users (id bigint PRIMARY KEY);\n", false, cli.ExitOK, func(out, errW *bytes.Buffer, _ bool) int {
					return cli.Explain(ctx, configPath, nil, cli.ExplainOptions{Analyze: true, AllowDestructive: true}, out, errW)
				}},
				{"failing schema", "CREATE TABLE users (id nosuchtype);\n", true, cli.ExitEnvironment, func(out, errW *bytes.Buffer, json bool) int {
					return cli.Generate(ctx, configPath, json, opts, out, errW)
				}},
			} {
				writeFile(t, dir, "db/schema.sql", run.schema)
				var out, errW bytes.Buffer
				if code := run.run(&out, &errW, run.json); code != run.code {
					t.Fatalf("%s: exit %d, want %d\n%s%s", run.name, code, run.code, out.String(), errW.String())
				}
				if strings.Contains(out.String()+errW.String(), tc.password) {
					t.Errorf("%s: the output holds the password", run.name)
				}
				var warnings []string
				for line := range strings.Lines(errW.String()) {
					if strings.Contains(line, "the account of database.dsn") {
						warnings = append(warnings, line)
					}
				}
				if tc.want == "" {
					if len(warnings) != 0 {
						t.Errorf("%s: an ordinary account is reported: %q", run.name, warnings)
					}
					continue
				}
				if len(warnings) != 1 || !strings.Contains(warnings[0], tc.want) {
					t.Errorf("%s: warnings = %q, want one with %q", run.name, warnings, tc.want)
					continue
				}
				if !run.json {
					if !strings.Contains(warnings[0], "warning[SQLETCH204]") {
						t.Errorf("%s: %q is no SQLETCH204 warning", run.name, warnings[0])
					}
					continue
				}
				var d struct{ Code, Severity string }
				if err := json.Unmarshal([]byte(warnings[0]), &d); err != nil || d.Code != "SQLETCH204" || d.Severity != "warning" {
					t.Errorf("%s: JSON line %q: %+v, %v", run.name, warnings[0], d, err)
				}
			}
		})
	}
}

// withoutAccountWarning removes that one warning from a command's output.
// The container's own account is a superuser, so each run that names it in
// database.dsn prints the warning; a test about something else compares
// the rest.
func withoutAccountWarning(output string) string {
	var b strings.Builder
	for line := range strings.Lines(output) {
		if !strings.Contains(line, "warning[SQLETCH204]: the account of database.dsn ") {
			b.WriteString(line)
		}
	}
	return b.String()
}

func TestPowerfulAccountWarning_Postgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireDSN(ctx, devdb.Config{ServerVersion: "16"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	const password = "pw-of-the-account"
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	superPassword, _ := u.User.Password()
	cases := []accountCase{{"superuser", dsn, superPassword, "is a superuser"}}
	for _, r := range []struct{ name, grant, want string }{
		{"plain", "", ""},
		{"writer", "GRANT pg_write_server_files TO writer WITH INHERIT FALSE", "pg_write_server_files"},
		// The superuser attribute is not inherited: SET ROLE takes it.
		{"switcher", "CREATE ROLE boss SUPERUSER; CREATE ROLE mid; GRANT boss TO mid; GRANT mid TO switcher", "is a member of a superuser role"},
		{"runner", "CREATE ROLE ops; GRANT pg_execute_server_program TO ops; GRANT ops TO runner", "pg_execute_server_program"},
	} {
		for _, stmt := range []string{"CREATE ROLE " + r.name + " LOGIN PASSWORD '" + password + "'", r.grant, "CREATE DATABASE db_" + r.name + " OWNER " + r.name} {
			if _, err := conn.Exec(ctx, stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		v := *u
		v.User, v.Path = url.UserPassword(r.name, password), "/db_"+r.name
		cases = append(cases, accountCase{r.name, v.String(), password, r.want})
	}
	runAccountCases(t, ctx, "postgres", "16", cases)
}

func TestPowerfulAccountWarning_MySQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireMySQLDSN(ctx, devdb.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	parsed, err := sqldriver.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	as := func(user, password string) string {
		c := parsed.Clone()
		c.User, c.Passwd = user, password
		return c.FormatDSN()
	}
	root, err := sql.Open("mysql", as("root", parsed.Passwd)) // the image gives root the same password
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	const password = "pw-of-the-account"
	cases := []accountCase{
		{"own database", dsn, parsed.Passwd, ""},
		{"root", as("root", parsed.Passwd), parsed.Passwd, "has global privileges"},
	}
	for _, r := range []struct{ name, grant, want string }{
		{"elsewhere", "GRANT SELECT ON mysql.user TO elsewhere", "has rights on other databases"},
		{"inactive", "GRANT elsewhere TO inactive", "has rights on other databases"}, // a role that no session activates
	} {
		for _, stmt := range []string{"CREATE USER " + r.name + " IDENTIFIED BY '" + password + "'", "GRANT ALL ON sqletch.* TO " + r.name, r.grant} {
			if _, err := root.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		cases = append(cases, accountCase{r.name, as(r.name, password), password, r.want})
	}
	runAccountCases(t, ctx, "mysql", "8.4", cases)

	// A mandatory role is granted to every account, and SHOW GRANTS FOR
	// does not list it. One that does not exist changes nothing. Last: it
	// changes the server.
	for _, stmt := range []string{"CREATE ROLE must", "GRANT SELECT ON mysql.user TO must", "SET GLOBAL mandatory_roles = 'must,no_such_role'"} {
		if _, err := root.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	runAccountCases(t, ctx, "mysql", "8.4", []accountCase{{"mandatory role", dsn, parsed.Passwd, "has rights on other databases"}})
}
