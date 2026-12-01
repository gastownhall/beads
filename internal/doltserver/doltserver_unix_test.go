//go:build !windows

package doltserver

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// startStaleServerFiles writes a pid file naming an unrelated process (a
// sleep child, as if the PID had been reused) and a port file. The returned
// channel receives the child's exit.
func startStaleServerFiles(t *testing.T, dir string) chan error {
	t.Helper()
	t.Setenv("GT_ROOT", "")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")

	child := exec.Command("sleep", "300")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- child.Wait() }()
	t.Cleanup(func() {
		_ = child.Process.Kill()
		<-exited
	})
	if err := os.WriteFile(pidPath(dir), []byte(strconv.Itoa(child.Process.Pid)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writePortFile(dir, 14599); err != nil {
		t.Fatal(err)
	}
	return exited
}

func expectNotSignaled(t *testing.T, exited chan error) {
	t.Helper()
	select {
	case err := <-exited:
		exited <- err // let the cleanup finish
		t.Errorf("the unrelated process was signaled: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
}

func TestStopDoesNotSignalUnverifiedProcess(t *testing.T) {
	dir := t.TempDir()
	exited := startStaleServerFiles(t, dir)
	stubProcessList(t, func() ([]int, error) { return nil, errProcessListUnreadable })

	err := Stop(dir)
	if err == nil || errors.Is(err, ErrServerNotRunning) {
		t.Errorf("Stop = %v, want an error refusing the unverified PID", err)
	} else {
		// Where ps never runs, the refusal is the operator's way out: it names
		// the state files to remove if the PID is not a dolt sql-server.
		for _, path := range []string{pidPath(dir), portPath(dir)} {
			if !strings.Contains(err.Error(), path) {
				t.Errorf("refusal does not name %s: %v", path, err)
			}
		}
	}
	expectNotSignaled(t, exited)
	for _, path := range []string{pidPath(dir), portPath(dir)} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected %s to be kept: %v", filepath.Base(path), err)
		}
	}
}

func TestStopDoesNotSignalReusedPIDWhenListBecomesReadable(t *testing.T) {
	dir := t.TempDir()
	exited := startStaleServerFiles(t, dir)
	// The first read (inside IsRunning) fails, the second (in stopLocked) works
	// and does not contain the PID.
	calls := 0
	stubProcessList(t, func() ([]int, error) {
		calls++
		if calls == 1 {
			return nil, errProcessListUnreadable
		}
		return nil, nil
	})

	if err := Stop(dir); !errors.Is(err, ErrServerNotRunning) {
		t.Errorf("Stop = %v, want ErrServerNotRunning for a reused PID", err)
	}
	expectNotSignaled(t, exited)
	for _, path := range []string{pidPath(dir), portPath(dir)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed, stat err = %v", filepath.Base(path), err)
		}
	}
}

// With no port recorded for the unverified PID, no other bd process reaches a
// server through its pid file: Stop removes it, as before GH#7214, but never
// signals the PID.
func TestStopWithoutPortDoesNotSignalUnverifiedProcess(t *testing.T) {
	dir := t.TempDir()
	exited := startStaleServerFiles(t, dir)
	if err := os.Remove(portPath(dir)); err != nil {
		t.Fatal(err)
	}
	stubProcessList(t, func() ([]int, error) { return nil, errProcessListUnreadable })

	if err := Stop(dir); !errors.Is(err, ErrServerNotRunning) {
		t.Errorf("Stop = %v, want ErrServerNotRunning", err)
	}
	expectNotSignaled(t, exited)
	if _, err := os.Stat(pidPath(dir)); !os.IsNotExist(err) {
		t.Errorf("expected the pid file to be removed, stat err = %v", err)
	}
}

// Restart over the same state signals nothing on its way to the start.
func TestRestartWithoutPortDoesNotSignalUnverifiedProcess(t *testing.T) {
	dir := t.TempDir()
	exited := startStaleServerFiles(t, dir)
	if err := os.Remove(portPath(dir)); err != nil {
		t.Fatal(err)
	}
	stubProcessList(t, func() ([]int, error) { return nil, errProcessListUnreadable })
	t.Setenv("PATH", t.TempDir()) // no dolt binary: the start after the stop fails

	if _, err := Restart(dir); err == nil {
		t.Error("Restart succeeded without a dolt binary")
	}
	expectNotSignaled(t, exited)
}

