//go:build devdb

package devdb

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// On a real server, the session has a TLS cipher exactly when the DSN's
// tls setting says so. The expectations are those of the container's
// server, which accepts both and has a certificate of its own, so tls=true
// must fail on it. A server of SQLETCH_TEST_MYSQL_DSN can be set up in
// another way, and a machine that names one need not have Docker, so the
// test is skipped there.
func TestAcquireMySQL_TLSOnARealServer(t *testing.T) {
	if os.Getenv("SQLETCH_TEST_MYSQL_DSN") != "" {
		t.Skip("needs the container's own server")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dsn, cleanup, err := AcquireMySQLDSN(ctx, Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	with := func(param string) string {
		if strings.Contains(dsn, "?") {
			return dsn + "&" + param
		}
		return dsn + "?" + param
	}

	for param, encrypted := range map[string]bool{
		"tls=skip-verify": true,
		"tls=preferred":   true,
		"tls=false":       false,
	} {
		t.Run(param, func(t *testing.T) {
			conn, done, err := AcquireMySQL(ctx, Config{DSN: with(param), AllowDestructive: true})
			if err != nil {
				t.Fatal(err)
			}
			defer done()
			res, err := conn.Execute("SHOW SESSION STATUS LIKE 'Ssl_cipher'")
			if err != nil {
				t.Fatal(err)
			}
			defer res.Close()
			cipher, err := res.GetString(0, 1)
			if err != nil {
				t.Fatal(err)
			}
			if (cipher != "") != encrypted {
				t.Errorf("Ssl_cipher = %q, want encrypted = %v", cipher, encrypted)
			}
		})
	}

	t.Run("tls=true", func(t *testing.T) {
		_, done, err := AcquireMySQL(ctx, Config{DSN: with("tls=true"), AllowDestructive: true})
		done()
		if err == nil || !strings.Contains(err.Error(), "certificate") {
			t.Errorf("err = %v, want the refusal of the self-signed certificate", err)
		}
	})
}
