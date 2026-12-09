package core

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/suberahq/rida/internal/driver"
)

func TestDialAdvice(t *testing.T) {
	timeout := fmt.Errorf("dial: %w", context.DeadlineExceeded)
	a := dialAdvice("replica.prod.internal", net.ParseIP("10.0.8.21"), 5432, timeout)
	if a.Title != "The host did not answer on port 5432" || !strings.Contains(a.Detail, "10.0.8.21 is on a private network") {
		t.Errorf("private: %+v", a)
	}
	if a := dialAdvice("db.example.com", net.ParseIP("203.0.113.9"), 5432, timeout); !strings.Contains(a.Detail, "firewall") {
		t.Errorf("public: %+v", a)
	}
	if dialFailure(timeout) != "Timed out after 10 s" {
		t.Errorf("failure %q", dialFailure(timeout))
	}
}

func TestTLSAdvice(t *testing.T) {
	err := fmt.Errorf("handshake: %w", x509.UnknownAuthorityError{})
	if a := tlsAdvice("db", driver.ConnConfig{}, err); a.Fix != driver.FixChooseCA || tlsFailure(err) != "Certificate not trusted" {
		t.Errorf("%+v", a)
	}
	// macOS's own verifier says it in words.
	mac := &tls.CertificateVerificationError{Err: errors.New(`x509: "localhost" certificate is not trusted`)}
	if a := tlsAdvice("db", driver.ConnConfig{CAFile: "~/ca.pem"}, mac); a.Title != "The CA certificate did not sign it" || tlsFailure(mac) != "Certificate not trusted" {
		t.Errorf("macOS: %+v", a)
	}
}
