//go:build integration && !windows

package doltserver_test

import (
	"database/sql"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/steveyegge/beads/internal/config"

	"github.com/steveyegge/beads/internal/doltsecure"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/storage/doltutil"
	"github.com/steveyegge/beads/internal/testutil/integration"
)

// setupLifecycleTestDir creates a temp .beads directory with an initialized
// dolt database. Returns the beadsDir path.
func setupLifecycleTestDir(t *testing.T) string {
	t.Helper()
	return setupLifecycleTestDirIn(t, "")
}

// setupLifecycleTestDirIn is setupLifecycleTestDir with the workspace in the
// folder named workspace under the temp home, for a test that needs a
// particular name in the workspace's path.
func setupLifecycleTestDirIn(t *testing.T, workspace string) string {
	t.Helper()
	doltBin := integration.RequireDolt(t)

	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	t.Setenv("USERPROFILE", tmpDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmpDir, ".config"))
	config.ResetForTesting()
	t.Cleanup(config.ResetForTesting)

	configureDoltTestIdentity(t, doltBin, tmpDir)

	beadsDir := filepath.Join(tmpDir, workspace, ".beads")
	if err := os.MkdirAll(beadsDir, 0700); err != nil {
		t.Fatalf("failed to create beads dir: %v", err)
	}

	doltDir := filepath.Join(beadsDir, "dolt")
	if err := os.MkdirAll(doltDir, 0700); err != nil {
		t.Fatalf("failed to create dolt dir: %v", err)
	}

	cmd := exec.Command(doltBin, "init")
	cmd.Dir = doltDir
	cmd.Env = doltTestEnv(tmpDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("dolt init failed: %v\n%s", err, out)
	}

	// Ensure no shared server mode interference.
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "0")
	t.Setenv("BEADS_DOLT_AUTO_START", "1")

	return beadsDir
}

func configureDoltTestIdentity(t *testing.T, doltBin, home string) {
	t.Helper()

	for _, args := range [][]string{
		{"config", "--global", "--add", "user.name", "beads-test"},
		{"config", "--global", "--add", "user.email", "beads@test"},
	} {
		cmd := exec.Command(doltBin, args...)
		cmd.Env = doltTestEnv(home)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("dolt %v failed: %v\n%s", args, err, out)
		}
	}
}

func doltTestEnv(home string) []string {
	return append(os.Environ(), "HOME="+home, "DOLT_ROOT_PATH="+home)
}

// connectMySQL opens a MySQL connection to the dolt server.
// Caller is responsible for closing the returned *sql.DB.
func connectMySQL(t *testing.T, port int) *sql.DB {
	t.Helper()
	dsn := doltutil.ServerDSN{Host: "127.0.0.1", Port: port, User: "root", Database: "dolt"}.String()
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	return db
}

func reserveDistinctTCPPorts(t *testing.T, count int) []int {
	t.Helper()
	listeners := make([]net.Listener, 0, count)
	ports := make([]int, 0, count)
	for range count {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners = append(listeners, listener)
		ports = append(ports, listener.Addr().(*net.TCPAddr).Port)
	}
	for _, listener := range listeners {
		_ = listener.Close()
	}
	return ports
}

func waitForPortClosed(t *testing.T, port int, timeout time.Duration) {
	t.Helper()
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err != nil {
			return
		}
		_ = conn.Close()
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("server port %d still accepting connections after %v", port, timeout)
}

// TestLifecycle_StartStopCycle verifies the basic server lifecycle:
// Start → verify state files → connect → execute SQL → Stop → verify cleanup.
// Would have caught: GH#2542 (zombie servers not cleaning up state files).
func TestLifecycle_StartStopCycle(t *testing.T) {
	beadsDir := setupLifecycleTestDir(t)
	reg := integration.NewProcessRegistry(t)
	diag := integration.NewDiagnostics(t, beadsDir)
	diag.CaptureOnFailure()

	// Start server.
	state, err := doltserver.Start(beadsDir)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !state.Running {
		t.Fatal("Start returned state.Running=false")
	}
	if state.PID == 0 {
		t.Fatal("Start returned PID=0")
	}
	if state.Port == 0 {
		t.Fatal("Start returned Port=0")
	}
	// Track for cleanup.
	if p, err := os.FindProcess(state.PID); err == nil {
		reg.Register(p)
	}

	t.Logf("Server started: PID=%d Port=%d", state.PID, state.Port)

	// Verify state files exist.
	pidFile := filepath.Join(beadsDir, doltserver.PIDFileName)
	portFile := filepath.Join(beadsDir, doltserver.PortFileName)
	if !integration.FileExists(pidFile) {
		t.Error("PID file does not exist after Start")
	}
	if !integration.FileExists(portFile) {
		t.Error("port file does not exist after Start")
	}

	// Connect and execute SQL.
	db := connectMySQL(t, state.Port)
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS lifecycle_test (id INT PRIMARY KEY, val VARCHAR(100))"); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	if _, err := db.Exec("INSERT INTO lifecycle_test VALUES (1, 'hello')"); err != nil {
		t.Fatalf("INSERT: %v", err)
	}
	var val string
	if err := db.QueryRow("SELECT val FROM lifecycle_test WHERE id = 1").Scan(&val); err != nil {
		t.Fatalf("SELECT: %v", err)
	}
	if val != "hello" {
		t.Fatalf("expected 'hello', got %q", val)
	}
	_ = db.Close()

	// Stop server.
	if err := doltserver.Stop(beadsDir); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	reg.Deregister(state.PID)

	// Verify the server is no longer accepting connections. Detached child
	// PIDs can remain briefly observable as zombies after the listener exits.
	waitForPortClosed(t, state.Port, 5*time.Second)

	// Verify state files removed.
	if integration.FileExists(pidFile) {
		t.Error("PID file still exists after Stop")
	}
	if integration.FileExists(portFile) {
		t.Error("port file still exists after Stop")
	}
}

