package server

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dolthub/dolt/go/libraries/doltcore/servercfg"
	mysql "github.com/go-sql-driver/mysql"
	"github.com/steveyegge/beads/internal/doltsecure"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/managedroot"
	"github.com/steveyegge/beads/internal/procid"
	"github.com/steveyegge/beads/internal/storage/dbproxy/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newFakeDoltServer builds a DoltServer whose dolt is this test binary in
// fake mode (see fakeDolt in testmain_test.go) and whose config names port at
// log_level info.
func newFakeDoltServer(t *testing.T, mode string, port int) (*DoltServer, string) {
	t.Helper()
	return newFakeDoltServerAtLevel(t, mode, port, "info")
}

// newFakeDoltServerAtLevel is newFakeDoltServer with the config's log_level.
func newFakeDoltServerAtLevel(t *testing.T, mode string, port int, logLevel string) (*DoltServer, string) {
	t.Helper()
	t.Setenv("BEADS_TEST_FAKE_DOLT", mode)
	rootDir := t.TempDir()
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte(fmt.Sprintf("log_level: %s\nlistener:\n  host: 127.0.0.1\n  port: %d\n", logLevel, port)), 0o600))
	s, err := NewDoltServer(os.Args[0], rootDir, cfg, filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	// The fake speaks no MySQL, so the root password step Start runs once
	// the server is ready is replaced; a test of that step puts
	// managedroot.Apply back (TestDoltServer_Start_FailsClosedWhenRoot-
	// PasswordCannotBeApplied).
	s.applyRootPassword = skipRootPassword
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = s.Stop(ctx)
	})
	return s, rootDir
}

// skipRootPassword stands in for managedroot.Apply against a stand-in dolt
// that speaks no MySQL.
func skipRootPassword(context.Context, func(string) string, string) (bool, error) { return false, nil }

// SkipRootPasswordForFakeDolt makes s skip the root password step Start runs
// once the server is ready, for a test outside this package whose stand-in
// dolt speaks no MySQL (test-only: this file is compiled into the test
// binary only).
func SkipRootPasswordForFakeDolt(s *DoltServer) { s.applyRootPassword = skipRootPassword }

func freeTestPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// TestDoltServer_Start_GivesUpAfterMaxPorts pins the bound on recovery: a
// dolt that reports its port taken on every launch ends Start after
// maxStartPortAttempts ports with ErrPortInUse naming the last one, and no
// runtime config is left behind.
func TestDoltServer_Start_GivesUpAfterMaxPorts(t *testing.T) {
	s, rootDir := newFakeDoltServer(t, "inuse", freeTestPort(t))
	asked := 0
	operatorPort := s.config.Port()
	s.SetPortConflictPolicy(func(_ string, inUsePort int) error {
		asked++
		assert.Equal(t, operatorPort, inUsePort, "the policy is asked about the operator config's port")
		return nil
	})

	err := s.Start(context.Background())
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrPortInUse), "got %v", err)
	assert.Contains(t, err.Error(), fmt.Sprintf("gave up after %d ports", maxStartPortAttempts))
	assert.Equal(t, 1, asked, "the policy judges the operator config's port, so it is asked once")
	_, serr := os.Stat(filepath.Join(rootDir, RuntimeConfigFileName))
	assert.True(t, os.IsNotExist(serr), "a failed Start must not leave a runtime config")
}

// TestDoltServer_Start_RetryNeverReusesALaunchedPort pins that a retry after
// a port conflict never lands on a port this Start has already launched on.
// The pickFreePort stand-in hands back earlier ports before fresh ones: the
// port just reported in use, the operator port and a port from two attempts
// back must all be skipped, and the last port is the last fresh one.
func TestDoltServer_Start_RetryNeverReusesALaunchedPort(t *testing.T) {
	operatorPort := 41001
	s, _ := newFakeDoltServer(t, "inuse", operatorPort)

	picks := []int{operatorPort, 41002, 41002, 41003, operatorPort, 41004, 41005}
	calls := 0
	oldPick := pickFreePort
	pickFreePort = func() (int, error) {
		if calls >= len(picks) {
			return 0, fmt.Errorf("pickFreePort called again after %d draws", len(picks))
		}
		port := picks[calls]
		calls++
		return port, nil
	}
	t.Cleanup(func() { pickFreePort = oldPick })

	s.SetPortConflictPolicy(func(string, int) error { return nil })

	err := s.Start(context.Background())
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrPortInUse), "got %v", err)
	assert.Contains(t, err.Error(), fmt.Sprintf("gave up after %d ports, the last %d", maxStartPortAttempts, 41005))
	assert.Equal(t, len(picks), calls, "each draw is used: one per accepted move plus one per repeated port")
}

// TestUseRuntimePort_BoundsRedraws pins that a pickFreePort which never
// returns a usable port ends the move with an error instead of drawing forever.
func TestUseRuntimePort_BoundsRedraws(t *testing.T) {
	rootDir := t.TempDir()
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte("log_level: info\nlistener:\n  host: 127.0.0.1\n  port: 40001\n"), 0o600))
	s, err := NewDoltServer(os.Args[0], rootDir, cfg, "", 0, "")
	require.NoError(t, err)

	oldPick := pickFreePort
	pickFreePort = func() (int, error) { return 40001, nil }
	t.Cleanup(func() { pickFreePort = oldPick })

	err = s.useRuntimePort(40001)
	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("after %d draws", maxPortRedraws))
	_, statErr := os.Stat(filepath.Join(rootDir, RuntimeConfigFileName))
	assert.True(t, os.IsNotExist(statErr), "a failed move must not leave a runtime config")
}

// TestDoltServer_Start_MissingReadyLineIsDiagnosed pins SF4: a dolt that
// answers on its port but never logs the ready line is not accepted, and the
// timeout error names the missing line and the log_level escape hatch.
func TestDoltServer_Start_MissingReadyLineIsDiagnosed(t *testing.T) {
	old := startReadyTimeout
	// The fake is this test binary, which takes a few seconds to start.
	startReadyTimeout = 30 * time.Second
	t.Cleanup(func() { startReadyTimeout = old })

	s, _ := newFakeDoltServer(t, "silent", freeTestPort(t))
	err := s.Start(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "never logged \"Server ready. Accepting connections.\"")
	assert.Contains(t, err.Error(), "although something answered")
	assert.Contains(t, err.Error(), "log_level to warning")
}

// TestDoltServer_Start_QuietLogLevelProvesListenerOwnership pins readiness
// for a config whose log level hides dolt's ready line (warning, which
// Beads-generated configs use so dolt does not log every connection): a
// greeting counts once the listener is shown to be the child's, a listener
// shown to be another process's ends Start with ErrPortInUse (so a
// PortConflictPolicy can move the port), and where ownership cannot be told
// the greeting decides. A listener the host lists no holder for is another
// process's where the host lists this process's own listeners, and unknown
// where it lists none; only that case runs the host probe.
func TestDoltServer_Start_QuietLogLevelProvesListenerOwnership(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ownership doltserver.Ownership
		provable  bool
		wantProbe bool
		wantInUse bool
	}{
		{name: "owned", ownership: doltserver.OwnershipOwned, provable: true},
		{name: "unknown", ownership: doltserver.OwnershipUnknown, provable: true},
		{name: "another process", ownership: doltserver.OwnershipForeign, provable: true, wantInUse: true},
		// Another user's socket (darwin), or a listener reached through a
		// forward (WSL2 mirrored networking).
		{name: "unlisted where own listeners are listed", ownership: doltserver.OwnershipUnlisted, provable: true, wantProbe: true, wantInUse: true},
		// WSL1 and some sandboxes list no sockets at all.
		{name: "unlisted where no listener is listed", ownership: doltserver.OwnershipUnlisted, provable: false, wantProbe: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newFakeDoltServerAtLevel(t, "silent", freeTestPort(t), "warning")
			asked, probed := 0, 0
			s.listenerOwner = func(pid, port int) doltserver.Ownership {
				asked++
				assert.Equal(t, s.pid, pid, "ownership is asked about the launched child")
				assert.Equal(t, s.config.Port(), port)
				return tc.ownership
			}
			s.ownerProvable = func() bool {
				probed++
				return tc.provable
			}
			err := s.Start(context.Background())
			assert.Positive(t, asked, "a greeting at a quiet log level must be checked for ownership")
			assert.Equal(t, tc.wantProbe, probed > 0, "the host probe runs only for an unlisted listener")
			if tc.wantInUse {
				require.Error(t, err)
				assert.ErrorIs(t, err, ErrPortInUse)
				assert.Contains(t, err.Error(), "another process")
				assert.False(t, s.Running(context.Background()))
				return
			}
			require.NoError(t, err)
			assert.True(t, s.Running(context.Background()))
		})
	}
}

