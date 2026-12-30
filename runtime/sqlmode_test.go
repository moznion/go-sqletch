package runtime

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// fakeRow is a row source holding one sql_mode value, or failing.
type fakeRow struct {
	mode string
	err  error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	*dest[0].(*string) = r.mode
	return nil
}

// mysql84Default is @@SESSION.sql_mode of an unconfigured MySQL 8.4.
const mysql84Default = "ONLY_FULL_GROUP_BY,STRICT_TRANS_TABLES,NO_ZERO_IN_DATE,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO,NO_ENGINE_SUBSTITUTION"

func TestCheckMySQLSQLMode_Accepts(t *testing.T) {
	for _, mode := range []string{
		mysql84Default,
		"",
		// Every mode of MySQL 8.4 that leaves the parse alone.
		"ALLOW_INVALID_DATES,ERROR_FOR_DIVISION_BY_ZERO,NO_AUTO_VALUE_ON_ZERO,NO_DIR_IN_CREATE,NO_ENGINE_SUBSTITUTION,NO_UNSIGNED_SUBTRACTION,NO_ZERO_DATE,NO_ZERO_IN_DATE,ONLY_FULL_GROUP_BY,PAD_CHAR_TO_FULL_LENGTH,STRICT_ALL_TABLES,STRICT_TRANS_TABLES,TIME_TRUNCATE_FRACTIONAL",
		// What the server reports for TRADITIONAL.
		"STRICT_TRANS_TABLES,STRICT_ALL_TABLES,NO_ZERO_IN_DATE,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO,TRADITIONAL,NO_ENGINE_SUBSTITUTION",
		// Names that only contain a listed name.
		"ANSI",
		"XANSI_QUOTES",
		"ANSI_QUOTES_X",
		"NO_BACKSLASH_ESCAPES2,MY_PIPES_AS_CONCAT,HIGH_NOT_PRECEDENCE_,_IGNORE_SPACE",
		"NOT_ANSI_QUOTES,STRICT_TRANS_TABLES",
	} {
		if err := CheckMySQLSQLMode(fakeRow{mode: mode}); err != nil {
			t.Errorf("sql_mode %q: unexpected refusal %v", mode, err)
		}
		if got := MySQLParseModesIn(mode); len(got) != 0 {
			t.Errorf("sql_mode value %q: unexpected modes %v", mode, got)
		}
	}
}

func TestCheckMySQLSQLMode_RefusesEachListedMode(t *testing.T) {
	want := []string{"ANSI_QUOTES", "NO_BACKSLASH_ESCAPES", "PIPES_AS_CONCAT", "HIGH_NOT_PRECEDENCE", "IGNORE_SPACE", "REAL_AS_FLOAT"}
	if got := MySQLParseModes(); !slices.Equal(got, want) {
		t.Fatalf("MySQLParseModes() = %v, want %v", got, want)
	}
	for _, m := range want {
		for _, mode := range []string{m, mysql84Default + "," + m, m + "," + mysql84Default, "NO_ZERO_DATE," + m + ",ONLY_FULL_GROUP_BY"} {
			err := CheckMySQLSQLMode(fakeRow{mode: mode})
			if !errors.Is(err, ErrMySQLSQLMode) {
				t.Errorf("sql_mode %q: err = %v, want ErrMySQLSQLMode", mode, err)
				continue
			}
			if got, want := err.Error(), ErrMySQLSQLMode.Error()+": "+m; got != want {
				t.Errorf("sql_mode %q: message %q, want %q", mode, got, want)
			}
		}
	}
}

// The server reports the combination mode ANSI together with its
// members; the members are what the check names, in the list's order.
func TestCheckMySQLSQLMode_ANSICombination(t *testing.T) {
	err := CheckMySQLSQLMode(fakeRow{mode: "REAL_AS_FLOAT,PIPES_AS_CONCAT,ANSI_QUOTES,IGNORE_SPACE,ONLY_FULL_GROUP_BY,ANSI"})
	if !errors.Is(err, ErrMySQLSQLMode) {
		t.Fatalf("err = %v, want ErrMySQLSQLMode", err)
	}
	if !strings.HasSuffix(err.Error(), ": ANSI_QUOTES, PIPES_AS_CONCAT, IGNORE_SPACE, REAL_AS_FLOAT") {
		t.Errorf("message %q must name the four listed members in list order", err)
	}
}

func TestCheckMySQLSQLMode_ScanErrorUnchanged(t *testing.T) {
	boom := errors.New("boom")
	err := CheckMySQLSQLMode(fakeRow{err: boom})
	if err != boom {
		t.Errorf("err = %v, want the scan error itself", err)
	}
	if errors.Is(err, ErrMySQLSQLMode) {
		t.Error("a scan error is not a sql_mode refusal")
	}
}

func TestMySQLParseModes_ReturnsACopy(t *testing.T) {
	MySQLParseModes()[0] = "X"
	if got := MySQLParseModesIn("ANSI_QUOTES"); !slices.Equal(got, []string{"ANSI_QUOTES"}) {
		t.Error("mutating the returned slice changed the list")
	}
}
