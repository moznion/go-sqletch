package devdb

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"strings"
	"testing"
	"time"
)

// fakeMySQL is a MySQL server up to the authentication exchange. It
// records what a client sends it, split by whether the bytes crossed
// the network in clear text, and never lets a login succeed.
type fakeMySQL struct {
	addr string
	done chan fakeSession
}

type fakeSession struct {
	plain     []byte // what the client sent unencrypted
	encrypted []byte // what it sent inside TLS
	tls       bool
}

const fakeMySQLPassword = "s3cret-dev-password"

// startFakeMySQL serves `sessions` connections. cert nil: the server
// does not offer TLS. switchTo: the plugin of the authentication switch
// the server asks for.
func startFakeMySQL(t *testing.T, cert *tls.Certificate, switchTo string, sessions int) *fakeMySQL {
	t.Helper()
	return startFakeMySQLScript(t, fakeScript{cert: cert, switchTo: switchTo}, sessions)
}

// fakeScript is what the fake server does in each session.
type fakeScript struct {
	cert     *tls.Certificate
	switchTo string
	greeting string // an error sent in place of the handshake
	refusal  string // the login error's text; "" is Access denied
}

func startFakeMySQLScript(t *testing.T, script fakeScript, sessions int) *fakeMySQL {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	f := &fakeMySQL{addr: ln.Addr().String(), done: make(chan fakeSession, sessions)}
	go func() {
		for range sessions {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.done <- serveFakeMySQL(c, script)
		}
	}()
	return f
}

func (f *fakeMySQL) session(t *testing.T) fakeSession {
	t.Helper()
	select {
	case s := <-f.done:
		return s
	case <-time.After(15 * time.Second):
		t.Fatal("the fake server saw no complete session")
		return fakeSession{}
	}
}

func serveFakeMySQL(c net.Conn, script fakeScript) (s fakeSession) {
	cert, switchTo := script.cert, script.switchTo
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if script.greeting != "" {
		_ = writeFakePacket(c, 0, []byte("\xff\x10\x04"+script.greeting))
		_, _ = io.Copy(io.Discard, c)
		return s
	}

	// PROTOCOL_41 | SECURE_CONNECTION | CONNECT_WITH_DB, PLUGIN_AUTH.
	lower, upper := uint16(0x0200|0x8000|0x0008), uint16(0x0008)
	if cert != nil {
		lower |= 0x0800 // SSL
	}
	hs := []byte{10}
	hs = append(hs, "8.4.0\x00"...)
	hs = append(hs, 1, 0, 0, 0)
	hs = append(hs, "abcdefgh\x00"...)
	hs = append(hs, byte(lower), byte(lower>>8), 255, 2, 0, byte(upper), byte(upper>>8), 21)
	hs = append(hs, make([]byte, 10)...)
	hs = append(hs, "ijklmnopqrst\x00"...)
	hs = append(hs, "mysql_native_password\x00"...)
	if err := writeFakePacket(c, 0, hs); err != nil {
		return s
	}

	conn, sink := c, &s.plain
	seq, login, err := readFakePacket(conn, sink)
	if err != nil {
		return s
	}
	if len(login) == 32 && login[1]&0x08 != 0 { // an SSLRequest
		tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{*cert}})
		if err := tc.Handshake(); err != nil {
			return s
		}
		s.tls = true
		conn, sink = tc, &s.encrypted
		if seq, _, err = readFakePacket(conn, sink); err != nil {
			return s
		}
	}
	if switchTo != "" {
		if err := writeFakePacket(conn, seq+1, []byte("\xfe"+switchTo+"\x00abcdefghijklmnopqrst\x00")); err != nil {
			return s
		}
		if seq, _, err = readFakePacket(conn, sink); err != nil {
			return s
		}
	}
	_ = writeFakePacket(conn, seq+1, []byte("\xff\x15\x04#28000"+cmp.Or(script.refusal, "Access denied")))
	_, _ = io.Copy(io.Discard, conn)
	return s
}

