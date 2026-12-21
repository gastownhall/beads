package server_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	mysqldrv "github.com/go-sql-driver/mysql"
	"github.com/steveyegge/beads/internal/doltsecure"
	"github.com/steveyegge/beads/internal/managedroot"
	"github.com/steveyegge/beads/internal/storage/dbproxy/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func TestEnsureRootPasswordCreatesPrivateFile(t *testing.T) {
	root := t.TempDir()
	pw, err := server.EnsureRootPassword(root, "")
	require.NoError(t, err)
	assert.Regexp(t, hex64, pw)

	info, err := os.Lstat(server.RootPasswordPath(root))
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular())
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	data, err := os.ReadFile(server.RootPasswordPath(root))
	require.NoError(t, err)
	first, bound, _ := strings.Cut(string(data), "\n")
	assert.Equal(t, pw, first)
	assert.True(t, strings.HasPrefix(bound, "bound "), "the file names the directory it was created in")

	again, err := server.EnsureRootPassword(root, "")
	require.NoError(t, err)
	assert.Equal(t, pw, again, "an existing password is reused, not replaced")

	other, err := server.EnsureRootPassword(t.TempDir(), "")
	require.NoError(t, err)
	assert.NotEqual(t, pw, other, "each server root gets its own random password")

	leftovers, err := filepath.Glob(filepath.Join(root, "."+server.RootPasswordFileName+".*"))
	require.NoError(t, err)
	assert.Empty(t, leftovers, "no temp file is left behind")
}

func TestEnsureRootPasswordConcurrentCallersAgree(t *testing.T) {
	root := t.TempDir()
	const n = 16
	got := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i], errs[i] = server.EnsureRootPassword(root, "")
		}(i)
	}
	wg.Wait()
	for i := 0; i < n; i++ {
		require.NoError(t, errs[i])
		assert.Equal(t, got[0], got[i])
	}
}

func TestEnsureRootPasswordRefusesUnsafeFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits and symlinks")
	}
	t.Run("group or world access", func(t *testing.T) {
		root := t.TempDir()
		pw, err := server.EnsureRootPassword(root, "")
		require.NoError(t, err)
		require.NoError(t, os.Chmod(server.RootPasswordPath(root), 0o644))
		_, err = server.EnsureRootPassword(root, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "chmod 600")
		assert.NotContains(t, err.Error(), pw, "the error must not print the password")
	})
	t.Run("symlink", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(t.TempDir(), "elsewhere")
		require.NoError(t, os.WriteFile(target, []byte(strings.Repeat("a", 64)+"\n"), 0o600))
		require.NoError(t, os.Symlink(target, server.RootPasswordPath(root)))
		pw, err := server.EnsureRootPassword(root, "")
		require.NoError(t, err)
		assert.NotEqual(t, strings.Repeat("a", 64), pw, "a link bd did not make is never used")
		info, err := os.Lstat(server.RootPasswordPath(root))
		require.NoError(t, err)
		assert.True(t, info.Mode().IsRegular())
		got, _ := os.ReadFile(target)
		assert.Equal(t, strings.Repeat("a", 64)+"\n", string(got), "the link's target is untouched")
	})
	t.Run("malformed", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(server.RootPasswordPath(root), []byte("\n"), 0o600))
		pw, err := server.EnsureRootPassword(root, "")
		require.NoError(t, err, "a file bd did not create is moved aside")
		assert.Regexp(t, hex64, pw)
	})
}

func TestRootPasswordEnvReplacesInherited(t *testing.T) {
	pw := strings.Repeat("b", 64)
	env := server.RootPasswordEnv([]string{"PATH=/bin", "DOLT_ROOT_PASSWORD=inherited", "DOLT_ROOT_HOST=%"}, pw)
	assert.Equal(t, []string{"PATH=/bin", "DOLT_ROOT_PASSWORD=" + pw, "DOLT_ROOT_HOST=localhost"}, env)
}

