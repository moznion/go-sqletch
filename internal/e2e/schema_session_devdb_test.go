//go:build devdb

package e2e_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"

	"github.com/moznion/go-sqletch/internal/cli"
	"github.com/moznion/go-sqletch/internal/devdb"
)

// sessionCase is what a schema file does to the session that then
// describes the queries, and the setting the refusal names ("" when the
// file must work).
type sessionCase struct{ name, schema, want string }

// nextFile divides a case's schema into files: PostgreSQL runs DISCARD ALL
// only alone.
const nextFile = "\n-- next file\n"

// runSessionCases runs generate and explain --analyze per case. A refusal
// is one SQLETCH208 (SQLETCH206 for sql_mode) at the config file, and
// nothing is written.
func runSessionCases(t *testing.T, ctx context.Context, dialect, version, dsn string, cases []sessionCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for i, file := range strings.Split(tc.schema, nextFile) {
				writeFile(t, dir, fmt.Sprintf("db/%d.sql", i), file)
			}
			// Names beyond ASCII, which are written and read right only in a
			// session that takes and returns UTF-8.
			quote := "`"
			if dialect == "postgres" {
				quote = `"`
			}
			writeFile(t, dir, "queries/q.sql", "-- name: GetUser :one\n-- @param id: bigint\nSELECT u.id AS "+quote+"é"+quote+", u.id AS ü FROM users AS u WHERE u.id = :id;\n")
			writeFile(t, dir, "sqletch.yaml", "version: 1\ndialect: "+dialect+"\nserver_version: \""+version+"\"\ndatabase:\n  dsn: \""+dsn+
				"\"\nschema:\n  files: [db/*.sql]\ntargets:\n  - queries: [queries/*.sql]\n    output: {package: gen, path: gen}\n")
			configPath := filepath.Join(dir, "sqletch.yaml")
			var out, errW bytes.Buffer
			code := cli.Generate(ctx, configPath, true, cli.RunOptions{AllowDestructive: true}, &out, &errW)
			if tc.want == "" {
				if code != cli.ExitOK {
					t.Fatalf("exit %d, want %d\n%s%s", code, cli.ExitOK, out.String(), errW.String())
				}
				// What the session left does not change what is recorded.
				catalog, err := os.ReadFile(filepath.Join(dir, ".sqletch", "cache", "catalog.json"))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Contains(catalog, []byte(`"users"`)) || !bytes.Contains(catalog, []byte(`"id"`)) {
					t.Errorf("the catalog does not name the table and its column:\n%s", catalog)
				}
				if strings.Contains(tc.schema, "`é`") && !bytes.Contains(catalog, []byte(`"é"`)) {
					t.Errorf("the catalog does not name the column é:\n%s", catalog)
				}
				entry, err := os.ReadFile(filepath.Join(dir, ".sqletch", "cache", "oracle", "gen", "GetUser", "maximal.json"))
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Contains(entry, []byte(`"é"`)) || !bytes.Contains(entry, []byte(`"ü"`)) {
					t.Errorf("the entry does not name the result columns é and ü:\n%s", entry)
				}
				return
			}
			diagCode := "SQLETCH208"
			if tc.want == "sql_mode" {
				diagCode = "SQLETCH206"
			}
			if code != cli.ExitDiagnostics {
				t.Fatalf("exit %d, want %d\n%s%s", code, cli.ExitDiagnostics, out.String(), errW.String())
			}
			found := 0
			for line := range strings.Lines(errW.String()) {
				var d struct{ Code, Severity, File, Message, Hint string }
				if err := json.Unmarshal([]byte(line), &d); err != nil {
					t.Fatalf("%q: %v", line, err)
				}
				if d.Severity != "error" {
					continue
				}
				found++
				if d.Code != diagCode || d.File != configPath || !strings.Contains(d.Message, tc.want+" ") {
					t.Errorf("diagnostic %+v, want %s at the config file naming %s", d, diagCode, tc.want)
				}
			}
			if found != 1 {
				t.Errorf("%d errors, want 1:\n%s", found, errW.String())
			}
			for _, p := range []string{".sqletch", "gen"} {
				if _, err := os.Stat(filepath.Join(dir, p)); err == nil {
					t.Errorf("%s was written", p)
				}
			}
			// explain --analyze acquires the database on its own path.
			out.Reset()
			errW.Reset()
			code = cli.Explain(ctx, configPath, nil, cli.ExplainOptions{Analyze: true, AllowDestructive: true}, &out, &errW)
			if code != cli.ExitDiagnostics || !strings.Contains(errW.String(), diagCode) {
				t.Errorf("explain --analyze: exit %d\n%s%s", code, out.String(), errW.String())
			}
		})
	}
}

