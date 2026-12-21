package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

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
// rootDir can get a managed root password. Whether it has one is
// ManagesRootPassword's decision, which also leaves an existing
// passwordless server alone. It can unless rootDir is the shared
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

// ManagesRootPassword reports whether bd keeps and sets a root password for
// the managed proxied server rooted at rootDir, whose sql-server config is
// configPath ("" for bd's generated config, whose files are the defaults
// under rootDir). Every start, open and adoption decides by it, so the
// proxy child (DoltServer) and the opening process agree. It does when the
// root can get one (SecuresRootPassword) and either:
//
//   - the root already has a password bd uses (managedroot.InUse): a
//     workspace bd created with one, a workspace secured with
//     bd dolt secure-root (SecureRoot), or one a 1.4.1 release candidate
//     secured, including the restored, copied and moved roots EnsureBound
//     re-binds; or
//   - the root is new (ServerRootIsNew): no server has run on it yet, so no
//     bd of any version has used it.
//
// It also does for an existing root whose privileges file has no
// passwordless root account, which no older bd can use either.
//
// Otherwise the root belongs to an existing workspace whose server an older
// bd created without a password, and it keeps that passwordless root: no
// root_password is created and the privileges file is not edited, so every
// older bd keeps working on it. It never takes a password off.
func ManagesRootPassword(rootDir, configPath string) bool {
	if !SecuresRootPassword(rootDir) {
		return false
	}
	privFile := PrivilegeFile(rootDir, configPath)
	if managedroot.InUse(rootDir, func(pw string) bool { return privfile.RootHoldsPassword(privFile, pw) }) {
		return true
	}
	if ServerRootIsNew(rootDir, configPath) {
		return true
	}
	// An existing root whose privileges file has no passwordless root
	// account is not one an older bd can use either (its root has a
	// password, as when root_password was lost after bd set it, or there is
	// no root account): bd manages it as before, and the start fails closed
	// and says how to recover rather than serve it.
	// A privileges file bd cannot read (a symlink, another user's file) says
	// nothing either way: leave the root as it is, as for an unreadable
	// config, rather than create a root_password that a later start would
	// set on its passwordless root without the opt-in.
	if _, err := os.Lstat(privFile); privFile != "" && err == nil {
		if passwordless, ok := privfile.PasswordlessRoot(privFile); ok && !passwordless {
			return true
		}
	}
	return false
}

// ServerRootIsNew reports whether rootDir, the root of a managed proxied
// server whose sql-server config is configPath ("" for bd's generated
// config), holds no server state yet. A root is new when both:
//
//   - the privileges file the config names (.doltcfg/privileges.db under the
//     data directory by default) does not exist: every dolt sql-server writes
//     it the first time it starts, with or without a root password; and
//   - the data directory the config names (rootDir by default) holds no
//     database, that is no subdirectory with a .dolt directory in it (bd's
//     database is one). The data directory's own .dolt does not count: bd
//     runs dolt init there before the first server starts.
//
// The second test keeps a workspace whose privileges file was moved aside
// (the way back to an older bd) from counting as new. A config bd cannot
// read, or a directory it cannot list, is not new.
func ServerRootIsNew(rootDir, configPath string) bool {
	var cfg servercfg.ServerConfig = &servercfg.YAMLConfig{}
	if configPath != "" {
		parsed, err := servercfg.YamlConfigFromFile(filesys.LocalFS, configPath)
		if err != nil {
			return false
		}
		cfg = parsed
	}
	return rootIsNew(rootDir, cfg)
}

// rootIsNew is ServerRootIsNew for a parsed config.
func rootIsNew(rootDir string, cfg servercfg.ServerConfig) bool {
	if _, err := os.Lstat(resolveIn(rootDir, cfg.PrivilegeFilePath())); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	entries, err := os.ReadDir(resolveIn(rootDir, cfg.DataDir()))
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.Name() == ".dolt" {
			continue
		}
		st, err := os.Stat(filepath.Join(resolveIn(rootDir, cfg.DataDir()), e.Name(), ".dolt"))
		if err == nil && st.IsDir() {
			return false
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return false
		}
	}
	return true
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

