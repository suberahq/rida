// Package sshtunnel carries a database connection through an SSH server,
// such as a bastion in front of a private network.
//
// A Tunnel opens one SSH connection and dials the database from the far
// end for each connection the driver makes. Tools run as their own
// processes, such as pg_dump, get a local port that forwards to the
// database instead.
//
// The server's host key must be in a known_hosts file. Rida never writes
// to ~/.ssh: keys the user trusts in Rida go to Rida's own file, which is
// read with the user's.
package sshtunnel

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/suberahq/rida/internal/driver"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Config says how to reach and log in to the SSH server.
type Config struct {
	Host string
	// Port is the SSH port; 22 when zero.
	Port int
	User string
	// KeyFile is a private key's path, where ~ is the home folder. When
	// empty, the SSH agent and the default keys in ~/.ssh are tried.
	KeyFile string
	// Secret is the passphrase that unlocks the key, or the account's
	// password when no key is used.
	Secret string
	// KnownHosts are the files of trusted host keys. Trust writes to the
	// first.
	KnownHosts []string
}

// Addr is the server's address, as host:port.
func (c Config) Addr() string {
	port := c.Port
	if port == 0 {
		port = 22
	}
	return net.JoinHostPort(c.Host, strconv.Itoa(port))
}

var (
	// dialTimeout bounds reaching the SSH server and logging in.
	dialTimeout = 15 * time.Second
	// keepAlive is how often an idle tunnel checks the server is there,
	// so a dropped connection is noticed and opened again.
	keepAlive = 30 * time.Second
)

// UnknownHostError is returned when the server's host key is in no
// known_hosts file. Trust the key, after checking its fingerprint, to
// connect.
type UnknownHostError struct {
	Addr        string
	Fingerprint string
}

func (e *UnknownHostError) Error() string {
	return fmt.Sprintf("%s is not a known SSH host; its key's fingerprint is %s", e.Addr, e.Fingerprint)
}

func (e *UnknownHostError) Advice() driver.Advice {
	return driver.Advice{
		Title: "Rida does not know this SSH server yet",
		Detail: fmt.Sprintf("Its host key's fingerprint is %s. Check it is the server's own, with whoever runs it or with ssh-keyscan from a network you trust, then trust it. Rida keeps trusted keys in its own file and reads ~/.ssh/known_hosts too.",
			e.Fingerprint),
		Fix:         driver.FixTrustHost,
		Fingerprint: e.Fingerprint,
	}
}

// ChangedHostError is returned when the server's host key is not the one
// a known_hosts file has for it, which happens when the server was
// reinstalled, or when something is pretending to be it.
type ChangedHostError struct {
	Addr        string
	Fingerprint string
	// File and Line are where the known key is.
	File string
	Line int
}

func (e *ChangedHostError) Error() string {
	return fmt.Sprintf("the SSH host key of %s has changed; it is now %s, not the one in %s line %d",
		e.Addr, e.Fingerprint, e.File, e.Line)
}

func (e *ChangedHostError) Advice() driver.Advice {
	return driver.Advice{
		Title: "The SSH server's host key has changed",
		Detail: fmt.Sprintf("It is now %s, not the key in %s, line %d. If the server was rebuilt, remove that line and try again. If not, something may be pretending to be it, so Rida did not log in.",
			e.Fingerprint, e.File, e.Line),
	}
}

// advised is an error with advice for the connection test.
type advised struct {
	err    error
	advice driver.Advice
}

func (e *advised) Error() string         { return e.err.Error() }
func (e *advised) Unwrap() error         { return e.err }
func (e *advised) Advice() driver.Advice { return e.advice }

// ErrPassphrase is returned when the key is encrypted and no passphrase,
// or the wrong one, was given.
var ErrPassphrase = errors.New("the SSH key needs its passphrase")

// ErrClosed is returned by a closed Tunnel.
var ErrClosed = errors.New("the SSH tunnel is closed")

