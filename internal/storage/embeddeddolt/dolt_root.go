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

// checkDoltRoot runs, ahead of the engine, the same global-configuration load
// the embedded engine runs for each database under dir. When that load fails
// the engine does not fail the open: it logs a warning, skips every database,
// and bd then reports a healthy store as "Error 1049: database not found", or
// a fresh store panics in Dolt on the nil config (GH#8819). The check turns
// that into a *DoltRootError naming the variable and path.
//
// It calls Dolt's own loader, so it refuses exactly when the engine would drop
// the databases, and stops refusing by itself once Dolt reads a missing home
// as "no global config" (the upstream fix tracked from GH#8819). On a usable
// root it creates config_global.json if absent, as the engine would a moment
// later; on an unusable one it creates nothing and never touches the store.
func checkDoltRoot(dir string) error {
	fs, err := filesys.LocalFS.WithWorkingDir(dir)
	if err != nil {
		// Let the engine report its own error for an unusable data dir.
		return nil
	}
	if _, err := env.LoadDoltCliConfig(env.GetCurrentUserHomeDir, fs); err != nil {
		return newDoltRootError(err)
	}
	return nil
}

// newDoltRootError labels cause with the root Dolt resolves, following
// env.GetCurrentUserHomeDir's precedence: a non-empty DOLT_ROOT_PATH, else a
// non-empty HOME, else the account's home directory.
func newDoltRootError(cause error) *DoltRootError {
	source, path := doltRootSource()
	return &DoltRootError{Source: source, Path: path, Cause: cause}
}

func doltRootSource() (source, path string) {
	if v, ok := os.LookupEnv(dconfig.EnvDoltRootPath); ok && v != "" {
		if abs, err := filepath.Abs(v); err == nil {
			v = abs
		}
		return DoltRootSourceDoltRootPath, v
	}
	if v, ok := os.LookupEnv(dconfig.EnvHome); ok && v != "" {
		return DoltRootSourceHome, v
	}
	if u, err := user.Current(); err == nil {
		return DoltRootSourceAccount, u.HomeDir
	}
	return DoltRootSourceAccount, ""
}
