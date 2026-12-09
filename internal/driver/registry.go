package driver

import (
	"fmt"
	"slices"
	"strings"
	"sync"
)

var (
	registryMu sync.RWMutex
	registry   = map[string]Driver{}
)

// Register makes a driver available under d.Name(). It is meant to be called
// from a driver package's init function and panics on an empty or duplicate
// name, since either is a programming error.
func Register(d Driver) {
	if d == nil {
		panic("driver: Register called with a nil driver")
	}
	name := d.Name()
	if name == "" {
		panic("driver: Register called with an empty name")
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, dup := registry[name]; dup {
		panic(fmt.Sprintf("driver: Register called twice for %q", name))
	}
	registry[name] = d
}

// Lookup returns the driver registered under name.
func Lookup(name string) (Driver, error) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	d, ok := registry[name]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownDriver, name)
	}
	return d, nil
}

// Names lists registered drivers in sorted order.
func Names() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	names := make([]string, 0, len(registry))
	for n := range registry {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// ForScheme returns the driver that reads URLs with this scheme, such as
// postgres or mysql.
func ForScheme(scheme string) (Driver, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	for _, d := range registry {
		if slices.Contains(d.Info().URLSchemes, strings.ToLower(scheme)) {
			return d, true
		}
	}
	return nil, false
}

// Schemes lists every URL scheme a registered driver reads, sorted.
func Schemes() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	var out []string
	for _, d := range registry {
		out = append(out, d.Info().URLSchemes...)
	}
	slices.Sort(out)
	return out
}

// unregister removes a driver. Tests only.
func unregister(name string) {
	registryMu.Lock()
	defer registryMu.Unlock()
	delete(registry, name)
}