// TestLifecycle_CrashRecovery verifies that after a forced kill (SIGKILL),
// a new Start() cleans up stale state and the data survives.
// Would have caught: GH#2636 (infinite restart loop with zombie processes).
func TestLifecycle_CrashRecovery(t *testing.T) {
	beadsDir := setupLifecycleTestDir(t)
	reg := integration.NewProcessRegistry(t)
	diag := integration.NewDiagnostics(t, beadsDir)
	diag.CaptureOnFailure()

	// Start server and insert data.
	state1, err := doltserver.Start(beadsDir)
	if err != nil {
		t.Fatalf("Start (first): %v", err)
	}
	if p, err := os.FindProcess(state1.PID); err == nil {
		reg.Register(p)
	}

	db := connectMySQL(t, state1.Port)
	if _, err := db.Exec("CREATE TABLE crash_test (id INT PRIMARY KEY, val VARCHAR(100))"); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	if _, err := db.Exec("INSERT INTO crash_test VALUES (1, 'survive')"); err != nil {
		t.Fatalf("INSERT: %v", err)
	}
	// Record the data in history so this test exercises recovery of the
	// committed-history state; SQL-committed working-set persistence across
	// a kill is covered by TestLifecycle_SharedServerSQLCommitSurvivesKill.
	if _, err := db.Exec("CALL DOLT_COMMIT('-Am', 'crash test data')"); err != nil {
		t.Logf("DOLT_COMMIT: %v (may be expected if auto-commit is on)", err)
	}
	_ = db.Close()

	// Force-kill the server (simulate crash).
	proc, err := os.FindProcess(state1.PID)
	if err != nil {
		t.Fatalf("FindProcess: %v", err)
	}
	if err := proc.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL: %v", err)
	}
	_, _ = proc.Wait()
	reg.Deregister(state1.PID)

	t.Logf("Server PID %d killed, stale state files left behind", state1.PID)

	// Verify stale PID file still exists (crash didn't clean up).
	pidFile := filepath.Join(beadsDir, doltserver.PIDFileName)
	if !integration.FileExists(pidFile) {
		t.Log("PID file was already cleaned up (unexpected but not fatal)")
	}

	// Start server again — should clean up stale state and work.
	state2, err := doltserver.Start(beadsDir)
	if err != nil {
		t.Fatalf("Start (second): %v", err)
	}
	if !state2.Running {
		t.Fatal("second Start returned Running=false")
	}
	if state2.PID == state1.PID {
		t.Error("second Start reused the same PID (unexpected)")
	}
	if p, err := os.FindProcess(state2.PID); err == nil {
		reg.Register(p)
	}

	t.Logf("Server restarted: PID=%d Port=%d", state2.PID, state2.Port)

	// Verify data survived the crash.
	db2 := connectMySQL(t, state2.Port)
	var val string
	err = db2.QueryRow("SELECT val FROM crash_test WHERE id = 1").Scan(&val)
	if err != nil {
		t.Fatalf("SELECT after crash recovery: %v", err)
	}
	if val != "survive" {
		t.Fatalf("expected 'survive', got %q", val)
	}
	_ = db2.Close()

	// Clean stop.
	if err := doltserver.Stop(beadsDir); err != nil {
		t.Fatalf("Stop (cleanup): %v", err)
	}
	reg.Deregister(state2.PID)
}