// TestDoltServer_Start_QuietLogLevelRealOwnership runs the real ownership
// check against the fake child: on platforms that can tell (linux, darwin)
// the child's own listener is recognized, so Start succeeds on proven
// ownership, not on the unknown-ownership fallback.
func TestDoltServer_Start_QuietLogLevelRealOwnership(t *testing.T) {
	s, _ := newFakeDoltServerAtLevel(t, "silent", freeTestPort(t), "warning")
	var last doltserver.Ownership
	s.listenerOwner = func(pid, port int) doltserver.Ownership {
		last = doltserver.ClassifyListener(pid, port)
		return last
	}
	require.NoError(t, s.Start(context.Background()))
	assert.True(t, s.Running(context.Background()))
	if doltserver.ListenerOwnershipProvable() {
		assert.Equal(t, doltserver.OwnershipOwned, last, "the child's own listener must be proven its own")
	}
}

// holdTestPort listens on a free loopback port and accepts every
// connection, standing in for another process that took the port first.
func holdTestPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

// TestDoltServer_Start_UnknownOwnershipKeepsReadyLineProof pins readiness
// for the config cmd/bd generates on a host that cannot prove listener
// ownership (Windows, WSL1, some sandboxes): there it stays at log_level
// info, because only dolt's ready line then tells the dolt Start launched
// from another process holding its port. Such a listener answers at once,
// while dolt reaches its port check only after its own startup; its
// greeting must not count, dolt's port-in-use exit must reach the policy,
// and Start must come up on a moved port.
func TestDoltServer_Start_UnknownOwnershipKeepsReadyLineProof(t *testing.T) {
	foreign := holdTestPort(t)
	s, _ := newFakeDoltServerAtLevel(t, "slowbind", foreign, "info")
	s.listenerOwner = func(int, int) doltserver.Ownership { return doltserver.OwnershipUnknown }
	var asked []int
	s.SetPortConflictPolicy(func(_ string, inUsePort int) error {
		asked = append(asked, inUsePort)
		return nil
	})

	require.NoError(t, s.Start(context.Background()))
	assert.Equal(t, []int{foreign}, asked, "dolt's port-in-use exit must reach the policy")
	assert.NotEqual(t, foreign, s.config.Port(), "Start must not serve from the foreign listener's port")
	assert.True(t, s.Running(context.Background()))
}

// TestDoltServer_Start_QuietLogLevelMovesOffUnlistedListener pins readiness
// for the config cmd/bd generates on a host that lists this process's own
// listeners (log_level warning) when the listener on the port is listed as
// no process's: another user's socket, which lsof cannot see without
// privilege, or a Windows listener under WSL2's mirrored networking. Such a
// listener answers at once, while dolt reaches its port check only after
// its own startup; its greeting must not count, the port must reach the
// policy, and Start must come up on a moved port.
func TestDoltServer_Start_QuietLogLevelMovesOffUnlistedListener(t *testing.T) {
	foreign := holdTestPort(t)
	s, _ := newFakeDoltServerAtLevel(t, "slowbind", foreign, "warning")
	s.listenerOwner = func(_, port int) doltserver.Ownership {
		if port == foreign {
			return doltserver.OwnershipUnlisted
		}
		return doltserver.OwnershipOwned
	}
	s.ownerProvable = func() bool { return true }
	var asked []int
	s.SetPortConflictPolicy(func(_ string, inUsePort int) error {
		asked = append(asked, inUsePort)
		return nil
	})

	require.NoError(t, s.Start(context.Background()))
	assert.Equal(t, []int{foreign}, asked, "the unlisted listener's port must reach the policy")
	assert.NotEqual(t, foreign, s.config.Port(), "Start must not serve from the foreign listener's port")
	assert.True(t, s.Running(context.Background()))
}

// TestDoltServer_Start_FakeReadyLine is the positive control for the fake's
// ready line. The fake speaks no MySQL, so the root password step that follows
// the ready line is replaced (newFakeDoltServerAtLevel); TestDoltServer_Start_
// FailsClosedWhenRootPasswordCannotBeApplied covers that step against the
// same fake. Start still creates the stored root password and spawns the
// server with it.
func TestDoltServer_Start_FakeReadyLine(t *testing.T) {
	s, rootDir := newFakeDoltServer(t, "ready", freeTestPort(t))
	require.NoError(t, s.Start(context.Background()))
	assert.True(t, s.Running(context.Background()))
	pw, err := readRootPassword(RootPasswordPath(rootDir))
	require.NoError(t, err)
	assert.Equal(t, pw, s.RootPassword())
}

// TestDoltServer_Start_FailsClosedWhenRootPasswordCannotBeApplied pins that a
// server which logs the ready line but cannot be given the root password (here
// a listener that never completes the MySQL handshake) is not handed out:
// Start returns an error within managedroot.ApplyTimeout, stops the server and
// removes its pid file. The error is a managedroot.ApplyError, which the proxy
// child turns into the exit status that stops its parent respawning it.
func TestDoltServer_Start_FailsClosedWhenRootPasswordCannotBeApplied(t *testing.T) {
	old := managedroot.ApplyTimeout
	managedroot.ApplyTimeout = 3 * time.Second
	t.Cleanup(func() { managedroot.ApplyTimeout = old })

	s, rootDir := newFakeDoltServer(t, "ready", freeTestPort(t))
	s.applyRootPassword = managedroot.Apply
	start := time.Now()
	err := s.Start(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "root password")
	assert.True(t, managedroot.IsApplyError(err), "a root password failure must be a managedroot.ApplyError: %v", err)
	assert.Less(t, time.Since(start), startReadyTimeout+managedroot.ApplyTimeout+10*time.Second, "Start must give up, not hang")
	assert.False(t, s.Running(context.Background()))
	_, serr := os.Stat(filepath.Join(rootDir, PIDFileName))
	assert.True(t, os.IsNotExist(serr), "a fail-closed Start must not leave a pid file")

	// The attempt owned the root lock until the hand-off it never made, so it
	// must have released it, and Start's failure cleanup (which takes the
	// lock) must have run.
	lock, lerr := util.TryLock(filepath.Join(rootDir, LockFileName))
	require.NoError(t, lerr, "a fail-closed Start returned without releasing %s", LockFileName)
	lock.Unlock()
	assert.NoFileExists(t, s.launchSnapshotPath(), "Start's failure cleanup did not run")
}

