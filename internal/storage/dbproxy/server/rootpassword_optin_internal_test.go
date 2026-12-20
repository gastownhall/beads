//go:build unix

package server

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/steveyegge/beads/internal/managedroot"
)

// writeFileAll writes body to path, creating its directory.
func writeFileAll(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
}

// TestServerRootIsNew pins the "new server root" definition the root
// password gate uses: no privileges file where the config puts it, and no
// database (a subdirectory with a .dolt directory) in the data directory.
func TestServerRootIsNew(t *testing.T) {
	t.Run("missing root", func(t *testing.T) {
		assert.True(t, ServerRootIsNew(filepath.Join(t.TempDir(), "absent"), ""))
	})
	t.Run("empty root", func(t *testing.T) {
		assert.True(t, ServerRootIsNew(t.TempDir(), ""))
	})
	t.Run("the root's own .dolt and bd's files", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".dolt", "noms"), 0o700))
		writeFileAll(t, filepath.Join(root, "config.yaml"), "log_level: info\n")
		writeFileAll(t, filepath.Join(root, "notadb"), "x")
		require.NoError(t, os.MkdirAll(filepath.Join(root, "emptydir"), 0o700))
		assert.True(t, ServerRootIsNew(root, ""), "dolt init's .dolt in the root is not a database")
	})
	t.Run("privileges file", func(t *testing.T) {
		root := t.TempDir()
		writeFileAll(t, filepath.Join(root, ".doltcfg", "privileges.db"), "x")
		assert.False(t, ServerRootIsNew(root, ""))
	})
	t.Run("a database, privileges moved aside", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, "beads", ".dolt"), 0o700))
		writeFileAll(t, filepath.Join(root, ".doltcfg", "privileges.db.aside"), "x")
		assert.False(t, ServerRootIsNew(root, ""))
	})
	t.Run("config names the files", func(t *testing.T) {
		root := t.TempDir()
		cfg := filepath.Join(t.TempDir(), "config.yaml")
		writeFileAll(t, cfg, "data_dir: data\nprivilege_file: priv/p.db\n")
		require.NoError(t, os.MkdirAll(filepath.Join(root, "beads", ".dolt"), 0o700))
		writeFileAll(t, filepath.Join(root, ".doltcfg", "privileges.db"), "x")
		assert.True(t, ServerRootIsNew(root, cfg), "only the configured data directory and privileges file count")
		require.NoError(t, os.MkdirAll(filepath.Join(root, "data", "beads", ".dolt"), 0o700))
		assert.False(t, ServerRootIsNew(root, cfg))
		require.NoError(t, os.RemoveAll(filepath.Join(root, "data")))
		writeFileAll(t, filepath.Join(root, "priv", "p.db"), "x")
		assert.False(t, ServerRootIsNew(root, cfg))
	})
	t.Run("unreadable config", func(t *testing.T) {
		cfg := filepath.Join(t.TempDir(), "config.yaml")
		writeFileAll(t, cfg, "listener: [\n")
		assert.False(t, ServerRootIsNew(t.TempDir(), cfg))
	})
}

// TestManagesRootPassword pins the gate: a new root, or one with a password
// file bd uses, gets the managed password; an existing root without one,
// or with a file bd did not create there, does not.
func TestManagesRootPassword(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BEADS_SHARED_SERVER_DIR", filepath.Join(t.TempDir(), "unrelated-shared"))
	// An existing root an older bd left, as after the way back: a
	// database and no privileges file, so the next server creates a
	// passwordless root (the real-Dolt tests below cover the privileges
	// file an older bd's server writes).
	existing := func(t *testing.T) string {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, "beads", ".dolt"), 0o700))
		return root
	}
	assert.True(t, ManagesRootPassword(t.TempDir(), ""), "a new root")
	assert.False(t, ManagesRootPassword(existing(t), ""), "an existing passwordless root")

	bound := existing(t)
	_, _, err := managedroot.EnsureBound(bound, nil)
	require.NoError(t, err)
	assert.True(t, ManagesRootPassword(bound, ""), "an existing root with bd's bound password file")

	planted := existing(t)
	writeFileAll(t, filepath.Join(planted, RootPasswordFileName), strings.Repeat("ab", 32)+"\n")
	assert.False(t, ManagesRootPassword(planted, ""), "a password file bd did not create does not opt a root in")
	assert.FileExists(t, filepath.Join(planted, RootPasswordFileName), "and is left as it is")

	shared := filepath.Join(t.TempDir(), "shared-server")
	t.Setenv("BEADS_SHARED_SERVER_DIR", shared)
	require.NoError(t, os.MkdirAll(filepath.Join(shared, "dolt"), 0o700))
	assert.False(t, ManagesRootPassword(filepath.Join(shared, "dolt"), ""), "the shared data never")
}

