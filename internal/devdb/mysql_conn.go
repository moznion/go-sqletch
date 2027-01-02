package devdb

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"

	gomysqlclient "github.com/go-mysql-org/go-mysql/client"
	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	sqldriver "github.com/go-sql-driver/mysql"
)

// The DSN has go-sql-driver's format, but go-mysql makes the connection
// and knows nothing of the DSN. dialMySQL applies the DSN's transport
// settings with go-sql-driver's meaning (design 04 §2.4):
//
//   - tls=true / skip-verify: TLS or no login;
//   - tls=preferred, or tls=true/tls=skip-verify together with
//     allowFallbackToPlaintext=true: a server that offers no TLS is
//     logged in to without it;
//   - allowCleartextPasswords: without it, a server that asks for the
//     password itself over an unencrypted connection does not get it.
//     go-mysql alone answers every such request.

// dialMySQL makes one connection. Whether the server offers TLS is read
// from its handshake on that connection, before go-mysql sees it: an
// error's text can come from the server, and a second connection can
// reach another one.
func dialMySQL(ctx context.Context, dsn *sqldriver.Config) (*gomysqlclient.Conn, error) {
	var login *loginConn
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		login = &loginConn{Conn: c}
		if err := login.readPacket(); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("read the server's handshake: %w", err)
		}
		// A unix socket crosses no network, so a password request is
		// answered there.
		login.guard = !dsn.AllowCleartextPasswords && network != "unix"
		return login, nil
	}
	// go-mysql applies the option after the dial and before the login.
	transport := func(c *gomysqlclient.Conn) error {
		if dsn.TLS != nil && (!dsn.AllowFallbackToPlaintext || !lacksTLS(login.handshake())) {
			login.guard = false // the login's second packet is inside TLS
			c.SetTLSConfig(dsn.TLS)
		}
		return nil
	}
	return gomysqlclient.ConnectWithDialer(ctx, "", dsn.Addr, dsn.User, dsn.Passwd, dsn.DBName, dial, transport)
}

// lacksTLS reports that a handshake states the server's capabilities and
// TLS is none of them. Anything else, an error packet included, is no such
// statement: with TLS configured, go-mysql then ends the login itself.
func lacksTLS(handshake []byte) bool {
	// protocol 10, version, NUL, connection id (4), scramble (8), filler,
	// lower half of the capabilities (2)
	if len(handshake) == 0 || handshake[0] != 10 {
		return false
	}
	_, rest, ok := bytes.Cut(handshake[1:], []byte{0})
	const at = 4 + 8 + 1
	return ok && len(rest) >= at+2 && binary.LittleEndian.Uint16(rest[at:])&uint16(gomysql.CLIENT_SSL) == 0
}

// errClearTextPassword ends a login in which the server asked for the
// password itself.
var errClearTextPassword = errors.New("the server asked for the password in clear text (mysql_clear_password) and the connection is not encrypted, so sqletch did not send it: add tls=true to database.dsn, or allowCleartextPasswords=true if the network between here and the server is trusted")

// loginConn hands the server's handshake on to go-mysql after it was
// read here. With guard set it also reads the server's second packet
// before go-mysql does and fails on a switch to mysql_clear_password.
// The server sends that request in its second packet only: go-mysql
// accepts no second switch. Later bytes pass unread.
type loginConn struct {
	net.Conn
	guard   bool
	packets int    // packets read here so far
	buf     []byte // read, not yet handed on
}

const packetHeader = 4

// maxLoginPacket bounds the two packets, which hold a few hundred bytes
// at most; the length field could claim 16 MiB.
const maxLoginPacket = 64 << 10

// handshake is the first packet's payload, before go-mysql reads it.
func (c *loginConn) handshake() []byte { return c.buf[packetHeader:] }

func (c *loginConn) Read(p []byte) (int, error) {
	if len(c.buf) == 0 {
		if !c.guard || c.packets > 1 {
			return c.Conn.Read(p)
		}
		if err := c.readPacket(); err != nil {
			return 0, err
		}
		payload := c.buf[packetHeader:]
		if len(payload) > 0 && payload[0] == gomysql.EOF_HEADER {
			plugin, _, _ := bytes.Cut(payload[1:], []byte{0})
			if string(plugin) == gomysql.AUTH_CLEAR_PASSWORD {
				return 0, errClearTextPassword
			}
		}
	}
	n := copy(p, c.buf)
	c.buf = c.buf[n:]
	return n, nil
}

func (c *loginConn) readPacket() error {
	var h [packetHeader]byte
	if _, err := io.ReadFull(c.Conn, h[:]); err != nil {
		return err
	}
	n := int(h[0]) | int(h[1])<<8 | int(h[2])<<16
	if n > maxLoginPacket {
		return fmt.Errorf("the server sent a login packet of %d bytes", n)
	}
	packet := make([]byte, len(h)+n)
	copy(packet, h[:])
	if _, err := io.ReadFull(c.Conn, packet[len(h):]); err != nil {
		return err
	}
	c.packets++
	c.buf = packet
	return nil
}