func writeFakePacket(w io.Writer, seq byte, payload []byte) error {
	n := len(payload)
	_, err := w.Write(append([]byte{byte(n), byte(n >> 8), byte(n >> 16), seq}, payload...))
	return err
}

func readFakePacket(r io.Reader, sink *[]byte) (byte, []byte, error) {
	var h [4]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	p := make([]byte, int(h[0])|int(h[1])<<8|int(h[2])<<16)
	_, err := io.ReadFull(r, p)
	*sink = append(*sink, p...)
	return h[3], p, err
}

func selfSignedCert(t *testing.T) *tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "fake mysql"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func dialFakeMySQL(t *testing.T, f *fakeMySQL, params string) error {
	t.Helper()
	conn, cleanup, err := AcquireMySQL(context.Background(), Config{
		DSN:              "dev:" + fakeMySQLPassword + "@tcp(" + f.addr + ")/app" + params,
		AllowDestructive: true,
	})
	if err == nil {
		_ = conn.Close()
		cleanup()
		t.Fatal("the fake server refuses every login, yet the connection succeeded")
	}
	return err
}

// The DSN's tls setting decides how the development database is reached,
// as it does in go-sql-driver, whose format the DSN has: the login
// exchange is inside TLS, or there is none.
func TestAcquireMySQL_TLSRequestedIsUsed(t *testing.T) {
	cert := selfSignedCert(t)

	t.Run("skip-verify encrypts", func(t *testing.T) {
		f := startFakeMySQL(t, cert, "", 1)
		err := dialFakeMySQL(t, f, "?tls=skip-verify")
		s := f.session(t)
		if !s.tls || !bytes.Contains(s.encrypted, []byte("dev\x00")) {
			t.Errorf("the login did not go through TLS (err %v)", err)
		}
		if bytes.Contains(s.plain, []byte("dev\x00")) {
			t.Error("the login was sent in clear text")
		}
	})
	t.Run("preferred encrypts when the server can", func(t *testing.T) {
		f := startFakeMySQL(t, cert, "", 1)
		err := dialFakeMySQL(t, f, "?tls=preferred")
		if s := f.session(t); !s.tls || bytes.Contains(s.plain, []byte("dev\x00")) {
			t.Errorf("the login did not go through TLS (err %v)", err)
		}
	})
	t.Run("true verifies the certificate", func(t *testing.T) {
		f := startFakeMySQL(t, cert, "", 1)
		err := dialFakeMySQL(t, f, "?tls=true")
		s := f.session(t)
		if s.tls || bytes.Contains(s.plain, []byte("dev\x00")) {
			t.Error("a login was sent to a server whose certificate nobody vouches for")
		}
		if !strings.Contains(err.Error(), "certificate") {
			t.Errorf("err = %v, want the certificate refusal", err)
		}
	})
}

// A server without TLS: a DSN that demands it fails before the login,
// one that only prefers it, or does not ask, connects as before.
func TestAcquireMySQL_ServerWithoutTLS(t *testing.T) {
	for params, login := range map[string]bool{
		"?tls=true":        false,
		"?tls=skip-verify": false,
		"?tls=preferred":   true,
		"?tls=true&allowFallbackToPlaintext=true": true,
		"?tls=false": true,
		"":           true,
	} {
		t.Run(params, func(t *testing.T) {
			f := startFakeMySQL(t, nil, "", 2)
			err := dialFakeMySQL(t, f, params)
			s := f.session(t)
			if got := bytes.Contains(s.plain, []byte("dev\x00")); got != login {
				t.Errorf("login sent in clear text = %v, want %v (err %v)", got, login, err)
			}
			if want := "does not support TLS"; !login && !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, want %q", err, want)
			}
		})
	}
}