// TestDoltServer_Start_SecuresAPasswordlessRootBeforeLaunch runs Start's
// offline step against real Dolt. The server root holds a privileges file an
// older bd's server wrote before root_password existed, so its root account
// has no password. Start must set the stored password in that file with the
// dolt CLI before it launches the server, so the server never accepts root
// with an empty password, and the apply once the server is ready then has
// nothing left to change.
func TestDoltServer_Start_SecuresAPasswordlessRootBeforeLaunch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stops the older server with an interrupt")
	}
	bin, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt not on PATH: %v", err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	rootDir := t.TempDir()
	writeCfg := func(port int) string {
		path := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf("log_level: info\nlistener:\n  host: 127.0.0.1\n  port: %d\n", port)), 0o600))
		return path
	}

	// The older bd's server: started without DOLT_ROOT_PASSWORD, it writes
	// the privileges file with a passwordless root@localhost.
	oldPort := freeTestPort(t)
	old := exec.Command(bin, "sql-server", "--config", writeCfg(oldPort)) //nolint:gosec // G204: the test's own dolt
	old.Dir = rootDir
	old.Env = managedroot.WithoutRootPasswordEnv(os.Environ())
	require.NoError(t, old.Start())
	deadline := time.Now().Add(30 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", oldPort), time.Second)
		if err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			_ = old.Process.Kill()
			t.Fatalf("the older server never listened: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	require.NoError(t, old.Process.Signal(os.Interrupt))
	_ = old.Wait()
	privFile := filepath.Join(rootDir, ".doltcfg", "privileges.db")
	require.FileExists(t, privFile, "precondition: the older server wrote its privileges file")

	// The first 1.4.1 start writes root_password; no secured marker exists
	// yet, so the offline step must run.
	stored, _, err := managedroot.Ensure(rootDir)
	require.NoError(t, err)
	require.True(t, managedroot.OfflineSecureNeeded(privFile, managedroot.SecuredMarkerPath(rootDir)), "precondition: no secured marker, so the offline step runs")

	s, err := NewDoltServer(bin, rootDir, writeCfg(freeTestPort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = s.Stop(ctx)
	})
	var offlineRan, offlineChanged, applyChanged bool
	realOffline, realApply := s.secureOffline, s.applyRootPassword
	s.secureOffline = func(ctx context.Context, c managedroot.OfflineCommand, password string) (bool, error) {
		offlineRan = true
		changed, err := realOffline(ctx, c, password)
		offlineChanged = changed
		return changed, err
	}
	s.applyRootPassword = func(ctx context.Context, dsnFor func(string) string, password string) (bool, error) {
		changed, err := realApply(ctx, dsnFor, password)
		applyChanged = changed
		return changed, err
	}
	ctx := context.Background()
	require.NoError(t, s.Start(ctx))
	assert.True(t, offlineRan, "Start must run the offline step on a privileges file older than root_password")
	assert.True(t, offlineChanged, "the offline step must set the stored password on the passwordless root")
	assert.False(t, applyChanged, "with the password set before the launch, the ready-time apply has nothing to change")

	ping := func(password string) error {
		db, err := sql.Open("mysql", s.DSN(ctx, "", RootUser, password))
		if err != nil {
			return err
		}
		defer func() { _ = db.Close() }()
		return db.PingContext(ctx)
	}
	assert.True(t, managedroot.IsAccessDenied(ping("")), "root must refuse an empty password")
	require.NoError(t, ping(stored))
}

// TestWarnSharedRootUnprotectedPrintsOnce pins the notice a proxied-server
// workspace on the shared server's data gets: once per directory, in this
// process and in the next (the record it leaves stops a later bd too), and
// every time the migration onto that data asks for it, which records
// nothing. The protection records (and a planted symlink as the notice
// record) do not silence it.
func TestWarnSharedRootUnprotectedPrintsOnce(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{".bd-proxied-root-unprotected-notice", sharedRootMarkerFile} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("planted\n"), 0o600))
	}
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Symlink(filepath.Join(root, sharedRootMarkerFile), filepath.Join(root, sharedRootNoticeRecord)))
	}
	var first, second bytes.Buffer
	WarnSharedRootUnprotected(&first, root, false)
	WarnSharedRootUnprotected(&second, root, false)
	assert.Contains(t, first.String(), "shared server's directory ("+root+")")
	assert.Contains(t, first.String(), "a proxied-server root of its own")
	assert.Empty(t, second.String(), "a second call in the same process prints nothing")
	info, err := os.Lstat(filepath.Join(root, sharedRootNoticeRecord))
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular(), "the record replaced the planted link")

	sharedRootNoticed.Delete(root) // as in a later bd process
	var later bytes.Buffer
	WarnSharedRootUnprotected(&later, root, false)
	assert.Empty(t, later.String(), "a later process finds the record and prints nothing")

	migrated := t.TempDir()
	var m1, m2, open bytes.Buffer
	WarnSharedRootUnprotected(&m1, migrated, true)
	WarnSharedRootUnprotected(&m2, migrated, true)
	assert.NotEmpty(t, m1.String(), "the migration says it")
	assert.NotEmpty(t, m2.String(), "every time")
	assert.NoFileExists(t, filepath.Join(migrated, sharedRootNoticeRecord), "and records nothing")
	WarnSharedRootUnprotected(&open, migrated, false)
	assert.NotEmpty(t, open.String(), "the first open after the migration still says it once")
}

func TestDoltServerStartUsesValidatedLaunchSnapshot(t *testing.T) {
	s, rootDir := newFakeDoltServer(t, "ready", freeTestPort(t))
	original, err := os.ReadFile(s.configPath)
	require.NoError(t, err)
	wantPort := s.config.Port()
	s.SetConfigValidator(func(servercfg.ServerConfig) error {
		return os.WriteFile(s.configPath, []byte("invalid: [operator mutation\n"), 0o600)
	})

	require.NoError(t, s.Start(context.Background()))
	assert.Equal(t, s.launchSnapshotPath(), s.launchConfigPath)
	body, err := os.ReadFile(s.launchSnapshotPath())
	require.NoError(t, err)
	// The operator's bytes, plus secure_file_priv (launchConfig).
	requireOneInjectedLine(t, string(body), string(original), 0)
	assert.Equal(t, privateFilesDir(t, rootDir), s.config.SystemVars()["secure_file_priv"])
	assert.Equal(t, wantPort, s.config.Port())
	info, err := os.Stat(s.launchSnapshotPath())
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	conn, err := s.Dial(context.Background())
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}

func TestDoltServerConfigValidatorRejectsBeforeSpawn(t *testing.T) {
	s, rootDir := newFakeDoltServer(t, "ready", freeTestPort(t))
	s.SetConfigValidator(func(servercfg.ServerConfig) error {
		return errors.New("managed config rejected")
	})

	err := s.Start(context.Background())
	require.ErrorContains(t, err, "managed config rejected")
	assert.False(t, s.Running(context.Background()))
	_, err = os.Stat(s.launchSnapshotPath())
	assert.True(t, os.IsNotExist(err), "rejected validation must remove the launch snapshot")
	_, err = os.Stat(filepath.Join(rootDir, PIDFileName))
	assert.True(t, os.IsNotExist(err), "validation must reject before spawning")
}

// TestUseRuntimePort_CopiesRawText pins that the runtime config carries the
// operator config's environment placeholders and "$$" escapes unexpanded:
// dolt interpolates the runtime file when it reads it, so expanding them here
// would expand them twice and put their values on disk. The server's own
// view (Dial, DSN) still uses the interpolated values.
func TestUseRuntimePort_CopiesRawText(t *testing.T) {
	t.Setenv("BD_TEST_HOST", "127.0.0.1")
	rootDir := t.TempDir()
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte("log_level: info\ndata_dir: \"a$$b\"\nlistener:\n  host: ${BD_TEST_HOST}\n  port: 40001\n"+
		"system_variables:\n  secure_file_priv: \"/srv/sfp$$dir\"\n"), 0o600))
	s, err := NewDoltServer(os.Args[0], rootDir, cfg, "", 0, "")
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", s.config.Host())
	require.NoError(t, os.WriteFile(cfg, []byte("log_level: info\nlistener:\n  host: 127.0.0.1\n  port: 40002\n"), 0o600))

	require.NoError(t, s.useRuntimePort(40001))

	body, err := os.ReadFile(filepath.Join(rootDir, RuntimeConfigFileName))
	require.NoError(t, err)
	assert.Contains(t, string(body), "${BD_TEST_HOST}", "placeholder must be copied, not expanded")
	assert.Contains(t, string(body), "a$$b", "a $$ escape must be copied, not unescaped")
	assert.Contains(t, string(body), "/srv/sfp$$dir", "secure_file_priv must be carried, unexpanded")
	assert.Equal(t, "/srv/sfp$dir", s.config.SystemVars()["secure_file_priv"], "dolt reads the moved config's secure_file_priv")
	assert.Equal(t, "127.0.0.1", s.config.Host(), "the server dials the interpolated host")
	assert.NotEqual(t, 40001, s.config.Port())
	assert.Equal(t, filepath.Join(rootDir, RuntimeConfigFileName), s.launchConfigPath)
	info, err := os.Stat(filepath.Join(rootDir, RuntimeConfigFileName))
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

// TestUseRuntimePort_KeepsSecureFilePriv pins that a port move does not
// unconfine the server: the runtime config is the config with only
// listener.port changed, so the secure_file_priv Beads generates (or an
// operator set) is the one the moved server runs with.
func TestUseRuntimePort_KeepsSecureFilePriv(t *testing.T) {
	rootDir := t.TempDir()
	filesDir := filepath.Join(t.TempDir(), "dolt-server-files")
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte("log_level: info\nlistener:\n  host: 127.0.0.1\n  port: 40001\nsystem_variables:\n  secure_file_priv: "+fmt.Sprintf("%q", filesDir)+"\n"), 0o600))
	s, err := NewDoltServer(os.Args[0], rootDir, cfg, "", 0, "")
	require.NoError(t, err)

	require.NoError(t, s.useRuntimePort(40001))

	body, err := os.ReadFile(filepath.Join(rootDir, RuntimeConfigFileName))
	require.NoError(t, err)
	moved, err := servercfg.NewYamlConfig(body)
	require.NoError(t, err)
	assert.NotEqual(t, 40001, moved.Port())
	assert.Equal(t, filesDir, moved.SystemVars()["secure_file_priv"])
}

