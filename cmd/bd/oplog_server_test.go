//go:build cgo

package main

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestOplogServerSQLProbes drives bd sql against a real dolt sql-server with
// the statements that slipped past the leading-keyword classifier: server
// DSNs allow multi-statement batches, MySQL executes /*! ... */ comments, a
// CTE can lead a DELETE, and DOLT_CHECKOUT -b creates a branch. Each must log
// one op; reads must log none.
//
// It has two ways in. Where the package's test server is up (the cmd/bd
// Dolt-server lane, //cmd/bd:bd_dolt_server_test) it runs in a database of
// its own on that server. By hand, BEADS_TEST_OPLOG_SERVER=1 starts a private
// server from the dolt on PATH, so the probes can be run beside the embedded
// tests, where the package starts no server.
func TestOplogServerSQLProbes(t *testing.T) {
	initArgs := []string{"init", "--quiet", "--prefix", "op", "--server", "--server-host", "127.0.0.1", "--server-user", "root"}
	logDir := t.TempDir()
	env := []string{"BD_OPLOG_DIR=" + logDir}
	switch {
	case os.Getenv("BEADS_TEST_OPLOG_SERVER") == "1":
		doltBin, err := exec.LookPath("dolt")
		if err != nil {
			t.Skip("dolt not on PATH")
		}
		initArgs = append(initArgs, "--server-port", strconv.Itoa(startOplogDoltServer(t, doltBin)))
	case testDoltServerPort != 0:
		database := uniqueTestDBName(t)
		t.Cleanup(func() { dropTestDatabase(database, testDoltServerPort) })
		initArgs = append(initArgs, "--external", "--server-port", strconv.Itoa(testDoltServerPort), "--database", database)
		// bd refuses a test-named database on a server it was not told is a
		// test server, and bdEnv strips the variable that says so.
		env = append(env, "BEADS_TEST_SERVER=1")
	default:
		t.Skip("no Dolt test server: run the cmd/bd Dolt-server lane, or set BEADS_TEST_OPLOG_SERVER=1 with dolt on PATH")
	}

	bd := buildEmbeddedBD(t)
	dir := t.TempDir()
	initGitRepoAt(t, dir)
	// init runs with the op log off: its own writes are not what is probed.
	if out, rc := bdRunRaw(t, bd, dir, env[1:], initArgs...); rc != 0 {
		t.Fatalf("bd %s rc %d: %s", strings.Join(initArgs, " "), rc, out)
	}
	step := oplogStepper(t, bd, dir, env, logDir)

	sql := func(wantOps int, q string) string {
		t.Helper()
		out, rc := step(wantOps, "sql", "--quiet", "sql", q)
		if rc != 0 {
			t.Fatalf("bd sql %q rc %d: %s", q, rc, out)
		}
		return out
	}
	sql(1, "CREATE TABLE oplog_probe (x int primary key)")
	for _, q := range []string{
		"SELECT 1; INSERT INTO oplog_probe VALUES (1)",
		"/*!40000 INSERT INTO oplog_probe VALUES (2) */",
		"WITH d AS (SELECT 1 AS v) DELETE FROM oplog_probe WHERE x IN (SELECT v FROM d)",
		"CALL DOLT_CHECKOUT('-b', 'oplog-probe-branch')",
	} {
		sql(1, q)
	}
	for _, q := range []string{"SELECT x FROM oplog_probe", "SHOW TABLES", "SELECT name FROM dolt_branches"} {
		sql(0, q)
	}
	// The probes wrote what they claimed: row 1 inserted then deleted, row 2
	// inserted through the executable comment, the branch created.
	if out := sql(0, "SELECT GROUP_CONCAT(x) AS xs FROM oplog_probe"); !strings.Contains(out, "2") || strings.Contains(out, "1,") {
		t.Fatalf("probe rows: %s", out)
	}
	if out := sql(0, "SELECT name FROM dolt_branches"); !strings.Contains(out, "oplog-probe-branch") {
		t.Fatalf("checkout -b made no branch: %s", out)
	}

	// The round-4 review's probes: Dolt's vitess tokenizer draws these
	// comment and statement boundaries unlike MySQL, and each DELETE ran with
	// no op logged. The round-5 review's (rows 15-16): Dolt re-lexes each
	// statement's remainder from scratch, so a ; inside /*! ends statement 1
	// and the */ that closed it becomes * and a // comment. The round-7
	// review's (row 17): after an empty first statement Dolt skips the byte
	// following the ;, so the # never starts a comment.
	sql(1, "INSERT INTO oplog_probe VALUES (10), (11), (12), (13), (14), (15), (16), (17)")
	for _, q := range []string{
		"SELECT 1; /*M! DELETE FROM oplog_probe WHERE x = 10 */",
		"SELECT 1 /*! , 1 # */ ; DELETE FROM oplog_probe WHERE x = 11",
		"SELECT 1 --x '\n; DELETE FROM oplog_probe WHERE x = 12",
		"SELECT 1 // '\n; DELETE FROM oplog_probe WHERE x = 13",
		"SELECT 1 /*+ ' */ ; DELETE FROM oplog_probe WHERE x = 14; SELECT 'x'",
		"/*! SELECT 1; SELECT 2 *//* \n 3; DELETE FROM oplog_probe WHERE x = 15; # */",
		"SELECT 1 /*! ; SELECT 2 *//* \n 3; DELETE FROM oplog_probe WHERE x = 16; # */",
		";#DELETE FROM oplog_probe WHERE x = 17",
	} {
		sql(1, q)
	}
	if out := sql(0, "SELECT GROUP_CONCAT(x) AS xs FROM oplog_probe WHERE x >= 10"); !strings.Contains(out, "<nil>") {
		t.Fatalf("a vitess-lexed DELETE did not run: %s", out)
	}
	t.Logf("vitess probes deleted rows 10-17; checkout next")
	// The vitess parser panicked on this query until its fix of 2026-09-16.
	// It is a read (SELECT 1,''), so it logs nothing, and bd must not crash.
	if out, _ := step(0, "sql", "--quiet", "sql", "SELECT 1/*!,*/''"); strings.Contains(out, "panic:") {
		t.Fatalf("bd sql panicked: %s", out)
	}
	// DOLT_CHECKOUT of a table name resets that table's working set.
	sql(1, "CALL DOLT_CHECKOUT('oplog_probe')")
}