// stubSignalZero replaces the signal-0 check for the test.
func stubSignalZero(t *testing.T, signal func(pid int) error) {
	t.Helper()
	orig := signalZero
	signalZero = signal
	t.Cleanup(func() { signalZero = orig })
}

// errNotPermitted is what signal 0 returns for a process that belongs to
// another account.
var errNotPermitted = os.NewSyscallError("kill", syscall.EPERM)

// GH#7214: kill(pid, 0) answering EPERM means the process exists but belongs
// to another account, so IsRunning must count it as alive and keep its state.
func TestIsRunningKeepsStateForProcessItMayNotSignal(t *testing.T) {
	dir := t.TempDir()
	writeTrackedStateForLiveProcess(t, dir, 14567)
	stubSignalZero(t, func(int) error { return errNotPermitted })
	stubProcessList(t, func() ([]int, error) { return []int{os.Getpid()}, nil })

	state, err := IsRunning(dir)
	if err != nil {
		t.Fatalf("IsRunning error: %v", err)
	}
	if !state.Running || state.PID != os.Getpid() || state.Port != 14567 {
		t.Errorf("IsRunning = %+v, want Running with PID %d and port 14567", state, os.Getpid())
	}
	assertStateFilesKept(t, dir, 14567)
}

// With no port recorded or configured, IsRunning stops a listed dolt
// sql-server for a restart, but not one this user may not signal (EPERM): no
// signal would reach it. It reports the server not running and keeps the pid
// file, which a start replaces.
func TestIsRunningDoesNotStopProcessItMayNotSignalWithoutPort(t *testing.T) {
	dir := t.TempDir()
	exited := startStaleServerFiles(t, dir)
	if err := os.Remove(portPath(dir)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	if port := DefaultConfig(dir).Port; port != 0 {
		t.Fatalf("precondition: DefaultConfig resolved port %d, want none", port)
	}
	data, err := os.ReadFile(pidPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil {
		t.Fatal(err)
	}
	stubSignalZero(t, func(int) error { return errNotPermitted })
	stubProcessList(t, func() ([]int, error) { return []int{pid}, nil })

	state, err := IsRunning(dir)
	if err != nil {
		t.Fatalf("IsRunning error: %v", err)
	}
	if state.Running {
		t.Errorf("IsRunning = %+v, want Running=false with no port", state)
	}
	expectNotSignaled(t, exited)
	if _, err := os.Stat(pidPath(dir)); err != nil {
		t.Errorf("expected the pid file to be kept: %v", err)
	}
}

// The schema-migration ownership proof stays strict: a recorded PID recycled
// to another account's process answers EPERM, and must not prove that this
// workspace manages the server on the port.
func TestManagesLiveServerOnPortRejectsPIDItMayNotSignal(t *testing.T) {
	dir := t.TempDir()
	writeTrackedStateForLiveProcess(t, dir, 3307)
	if !ManagesLiveServerOnPort(dir, 3307) {
		t.Fatal("precondition: a live PID this user may signal is proof")
	}
	stubSignalZero(t, func(int) error { return errNotPermitted })
	if ManagesLiveServerOnPort(dir, 3307) {
		t.Error("a PID this user may not signal (EPERM) must not prove ownership")
	}
}

func TestAliveAfterSignalZero(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"signal delivered", nil, true},
		{"bare EPERM", syscall.EPERM, true},
		{"kill EPERM", os.NewSyscallError("kill", syscall.EPERM), true},
		{"pidfd_send_signal EPERM", os.NewSyscallError("pidfd_send_signal", syscall.EPERM), true},
		{"process done", os.ErrProcessDone, false},
		{"kill ESRCH", os.NewSyscallError("kill", syscall.ESRCH), false},
		{"bare ESRCH", syscall.ESRCH, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := aliveAfterSignalZero(tt.err); got != tt.want {
				t.Errorf("aliveAfterSignalZero(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// startDoltStandin starts a shell whose ps row reads "… dolt sql-server"
// and blocks on stdin until the test cleans it up (the same stand-in the
// sweep suite uses). Its "sql-server" sits past column 20 of the row, so a
// width-limited process list drops it.
func startDoltStandin(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "read line", "dolt", "sql-server")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = stdin.Close() // unblock `read line` if it is still waiting
		_ = cmd.Process.Kill()
		<-exited
	})
	return cmd.Process.Pid
}

func containsPID(pids []int, pid int) bool {
	for _, p := range pids {
		if p == pid {
			return true
		}
	}
	return false
}

// TestReadDoltProcessPIDsUnderNarrowColumns covers GH#8663: procps ps cuts
// its output at an exported $COLUMNS even when stdout is a pipe, so a narrow
// COLUMNS in bd's environment (a Claude Code hook, a phone pane) hides
// "sql-server" from a live server's row; IsRunning then reads the truncated
// list as proof of PID reuse and deletes a healthy server's state files.
// The reader must find the PID regardless of the caller's terminal width.
func TestReadDoltProcessPIDsUnderNarrowColumns(t *testing.T) {
	pid := startDoltStandin(t)

	// Precondition, at unlimited width: the stand-in is listed.
	pids, err := readDoltProcessPIDs()
	if err != nil {
		t.Skipf("ps cannot run here (%v), so this test is not evidence", err)
	}
	if !containsPID(pids, pid) {
		t.Fatalf("precondition: PID %d is missing from the full-width process list", pid)
	}

	// The caller's terminal is narrow (a phone pane, a Claude Code hook).
	t.Setenv("COLUMNS", "20")

	pids, err = readDoltProcessPIDs()
	if err != nil {
		t.Fatalf("readDoltProcessPIDs under COLUMNS=20: %v", err)
	}
	if !containsPID(pids, pid) {
		t.Errorf("readDoltProcessPIDs under COLUMNS=20 lacks the live PID %d: a narrow terminal truncated the list", pid)
	}
}

// TestReadDoltProcessPIDsIgnoresPersonalityEnv covers the personality half
// of GH#8663: PS_PERSONALITY (procps) and CMD_ENV select ps output
// personalities (hpux) whose row format has no command column at all, so a
// live dolt sql-server disappears from a list that was read successfully
// even at unlimited width. The reader must not inherit the caller's
// ps-personality environment.
func TestReadDoltProcessPIDsIgnoresPersonalityEnv(t *testing.T) {
	pid := startDoltStandin(t)

	// Precondition, without personality variables: the stand-in is listed.
	pids, err := readDoltProcessPIDs()
	if err != nil {
		t.Skipf("ps cannot run here (%v), so this test is not evidence", err)
	}
	if !containsPID(pids, pid) {
		t.Fatalf("precondition: PID %d is missing from the personality-free process list", pid)
	}

	for _, name := range []string{"PS_PERSONALITY", "CMD_ENV"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, "hpux")

			pids, err := readDoltProcessPIDs()
			if err != nil {
				t.Fatalf("readDoltProcessPIDs with %s=hpux: %v", name, err)
			}
			if !containsPID(pids, pid) {
				t.Errorf("readDoltProcessPIDs with %s=hpux lacks the live PID %d: the caller's ps personality hid it", name, pid)
			}
		})
	}
}

