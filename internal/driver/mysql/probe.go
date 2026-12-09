package mysql

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"

	gomysql "github.com/go-sql-driver/mysql"

	"github.com/suberahq/rida/internal/driver"
)

// MySQL's capability flags, of those the TLS request needs.
const (
	clientLongPassword     = 0x00000001
	clientProtocol41       = 0x00000200
	clientSSL              = 0x00000800
	clientSecureConnection = 0x00008000
	clientPluginAuth       = 0x00080000
)

// StartTLS asks for TLS as a MySQL client does before it logs in: it reads
// the server's greeting, answers with an SSL request when the server
// offers TLS, and completes the handshake.
func (mysqlDriver) StartTLS(ctx context.Context, c net.Conn, cfg driver.ConnConfig) (tls.ConnectionState, error) {
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	greeting, err := readPacket(c)
	if err != nil {
		return tls.ConnectionState{}, err
	}
	caps, err := serverCapabilities(greeting)
	if err != nil {
		return tls.ConnectionState{}, err
	}
	if caps&clientSSL == 0 {
		return tls.ConnectionState{}, driver.ErrTLSNotOffered
	}
	// The SSL request: capabilities, the largest packet, utf8mb4 and 23
	// bytes of filler, sent as the reply to the greeting.
	req := make([]byte, 4+32)
	binary.LittleEndian.PutUint32(req[0:4], 32)
	req[3] = 1
	binary.LittleEndian.PutUint32(req[4:8], clientSSL|clientProtocol41|clientSecureConnection|clientPluginAuth|clientLongPassword)
	binary.LittleEndian.PutUint32(req[8:12], 1<<24)
	req[12] = 45
	if _, err := c.Write(req); err != nil {
		return tls.ConnectionState{}, err
	}
	conf, err := cfg.TLSConfig()
	if err != nil {
		return tls.ConnectionState{}, err
	}
	tc := tls.Client(c, conf)
	if err := tc.HandshakeContext(ctx); err != nil {
		return tls.ConnectionState{}, err
	}
	return tc.ConnectionState(), nil
}

// readPacket reads one packet of MySQL's protocol: a three-byte length, a
// sequence number and the payload.
func readPacket(r io.Reader) ([]byte, error) {
	head := make([]byte, 4)
	if _, err := io.ReadFull(r, head); err != nil {
		return nil, err
	}
	n := int(head[0]) | int(head[1])<<8 | int(head[2])<<16
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return body, nil
}

// serverCapabilities reads the capability flags from the server's
// greeting, or the error the server sent instead.
func serverCapabilities(g []byte) (uint32, error) {
	if len(g) > 0 && g[0] == 0xff {
		// An error: the server refuses this address before any login.
		msg := ""
		if len(g) > 3 {
			msg = string(g[3:])
			if len(msg) > 6 && msg[0] == '#' {
				msg = msg[6:]
			}
		}
		return 0, fmt.Errorf("the server refused the connection: %s", msg)
	}
	if len(g) == 0 || g[0] != 10 {
		return 0, errors.New("the server's greeting is not MySQL's; is it a MySQL server?")
	}
	i := 1
	for i < len(g) && g[i] != 0 {
		i++
	}
	// Past the version's NUL: the connection id, 8 bytes of salt and a
	// filler byte, then the lower capability flags.
	i += 1 + 4 + 8 + 1
	if i+2 > len(g) {
		return 0, errors.New("the server's greeting is too short")
	}
	caps := uint32(binary.LittleEndian.Uint16(g[i : i+2]))
	// Then the character set and the status, then the upper flags.
	if j := i + 2 + 1 + 2; j+2 <= len(g) {
		caps |= uint32(binary.LittleEndian.Uint16(g[j:j+2])) << 16
	}
	return caps, nil
}

// ExplainLogin says why logging in failed, from the server's error.
func (mysqlDriver) ExplainLogin(err error, cfg driver.ConnConfig) (driver.Advice, bool) {
	var me *gomysql.MySQLError
	if !errors.As(err, &me) {
		return driver.Advice{}, false
	}
	switch me.Number {
	case 1045:
		return driver.Advice{
			Title:  fmt.Sprintf("Wrong password for %s", cfg.User),
			Detail: "The server did not accept the password for this user from this address, or the user does not exist. MySQL users belong to a host, so a user may exist only for other addresses.",
		}, true
	case 1044:
		return driver.Advice{
			Title:  fmt.Sprintf("%s may not use the database %s", cfg.User, cfg.Database),
			Detail: "The login worked, but the user has no rights on this database. Leave the database empty to see the ones it may use.",
		}, true
	case 1049:
		return driver.Advice{
			Title:  fmt.Sprintf("There is no database %s", cfg.Database),
			Detail: "The server is reachable and let you log in, but has no database by this name. Leave it empty to see every database the user may use.",
		}, true
	case 1130:
		return driver.Advice{
			Title:  "The server does not let this user in from here",
			Detail: "No user by this name may connect from this address. " + me.Message + ".",
		}, true
	case 1040, 1203:
		return driver.Advice{
			Title:  "The server has no free connections",
			Detail: "It already has as many connections as max_connections allows, or this user has reached its own limit. Close some, or try again later.",
		}, true
	case 3159:
		a := driver.Advice{
			Title:  "The server only takes connections that use TLS",
			Detail: "Its require_secure_transport setting is on.",
		}
		if cfg.TLS == driver.TLSOff {
			a.Fix = driver.FixTLSRequire
		}
		return a, true
	case 1251, 2059:
		return driver.Advice{
			Title:  "The server asks for a login method Rida does not speak",
			Detail: me.Message + ".",
		}, true
	}
	return driver.Advice{}, false
}

var _ driver.Prober = mysqlDriver{}