// TestLifecycle_SharedServerSQLCommitSurvivesKill verifies that, on the
// default managed shared-server configuration, a successful SQL COMMIT
// persists across a SIGKILL without any Dolt history commit: the committed
// rows (tracked and dolt_ignore'd) survive, an open transaction's row does
// not, and HEAD, the log and @@dolt_transaction_commit are untouched, so the
// tracked writes are still pending in dolt_status (GH#4443).
func TestLifecycle_SharedServerSQLCommitSurvivesKill(t *testing.T) {
	beadsDir := setupLifecycleTestDir(t)
	sharedDir := filepath.Join(t.TempDir(), "shared-server")
	reg := integration.NewProcessRegistry(t)

	sqlPort := reserveDistinctTCPPorts(t, 1)[0]
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
	t.Setenv("BEADS_SHARED_SERVER_DIR", sharedDir)
	t.Setenv("BEADS_DOLT_SERVER_PORT", fmt.Sprintf("%d", sqlPort))
	t.Setenv("BEADS_DOLT_REMOTESAPI_PORT", "0")
	// Dolt disables its chunk journal for any non-empty value; keep the
	// default journal-backed store whatever the operator's environment says.
	t.Setenv("DOLT_DISABLE_CHUNK_JOURNAL", "")

	serverDir := doltserver.ResolveServerDir(beadsDir)
	if serverDir != sharedDir {
		t.Fatalf("ResolveServerDir = %q, want shared dir %q", serverDir, sharedDir)
	}
	diag := integration.NewDiagnostics(t, serverDir)
	diag.CaptureOnFailure()

	const dbName = "crash_probe"
	open := func(port int) *sql.DB {
		t.Helper()
		dsn := doltutil.ServerDSN{Host: "127.0.0.1", Port: port, User: "root", Database: dbName}.String()
		db, err := sql.Open("mysql", dsn)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		return db
	}
	queryInt := func(db *sql.DB, query string) int {
		t.Helper()
		var n int
		if err := db.QueryRow(query).Scan(&n); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return n
	}
	queryString := func(db *sql.DB, query string) string {
		t.Helper()
		var s string
		if err := db.QueryRow(query).Scan(&s); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return s
	}
	mustExec := func(db *sql.DB, stmt string) {
		t.Helper()
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	// assertCommittedRows checks the committed writes are readable and the
	// open transaction's row is not.
	assertCommittedRows := func(db *sql.DB, when string) {
		t.Helper()
		rows, err := db.Query("SELECT id, val FROM tracked_rows ORDER BY id")
		if err != nil {
			t.Fatalf("%s: SELECT tracked_rows: %v", when, err)
		}
		var got []string
		for rows.Next() {
			var id int
			var val string
			if err := rows.Scan(&id, &val); err != nil {
				t.Fatalf("%s: scan tracked_rows: %v", when, err)
			}
			got = append(got, fmt.Sprintf("%d=%s", id, val))
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: tracked_rows: %v", when, err)
		}
		_ = rows.Close()
		want := "1=autocommitted,2=txn-a,3=txn-b"
		if strings.Join(got, ",") != want {
			t.Fatalf("%s: tracked_rows = %v, want %s (no row 99 from the open transaction)", when, got, want)
		}
		if v := queryString(db, "SELECT val FROM wisp_probe WHERE id = 1"); v != "ignored-table" {
			t.Fatalf("%s: wisp_probe row = %q, want ignored-table", when, v)
		}
	}

	first, err := doltserver.Start(serverDir)
	if err != nil {
		t.Fatalf("Start (first): %v", err)
	}
	if p, err := os.FindProcess(first.PID); err == nil {
		reg.Register(p)
	}
	if first.Port != sqlPort {
		t.Fatalf("first Start port = %d, want %d", first.Port, sqlPort)
	}

	admin := connectMySQL(t, sqlPort)
	mustExec(admin, "CREATE DATABASE "+dbName)
	_ = admin.Close()

	db := open(sqlPort)
	t.Logf("dolt version: %s", queryString(db, "SELECT dolt_version()"))
	if v := queryInt(db, "SELECT @@dolt_transaction_commit"); v != 0 {
		t.Fatalf("@@dolt_transaction_commit = %d, want 0 on the default managed config", v)
	}
	initialHead := queryString(db, "SELECT DOLT_HASHOF('HEAD')")
	initialLog := queryInt(db, "SELECT COUNT(*) FROM dolt_log")

	// Autocommitted DDL and DML on a tracked table; no DOLT_COMMIT anywhere.
	mustExec(db, "INSERT INTO dolt_ignore VALUES ('wisp_%', true)")
	mustExec(db, "CREATE TABLE tracked_rows (id INT PRIMARY KEY, val VARCHAR(100))")
	mustExec(db, "INSERT INTO tracked_rows VALUES (1, 'autocommitted')")
	// An explicit two-row transaction.
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := tx.Exec("INSERT INTO tracked_rows VALUES (2, 'txn-a'), (3, 'txn-b')"); err != nil {
		t.Fatalf("INSERT in transaction: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("COMMIT: %v", err)
	}
	// A dolt_ignore'd table, as bd's wisp tables are.
	mustExec(db, "CREATE TABLE wisp_probe (id INT PRIMARY KEY, val VARCHAR(100))")
	mustExec(db, "INSERT INTO wisp_probe VALUES (1, 'ignored-table')")

	// A transaction left open at the kill.
	openTx, err := db.Begin()
	if err != nil {
		t.Fatalf("Begin (open): %v", err)
	}
	if _, err := openTx.Exec("INSERT INTO tracked_rows VALUES (99, 'uncommitted')"); err != nil {
		t.Fatalf("INSERT in open transaction: %v", err)
	}

	observer := open(sqlPort)
	assertCommittedRows(observer, "before kill")
	if head := queryString(observer, "SELECT DOLT_HASHOF('HEAD')"); head != initialHead {
		t.Fatalf("before kill: HEAD = %s, want unchanged %s", head, initialHead)
	}
	if n := queryInt(observer, "SELECT COUNT(*) FROM dolt_log"); n != initialLog {
		t.Fatalf("before kill: dolt_log count = %d, want unchanged %d", n, initialLog)
	}
	_ = observer.Close()

	// SIGKILL only the registered server: no Stop, Restart or FlushWorkingSet.
	proc, err := os.FindProcess(first.PID)
	if err != nil {
		t.Fatalf("FindProcess: %v", err)
	}
	if err := proc.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL: %v", err)
	}
	// Start's owner goroutine reaps the child; wait for it to be gone.
	deadline := time.Now().Add(10 * time.Second)
	for integration.IsProcessAlive(first.PID) {
		if time.Now().After(deadline) {
			t.Fatalf("server PID %d still alive 10s after SIGKILL", first.PID)
		}
		time.Sleep(50 * time.Millisecond)
	}
	reg.Deregister(first.PID)
	waitForPortClosed(t, sqlPort, 5*time.Second)
	_ = openTx.Rollback()
	_ = db.Close()

	second, err := doltserver.Start(serverDir)
	if err != nil {
		t.Fatalf("Start (after kill): %v", err)
	}
	if p, err := os.FindProcess(second.PID); err == nil {
		reg.Register(p)
	}
	if second.PID == first.PID {
		t.Fatalf("Start after kill reused PID %d; want a new server", first.PID)
	}

	db = open(second.Port)
	assertCommittedRows(db, "after kill")
	if v := queryInt(db, "SELECT @@dolt_transaction_commit"); v != 0 {
		t.Fatalf("after kill: @@dolt_transaction_commit = %d, want 0", v)
	}
	if head := queryString(db, "SELECT DOLT_HASHOF('HEAD')"); head != initialHead {
		t.Fatalf("after kill: HEAD = %s, want unchanged %s", head, initialHead)
	}
	if n := queryInt(db, "SELECT COUNT(*) FROM dolt_log"); n != initialLog {
		t.Fatalf("after kill: dolt_log count = %d, want unchanged %d", n, initialLog)
	}
	if n := queryInt(db, "SELECT COUNT(*) FROM dolt_status WHERE table_name = 'tracked_rows'"); n == 0 {
		t.Fatal("after kill: tracked_rows not pending in dolt_status; want it uncommitted to history")
	}
	_ = db.Close()

	if err := doltserver.Stop(serverDir); err != nil {
		t.Fatalf("Stop (cleanup): %v", err)
	}
	reg.Deregister(second.PID)
}

// TestLifecycle_RestartDataPersistence verifies data persists across clean
// Stop → Start cycles.
// Would have caught: GH#2756 (cold-start regression losing working set).
func TestLifecycle_RestartDataPersistence(t *testing.T) {
	beadsDir := setupLifecycleTestDir(t)
	reg := integration.NewProcessRegistry(t)
	diag := integration.NewDiagnostics(t, beadsDir)
	diag.CaptureOnFailure()

	// Start, write data, stop.
	state1, err := doltserver.Start(beadsDir)
	if err != nil {
		t.Fatalf("Start (first): %v", err)
	}
	if p, err := os.FindProcess(state1.PID); err == nil {
		reg.Register(p)
	}

	db := connectMySQL(t, state1.Port)
	if _, err := db.Exec("CREATE TABLE persist_test (id INT PRIMARY KEY, val VARCHAR(100))"); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	if _, err := db.Exec("INSERT INTO persist_test VALUES (42, 'persistent')"); err != nil {
		t.Fatalf("INSERT: %v", err)
	}
	if _, err := db.Exec("CALL DOLT_COMMIT('-Am', 'persistence test')"); err != nil {
		t.Logf("DOLT_COMMIT: %v (may be expected)", err)
	}
	_ = db.Close()

	if err := doltserver.Stop(beadsDir); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	reg.Deregister(state1.PID)

	// Restart and verify data.
	state2, err := doltserver.Start(beadsDir)
	if err != nil {
		t.Fatalf("Start (second): %v", err)
	}
	if p, err := os.FindProcess(state2.PID); err == nil {
		reg.Register(p)
	}

	db2 := connectMySQL(t, state2.Port)
	var val string
	if err := db2.QueryRow("SELECT val FROM persist_test WHERE id = 42").Scan(&val); err != nil {
		t.Fatalf("SELECT after restart: %v", err)
	}
	if val != "persistent" {
		t.Fatalf("expected 'persistent', got %q", val)
	}
	_ = db2.Close()

	if err := doltserver.Stop(beadsDir); err != nil {
		t.Fatalf("Stop (cleanup): %v", err)
	}
	reg.Deregister(state2.PID)
}

// TestLifecycle_MultiRepoIsolation verifies that KillStaleServers for repo A
// does not affect repo B's server.
// Would have caught: GH#2595 (stale cleanup kills healthy servers from other repos).
func TestLifecycle_MultiRepoIsolation(t *testing.T) {
	beadsDirA := setupLifecycleTestDir(t)
	beadsDirB := setupLifecycleTestDir(t)
	reg := integration.NewProcessRegistry(t)
	diagA := integration.NewDiagnostics(t, beadsDirA)
	diagA.CaptureOnFailure()
	diagB := integration.NewDiagnostics(t, beadsDirB)
	diagB.CaptureOnFailure()

	// Start both servers.
	stateA, err := doltserver.Start(beadsDirA)
	if err != nil {
		t.Fatalf("Start(A): %v", err)
	}
	if p, err := os.FindProcess(stateA.PID); err == nil {
		reg.Register(p)
	}
	t.Logf("Repo A: PID=%d Port=%d", stateA.PID, stateA.Port)

	stateB, err := doltserver.Start(beadsDirB)
	if err != nil {
		t.Fatalf("Start(B): %v", err)
	}
	if p, err := os.FindProcess(stateB.PID); err == nil {
		reg.Register(p)
	}
	t.Logf("Repo B: PID=%d Port=%d", stateB.PID, stateB.Port)

	// KillStaleServers on repo A.
	killed, err := doltserver.KillStaleServers(beadsDirA)
	if err != nil {
		t.Fatalf("KillStaleServers(A): %v", err)
	}
	t.Logf("KillStaleServers(A) killed %d processes: %v", len(killed), killed)

	// Verify B's server is still alive.
	time.Sleep(500 * time.Millisecond)
	if !integration.IsProcessAlive(stateB.PID) {
		t.Errorf("repo B's server (PID %d) was killed by KillStaleServers(A)", stateB.PID)
	}

	// Verify B is still connectable.
	dbB := connectMySQL(t, stateB.Port)
	if _, err := dbB.Exec("SELECT 1"); err != nil {
		t.Errorf("repo B's server not connectable after KillStaleServers(A): %v", err)
	}
	_ = dbB.Close()

	// Cleanup both.
	_ = doltserver.Stop(beadsDirA)
	reg.Deregister(stateA.PID)
	_ = doltserver.Stop(beadsDirB)
	reg.Deregister(stateB.PID)
}

// TestLifecycle_ConcurrentIsRunningStart verifies that concurrent IsRunning()
// calls during a Start() don't cause data races or incorrect state.
// Would have caught: TOCTOU bugs in PID file reads during server startup.
func TestLifecycle_ConcurrentIsRunningStart(t *testing.T) {
	beadsDir := setupLifecycleTestDir(t)
	reg := integration.NewProcessRegistry(t)
	diag := integration.NewDiagnostics(t, beadsDir)
	diag.CaptureOnFailure()

	var wg sync.WaitGroup
	var startState atomic.Pointer[doltserver.State]
	var startErr atomic.Pointer[error]
	ready := make(chan struct{})

	// Goroutine 1: Start the server.
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-ready
		state, err := doltserver.Start(beadsDir)
		if err != nil {
			startErr.Store(&err)
			return
		}
		startState.Store(state)
	}()

	// Goroutines 2-6: Concurrent IsRunning checks.
	const readers = 5
	isRunningErrors := make(chan error, readers)
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-ready
			for j := 0; j < 20; j++ {
				state, err := doltserver.IsRunning(beadsDir)
				if err != nil {
					isRunningErrors <- err
					return
				}
				// state.Running can be true or false — either is valid during startup.
				_ = state
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}

	// Release all goroutines.
	close(ready)
	wg.Wait()
	close(isRunningErrors)

	// Check for Start errors.
	if ep := startErr.Load(); ep != nil {
		t.Fatalf("Start failed: %v", *ep)
	}

	state := startState.Load()
	if state == nil {
		t.Fatal("Start returned nil state")
	}
	if p, err := os.FindProcess(state.PID); err == nil {
		reg.Register(p)
	}

	// Check for IsRunning errors (panics, data races).
	for err := range isRunningErrors {
		t.Errorf("IsRunning error during concurrent access: %v", err)
	}

	// Cleanup.
	if err := doltserver.Stop(beadsDir); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	reg.Deregister(state.PID)
}

