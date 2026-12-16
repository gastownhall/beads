//go:build cgo

package embeddeddolt

import (
	"os"
	"os/user"
	"path/filepath"

	"github.com/dolthub/dolt/go/libraries/doltcore/dconfig"
	"github.com/dolthub/dolt/go/libraries/doltcore/env"
	"github.com/dolthub/dolt/go/libraries/utils/filesys"
)

// checkDoltRoot refuses an embedded open of dir when Dolt's global root —
// the directory the global config and credentials live under, selected by
// DOLT_ROOT_PATH or HOME — cannot load (GH#8819). In that state the engine
// records the load error per database, opens with no databases, and bd then
// reports a healthy store as "Error 1049: database not found" (and a fresh
// bd init panics inside InitRepo on the nil config); this check names the
// variable, the path and the remedy before any of that happens.
//
// It runs Dolt's own load, env.LoadDoltCliConfig with
// env.GetCurrentUserHomeDir, against the same working directory the engine
// below dir would use — the identical call the engine makes for the target
// database a moment after the connector is built — so it refuses exactly
// when the engine would silently skip every database, on every OS, with
// Dolt's HOME-then-user.Current() precedence and no USERPROFILE of our own.
// It also retires itself once a Dolt bump makes a missing home load as "no
// global config", the lasting fix requested upstream (dolthub/dolt: read a
// missing home as no global config; surface a config-load failure from the
// open instead of skipping databases; no nil-config panic in InitRepo).
//
// Side effects mirror the engine's own, one open earlier: a usable root
// creates config_global.json if absent, which the engine would create in
// the same atomic write; an unusable root creates nothing, never touches
// the store, and takes no lock.
func checkDoltRoot(dir string) error {
	fs, err := filesys.LocalFS.WithWorkingDir(dir)
	if err != nil {
		// The engine reports filesystem errors of its own better than a
		// config probe could; do not refuse on this path.
		return nil
	}
	if _, err := env.LoadDoltCliConfig(env.GetCurrentUserHomeDir, fs); err != nil {
		return newDoltRootError(err)
	}
	return nil
}

// newDoltRootError labels cause with the variable that selected Dolt's
// global root, following the precedence env.GetCurrentUserHomeDir applies:
// a non-empty DOLT_ROOT_PATH, else a non-empty HOME, else the account's home
// directory from user.Current. The DOLT_ROOT_PATH case reports the absolute
// path because Dolt resolves the value to one before using it.
func newDoltRootError(cause error) *DoltRootError {
	if root := os.Getenv(dconfig.EnvDoltRootPath); root != "" {
		path := root
		if abs, absErr := filepath.Abs(root); absErr == nil {
			path = abs
		}
		return &DoltRootError{Source: "DOLT_ROOT_PATH", Path: path, Cause: cause}
	}
	if home := os.Getenv(dconfig.EnvHome); home != "" {
		return &DoltRootError{Source: "HOME", Path: home, Cause: cause}
	}
	home := ""
	if usr, usrErr := user.Current(); usrErr == nil {
		home = usr.HomeDir
	}
	return &DoltRootError{Source: "", Path: home, Cause: cause}
}