// Tunnel is an SSH connection that dials on the server's side. It opens
// when first used and again if the connection drops. It is safe for
// concurrent use.
type Tunnel struct {
	cfg Config

	mu       sync.Mutex
	client   *ssh.Client
	forwards map[string]net.Listener
	closed   bool
}

var _ driver.Tunnel = (*Tunnel)(nil)

// New returns a tunnel that is not yet open.
func New(cfg Config) *Tunnel {
	return &Tunnel{cfg: cfg, forwards: map[string]net.Listener{}}
}

// Name is the SSH server, as host:port.
func (t *Tunnel) Name() string { return t.cfg.Addr() }

// Start opens the SSH connection, unless it is open.
func (t *Tunnel) Start(ctx context.Context) error {
	_, err := t.ssh(ctx)
	return err
}

// ssh returns the open client, opening it when needed.
func (t *Tunnel) ssh(ctx context.Context) (*ssh.Client, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, ErrClosed
	}
	if t.client != nil {
		return t.client, nil
	}
	c, err := dial(ctx, t.cfg)
	if err != nil {
		return nil, err
	}
	t.client = c
	go t.watch(c)
	return c, nil
}

// watch keeps c alive and forgets it when it closes, so the next use
// opens a new one.
func (t *Tunnel) watch(c *ssh.Client) {
	done := make(chan struct{})
	go func() {
		_ = c.Wait()
		close(done)
	}()
	tick := time.NewTicker(keepAlive)
	defer tick.Stop()
	for {
		select {
		case <-done:
			t.forget(c)
			return
		case <-tick.C:
			if _, _, err := c.SendRequest("keepalive@openssh.com", true, nil); err != nil {
				_ = c.Close()
			}
		}
	}
}

func (t *Tunnel) forget(c *ssh.Client) {
	t.mu.Lock()
	if t.client == c {
		t.client = nil
	}
	t.mu.Unlock()
}

// Dial connects to addr, as the SSH server reaches it. Host names are
// looked up there, so names on the private network work.
func (t *Tunnel) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	c, err := t.ssh(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := c.DialContext(ctx, network, addr)
	if err != nil {
		return nil, fmt.Errorf("through the SSH tunnel: %w", err)
	}
	// SSH reports a zero address; a driver that dials the server again,
	// as Postgres does to cancel a query, needs the one it asked for.
	return remoteConn{Conn: conn, remote: remoteAddr{network, addr}}, nil
}

type remoteConn struct {
	net.Conn
	remote net.Addr
}

func (c remoteConn) RemoteAddr() net.Addr { return c.remote }

type remoteAddr struct{ network, addr string }

func (a remoteAddr) Network() string { return a.network }
func (a remoteAddr) String() string  { return a.addr }

// Forward returns a local address, on 127.0.0.1, whose connections are
// carried to addr through the tunnel. The port stays open until Close.
func (t *Tunnel) Forward(ctx context.Context, addr string) (string, error) {
	if err := t.Start(ctx); err != nil {
		return "", err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return "", ErrClosed
	}
	if l, ok := t.forwards[addr]; ok {
		return l.Addr().String(), nil
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	t.forwards[addr] = l
	go t.serve(l, addr)
	return l.Addr().String(), nil
}

func (t *Tunnel) serve(l net.Listener, addr string) {
	for {
		local, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer local.Close()
			ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
			remote, err := t.Dial(ctx, "tcp", addr)
			cancel()
			if err != nil {
				return
			}
			defer remote.Close()
			done := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(remote, local); done <- struct{}{} }()
			go func() { _, _ = io.Copy(local, remote); done <- struct{}{} }()
			<-done
		}()
	}
}

// Close closes the SSH connection and the forwarded ports. Connections
// made through the tunnel close with it.
func (t *Tunnel) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	t.closed = true
	for _, l := range t.forwards {
		_ = l.Close()
	}
	t.forwards = nil
	if t.client != nil {
		err := t.client.Close()
		t.client = nil
		return err
	}
	return nil
}

