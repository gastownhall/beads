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
)

// keychainReachable reports whether the Secret Service can be asked without
// side effects. go-keyring reaches it through godbus, which finds the session
// bus in DBUS_SESSION_BUS_ADDRESS or under /run/user/<uid> and otherwise runs
// dbus-launch: on a headless host that starts a session daemon for each bd
// process, which outlives bd, and puts its address in bd's environment for
// every process bd starts. bd asks the keychain only when godbus would find a
// bus without launching one, and keeps the login in its file store otherwise.
func keychainReachable() error {
	if address := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); address != "" && address != "autolaunch:" {
		return nil
	}
	runtimeDir := filepath.Join("/run/user", strconv.Itoa(os.Getuid()))
	for _, name := range []string{"bus", "dbus-session"} {
		if _, err := os.Stat(filepath.Join(runtimeDir, name)); !errors.Is(err, fs.ErrNotExist) {
			return nil
		}
	}
	return errNoSessionBus
}