// The test starts its own container: some cases give a database defaults
// of its own or create one.
func TestSchemaFileSession_Postgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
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
	defer func() { _ = conn.Close(context.Background()) }()

	// Why these settings: the server answers the same bytes differently.
	t.Run("what the settings change", func(t *testing.T) {
		for _, tc := range []struct{ setting, value, stmt, base, changed string }{
			{"standard_conforming_strings", "off", `SELECT length('a\nb')`, "4", "3"},
			// The string ends at another quote: two columns or one.
			{"standard_conforming_strings", "off", `SELECT 'x\' AS a, ' AS b --'`, `x\| AS b --`, "x' AS a, "},
			{"transform_null_equals", "on", `SELECT count(*) FROM (VALUES (NULL::int)) AS v(x) WHERE x = NULL`, "0", "1"},
			{"client_encoding", "LATIN1", `SELECT length('é')`, "1", "2"},
			// Two that are not listed: an error, and a statement read the same.
			{"backslash_quote", "off", `SELECT E'a\'b'`, "a'b", "error"},
			{"search_path", "", `SELECT 1 = NULL`, "", ""},
		} {
			ask := func() string {
				r, err := conn.PgConn().Exec(ctx, tc.stmt).ReadAll()
				if err != nil {
					return "error"
				}
				var cols []string
				for _, v := range r[0].Rows[0] {
					cols = append(cols, string(v))
				}
				return strings.Join(cols, "|")
			}
			if got := ask(); got != tc.base {
				t.Errorf("%s by default: %q, want %q", tc.stmt, got, tc.base)
			}
			if _, err := conn.Exec(ctx, fmt.Sprintf("SET %s = '%s'", tc.setting, tc.value)); err != nil {
				t.Fatal(err)
			}
			if got := ask(); got != tc.changed {
				t.Errorf("%s with %s = %s: %q, want %q", tc.stmt, tc.setting, tc.value, got, tc.changed)
			}
			if _, err := conn.Exec(ctx, "RESET "+tc.setting); err != nil {
				t.Fatal(err)
			}
		}
	})

	const table = "CREATE TABLE public.users (id bigint PRIMARY KEY);\n"
	runSessionCases(t, ctx, "postgres", "16", dsn, []sessionCase{
		{"backslash escapes", "SET standard_conforming_strings = off;\n" + table, "standard_conforming_strings"},
		{"x = NULL", table + "SET transform_null_equals = on;\n", "transform_null_equals"},
		{"another encoding", "SET client_encoding = 'LATIN1';\n" + table, "client_encoding"},
		{"set by a function", table + "DO $$ BEGIN PERFORM set_config('standard_conforming_strings', 'off', false); END $$;\n", "standard_conforming_strings"},
		{"set and put back", "SET standard_conforming_strings = off;\n" + table + "RESET standard_conforming_strings;\n", ""},
		// Both remove the prepared statements of the session, which is no
		// setting. DISCARD ALL runs alone only.
		{"DEALLOCATE ALL", table + "DEALLOCATE ALL;\n", ""},
		{"DISCARD ALL", table + nextFile + "DISCARD ALL;\n", ""},
		// The head of a pg_dump file. The query names no schema, so the
		// path is put back.
		{"pg_dump", "SET statement_timeout = 0;\nSET client_encoding = 'UTF8';\nSET standard_conforming_strings = on;\n" +
			"SELECT pg_catalog.set_config('search_path', '', false);\nSET check_function_bodies = false;\nSET xmloption = content;\n" + table + "RESET search_path;\n", ""},
	})

	t.Run("a default of the database is refused before the reset", func(t *testing.T) {
		for _, stmt := range []string{
			"DROP TABLE IF EXISTS users", "CREATE TABLE users (id bigint)", "INSERT INTO users VALUES (7)",
			"ALTER DATABASE sqletch SET standard_conforming_strings = off",
		} {
			if _, err := conn.Exec(ctx, stmt); err != nil {
				t.Fatal(err)
			}
		}
		runSessionCases(t, ctx, "postgres", "16", dsn, []sessionCase{{"refused", table, "standard_conforming_strings"}})
		var id int
		if err := conn.QueryRow(ctx, "SELECT id FROM users").Scan(&id); err != nil || id != 7 {
			t.Errorf("the refusal came after the reset: id %d, %v", id, err)
		}
	})

	// A session starts in the encoding of its database.
	for _, encoding := range []string{"LATIN1", "SQL_ASCII"} {
		t.Run("database in "+encoding, func(t *testing.T) {
			name := "enc_" + strings.ToLower(encoding)
			if _, err := conn.Exec(ctx, "CREATE DATABASE "+name+" ENCODING '"+encoding+"' LC_COLLATE 'C' LC_CTYPE 'C' TEMPLATE template0"); err != nil {
				t.Fatal(err)
			}
			own := strings.Replace(dsn, "/sqletch?", "/"+name+"?", 1)
			runSessionCases(t, ctx, "postgres", "16", own, []sessionCase{
				{"its own", table, ""},
				{"UTF8", "SET client_encoding = 'UTF8';\n" + table, ""},
				{"a third one", "SET client_encoding = 'MULE_INTERNAL';\n" + table, "client_encoding"},
			})
		})
	}
}