func TestParseDoltProcessPIDs(t *testing.T) {
	tests := []struct {
		name     string
		snapshot string
		want     []int
	}{
		{
			name:     "ordinary command",
			snapshot: "  101 S /usr/local/bin/dolt sql-server --port 3306\n",
			want:     []int{101},
		},
		{
			name:     "profiled command",
			snapshot: "102 Sl dolt --prof cpu --prof-path /tmp/dolt-pprof sql-server\n",
			want:     []int{102},
		},
		{
			name:     "ordered loose false positive",
			snapshot: "103 S some-tool says dolt then sql-server\n",
			want:     []int{103},
		},
		{
			name:     "sql server before dolt is rejected",
			snapshot: "104 S sql-server then dolt\n",
		},
		{
			name:     "case sensitive command matching",
			snapshot: "105 S Dolt sql-server\n106 S dolt SQL-SERVER\n",
		},
		{
			name:     "zombie and dead states including modifiers are rejected",
			snapshot: "107 Z dolt sql-server\n108 Z+ dolt sql-server\n109 X dolt sql-server\n110 X< dolt sql-server\n",
		},
		{
			name:     "valid state prefix with modifier is accepted",
			snapshot: "111 S+ dolt sql-server\n",
			want:     []int{111},
		},
		{
			name: "malformed and invalid rows are rejected",
			snapshot: "\n" +
				"not-a-pid S dolt sql-server\n" +
				"0 S dolt sql-server\n" +
				"-1 S dolt sql-server\n" +
				"112\n" +
				"113 S\n" +
				"114\tdolt sql-server\n" +
				"115 S \n",
		},
		{
			name:     "preserves source order",
			snapshot: "202 S dolt sql-server\n201 S dolt sql-server\n203 R dolt sql-server\n",
			want:     []int{202, 201, 203},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseDoltProcessPIDs([]byte(tt.snapshot)); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("parseDoltProcessPIDs() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestIsRunningKeepsLiveServerFilesUnderNarrowColumns covers GH#8663: procps
// ps cuts its last column at an exported $COLUMNS even when stdout is a pipe,
// so a narrow COLUMNS hides "sql-server" from a live server's row. IsRunning
// must not take that truncated list as proof of PID reuse and remove the pid
// and port files of a healthy server.
func TestIsRunningKeepsLiveServerFilesUnderNarrowColumns(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GT_ROOT", "")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")

	// A shell blocked on stdin whose argv reads "dolt sql-server" stands in
	// for the live server (the same stand-in the sweep suite uses).
	cmd := exec.Command("/bin/sh", "-c", "read line", "dolt", "sql-server")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})
	pid := cmd.Process.Pid

	// With the full width the stand-in is recognized.
	t.Setenv("COLUMNS", "")
	if err := os.Unsetenv("COLUMNS"); err != nil {
		t.Fatal(err)
	}
	if isDolt, known := doltProcessStatus(pid); !known || !isDolt {
		t.Fatalf("wide ps: doltProcessStatus(%d) = (%v, %v); want (true, true)", pid, isDolt, known)
	}

	if err := os.WriteFile(pidPath(dir), []byte(strconv.Itoa(pid)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writePortFile(dir, 14599); err != nil {
		t.Fatal(err)
	}

	// The caller's terminal is narrow (a phone pane, a Claude Code hook).
	t.Setenv("COLUMNS", "20")

	state, err := IsRunning(dir)
	if err != nil {
		t.Fatalf("IsRunning: %v", err)
	}
	if _, err := os.Stat(pidPath(dir)); err != nil {
		t.Errorf("pid file of a live server was removed under COLUMNS=20: %v", err)
	}
	if _, err := os.Stat(portPath(dir)); err != nil {
		t.Errorf("port file of a live server was removed under COLUMNS=20: %v", err)
	}
	if state == nil || !state.Running || state.PID != pid || state.Port != 14599 {
		t.Errorf("IsRunning under COLUMNS=20 = %+v; want Running with PID %d port 14599", state, pid)
	}
}

// TestEnsureRunningDetailedKeepsLiveServerUnderNarrowColumns covers the
// lifecycle half of GH#8663: a bd-started (fake) server whose ps row puts
// "sql-server" past the width a narrow COLUMNS cuts at must be adopted, not
// cleaned up — IsRunning keeps its pid and port files and reports it
// Running, and EnsureRunningDetailed returns the recorded port without
// starting a second server.
func TestEnsureRunningDetailedKeepsLiveServerUnderNarrowColumns(t *testing.T) {
	beadsDir, launches := fakeStartWorkspace(t)

	state, err := startForTest(t, beadsDir)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	pid, port := state.PID, state.Port

	// Precondition: the tracked server is a recognized dolt sql-server, and
	// its ps row puts "sql-server" past column 20, where COLUMNS=20 cuts.
	if isDolt, known := doltProcessStatus(pid); !known || !isDolt {
		t.Fatalf("precondition: doltProcessStatus(%d) = (%v, %v); want (true, true)", pid, isDolt, known)
	}
	rows, err := exec.Command("ps", "-ww", "-axo", "pid=,state=,command=").Output()
	if err != nil {
		t.Fatalf("precondition: listing processes at full width: %v", err)
	}
	end := -1
	for _, line := range strings.Split(string(rows), "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == strconv.Itoa(pid) {
			end = strings.Index(line, "sql-server") + len("sql-server")
			break
		}
	}
	if end < 21 {
		t.Fatalf("precondition: the tracked server's ps row ends sql-server at column %d, want past 20", end)
	}

	wantPID, err := os.ReadFile(pidPath(beadsDir))
	if err != nil {
		t.Fatal(err)
	}
	wantPort, err := os.ReadFile(portPath(beadsDir))
	if err != nil {
		t.Fatal(err)
	}

	// The caller's terminal is narrow (a phone pane, a Claude Code hook).
	t.Setenv("COLUMNS", "20")

	running, err := IsRunning(beadsDir)
	if err != nil {
		t.Fatalf("IsRunning under COLUMNS=20: %v", err)
	}
	if !running.Running || running.PID != pid || running.Port != port {
		t.Errorf("IsRunning under COLUMNS=20 = %+v; want Running with PID %d and port %d", running, pid, port)
	}
	if !IsTrackedServerRunning(beadsDir) {
		t.Error("IsTrackedServerRunning under COLUMNS=20 = false; want the live tracked server")
	}

	gotPort, startedByUs, err := EnsureRunningDetailed(beadsDir)
	if err != nil {
		t.Fatalf("EnsureRunningDetailed under COLUMNS=20: %v", err)
	}
	if gotPort != port || startedByUs {
		t.Errorf("EnsureRunningDetailed under COLUMNS=20 = (port %d, startedByUs %v); want (%d, false)", gotPort, startedByUs, port)
	}
	if got := launchedPorts(t, launches); len(got) != 1 || got[0] != strconv.Itoa(port) {
		t.Errorf("launched %v under COLUMNS=20; want only the original launch on port %d", got, port)
	}
	if got, err := os.ReadFile(pidPath(beadsDir)); err != nil || string(got) != string(wantPID) {
		t.Errorf("pid file changed under COLUMNS=20: %q (err %v); want %q", got, err, wantPID)
	}
	if got, err := os.ReadFile(portPath(beadsDir)); err != nil || string(got) != string(wantPort) {
		t.Errorf("port file changed under COLUMNS=20: %q (err %v); want %q", got, err, wantPort)
	}
}

// TestIsRunningRemovesReusedPIDStateUnderRealProcessList pins the GH#2670
// half of the unchanged contract around GH#8663's fix: a tracked PID that a
// successfully read, width-complete process list does not show as a dolt
// sql-server was reused, and IsRunning still removes the state files. The
// width fix must not loosen the reuse cleanup.
func TestIsRunningRemovesReusedPIDStateUnderRealProcessList(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GT_ROOT", "")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	exited := startStaleServerFiles(t, dir)

	data, err := os.ReadFile(pidPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil {
		t.Fatal(err)
	}
	// Precondition: the list reads and does not show the sleep stand-in as
	// a dolt sql-server (no width or personality variables are exported
	// here, so the reader sees the full list).
	pids, err := readDoltProcessPIDs()
	if err != nil {
		t.Skipf("ps cannot run here (%v), so this test is not evidence", err)
	}
	if containsPID(pids, pid) {
		t.Fatalf("precondition: PID %d must not look like a dolt sql-server in %v", pid, pids)
	}

	state, err := IsRunning(dir)
	if err != nil {
		t.Fatalf("IsRunning: %v", err)
	}
	if state.Running {
		t.Errorf("IsRunning = %+v, want Running=false for a reused PID", state)
	}
	for _, path := range []string{pidPath(dir), portPath(dir)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("expected %s to be removed, stat err = %v", filepath.Base(path), err)
		}
	}
	expectNotSignaled(t, exited)
}
