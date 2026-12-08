// Package store keeps local state: secrets in the OS keychain and metadata on
// disk. Secrets never go anywhere but the keychain.
package store

import (
	"errors"
	"sync"

	"github.com/zalando/go-keyring"
)

// ErrSecretNotFound is returned when the keychain has no entry for a key.
var ErrSecretNotFound = errors.New("secret not found")

// Secrets stores small secrets such as database passwords.
type Secrets interface {
	Set(key, secret string) error
	Get(key string) (string, error)
	Delete(key string) error
}

// keychainService names this app's entries in the OS keychain: macOS
// Keychain, Windows Credential Manager or the Linux Secret Service.
const keychainService = "rida"

// Keychain is the OS keychain.
type Keychain struct{}

func (Keychain) Set(key, secret string) error { return keyring.Set(keychainService, key, secret) }

func (Keychain) Get(key string) (string, error) {
	s, err := keyring.Get(keychainService, key)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", ErrSecretNotFound
	}
	return s, err
}

func (Keychain) Delete(key string) error {
	err := keyring.Delete(keychainService, key)
	if errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	return err
}

// MemorySecrets keeps secrets in memory. For tests.
type MemorySecrets struct {
	mu sync.Mutex
	m  map[string]string
}

func (s *MemorySecrets) Set(key, secret string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]string{}
	}
	s.m[key] = secret
	return nil
}

func (s *MemorySecrets) Get(key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[key]
	if !ok {
		return "", ErrSecretNotFound
	}
	return v, nil
}

func (s *MemorySecrets) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, key)
	return nil
}