// TestLifecycle_PIDReuseDetection verifies that IsRunning returns false when
// the PID file points to a non-dolt process (PID was reused by the OS).
// Would have caught: False-positive IsRunning when PID recycled.
func TestLifecycle_PIDReuseDetection(t *testing.T) {
	beadsDir := setupLifecycleTestDir(t)
	diag := integration.NewDiagnostics(t, beadsDir)
	diag.CaptureOnFailure()

	// Start a non-dolt process (sleep) and write its PID to the PID file.
	sleepCmd := exec.Command("sleep", "60")
	if err := sleepCmd.Start(); err != nil {
		t.Fatalf("failed to start sleep: %v", err)
	}
	t.Cleanup(func() {
		_ = sleepCmd.Process.Signal(syscall.SIGTERM)
		_ = sleepCmd.Wait()
	})

	sleepPID := sleepCmd.Process.Pid
	t.Logf("sleep process PID: %d", sleepPID)

	// Write the sleep PID as if it were the dolt server.
	corruptor := integration.NewStateCorruptor(t, beadsDir)
	corruptor.WriteStalePID(sleepPID)
	corruptor.WriteStalePort(3306) // Arbitrary port.

	// IsRunning should detect this is NOT a dolt process and return false.
	state, err := doltserver.IsRunning(beadsDir)
	if err != nil {
		t.Fatalf("IsRunning: %v", err)
	}
	if state.Running {
		t.Error("IsRunning returned true for a non-dolt PID — isDoltProcess check failed")
	}

	// Verify stale state files were cleaned up.
	if integration.FileExists(corruptor.PIDFilePath()) {
		t.Error("PID file not cleaned up after detecting non-dolt PID")
	}
}

