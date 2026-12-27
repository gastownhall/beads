//go:build linux

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	dbus "github.com/godbus/dbus/v5"
)

// TestKeychainReachableHandsGodbusTheBusItFound: with no session bus address
// in the environment, bd finds the bus under the runtime directory itself and
// puts its address in DBUS_SESSION_BUS_ADDRESS, so godbus never repeats the
// discovery (by user.Current's uid, which fails for a uid with no passwd
// entry) or falls through to dbus-launch. A dbus-session file that bd cannot
// read, or that lacks the DBUS_SESSION_BUS_ADDRESS= prefix, is no bus.
func TestKeychainReachableHandsGodbusTheBusItFound(t *testing.T) {
	dir := t.TempDir()
	prev := sessionBusRuntimeDir
	sessionBusRuntimeDir = func() string { return dir }
	t.Cleanup(func() { sessionBusRuntimeDir = prev })
	check := func(name string, want error, wantAddress string) {
		t.Helper()
		err := keychainReachable()
		if !errors.Is(err, want) && !(err == nil && want == nil) {
			t.Fatalf("%s: keychainReachable() = %v, want %v", name, err, want)
		}
		if got := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); got != wantAddress {
			t.Fatalf("%s: DBUS_SESSION_BUS_ADDRESS = %q, want %q", name, got, wantAddress)
		}
	}

	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/run/given")
	check("an address in the environment", nil, "unix:path=/run/given")

	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	check("no bus at all", errNoSessionBus, "")

	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "autolaunch:")
	check("autolaunch: and no bus", errNoSessionBus, "autolaunch:")

	session := filepath.Join(dir, "dbus-session")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	if err := os.WriteFile(session, []byte("unix:abstract=/tmp/dbus-no-prefix\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("a dbus-session file without the prefix", errNoSessionBus, "")
	if os.Geteuid() != 0 {
		if err := os.WriteFile(session, []byte("DBUS_SESSION_BUS_ADDRESS=unix:abstract=/tmp/dbus-unreadable\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(session, 0); err != nil {
			t.Fatal(err)
		}
		check("an unreadable dbus-session file", errNoSessionBus, "")
		if err := os.Chmod(session, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(session, []byte("DBUS_SESSION_BUS_ADDRESS=unix:abstract=/tmp/dbus-from-file\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("a dbus-session file", nil, "unix:abstract=/tmp/dbus-from-file")

	// godbus takes anything at /run/user/<uid>/bus for the socket; so does bd.
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	if err := os.WriteFile(filepath.Join(dir, "bus"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	check("the bus socket", nil, "unix:path="+dbus.EscapeBusAddressValue(filepath.Join(dir, "bus")))
}
