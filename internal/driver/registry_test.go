package driver

import (
	"context"
	"errors"
	"slices"
	"testing"
)

type stubDriver struct{ name string }

func (d stubDriver) Name() string { return d.name }
func (stubDriver) Open(context.Context, ConnConfig) (Conn, error) {
	return nil, errors.New("stub")
}
func (stubDriver) Capabilities() Capabilities { return Capabilities{} }
func (stubDriver) Info() Info                 { return Info{} }
func (stubDriver) Dialect() Dialect           { return nil }

func TestRegisterAndLookup(t *testing.T) {
	Register(stubDriver{name: "stub-a"})
	t.Cleanup(func() { unregister("stub-a") })

	d, err := Lookup("stub-a")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if d.Name() != "stub-a" {
		t.Fatalf("got driver %q", d.Name())
	}
	if !slices.Contains(Names(), "stub-a") {
		t.Fatalf("Names() = %v, missing stub-a", Names())
	}
}

func TestLookupUnknown(t *testing.T) {
	_, err := Lookup("no-such-driver")
	if !errors.Is(err, ErrUnknownDriver) {
		t.Fatalf("err = %v, want ErrUnknownDriver", err)
	}
}

func TestRegisterRejectsDuplicatesAndEmptyNames(t *testing.T) {
	Register(stubDriver{name: "stub-dup"})
	t.Cleanup(func() { unregister("stub-dup") })

	for _, tc := range []struct {
		name string
		d    Driver
	}{
		{"duplicate", stubDriver{name: "stub-dup"}},
		{"empty name", stubDriver{name: ""}},
		{"nil", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("Register did not panic")
				}
			}()
			Register(tc.d)
		})
	}
}

func TestNamesSorted(t *testing.T) {
	Register(stubDriver{name: "stub-z"})
	Register(stubDriver{name: "stub-b"})
	t.Cleanup(func() { unregister("stub-z"); unregister("stub-b") })
	if n := Names(); !slices.IsSorted(n) {
		t.Fatalf("Names() not sorted: %v", n)
	}
}