func TestLifecycle_RestartWithRemotesAPI(t *testing.T) {
	beadsDir := setupLifecycleTestDir(t)
	reg := integration.NewProcessRegistry(t)
	diag := integration.NewDiagnostics(t, beadsDir)
	diag.CaptureOnFailure()

	ports := reserveDistinctTCPPorts(t, 2)
	sqlPort, rapiPort := ports[0], ports[1]
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
	t.Setenv("BEADS_SHARED_SERVER_DIR", beadsDir)
	t.Setenv("BEADS_DOLT_SERVER_PORT", fmt.Sprintf("%d", sqlPort))
	t.Setenv("BEADS_DOLT_REMOTESAPI_PORT", fmt.Sprintf("%d", rapiPort))

	first, err := doltserver.Start(beadsDir)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if proc, findErr := os.FindProcess(first.PID); findErr == nil {
		reg.Register(proc)
	}
	if first.Port != sqlPort || first.RemotesAPIPort != rapiPort || !doltserver.ProbeRemotesAPI(rapiPort) {
		t.Fatalf("first state = %+v, want SQL %d and live remotesapi %d", first, sqlPort, rapiPort)
	}

	db := connectMySQL(t, sqlPort)
	if _, err := db.Exec("CREATE TABLE restart_probe (id INT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO restart_probe VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	second, err := doltserver.Restart(beadsDir)
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	reg.Deregister(first.PID)
	if proc, findErr := os.FindProcess(second.PID); findErr == nil {
		reg.Register(proc)
	}
	if second.PID == first.PID {
		t.Fatalf("restart retained PID %d; want a replacement process", first.PID)
	}
	if second.Port != sqlPort || second.RemotesAPIPort != rapiPort || !doltserver.ProbeRemotesAPI(rapiPort) {
		t.Fatalf("second state = %+v, want preserved SQL %d and live remotesapi %d", second, sqlPort, rapiPort)
	}

	db = connectMySQL(t, sqlPort)
	var count, dirty int
	if err := db.QueryRow("SELECT COUNT(*) FROM restart_probe").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM dolt_status").Scan(&dirty); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if count != 1 || dirty != 0 {
		t.Fatalf("post-restart state: restart_probe count=%d dolt_status rows=%d, want 1/0 (flush committed before stop)", count, dirty)
	}

	const starters = 4
	states := make(chan *doltserver.State, starters)
	errs := make(chan error, starters)
	var wg sync.WaitGroup
	for range starters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			state, err := doltserver.Start(beadsDir)
			states <- state
			errs <- err
		}()
	}
	wg.Wait()
	close(states)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Start: %v", err)
		}
	}
	for state := range states {
		if state == nil || state.PID != second.PID {
			t.Fatalf("concurrent Start state = %+v, want PID %d", state, second.PID)
		}
	}

	if err := doltserver.Stop(beadsDir); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	reg.Deregister(second.PID)
}

