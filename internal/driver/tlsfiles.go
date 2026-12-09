package driver

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ExpandHome is p with a leading ~ as the home folder.
func ExpandHome(p string) string {
	p = strings.TrimSpace(p)
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p[1:], "/"))
		}
	}
	return p
}

// LoadCA reads a PEM file of certificate authorities, such as a cloud
// provider's bundle.
func LoadCA(path string) (*x509.CertPool, error) {
	b, err := os.ReadFile(ExpandHome(path))
	if err != nil {
		return nil, fmt.Errorf("the CA certificate: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(b) {
		return nil, fmt.Errorf("the CA certificate %s holds no PEM certificates", filepath.Base(path))
	}
	return pool, nil
}

// LoadClientCert reads a client certificate and its key, both PEM.
func LoadClientCert(certFile, keyFile string) (tls.Certificate, error) {
	switch {
	case certFile == "":
		return tls.Certificate{}, errors.New("choose the client certificate that goes with the key")
	case keyFile == "":
		return tls.Certificate{}, errors.New("choose the client certificate's key")
	}
	key, err := os.ReadFile(ExpandHome(keyFile))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("the client key: %w", err)
	}
	if blk, _ := pem.Decode(key); blk != nil && (strings.Contains(blk.Type, "ENCRYPTED") || blk.Headers["Proc-Type"] != "") {
		return tls.Certificate{}, fmt.Errorf("the client key %s is protected by a passphrase; Rida needs one without", filepath.Base(keyFile))
	}
	cert, err := os.ReadFile(ExpandHome(certFile))
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("the client certificate: %w", err)
	}
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("the client certificate and key: %w", err)
	}
	return pair, nil
}

// CheckTLSFiles reports what is wrong with a connection's certificate
// files, before they are saved or used.
func CheckTLSFiles(caFile, certFile, keyFile string) error {
	if caFile != "" {
		if _, err := LoadCA(caFile); err != nil {
			return err
		}
	}
	if certFile != "" || keyFile != "" {
		if _, err := LoadClientCert(certFile, keyFile); err != nil {
			return err
		}
	}
	return nil
}

// TLSConfig is how to start TLS with cfg's server, as libpq would with
// the same settings: TLSVerify checks the certificate and the host name;
// TLSRequire with a CA file checks the certificate only (verify-ca);
// otherwise the connection is encrypted without checking who answers.
func (cfg ConnConfig) TLSConfig() (*tls.Config, error) {
	tc := &tls.Config{ServerName: cfg.Host}
	if cfg.CAFile != "" {
		pool, err := LoadCA(cfg.CAFile)
		if err != nil {
			return nil, err
		}
		tc.RootCAs = pool
	}
	if cfg.CertFile != "" || cfg.KeyFile != "" {
		pair, err := LoadClientCert(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			return nil, err
		}
		tc.Certificates = []tls.Certificate{pair}
	}
	switch {
	case cfg.TLS == TLSVerify:
	case cfg.TLS == TLSRequire && tc.RootCAs != nil:
		roots := tc.RootCAs
		tc.InsecureSkipVerify = true
		tc.VerifyPeerCertificate = func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("the server sent no certificate")
			}
			certs := make([]*x509.Certificate, len(raw))
			for i, r := range raw {
				c, err := x509.ParseCertificate(r)
				if err != nil {
					return err
				}
				certs[i] = c
			}
			inter := x509.NewCertPool()
			for _, c := range certs[1:] {
				inter.AddCert(c)
			}
			_, err := certs[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter})
			return err
		}
	default:
		tc.InsecureSkipVerify = true
	}
	return tc, nil
}