// RootAlreadySecured reports whether the managed proxied server rooted at
// rootDir already has bd's root password everywhere SecureRoot would set it:
// a root_password bound to rootDir, held by a root account in the privileges
// file, and no passwordless root account. bd dolt secure-root checks it
// before it stops a running server, so a second run changes nothing. It
// only reads; a server may be running.
func RootAlreadySecured(rootDir, configPath string) bool {
	if !SecuresRootPassword(rootDir) {
		return false
	}
	pw, err := managedroot.Stored(rootDir)
	if err != nil || pw == "" {
		return false
	}
	privFile := PrivilegeFile(rootDir, configPath)
	if privFile == "" || !privfile.RootHoldsPassword(privFile, pw) {
		return false
	}
	passwordless, ok := privfile.PasswordlessRoot(privFile)
	return ok && !passwordless
}

// SecureRootResult is what SecureRoot did.
type SecureRootResult struct {
	// AlreadySecured: the root already had bd's password and bd changed
	// nothing.
	AlreadySecured bool
	// CreatedPassword: SecureRoot created root_password.
	CreatedPassword bool
	// SetOnAccount: SecureRoot set the password on a passwordless root
	// account in the privileges file.
	SetOnAccount bool
	// PendingStart: no server has written a privileges file yet, so the
	// next start creates the root account with the password.
	PendingStart bool
}

// SecureRoot gives the root account of the managed proxied server rooted at
// rootDir, whose sql-server config is configPath ("" for bd's generated
// config), the root password bd keeps in RootPasswordFileName: the opt-in
// for an existing workspace that ManagesRootPassword leaves passwordless
// (bd dolt secure-root). It creates the password (EnsureBound; an existing
// one bd uses is kept) and sets it offline, in the privileges file, on
// every root account with no password (privfile.SecureOffline), as a start
// does for an older bd's privileges file, then records the secured state.
// From then on ManagesRootPassword holds for the root. Running it again
// changes nothing.
//
// It must run with no server serving rootDir: the caller holds the proxy's
// and the server's locks. It refuses the shared server's data directory
// (SecuresRootPassword). When the account cannot be given the password (a
// root account that has another password, a privileges file it cannot
// edit), it fails and removes a root_password it created, so the
// workspace stays as it was.
func SecureRoot(ctx context.Context, rootDir, configPath string) (SecureRootResult, error) {
	var res SecureRootResult
	if !SecuresRootPassword(rootDir) {
		return res, fmt.Errorf("root password: %s is the shared server's data directory, which gets no managed root password in this release", rootDir)
	}
	privFile := PrivilegeFile(rootDir, configPath)
	if privFile == "" {
		return res, fmt.Errorf("root password: cannot read the server config %s", configPath)
	}
	holds := func(pw string) bool { return privfile.RootHoldsPassword(privFile, pw) }
	pw, created, err := managedroot.EnsureBound(rootDir, holds)
	if err != nil {
		return res, err
	}
	res.CreatedPassword = created
	managedroot.SweepStaleTemps(rootDir)
	undo := func(cause error) (SecureRootResult, error) {
		if created {
			_ = managedroot.Remove(rootDir)
		}
		return SecureRootResult{}, cause
	}
	if _, err := os.Lstat(privFile); errors.Is(err, os.ErrNotExist) {
		res.PendingStart = true
		return res, nil
	} else if err != nil {
		return undo(fmt.Errorf("root password: %w", err))
	}
	changed, err := privfile.SecureOffline(ctx, managedroot.OfflineCommand{PrivFile: privFile}, pw)
	if err != nil && !changed {
		return undo(err)
	}
	if err != nil {
		// The file was rewritten but its check failed: the password stays,
		// so a start does not find an account it half set.
		return res, err
	}
	if !holds(pw) && !privfile.HasRootAccount(privFile) {
		return undo(fmt.Errorf("root password: the privileges file %s has no root account, so bd has no account to give the password to "+
			"(no bd can log in to this server as root). To start over, stop the server and move that privileges file aside "+
			"(it also holds any other SQL accounts and grants); the next start creates root again", privFile))
	}
	if !holds(pw) {
		return undo(fmt.Errorf("root password: the root account in %s already has a password that is not the one bd keeps; bd does not replace it. "+
			"To let bd manage it, stop the server and move that privileges file aside (it also holds any other SQL accounts and grants), then run this again", privFile))
	}
	// Not fatal when it fails: the next start's offline check runs again
	// and finds nothing to change.
	_ = managedroot.WriteSecuredMarker(privFile, managedroot.SecuredMarkerPath(rootDir))
	res.SetOnAccount = changed
	res.AlreadySecured = !created && !changed
	return res, nil
}