func TestLifecycle_StartRequiresRestartForNewRemotesAPIConfig(t *testing.T) {
	beadsDir := setupLifecycleTestDir(t)
	reg := integration.NewProcessRegistry(t)
	ports := reserveDistinctTCPPorts(t, 2)
	sqlPort, rapiPort := ports[0], ports[1]
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
	t.Setenv("BEADS_SHARED_SERVER_DIR", beadsDir)
	t.Setenv("BEADS_DOLT_SERVER_PORT", fmt.Sprintf("%d", sqlPort))
	t.Setenv("BEADS_DOLT_REMOTESAPI_PORT", "0")

	state, err := doltserver.Start(beadsDir)
	if err != nil {
		t.Fatal(err)
	}
	if proc, findErr := os.FindProcess(state.PID); findErr == nil {
		reg.Register(proc)
	}

	t.Setenv("BEADS_DOLT_REMOTESAPI_PORT", fmt.Sprintf("%d", rapiPort))
	if _, err := doltserver.Start(beadsDir); err == nil || !strings.Contains(err.Error(), "bd dolt stop && bd dolt start") {
		t.Fatalf("Start after remotesapi config = %v, want actionable stop/start-required error", err)
	}
	// The auto-start fast path must NOT fail hard on the same gap:
	// BEADS_DOLT_REMOTESAPI_PORT predates the listener wiring, so a server
	// started before the setting appeared keeps serving SQL (with a warning)
	// until an explicit stop/start applies it.
	if port, startedByUs, err := doltserver.EnsureRunningDetailed(beadsDir); err != nil {
		t.Fatalf("EnsureRunningDetailed with unapplied remotesapi config = %v, want warn-and-serve", err)
	} else if startedByUs || port != sqlPort {
		t.Fatalf("EnsureRunningDetailed = (port %d, startedByUs %v), want adopted server on %d", port, startedByUs, sqlPort)
	}
	if err := doltserver.Stop(beadsDir); err != nil {
		t.Fatal(err)
	}
	reg.Deregister(state.PID)
}

func TestLifecycle_AdoptedServerRequiresConfiguredRemotesAPI(t *testing.T) {
	beadsDir := setupLifecycleTestDir(t)
	physicalBeadsDir, err := filepath.EvalSymlinks(beadsDir)
	if err != nil {
		t.Fatal(err)
	}
	beadsDir = physicalBeadsDir
	reg := integration.NewProcessRegistry(t)
	ports := reserveDistinctTCPPorts(t, 2)
	sqlPort, rapiPort := ports[0], ports[1]
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
	t.Setenv("BEADS_SHARED_SERVER_DIR", beadsDir)
	t.Setenv("BEADS_DOLT_SERVER_PORT", fmt.Sprintf("%d", sqlPort))
	t.Setenv("BEADS_DOLT_REMOTESAPI_PORT", "0")

	first, err := doltserver.Start(beadsDir)
	if err != nil {
		t.Fatal(err)
	}
	if proc, findErr := os.FindProcess(first.PID); findErr == nil {
		reg.Register(proc)
	}
	if err := os.Remove(filepath.Join(beadsDir, doltserver.PIDFileName)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(beadsDir, doltserver.PortFileName)); err != nil {
		t.Fatal(err)
	}

	t.Setenv("BEADS_DOLT_REMOTESAPI_PORT", fmt.Sprintf("%d", rapiPort))
	if _, err := doltserver.Start(beadsDir); err == nil || !strings.Contains(err.Error(), "bd dolt stop && bd dolt start") {
		t.Fatalf("adopted Start = %v, want actionable stop/start-required error", err)
	}
	state, err := doltserver.IsRunning(beadsDir)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Running || state.PID != first.PID || state.RemotesAPIPort != rapiPort {
		t.Fatalf("adopted state = %+v, want PID %d and configured remotesapi %d", state, first.PID, rapiPort)
	}
	if err := doltserver.Stop(beadsDir); err != nil {
		t.Fatal(err)
	}
	reg.Deregister(first.PID)
}

func TestLifecycle_RestartRemotesAPIFailureLeavesCleanStoppedState(t *testing.T) {
	beadsDir := setupLifecycleTestDir(t)
	reg := integration.NewProcessRegistry(t)
	diag := integration.NewDiagnostics(t, beadsDir)
	diag.CaptureOnFailure()

	sqlListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sqlPort := sqlListener.Addr().(*net.TCPAddr).Port
	var blocker net.Listener
	for {
		blocker, err = net.Listen("tcp6", "[::]:0")
		if err != nil {
			t.Fatal(err)
		}
		if blocker.Addr().(*net.TCPAddr).Port != sqlPort {
			break
		}
		_ = blocker.Close()
	}
	defer blocker.Close()
	blockedRAPIPort := blocker.Addr().(*net.TCPAddr).Port
	_ = sqlListener.Close()
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "1")
	t.Setenv("BEADS_SHARED_SERVER_DIR", beadsDir)
	t.Setenv("BEADS_DOLT_SERVER_PORT", fmt.Sprintf("%d", sqlPort))
	t.Setenv("BEADS_DOLT_REMOTESAPI_PORT", "0")

	first, err := doltserver.Start(beadsDir)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if proc, findErr := os.FindProcess(first.PID); findErr == nil {
		reg.Register(proc)
	}

	t.Setenv("BEADS_DOLT_REMOTESAPI_PORT", fmt.Sprintf("%d", blockedRAPIPort))

	_, restartErr := doltserver.Restart(beadsDir)
	if restartErr == nil {
		t.Fatal("Restart succeeded with occupied remotesapi port")
	}
	reg.Deregister(first.PID)
	for _, want := range []string{"server remains stopped", "remotesapi", doltserver.LogPath(beadsDir)} {
		if !strings.Contains(restartErr.Error(), want) {
			t.Fatalf("Restart error %q missing %q", restartErr, want)
		}
	}
	state, err := doltserver.IsRunning(beadsDir)
	if err != nil {
		t.Fatal(err)
	}
	if state.Running {
		t.Fatalf("server still running after failed restart: %+v", state)
	}
	if got := doltserver.ReadPortFile(beadsDir); got != sqlPort {
		t.Fatalf("SQL port after failed restart = %d, want preserved %d for retry", got, sqlPort)
	}
}

