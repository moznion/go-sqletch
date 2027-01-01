package devdb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	gomysqlclient "github.com/go-mysql-org/go-mysql/client"
	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	sqldriver "github.com/go-sql-driver/mysql"
)

// The DSN has go-sql-driver's format, but go-mysql makes the connection
// and knows nothing of the DSN. dialMySQL applies the DSN's transport
// settings with go-sql-driver's meaning (design 04 §2.4):
//
//   - tls=true / skip-verify: TLS or no login;
//   - tls=preferred, or allowFallbackToPlaintext=true: a server that
//     offers no TLS is logged in to without it;
//   - allowCleartextPasswords: without it, a server that asks for the
//     password itself over an unencrypted connection does not get it.
//     go-mysql alone answers every such request.

// noServerTLS is go-mysql's refusal of a server that offers no TLS to a
// client that has a TLS configuration. It is raised before anything is
// sent. Pinned by TestAcquireMySQL_ServerWithoutTLS; a rewording makes
// the fallback fail, never a demanded TLS connection continue.
const noServerTLS = "does not support TLS required by the client"

func dialMySQL(ctx context.Context, dsn *sqldriver.Config) (*gomysqlclient.Conn, error) {
	if dsn.TLS == nil {
		return dialMySQLPlain(ctx, dsn)
	}
	conn, err := connectMySQL(ctx, dsn, false, func(c *gomysqlclient.Conn) error {
		c.SetTLSConfig(dsn.TLS)
		return nil
	})
	if err != nil && dsn.AllowFallbackToPlaintext && strings.Contains(err.Error(), noServerTLS) {
		return dialMySQLPlain(ctx, dsn)
	}
	return conn, err
}

// dialMySQLPlain connects without TLS. A unix socket crosses no network,
// so the password request is answered there.
func dialMySQLPlain(ctx context.Context, dsn *sqldriver.Config) (*gomysqlclient.Conn, error) {
	return connectMySQL(ctx, dsn, !dsn.AllowCleartextPasswords)
}

func connectMySQL(ctx context.Context, dsn *sqldriver.Config, guardPassword bool, opts ...gomysqlclient.Option) (*gomysqlclient.Conn, error) {
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil || !guardPassword || network == "unix" {
			return c, err
		}
		return &passwordGuardConn{Conn: c}, nil
	}
	return gomysqlclient.ConnectWithDialer(ctx, "", dsn.Addr, dsn.User, dsn.Passwd, dsn.DBName, dial, opts...)
}

// errClearTextPassword ends a login in which the server asked for the
// password itself.
var errClearTextPassword = errors.New("the server asked for the password in clear text (mysql_clear_password) and the connection is not encrypted, so sqletch did not send it: add tls=true to database.dsn, or allowCleartextPasswords=true if the network between here and the server is trusted")

// passwordGuardConn reads the server's side of a login before go-mysql
// does and fails on a switch to mysql_clear_password. The server sends
// that request in its second packet only: the first is the handshake,
// and go-mysql accepts no second switch. Later bytes pass unread.
type passwordGuardConn struct {
	net.Conn
	packets int    // packets judged so far
	buf     []byte // judged, not yet handed on
}

const loginPackets = 2

// maxLoginPacket bounds the two packets, which hold a few hundred bytes
// at most; the length field could claim 16 MiB.
const maxLoginPacket = 64 << 10

func (c *passwordGuardConn) Read(p []byte) (int, error) {
	if len(c.buf) == 0 {
		if c.packets == loginPackets {
			return c.Conn.Read(p)
		}
		if err := c.readPacket(); err != nil {
			return 0, err
		}
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

func (c *passwordGuardConn) readPacket() error {
	var h [4]byte
	if _, err := io.ReadFull(c.Conn, h[:]); err != nil {
		return err
	}
	n := int(h[0]) | int(h[1])<<8 | int(h[2])<<16
	if n > maxLoginPacket {
		return fmt.Errorf("the server sent a login packet of %d bytes", n)
	}
	packet := make([]byte, len(h)+n)
	copy(packet, h[:])
	payload := packet[len(h):]
	if _, err := io.ReadFull(c.Conn, payload); err != nil {
		return err
	}
	c.packets++
	if c.packets == loginPackets && len(payload) > 0 && payload[0] == gomysql.EOF_HEADER {
		plugin, _, _ := bytes.Cut(payload[1:], []byte{0})
		if string(plugin) == gomysql.AUTH_CLEAR_PASSWORD {
			return errClearTextPassword
		}
	}
	c.buf = packet
	return nil
}
