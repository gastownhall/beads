package doltserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/managedroot"
	"github.com/steveyegge/beads/internal/storage/privfile"
)

// SharedRootMarkerFile records, in the shared server's data directory, that
// bd serves it as shared data: shared-server mode and a proxied-server
// workspace rooted there give its root account no managed password. Its
// content is a MAC under this user's binding key (managedroot.BindingMAC) of
// the directory's canonical path and identity and the record's own inode
// (where the platform has them), so it holds for the directory under any
// spelling of its path, and neither a copy of it nor a file written by
// someone who cannot read the key verifies.
// Moving the directory unbinds it; the next shared start records it again.
const SharedRootMarkerFile = ".bd_shared_root"

// sharedRootMarkerMax bounds the record ReadPrivateFile accepts.
const sharedRootMarkerMax = 4 << 10

const sharedRootMarkerHeader = "bd shared-root marker v5\nmac="

// MarkSharedRoot records that dir is the shared server's data, when this
// process itself resolves it so (IsSharedDoltRoot, from the user's own
// environment: a project .beads/.env may not set BEADS_SHARED_SERVER_DIR)
// and dir holds no root_password file. Shared-server mode's own start, the
// proxy child on that data and the shared-to-proxied migration call it.
func MarkSharedRoot(dir string) {
	if !IsSharedDoltRoot(dir) {
		return
	}
	if _, err := os.Lstat(filepath.Join(dir, managedroot.FileName)); err == nil {
		return
	}
	if SharedRootMarked(dir) {
		return
	}
	_ = managedroot.WritePrivateFileFunc(filepath.Join(dir, SharedRootMarkerFile), func(file os.FileInfo) []byte {
		mac, err := managedroot.BindingMAC(managedroot.PurposeSharedRoot, dir, file)
		if err != nil {
			return nil
		}
		return []byte(sharedRootMarkerHeader + mac + "\n")
	})
}

// SharedRootMarked reports whether dir carries the record MarkSharedRoot
// wrote for this very directory: this user's regular file (never read
// through a symlink) whose MAC verifies for dir and the record itself.
func SharedRootMarked(dir string) bool {
	path := filepath.Join(dir, SharedRootMarkerFile)
	got, err := managedroot.ReadPrivateFile(path, sharedRootMarkerMax)
	if err != nil {
		return false
	}
	mac, ok := strings.CutPrefix(strings.TrimSpace(string(got)), strings.TrimSpace(sharedRootMarkerHeader))
	if !ok {
		return false
	}
	file, err := os.Lstat(path)
	if err != nil {
		return false
	}
	return managedroot.BindingMatches(managedroot.PurposeSharedRoot, dir, file, mac)
}

// ClearManagedRootPasswordOnSharedData takes a managed root password bd
// set on the shared data (by a bd whose environment did not show it as
// shared) back off its root accounts, so shared-server clients, which log in
// as root with no password, keep working: the shared data is served without
// a password in this release. It only clears a password file bd created for
// this directory (managedroot.Stored), and only on the accounts holding it.
// It must run with no server serving dir. It reports whether it cleared one.
func ClearManagedRootPasswordOnSharedData(dir, privFile string) (bool, error) {
	pw, err := managedroot.Stored(dir)
	if errors.Is(err, managedroot.ErrUnbound) {
		// Not bound to this directory under this user's key (another
		// user's or another HOME's bd made it, or someone put it here):
		// take its password off any root account that has it, so shared
		// clients keep logging in with none, then move it aside so it does
		// not stop every start.
		cleared := false
		if upw, ok := managedroot.ReadUnbound(dir); ok {
			if _, serr := os.Stat(privFile); serr == nil {
				if privfile.RootHoldsPassword(privFile, upw) {
					if cerr := privfile.ClearRoot(context.Background(), managedroot.OfflineCommand{PrivFile: privFile}, upw); cerr != nil {
						return false, cerr
					}
					cleared = true
				}
			}
		}
		path := managedroot.Path(dir)
		if rerr := os.Rename(path, fmt.Sprintf("%s.unbound-%d", path, time.Now().UnixNano())); rerr != nil {
			return cleared, rerr
		}
		_ = managedroot.RemoveSecuredMarker(managedroot.SecuredMarkerPath(dir))
		return cleared, nil
	}
	if err != nil || pw == "" {
		return false, err
	}
	if _, err := os.Stat(privFile); err == nil {
		if err := privfile.ClearRoot(context.Background(), managedroot.OfflineCommand{PrivFile: privFile}, pw); err != nil {
			return false, err
		}
	}
	if err := managedroot.Remove(dir); err != nil {
		return true, err
	}
	_ = managedroot.RemoveSecuredMarker(managedroot.SecuredMarkerPath(dir))
	return true, nil
}
