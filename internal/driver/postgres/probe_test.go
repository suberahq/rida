package postgres

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/suberahq/rida/internal/driver"
)

func TestTLSModes(t *testing.T) {
	cfg := driver.ConnConfig{Host: "db.example.com", User: "rida"}
	for _, c := range []struct {
		mode               driver.TLSMode
		tls, verify, plain bool
	}{
		{driver.TLSPrefer, true, false, true},
		{driver.TLSRequire, true, false, false},
		{driver.TLSVerify, true, true, false},
		{driver.TLSOff, false, false, true},
	} {
		cfg.TLS = c.mode
		p, err := connConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}
		// pgx tries TLS first, then without it as a fallback when allowed.
		hasTLS := p.TLSConfig != nil
		verify := hasTLS && !p.TLSConfig.InsecureSkipVerify
		plain := !hasTLS || len(p.Fallbacks) > 0 && p.Fallbacks[len(p.Fallbacks)-1].TLSConfig == nil
		if hasTLS != c.tls || verify != c.verify || plain != c.plain {
			t.Errorf("%q: tls %v, verify %v, plain fallback %v", c.mode, hasTLS, verify, plain)
		}
	}
	// Options win: the benchmark turns TLS off whatever the mode.
	cfg.TLS, cfg.Options = driver.TLSVerify, map[string]string{"sslmode": "disable"}
	if p, _ := connConfig(cfg); p.TLSConfig != nil {
		t.Error("sslmode in Options did not win")
	}
}

func TestTLSFilesReachPgx(t *testing.T) {
	// A self-signed CA, written under the home folder's stand-in so ~ is
	// expanded the way the form saves paths.
	home := t.TempDir()
	t.Setenv("HOME", home)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "CA"}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	_ = os.WriteFile(filepath.Join(home, "root.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)

	cfg := driver.ConnConfig{Host: "db.example.com", User: "rida", TLS: driver.TLSVerify, CAFile: "~/root.crt"}
	p, err := connConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if p.TLSConfig == nil || p.TLSConfig.RootCAs == nil || p.TLSConfig.InsecureSkipVerify {
		t.Fatalf("verify with a CA: %+v", p.TLSConfig)
	}
	// Require with a CA checks the chain, as libpq's verify-ca.
	cfg.TLS = driver.TLSRequire
	if p, err = connConfig(cfg); err != nil || p.TLSConfig.RootCAs == nil || p.TLSConfig.VerifyPeerCertificate == nil {
		t.Fatalf("require with a CA: %+v %v", p.TLSConfig, err)
	}
	// With TLS off, the files are not read.
	cfg.TLS, cfg.CAFile = driver.TLSOff, "~/missing.crt"
	if _, err := connConfig(cfg); err != nil {
		t.Errorf("TLS off read the CA file: %v", err)
	}
}
