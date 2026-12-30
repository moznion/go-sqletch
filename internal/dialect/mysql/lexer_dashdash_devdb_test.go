//go:build devdb

package mysql_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
)

// Whether two dashes after an operator open a comment is a claim about
// the server, so the server is asked: it prepares each statement and
// reports how many placeholders it saw. A `?` inside a comment is none.
// The profile must count the same, or a query binds an argument the
// server has no slot for.
func TestMySQLLexer_DashDashAfterOperatorMatchesServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	conn, cleanup, err := devdb.AcquireMySQL(ctx, devdb.Config{
		DSN: os.Getenv("SQLETCH_TEST_MYSQL_DSN"),
	})
	if err != nil {
		t.Fatalf("acquire MySQL: %v", err)
	}
	defer cleanup()

	serverParams := func(t *testing.T, sql string) int {
		t.Helper()
		stmt, err := conn.Prepare(sql)
		if err != nil {
			t.Fatalf("the server refuses %q: %v", sql, err)
		}
		defer func() { _ = stmt.Close() }()
		return stmt.ParamNum()
	}
	profileParams := func(t *testing.T, sql string) int {
		t.Helper()
		n, pos := 0, 0
		for {
			tok, err := mysql.Profile{}.NextToken([]byte(sql), pos)
			if err != nil {
				t.Fatalf("the profile refuses %q: %v", sql, err)
			}
			if tok.Kind == dialect.KindEOF {
				return n
			}
			if tok.Kind == dialect.KindPositionalParam {
				n++
			}
			pos = tok.End
		}
	}

	// After LF the comment is empty and the `?` on the next line is live;
	// after every other byte the `?` is comment text.
	for _, tc := range []struct {
		b    byte
		want int
	}{{'\t', 0}, {'\n', 1}, {'\v', 0}, {'\f', 0}, {'\r', 0}, {' ', 0}} {
		for _, run := range []string{"+", "-", "=-"} {
			t.Run(fmt.Sprintf("%s--0x%02X", run, tc.b), func(t *testing.T) {
				sql := "SELECT 1" + run + "--" + string([]byte{tc.b}) + "?\n+0"
				server := serverParams(t, sql)
				if server != tc.want {
					t.Errorf("the server sees %d placeholders in %q, want %d", server, sql, tc.want)
				}
				if got := profileParams(t, sql); got != server {
					t.Errorf("the profile sees %d placeholders in %q, the server %d", got, sql, server)
				}
			})
		}
	}

	// Double negation: no comment, the placeholder is live on both sides.
	t.Run("negation", func(t *testing.T) {
		sql := "SELECT 1+--?\n+0"
		server := serverParams(t, sql)
		if server != 1 {
			t.Errorf("the server sees %d placeholders in %q, want 1", server, sql)
		}
		if got := profileParams(t, sql); got != server {
			t.Errorf("the profile sees %d placeholders in %q, the server %d", got, sql, server)
		}
	})

	// The bytes the profile refuses after an operator are a comment to the
	// server: reading them as an operator run would count a placeholder
	// the server does not see.
	for _, b := range []byte{0x01, 0x1F, 0x7F} {
		t.Run(fmt.Sprintf("refused 0x%02X", b), func(t *testing.T) {
			sql := "SELECT 1+--" + string([]byte{b}) + "?\n+0"
			if server := serverParams(t, sql); server != 0 {
				t.Errorf("the server sees %d placeholders in %q, want 0", server, sql)
			}
		})
	}
}
