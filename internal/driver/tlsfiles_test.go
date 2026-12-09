package driver

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newCA(t *testing.T, name string) testCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	return testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// issue signs a certificate for name, for a server or a client.
func (ca testCA) issue(t *testing.T, name string, client bool) (certPEM, keyPEM []byte, pair tls.Certificate) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if client {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	} else {
		tmpl.DNSNames = []string{name}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
	pair, err = tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return certPEM, keyPEM, pair
}

func write(t *testing.T, dir, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// handshake starts TLS with a server whose certificate is for db.test and
// signed by ca, which asks for a client certificate signed by ca when
// wantClient. It returns the client's error.
func handshake(t *testing.T, server tls.Certificate, ca testCA, wantClient bool, cfg ConnConfig) error {
	t.Helper()
	sc := &tls.Config{Certificates: []tls.Certificate{server}}
	if wantClient {
		pool := x509.NewCertPool()
		pool.AddCert(ca.cert)
		sc.ClientCAs, sc.ClientAuth = pool, tls.RequireAndVerifyClientCert
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		b, err := l.Accept()
		if err != nil {
			return
		}
		defer b.Close()
		s := tls.Server(b, sc)
		_ = s.Handshake()
		// Read once, so a client certificate the server refuses ends the
		// client's handshake with an error.
		buf := make([]byte, 1)
		if _, err := s.Read(buf); err == nil {
			_, _ = s.Write(buf)
		}
	}()
	conf, err := cfg.TLSConfig()
	if err != nil {
		return err
	}
	a, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	c := tls.Client(a, conf)
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if err := c.Handshake(); err != nil {
		return err
	}
	if wantClient {
		// TLS 1.3 reports a refused client certificate on the first read;
		// an accepted one gets the byte back.
		if _, err := c.Write([]byte("x")); err != nil {
			return err
		}
		buf := make([]byte, 1)
		if _, err := c.Read(buf); err != nil {
			return err
		}
	}
	return nil
}

func TestTLSConfig(t *testing.T) {
	dir := t.TempDir()
	ca, other := newCA(t, "Test CA"), newCA(t, "Other CA")
	_, _, server := ca.issue(t, "db.test", false)
	caFile := write(t, dir, "root.crt", ca.pem)
	otherFile := write(t, dir, "other.crt", other.pem)

	for _, c := range []struct {
		name string
		cfg  ConnConfig
		ok   bool
	}{
		{"verify with its CA", ConnConfig{Host: "db.test", TLS: TLSVerify, CAFile: caFile}, true},
		{"verify with another CA", ConnConfig{Host: "db.test", TLS: TLSVerify, CAFile: otherFile}, false},
		{"verify with this computer's CAs", ConnConfig{Host: "db.test", TLS: TLSVerify}, false},
		{"verify another name", ConnConfig{Host: "elsewhere.test", TLS: TLSVerify, CAFile: caFile}, false},
		{"require with its CA, another name (verify-ca)", ConnConfig{Host: "elsewhere.test", TLS: TLSRequire, CAFile: caFile}, true},
		{"require with another CA", ConnConfig{Host: "db.test", TLS: TLSRequire, CAFile: otherFile}, false},
		{"require without a CA", ConnConfig{Host: "elsewhere.test", TLS: TLSRequire}, true},
		{"prefer", ConnConfig{Host: "elsewhere.test", TLS: TLSPrefer, CAFile: otherFile}, true},
	} {
		err := handshake(t, server, ca, false, c.cfg)
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", c.name, err)
		}
		var ua x509.UnknownAuthorityError
		if c.name == "require with another CA" && !errors.As(err, &ua) {
			t.Errorf("%s: want an unknown authority, got %T %v", c.name, err, err)
		}
	}

	// A server that asks for a client certificate gets it.
	certPEM, keyPEM, _ := ca.issue(t, "rida", true)
	certFile, keyFile := write(t, dir, "client.crt", certPEM), write(t, dir, "client.key", keyPEM)
	cfg := ConnConfig{Host: "db.test", TLS: TLSVerify, CAFile: caFile, CertFile: certFile, KeyFile: keyFile}
	if err := handshake(t, server, ca, true, cfg); err != nil {
		t.Errorf("with a client certificate: %v", err)
	}
	cfg.CertFile, cfg.KeyFile = "", ""
	if err := handshake(t, server, ca, true, cfg); err == nil {
		t.Error("a server that wants a client certificate took none")
	}
}

func TestCheckTLSFiles(t *testing.T) {
	dir := t.TempDir()
	ca := newCA(t, "Test CA")
	certPEM, keyPEM, _ := ca.issue(t, "rida", true)
	caFile := write(t, dir, "root.crt", ca.pem)
	certFile, keyFile := write(t, dir, "client.crt", certPEM), write(t, dir, "client.key", keyPEM)
	_, otherKey, _ := ca.issue(t, "someone", true)
	otherKeyFile := write(t, dir, "other.key", otherKey)
	encrypted := write(t, dir, "enc.key", []byte("-----BEGIN ENCRYPTED PRIVATE KEY-----\nAAAA\n-----END ENCRYPTED PRIVATE KEY-----\n"))
	notPEM := write(t, dir, "notes.txt", []byte("hello"))

	if err := CheckTLSFiles(caFile, certFile, keyFile); err != nil {
		t.Fatal(err)
	}
	if err := CheckTLSFiles("", "", ""); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		ca, cert, key, want string
	}{
		{filepath.Join(dir, "missing.crt"), "", "", "no such file"},
		{notPEM, "", "", "holds no PEM certificates"},
		{"", certFile, "", "choose the client certificate's key"},
		{"", "", keyFile, "choose the client certificate that goes with the key"},
		{"", certFile, otherKeyFile, "private key does not match"},
		{"", certFile, encrypted, "protected by a passphrase"},
	} {
		if err := CheckTLSFiles(c.ca, c.cert, c.key); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("CheckTLSFiles(%q, %q, %q) = %v, want %q", filepath.Base(c.ca), filepath.Base(c.cert), filepath.Base(c.key), err, c.want)
		}
	}

	home, _ := os.UserHomeDir()
	if got := ExpandHome("~/.postgresql/root.crt"); got != filepath.Join(home, ".postgresql", "root.crt") {
		t.Errorf("ExpandHome = %s", got)
	}
}
