package cli

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/moznion/go-sqletch/internal/config"
	"github.com/moznion/go-sqletch/internal/devdb"
	"github.com/moznion/go-sqletch/internal/diagnostics"
)

// A MySQL dev database session with a parse-changing sql_mode is a
// coded refusal against the config file (SQLETCH206), not an
// environment error.
func TestAcquireDiag_SQLMode(t *testing.T) {
	cfg := config.Config{Path: "/p/sqletch.yaml"}
	err := fmt.Errorf("acquire: %w", &devdb.SQLModeError{Modes: []string{"ANSI_QUOTES", "PIPES_AS_CONCAT"}})
	d, ok := acquireDiag(cfg, err)
	if !ok {
		t.Fatal("a SQLModeError must map to a diagnostic")
	}
	if d.Code != diagnostics.CodeDevSQLMode || d.Severity != diagnostics.Error {
		t.Errorf("code/severity = %s/%v, want SQLETCH206 error", d.Code, d.Severity)
	}
	if d.Span.File != cfg.Path {
		t.Errorf("span file = %q, want the config file", d.Span.File)
	}
	for _, want := range []string{"ANSI_QUOTES, PIPES_AS_CONCAT", "default sql_mode"} {
		if !strings.Contains(d.Message, want) {
			t.Errorf("message %q must contain %q", d.Message, want)
		}
	}
	for _, want := range []string{"ANSI_QUOTES, PIPES_AS_CONCAT", "global sql_mode", "database.dsn"} {
		if !strings.Contains(d.Hint, want) {
			t.Errorf("hint %q must contain %q", d.Hint, want)
		}
	}
	if _, ok := acquireDiag(cfg, errors.New("dial tcp: refused")); ok {
		t.Error("an unrelated error is not a diagnostic")
	}
}

// A session that a schema file left in another state is a coded refusal
// too, with the way out per setting.
func TestAcquireDiag_Session(t *testing.T) {
	cfg := config.Config{Path: "/p/sqletch.yaml"}
	for setting, hint := range map[string]string{
		devdb.SessionDatabase:         "without --databases",
		"standard_conforming_strings": "sets standard_conforming_strings",
	} {
		d, ok := acquireDiag(cfg, fmt.Errorf("acquire: %w", &devdb.SessionError{Server: "S", Setting: setting, Value: "v", Want: "w", Why: "y"}))
		if !ok {
			t.Fatalf("%s: a SessionError must map to a diagnostic", setting)
		}
		if d.Code != "SQLETCH208" || d.Severity != diagnostics.Error || d.Span.File != cfg.Path {
			t.Errorf("%s: %+v, want a SQLETCH208 error at the config file", setting, d)
		}
		if !strings.Contains(d.Message, setting+` = "v"`) || !strings.Contains(d.Hint, hint) {
			t.Errorf("%s: message %q, hint %q", setting, d.Message, d.Hint)
		}
	}
}
