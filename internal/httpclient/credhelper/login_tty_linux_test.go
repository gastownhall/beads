//go:build linux

package credhelper

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// ptyStdin makes a fresh pseudo-terminal bd's stdin for the test and
// returns its slave side.
func ptyStdin(t *testing.T) *os.File {
	t.Helper()
	master, slave, err := pty.Open()
	if err != nil {
		t.Skipf("no pseudo-terminal: %v", err)
	}
	t.Cleanup(func() { _ = master.Close(); _ = slave.Close() })
	prev := os.Stdin
	os.Stdin = slave
	t.Cleanup(func() { os.Stdin = prev })
	return slave
}

func ttyEcho(t *testing.T, f *os.File) bool {
	t.Helper()
	tio, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	return tio.Lflag&unix.ECHO != 0
}

// A login helper that turns echo off and ignores SIGINT is stopped with
// SIGINT first, killed after the grace period, and bd puts the terminal
// back as it was before the helper started.
func TestLoginStopRestoresTheTerminal(t *testing.T) {
	slave := ptyStdin(t)
	if !ttyEcho(t, slave) {
		t.Fatal("a fresh pty has echo off")
	}
	prevGrace := loginInterruptGrace
	loginInterruptGrace = 300 * time.Millisecond
	t.Cleanup(func() { loginInterruptGrace = prevGrace })
	cfg, dir := setup(t, map[string]string{"mode": "login", "noecho": "1", "sigint": "ignore", "sleep_ms": "60000"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Login(ctx, cfg, target)
		done <- err
	}()
	deadline := time.Now().Add(20 * time.Second)
	for ttyEcho(t, slave) {
		if time.Now().After(deadline) {
			t.Fatal("the helper never turned echo off")
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a stopped login succeeded")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the login helper was not killed")
	}
	// SIGKILL lands at the grace, well before exec's WaitDelay (runWaitDelay)
	// would kill the helper anyway.
	if el := time.Since(start); el < loginInterruptGrace || el > loginInterruptGrace+2*time.Second || el >= runWaitDelay {
		t.Errorf("killed after %v, want about the %v grace (WaitDelay %v)", el, loginInterruptGrace, runWaitDelay)
	}
	if _, err := os.Stat(filepath.Join(dir, "sigint")); err != nil {
		t.Errorf("the helper was not sent SIGINT first: %v", err)
	}
	if !ttyEcho(t, slave) {
		t.Error("the terminal was left with echo off")
	}
}

// A helper that restores the terminal on SIGINT does so within the grace
// period and is not killed.
func TestLoginStopLetsTheHelperCleanUp(t *testing.T) {
	slave := ptyStdin(t)
	cfg, dir := setup(t, map[string]string{"mode": "login", "noecho": "1", "sigint": "restore", "sleep_ms": "60000"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Login(ctx, cfg, target)
		done <- err
	}()
	deadline := time.Now().Add(20 * time.Second)
	for ttyEcho(t, slave) {
		if time.Now().After(deadline) {
			t.Fatal("the helper never turned echo off")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the login helper did not stop")
	}
	if _, err := os.Stat(filepath.Join(dir, "sigint")); err != nil {
		t.Errorf("no SIGINT: %v", err)
	}
	if !ttyEcho(t, slave) {
		t.Error("the terminal was left with echo off")
	}
}

// A second KillAll inside the grace (bd's second interrupt) kills the login
// helper at once, and RestoreTerminals (called before that second
// interrupt's os.Exit) puts the terminal back.
func TestLoginSecondKillAllKillsAtOnce(t *testing.T) {
	slave := ptyStdin(t)
	t.Cleanup(func() {
		live.mu.Lock()
		live.killed = false
		live.mu.Unlock()
	})
	prevGrace := loginInterruptGrace
	loginInterruptGrace = 10 * time.Second
	t.Cleanup(func() { loginInterruptGrace = prevGrace })
	cfg, dir := setup(t, map[string]string{"mode": "login", "noecho": "1", "sigint": "ignore", "sleep_ms": "60000"})
	done := make(chan error, 1)
	go func() {
		_, err := Login(context.Background(), cfg, target)
		done <- err
	}()
	deadline := time.Now().Add(20 * time.Second)
	for ttyEcho(t, slave) {
		if time.Now().After(deadline) {
			t.Fatal("the helper never turned echo off")
		}
		time.Sleep(10 * time.Millisecond)
	}
	recs := calls(t, dir)
	if len(recs) != 1 {
		t.Fatalf("calls %d", len(recs))
	}
	start := time.Now()
	KillAll()
	time.Sleep(100 * time.Millisecond)
	if unix.Kill(recs[0].Pid, 0) != nil {
		t.Fatal("the first KillAll killed the helper without its grace")
	}
	KillAll()
	RestoreTerminals()
	if !ttyEcho(t, slave) {
		t.Error("RestoreTerminals left echo off")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a killed login succeeded")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the second KillAll did not kill the helper")
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Errorf("killed after %v, inside a 10s grace", el)
	}
}

// RestoreTerminals puts back every saved state still outstanding, and the
// restore function the saver holds still works (once).
func TestRestoreTerminals(t *testing.T) {
	slave := ptyStdin(t)
	restore := saveTerminal(slave)
	if restore == nil {
		t.Fatal("a pty is not a terminal")
	}
	if _, err := term.MakeRaw(int(slave.Fd())); err != nil {
		t.Fatal(err)
	}
	if ttyEcho(t, slave) {
		t.Fatal("raw mode kept echo")
	}
	RestoreTerminals()
	if !ttyEcho(t, slave) {
		t.Error("RestoreTerminals left echo off")
	}
	restore()
	savedTerminals.mu.Lock()
	n := len(savedTerminals.m)
	savedTerminals.mu.Unlock()
	if n != 0 {
		t.Errorf("%d saved states left after restore", n)
	}
}
