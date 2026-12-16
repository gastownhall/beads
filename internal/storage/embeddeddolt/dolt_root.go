//go:build cgo

package embeddeddolt

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"

	"github.com/dolthub/dolt/go/libraries/doltcore/dbfactory"
	"github.com/dolthub/dolt/go/libraries/doltcore/dconfig"
	"github.com/dolthub/dolt/go/libraries/doltcore/env"
	"github.com/dolthub/dolt/go/libraries/utils/config"
	"github.com/dolthub/dolt/go/libraries/utils/filesys"
)

// dataDirConfigPath is the data dir's own Dolt configuration, relative to the
// data dir. Dolt's loader reads it before the global configuration.
var dataDirConfigPath = filepath.Join(dbfactory.DoltDir, "config.json")

// checkDoltRoot runs, ahead of the engine, the same global-configuration load
// the embedded engine runs for each database under dir. When that load fails
// the engine does not fail the open: it logs a warning, skips every database,
// and bd then reports a healthy store as "Error 1049: database not found", or
// a fresh store panics in Dolt on the nil config (GH#8819). The check turns
// that into a *DoltRootError naming the variable and path.
//
// Only a failure of the Dolt root becomes a *DoltRootError. Besides the
// root's configuration, the loader reads dir's own .dolt/config.json. When
// that read fails (a data dir this account cannot search, a malformed file),
// the fault is the data dir's: the check returns nil and leaves it to the
// engine, which fails the open naming the data dir (or, for that file alone,
// only logs a warning). Once that read passes, every load failure is the
// root's: resolving it, or reading, parsing or creating its
// .dolt/config_global.json.
//
// It calls Dolt's own loader, so it refuses exactly when the engine would
// drop every database for its root. It is a stopgap until the driver fails
// such an open itself, or Dolt reads a missing home as "no global config";
// TestEmbeddedDoltRootCheckAgreesWithEngine turns red when Dolt changes the
// load. On a usable root it creates config_global.json if absent, as the
// engine would a moment later; on an unusable one it creates nothing and
// never touches the store.
func checkDoltRoot(dir string) error {
	fs, err := filesys.LocalFS.WithWorkingDir(dir)
	if err != nil {
		// Let the engine report its own error for an unusable data dir.
		return nil
	}
	if _, err := config.FromFile(dataDirConfigPath, fs); err != nil && !errors.Is(err, os.ErrNotExist) {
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