// passwordlessNoticeRecord records, in a root ManagesRootPassword leaves
// passwordless, that bd has given WarnRootPasswordless's notice there, so
// later processes do not repeat it. It decides nothing else. Its content is
// a MAC under this user's binding key (managedroot.BindingMAC) of the root's
// canonical path and identity and the record's own inode, like the
// shared-root record's, so a record a checkout, a copy or another user put
// there does not keep the notice from being given.
const passwordlessNoticeRecord = ".bd_root_passwordless_noticed" //nolint:gosec // G101: a file name, not a credential

const passwordlessNoticeHeader = "bd passwordless-root notice v1\nmac="

// passwordlessNoticed holds the roots this process has given the notice for.
var passwordlessNoticed sync.Map

// passwordlessNoticeRecorded reports whether rootDir carries the record
// WarnRootPasswordless wrote for this very directory: this user's regular
// file (never read through a symlink) whose MAC verifies for rootDir and
// the record itself.
func passwordlessNoticeRecorded(rootDir string) bool {
	record := filepath.Join(rootDir, passwordlessNoticeRecord)
	got, err := managedroot.ReadPrivateFile(record, sharedRootMarkerMax)
	if err != nil {
		return false
	}
	mac, ok := strings.CutPrefix(strings.TrimSpace(string(got)), passwordlessNoticeHeader)
	if !ok {
		return false
	}
	file, err := os.Lstat(record)
	if err != nil {
		return false
	}
	return managedroot.BindingMatches(managedroot.PurposePasswordlessNotice, rootDir, file, mac)
}

// recordPasswordlessNotice replaces rootDir's record with one bound to it.
// Without the binding key it writes nothing (a record already there stays as
// it is), and the notice is given again.
func recordPasswordlessNotice(rootDir string) {
	if _, err := managedroot.BindingMAC(managedroot.PurposePasswordlessNotice, rootDir, nil); err != nil {
		return
	}
	_ = managedroot.WritePrivateFileFunc(filepath.Join(rootDir, passwordlessNoticeRecord), func(file os.FileInfo) []byte {
		mac, err := managedroot.BindingMAC(managedroot.PurposePasswordlessNotice, rootDir, file)
		if err != nil {
			return nil
		}
		return []byte(passwordlessNoticeHeader + mac + "\n")
	})
}

// WarnRootPasswordless tells w, once per directory across bd processes
// (passwordlessNoticeRecord), that the existing proxied-server workspace
// rooted at rootDir keeps a passwordless root account, and how to give it a
// password. A record bd did not write for rootDir under this user's key
// does not count: the notice is given and the record rewritten bound. w is
// where the caller takes advisories: nil (machine-readable output, --quiet)
// prints and records nothing, so a later run that shows advisories still
// says it.
func WarnRootPasswordless(w io.Writer, rootDir string) {
	if w == nil {
		return
	}
	if _, seen := passwordlessNoticed.LoadOrStore(rootDir, struct{}{}); seen {
		return
	}
	if passwordlessNoticeRecorded(rootDir) {
		return
	}
	recordPasswordlessNotice(rootDir)
	_, _ = fmt.Fprintf(w, "Note: the Dolt server of this proxied-server workspace (%s) has a root account with no password: "+
		"any local user who can reach its loopback port can connect as root. "+
		"bd sets a root password only on workspaces it creates, so older bd keeps working here. "+
		"To set one, run 'bd dolt secure-root' once every bd that uses this workspace (and Gas City, if it runs it) is 1.4.1 or later; "+
		"older bd cannot open the workspace after that.\n", rootDir)
}
