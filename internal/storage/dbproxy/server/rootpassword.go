package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/dolthub/dolt/go/libraries/doltcore/servercfg"
	"github.com/dolthub/dolt/go/libraries/utils/filesys"

	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/managedroot"
	"github.com/steveyegge/beads/internal/storage/privfile"
)

// RootPasswordFileName is the file in a managed Dolt server's root directory
// that holds the password of the server's root account. The managed server is
// reachable by anyone on the host who can open a TCP connection to its
// loopback port, so its root account must not be passwordless. Only
// proxied-server mode uses the file in this release, and only for a root of
// its own (SecuresRootPassword): the migrations out of it clear the password
// and remove the file (ClearRootPassword). The file handling and the rules for
// presenting the password are in internal/managedroot.
const RootPasswordFileName = managedroot.FileName

// SecuresRootPassword reports whether the managed Dolt server rooted at
// rootDir gets a managed root password. It does unless rootDir is the shared
// server's data directory (doltserver.IsSharedDoltRoot), where a proxied-server
// workspace lands after bd migrate from-shared-server-to-proxied-server:
// shared-server mode serves the same data and does not present a password in
// this release, so a password there would lock every shared-server workspace
// on the host out of it. Such a workspace is as exposed as shared-server mode
// (WarnSharedRootUnprotected says so). DoltServer.Start, the unit-of-work
// provider and the migrations all decide by this, so none of them creates,
// applies or presents a password on the shared server's data.
func SecuresRootPassword(rootDir string) bool {
	if doltserver.IsSharedDoltRoot(rootDir) {
		return false
	}
	// A recorded fact, independent of this process's environment: a bd that
	// found (from its own HOME/BEADS_SHARED_SERVER_DIR) that this root is the
	// shared server's data recorded it, so a later bd with a different
	// environment (an agent with its own HOME, a container) does not secure
	// the shared data and lock out the shared-server workspaces that use it.
	// The record is honored only for the very directory it was written for
	// (sharedRootMarked).
	return !sharedRootMarked(rootDir)
}

// sharedRootMarkerFile is the shared-root record (doltserver).
const sharedRootMarkerFile = doltserver.SharedRootMarkerFile

// sharedRootMarkerMax bounds the notice record ReadPrivateFile accepts.
const sharedRootMarkerMax = 4 << 10

// sharedRootMarked reports whether rootDir carries the shared-root record
// for this very directory (doltserver.SharedRootMarked). It is never
// honored for a root that holds a root_password file of any kind: such a
// root is secured (a file bd did not create is replaced by one of its own),
// and a start where the data is the shared server's takes a password bd set
// there back off.
func sharedRootMarked(rootDir string) bool {
	if _, err := os.Lstat(filepath.Join(rootDir, RootPasswordFileName)); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	return doltserver.SharedRootMarked(rootDir)
}

// MarkSharedRoot records that rootDir is the shared server's data directory
// (doltserver.MarkSharedRoot), so a later bd in any environment agrees. It
// records nothing unless this process itself resolves rootDir as the shared
// data.
func MarkSharedRoot(rootDir string) {
	doltserver.MarkSharedRoot(rootDir)
}

// sharedRootNoticed holds the roots this process has given the notice for.
var sharedRootNoticed sync.Map

// sharedRootNoticeRecord records, in a shared-data root, that bd has given
// WarnSharedRootUnprotected's notice there, so later processes do not repeat
// it. It decides nothing else: whether the root gets a password is
// SecuresRootPassword's alone, so no file a checkout puts in a root can turn
// the password off, and this one is read only when the root already gets
// none.
const sharedRootNoticeRecord = ".bd_shared_root_noticed"

// WarnSharedRootUnprotected tells w that the proxied-server workspace rooted
// at rootDir, the shared server's data directory, has no root password in this
// release, and how to get one. It does so once per directory, across bd
// processes (sharedRootNoticeRecord). always prints every time and records
// nothing: the migration that moves a workspace onto the shared data says it
// every time.
func WarnSharedRootUnprotected(w io.Writer, rootDir string, always bool) {
	if !always {
		if _, seen := sharedRootNoticed.LoadOrStore(rootDir, struct{}{}); seen {
			return
		}
		record := filepath.Join(rootDir, sharedRootNoticeRecord)
		if _, err := managedroot.ReadPrivateFile(record, sharedRootMarkerMax); err == nil {
			return
		}
		_ = managedroot.WritePrivateFile(record, []byte("bd has said that this proxied-server root, the shared server's data directory, has no managed root password\n"))
	}
	_, _ = fmt.Fprintf(w, "Warning: this proxied-server workspace keeps its data in the shared server's directory (%s). "+
		"bd does not give the Dolt root account there a password in this release, because shared-server mode serves the same data without one: "+
		"as in shared-server mode, any local user who can reach the server's loopback port can connect as root. "+
		"To protect the workspace's data, keep it in a proxied-server root of its own instead "+
		"(bd init --proxied-server, with shared-server mode off, keeps one in the workspace's .beads directory).\n", rootDir)
}

// RootUser is the account the managed server's root password belongs to.
const RootUser = managedroot.RootUser

// RootPasswordPath is where the managed Dolt server rooted at rootDir keeps
// its root password.
func RootPasswordPath(rootDir string) string {
	return managedroot.Path(rootDir)
}

