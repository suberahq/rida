package mongo

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strings"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/suberahq/rida/internal/driver"
)

// StartTLS starts TLS at once, as MongoDB does: a server without it
// answers the handshake with nothing a client can read.
func (mgDriver) StartTLS(ctx context.Context, c net.Conn, cfg driver.ConnConfig) (tls.ConnectionState, error) {
	conf, err := cfg.TLSConfig()
	if err != nil {
		return tls.ConnectionState{}, err
	}
	tc := tls.Client(c, conf)
	if err := tc.HandshakeContext(ctx); err != nil {
		var rh tls.RecordHeaderError
		if errors.As(err, &rh) || strings.Contains(err.Error(), "EOF") || strings.Contains(err.Error(), "connection reset") {
			return tls.ConnectionState{}, driver.ErrTLSNotOffered
		}
		return tls.ConnectionState{}, err
	}
	return tc.ConnectionState(), nil
}

// authFailed reports whether the server refused the login.
func authFailed(err error) bool {
	var ce mongo.CommandError
	if errors.As(err, &ce) && ce.Code == 18 {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "AuthenticationFailed") || strings.Contains(s, "Authentication failed")
}

// ExplainLogin says why connecting failed, from the server's error.
func (mgDriver) ExplainLogin(err error, cfg driver.ConnConfig) (driver.Advice, bool) {
	if authFailed(err) {
		return driver.Advice{
			Title: fmt.Sprintf("Wrong password for %s", cfg.User),
			Detail: "The server did not accept the password for this user, or the user does not exist where Rida looked: in " +
				cmpOr(cfg.Options["authSource"], cfg.Database, "admin") + ", then in admin. Add ?authSource= to the URL when the user is defined elsewhere.",
		}, true
	}
	var ce mongo.CommandError
	if errors.As(err, &ce) {
		switch ce.Code {
		case 13:
			return driver.Advice{
				Title:  fmt.Sprintf("%s may not read %s", cmpOr(cfg.User, "This login"), cfg.Database),
				Detail: "The server let you log in, but the user has no role that may list this database's collections. Give it read on the database, or choose one it may read.",
			}, true
		}
	}
	s := err.Error()
	switch {
	case strings.Contains(s, "requires authentication") || strings.Contains(s, "Unauthorized") && cfg.User == "":
		return driver.Advice{
			Title:  "MongoDB asks for a login",
			Detail: "This server does not let anyone in without a user and password. Fill in User and Password.",
		}, true
	case strings.Contains(s, "server selection error") && strings.Contains(s, "x509"):
		return driver.Advice{
			Title:  "The server's certificate is not trusted",
			Detail: "TLS started, but the certificate is not signed by an authority this computer trusts. Add your provider's CA certificate, or use Require to encrypt without checking it.",
		}, true
	}
	return driver.Advice{}, false
}

func cmpOr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// Resolve finds the first server a host's SRV record names, as for an
// Atlas cluster.
func (mgDriver) Resolve(ctx context.Context, cfg driver.ConnConfig) (string, int, string, bool) {
	if cfg.Tunnel != nil || net.ParseIP(cfg.Host) != nil || !strings.Contains(cfg.Host, ".") {
		return "", 0, "", false
	}
	_, addrs, err := net.DefaultResolver.LookupSRV(ctx, "mongodb", "tcp", cfg.Host)
	if err != nil || len(addrs) == 0 {
		return "", 0, "", false
	}
	return strings.TrimSuffix(addrs[0].Target, "."), int(addrs[0].Port), fmt.Sprintf("1 of %d servers in its SRV record", len(addrs)), true
}

var (
	_ driver.Prober   = mgDriver{}
	_ driver.Resolver = mgDriver{}
)