// privateFilesDir is doltsecure.Dir(rootDir).
func privateFilesDir(t *testing.T, rootDir string) string {
	t.Helper()
	dir, err := doltsecure.Dir(rootDir)
	require.NoError(t, err)
	return dir
}

// requireOneInjectedLine fails unless body, a launch snapshot, is operator
// with exactly one line added, at line index at:
// "system_variables: {secure_file_priv: ...}". The directory itself is
// checked through the parsed config, not the quoted text, so the check holds
// for a Windows path too.
func requireOneInjectedLine(t *testing.T, body, operator string, at int) {
	t.Helper()
	assert.Equal(t, 1, strings.Count(body, "secure_file_priv"), "secure_file_priv must be set exactly once:\n%s", body)
	lines := strings.SplitAfter(body, "\n")
	for i, line := range lines {
		if !strings.HasPrefix(line, "system_variables: {secure_file_priv: ") {
			continue
		}
		assert.Equal(t, at, i, "line bd added")
		assert.True(t, strings.HasSuffix(line, "}\n"), "line bd added: %q", line)
		rest := strings.Join(append(append([]string{}, lines[:i]...), lines[i+1:]...), "")
		assert.Equal(t, operator, rest, "the snapshot must be the operator config plus one line")
		return
	}
	t.Fatalf("the launch snapshot has no secure_file_priv line:\n%s", body)
}

// TestUseRuntimePort_RefusesAConfigWithoutSecureFilePriv: a port move never
// produces a config that runs the server unconfined.
func TestUseRuntimePort_RefusesAConfigWithoutSecureFilePriv(t *testing.T) {
	rootDir := t.TempDir()
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte("log_level: info\nlistener:\n  host: 127.0.0.1\n  port: 40001\n"), 0o600))
	s, err := NewDoltServer(os.Args[0], rootDir, cfg, "", 0, "")
	require.NoError(t, err)
	require.ErrorContains(t, s.useRuntimePort(40001), "secure_file_priv")
	assert.Empty(t, s.launchConfigPath, "the unconfined runtime config must not become the launch config")
}

// newOperatorConfigServer is newFakeDoltServer with body as the operator
// config, and the server's root and config path.
func newOperatorConfigServer(t *testing.T, body string) (*DoltServer, string, string) {
	t.Helper()
	t.Setenv("BEADS_TEST_FAKE_DOLT", "ready")
	rootDir := t.TempDir()
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte(body), 0o600))
	s, err := NewDoltServer(os.Args[0], rootDir, cfg, filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	s.applyRootPassword = skipRootPassword // the fake speaks no MySQL
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = s.Stop(ctx)
	})
	return s, rootDir, cfg
}

// TestDoltServerStartConfinesFileAccessInTheLaunchSnapshot pins how Start
// confines the server's SQL file access when the operator config sets no
// secure_file_priv: the launch snapshot is the operator config byte for byte
// (comments, and a ${VAR} placeholder in a non-string field of a flow
// mapping, which a typed round trip of the uninterpolated text cannot even
// parse) plus the setting, naming the files directory in the root's private
// parent outside the workspace (doltsecure.Dir); the operator config itself
// is never modified; and the parent is created 0700, the directory itself
// not.
func TestDoltServerStartConfinesFileAccessInTheLaunchSnapshot(t *testing.T) {
	port := freeTestPort(t)
	t.Setenv("BD_TEST_AUTOCOMMIT", "true")
	raw := fmt.Sprintf("# operator config\nlog_level: info\nlistener:\n  host: 127.0.0.1\n  port: %d\n"+
		"behavior: {autocommit: ${BD_TEST_AUTOCOMMIT}} # keep\n", port)
	s, rootDir, cfgPath := newOperatorConfigServer(t, raw)

	require.NoError(t, s.Start(context.Background()))
	body, err := os.ReadFile(s.launchSnapshotPath())
	require.NoError(t, err)
	requireOneInjectedLine(t, string(body), raw, 1)
	assert.Equal(t, privateFilesDir(t, rootDir), s.config.SystemVars()["secure_file_priv"])
	operator, err := os.ReadFile(cfgPath)
	require.NoError(t, err)
	assert.Equal(t, raw, string(operator), "the operator config must never be modified")
	assert.NoDirExists(t, privateFilesDir(t, rootDir), "bd does not create the directory")
	parent := filepath.Dir(privateFilesDir(t, rootDir))
	if runtime.GOOS != "windows" {
		info, err := os.Lstat(parent)
		require.NoError(t, err)
		assert.True(t, info.IsDir())
		assert.Equal(t, os.FileMode(0o700), info.Mode().Perm(), "bd creates the private parent 0700")
	}
}

// TestDoltServerStartOverridesAnOperatorSecureFilePriv: whatever the config
// sets (a directory, "", null, a relative path, a placeholder), the launch
// snapshot names the root's private directory; only with
// BEADS_DOLT_SECURE_FILE_PRIV=keep is a value of the config's own kept.
func TestDoltServerStartOverridesAnOperatorSecureFilePriv(t *testing.T) {
	t.Setenv("BD_TEST_SFP_EMPTY", "''")
	t.Setenv("BD_TEST_SFP_NULL", "~")
	for name, value := range map[string]string{
		"a directory": "/srv/imports", "empty": `""`, "null": "~", "relative": ".", "root": "/",
		"a placeholder": "${PWD}/files", "placeholder to ''": "${BD_TEST_SFP_EMPTY}", "placeholder to null": "${BD_TEST_SFP_NULL}",
	} {
		t.Run(name, func(t *testing.T) {
			raw := fmt.Sprintf("log_level: info\nlistener:\n  host: 127.0.0.1\n  port: %d\nsystem_variables:\n  secure_file_priv: %s\n", freeTestPort(t), value)
			s, rootDir, cfgPath := newOperatorConfigServer(t, raw)
			require.NoError(t, s.Start(context.Background()))
			assert.Equal(t, privateFilesDir(t, rootDir), s.config.SystemVars()["secure_file_priv"])
			body, err := os.ReadFile(s.launchSnapshotPath())
			require.NoError(t, err)
			assert.Equal(t, 1, strings.Count(body2s(body), "secure_file_priv"))
			operator, err := os.ReadFile(cfgPath)
			require.NoError(t, err)
			assert.Equal(t, raw, string(operator), "the operator config must never be modified")
		})
	}
	t.Run("kept with BEADS_DOLT_SECURE_FILE_PRIV=keep", func(t *testing.T) {
		t.Setenv("BEADS_DOLT_SECURE_FILE_PRIV", "keep")
		// A home of the test's own: a kept value inside the home directory is
		// refused, and the system temp directory, where the value lives, is
		// inside the user's real home on Windows (%LOCALAPPDATA%\Temp).
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		// Outside the workspace: the root here is a temp directory, and the
		// workspace check covers the directory that holds it.
		imports, err := os.MkdirTemp("", "imports")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(imports) })
		raw := fmt.Sprintf("log_level: info\nlistener:\n  host: 127.0.0.1\n  port: %d\nsystem_variables:\n  secure_file_priv: %q\n", freeTestPort(t), imports)
		// The config too must be outside the workspace and any git work tree.
		cfgDir, err := os.MkdirTemp("", "cfg")
		require.NoError(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(cfgDir) })
		cfgPath := filepath.Join(cfgDir, "config.yaml")
		require.NoError(t, os.WriteFile(cfgPath, []byte(raw), 0o600))
		t.Setenv("BEADS_TEST_FAKE_DOLT", "ready")
		s, err := NewDoltServer(os.Args[0], t.TempDir(), cfgPath, filepath.Join(t.TempDir(), "server.log"), 0, "")
		require.NoError(t, err)
		s.applyRootPassword = skipRootPassword // the fake speaks no MySQL
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			_ = s.Stop(ctx)
		})
		require.NoError(t, s.Start(context.Background()))
		body, rerr := os.ReadFile(s.launchSnapshotPath())
		require.NoError(t, rerr)
		assert.Equal(t, raw, string(body))
		assert.Equal(t, imports, s.config.SystemVars()["secure_file_priv"])
	})
}

func body2s(b []byte) string { return string(b) }

