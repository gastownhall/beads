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
	if el := time.Since(start); el < loginInterruptGrace {
		t.Errorf("killed after %v, before the %v grace", el, loginInterruptGrace)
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