// Whether a server offers TLS is what its handshake says on the
// connection of the login. An error text that reads like a server
// without TLS changes nothing, and no second connection is made, which
// could reach another server.
func TestAcquireMySQL_FallbackDecidedByTheHandshake(t *testing.T) {
	const text = "the MySQL Server does not support TLS required by the client"
	cert := selfSignedCert(t)
	for _, params := range []string{"?tls=preferred", "?tls=skip-verify&allowFallbackToPlaintext=true"} {
		for name, script := range map[string]fakeScript{
			"login error":               {cert: cert, refusal: text},
			"error before a handshake":  {cert: cert, greeting: text},
			"login error without TLS":   {refusal: text},
			"ordinary login, no TLS":    {},
			"ordinary login, TLS there": {cert: cert},
		} {
			t.Run(name+params, func(t *testing.T) {
				f := startFakeMySQLScript(t, script, 2)
				err := dialFakeMySQL(t, f, params)
				s := f.session(t)
				if want := script.cert != nil && script.greeting == ""; s.tls != want {
					t.Errorf("TLS = %v, want %v (err %v)", s.tls, want, err)
				}
				if script.cert != nil && bytes.Contains(s.plain, []byte("dev\x00")) {
					t.Error("a login was sent in clear text to a server that offers TLS")
				}
				select {
				case s := <-f.done:
					t.Errorf("a second connection was made; login in clear text: %v", bytes.Contains(s.plain, []byte("dev\x00")))
				case <-time.After(100 * time.Millisecond):
				}
			})
		}
	}
}

// Only a protocol 10 handshake with its capabilities says that a server
// has no TLS. Every other first packet leaves TLS required.
func TestLacksTLS(t *testing.T) {
	body := "8.4.0\x00" + "\x01\x00\x00\x00" + "abcdefgh\x00"
	for packet, want := range map[string]bool{
		"\x0a" + body + "\x08\x82": true,
		"\x0a" + body + "\x08\x8a": false, // CLIENT_SSL
		"\x0a" + body + "\x08":     false, // cut short
		"\x0a" + "8.4.0":           false,
		"\x09" + body + "\x08\x82": false,
		"\xff" + body + "\x08\x82": false, // an error packet
		"":                         false,
	} {
		if got := lacksTLS([]byte(packet)); got != want {
			t.Errorf("lacksTLS(%q) = %v, want %v", packet, got, want)
		}
	}
}

// A server can ask for the password itself (mysql_clear_password). It
// gets it only where the DSN allows that, go-sql-driver's rule, or
// inside TLS.
func TestAcquireMySQL_ClearTextPassword(t *testing.T) {
	cert := selfSignedCert(t)
	for _, tc := range []struct {
		name, params, switchTo string
		cert                   *tls.Certificate
		sent                   bool
	}{
		{"plain connection", "", "mysql_clear_password", nil, false},
		{"fallback to a plain connection", "?tls=preferred", "mysql_clear_password", nil, false},
		{"stated in the DSN", "?allowCleartextPasswords=true", "mysql_clear_password", nil, true},
		{"inside TLS", "?tls=skip-verify", "mysql_clear_password", cert, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startFakeMySQL(t, tc.cert, tc.switchTo, 2)
			err := dialFakeMySQL(t, f, tc.params)
			s := f.session(t)
			if got := bytes.Contains(append(s.plain, s.encrypted...), []byte(fakeMySQLPassword)); got != tc.sent {
				t.Errorf("password sent = %v, want %v (err %v)", got, tc.sent, err)
			}
			if tc.cert != nil && bytes.Contains(s.plain, []byte(fakeMySQLPassword)) {
				t.Error("the password crossed the network in clear text")
			}
			if !tc.sent && !strings.Contains(err.Error(), "allowCleartextPasswords=true") {
				t.Errorf("err = %v, want the way to allow it", err)
			}
		})
	}

	// The neighbor: any other plugin the server switches to still works
	// on a plain connection.
	t.Run("switch to a hashing plugin", func(t *testing.T) {
		f := startFakeMySQL(t, nil, "mysql_native_password", 1)
		err := dialFakeMySQL(t, f, "")
		if s := f.session(t); bytes.Contains(s.plain, []byte(fakeMySQLPassword)) {
			t.Error("the password was sent in clear text")
		}
		if !strings.Contains(err.Error(), "Access denied") {
			t.Errorf("err = %v, want the server's own answer", err)
		}
	})
}
