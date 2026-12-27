package doltsecure

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"sync"
	"time"
)

// Querier is the one method ServerConfined needs; *sql.DB and *sql.Conn
// satisfy it.
type Querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// ServerConfined reports whether the server q is connected to confines SQL
// file access, and the secure_file_priv it reports: a directory confines it;
// "" does not, and neither does NULL, which Dolt (unlike MySQL) treats as no
// restriction.
func ServerConfined(ctx context.Context, q Querier) (confined bool, value string, err error) {
	var v sql.NullString
	if err := q.QueryRowContext(ctx, "SELECT @@secure_file_priv").Scan(&v); err != nil {
		return false, "", fmt.Errorf("read @@%s: %w", Variable, err)
	}
	return v.Valid && v.String != "", v.String, nil
}

// Mode names the kind of bd-managed server a warning or remedy is about.
type Mode int

const (
	// ServerMode is a workspace's own server (bd init --server).
	ServerMode Mode = iota + 1
	// SharedServerMode is the one server shared-server workspaces share.
	SharedServerMode
	// ProxiedServerMode is a managed proxied-server workspace's backend.
	ProxiedServerMode
)

// Remedy is the command that restarts mode's server with the setting.
func (m Mode) Remedy() string {
	if m == ProxiedServerMode {
		return "bd dolt stop"
	}
	return "bd dolt stop && bd dolt start"
}

// Fix is the one-line remedy for mode's server running without the setting,
// as bd doctor prints it. A shared server and a proxied server root can be
// started by any bd that uses them, so their remedy upgrades those first.
func (m Mode) Fix() string {
	const others = " (other installs, and tools that bundle bd)"
	switch m {
	case SharedServerMode:
		return "Upgrade every bd that uses the shared server" + others +
			", then restart it once, from any workspace that uses it: " + m.Remedy()
	case ProxiedServerMode:
		return "Upgrade every bd that uses this server root" + others +
			", then stop it once; the next bd command starts it again with the setting: " + m.Remedy()
	default:
		return "Restart it: " + m.Remedy()
	}
}

// UnconfinedWarning is the warning for mode's server running without
// secure_file_priv, ending in a newline.
func UnconfinedWarning(m Mode) string {
	const what = "is running without secure_file_priv, likely started by an older bd, so LOAD_FILE, LOAD DATA and " +
		"SELECT ... INTO OUTFILE on it are not confined."
	const others = "first (other installs, and tools that bundle bd:\n" +
		"an older bd that starts it again leaves the setting out), "
	switch m {
	case SharedServerMode:
		return "Warning: the shared Dolt server " + what + "\n" +
			"Upgrade every bd that uses the shared server " + others + "then restart it once,\n" +
			"from any workspace that uses it:\n  " + m.Remedy() + "\n"
	case ProxiedServerMode:
		return "Warning: this workspace's proxied Dolt server " + what + "\n" +
			"Upgrade every bd that uses this server root " + others + "then stop it once;\n" +
			"the next bd command starts it again with the setting:\n  " + m.Remedy() + "\n"
	default:
		return "Warning: this workspace's Dolt server " + what + "\n" +
			"Restart it to apply the setting:\n  " + m.Remedy() + "\n"
	}
}

// checkTimeout bounds WarnIfUnconfined's query.
const checkTimeout = 5 * time.Second

// checked holds the keys WarnIfUnconfined has checked in this process.
var checked sync.Map

// WarnIfUnconfined reads @@secure_file_priv through q, at most once per
// process for key (the server's state directory or root), and when the server
// does not confine SQL file access writes UnconfinedWarning(mode) to w. Call
// it only for a server bd manages. It is advisory: it never fails the caller,
// and a query that fails writes nothing.
func WarnIfUnconfined(ctx context.Context, q Querier, w io.Writer, mode Mode, key string) {
	if _, done := checked.LoadOrStore(key, true); done {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	confined, _, err := ServerConfined(ctx, q)
	if err != nil || confined {
		return
	}
	_, _ = io.WriteString(w, UnconfinedWarning(mode))
}
