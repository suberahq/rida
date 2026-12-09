package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Connection is a saved connection without its password, which lives in the
// keychain under SecretKey().
//
// The spike keeps these in a JSON file; phase 1 moves them into the local
// SQLite metadata store.
type Connection struct {
	ID string `json:"id"`
	// Name is what the user calls the connection. It is required and unique,
	// ignoring case, among saved connections.
	Name     string `json:"name"`
	Driver   string `json:"driver"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Database string `json:"database"`
	User     string `json:"user"`
	// Environment says what the database is for. Safety defaults will follow
	// from it, so the app asks for one; connections saved before it existed
	// have none.
	Environment Environment `json:"environment"`
	// TLS is the driver's TLS mode: "" (when the server offers it),
	// "require", "verify" or "off".
	TLS string `json:"tls,omitempty"`
	// TLSCA is a PEM file of the authorities that may sign the server's
	// certificate, such as a cloud provider's bundle. TLSCert and TLSKey
	// are a client certificate. They are paths on this computer; ~ is the
	// home folder.
	TLSCA   string `json:"tlsCa,omitempty"`
	TLSCert string `json:"tlsCert,omitempty"`
	TLSKey  string `json:"tlsKey,omitempty"`
	// SSH, when set, is the SSH server the connection goes through, such
	// as a bastion in front of a private network.
	SSH *SSHTunnel `json:"ssh,omitempty"`
	// LastUsed is when Rida last connected with it; zero if never.
	LastUsed time.Time `json:"lastUsed,omitzero"`
}

// SSHTunnel is how to reach a database through an SSH server. The key's
// passphrase, or the account's password, is in the keychain under
// SSHSecretKey().
type SSHTunnel struct {
	Host string `json:"host"`
	// Port is the SSH port; 22 when zero.
	Port int    `json:"port,omitempty"`
	User string `json:"user,omitempty"`
	// KeyFile is the private key's path. Empty tries the SSH agent, then
	// the usual keys in ~/.ssh.
	KeyFile string `json:"keyFile,omitempty"`
}

// Environment is what a connection's database is for.
type Environment string

const (
	EnvLocal      Environment = "local"
	EnvStaging    Environment = "staging"
	EnvProduction Environment = "production"
)

// Valid reports whether e is one of the known environments.
func (e Environment) Valid() bool {
	return e == EnvLocal || e == EnvStaging || e == EnvProduction
}

// ErrBadEnvironment is returned by Save for an unknown environment.
var ErrBadEnvironment = errors.New("unknown environment")

// ErrNotFound is returned for an ID no saved connection has.
var ErrNotFound = errors.New("no saved connection with this ID")

// SecretKey is the keychain key of the connection's password.
func (c Connection) SecretKey() string { return "connection:" + c.ID }

// SSHSecretKey names the keychain entry for the SSH key's passphrase or
// the SSH password.
func (c Connection) SSHSecretKey() string { return "connection-ssh:" + c.ID }

// ErrNameRequired and ErrNameTaken are returned by Check and Save.
var (
	ErrNameRequired = errors.New("give the connection a name")
	ErrNameTaken    = errors.New("another saved connection already has this name")
)

// defaultName names connections saved before names existed.
func (c Connection) defaultName() string {
	switch {
	case c.Database != "" && c.Host != "":
		return c.Database + " on " + c.Host
	case c.Database != "":
		return c.Database
	case c.Host != "":
		return c.Host
	}
	return "Connection " + c.ID
}

// Connections persists saved connections in a JSON file.
type Connections struct {
	path string
	mu   sync.Mutex
}

// NewConnections stores connections in dir, creating it if needed.
func NewConnections(dir string) (*Connections, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Connections{path: filepath.Join(dir, "connections.json")}, nil
}

// DefaultDir is the per-user config directory for this app.
func DefaultDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "rida"), nil
}

func (c *Connections) List() ([]Connection, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.load()
}

// Check reports whether conn could be saved: it needs a name that no other
// saved connection uses.
func (c *Connections) Check(conn Connection) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	all, err := c.load()
	if err != nil {
		return err
	}
	return checkName(all, conn)
}

func checkName(all []Connection, conn Connection) error {
	name := strings.TrimSpace(conn.Name)
	if name == "" {
		return ErrNameRequired
	}
	for _, other := range all {
		if other.ID != conn.ID && strings.EqualFold(strings.TrimSpace(other.Name), name) {
			return fmt.Errorf("%w: %q", ErrNameTaken, name)
		}
	}
	return nil
}

// Save adds or replaces a connection by ID. Surrounding spaces are trimmed
// from the name. A zero LastUsed keeps the one already saved.
func (c *Connections) Save(conn Connection) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	all, err := c.load()
	if err != nil {
		return err
	}
	conn.Name = strings.TrimSpace(conn.Name)
	if err := checkName(all, conn); err != nil {
		return err
	}
	if conn.Environment != "" && !conn.Environment.Valid() {
		return fmt.Errorf("%w: %q", ErrBadEnvironment, conn.Environment)
	}
	replaced := false
	for i := range all {
		if all[i].ID == conn.ID {
			if conn.LastUsed.IsZero() {
				conn.LastUsed = all[i].LastUsed
			}
			all[i], replaced = conn, true
		}
	}
	if !replaced {
		all = append(all, conn)
	}
	return c.write(all)
}

// Get returns the saved connection with this ID.
func (c *Connections) Get(id string) (Connection, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	all, err := c.load()
	if err != nil {
		return Connection{}, err
	}
	for _, conn := range all {
		if conn.ID == id {
			return conn, nil
		}
	}
	return Connection{}, ErrNotFound
}

// Delete removes the saved connection with this ID.
func (c *Connections) Delete(id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	all, err := c.load()
	if err != nil {
		return err
	}
	kept := all[:0]
	for _, conn := range all {
		if conn.ID != id {
			kept = append(kept, conn)
		}
	}
	if len(kept) == len(all) {
		return ErrNotFound
	}
	return c.write(kept)
}

// CopyName is a name for a copy of the connection named name that no saved
// connection uses: "Production copy", then "Production copy 2" and so on.
func (c *Connections) CopyName(name string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	all, err := c.load()
	if err != nil {
		return "", err
	}
	used := map[string]bool{}
	for _, conn := range all {
		used[strings.ToLower(strings.TrimSpace(conn.Name))] = true
	}
	base := strings.TrimSpace(name) + " copy"
	candidate := base
	for n := 2; used[strings.ToLower(candidate)]; n++ {
		candidate = fmt.Sprintf("%s %d", base, n)
	}
	return candidate, nil
}

// write replaces the file with all, atomically.
func (c *Connections) write(all []Connection) error {
	b, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}

func (c *Connections) load() ([]Connection, error) {
	b, err := os.ReadFile(c.path)
	if errors.Is(err, fs.ErrNotExist) {
		return []Connection{}, nil
	}
	if err != nil {
		return nil, err
	}
	var all []Connection
	if err := json.Unmarshal(b, &all); err != nil {
		return nil, fmt.Errorf("read %s: %w", c.path, err)
	}
	nameMissingConnections(all)
	for i := range all {
		if all[i].Driver == "" {
			all[i].Driver = legacyDriver
		}
	}
	return all, nil
}

// legacyDriver is the engine of connections saved before Rida had more
// than one, which name none.
const legacyDriver = "postgres"

// nameMissingConnections names connections saved before names existed,
// adding " (2)", " (3)" … where a derived name is already in use.
func nameMissingConnections(all []Connection) {
	used := map[string]bool{}
	for _, c := range all {
		if n := strings.TrimSpace(c.Name); n != "" {
			used[strings.ToLower(n)] = true
		}
	}
	for i := range all {
		if strings.TrimSpace(all[i].Name) != "" {
			continue
		}
		base := all[i].defaultName()
		name := base
		for n := 2; used[strings.ToLower(name)]; n++ {
			name = fmt.Sprintf("%s (%d)", base, n)
		}
		used[strings.ToLower(name)] = true
		all[i].Name = name
	}
}
