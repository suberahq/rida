package sshtunnel

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// server is an SSH server that forwards direct-tcpip channels, as a
// bastion does.
type server struct {
	addr     string
	hostKey  ssh.Signer
	password string
	userKey  ssh.PublicKey
	logins   atomic.Int32
	conns    chan net.Conn
	// alias maps names only the server knows, as on a private network.
	alias map[string]string
}

func newServer(t *testing.T) *server {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostKey, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	s := &server{hostKey: hostKey, password: "bastion-pass", conns: make(chan net.Conn, 16)}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if string(pw) == s.password {
				return nil, nil
			}
			return nil, errors.New("wrong password")
		},
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if s.userKey != nil && bytes.Equal(key.Marshal(), s.userKey.Marshal()) {
				return nil, nil
			}
			return nil, errors.New("unknown key")
		},
	}
	cfg.AddHostKey(hostKey)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	s.addr = l.Addr().String()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s.conns <- c
			go s.serve(c, cfg)
		}
	}()
	return s
}

func (s *server) serve(c net.Conn, cfg *ssh.ServerConfig) {
	_, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		_ = c.Close()
		return
	}
	s.logins.Add(1)
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "direct-tcpip" {
			_ = nc.Reject(ssh.UnknownChannelType, "no")
			continue
		}
		var p struct {
			Host       string
			Port       uint32
			OriginHost string
			OriginPort uint32
		}
		if err := ssh.Unmarshal(nc.ExtraData(), &p); err != nil {
			_ = nc.Reject(ssh.ConnectionFailed, err.Error())
			continue
		}
		host := p.Host
		if a, ok := s.alias[host]; ok {
			host = a
		}
		target, err := net.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(int(p.Port))))
		if err != nil {
			_ = nc.Reject(ssh.ConnectionFailed, err.Error())
			continue
		}
		ch, creqs, err := nc.Accept()
		if err != nil {
			_ = target.Close()
			continue
		}
		go ssh.DiscardRequests(creqs)
		go func() {
			defer ch.Close()
			defer target.Close()
			done := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(target, ch); done <- struct{}{} }()
			go func() { _, _ = io.Copy(ch, target); done <- struct{}{} }()
			<-done
		}()
	}
}

// echo is a TCP server, standing in for the database, that sends back
// what it is sent.
func echo(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	return l.Addr().String()
}

// hermetic keeps the user's SSH agent and keys out of the test.
func hermetic(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	return home
}

func (s *server) config(t *testing.T, known string) Config {
	host, port, _ := net.SplitHostPort(s.addr)
	p, _ := strconv.Atoi(port)
	return Config{Host: host, Port: p, User: "deploy", Secret: s.password, KnownHosts: []string{known}}
}

func roundTrip(t *testing.T, c net.Conn) {
	t.Helper()
	defer c.Close()
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatal(err)
	}
	if string(got) != "ping" {
		t.Fatalf("got %q back", got)
	}
}

func TestUnknownHostThenTrust(t *testing.T) {
	hermetic(t)
	s := newServer(t)
	known := filepath.Join(t.TempDir(), "known_hosts")
	cfg := s.config(t, known)
	ctx := context.Background()

	tun := New(cfg)
	err := tun.Start(ctx)
	var unknown *UnknownHostError
	if !errors.As(err, &unknown) {
		t.Fatalf("Start = %v, want UnknownHostError", err)
	}
	want := ssh.FingerprintSHA256(s.hostKey.PublicKey())
	if unknown.Fingerprint != want {
		t.Fatalf("fingerprint %s, want %s", unknown.Fingerprint, want)
	}
	if s.logins.Load() != 0 {
		t.Fatal("logged in to an unknown host")
	}

	if err := Trust(ctx, cfg, "SHA256:not-the-key", known); err == nil {
		t.Fatal("trusted a key whose fingerprint did not match")
	}
	if _, err := os.Stat(known); !os.IsNotExist(err) {
		t.Fatal("wrote known_hosts for a mismatched fingerprint")
	}
	if err := Trust(ctx, cfg, want, known); err != nil {
		t.Fatal(err)
	}

	tun = New(cfg)
	defer tun.Close()
	target := echo(t)
	conn, err := tun.Dial(ctx, "tcp", target)
	if err != nil {
		t.Fatal(err)
	}
	if got := conn.RemoteAddr().String(); got != target {
		t.Fatalf("RemoteAddr %s, want %s", got, target)
	}
	roundTrip(t, conn)
}

