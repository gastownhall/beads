package managedroot

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/steveyegge/beads/internal/storage/sqltap"
	"github.com/steveyegge/beads/internal/ui"
)

// securedMarkerName is the file, beside the password file in a managed
// server's data directory, that records the identity of the privileges file
// the last successful secure step saw. The offline secure step runs again
// whenever the privileges file no longer matches it (a GRANT, a move-aside, a
// failed clear, a restore from a downgrade). The name is deliberately not
// under tempPrefix, so removeStaleTemps never sweeps it. It holds no secret
// (only the privileges file's device, inode, size and mtime).
const securedMarkerName = ".bd_root_secured"

// SecuredMarkerPath is where the secured-state marker lives for the managed
// server rooted at dataDir.
func SecuredMarkerPath(dataDir string) string {
	return filepath.Join(dataDir, securedMarkerName)
}

// privFingerprint is the recorded identity of the privileges file: its
// device and inode (where the platform exposes them), size and mtime in
// nanoseconds. A rewrite of the file (which is how an account changes) changes
// at least the size or the mtime, and a move-aside-and-recreate changes the
// inode, so a mismatch catches every case the mtime-only heuristic missed.
func privFingerprint(info os.FileInfo) string {
	dev, ino, _ := fileIdentity(info)
	return fmt.Sprintf("v1 dev=%d ino=%d size=%d mtime_ns=%d", dev, ino, info.Size(), info.ModTime().UnixNano())
}

// OfflineSecureNeeded reports whether the offline secure step must run for the
// privileges file privFile before a server starts on it: it must whenever
// privFile exists and its fingerprint does not match the marker at markerPath
// (the marker is missing, unreadable, or records a different privileges
// file). A missing privFile needs no offline step — the server creates root
// from DOLT_ROOT_PASSWORD before it listens.
func OfflineSecureNeeded(privFile, markerPath string) bool {
	info, err := os.Stat(privFile)
	if err != nil {
		return false
	}
	recorded, err := ReadPrivateFile(markerPath, 1<<10)
	if err != nil {
		return true
	}
	return strings.TrimSpace(string(recorded)) != privFingerprint(info)
}

// WriteSecuredMarker records privFile's current fingerprint at markerPath
// (mode 0600), so a later start's OfflineSecureNeeded can tell the file has
// not changed since the root account was secured. It is called after the
// offline secure step or the online Apply succeeds. A missing privFile is not
// an error (nothing to record).
func WriteSecuredMarker(privFile, markerPath string) error {
	info, err := os.Stat(privFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("root password: stat %s: %w", privFile, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(markerPath), "."+securedMarkerName+".tmp-*")
	if err != nil {
		return fmt.Errorf("root password: write secured marker: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("root password: write secured marker: %w", err)
	}
	if _, err := tmp.WriteString(privFingerprint(info) + "\n"); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("root password: write secured marker: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("root password: write secured marker: %w", err)
	}
	return os.Rename(tmpName, markerPath)
}

// RemoveSecuredMarker deletes the secured-state marker, for a caller that has
// taken the password off the account (ClearRoot). A missing marker is not an
// error.
func RemoveSecuredMarker(markerPath string) error {
	if err := os.Remove(markerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("root password: remove secured marker: %w", err)
	}
	return nil
}

// pendingAuditName is the file a managed server's start writes, beside the
// password file, when it secured a previously passwordless root and found SQL
// accounts other than root. The user-facing process (the unit-of-work
// provider) prints it to stderr once and removes it, so the audit reaches the
// user and not only the server log.
const pendingAuditName = ".bd_pending_root_audit"

// PendingAuditPath is where a start records an unexpected-accounts audit for
// the user-facing process to surface.
func PendingAuditPath(dataDir string) string {
	return filepath.Join(dataDir, pendingAuditName)
}

// pendingAuditMax bounds the pending audit file ReadPrivateFile accepts.
const pendingAuditMax = 16 << 10

// WritePendingAudit records warning at PendingAuditPath(dataDir), mode 0600,
// for the user-facing process to print. It replaces whatever is at that path
// (a planted symlink included) and never writes through it. An empty
// warning writes nothing.
func WritePendingAudit(dataDir, warning string) error {
	if strings.TrimSpace(warning) == "" {
		return nil
	}
	// The first line binds the file to dataDir (bindingLine), so a file bd
	// did not write here is never shown as bd's warning.
	return WritePrivateFileFunc(PendingAuditPath(dataDir), func(info os.FileInfo) []byte {
		return []byte(bindingLine(purposePendingAudit, dataDir, info) + "\n" + warning + "\n")
	})
}

// FlushPendingAudit prints any pending unexpected-accounts audit for dataDir
// to w and removes it, so a person sees it once. With w nil (machine-readable
// output, --quiet, or an embedder that takes no advisories) it does nothing
// and the audit stays for the next run that shows advisories. A pending file
// that is not this user's regular file of bounded size (a symlink, for
// instance) is removed unread.
func FlushPendingAudit(dataDir string, w io.Writer) {
	if w == nil {
		return
	}
	path := PendingAuditPath(dataDir)
	data, err := ReadPrivateFile(path, pendingAuditMax)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		_ = RemovePrivateFile(path)
		return
	}
	first, rest, _ := strings.Cut(string(data), "\n")
	if len(strings.TrimSpace(rest)) == 0 || !strings.HasPrefix(first, bindingPrefix+"v2 ") {
		// Not in the form bd writes: never shown as bd's warning.
		_ = RemovePrivateFile(path)
		return
	}
	text := ui.SanitizeForTerminal(strings.TrimRight(rest, "\n"))
	if !isBound(purposePendingAudit, dataDir, path, first) {
		// In bd's form but not verifiable under this user's key (another
		// HOME's bd wrote it, or someone else did): its text is never
		// shown; point at the accounts instead.
		text = "Note: bd found an account audit for the Dolt server in " + dataDir + " that it cannot verify, so it is not shown. " +
			"List the server's SQL accounts with: bd sql \"SELECT user, host FROM mysql.user\""
	}
	_, _ = io.WriteString(w, text+"\n")
	_ = RemovePrivateFile(path)
}

// UnexpectedAccountsWarningAt connects with dsn and returns the
// unexpected-accounts warning for dataDir, or "" when there are none or the
// query fails. Unlike WarnUnexpectedAccountsAt it does not consult the
// per-process once-guard: a start records the warning for the user-facing
// process to print, which is a different process.
func UnexpectedAccountsWarningAt(ctx context.Context, dsn, dataDir string) string {
	ctx, cancel := context.WithTimeout(ctx, ApplyTimeout)
	defer cancel()
	db, err := sql.Open(sqltap.MySQLDriverName, dsn)
	if err != nil {
		return ""
	}
	defer func() { _ = db.Close() }()
	accounts, err := UnexpectedAccounts(ctx, db)
	if err != nil || len(accounts) == 0 {
		return ""
	}
	return UnexpectedAccountsWarning(dataDir, accounts)
}
