package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/suberahq/rida/internal/backup"
	"github.com/suberahq/rida/internal/driver"
	"github.com/suberahq/rida/internal/sshtunnel"
	"github.com/suberahq/rida/internal/store"
	"github.com/wailsapp/wails/v3/pkg/application"
)

// knownHostsFiles are the files of trusted SSH host keys: Rida's own,
// where keys trusted in Rida go, then the user's, which Rida only reads.
func knownHostsFiles() []string {
	var files []string
	if dir, err := store.DefaultDir(); err == nil {
		files = append(files, filepath.Join(dir, "known_hosts"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		files = append(files, filepath.Join(home, ".ssh", "known_hosts"))
	}
	return files
}

// sshConfig is t's settings for the tunnel package.
func sshConfig(t *store.SSHTunnel, secret string) sshtunnel.Config {
	return sshtunnel.Config{
		Host: strings.TrimSpace(t.Host), Port: t.Port, User: strings.TrimSpace(t.User),
		KeyFile: strings.TrimSpace(t.KeyFile), Secret: secret, KnownHosts: knownHostsFiles(),
	}
}

// tunnelFor is the tunnel for c, not yet open, or nil when c has none.
// secret, when empty, is read from the keychain.
func tunnelFor(secrets store.Secrets, c store.Connection, secret string) (driver.Tunnel, error) {
	if c.SSH == nil || strings.TrimSpace(c.SSH.Host) == "" {
		return nil, nil
	}
	if secret == "" && c.ID != "" {
		s, err := secrets.Get(c.SSHSecretKey())
		if err != nil && !errors.Is(err, store.ErrSecretNotFound) {
			return nil, err
		}
		secret = s
	}
	return sshtunnel.New(sshConfig(c.SSH, secret)), nil
}

// savedConnConfig is the driver settings for a saved connection, with its
// password and tunnel from the keychain. The caller closes the tunnel,
// or hands it to a session that does.
func savedConnConfig(secrets store.Secrets, c store.Connection, password string) (driver.ConnConfig, error) {
	cfg := driver.ConnConfig{Host: c.Host, Port: c.Port, Database: c.Database, User: c.User, Password: password, TLS: driver.TLSMode(c.TLS),
		CAFile: c.TLSCA, CertFile: c.TLSCert, KeyFile: c.TLSKey}
	t, err := tunnelFor(secrets, c, "")
	if err != nil {
		return cfg, err
	}
	cfg.Tunnel = t
	return cfg, nil
}

// TrustHost trusts the SSH server's host key, when its fingerprint is
// the one given, which the connection test showed. It is saved in Rida's
// own known_hosts file; ~/.ssh is left as it is.
func (s *ConnectionService) TrustHost(ctx context.Context, t store.SSHTunnel, fingerprint string) error {
	if strings.TrimSpace(t.Host) == "" {
		return errors.New("give the SSH host")
	}
	files := knownHostsFiles()
	if len(files) == 0 {
		return errors.New("no folder for Rida's known SSH hosts")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := sshtunnel.Trust(ctx, sshConfig(&t, ""), fingerprint, files[0]); err != nil {
		return err
	}
	return nil
}

// forwardTarget points t, when the session goes through a tunnel, at a
// local port the tunnel carries to the database, for the engine's tools.
// The host name stays, so TLS still checks the certificate against it.
func (s *BackupService) forwardTarget(sessionID string, t *backup.Target) error {
	_, cfg, err := s.mgr.ConnConfig(sessionID)
	if err != nil || cfg.Tunnel == nil {
		return err
	}
	port := t.Port
	if port == 0 {
		port = 5432
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	local, err := cfg.Tunnel.Forward(ctx, net.JoinHostPort(t.Host, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	host, lport, err := net.SplitHostPort(local)
	if err != nil {
		return err
	}
	opts := maps.Clone(t.Options)
	if opts == nil {
		opts = map[string]string{}
	}
	opts["hostaddr"] = host
	t.Options = opts
	t.Port, err = strconv.Atoi(lport)
	return err
}

// ChooseKeyFile asks for an SSH private key, starting in ~/.ssh, and
// returns its path with ~ for the home folder; empty when cancelled.
func (s *ConnectionService) ChooseKeyFile() (string, error) {
	home, _ := os.UserHomeDir()
	start := filepath.Join(home, ".ssh")
	if st, err := os.Stat(start); err != nil || !st.IsDir() {
		start = home
	}
	path, err := application.Get().Dialog.OpenFile().
		SetTitle("Choose an SSH private key").
		SetDirectory(start).
		CanChooseFiles(true).
		ShowHiddenFiles(true).
		PromptForSingleSelection()
	if err != nil || path == "" {
		return "", err
	}
	return shownPath(path), nil
}

// ChooseCertFile asks for a certificate file: kind is "ca" for the
// authority that signs the server's certificate, "cert" for a client
// certificate, or "key" for its key. It starts in ~/.postgresql, where
// libpq looks, when there is one. It returns "" when nothing is chosen.
func (s *ConnectionService) ChooseCertFile(kind string) (string, error) {
	title := map[string]string{
		"ca":   "Choose the CA certificate that signs the server's",
		"cert": "Choose the client certificate",
		"key":  "Choose the client certificate's key",
	}[kind]
	if title == "" {
		return "", fmt.Errorf("unknown certificate kind %q", kind)
	}
	home, _ := os.UserHomeDir()
	start := filepath.Join(home, ".postgresql")
	if st, err := os.Stat(start); err != nil || !st.IsDir() {
		start = home
	}
	path, err := application.Get().Dialog.OpenFile().
		SetTitle(title).
		SetDirectory(start).
		CanChooseFiles(true).
		ShowHiddenFiles(true).
		PromptForSingleSelection()
	if err != nil || path == "" {
		return "", err
	}
	return shownPath(path), nil
}

// ChooseDatabaseFile asks for a database file, such as an SQLite one. Any
// file can be chosen, since their names end in .db, .sqlite, .sqlite3 or
// nothing at all; opening it says when it is not a database. It returns ""
// when nothing is chosen.
func (s *ConnectionService) ChooseDatabaseFile() (string, error) {
	home, _ := os.UserHomeDir()
	path, err := application.Get().Dialog.OpenFile().
		SetTitle("Choose a database file").
		SetDirectory(home).
		CanChooseFiles(true).
		PromptForSingleSelection()
	if err != nil || path == "" {
		return "", err
	}
	return shownPath(path), nil
}
