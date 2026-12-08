package postgres

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/suberahq/rida/internal/driver"
)

// sslRequestCode asks the server to start TLS, before the startup message.
const sslRequestCode = 80877103

// sslmode is the libpq setting for a TLS mode.
func sslmode(m driver.TLSMode) string {
	switch m {
	case driver.TLSRequire:
		return "require"
	case driver.TLSVerify:
		return "verify-full"
	case driver.TLSOff:
		return "disable"
	}
	return "prefer"
}

func (pgDriver) StartTLS(ctx context.Context, c net.Conn, cfg driver.ConnConfig) (tls.ConnectionState, error) {
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	req := make([]byte, 8)
	binary.BigEndian.PutUint32(req[0:4], 8)
	binary.BigEndian.PutUint32(req[4:8], sslRequestCode)
	if _, err := c.Write(req); err != nil {
		return tls.ConnectionState{}, err
	}
	reply := make([]byte, 1)
	if _, err := io.ReadFull(c, reply); err != nil {
		return tls.ConnectionState{}, err
	}
	switch reply[0] {
	case 'N':
		return tls.ConnectionState{}, driver.ErrTLSNotOffered
	case 'S':
	default:
		return tls.ConnectionState{}, fmt.Errorf("the server answered the TLS request with %q; is it PostgreSQL?", reply[0])
	}
	tc := tls.Client(c, &tls.Config{
		ServerName: cfg.Host,
		// Require encrypts without checking who answers, as libpq does.
		InsecureSkipVerify: cfg.TLS != driver.TLSVerify,
	})
	if err := tc.HandshakeContext(ctx); err != nil {
		return tls.ConnectionState{}, err
	}
	return tc.ConnectionState(), nil
}

func (pgDriver) ExplainLogin(err error, cfg driver.ConnConfig) (driver.Advice, bool) {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return driver.Advice{}, false
	}
	user, db := cfg.User, cfg.Database
	if db == "" {
		db = user
	}
	switch pe.Code {
	case "28P01":
		return driver.Advice{
			Title:  fmt.Sprintf("Wrong password for %s", user),
			Detail: "The server did not accept the password for this user, or the user does not exist. A saved password may be out of date.",
		}, true
	case "28000":
		if strings.Contains(pe.Message, "pg_hba.conf") {
			a := driver.Advice{
				Title:  "The server does not let this user in from here",
				Detail: "No line in the server's pg_hba.conf allows this address, user and database. " + pe.Message + ".",
			}
			if strings.Contains(pe.Message, "no encryption") && cfg.TLS == driver.TLSOff {
				a.Detail += " It may only allow connections that use TLS."
				a.Fix = driver.FixTLSRequire
			}
			return a, true
		}
		if strings.Contains(pe.Message, "does not exist") {
			return driver.Advice{Title: fmt.Sprintf("There is no user %s", user), Detail: pe.Message + "."}, true
		}
	case "3D000":
		return driver.Advice{
			Title:  fmt.Sprintf("There is no database %s", db),
			Detail: "The server is reachable and let you log in, but has no database by this name. With no database given, PostgreSQL uses the user's name.",
		}, true
	case "53300":
		return driver.Advice{
			Title:  "The server has no free connections",
			Detail: "It already has as many connections as max_connections allows, or this user has reached its own limit. Close some, or try again later.",
		}, true
	case "57P03":
		return driver.Advice{
			Title:  "The server is not accepting connections now",
			Detail: "It is starting up, shutting down or recovering. " + pe.Message + ".",
		}, true
	}
	return driver.Advice{}, false
}
