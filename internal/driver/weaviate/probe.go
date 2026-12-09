package weaviate

import (
	"context"
	"crypto/tls"
	"errors"
	"strings"

	"net"

	"github.com/suberahq/rida/internal/driver"
)

// StartTLS starts TLS as HTTPS does, at once: a port that answers in
// plain HTTP does not offer it.
func (wvDriver) StartTLS(ctx context.Context, c net.Conn, cfg driver.ConnConfig) (tls.ConnectionState, error) {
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

// ExplainLogin says why the server refused, from its answer.
func (wvDriver) ExplainLogin(err error, cfg driver.ConnConfig) (driver.Advice, bool) {
	var e *HTTPError
	if !errors.As(err, &e) {
		return driver.Advice{}, false
	}
	switch e.Status {
	case 401:
		if cfg.Password == "" || strings.Contains(e.Message, "anonymous access") {
			return driver.Advice{
				Title:  "Weaviate asks for an API key",
				Detail: "This server does not let anyone in without one. Put a key it knows in API key; Weaviate Cloud shows them in the cluster's details.",
			}, true
		}
		return driver.Advice{
			Title:  "Wrong API key",
			Detail: "The server does not know this key, or it has expired. Weaviate Cloud shows a cluster's keys in its details; a server of your own lists them in AUTHENTICATION_APIKEY_ALLOWED_KEYS.",
		}, true
	case 403:
		return driver.Advice{
			Title:  "This key may not read the schema",
			Detail: "The server knows the key but its role does not let it read collections. Rida needs to read them; ask for a role that may.",
		}, true
	case 404:
		return driver.Advice{
			Title:  "This is not Weaviate's API",
			Detail: "The server answered, but not as Weaviate does. Check the host and port: Weaviate's REST API is on 8080 unless it is set up otherwise, and Weaviate Cloud's on 443.",
		}, true
	}
	return driver.Advice{}, false
}

var _ driver.Prober = wvDriver{}
