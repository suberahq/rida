package redis

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

// helloWait is how long a server has to answer TLS's first message. One
// with TLS answers within a round trip; one without reads the message as
// the start of a command and waits for the rest.
const helloWait = 3 * time.Second

// StartTLS starts TLS at once, as Redis does. A server that answers a
// plain PING on a connection of its own has no TLS, which saves waiting
// for it to answer the handshake.
func (rdDriver) StartTLS(ctx context.Context, c net.Conn, cfg driver.ConnConfig) (tls.ConnectionState, error) {
	if cfg.Port != 0 && !offersTLS(ctx, cfg) {
		return tls.ConnectionState{}, driver.ErrTLSNotOffered
	}
	conf, err := cfg.TLSConfig()
	if err != nil {
		return tls.ConnectionState{}, err
	}
	tc := tls.Client(c, conf)
	hctx, cancel := context.WithTimeout(ctx, helloWait)
	defer cancel()
	if err := tc.HandshakeContext(hctx); err != nil {
		var rh tls.RecordHeaderError
		silent := hctx.Err() != nil && ctx.Err() == nil
		if silent || errors.As(err, &rh) || strings.Contains(err.Error(), "EOF") || strings.Contains(err.Error(), "connection reset") {
			return tls.ConnectionState{}, driver.ErrTLSNotOffered
		}
		return tls.ConnectionState{}, err
	}
	return tc.ConnectionState(), nil
}

// ExplainLogin says why connecting failed, from the server's error.
func (rdDriver) ExplainLogin(err error, cfg driver.ConnConfig) (driver.Advice, bool) {
	s := err.Error()
	user := cmpOr(cfg.User, "default")
	switch {
	case errors.Is(err, ErrDatabase):
		return driver.Advice{
			Title:  "The database is a number",
			Detail: fmt.Sprintf("Redis numbers its databases from 0; %q is not one. Leave Database empty for 0.", cfg.Database),
		}, true
	case strings.Contains(s, "WRONGPASS"):
		return driver.Advice{
			Title:  "Wrong password for " + user,
			Detail: "The server did not accept this user and password, or the user is turned off. With ACL users, fill in User as well as Password; without, leave User empty.",
		}, true
	case strings.Contains(s, "NOAUTH"):
		return driver.Advice{
			Title:  "Redis asks for a password",
			Detail: "This server lets no one in without a password. Fill in Password, and User when the password is an ACL user's.",
		}, true
	case strings.Contains(s, "without any password configured"):
		return driver.Advice{
			Title:  "Redis asks for no password",
			Detail: "This server has no password for the default user. Clear Password, or fill in User with the ACL user the password is for.",
		}, true
	case strings.Contains(s, "NOPERM"):
		return driver.Advice{
			Title:  user + " may not connect",
			Detail: "The server let you log in, but this user's ACL does not allow PING, which Rida runs to connect, or the database. Allow it, or choose another user.",
		}, true
	case strings.Contains(s, "DB index is out of range"):
		return driver.Advice{
			Title:  "There is no database " + cmpOr(cfg.Database, "0"),
			Detail: "This server has fewer databases (its databases setting, 16 unless changed). Choose a lower number; Redis Cluster has only 0.",
		}, true
	case strings.Contains(s, "x509") || strings.Contains(s, "certificate"):
		return driver.Advice{
			Title:  "The server's certificate is not trusted",
			Detail: "TLS started, but the certificate is not signed by an authority this computer trusts. Add your provider's CA certificate, or use Require to encrypt without checking it.",
		}, true
	}
	return driver.Advice{}, false
}

var _ driver.Prober = rdDriver{}
