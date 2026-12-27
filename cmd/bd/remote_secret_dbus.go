// The build constraint is go-keyring's own for its Secret Service backend
// (keyring_unix.go).

//go:build (dragonfly && cgo) || (freebsd && cgo) || linux || netbsd || openbsd

package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	dbus "github.com/godbus/dbus/v5"
)

// sessionBusRuntimeDir is where a desktop session keeps its bus:
// /run/user/<uid>. A variable so tests can stand in a directory of their own.
var sessionBusRuntimeDir = func() string {
	return filepath.Join("/run/user", strconv.Itoa(os.Getuid()))
}

// keychainReachable reports whether the Secret Service can be asked without
// side effects. go-keyring reaches it through godbus, which finds the session
// bus in DBUS_SESSION_BUS_ADDRESS or under /run/user/<uid> and otherwise runs
// dbus-launch: on a headless host that starts a session daemon for each bd
// process, which outlives bd, and puts its address in bd's environment for
// every process bd starts. bd asks the keychain only when it finds a bus
// itself, and keeps the login in its file store otherwise.
//
// The address bd finds is put in DBUS_SESSION_BUS_ADDRESS, as godbus does
// after its own discovery, so godbus never repeats that discovery: it reads
// /run/user/<uid> for the uid of user.Current, which fails for a uid with no
// passwd entry (a container run as an arbitrary uid), and it parses
// dbus-session on its own terms. Either way it would fall through to
// dbus-launch.
func keychainReachable() error {
	if address := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); address != "" && address != "autolaunch:" {
		return nil
	}
	dir := sessionBusRuntimeDir()
	address := ""
	if bus := filepath.Join(dir, "bus"); !isAbsent(bus) {
		// That file is the bus socket itself.
		address = "unix:path=" + dbus.EscapeBusAddressValue(bus)
	} else if data, err := os.ReadFile(filepath.Join(dir, "dbus-session")); err == nil { //nolint:gosec // the user's own session bus address file
		// A text file holding DBUS_SESSION_BUS_ADDRESS=<address>.
		if value, ok := strings.CutPrefix(string(data), "DBUS_SESSION_BUS_ADDRESS="); ok {
			address = strings.TrimRight(value, "\r\n")
		}
	}
	if address == "" || address == "autolaunch:" {
		return errNoSessionBus
	}
	if err := os.Setenv("DBUS_SESSION_BUS_ADDRESS", address); err != nil {
		return errNoSessionBus
	}
	return nil
}

// isAbsent reports whether nothing is at path, the test godbus applies to
// /run/user/<uid>/bus.
func isAbsent(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}