// The test starts its own container: the cases name its database.
func TestSchemaFileSession_MySQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	dsn, cleanup, err := devdb.AcquireMySQLDSN(ctx, devdb.Config{ServerVersion: "8.4"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	// Every character set of the server judges the list: with those a
	// client can use, a statement is read differently exactly where a
	// schema file that leaves the session in it is refused.
	t.Run("client character sets", func(t *testing.T) {
		db, err := sql.Open("mysql", dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		rows, err := conn.QueryContext(ctx, "SELECT CHARACTER_SET_NAME FROM information_schema.CHARACTER_SETS ORDER BY 1")
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			names = append(names, n)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		var differs []string
		usable := 0
		for _, name := range names {
			if _, err := conn.ExecContext(ctx, "SET character_set_client = "+name); err != nil {
				continue // ucs2, utf16, utf16le, utf32: no client set
			}
			usable++
			for lead := 0x80; lead <= 0xff; lead++ {
				// The backslash escapes the quote, the string runs to the
				// last one and the row is not returned, unless the
				// backslash belongs to the character before it.
				var n int
				err := conn.QueryRowContext(ctx, "SELECT 1 FROM DUAL WHERE '"+string([]byte{byte(lead)})+`\' OR 1=1 -- '`).Scan(&n)
				if err == nil {
					differs = append(differs, name)
					break
				}
			}
		}
		if want := []string{"big5", "cp932", "gb18030", "gbk", "sjis"}; !slices.Equal(differs, want) {
			t.Errorf("character sets with another reading: %v, want %v (the list of devdb.checkMySQLSession)", differs, want)
		}
		if usable < 30 {
			t.Errorf("only %d of %d character sets were tried", usable, len(names))
		}
	})

	const table = "CREATE TABLE users (id BIGINT PRIMARY KEY);\n"
	const accented = "CREATE TABLE users (id BIGINT PRIMARY KEY, `é` BIGINT);\n"
	runSessionCases(t, ctx, "mysql", "8.4", dsn, []sessionCase{
		{"another database", table + "USE information_schema;\n", "DATABASE()"},
		{"big5", table + "SET NAMES big5;\n", "character_set_client"},
		{"cp932", table + "SET NAMES cp932;\n", "character_set_client"},
		{"gb18030", table + "SET NAMES gb18030;\n", "character_set_client"},
		{"gbk", table + "SET character_set_client = gbk;\n", "character_set_client"},
		{"sjis", table + "SET NAMES sjis;\n", "character_set_client"},
		// The results' character set is not how a statement is read, and it
		// hides nothing of what is.
		{"results in utf16", table + "SET character_set_results = utf16;\n", ""},
		{"results in utf16, gbk", table + "SET character_set_client = gbk;\nSET character_set_results = utf16;\n", "character_set_client"},
		{"results in utf16, sql_mode", table + "SET sql_mode = 'ANSI_QUOTES';\nSET character_set_results = utf16;\n", "sql_mode"},
		{"results in utf16, another database", table + "SET character_set_results = utf16;\nUSE information_schema;\n", "DATABASE()"},
		{"away and back", "USE information_schema;\nUSE sqletch;\nSET NAMES gbk;\nSET NAMES utf8mb4;\n" + table, ""},
		// What mysqldump and mydumper set, without the version comments
		// around it, which sqletch does not read.
		{"mysqldump", "SET @OLD_CHARACTER_SET_CLIENT=@@CHARACTER_SET_CLIENT;\nSET NAMES utf8mb4;\nSET character_set_client = utf8mb4;\n" + table +
			"SET CHARACTER_SET_CLIENT=@OLD_CHARACTER_SET_CLIENT;\n", ""},
		{"mydumper", "SET NAMES binary;\nSET FOREIGN_KEY_CHECKS=0;\n" + table, ""},
		{"a single-byte set", "SET NAMES latin1;\n" + table, ""},
		{"a single-byte set at the end", accented + "SET NAMES latin1;\n", ""},
		{"a single-byte client", accented + "SET character_set_client = latin1;\n", ""},
		{"a single-byte connection", accented + "SET character_set_connection = latin1;\n", ""},
		{"non-ASCII names, results in utf16", accented + "SET character_set_results = utf16;\n", ""},
		{"latin1, results in utf16", accented + "SET NAMES latin1;\nSET character_set_results = utf16;\n", ""},
	})
}