// TestKeptValueRefusals: with BEADS_DOLT_SECURE_FILE_PRIV=keep, a value that
// resolves (through a symlink too) to /, the home directory or a directory
// that holds it, or that lies in the workspace or a git work tree, is
// refused; a value that confines nothing is refused too.
func TestKeptValueRefusals(t *testing.T) {
	t.Setenv("BEADS_DOLT_SECURE_FILE_PRIV", "keep")
	// The home in the form a resolved path takes (on Windows the temp
	// directory can be spelled with an 8.3 short name), so "a link to home"
	// resolves to the home itself.
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	ws := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".beads", "dolt"), 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(ws, ".git"), 0o700))
	links := t.TempDir()
	toRoot, toHome := filepath.Join(links, "to-root"), filepath.Join(links, "to-home")
	require.NoError(t, os.Symlink("/", toRoot))
	require.NoError(t, os.Symlink(home, toHome))
	root := filepath.Join(ws, ".beads", "dolt")
	dir := filepath.Join(t.TempDir(), "private", "files")
	for name, tc := range map[string]struct{ value, want string }{
		"a link to /":            {toRoot, "file system root"},
		"a link to home":         {toHome, "home directory"},
		"home":                   {home, "home directory"},
		"inside the workspace":   {filepath.Join(ws, ".beads", "files"), "inside the workspace"},
		"inside a git work tree": {filepath.Join(ws, "imports"), "git work tree"},
		"relative":               {".", "not an absolute path"},
		"inside home":            {filepath.Join(home, "Documents"), "inside your home directory"},
	} {
		t.Run(name, func(t *testing.T) {
			raw := "listener:\n  host: 127.0.0.1\n  port: 40001\nsystem_variables:\n  secure_file_priv: " + fmt.Sprintf("%q", tc.value) + "\n"
			_, _, err := launchConfig("/x/config.yaml", []byte(raw), filepath.Dir(root), dir)
			require.ErrorIs(t, err, ErrFileConfinement)
			assert.ErrorContains(t, err, tc.want)
		})
	}
	t.Run("a config inside the workspace", func(t *testing.T) {
		raw := "listener:\n  host: 127.0.0.1\n  port: 40001\nsystem_variables:\n  secure_file_priv: " + fmt.Sprintf("%q", filepath.Join(t.TempDir(), "imports")) + "\n"
		_, _, err := launchConfig(filepath.Join(root, "config.yaml"), []byte(raw), filepath.Dir(root), dir)
		require.ErrorIs(t, err, ErrFileConfinement)
		assert.ErrorContains(t, err, "inside the workspace")
	})
	t.Run("under ~/.beads", func(t *testing.T) {
		under := filepath.Join(home, ".beads", "imports")
		raw := "listener:\n  host: 127.0.0.1\n  port: 40001\nsystem_variables:\n  secure_file_priv: " + fmt.Sprintf("%q", under) + "\n"
		_, _, err := launchConfig("/x/config.yaml", []byte(raw), filepath.Dir(root), dir)
		require.NoError(t, err)
	})
	ok := filepath.Join(t.TempDir(), "imports")
	_, _, err = launchConfig("/x/config.yaml", []byte("listener:\n  host: 127.0.0.1\n  port: 40001\nsystem_variables:\n  secure_file_priv: "+fmt.Sprintf("%q", ok)+"\n"), filepath.Dir(root), dir)
	require.NoError(t, err)
}

// TestDoltServerStartRefusesAConfigItCannotConfine: the snapshot is judged
// as dolt reads it, placeholders expanded. A placeholder that adds a second
// spelling of secure_file_priv would leave the server confined at random,
// and a config bd cannot add
// the setting to without guessing (an anchored flow mapping) cannot be
// confined either, so Start refuses before it writes or spawns anything,
// with a refusal no retry can fix (ErrFileConfinement).
func TestDoltServerStartRefusesAConfigItCannotConfine(t *testing.T) {
	t.Setenv("BD_TEST_SFP_EMPTY", "''")
	t.Setenv("BD_TEST_SFP_NULL", "~")
	t.Setenv("BD_TEST_SFP_KEY", "SECURE_FILE_PRIV")
	t.Setenv("BD_TEST_SFP_LINES", "10\n  SECURE_FILE_PRIV: ''")
	for name, tmpl := range map[string]string{
		"key expands to a 2nd spelling": "system_variables:\n  ${BD_TEST_SFP_KEY}: ''\n",
		"value expands to more lines":   "system_variables:\n  max_connections: ${BD_TEST_SFP_LINES}\n",
		"set twice":                     "system_variables:\n  secure_file_priv: /a\n  SECURE_FILE_PRIV: /b\n",
		"an anchored flow mapping":      "system_variables: &sv {max_connections: 200}\n",
	} {
		t.Run(name, func(t *testing.T) {
			raw := fmt.Sprintf("log_level: info\nlistener:\n  host: 127.0.0.1\n  port: %d\n", freeTestPort(t)) + tmpl
			s, rootDir, _ := newOperatorConfigServer(t, raw)
			err := s.Start(context.Background())
			require.ErrorContains(t, err, "secure_file_priv")
			require.ErrorIs(t, err, ErrFileConfinement)
			assert.False(t, s.Running(context.Background()))
			assert.NoFileExists(t, filepath.Join(rootDir, PIDFileName), "nothing may be spawned")
			assert.NoFileExists(t, s.launchSnapshotPath())
		})
	}
}

// TestDoltServerStartFailuresARetryCanFixAreNotConfinementRefusals: only the
// refusals a retry would repeat are ErrFileConfinement; a port another
// process holds is not one.
func TestDoltServerStartFailuresARetryCanFixAreNotConfinementRefusals(t *testing.T) {
	s, _ := newFakeDoltServer(t, "inuse", freeTestPort(t))
	err := s.Start(context.Background())
	require.ErrorIs(t, err, ErrPortInUse)
	assert.NotErrorIs(t, err, ErrFileConfinement)
}

// TestPreflightFileConfinement: the config check Start makes before it
// launches a server, made by the bd about to spawn the proxy child, so that a
// refusal comes at once and says why.
func TestPreflightFileConfinement(t *testing.T) {
	t.Setenv("BD_TEST_SFP_EMPTY", "''")
	const listener = "log_level: info\nlistener:\n  host: 127.0.0.1\n  port: 40001\n"
	for name, tc := range map[string]struct{ config, want string }{
		"an anchored system_variables": {"system_variables: &sv {max_connections: 200}\n", "YAML anchor &sv"},
		"set twice":                    {"system_variables:\n  secure_file_priv: /a\n  SECURE_FILE_PRIV: /b\n", "more than once"},
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			err := PreflightFileConfinement(io.Discard, "/srv/config.yaml", []byte(listener+tc.config))
			require.ErrorIs(t, err, ErrFileConfinement)
			assert.ErrorContains(t, err, tc.want)
			assert.ErrorContains(t, err, "/srv/config.yaml")
		})
	}
	for name, config := range map[string]string{
		"no secure_file_priv":       listener,
		"the operator's own":        listener + "system_variables:\n  secure_file_priv: /srv/imports\n",
		"an empty one, filled in":   listener + "system_variables:\n  secure_file_priv: \"\"\n",
		"an anchored block mapping": listener + "system_variables: &sv\n  max_connections: 200\n",
	} {
		t.Run("accepts "+name, func(t *testing.T) {
			require.NoError(t, PreflightFileConfinement(io.Discard, "/srv/config.yaml", []byte(config)))
		})
	}
	assert.NoDirExists(t, filepath.Join(os.TempDir(), "bd-proxied-server-root"), "the stand-in root is never created")
}

// newScriptDoltServer builds a DoltServer whose dolt is a shell script that
// answers `config`/`init` and runs sqlServer (shell) for `sql-server`, with
// $port set to the --config file's listener.port. Shell scripts start in
// milliseconds, unlike the fake-mode test binary, which is what the
// fast-exit cases need.
func newScriptDoltServer(t *testing.T, sqlServer string) *DoltServer {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("stand-in dolt is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "dolt")
	script := "#!/bin/sh\ncase \"$1\" in\nconfig) echo fake; exit 0 ;;\ninit) exit 0 ;;\nsql-server)\n" +
		"  port=$(sed -n 's/^ *port: *\\([0-9][0-9]*\\).*/\\1/p' \"$3\" | head -n 1)\n" +
		sqlServer + "\n ;;\nesac\nexit 2\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o755))
	cfg := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte(fmt.Sprintf("log_level: info\nlistener:\n  host: 127.0.0.1\n  port: %d\n", freeTestPort(t))), 0o600))
	root := filepath.Join(dir, "root")
	require.NoError(t, os.MkdirAll(root, 0o755))
	s, err := NewDoltServer(bin, root, cfg, filepath.Join(dir, "server.log"), 0, "")
	require.NoError(t, err)
	s.applyRootPassword = skipRootPassword // the stand-in speaks no MySQL
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = s.Stop(ctx)
	})
	return s
}