func pingRoot(ctx context.Context, s *server.DoltServer, password string) error {
	db, err := sql.Open("mysql", s.DSN(ctx, "", server.RootUser, password))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	return db.PingContext(ctx)
}

func requireAccessDenied(t *testing.T, err error) {
	t.Helper()
	var me *mysqldrv.MySQLError
	require.True(t, errors.As(err, &me), "want a MySQL access-denied error, got %v", err)
	assert.Equal(t, uint16(1045), me.Number)
}

// TestDoltServerRootRequiresPassword: the managed server's root account
// refuses a connection without the stored password and accepts one with it.
func TestDoltServerRootRequiresPassword(t *testing.T) {
	s, rootDir := newDoltServer(t)
	ctx := context.Background()
	require.NoError(t, s.Start(ctx))

	stored, err := server.EnsureRootPassword(rootDir, "")
	require.NoError(t, err)
	assert.Equal(t, stored, s.RootPassword())
	if runtime.GOOS != "windows" {
		info, err := os.Stat(server.RootPasswordPath(rootDir))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}

	requireAccessDenied(t, pingRoot(ctx, s, ""))
	requireAccessDenied(t, pingRoot(ctx, s, strings.Repeat("0", 64)))
	require.NoError(t, pingRoot(ctx, s, stored))
}

