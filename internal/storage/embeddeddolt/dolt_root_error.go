package embeddeddolt

import (
	"errors"
	"fmt"

	"github.com/steveyegge/beads/internal/remedy"
)

// ErrDoltRootUnusable is the sentinel every *DoltRootError unwraps to: the
// embedded engine could not load its global configuration, so it would open
// with no databases and report a healthy store as missing (GH#8819).
var ErrDoltRootUnusable = errors.New("embedded Dolt cannot load its global configuration")

// Dolt root sources, in Dolt's own precedence order.
const (
	// DoltRootSourceDoltRootPath means DOLT_ROOT_PATH was set and non-empty.
	DoltRootSourceDoltRootPath = "DOLT_ROOT_PATH"
	// DoltRootSourceHome means DOLT_ROOT_PATH was unset or empty and HOME
	// was set and non-empty.
	DoltRootSourceHome = "HOME"
	// DoltRootSourceAccount means neither variable was set, so Dolt used the
	// account's home directory from the user database.
	DoltRootSourceAccount = ""
)

// DoltRootError reports that the embedded Dolt engine cannot load its global
// configuration from the directory Dolt resolves as its root, so the open was
// refused before the engine started. The store itself is untouched.
//
// It unwraps to ErrDoltRootUnusable, never to Cause: a missing HOME surfaces
// as an os.ErrNotExist from Dolt's stat, and letting that through errors.Is
// would make callers that treat "not exist" as "no store here" (bootstrap
// previews) misread a broken HOME as a missing database.
type DoltRootError struct {
	// Source names the variable Dolt took the root from: "DOLT_ROOT_PATH",
	// "HOME", or "" for the account's home directory when HOME is unset.
	Source string
	// Path is the directory Dolt resolved as its root.
	Path string
	// Cause is Dolt's own load error.
	Cause error
}

func (e *DoltRootError) sourceLabel() string {
	switch e.Source {
	case DoltRootSourceDoltRootPath:
		return "DOLT_ROOT_PATH"
	case DoltRootSourceHome:
		return "HOME"
	default:
		return "the account's home directory"
	}
}

// Error is one line: what is unusable, why, that the store is unchanged,
// and the remedy.
func (e *DoltRootError) Error() string {
	cause := "unknown error"
	if e.Cause != nil {
		cause = remedy.PrintedError(e.Cause).Error()
	}
	return fmt.Sprintf(
		"embedded Dolt cannot use %s=%s for its global configuration: %s; no database was opened; the store is unchanged; %s",
		e.sourceLabel(), remedy.PrintedValue(e.Path), cause, e.Hint())
}

// Hint is the remedy alone.
func (e *DoltRootError) Hint() string {
	path := remedy.PrintedValue(e.Path)
	switch e.Source {
	case DoltRootSourceDoltRootPath:
		return fmt.Sprintf("create %s or point DOLT_ROOT_PATH at a writable directory, or unset DOLT_ROOT_PATH to use HOME", path)
	case DoltRootSourceHome:
		return fmt.Sprintf("create %s, point HOME at a writable directory, or export DOLT_ROOT_PATH=<writable directory> in the environment", path)
	default:
		return "set HOME to a writable directory, or export DOLT_ROOT_PATH=<writable directory> in the environment"
	}
}

// Unwrap returns ErrDoltRootUnusable; see the type comment for why it is not
// Cause.
func (e *DoltRootError) Unwrap() error { return ErrDoltRootUnusable }
