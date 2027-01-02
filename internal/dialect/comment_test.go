package dialect_test

import (
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
	"github.com/moznion/go-sqletch/internal/dialect/mysql"
	"github.com/moznion/go-sqletch/internal/dialect/postgres"
)

func TestCloseLineComment(t *testing.T) {
	for _, tc := range []struct {
		profile dialect.LexerProfile
		in      string
		closed  bool
	}{
		{postgres.Profile{}, "a = 1", false},
		{postgres.Profile{}, "a = 1 -- x", true},
		{postgres.Profile{}, "a = 1 --", true},
		{postgres.Profile{}, "a = 1 /* -- x */", false},
		{postgres.Profile{}, "a = '-- x'", false},
		{postgres.Profile{}, "a = 1 -- x\n AND b", false},
		{postgres.Profile{}, "a = 1 -- x\n", false},
		{postgres.Profile{}, "a = 1 -- x\r\n  ", false},
		{postgres.Profile{}, "a = 1 -- x  ", true},
		{postgres.Profile{}, "", false},
		{postgres.Profile{}, "a # b", false},
		{mysql.Profile{}, "a = 1 # x", true},
	} {
		want := tc.in
		if tc.closed {
			want += "\n"
		}
		if got := dialect.CloseLineComment(tc.profile, tc.in); got != want {
			t.Errorf("CloseLineComment(%q) = %q, want %q", tc.in, got, want)
		}
	}
}
