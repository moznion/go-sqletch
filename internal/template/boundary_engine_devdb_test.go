//go:build devdb

package template_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/template"
)

// The server and the parser each have a say: behind a dot (`t.x'41'`)
// only the parser reads a literal, and sqletch would then check another
// statement than the server runs.
func TestScan_LiteralPrefixAcrossAConstruct_MySQLServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{DSN: os.Getenv("SQLETCH_TEST_MYSQL_DSN")})
	if err != nil {
		t.Fatalf("acquire MySQL: %v", err)
	}
	defer cleanup()
	checkLiteralPrefixes(t, mysql.Profile{}, func(expr string) string {
		res, err := conn.Execute(engineQuery(expr))
		if err != nil {
			return "refused"
		}
		defer res.Close()
		v, err := res.GetString(0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("server %q, parser %s", v, tidbReading(expr))
	})
}

// What may follow a number, a name and a `?` is the server's lexer's to
// say. Each text is prepared without the `~`, as a shape could
// compose it, and with a blank there.
func TestScan_TouchingTexts_MySQLServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{DSN: os.Getenv("SQLETCH_TEST_MYSQL_DSN")})
	if err != nil {
		t.Fatalf("acquire MySQL: %v", err)
	}
	defer cleanup()
	prepare := func(expr string) string {
		stmt, err := conn.Prepare("SELECT " + expr + " FROM (SELECT 3 AS x, 5 AS `1`, 6 AS `5`) AS d")
		if err != nil {
			return "refused"
		}
		defer func() { _ = stmt.Close() }()
		args := make([]any, stmt.ParamNum())
		for i := range args {
			args[i] = 1
		}
		res, err := stmt.Execute(args...)
		if err != nil {
			return err.Error()
		}
		defer res.Close()
		v, err := res.GetString(0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%d parameters, %q", len(args), v)
	}
	for _, tc := range []struct {
		expr string
		same bool
	}{
		{"?~AND 1", false},
		{"?~END_", false},
		{"?~$b", false},
		{"?~_a", false},
		{"?~é", false},
		{"?~+1", true},
		{"(?)~AND 1", true},
		{"1~AND 1", false},
		{"1.~AND 1", true},
		{"1.5~AND 1", true},
		{".5~AND 1", true},
		{"1e5~AND 1", true},
		{"1e+5~AND 1", true},
		{"1.5e5~AND 1", true},
		{"1.5~_a", true},
		{"1.5~$b", true},
		{"CASE WHEN 1 THEN 1.5~END", false},
		{"CASE WHEN 1 THEN 1.~END", false},
		{"CASE WHEN 1 THEN 1e5~END", true},
		{"d.1~AND 1", false},
		{"d.x~AND 1", false},
		{"d~.x", true},
		{"d~.5", false},
		{"1e~+5", false},
	} {
		direct, apart := prepare(strings.Replace(tc.expr, "~", "", 1)), prepare(strings.Replace(tc.expr, "~", " ", 1))
		if (direct == apart) != tc.same {
			t.Errorf("%s: the server makes %s of it directly and %s with a blank; want the same: %v", tc.expr, direct, apart, tc.same)
		}
		left, right, _ := strings.Cut(strings.Replace(tc.expr, "?", ":p", 1), "~")
		joined := template.Joins(mysql.Profile{}, left, right)
		if joined == tc.same {
			t.Errorf("%s: refused = %v, but the server reads both texts the same: %v", tc.expr, joined, tc.same)
		}
	}
}
