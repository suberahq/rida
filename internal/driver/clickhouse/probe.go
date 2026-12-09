package clickhouse

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"

	"github.com/suberahq/rida/internal/driver"
)

// StartTLS starts TLS as HTTPS does, at once: a port that answers in
// plain HTTP does not offer it.
func (chDriver) StartTLS(ctx context.Context, c net.Conn, cfg driver.ConnConfig) (tls.ConnectionState, error) {
	if cfg.Port == 9000 || cfg.Port == 9440 {
		return tls.ConnectionState{}, &NativePortError{Port: cfg.Port}
	}
	conf, err := cfg.TLSConfig()
	if err != nil {
		return tls.ConnectionState{}, err
	}
	tc := tls.Client(c, conf)
	if err := tc.HandshakeContext(ctx); err != nil {
		var rh tls.RecordHeaderError
		if errors.As(err, &rh) {
			return tls.ConnectionState{}, driver.ErrTLSNotOffered
		}
		return tls.ConnectionState{}, err
	}
	return tc.ConnectionState(), nil
}

// ExplainLogin says why logging in failed, from the server's error.
func (chDriver) ExplainLogin(err error, cfg driver.ConnConfig) (driver.Advice, bool) {
	var np *NativePortError
	if errors.As(err, &np) {
		return np.Advice(), true
	}
	var e *Error
	if !errors.As(err, &e) {
		return driver.Advice{}, false
	}
	user := cfg.User
	if user == "" {
		user = "default"
	}
	switch e.Code {
	case 516, 192, 194:
		return driver.Advice{
			Title:  fmt.Sprintf("Wrong password for %s", user),
			Detail: "The server did not accept the password for this user, or the user does not exist. A user may also be allowed in only from some addresses.",
		}, true
	case 81:
		return driver.Advice{
			Title:  fmt.Sprintf("There is no database %s", cfg.Database),
			Detail: "The server is reachable and let you log in, but has no database by this name. Leave it empty to use the user's default.",
		}, true
	case 497:
		return driver.Advice{
			Title:  fmt.Sprintf("%s may not do this", user),
			Detail: e.Message + ".",
		}, true
	case 202, 203:
		return driver.Advice{
			Title:  "The server is too busy",
			Detail: "It is running as many queries as it allows, for everyone or for this user. Try again later.",
		}, true
	}
	return driver.Advice{}, false
}

var _ driver.Prober = chDriver{}