// dial opens and logs in to the SSH server.
func dial(ctx context.Context, cfg Config) (*ssh.Client, error) {
	if cfg.Host == "" {
		return nil, errors.New("give the SSH host")
	}
	auth, closeAgent, err := authMethods(cfg)
	if errors.Is(err, ErrPassphrase) {
		return nil, &advised{err, driver.Advice{
			Title:  "The SSH key needs its passphrase",
			Detail: "The key is encrypted. Enter its passphrase in SSH passphrase; it is saved in the system keychain.",
		}}
	}
	if err != nil {
		return nil, err
	}
	defer closeAgent()
	check, err := hostKeyCheck(cfg.KnownHosts)
	if err != nil {
		return nil, err
	}
	user := cfg.User
	if user == "" {
		user = currentUser()
	}
	sc := &ssh.ClientConfig{
		User:            user,
		Auth:            auth,
		HostKeyCallback: check,
		Timeout:         dialTimeout,
	}
	addr := cfg.Addr()
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(dctx, "tcp", addr)
	if err != nil {
		return nil, &advised{fmt.Errorf("reach the SSH server %s: %w", addr, err), driver.Advice{
			Title:  "Could not reach the SSH server",
			Detail: fmt.Sprintf("Nothing answered at %s. Check the SSH host and port, and that this computer can reach it, such as over the VPN. %s", addr, err),
		}}
	}
	// The handshake has no context; close the socket to stop it.
	stop := context.AfterFunc(dctx, func() { _ = conn.Close() })
	c, chans, reqs, err := ssh.NewClientConn(conn, addr, sc)
	stop()
	if err != nil {
		_ = conn.Close()
		return nil, loginError(err, user, addr)
	}
	return ssh.NewClient(c, chans, reqs), nil
}

// loginError keeps the host key errors as they are and words the rest.
func loginError(err error, user, addr string) error {
	var unknown *UnknownHostError
	var changed *ChangedHostError
	switch {
	case errors.As(err, &unknown), errors.As(err, &changed):
		return err
	case strings.Contains(err.Error(), "unable to authenticate"):
		return &advised{fmt.Errorf("the SSH server %s did not accept the key or password for %s", addr, user), driver.Advice{
			Title:  "The SSH server refused the login",
			Detail: fmt.Sprintf("It did not accept the key or password for %s. Check the SSH user, and that the key is in that account's authorized_keys. With no key file, Rida tries the SSH agent and the keys in ~/.ssh.", user),
		}}
	}
	return fmt.Errorf("log in to the SSH server %s: %w", addr, err)
}

// authMethods are the ways to log in, best first. The returned func
// closes the agent's socket.
func authMethods(cfg Config) ([]ssh.AuthMethod, func(), error) {
	var methods []ssh.AuthMethod
	closeAgent := func() {}
	if cfg.KeyFile != "" {
		signer, err := loadKey(expandHome(cfg.KeyFile), cfg.Secret)
		if err != nil {
			return nil, closeAgent, err
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, closeAgent, nil
	}
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		if c, err := net.Dial("unix", sock); err == nil {
			closeAgent = func() { _ = c.Close() }
			methods = append(methods, ssh.PublicKeysCallback(agent.NewClient(c).Signers))
		}
	}
	var signers []ssh.Signer
	for _, name := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
		path := filepath.Join(homeDir(), ".ssh", name)
		if _, err := os.Stat(path); err != nil {
			continue
		}
		// A default key that needs a passphrase, when the secret is the
		// password, is skipped rather than failing the login.
		if s, err := loadKey(path, cfg.Secret); err == nil {
			signers = append(signers, s)
		}
	}
	if len(signers) > 0 {
		methods = append(methods, ssh.PublicKeys(signers...))
	}
	if cfg.Secret != "" {
		secret := cfg.Secret
		methods = append(methods,
			ssh.Password(secret),
			ssh.KeyboardInteractive(func(_, _ string, questions []string, _ []bool) ([]string, error) {
				answers := make([]string, len(questions))
				for i := range answers {
					answers[i] = secret
				}
				return answers, nil
			}))
	}
	return methods, closeAgent, nil
}