// startOplogDoltServer runs a private dolt sql-server for one test and stops
// the process it started when the test ends.
func startOplogDoltServer(t *testing.T, doltBin string) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()

	data := t.TempDir()
	home := t.TempDir()
	cfg := exec.Command(doltBin, "config", "--global", "--add", "user.name", "oplog-test")
	cfg.Env = append(os.Environ(), "HOME="+home, "DOLT_ROOT_PATH="+home)
	if out, err := cfg.CombinedOutput(); err != nil {
		t.Fatalf("dolt config: %v\n%s", err, out)
	}
	cfg = exec.Command(doltBin, "config", "--global", "--add", "user.email", "oplog-test@example.com")
	cfg.Env = append(os.Environ(), "HOME="+home, "DOLT_ROOT_PATH="+home)
	if out, err := cfg.CombinedOutput(); err != nil {
		t.Fatalf("dolt config: %v\n%s", err, out)
	}

	srv := exec.Command(doltBin, "sql-server", "--host", "127.0.0.1", "--port", strconv.Itoa(port), "--data-dir", data)
	srv.Env = append(os.Environ(), "HOME="+home, "DOLT_ROOT_PATH="+home)
	logf, err := os.Create(filepath.Join(home, "server.log"))
	if err != nil {
		t.Fatal(err)
	}
	srv.Stdout, srv.Stderr = logf, logf
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = srv.Process.Kill()
		_ = srv.Wait()
		_ = logf.Close()
	})
	deadline := time.Now().Add(30 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), time.Second)
		if err == nil {
			_ = c.Close()
			return port
		}
		if time.Now().After(deadline) {
			b, _ := os.ReadFile(filepath.Join(home, "server.log"))
			t.Fatalf("dolt sql-server did not listen on %d: %v\n%s", port, err, b)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