// createDatabase creates a database with one row on s, logging in with
// password.
func createDatabase(t *testing.T, s *DoltServer, password string) {
	t.Helper()
	ctx := context.Background()
	db, err := sql.Open("mysql", s.DSN(ctx, "", RootUser, password))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	for _, stmt := range []string{"CREATE DATABASE beads", "CREATE TABLE beads.t (id INT PRIMARY KEY)", "INSERT INTO beads.t VALUES (7)"} {
		_, err := db.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
}

// olderStore makes rootDir the store an older bd (1.4.0, 1.3.x) leaves: its
// server started with no managed password, a database, a passwordless root.
func olderStore(t *testing.T, bin, rootDir string) {
	t.Helper()
	ctx := context.Background()
	older := newRealServer(t, bin, rootDir)
	startLikeAnOlderBD(t, older)
	createDatabase(t, older, "")
	require.NoError(t, older.Stop(ctx))
	require.NoFileExists(t, managedroot.Path(rootDir))
}

// requirePasswordlessUntouched asserts that rootDir has no root password
// file and that s, running on it, takes root with no
// password and serves the older store's data.
func requirePasswordlessUntouched(t *testing.T, s *DoltServer, rootDir string) {
	t.Helper()
	ctx := context.Background()
	assert.Empty(t, s.RootPassword())
	require.NoError(t, internalPing(ctx, s, ""), "an existing passwordless root keeps its passwordless login")
	assert.NoFileExists(t, managedroot.Path(rootDir), "no root_password is created for an existing root")
	db, err := sql.Open("mysql", s.DSN(ctx, "", RootUser, ""))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	var id int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT id FROM beads.t").Scan(&id))
	assert.Equal(t, 7, id)
}

// TestDoltServerLeavesAnExistingPasswordlessRootAlone: a store an older bd
// created keeps its passwordless root across every start of this bd, the
// privileges file is not edited (not even offline), and an older bd's
// server still starts on it with root and no password.
func TestDoltServerLeavesAnExistingPasswordlessRootAlone(t *testing.T) {
	bin := realDoltBin(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BEADS_SHARED_SERVER_DIR", filepath.Join(t.TempDir(), "unrelated-shared"))
	ctx := context.Background()
	rootDir := t.TempDir()
	olderStore(t, bin, rootDir)
	privFile := filepath.Join(rootDir, ".doltcfg", "privileges.db")
	before, err := os.ReadFile(privFile)
	require.NoError(t, err)

	for i := 0; i < 2; i++ {
		s := newRealServer(t, bin, rootDir)
		s.secureOffline = func(context.Context, managedroot.OfflineCommand, string) (bool, error) {
			t.Fatal("the offline step must not run on an existing passwordless root")
			return false, nil
		}
		require.NoError(t, s.Start(ctx))
		requirePasswordlessUntouched(t, s, rootDir)
		assert.NoFileExists(t, managedroot.SecuredMarkerPath(rootDir), "no secured-root record for an existing root")
		require.NoError(t, s.Stop(ctx))
	}
	after, err := os.ReadFile(privFile)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(before, after), "the privileges file is not edited")

	older := newRealServer(t, bin, rootDir)
	startLikeAnOlderBD(t, older)
	require.NoError(t, internalPing(ctx, older, ""), "an older bd still logs in")
}

// TestDoltServerLeavesTheWayBackPasswordless: after the documented way back
// (privileges file moved aside, root_password deleted), this bd no longer
// sets a new password: the store has a database, so it is not new.
func TestDoltServerLeavesTheWayBackPasswordless(t *testing.T) {
	bin := realDoltBin(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BEADS_SHARED_SERVER_DIR", filepath.Join(t.TempDir(), "unrelated-shared"))
	ctx := context.Background()
	rootDir := t.TempDir()

	secured := newRealServer(t, bin, rootDir)
	require.NoError(t, secured.Start(ctx))
	require.NotEmpty(t, secured.RootPassword(), "a new root gets the password")
	createDatabase(t, secured, secured.RootPassword())
	require.NoError(t, secured.Stop(ctx))

	privFile := filepath.Join(rootDir, ".doltcfg", "privileges.db")
	require.NoError(t, os.Rename(privFile, privFile+".aside"))
	require.NoError(t, os.Remove(managedroot.Path(rootDir)))
	_ = os.Remove(managedroot.SecuredMarkerPath(rootDir))

	s := newRealServer(t, bin, rootDir)
	require.NoError(t, s.Start(ctx))
	requirePasswordlessUntouched(t, s, rootDir)
}

// TestSecureRootOptsAnExistingRootIn: SecureRoot gives an older store's root
// account bd's password, offline; the next start serves it secured; running
// it again changes nothing; the way back after it works.
func TestSecureRootOptsAnExistingRootIn(t *testing.T) {
	bin := realDoltBin(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BEADS_SHARED_SERVER_DIR", filepath.Join(t.TempDir(), "unrelated-shared"))
	ctx := context.Background()
	rootDir := t.TempDir()
	olderStore(t, bin, rootDir)
	assert.False(t, RootAlreadySecured(rootDir, ""), "an older store is not secured")

	res, err := SecureRoot(ctx, rootDir, "")
	require.NoError(t, err)
	assert.Equal(t, SecureRootResult{CreatedPassword: true, SetOnAccount: true}, res)
	assert.True(t, RootAlreadySecured(rootDir, ""), "secure-root's check before it stops a server")
	stored, err := managedroot.Stored(rootDir)
	require.NoError(t, err)
	require.NotEmpty(t, stored)
	privFile := filepath.Join(rootDir, ".doltcfg", "privileges.db")
	assert.False(t, managedroot.OfflineSecureNeeded(privFile, managedroot.SecuredMarkerPath(rootDir)), "the secured state is recorded")
	assert.True(t, ManagesRootPassword(rootDir, ""), "an opted-in root is managed from now on")

	s := newRealServer(t, bin, rootDir)
	require.NoError(t, s.Start(ctx))
	assert.Equal(t, stored, s.RootPassword())
	requireAccessDeniedInternal(t, internalPing(ctx, s, ""))
	require.NoError(t, internalPing(ctx, s, stored))
	require.NoError(t, s.Stop(ctx))

	again, err := SecureRoot(ctx, rootDir, "")
	require.NoError(t, err)
	assert.Equal(t, SecureRootResult{AlreadySecured: true}, again, "idempotent")
	still, err := managedroot.Stored(rootDir)
	require.NoError(t, err)
	assert.Equal(t, stored, still)

	// The way back.
	require.NoError(t, os.Rename(privFile, privFile+".aside"))
	require.NoError(t, os.Remove(managedroot.Path(rootDir)))
	older := newRealServer(t, bin, rootDir)
	startLikeAnOlderBD(t, older)
	require.NoError(t, internalPing(ctx, older, ""), "an older bd logs in after the way back")
	require.NoError(t, older.Stop(ctx))
	next := newRealServer(t, bin, rootDir)
	require.NoError(t, next.Start(ctx))
	requirePasswordlessUntouched(t, next, rootDir)
}

// TestSecureRootLeavesARootWithAnotherPasswordAlone: a root account an
// operator gave a password of their own is not replaced, and SecureRoot
// leaves no root_password behind, so the workspace stays as it was.
func TestSecureRootLeavesARootWithAnotherPasswordAlone(t *testing.T) {
	bin := realDoltBin(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BEADS_SHARED_SERVER_DIR", filepath.Join(t.TempDir(), "unrelated-shared"))
	ctx := context.Background()
	rootDir := t.TempDir()
	older := newRealServer(t, bin, rootDir)
	startLikeAnOlderBD(t, older)
	db, err := sql.Open("mysql", older.DSN(ctx, "", RootUser, ""))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "ALTER USER 'root'@'localhost' IDENTIFIED BY 'operator-chosen'")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.NoError(t, older.Stop(ctx))

	_, err = SecureRoot(ctx, rootDir, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already has a password")
	assert.NoFileExists(t, managedroot.Path(rootDir))
}

// TestSecureRootRefusesAPrivilegesFileWithNoRootAccount: with no root
// account there is nothing to give the password to; SecureRoot says so in
// its own words and leaves no root_password behind.
func TestSecureRootRefusesAPrivilegesFileWithNoRootAccount(t *testing.T) {
	bin := realDoltBin(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BEADS_SHARED_SERVER_DIR", filepath.Join(t.TempDir(), "unrelated-shared"))
	ctx := context.Background()
	rootDir := t.TempDir()
	older := newRealServer(t, bin, rootDir)
	startLikeAnOlderBD(t, older)
	db, err := sql.Open("mysql", older.DSN(ctx, "", RootUser, ""))
	require.NoError(t, err)
	for _, stmt := range []string{"CREATE USER 'admin'@'%'", "GRANT ALL ON *.* TO 'admin'@'%' WITH GRANT OPTION", "DROP USER 'root'@'localhost'"} {
		_, err = db.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	require.NoError(t, db.Close())
	require.NoError(t, older.Stop(ctx))

	_, err = SecureRoot(ctx, rootDir, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "has no root account")
	assert.NotContains(t, err.Error(), "already has a password")
	assert.NoFileExists(t, managedroot.Path(rootDir))
}

// TestSecureRootOnARootNoServerRanOn: with no privileges file yet,
// SecureRoot creates the password and the next start creates the root
// account with it.
func TestSecureRootOnARootNoServerRanOn(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BEADS_SHARED_SERVER_DIR", filepath.Join(t.TempDir(), "unrelated-shared"))
	rootDir := t.TempDir()
	res, err := SecureRoot(context.Background(), rootDir, "")
	require.NoError(t, err)
	assert.Equal(t, SecureRootResult{CreatedPassword: true, PendingStart: true}, res)
	assert.FileExists(t, managedroot.Path(rootDir))
}

// TestSecureRootRefusesTheSharedData: the shared server's data gets no
// managed password in this release.
func TestSecureRootRefusesTheSharedData(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	shared := filepath.Join(t.TempDir(), "shared-server")
	t.Setenv("BEADS_SHARED_SERVER_DIR", shared)
	root := filepath.Join(shared, "dolt")
	require.NoError(t, os.MkdirAll(root, 0o700))
	_, err := SecureRoot(context.Background(), root, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "shared server's data directory")
	assert.NoFileExists(t, managedroot.Path(root))
}

// TestWarnRootPasswordlessPrintsOnce: the advisory is said once per root,
// in this process and the next; with no advisory writer (--json, --quiet)
// nothing is printed or recorded, so a later run that shows advisories
// still says it.
func TestWarnRootPasswordlessPrintsOnce(t *testing.T) {
	root := t.TempDir()
	WarnRootPasswordless(nil, root)
	assert.NoFileExists(t, filepath.Join(root, passwordlessNoticeRecord), "no record without a writer")

	var first, second, third bytes.Buffer
	WarnRootPasswordless(&first, root)
	assert.Contains(t, first.String(), "bd dolt secure-root")
	assert.Contains(t, first.String(), "1.4.1 or later")
	WarnRootPasswordless(&second, root)
	assert.Empty(t, second.String(), "once per process")

	passwordlessNoticed.Delete(root) // a later bd process
	WarnRootPasswordless(&third, root)
	assert.Empty(t, third.String(), "once per workspace, across processes")
}

// TestDoltServerLeavesAnExistingRootWithAnUnreadablePrivilegesFileAlone: an existing passwordless
// store whose privileges file bd cannot read (here a symlink, which Dolt
// follows) keeps its passwordless root: no root_password is created, the
// start serves it, and once the file is a regular file again a later start
// still does not secure it without bd dolt secure-root.
func TestDoltServerLeavesAnExistingRootWithAnUnreadablePrivilegesFileAlone(t *testing.T) {
	bin := realDoltBin(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BEADS_SHARED_SERVER_DIR", filepath.Join(t.TempDir(), "unrelated-shared"))
	ctx := context.Background()
	rootDir := t.TempDir()
	olderStore(t, bin, rootDir)
	privFile := filepath.Join(rootDir, ".doltcfg", "privileges.db")
	real := privFile + ".real"
	require.NoError(t, os.Rename(privFile, real))
	require.NoError(t, os.Symlink(filepath.Base(real), privFile))

	assert.False(t, ManagesRootPassword(rootDir, ""), "a privileges file bd cannot read does not make bd manage an existing root")
	s := newRealServer(t, bin, rootDir)
	require.NoError(t, s.Start(ctx))
	requirePasswordlessUntouched(t, s, rootDir)
	require.NoError(t, s.Stop(ctx))

	require.NoError(t, os.Remove(privFile))
	require.NoError(t, os.Rename(real, privFile))
	next := newRealServer(t, bin, rootDir)
	require.NoError(t, next.Start(ctx))
	requirePasswordlessUntouched(t, next, rootDir)
	assert.NoFileExists(t, managedroot.SecuredMarkerPath(rootDir))
}