// captureAfterChildGone makes the birth-identity capture lose the race the
// way a real fast-exiting dolt can: it waits long enough for the stand-in
// to have exited, then fails as procid does for a dead pid.
func captureAfterChildGone(t *testing.T) {
	t.Helper()
	old := captureBirth
	captureBirth = func(pid int) (procid.Token, error) {
		time.Sleep(300 * time.Millisecond)
		return "", fmt.Errorf("procid: process is no longer running: no such process")
	}
	t.Cleanup(func() { captureBirth = old })
}

// TestDoltServer_Start_FastPortInUseExitBeatsIdentityCapture pins that a
// child which reports its port taken and exits before Start captured its
// identity is still classified as ErrPortInUse (and so still recoverable),
// not reported as a fatal identity-capture failure.
func TestDoltServer_Start_FastPortInUseExitBeatsIdentityCapture(t *testing.T) {
	captureAfterChildGone(t)
	s := newScriptDoltServer(t, `  echo "Port $port already in use." >&2; exit 1`)
	err := s.Start(context.Background())
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrPortInUse), "got %v", err)
	assert.NotContains(t, err.Error(), "capture child birth identity")

	// With a policy, every move hits the same fast exit and Start keeps
	// recovering until its port budget runs out.
	s2 := newScriptDoltServer(t, `  echo "Port $port already in use." >&2; exit 1`)
	s2.SetPortConflictPolicy(func(string, int) error { return nil })
	err = s2.Start(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("gave up after %d ports", maxStartPortAttempts))
}

// TestDoltServer_Start_FastOtherExitBeatsIdentityCapture: a child that exits
// on its own for another reason is reported as having exited, with its
// status, not as an identity-capture failure.
func TestDoltServer_Start_FastOtherExitBeatsIdentityCapture(t *testing.T) {
	captureAfterChildGone(t)
	s := newScriptDoltServer(t, `  echo "some other startup failure" >&2; exit 3`)
	err := s.Start(context.Background())
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrPortInUse), "got %v", err)
	assert.Contains(t, err.Error(), "exited (status 3) before startup completed")
}

// TestDoltServer_Start_IdentityCaptureFailsWhileChildAlive: when the child is
// alive and the capture fails anyway, that failure is fatal, and the child is
// killed rather than left running.
func TestDoltServer_Start_IdentityCaptureFailsWhileChildAlive(t *testing.T) {
	old := captureBirth
	captureBirth = func(int) (procid.Token, error) { return "", errors.New("capture broke") }
	t.Cleanup(func() { captureBirth = old })

	s := newScriptDoltServer(t, `  exec sleep 30`)
	done := make(chan error, 1)
	go func() { done <- s.Start(context.Background()) }()
	select {
	case err := <-done:
		require.Error(t, err)
		assert.False(t, errors.Is(err, ErrPortInUse), "got %v", err)
		assert.Contains(t, err.Error(), "capture child birth identity: capture broke")
	case <-time.After(20 * time.Second):
		t.Fatal("Start did not return: the live child was not killed")
	}
	assert.False(t, s.Running(context.Background()))
}

// TestDoltServer_Start_CanceledDuringPortConflictReleasesLock pins the root
// lock's single owner while a start is settling. The child has said its port
// is taken, which with a port policy is a conflict Start would retry under
// the same lock, but the start ends some other way first (its context is
// canceled, as a stop that begins mid-boot does): Start does not retry, so
// it must release the lock, and its cleanup, which takes the lock, must run.
// A lock kept on the strength of the child's port-in-use line alone was
// never released here.
func TestDoltServer_Start_CanceledDuringPortConflictReleasesLock(t *testing.T) {
	s := newScriptDoltServer(t, `  echo "Port $port already in use." >&2; exec sleep 30`)
	s.SetPortConflictPolicy(func(string, int) error { return nil })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	err := s.Start(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, errors.Is(err, ErrPortInUse), "got %v", err)

	lock, err := util.TryLock(filepath.Join(s.rootDir, LockFileName))
	require.NoError(t, err, "Start returned without releasing %s", LockFileName)
	lock.Unlock()
	assert.NoFileExists(t, s.launchSnapshotPath(), "Start's failure cleanup did not run")
	assert.NoFileExists(t, s.runtimeConfigPath())
}

// TestDoltServer_Start_ImmediateExitRealCapture is the same fast port-in-use
// exit with the real identity capture: whichever of the capture and the
// child's exit wins, the result is ErrPortInUse.
func TestDoltServer_Start_ImmediateExitRealCapture(t *testing.T) {
	for i := 0; i < 10; i++ {
		s := newScriptDoltServer(t, `  echo "Port $port already in use." >&2; exit 1`)
		err := s.Start(context.Background())
		require.Error(t, err)
		require.True(t, errors.Is(err, ErrPortInUse), "attempt %d: got %v", i, err)
	}
}

// TestDoltServerStartRefusesARootInAWorldWritableDirectory: another user
// could replace a root in a directory anyone can write, so Start refuses it
// before it spawns anything; with the sticky bit (as /tmp has) it starts.
func TestDoltServerStartRefusesARootInAWorldWritableDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Unix modes are checked on Windows")
	}
	for name, mode := range map[string]os.FileMode{"open": 0o777, "group-writable (tightened)": 0o775, "sticky": 0o777 | os.ModeSticky} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("BEADS_TEST_FAKE_DOLT", "ready")
			shared := filepath.Join(t.TempDir(), "shared")
			require.NoError(t, os.Mkdir(shared, 0o700))
			require.NoError(t, os.Chmod(shared, mode)) //nolint:gosec // G302: the open mode is the point
			rootDir := filepath.Join(shared, "dolt")
			cfg := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(cfg, []byte(fmt.Sprintf("log_level: info\nlistener:\n  host: 127.0.0.1\n  port: %d\n", freeTestPort(t))), 0o600))
			s, err := NewDoltServer(os.Args[0], rootDir, cfg, filepath.Join(t.TempDir(), "server.log"), 0, "")
			require.NoError(t, err)
			s.applyRootPassword = skipRootPassword // the fake speaks no MySQL
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				_ = s.Stop(ctx)
			})
			err = s.Start(context.Background())
			if mode&os.ModeSticky != 0 {
				require.NoError(t, err)
				return
			}
			if mode&0o002 == 0 {
				require.NoError(t, err, "a group-writable directory the user owns is tightened")
				info, serr := os.Stat(shared)
				require.NoError(t, serr)
				assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
				return
			}
			require.ErrorIs(t, err, ErrFileConfinement)
			assert.ErrorContains(t, err, "chmod go-w")
			assert.NoFileExists(t, filepath.Join(rootDir, PIDFileName), "nothing may be spawned")
		})
	}
}

// TestPreflightFileConfinementAcceptsARelativeHome: the private directory
// falls back to <temp dir>/bd-<uid> when HOME is relative or unset, so the
// preflight does not refuse.
func TestPreflightFileConfinementAcceptsARelativeHome(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("HOME", "relhome")
	require.NoError(t, PreflightFileConfinement(io.Discard, "/srv/config.yaml", []byte("listener:\n  host: 127.0.0.1\n  port: 40001\n")))
}

// TestPreflightFileConfinementWarnsAboutAWideValue: with
// BEADS_DOLT_SECURE_FILE_PRIV=keep, a kept value other users can write is
// warned about once.
func TestPreflightFileConfinementWarnsAboutAWideValue(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Unix modes on Windows")
	}
	t.Setenv("BEADS_DOLT_SECURE_FILE_PRIV", "keep")
	open := filepath.Join(t.TempDir(), "open")
	require.NoError(t, os.Mkdir(open, 0o700))
	require.NoError(t, os.Chmod(open, 0o777)) //nolint:gosec // G302: the open mode is the point
	cfg := "listener:\n  host: 127.0.0.1\n  port: 40001\nsystem_variables:\n  secure_file_priv: " + fmt.Sprintf("%q", open) + "\n"
	var w strings.Builder
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, PreflightFileConfinement(&w, path, []byte(cfg)))
	assert.Contains(t, w.String(), "other users can write it")
	w.Reset()
	require.NoError(t, PreflightFileConfinement(&w, path, []byte(cfg)))
	assert.Empty(t, w.String(), "warned once per config")
}

// realDoltBin returns the real dolt on PATH, skipping when it is absent.
func realDoltBin(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("dolt")
	if err != nil {
		t.Skipf("dolt not on PATH: %v", err)
	}
	return bin
}