func loadKey(path, passphrase string) (ssh.Signer, error) {
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the SSH key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(pem)
	var missing *ssh.PassphraseMissingError
	if errors.As(err, &missing) {
		if passphrase == "" {
			return nil, ErrPassphrase
		}
		signer, err = ssh.ParsePrivateKeyWithPassphrase(pem, []byte(passphrase))
		if errors.Is(err, x509.IncorrectPasswordError) {
			return nil, ErrPassphrase
		}
	}
	if err != nil {
		return nil, fmt.Errorf("read the SSH key %s: %w", filepath.Base(path), err)
	}
	return signer, nil
}

// hostKeyCheck accepts keys found in the files that exist, and returns
// UnknownHostError or ChangedHostError for the rest.
func hostKeyCheck(files []string) (ssh.HostKeyCallback, error) {
	var present []string
	for _, f := range files {
		if _, err := os.Stat(f); err == nil {
			present = append(present, f)
		}
	}
	var known ssh.HostKeyCallback
	if len(present) > 0 {
		cb, err := knownhosts.New(present...)
		if err != nil {
			return nil, fmt.Errorf("read known SSH hosts: %w", err)
		}
		known = cb
	}
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		if known == nil {
			return &UnknownHostError{Addr: hostname, Fingerprint: ssh.FingerprintSHA256(key)}
		}
		err := known(hostname, remote, key)
		var ke *knownhosts.KeyError
		if errors.As(err, &ke) {
			if len(ke.Want) == 0 {
				return &UnknownHostError{Addr: hostname, Fingerprint: ssh.FingerprintSHA256(key)}
			}
			return &ChangedHostError{
				Addr: hostname, Fingerprint: ssh.FingerprintSHA256(key),
				File: ke.Want[0].Filename, Line: ke.Want[0].Line,
			}
		}
		return err
	}, nil
}

// HostKey fetches the server's host key without logging in, for the user
// to check its fingerprint before trusting it.
func HostKey(ctx context.Context, cfg Config) (ssh.PublicKey, error) {
	var got ssh.PublicKey
	sc := &ssh.ClientConfig{
		User: "rida",
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			got = key
			return errStopAfterKey
		},
		Timeout: dialTimeout,
	}
	addr := cfg.Addr()
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(dctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("reach the SSH server %s: %w", addr, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(dctx, func() { _ = conn.Close() })
	defer stop()
	_, _, _, err = ssh.NewClientConn(conn, addr, sc)
	if got == nil {
		return nil, fmt.Errorf("get the SSH host key of %s: %w", addr, err)
	}
	return got, nil
}

var errStopAfterKey = errors.New("stop after the host key")

// Trust fetches the server's host key and, when its fingerprint is the
// one given, adds it to file. The fingerprint is the one the user saw, so
// a key that changed in between is not trusted.
func Trust(ctx context.Context, cfg Config, fingerprint, file string) error {
	key, err := HostKey(ctx, cfg)
	if err != nil {
		return err
	}
	if got := ssh.FingerprintSHA256(key); got != fingerprint {
		return fmt.Errorf("the host key of %s is now %s, not %s; nothing was trusted", cfg.Addr(), got, fingerprint)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	line := knownhosts.Line([]string{knownhosts.Normalize(cfg.Addr())}, key)
	if _, err := f.WriteString(line + "\n"); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// Fingerprint is a key's SHA256 fingerprint, as ssh-keygen -l shows it.
func Fingerprint(key ssh.PublicKey) string { return ssh.FingerprintSHA256(key) }

func expandHome(path string) string {
	if path == "~" {
		return homeDir()
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(homeDir(), path[2:])
	}
	return path
}

func homeDir() string {
	h, _ := os.UserHomeDir()
	return h
}

func currentUser() string {
	for _, k := range []string{"USER", "USERNAME", "LOGNAME"} {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return "root"
}