// TestDoltServerMigratesPasswordlessRoot: a server root whose account was
// created without a password (by a bd from before the stored password) gets
// the stored password when the next server starts on it, and the empty
// password stops working. The privileges file changed since the last secure
// (the ALTER below rewrote it), so the next start secures root OFFLINE before
// launch; the server's debug log therefore records no ALTER and, in
// particular, never the password.
func TestDoltServerMigratesPasswordlessRoot(t *testing.T) {
	bin := requireDolt(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	rootDir := t.TempDir()
	ctx := context.Background()

	first, err := server.NewDoltServer(bin, rootDir, writeConfig(t, freePort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	verifiedStopCleanup(t, first, rootDir)
	require.NoError(t, first.Start(ctx))
	stored := first.RootPassword()

	// Put the account back the way an older bd left it.
	db, err := sql.Open("mysql", first.DSN(ctx, "", server.RootUser, stored))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "ALTER USER 'root'@'localhost' IDENTIFIED BY ''")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.NoError(t, pingRoot(ctx, first, ""), "precondition: root is passwordless again")
	require.NoError(t, first.Stop(ctx))

	secondLog := filepath.Join(t.TempDir(), "server.log")
	second, err := server.NewDoltServer(bin, rootDir, writeConfig(t, freePort(t)), secondLog, 0, "")
	require.NoError(t, err)
	verifiedStopCleanup(t, second, rootDir)
	require.NoError(t, second.Start(ctx))
	assert.Equal(t, stored, second.RootPassword())
	requireAccessDenied(t, pingRoot(ctx, second, ""))
	require.NoError(t, pingRoot(ctx, second, stored))

	logged, err := os.ReadFile(secondLog)
	require.NoError(t, err)
	require.Contains(t, string(logged), "level=", "precondition: the debug log records lines")
	assert.NotContains(t, string(logged), "ALTER USER", "root is secured offline, so the server log records no ALTER")
	assert.NotContains(t, string(logged), stored, "the server log must not carry the root password")
}

func applyTo(ctx context.Context, s *server.DoltServer) func(string) string {
	return func(password string) string { return s.DSN(ctx, "", server.RootUser, password) }
}

// TestApplyRootPasswordSetsTheAccountTheEmptyLoginMatched: a passwordless
// root account that is not root@localhost (root@'%', as an older Dolt or an
// operator may have left it) is the one an empty-password login over
// loopback matches. ApplyRootPassword sets the stored password on that
// account, so the empty password stops working, rather than failing on an
// ALTER of an account that does not exist.
func TestApplyRootPasswordSetsTheAccountTheEmptyLoginMatched(t *testing.T) {
	s, _ := newDoltServer(t)
	ctx := context.Background()
	require.NoError(t, s.Start(ctx))
	stored := s.RootPassword()

	db, err := sql.Open("mysql", s.DSN(ctx, "", server.RootUser, stored))
	require.NoError(t, err)
	for _, stmt := range []string{
		"CREATE USER 'root'@'%' IDENTIFIED BY ''",
		"GRANT ALL PRIVILEGES ON *.* TO 'root'@'%' WITH GRANT OPTION",
		"DROP USER 'root'@'localhost'",
	} {
		_, err := db.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	require.NoError(t, db.Close())
	require.NoError(t, pingRoot(ctx, s, ""), "precondition: a passwordless root@'%' answers loopback logins")

	require.NoError(t, server.ApplyRootPassword(ctx, applyTo(ctx, s), stored))
	requireAccessDenied(t, pingRoot(ctx, s, ""))
	require.NoError(t, pingRoot(ctx, s, stored))
}

// TestApplyRootPasswordRefusesAnotherPassword: a root account whose password
// is not the stored one (the file was replaced or deleted after the account
// got its password) leaves the server unusable. ApplyRootPassword fails
// closed, says how to recover, prints neither password, and changes nothing.
func TestApplyRootPasswordRefusesAnotherPassword(t *testing.T) {
	s, _ := newDoltServer(t)
	ctx := context.Background()
	require.NoError(t, s.Start(ctx))
	stored := s.RootPassword()
	other := strings.Repeat("ab", 32)

	err := server.ApplyRootPassword(ctx, applyTo(ctx, s), other)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "privileges.db")
	assert.NotContains(t, err.Error(), stored)
	assert.NotContains(t, err.Error(), other)
	require.NoError(t, pingRoot(ctx, s, stored), "a refused apply must not change the account")
	requireAccessDenied(t, pingRoot(ctx, s, ""))
}

// TestDoltServerStartFailsClosedWhenRootHasAnotherPassword: a server root
// whose root_password was lost after its account got the password is never
// handed out. The next Start generates a new password, the account refuses
// it and the empty one, and Start stops the server and says how to recover.
func TestDoltServerStartFailsClosedWhenRootHasAnotherPassword(t *testing.T) {
	bin := requireDolt(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	rootDir := t.TempDir()
	ctx := context.Background()

	first, err := server.NewDoltServer(bin, rootDir, writeConfig(t, freePort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	verifiedStopCleanup(t, first, rootDir)
	require.NoError(t, first.Start(ctx))
	require.NoError(t, first.Stop(ctx))
	require.NoError(t, os.Remove(server.RootPasswordPath(rootDir)))

	second, err := server.NewDoltServer(bin, rootDir, writeConfig(t, freePort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	verifiedStopCleanup(t, second, rootDir)
	err = second.Start(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "privileges.db")
	assert.False(t, second.Running(ctx))
	_, serr := os.Stat(filepath.Join(rootDir, server.PIDFileName))
	assert.True(t, os.IsNotExist(serr), "a fail-closed Start must not leave a pid file")
}

// offlineRootAccounts lists the root accounts in the privileges file under
// cfgDir, host to stored hash, with the dolt CLI and no server running.
func offlineRootAccounts(t *testing.T, bin, rootDir, cfgDir string) map[string]string {
	t.Helper()
	cmd := exec.Command(bin, "--data-dir", rootDir, "--doltcfg-dir", cfgDir,
		"--privilege-file", filepath.Join(cfgDir, "privileges.db"),
		"--branch-control-file", filepath.Join(cfgDir, "branch_control.db"),
		"sql", "-r", "csv", "--disable-auto-gc")
	cmd.Dir = rootDir
	cmd.Stdin = strings.NewReader("SELECT host, authentication_string FROM mysql.user WHERE user = 'root';\n")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, "dolt sql: %s", stderr.String())
	records, err := csv.NewReader(bytes.NewReader(out)).ReadAll()
	require.NoError(t, err)
	require.NotEmpty(t, records)
	accounts := map[string]string{}
	for _, rec := range records[1:] {
		accounts[rec[0]] = rec[1]
	}
	return accounts
}

// TestClearRootPasswordTakesOnlyTheStoredPasswordOff runs what the migration
// out of proxied-server mode runs against a real Dolt server root whose config
// keeps its privileges outside the root (cfg_dir): the stored password comes
// off root@localhost in the privileges file the config names, an operator's
// own root@'%' keeps its password, and root_password is gone. A second run,
// with nothing left to clear, needs no dolt at all.
func TestClearRootPasswordTakesOnlyTheStoredPasswordOff(t *testing.T) {
	bin := requireDolt(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	rootDir := t.TempDir()
	cfgDir := filepath.Join(t.TempDir(), "doltcfg")
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte(fmt.Sprintf("log_level: info\nlistener:\n  host: 127.0.0.1\n  port: %d\ncfg_dir: %s\n", freePort(t), cfgDir)), 0o600))
	ctx := context.Background()

	s, err := server.NewDoltServer(bin, rootDir, configPath, filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	verifiedStopCleanup(t, s, rootDir)
	require.NoError(t, s.Start(ctx))
	stored := s.RootPassword()
	db, err := sql.Open("mysql", s.DSN(ctx, "", server.RootUser, stored))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "CREATE USER 'root'@'%' IDENTIFIED BY 'operator-password'")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.NoError(t, s.Stop(ctx))

	before := offlineRootAccounts(t, bin, rootDir, cfgDir)
	require.Equal(t, managedroot.NativeHash(stored), strings.ToUpper(before["localhost"]), "precondition: the server set the stored password in the configured privileges file")
	_, statErr := os.Stat(filepath.Join(rootDir, ".doltcfg", "privileges.db"))
	require.True(t, os.IsNotExist(statErr), "precondition: the root's default privileges file is not the one in use")

	require.NoError(t, server.ClearRootPassword(ctx, bin, rootDir, configPath))

	after := offlineRootAccounts(t, bin, rootDir, cfgDir)
	assert.Equal(t, "", after["localhost"], "the stored password comes off root@localhost")
	assert.Equal(t, managedroot.NativeHash("operator-password"), strings.ToUpper(after["%"]), "an operator's own root account keeps its password")
	_, statErr = os.Lstat(server.RootPasswordPath(rootDir))
	assert.True(t, os.IsNotExist(statErr), "root_password is removed")
	leftovers, err := filepath.Glob(filepath.Join(rootDir, "."+server.RootPasswordFileName+".*"))
	require.NoError(t, err)
	assert.Empty(t, leftovers)

	require.NoError(t, server.ClearRootPassword(ctx, "", rootDir, ""), "with no root_password there is nothing to clear")
}

// TestDoltServerOnTheSharedRootGetsNoManagedPassword starts the proxied
// server on the shared server's data directory, where bd migrate
// from-shared-server-to-proxied-server roots it, and on a root of its own. On
// the shared data Start creates no root_password and leaves root as Dolt
// creates it, so the shared-server workspaces that log in to the same data as
// root with no password keep working, and nothing can create a managed
// password there. A root of its own is still secured.
func TestDoltServerOnTheSharedRootGetsNoManagedPassword(t *testing.T) {
	bin := requireDolt(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	sharedServer := filepath.Join(t.TempDir(), "shared-server")
	t.Setenv("BEADS_SHARED_SERVER_DIR", sharedServer)
	sharedRoot := filepath.Join(sharedServer, "dolt")
	require.NoError(t, os.MkdirAll(sharedRoot, 0o700))
	ctx := context.Background()

	shared, err := server.NewDoltServer(bin, sharedRoot, writeConfig(t, freePort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	verifiedStopCleanup(t, shared, sharedRoot)
	require.NoError(t, shared.Start(ctx))
	assert.Empty(t, shared.RootPassword(), "no managed password is presented on the shared data")
	_, statErr := os.Lstat(server.RootPasswordPath(sharedRoot))
	assert.True(t, os.IsNotExist(statErr), "no root_password is created on the shared data")
	require.NoError(t, pingRoot(ctx, shared, ""), "root on the shared data keeps its empty password")
	_, err = server.EnsureRootPassword(sharedRoot, "")
	require.Error(t, err, "nothing may create a managed password on the shared data")

	own, ownRoot := newDoltServer(t)
	require.NoError(t, own.Start(ctx))
	require.NotEmpty(t, own.RootPassword(), "a root of its own is still secured")
	assert.FileExists(t, server.RootPasswordPath(ownRoot))
	requireAccessDenied(t, pingRoot(ctx, own, ""))
	require.NoError(t, pingRoot(ctx, own, own.RootPassword()))
}

// TestDoltServerConfinesFileAccess: the root password composes with the
// private secure_file_priv directory (internal/doltsecure): a proxied managed
// server confines LOAD_FILE and INTO OUTFILE to that directory, on a
// dedicated root (password required) and on the shared server's data (no
// password), so an SQL client cannot read or write the user's files. bd's own
// queries still work.
func TestDoltServerConfinesFileAccess(t *testing.T) {
	bin := requireDolt(t)
	ctx := context.Background()

	probe := func(t *testing.T, s *server.DoltServer, rootDir string, secured bool) {
		t.Helper()
		require.NoError(t, s.Start(ctx))
		password := ""
		if secured {
			password = s.RootPassword()
			require.NotEmpty(t, password)
		} else {
			require.Empty(t, s.RootPassword())
		}
		db, err := sql.Open("mysql", s.DSN(ctx, "", server.RootUser, password))
		require.NoError(t, err)
		defer func() { _ = db.Close() }()

		var sfp string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT @@secure_file_priv").Scan(&sfp))
		require.NotEmpty(t, sfp, "secure_file_priv must confine file access")
		// The directory is the root's private one (internal/doltsecure), outside the root, and the
		// launch snapshot sets it exactly once: the root password steps
		// add no second injector.
		want, err := doltsecure.Dir(rootDir)
		require.NoError(t, err)
		snapshot, err := os.ReadFile(filepath.Join(rootDir, server.LaunchConfigFileName))
		require.NoError(t, err)
		assert.Equal(t, 1, strings.Count(string(snapshot), "secure_file_priv"), "the launch snapshot must set secure_file_priv exactly once:\n%s", snapshot)
		sfp = strings.TrimRight(sfp, `/\`)
		if r, err := filepath.EvalSymlinks(sfp); err == nil {
			sfp = r
		}
		if r, err := filepath.EvalSymlinks(want); err == nil {
			want = r
		}
		assert.Equal(t, want, sfp)

		outside := filepath.Join(t.TempDir(), "secret")
		require.NoError(t, os.WriteFile(outside, []byte("top-secret"), 0o600))
		var got sql.NullString
		require.NoError(t, db.QueryRowContext(ctx, "SELECT LOAD_FILE(?)", outside).Scan(&got))
		assert.False(t, got.Valid, "LOAD_FILE outside secure_file_priv must be NULL, got %q", got.String)
		written := filepath.Join(filepath.Dir(outside), "written")
		_, err = db.ExecContext(ctx, "SELECT 1 INTO OUTFILE '"+written+"'")
		assert.Error(t, err, "INTO OUTFILE outside secure_file_priv must fail")
		_, statErr := os.Stat(written)
		assert.True(t, os.IsNotExist(statErr), "INTO OUTFILE must not create %s", written)

		// bd creates the private parent, not the files directory itself.
		require.NoError(t, os.MkdirAll(sfp, 0o700))
		inside := filepath.Join(sfp, "ok")
		require.NoError(t, os.WriteFile(inside, []byte("inside-ok"), 0o600))
		require.NoError(t, db.QueryRowContext(ctx, "SELECT LOAD_FILE(?)", inside).Scan(&got))
		assert.Equal(t, "inside-ok", got.String)

		var one int
		assert.NoError(t, db.QueryRowContext(ctx, "SELECT 1").Scan(&one), "a normal query must still work")
	}

	t.Run("dedicated root (password)", func(t *testing.T) {
		s, rootDir := newDoltServer(t)
		probe(t, s, rootDir, true)
	})

	t.Run("shared data (no password)", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("USERPROFILE", os.Getenv("HOME"))
		sharedServer := filepath.Join(t.TempDir(), "shared-server")
		t.Setenv("BEADS_SHARED_SERVER_DIR", sharedServer)
		sharedRoot := filepath.Join(sharedServer, "dolt")
		require.NoError(t, os.MkdirAll(sharedRoot, 0o700))
		s, err := server.NewDoltServer(bin, sharedRoot, writeConfig(t, freePort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
		require.NoError(t, err)
		verifiedStopCleanup(t, s, sharedRoot)
		probe(t, s, sharedRoot, false)
	})
}

// TestClearRootPasswordReSecuresWhenRemoveFails covers a failed clear: the
// reverse migration clears root, then cannot remove
// root_password. Before the fix it left a passwordless root with the file
// still present; now ClearRootPassword re-secures the account with the stored
// password, so a server started on the data refuses an empty root login, and
// it tells the caller to re-run the migration.
func TestClearRootPasswordReSecuresWhenRemoveFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a 0500 directory to force os.Remove to fail")
	}
	bin := requireDolt(t)
	ctx := context.Background()

	s, rootDir := newDoltServer(t)
	require.NoError(t, s.Start(ctx))
	stored := s.RootPassword()
	require.NotEmpty(t, stored)
	require.NoError(t, s.Stop(ctx))

	// Make os.Remove(root_password) fail: the file lives directly in rootDir,
	// and a 0500 directory forbids unlinking its entries while the dolt CLI
	// can still reach .doltcfg/privileges.db to run the ALTER.
	require.NoError(t, os.Chmod(rootDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(rootDir, 0o700) })

	err := server.ClearRootPassword(ctx, bin, rootDir, "")
	require.Error(t, err, "clear must fail when root_password cannot be removed")
	assert.Contains(t, err.Error(), "re-run the migration")

	require.NoError(t, os.Chmod(rootDir, 0o700))
	// The account must be secured again, not left passwordless: a fresh start
	// (the migration is re-run or the workspace stays proxied) refuses an
	// empty root login and accepts the stored password.
	s2, err := server.NewDoltServer(bin, rootDir, writeConfig(t, freePort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	verifiedStopCleanup(t, s2, rootDir)
	require.NoError(t, s2.Start(ctx))
	assert.Equal(t, stored, s2.RootPassword(), "root_password is unchanged")
	requireAccessDenied(t, pingRoot(ctx, s2, ""))
	require.NoError(t, pingRoot(ctx, s2, stored))
}

// TestSecuresRootPasswordHonorsThePersistentMarker pins that the shared-root
// decision is persistent and environment-independent, and that only the
// record bd wrote for this very directory counts: a root marked while this
// process's environment resolves it as the shared data stays unsecured from
// a process with another environment; a copy of the record in another
// directory, a record moved onto a recreated directory, a symlinked record,
// a hand-written one, and any record in a root that holds a root_password
// are not honored; and a caller cannot mark a root that is not the shared
// data.
func TestSecuresRootPasswordHonorsThePersistentMarker(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "shared-server")
	t.Setenv("BEADS_SHARED_SERVER_DIR", shared)
	root := filepath.Join(shared, "dolt")
	require.NoError(t, os.MkdirAll(root, 0o700))
	server.MarkSharedRoot(root)
	marker := filepath.Join(root, ".bd_shared_root")
	require.FileExists(t, marker)

	// Another environment: the root is no longer the shared data by env.
	t.Setenv("BEADS_SHARED_SERVER_DIR", filepath.Join(t.TempDir(), "elsewhere"))
	assert.False(t, server.SecuresRootPassword(root), "the record keeps the shared data unsecured from another environment")
	_, err := server.EnsureRootPassword(root, "")
	assert.Error(t, err, "EnsureRootPassword must refuse a marked shared root")

	body, err := os.ReadFile(marker)
	require.NoError(t, err)

	// A dedicated root: nothing marks it, a caller cannot.
	own := t.TempDir()
	assert.True(t, server.SecuresRootPassword(own))
	server.MarkSharedRoot(own)
	assert.NoFileExists(t, filepath.Join(own, ".bd_shared_root"), "MarkSharedRoot records nothing for a root that is not the shared data")

	// A copy of the record (a clone, a checkout, a backup) is not honored.
	require.NoError(t, os.WriteFile(filepath.Join(own, ".bd_shared_root"), body, 0o600))
	assert.True(t, server.SecuresRootPassword(own), "a copied record names another directory")
	// Nor one rewritten to name this directory's path but not its inode.
	forged := strings.ReplaceAll(string(body), root, own)
	require.NoError(t, os.WriteFile(filepath.Join(own, ".bd_shared_root"), []byte(forged), 0o600))
	if runtime.GOOS != "windows" {
		assert.True(t, server.SecuresRootPassword(own), "a record with this path but another inode")
	}
	// Nor a symlink to a valid record.
	require.NoError(t, os.Remove(filepath.Join(own, ".bd_shared_root")))
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Symlink(marker, filepath.Join(own, ".bd_shared_root")))
		assert.True(t, server.SecuresRootPassword(own), "a symlinked record")
	}

	// The real record in a root that holds a root_password is ignored.
	_, _, err = managedroot.EnsureBound(root, nil)
	require.NoError(t, err)
	assert.True(t, server.SecuresRootPassword(root), "a root bd once secured keeps its password")
}

// TestDoltServerPlantedSharedRootRecordDoesNotDisableThePassword: a fresh
// dedicated root that a checkout filled with a shared-root record (the old
// notice name and a copy of a real record) is still secured, and the empty
// root login is refused.
func TestDoltServerPlantedSharedRootRecordDoesNotDisableThePassword(t *testing.T) {
	ctx := context.Background()
	s, rootDir := newDoltServer(t)
	body := "bd shared-root marker v2\nroot=" + rootDir + "\ndev=1\nino=1\n"
	for name, content := range map[string]string{".bd-proxied-root-unprotected-notice": "planted\n", ".bd_shared_root": body} {
		require.NoError(t, os.WriteFile(filepath.Join(rootDir, name), []byte(content), 0o600))
	}
	require.True(t, server.SecuresRootPassword(rootDir))
	require.NoError(t, s.Start(ctx))
	require.NotEmpty(t, s.RootPassword(), "a planted record must not leave the root passwordless")
	requireAccessDenied(t, pingRoot(ctx, s, ""))
	require.NoError(t, pingRoot(ctx, s, s.RootPassword()))
}

// TestDoltServerStartSweepsAStaleLinkedTemp pins that a crash
// between linking root_password into place and removing its temp file leaves
// a second name for the live password beside it, which a backup or rsync of
// the root copies. Every managed start, holding the root lock, removes such
// an old temp even though root_password already exists, and keeps the
// password itself.
func TestDoltServerStartSweepsAStaleLinkedTemp(t *testing.T) {
	ctx := context.Background()
	s, rootDir := newDoltServer(t)
	require.NoError(t, s.Start(ctx))
	stored := s.RootPassword()
	require.NotEmpty(t, stored)
	require.NoError(t, s.Stop(ctx))

	stale := filepath.Join(rootDir, ".root_password.crashed")
	if err := os.Link(server.RootPasswordPath(rootDir), stale); err != nil {
		t.Skipf("no hard links here: %v", err)
	}
	old := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(stale, old, old))

	again, err := server.NewDoltServer(requireDolt(t), rootDir, writeConfig(t, freePort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	verifiedStopCleanup(t, again, rootDir)
	require.NoError(t, again.Start(ctx))
	assert.NoFileExists(t, stale, "a start must remove an old temp linked to the live password")
	assert.Equal(t, stored, again.RootPassword(), "the password is unchanged")
	requireAccessDenied(t, pingRoot(ctx, again, ""))
	require.NoError(t, pingRoot(ctx, again, stored))
}