// TestLifecycle_ServesDatabaseDirOnPort runs the served-directory proof the
// CLI routes take against a dolt sql-server bd started. A database the
// server created holds the server's lock beside the server's info file, so
// it counts as served on the server's port and on no other. A copy of the
// data directory taken while the server runs carries the info file but no
// held lock, so it does not count, and neither does the database once the
// server has stopped.
func TestLifecycle_ServesDatabaseDirOnPort(t *testing.T) {
	beadsDir := setupLifecycleTestDir(t)
	reg := integration.NewProcessRegistry(t)
	diag := integration.NewDiagnostics(t, beadsDir)
	diag.CaptureOnFailure()

	state, err := doltserver.Start(beadsDir)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if p, err := os.FindProcess(state.PID); err == nil {
		reg.Register(p)
	}
	db := connectMySQL(t, state.Port)
	if _, err := db.Exec("CREATE DATABASE served"); err != nil {
		t.Fatalf("CREATE DATABASE: %v", err)
	}
	_ = db.Close()

	dataDir := doltserver.ResolveDoltDir(beadsDir)
	served := filepath.Join(dataDir, "served")
	if !doltserver.ServesDatabaseDirOnPort(served, state.Port) {
		t.Errorf("ServesDatabaseDirOnPort(%s, %d) = false for the database the running server created", served, state.Port)
	}
	if doltserver.ServesDatabaseDirOnPort(served, state.Port+1) {
		t.Errorf("ServesDatabaseDirOnPort(%s, %d) = true for a port the server does not listen on", served, state.Port+1)
	}

	copied := filepath.Join(t.TempDir(), "dolt")
	if err := os.CopyFS(copied, os.DirFS(dataDir)); err != nil {
		t.Fatalf("copy %s: %v", dataDir, err)
	}
	if _, err := os.Stat(filepath.Join(copied, ".dolt", doltserver.ServerInfoFileName)); err != nil {
		t.Fatalf("the copy lacks the server's info file, so it tests nothing: %v", err)
	}
	if doltserver.ServesDatabaseDirOnPort(filepath.Join(copied, "served"), state.Port) {
		t.Error("a copy of the served data directory counts as served: its info file names the running server, but nothing holds its lock")
	}

	if err := doltserver.Stop(beadsDir); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	reg.Deregister(state.PID)
	waitForPortClosed(t, state.Port, 5*time.Second)
	if doltserver.ServesDatabaseDirOnPort(served, state.Port) {
		t.Errorf("ServesDatabaseDirOnPort(%s, %d) = true after the server stopped", served, state.Port)
	}
}