// EnsureRootPassword returns the root password of the managed Dolt server
// rooted at rootDir, creating it when the file does not exist yet
// (managedroot.Ensure). It refuses the shared server's data directory, which
// gets no managed password in this release (SecuresRootPassword).
func EnsureRootPassword(rootDir, privFile string) (string, error) {
	if !SecuresRootPassword(rootDir) {
		return "", fmt.Errorf("root password: %s is the shared server's data directory, which gets no managed root password in this release", rootDir)
	}
	pw, _, err := managedroot.EnsureBound(rootDir, func(pw string) bool { return privfile.RootHoldsPassword(privFile, pw) })
	return pw, err
}

// PrivilegeFile is the privileges file of the managed server rooted at
// rootDir whose config is configPath, as the server resolves it ("" when
// the config cannot be read).
func PrivilegeFile(rootDir, configPath string) string {
	var cfg servercfg.ServerConfig = &servercfg.YAMLConfig{}
	if configPath != "" {
		parsed, err := servercfg.YamlConfigFromFile(filesys.LocalFS, configPath)
		if err != nil {
			return ""
		}
		cfg = parsed
	}
	return resolveIn(rootDir, cfg.PrivilegeFilePath())
}

// RootPasswordEnv is the environment a managed `dolt sql-server` is started
// with so that, when it creates its root account, the account gets password
// (managedroot.Env).
func RootPasswordEnv(base []string, password string) []string {
	return managedroot.Env(base, password)
}

// ApplyRootPassword makes sure the server reached through dsnFor accepts
// password for the root account and refuses root with an empty password
// (managedroot.Apply). The caller must not use the server when it fails.
func ApplyRootPassword(ctx context.Context, dsnFor func(password string) string, password string) error {
	_, err := managedroot.Apply(ctx, dsnFor, password)
	return err
}

// IsAccessDenied reports whether err is the server refusing a login (MySQL
// error 1045).
func IsAccessDenied(err error) bool {
	return managedroot.IsAccessDenied(err)
}

func readRootPassword(path string) (string, error) {
	return managedroot.ReadFile(path)
}

// ClearRootPassword takes the stored root password off the root account of
// the managed Dolt server rooted at rootDir, and removes RootPasswordFileName
// and the temp files it was written through. The migrations from
// proxied-server to server and shared-server mode run it, since those modes
// do not present the password in this release. configPath is the server's
// sql-server config, which names the privileges file the password was set in
// (as Start's offline step reads it), or "" for bd's generated config, whose
// privileges file is the default one under rootDir; doltBin runs the dolt CLI
// on the data. Only accounts that hold the stored password are changed
// (managedroot.ClearRoot). It must run with no server serving rootDir: the
// caller holds the proxy's and the server's locks. With no
// RootPasswordFileName there is nothing to clear, and it only removes any temp
// file left beside it.
func ClearRootPassword(ctx context.Context, doltBin, rootDir, configPath string) error {
	pw, err := managedroot.Stored(rootDir)
	if errors.Is(err, managedroot.ErrUnbound) {
		// Not bound under this user's key (another HOME's bd, a moved or
		// restored root): still the root password when the server's
		// privileges file already uses it, and then it is cleared as one.
		if upw, ok := managedroot.ReadUnbound(rootDir); ok && privfile.RootHoldsPassword(PrivilegeFile(rootDir, configPath), upw) {
			pw, err = upw, nil
		}
	}
	if err != nil {
		return err
	}
	if pw != "" {
		var cfg servercfg.ServerConfig = &servercfg.YAMLConfig{}
		if configPath != "" {
			cfg, err = servercfg.YamlConfigFromFile(filesys.LocalFS, configPath)
			if err != nil {
				return fmt.Errorf("root password: parse server config %q: %w", configPath, err)
			}
		}
		privFile := resolveIn(rootDir, cfg.PrivilegeFilePath())
		cmd := managedroot.OfflineCommand{PrivFile: privFile}
		if _, err := os.Stat(privFile); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("root password: %w", err)
			}
			// No privileges file: no server ever created the root account
			// on this data, so no account holds the password.
		} else if err := privfile.ClearRoot(ctx, cmd, pw); err != nil {
			// ClearRoot may have run its ALTER before failing (a failed
			// verification, a timeout), leaving root partly or fully
			// cleared while root_password is still present. Put the stored
			// password back so a live server never has a passwordless root
			// its file still names, and record the secured state.
			if _, serr := privfile.SecureOffline(ctx, cmd, pw); serr == nil {
				_ = managedroot.WriteSecuredMarker(privFile, managedroot.SecuredMarkerPath(rootDir))
			}
			return fmt.Errorf("root password: could not clear the root account; it has been left secured with the stored password, re-run the migration: %w", err)
		}
	}
	if err := managedroot.Remove(rootDir); err != nil {
		// root was cleared but its file could not be removed. Re-secure the
		// account so it does not stay passwordless with its file present
		// (the file would still name the password a later start would set),
		// and tell the caller the migration must be re-run.
		if pw != "" {
			var cfg servercfg.ServerConfig = &servercfg.YAMLConfig{}
			if configPath != "" {
				if parsed, perr := servercfg.YamlConfigFromFile(filesys.LocalFS, configPath); perr == nil {
					cfg = parsed
				}
			}
			privFile := resolveIn(rootDir, cfg.PrivilegeFilePath())
			if _, serr := privfile.SecureOffline(ctx, managedroot.OfflineCommand{PrivFile: privFile}, pw); serr == nil {
				_ = managedroot.WriteSecuredMarker(privFile, managedroot.SecuredMarkerPath(rootDir))
			}
		}
		return fmt.Errorf("root password: cleared the root account but could not remove its file; it has been left secured with the stored password, re-run the migration: %w", err)
	}
	_ = managedroot.RemoveSecuredMarker(managedroot.SecuredMarkerPath(rootDir))
	return nil
}
