package driver

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
)

// TLSMode says whether a connection uses TLS, and how far it trusts the
// server's certificate.
type TLSMode string

const (
	// TLSPrefer uses TLS when the server offers it, and connects without it
	// when not. It is the default.
	TLSPrefer TLSMode = ""
	// TLSRequire always uses TLS, without checking the certificate.
	TLSRequire TLSMode = "require"
	// TLSVerify always uses TLS, and checks the certificate is trusted and
	// names the host.
	TLSVerify TLSMode = "verify"
	// TLSOff never uses TLS.
	TLSOff TLSMode = "off"
)

// Valid reports whether m is one of the modes.
func (m TLSMode) Valid() bool {
	switch m {
	case TLSPrefer, TLSRequire, TLSVerify, TLSOff:
		return true
	}
	return false
}

// ErrTLSNotOffered is returned by StartTLS when the server does not offer
// TLS.
var ErrTLSNotOffered = errors.New("the server does not offer TLS")

// Fix is a change to the settings that advice suggests, which the form can
// make with one click.
type Fix string

const (
	FixNone       Fix = ""
	FixTLSRequire Fix = "tlsRequire"
	FixTLSPrefer  Fix = "tlsPrefer"
	// FixTrustHost trusts the SSH server's host key, whose fingerprint
	// the advice gives.
	FixTrustHost Fix = "trustHost"
	// FixChooseCA asks for the CA certificate that signs the server's.
	FixChooseCA Fix = "chooseCA"
	// FixChooseFile: choose the database file.
	FixChooseFile Fix = "chooseFile"
)

// Advice explains a failed connection in words a person can act on.
type Advice struct {
	Title  string `json:"title"`
	Detail string `json:"detail"`
	Fix    Fix    `json:"fix"`
	// Fingerprint is the SSH host key to trust, for FixTrustHost.
	Fingerprint string `json:"fingerprint,omitempty"`
}

// Advised is an error that explains itself as Advice, such as one from a
// tunnel.
type Advised interface {
	error
	Advice() Advice
}

// Prober is a Driver that can test a connection one step at a time, so a
// failure says which step failed.
type Prober interface {
	Driver
	// StartTLS asks for TLS on c, an open connection to the server, the way
	// the engine does before logging in, and completes the handshake. It
	// returns ErrTLSNotOffered when the server declines.
	StartTLS(ctx context.Context, c net.Conn, cfg ConnConfig) (tls.ConnectionState, error)
	// ExplainLogin describes why Open failed once the server was reached;
	// ok is false when it cannot say more than the error does.
	ExplainLogin(err error, cfg ConnConfig) (a Advice, ok bool)
}

// Resolver is a Prober whose host name may stand for servers named
// elsewhere, as a DNS SRV record does. Resolve says which server and port
// the connection test should reach, and in a few words how it found it;
// ok is false when the host names the server itself.
type Resolver interface {
	Resolve(ctx context.Context, cfg ConnConfig) (host string, port int, how string, ok bool)
}