// TestLifecycle_ManagedServerConfinesSQLFileAccess starts a managed server
// and reads what its SQL can do with files. The server runs as the user, with
// a passwordless root that holds the FILE privilege, and Dolt's default
// secure_file_priv ("") lets LOAD_FILE, LOAD DATA INFILE and SELECT ... INTO
// OUTFILE reach any path the server process can. The generated config names
// one directory under .beads instead, which bd does not create, so every one
// of those statements is refused until an operator creates it.
func TestLifecycle_ManagedServerConfinesSQLFileAccess(t *testing.T) {
	beadsDir := setupLifecycleTestDir(t)
	reg := integration.NewProcessRegistry(t)
	diag := integration.NewDiagnostics(t, beadsDir)
	diag.CaptureOnFailure()

	state, err := doltserver.Start(beadsDir)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if p, err := os.FindProcess(state.PID); err == nil {
		reg.Register(p)
	}
	t.Cleanup(func() { _ = doltserver.Stop(beadsDir) })
	db := connectMySQL(t, state.Port)
	defer db.Close()

	filesDir, err := doltsecure.Dir(beadsDir)
	if err != nil {
		t.Fatal(err)
	}
	var priv string
	if err := db.QueryRow("SELECT @@global.secure_file_priv").Scan(&priv); err != nil {
		t.Fatalf("SELECT @@global.secure_file_priv: %v", err)
	}
	if priv != filesDir {
		t.Fatalf("@@global.secure_file_priv = %q, want %q", priv, filesDir)
	}
	if _, err := os.Stat(filesDir); !os.IsNotExist(err) {
		t.Fatalf("Start created %s (stat error %v); bd leaves it to the operator", filesDir, err)
	}

	outsideDir := t.TempDir()
	secret := filepath.Join(outsideDir, "secret")
	if err := os.WriteFile(secret, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var got sql.NullString
	if err := db.QueryRow("SELECT LOAD_FILE(?)", secret).Scan(&got); err != nil {
		t.Fatalf("LOAD_FILE(%s): %v", secret, err)
	}
	if got.Valid {
		t.Errorf("LOAD_FILE(%s) = %q, want NULL: the file is outside secure_file_priv", secret, got.String)
	}
	written := filepath.Join(outsideDir, "written")
	if _, err := db.Exec("SELECT 1 INTO OUTFILE '" + written + "'"); err == nil {
		t.Errorf("SELECT ... INTO OUTFILE %s succeeded outside secure_file_priv", written)
	}
	if _, err := os.Stat(written); !os.IsNotExist(err) {
		t.Errorf("INTO OUTFILE created %s (stat error %v)", written, err)
	}
	if _, err := db.Exec("CREATE TABLE loaded (line VARCHAR(100))"); err != nil {
		t.Fatalf("CREATE TABLE: %v", err)
	}
	if _, err := db.Exec("LOAD DATA INFILE '" + secret + "' INTO TABLE loaded"); err == nil {
		t.Errorf("LOAD DATA INFILE %s succeeded outside secure_file_priv", secret)
	}
	var rows int
	if err := db.QueryRow("SELECT COUNT(*) FROM loaded").Scan(&rows); err != nil {
		t.Fatalf("count loaded rows: %v", err)
	}
	if rows != 0 {
		t.Errorf("LOAD DATA INFILE read %d row(s) from %s", rows, secret)
	}

	// The directory is the operator's way in: once it exists, the server
	// reads a file inside it, and still nothing outside it.
	if err := os.Mkdir(filesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(filesDir, "ok")
	if err := os.WriteFile(inside, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT LOAD_FILE(?)", inside).Scan(&got); err != nil || got.String != "ok" {
		t.Errorf("LOAD_FILE(%s) inside secure_file_priv = %q, %v; want \"ok\"", inside, got.String, err)
	}
	if err := db.QueryRow("SELECT LOAD_FILE(?)", secret).Scan(&got); err != nil {
		t.Fatalf("LOAD_FILE(%s): %v", secret, err)
	}
	if got.Valid {
		t.Errorf("LOAD_FILE(%s) = %q once %s exists, want NULL", secret, got.String, filesDir)
	}
}

// TestLifecycle_ManagedServerConfigSurvivesADollarInThePath starts a managed
// server from a workspace whose path holds a "$" and reads where the server
// ended up. Dolt expands ${NAME} and turns "$$" into "$" over the text of a
// config file, and the generated config names two directories under the
// workspace: secure_file_priv, the one directory SQL may use for files, and
// cfg_dir, where the server keeps its users and grants (privileges.db).
// Written as it is, a path with "$$" or ${NAME} sends a directory to the
// one Dolt reads the text as, and a ${NAME} whose variable is unset or empty
// stops the server from starting. Each case that names another directory
// has that directory beside the workspace (other), as a second checkout
// would be: there a cfg_dir written as it is starts a server that keeps its
// users in the other workspace, and says nothing. A lone "$" is the control:
// Dolt leaves it alone.
//
// The subtests are named in words because t.TempDir puts the subtest's name
// in the path, and a "$" there would be a second one in every path.
func TestLifecycle_ManagedServerConfigSurvivesADollarInThePath(t *testing.T) {
	for _, tc := range []struct {
		name      string
		workspace string
		other     string
	}{
		{name: "lone", workspace: "a$b"},
		{name: "doubled", workspace: "a$$b", other: "a$b"},
		{name: "placeholder", workspace: "a${BEADS_TEST_CONFIG_PLACEHOLDER}b", other: "aexpandedb"},
		{name: "unset placeholder", workspace: "a${BEADS_TEST_CONFIG_NO_SUCH_VARIABLE}b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BEADS_TEST_CONFIG_PLACEHOLDER", "expanded")
			beadsDir := setupLifecycleTestDirIn(t, tc.workspace)
			var otherDoltDir string
			if tc.other != "" {
				otherDoltDir = filepath.Join(filepath.Dir(filepath.Dir(beadsDir)), tc.other, ".beads", "dolt")
				if err := os.MkdirAll(otherDoltDir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			reg := integration.NewProcessRegistry(t)
			diag := integration.NewDiagnostics(t, beadsDir)
			diag.CaptureOnFailure()

			state, err := doltserver.Start(beadsDir)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			if p, err := os.FindProcess(state.PID); err == nil {
				reg.Register(p)
			}
			t.Cleanup(func() { _ = doltserver.Stop(beadsDir) })
			db := connectMySQL(t, state.Port)
			defer db.Close()

			filesDir, err := doltsecure.Dir(beadsDir)
			if err != nil {
				t.Fatal(err)
			}
			var priv string
			if err := db.QueryRow("SELECT @@global.secure_file_priv").Scan(&priv); err != nil {
				t.Fatalf("SELECT @@global.secure_file_priv: %v", err)
			}
			if priv != filesDir {
				t.Errorf("@@global.secure_file_priv = %q, want %q", priv, filesDir)
			}

			// A new user makes the server write privileges.db into its
			// cfg_dir, which shows where that is.
			if _, err := db.Exec("CREATE USER 'cfgdir_probe'@'localhost' IDENTIFIED BY 'x'"); err != nil {
				t.Fatalf("CREATE USER: %v", err)
			}
			privileges := filepath.Join(beadsDir, "dolt", ".doltcfg", "privileges.db")
			if _, err := os.Stat(privileges); err != nil {
				t.Errorf("the server did not write %s: %v", privileges, err)
			}
			if otherDoltDir != "" {
				if _, err := os.Stat(filepath.Join(otherDoltDir, ".doltcfg")); !os.IsNotExist(err) {
					t.Errorf("the server keeps its users in the other workspace, %s (stat error %v)", filepath.Join(otherDoltDir, ".doltcfg"), err)
				}
			}
		})
	}
}

// TestLifecycle_ManagedServerConfinedWhenDoltVersionFails: a `dolt version`
// that fails (or times out) only costs the generated config its
// archive_level. The server is still launched from that config, so it is
// confined to secure_file_priv; before, Start launched it with command-line
// flags and it was not confined at all.
func TestLifecycle_ManagedServerConfinedWhenDoltVersionFails(t *testing.T) {
	beadsDir := setupLifecycleTestDir(t)
	reg := integration.NewProcessRegistry(t)
	real, err := exec.LookPath("dolt")
	if err != nil {
		t.Fatal(err)
	}
	wrapDir := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = version ]; then echo 'transient failure' >&2; exit 1; fi\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(wrapDir, "dolt"), []byte(script), 0o700); err != nil { //nolint:gosec // G306: the wrapper must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", wrapDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	state, err := doltserver.Start(beadsDir)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if p, err := os.FindProcess(state.PID); err == nil {
		reg.Register(p)
	}
	t.Cleanup(func() { _ = doltserver.Stop(beadsDir) })
	db := connectMySQL(t, state.Port)
	defer db.Close()

	filesDir, err := doltsecure.Dir(beadsDir)
	if err != nil {
		t.Fatal(err)
	}
	var priv string
	if err := db.QueryRow("SELECT @@global.secure_file_priv").Scan(&priv); err != nil {
		t.Fatalf("SELECT @@global.secure_file_priv: %v", err)
	}
	if priv != filesDir {
		t.Fatalf("@@global.secure_file_priv = %q, want %q", priv, filesDir)
	}
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var got sql.NullString
	if err := db.QueryRow("SELECT LOAD_FILE(?)", secret).Scan(&got); err != nil {
		t.Fatalf("LOAD_FILE(%s): %v", secret, err)
	}
	if got.Valid {
		t.Errorf("LOAD_FILE(%s) = %q, want NULL", secret, got.String)
	}
}