// internalConfig writes a minimal sql-server config at port for an internal
// (package server) test and returns its path.
func internalConfig(t *testing.T, port int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf("log_level: info\nlistener:\n  host: 127.0.0.1\n  port: %d\n", port)), 0o600))
	return path
}

// requireAccessDeniedInternal asserts err is a MySQL access-denied (1045).
func requireAccessDeniedInternal(t *testing.T, err error) {
	t.Helper()
	var me *mysql.MySQLError
	require.True(t, errors.As(err, &me), "want a MySQL access-denied error, got %v", err)
	require.Equal(t, uint16(1045), me.Number)
}

// internalPing opens a root connection to s with password and pings it.
func internalPing(ctx context.Context, s *DoltServer, password string) error {
	db, err := sql.Open("mysql", s.DSN(ctx, "", RootUser, password))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	return db.PingContext(ctx)
}

// TestStartSecuresAfterDowngradeRecreatesPrivileges covers a downgrade and
// re-upgrade. An older bd, after a privileges.db
// move-aside, writes a fresh passwordless privileges.db that is NEWER than
// root_password. The mtime heuristic skipped the offline step in that case and
// relied on the ready-time Apply, leaving an empty-password window. The
// fingerprint marker no longer matches the recreated file, so the offline step
// runs before the server launches and (being fatal) never races. This pins
// that the offline step runs, via the seam, and that the empty login is
// refused.
func TestStartSecuresAfterDowngradeRecreatesPrivileges(t *testing.T) {
	bin := realDoltBin(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	rootDir := t.TempDir()
	ctx := context.Background()

	// A first secured start: creates root with the password, writes the
	// secured marker.
	first, err := NewDoltServer(bin, rootDir, internalConfig(t, freeTestPort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	require.NoError(t, first.Start(ctx))
	stored := first.RootPassword()
	require.NotEmpty(t, stored)
	require.NoError(t, first.Stop(ctx))
	privFile := filepath.Join(rootDir, ".doltcfg", "privileges.db")
	require.FileExists(t, privFile)
	require.False(t, managedroot.OfflineSecureNeeded(privFile, managedroot.SecuredMarkerPath(rootDir)), "precondition: the marker matches after the first start")

	// Downgrade: an older bd moves privileges.db aside and recreates a
	// passwordless one that is newer than root_password. Model that by
	// rewriting privileges.db from a no-password server start, keeping
	// root_password, then making it newer than root_password.
	aside := filepath.Join(rootDir, ".doltcfg", "privileges.db.aside")
	require.NoError(t, os.Rename(privFile, aside))
	old := exec.Command(bin, "sql-server", "--config", internalConfig(t, freeTestPort(t))) //nolint:gosec // the test's own dolt
	old.Dir = rootDir
	old.Env = managedroot.WithoutRootPasswordEnv(os.Environ())
	require.NoError(t, old.Start())
	deadline := time.Now().Add(30 * time.Second)
	for {
		c, derr := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", first.config.Port()), time.Second)
		_ = c
		if derr != nil && time.Now().After(deadline) {
			break
		}
		if _, serr := os.Stat(privFile); serr == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = old.Process.Signal(os.Interrupt)
	_ = old.Wait()
	require.FileExists(t, privFile, "the older server recreated a passwordless privileges file")
	now := time.Now()
	require.NoError(t, os.Chtimes(privFile, now, now))
	require.NoError(t, os.Chtimes(managedroot.Path(rootDir), now.Add(-time.Hour), now.Add(-time.Hour)))
	require.True(t, managedroot.OfflineSecureNeeded(privFile, managedroot.SecuredMarkerPath(rootDir)),
		"the recreated privileges file must need the offline step despite being newer than root_password")

	// Re-upgrade: the offline step must run before launch.
	second, err := NewDoltServer(bin, rootDir, internalConfig(t, freeTestPort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	var offlineRan bool
	real := second.secureOffline
	second.secureOffline = func(ctx context.Context, c managedroot.OfflineCommand, password string) (bool, error) {
		offlineRan = true
		return real(ctx, c, password)
	}
	t.Cleanup(func() {
		sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = second.Stop(sctx)
	})
	require.NoError(t, second.Start(ctx))
	assert.True(t, offlineRan, "the offline secure step must run before the server launches")
	requireAccessDeniedInternal(t, internalPing(ctx, second, ""))
	require.NoError(t, internalPing(ctx, second, stored))
}

// TestStartFailsClosedWhenOfflineStepFails pins that an offline secure step
// that cannot run is fatal (ApplyError / the proxy exit-76 path), rather than
// launching a server with a passwordless root and racing Apply.
func TestStartFailsClosedWhenOfflineStepFails(t *testing.T) {
	bin := realDoltBin(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	rootDir := t.TempDir()
	ctx := context.Background()

	first, err := NewDoltServer(bin, rootDir, internalConfig(t, freeTestPort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	require.NoError(t, first.Start(ctx))
	require.NoError(t, first.Stop(ctx))
	// Invalidate the marker so the offline step is required.
	require.NoError(t, managedroot.RemoveSecuredMarker(managedroot.SecuredMarkerPath(rootDir)))

	second, err := NewDoltServer(bin, rootDir, internalConfig(t, freeTestPort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	second.secureOffline = func(context.Context, managedroot.OfflineCommand, string) (bool, error) {
		return false, errors.New("offline step forced to fail")
	}
	t.Cleanup(func() {
		sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = second.Stop(sctx)
	})
	err = second.Start(ctx)
	require.Error(t, err)
	assert.True(t, managedroot.IsApplyError(err), "a failed offline step must be an ApplyError (exit 76), got %v", err)
	assert.False(t, second.Running(ctx), "a fail-closed start must not leave a server running")
	_, serr := os.Stat(filepath.Join(rootDir, PIDFileName))
	assert.True(t, os.IsNotExist(serr), "a fail-closed start must not leave a pid file")
}

// startLikeAnOlderBD starts s the way a bd without the managed root
// password (1.4.0 and earlier) does: no password, Dolt's root left as it
// creates it. securesRoot=false is the shared-root path, which records the
// shared-root decision only for the real shared data, so nothing is left in
// this root.
// optIn gives rootDir the root_password bd keeps, bound to it, without
// touching its privileges file: the state bd dolt secure-root (or a 1.4.1
// release candidate) leaves before the account has the password, in which
// every start secures a passwordless root offline. Without it an existing
// root keeps its passwordless root (ManagesRootPassword).
func optIn(t *testing.T, rootDir string) string {
	t.Helper()
	pw, _, err := managedroot.EnsureBound(rootDir, nil)
	require.NoError(t, err)
	return pw
}

func startLikeAnOlderBD(t *testing.T, s *DoltServer) {
	t.Helper()
	s.securesRoot = false
	s.managesRoot = false
	require.NoError(t, s.Start(context.Background()))
	if !doltserver.IsSharedDoltRoot(s.rootDir) {
		assert.NoFileExists(t, filepath.Join(s.rootDir, sharedRootMarkerFile), "no shared-root record for a root that is not the shared data")
	}
}

// TestStartLeavesNoEmptyLoginWindow pins that an opted-in root (optIn)
// whose privileges file holds a passwordless root (as an older bd's server
// leaves it) is secured offline before the server launches, so a client that dials the
// backend port with an empty root password for the whole start is never let
// in, and the secured-root marker is written.
func TestStartLeavesNoEmptyLoginWindow(t *testing.T) {
	bin := realDoltBin(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	rootDir := t.TempDir()
	ctx := context.Background()

	// A server an older bd started: no managed password, so Dolt creates a
	// passwordless root in privileges.db.
	older, err := NewDoltServer(bin, rootDir, internalConfig(t, freeTestPort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	startLikeAnOlderBD(t, older)
	require.NoError(t, internalPing(ctx, older, ""), "precondition: the older server's root is passwordless")
	require.NoError(t, older.Stop(ctx))
	_ = os.Remove(managedroot.SecuredMarkerPath(rootDir))
	privFile := filepath.Join(rootDir, ".doltcfg", "privileges.db")
	require.FileExists(t, privFile)
	optIn(t, rootDir)

	port := freeTestPort(t)
	s, err := NewDoltServer(bin, rootDir, internalConfig(t, port), filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	t.Cleanup(func() {
		sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = s.Stop(sctx)
	})
	emptyDSN := util.DoltServerDSN{Net: "tcp", Host: "127.0.0.1", Port: port, User: RootUser}.String()
	stop := make(chan struct{})
	admitted := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				close(admitted)
				return
			default:
			}
			db, err := sql.Open("mysql", emptyDSN)
			if err == nil {
				pctx, cancel := context.WithTimeout(ctx, time.Second)
				perr := db.PingContext(pctx)
				cancel()
				_ = db.Close()
				if perr == nil {
					admitted <- errors.New("an empty root login was accepted during start")
					return
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	require.NoError(t, s.Start(ctx))
	// Keep probing a little past ready, then stop the prober.
	time.Sleep(500 * time.Millisecond)
	close(stop)
	for err := range admitted {
		t.Fatal(err)
	}
	requireAccessDeniedInternal(t, internalPing(ctx, s, ""))
	require.NoError(t, internalPing(ctx, s, s.RootPassword()))
	assert.False(t, managedroot.OfflineSecureNeeded(privFile, managedroot.SecuredMarkerPath(rootDir)), "the secured-root marker must match after the start")
}

// TestStandInServerStopsAfterItsRootIsSecuredOnline pins the server half of
// adoption: a server an older bd started (no managed password) whose root a
// newer client then secures online (managedroot.Apply, as an adopting open
// does) still stops: its shutdown GC is refused for root (Error 1045) and
// reported, and the server is gone and its pid file removed all the same.
func TestStandInServerStopsAfterItsRootIsSecuredOnline(t *testing.T) {
	bin := realDoltBin(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	rootDir := t.TempDir()
	ctx := context.Background()

	stand, err := NewDoltServer(bin, rootDir, internalConfig(t, freeTestPort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "beads")
	require.NoError(t, err)
	t.Cleanup(func() {
		sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = stand.Stop(sctx)
	})
	startLikeAnOlderBD(t, stand)
	require.Empty(t, stand.RootPassword())

	pw, err := EnsureRootPassword(rootDir, "")
	require.NoError(t, err)
	dsnFor := func(password string) string { return stand.DSN(ctx, "", RootUser, password) }
	changed, err := managedroot.Apply(ctx, dsnFor, pw)
	require.NoError(t, err)
	require.True(t, changed, "Apply must set the password on the passwordless root")
	requireAccessDeniedInternal(t, internalPing(ctx, stand, ""))

	sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err = stand.Stop(sctx)
	require.Error(t, err, "the stand-in's shutdown GC logs in with no password and must be refused")
	var me *mysql.MySQLError
	require.True(t, errors.As(err, &me), "want the GC's access-denied error, got %v", err)
	assert.Equal(t, uint16(1045), me.Number)
	assert.False(t, stand.Running(ctx), "the stop must complete")
	assert.NoFileExists(t, filepath.Join(rootDir, PIDFileName))
}

// TestManualWayBackRestoresAPasswordlessRoot pins the documented way
// back to a bd without the root password (manual only): with the
// server stopped, move <root>/.doltcfg/privileges.db aside and delete
// <root>/root_password. A server started the way an older bd starts it then
// has a passwordless root again and the data is intact. It also pins
// the caveat the release notes carry: every other SQL account and grant
// lived in the moved file, so they are gone.
func TestManualWayBackRestoresAPasswordlessRoot(t *testing.T) {
	bin := realDoltBin(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	rootDir := t.TempDir()
	ctx := context.Background()

	secured, err := NewDoltServer(bin, rootDir, internalConfig(t, freeTestPort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	require.NoError(t, secured.Start(ctx))
	pw := secured.RootPassword()
	require.NotEmpty(t, pw)
	db, err := sql.Open("mysql", secured.DSN(ctx, "", RootUser, pw))
	require.NoError(t, err)
	for _, stmt := range []string{
		"CREATE DATABASE wayback",
		"CREATE TABLE wayback.t (id INT PRIMARY KEY)",
		"INSERT INTO wayback.t VALUES (7)",
		"CREATE USER 'other'@'%' IDENTIFIED BY 'other-pw'",
		"GRANT SELECT ON wayback.* TO 'other'@'%'",
	} {
		_, err := db.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	require.NoError(t, db.Close())
	require.NoError(t, secured.Stop(ctx))

	// The documented steps.
	privFile := filepath.Join(rootDir, ".doltcfg", "privileges.db")
	require.NoError(t, os.Rename(privFile, privFile+".aside"))
	require.NoError(t, os.Remove(managedroot.Path(rootDir)))

	older, err := NewDoltServer(bin, rootDir, internalConfig(t, freeTestPort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
	require.NoError(t, err)
	t.Cleanup(func() {
		sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = older.Stop(sctx)
	})
	startLikeAnOlderBD(t, older)
	require.NoError(t, internalPing(ctx, older, ""), "root must log in with no password after the way back")
	odb, err := sql.Open("mysql", older.DSN(ctx, "", RootUser, ""))
	require.NoError(t, err)
	defer func() { _ = odb.Close() }()
	var id int
	require.NoError(t, odb.QueryRowContext(ctx, "SELECT id FROM wayback.t").Scan(&id))
	assert.Equal(t, 7, id, "the data survives the way back")
	var n int
	require.NoError(t, odb.QueryRowContext(ctx, "SELECT COUNT(*) FROM mysql.user WHERE User = 'other'").Scan(&n))
	assert.Equal(t, 0, n, "the way back drops every other SQL account (the documented caveat)")
}

// TestStartSecuresStoresWithoutRootAtLocalhost extends the passwordless-store
// matrix, opted in (optIn), to stores whose root account is not root@localhost: created by an
// older bd under DOLT_ROOT_HOST=% or =127.0.0.1 (the server inherits the
// user's environment), or with root@localhost dropped for root@%. Each is
// secured offline and starts, every time; the empty root login is refused
// and the stored password works. A store with no root account at all is
// refused with the way out named (an older bd could not log in to it either).
func TestStartSecuresStoresWithoutRootAtLocalhost(t *testing.T) {
	bin := realDoltBin(t)
	ctx := context.Background()
	exec1 := func(t *testing.T, s *DoltServer, stmts ...string) {
		t.Helper()
		db, err := sql.Open("mysql", s.DSN(ctx, "", RootUser, ""))
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		for _, stmt := range stmts {
			_, err := db.ExecContext(ctx, stmt)
			require.NoError(t, err, stmt)
		}
	}
	older := func(t *testing.T, rootDir, rootHost string, then ...string) {
		t.Helper()
		if rootHost != "" {
			t.Setenv("DOLT_ROOT_HOST", rootHost)
		}
		s, err := NewDoltServer(bin, rootDir, internalConfig(t, freeTestPort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
		require.NoError(t, err)
		startLikeAnOlderBD(t, s)
		require.NoError(t, internalPing(ctx, s, ""), "precondition: the older server's root is passwordless")
		exec1(t, s, then...)
		require.NoError(t, s.Stop(ctx))
		require.NoError(t, os.Unsetenv("DOLT_ROOT_HOST"))
		optIn(t, rootDir)
	}
	cases := map[string]struct {
		host string
		then []string
	}{
		"root at any host (DOLT_ROOT_HOST=pct)": {host: "%"},
		"root at 127.0.0.1":                     {host: "127.0.0.1"},
		"root@localhost dropped": {then: []string{
			"CREATE USER 'root'@'%'",
			"GRANT ALL ON *.* TO 'root'@'%' WITH GRANT OPTION",
			"DROP USER 'root'@'localhost'",
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("USERPROFILE", os.Getenv("HOME"))
			rootDir := t.TempDir()
			older(t, rootDir, tc.host, tc.then...)
			for i := 1; i <= 2; i++ {
				s, err := NewDoltServer(bin, rootDir, internalConfig(t, freeTestPort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
				require.NoError(t, err)
				require.NoError(t, s.Start(ctx), "start %d", i)
				requireAccessDeniedInternal(t, internalPing(ctx, s, ""))
				require.NoError(t, internalPing(ctx, s, s.RootPassword()))
				require.NoError(t, s.Stop(ctx))
			}
		})
	}
	t.Run("no root account", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("USERPROFILE", os.Getenv("HOME"))
		rootDir := t.TempDir()
		older(t, rootDir, "", "CREATE USER 'admin'@'%'", "GRANT ALL ON *.* TO 'admin'@'%' WITH GRANT OPTION", "DROP USER 'root'@'localhost'")
		s, err := NewDoltServer(bin, rootDir, internalConfig(t, freeTestPort(t)), filepath.Join(t.TempDir(), "server.log"), 0, "")
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Stop(context.Background()) })
		err = s.Start(ctx)
		require.Error(t, err)
		assert.True(t, managedroot.IsApplyError(err))
		assert.Contains(t, err.Error(), "privileges.db aside")
		assert.False(t, s.Running(ctx))
	})
}