// trusted returns a known_hosts file that trusts s.
func trusted(t *testing.T, s *server) string {
	t.Helper()
	known := filepath.Join(t.TempDir(), "known_hosts")
	if err := Trust(context.Background(), s.config(t, known), ssh.FingerprintSHA256(s.hostKey.PublicKey()), known); err != nil {
		t.Fatal(err)
	}
	return known
}

func TestChangedHostKey(t *testing.T) {
	hermetic(t)
	s := newServer(t)
	known := trusted(t, s)
	other := newServer(t)
	// The same address, another key: point the trusted line at other.
	b, _ := os.ReadFile(known)
	if err := os.WriteFile(known, []byte(strings.Replace(string(b), s.addr[strings.LastIndex(s.addr, ":")+1:], other.addr[strings.LastIndex(other.addr, ":")+1:], 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	err := New(other.config(t, known)).Start(context.Background())
	var changed *ChangedHostError
	if !errors.As(err, &changed) {
		t.Fatalf("Start = %v, want ChangedHostError", err)
	}
	if changed.Line != 1 || changed.File != known {
		t.Fatalf("known key at %s:%d", changed.File, changed.Line)
	}
}

func TestWrongPassword(t *testing.T) {
	hermetic(t)
	s := newServer(t)
	cfg := s.config(t, trusted(t, s))
	cfg.Secret = "nope"
	err := New(cfg).Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "did not accept the key or password for deploy") {
		t.Fatalf("Start = %v", err)
	}
	if strings.Contains(err.Error(), "nope") {
		t.Fatal("the error holds the password")
	}
}

func TestKeyFile(t *testing.T) {
	hermetic(t)
	s := newServer(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s.userKey, _ = ssh.NewPublicKey(pub)
	block, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "test", []byte("open sesame"))
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := s.config(t, trusted(t, s))
	cfg.KeyFile = keyFile

	for _, secret := range []string{"", "wrong"} {
		cfg.Secret = secret
		if err := New(cfg).Start(context.Background()); !errors.Is(err, ErrPassphrase) {
			t.Fatalf("passphrase %q: Start = %v, want ErrPassphrase", secret, err)
		}
	}
	cfg.Secret = "open sesame"
	tun := New(cfg)
	defer tun.Close()
	if err := tun.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestForward(t *testing.T) {
	hermetic(t)
	s := newServer(t)
	tun := New(s.config(t, trusted(t, s)))
	ctx := context.Background()
	target := echo(t)
	local, err := tun.Forward(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(local, "127.0.0.1:") {
		t.Fatalf("forwarded on %s", local)
	}
	again, _ := tun.Forward(ctx, target)
	if again != local {
		t.Fatalf("a second forward to the same address opened %s, not %s", again, local)
	}
	for range 3 {
		c, err := net.Dial("tcp", local)
		if err != nil {
			t.Fatal(err)
		}
		roundTrip(t, c)
	}
	if n := s.logins.Load(); n != 1 {
		t.Fatalf("logged in %d times, want once", n)
	}

	if err := tun.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := net.Dial("tcp", local); err == nil {
		t.Fatal("the forwarded port is open after Close")
	}
	if _, err := tun.Dial(ctx, "tcp", target); !errors.Is(err, ErrClosed) {
		t.Fatalf("Dial after Close = %v", err)
	}
}

func TestReopensAfterDrop(t *testing.T) {
	hermetic(t)
	s := newServer(t)
	tun := New(s.config(t, trusted(t, s)))
	defer tun.Close()
	ctx := context.Background()
	target := echo(t)
	c, err := tun.Dial(ctx, "tcp", target)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, c)
	// Drop the SSH connection from the server's side, as a network does.
	// Trust's look at the host key was a connection too; close them all.
	for len(s.conns) > 0 {
		(<-s.conns).Close()
	}
	for i := 0; ; i++ {
		c, err = tun.Dial(ctx, "tcp", target)
		if err == nil {
			break
		}
		if i > 50 {
			t.Fatalf("did not reopen: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	roundTrip(t, c)
	if n := s.logins.Load(); n != 2 {
		t.Fatalf("logged in %d times, want twice", n)
	}
}

// The trusted line is for the host and port, as OpenSSH writes it.
func TestTrustLine(t *testing.T) {
	hermetic(t)
	s := newServer(t)
	b, err := os.ReadFile(trusted(t, s))
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(s.addr)
	if !strings.HasPrefix(string(b), "[127.0.0.1]:"+port+" ssh-ed25519 ") {
		t.Fatalf("known_hosts line %q", b)
	}
}
