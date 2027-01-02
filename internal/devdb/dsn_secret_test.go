package devdb

import (
	"context"
	"strings"
	"testing"
)

// An error about database.dsn reaches the terminal and CI logs, and the
// DSN may hold a password. No spelling of a DSN that fails to parse, or
// is refused, puts a part of it there.
func TestAcquire_DSNErrorHoldsNoSecret(t *testing.T) {
	const secret = "tr0ub4dor"
	acquire := map[string]func(dsn string) error{
		"postgres": func(dsn string) error {
			_, cleanup, err := Acquire(context.Background(), Config{DSN: dsn, AllowDestructive: true})
			cleanup()
			return err
		},
		"mysql": func(dsn string) error {
			_, cleanup, err := AcquireMySQL(context.Background(), Config{DSN: dsn, AllowDestructive: true})
			cleanup()
			return err
		},
	}
	for _, tc := range []struct{ dialect, dsn string }{
		{"mysql", "root:" + secret + "/dev"},                                 // no @tcp(host): the network name
		{"mysql", "root:" + secret + "@/dev?tls=" + secret},                  // a TLS configuration name
		{"mysql", "root:" + secret + "@tcp(127.0.0.1:1)/%zz" + secret},       // the database name
		{"mysql", "root:x@tcp(127.0.0.1:1)/dev?parseTime=" + secret},         // a parameter's value
		{"postgres", "host=127.0.0.1 password = " + secret + " sslmode=bad"}, // blanks around =
		{"postgres", `host=127.0.0.1 password='a\'` + secret + `' sslmode=bad`},
		{"postgres", "host=127.0.0.1 password=" + secret + " sslmode=bad"},
		{"postgres", "postgres://u:" + secret + "@127.0.0.1/db?sslmode=bad"},
		{"postgres", "postgres://u@127.0.0.1/db?password=" + secret + "&sslmode=bad"},
		{"postgres", "postgres://u:a:" + secret + "@h:x/db"},
		{"postgres", "host=127.0.0.1 password=two " + secret + "=words"}, // read as a key
		{"postgres", "host=127.0.0.1 password=two " + secret},
	} {
		err := acquire[tc.dialect](tc.dsn)
		if err == nil {
			t.Errorf("%s: the DSN was accepted", tc.dsn)
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the error repeats a part of the DSN: %v", tc.dsn, err)
		}
		if !strings.Contains(err.Error(), "database.dsn") {
			t.Errorf("%s: the error does not name database.dsn: %v", tc.dsn, err)
		}
	}
}
