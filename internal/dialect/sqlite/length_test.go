package sqlite

import (
	"errors"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/dialect"
)

func TestFrontend_LengthLimit(t *testing.T) {
	sql := func(n int) string { return "SELECT '" + strings.Repeat("x", n-9) + "'" }
	if _, err := (Frontend{}).Parse(sql(maxSQLBytes)); err != nil {
		t.Errorf("%d bytes: %v", maxSQLBytes, err)
	}
	var pe *dialect.ParseError
	if _, err := (Frontend{}).Parse(sql(maxSQLBytes + 1)); !errors.As(err, &pe) || !strings.Contains(pe.Msg, "longer than 500000 bytes") {
		t.Errorf("%d bytes: want the length refused, got %v", maxSQLBytes+1, err)
	}
}
