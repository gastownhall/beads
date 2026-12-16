package embeddeddolt

import (
	"errors"
	"fmt"
	"strings"

	"github.com/steveyegge/beads/internal/remedy"
)

// ErrDoltRootUnusable is the sentinel behind every refusal an embedded open
// returns when Dolt cannot load its global configuration (GH#8819). In that
// state the engine logs a warning per database, opens with no databases at
// all, and every command on a healthy store fails with
// "Error 1049: database not found"; the open now refuses before the engine
// starts, with the cause named.
var ErrDoltRootUnusable = errors.New("embedded Dolt cannot load its global configuration")

// DoltRootError reports that Dolt's global root — the directory its global
// config and credentials live under, selected by DOLT_ROOT_PATH or HOME —
// cannot back an embedded open (GH#8819). bd refuses the open before the
// engine is built, so the store is never touched and works again unchanged
// once the root is usable.
//
// Source names the variable that selected the root: "DOLT_ROOT_PATH",
// "HOME", or "" when neither is set and the account's home directory (from
// user.Current, as Dolt resolves it) is in effect. Cause is Dolt's own load
// error.
//
// Unwrap returns ErrDoltRootUnusable and deliberately not Cause, so a
// missing home never reads as os.ErrNotExist — and thus as "no store here" —
// to isBootstrapPreviewErr and every other errors.Is(err, os.ErrNotExist)
// branch above an embedded open.
type DoltRootError struct {
	Source string
	Path   string
	Cause  error
}

// Error is one line: the variable and its path, Dolt's cause, the guarantee
// that nothing was opened, and the remedy (Hint).
func (e *DoltRootError) Error() string {
	var msg strings.Builder
	msg.WriteString(ErrDoltRootUnusable.Error())
	switch e.Source {
	case "DOLT_ROOT_PATH", "HOME":
		fmt.Fprintf(&msg, ": %s at %s", e.Source, remedy.PrintedValue(e.Path))
	default:
		fmt.Fprintf(&msg, ": the account's home directory at %s", remedy.PrintedValue(e.Path))
	}
	if e.Cause != nil {
		fmt.Fprintf(&msg, " (%s)", remedy.PrintedError(e.Cause).Error())
	}
	msg.WriteString("; no database was opened; the store is unchanged")
	if hint := e.Hint(); hint != "" {
		fmt.Fprintf(&msg, "; %s", hint)
	}
	return msg.String()
}

// Hint returns the remedy alone, for the Hint: line and the JSON hint field.
// It names the environment because that is where the variable belongs: a
// project .beads/.env deliberately refuses DOLT_ROOT_PATH (it can name an
// executable credential helper, see internal/creds/command.go), so the
// remedy never points there.
func (e *DoltRootError) Hint() string {
	switch e.Source {
	case "DOLT_ROOT_PATH":
		return "create the directory DOLT_ROOT_PATH names, point DOLT_ROOT_PATH at a writable directory, or unset it"
	case "HOME":
		return "create the directory HOME names, point HOME at a writable directory, or export DOLT_ROOT_PATH to a writable directory in the environment"
	default:
		return "set HOME, or export DOLT_ROOT_PATH to a writable directory in the environment"
	}
}

// Unwrap returns ErrDoltRootUnusable, never Cause: the sentinel is what
// callers classify on, and unwrapping Cause would make errors.Is report
// os.ErrNotExist for a broken HOME (see the type comment).
func (e *DoltRootError) Unwrap() error { return ErrDoltRootUnusable }
