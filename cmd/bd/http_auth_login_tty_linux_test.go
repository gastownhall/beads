//go:build cgo && linux

package main

// End to end on a real terminal: two interrupts of bd auth login inside the
// login helper's SIGINT grace (the user pressing Ctrl-C twice, or SIGTERM
// twice) leave the helper dead and the terminal with echo on.

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

func TestAuthLoginTwoInterruptsInsideTheGraceEndToEnd(t *testing.T) {
	bd := buildEmbeddedBD(t)
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			calls := t.TempDir()
			credFile := authHelperCredFile(t, calls, "helper.noecho = 1\nhelper.sigint = ignore\nhelper.sleep_ms = 120000\n")
			ptm, tty, err := pty.Open()
			if err != nil {
				t.Skipf("no pseudo-terminal: %v", err)
			}
			defer func() { _ = ptm.Close(); _ = tty.Close() }()
			go func() { _, _ = drainPTY(ptm) }()
			dir := t.TempDir()
			cmd := exec.Command(bd, "auth", "login", "https://api.example.com")
			cmd.Dir = dir
			cmd.Env = append(bdEnv(dir), "BEADS_CREDENTIALS_FILE="+credFile)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, tty, tty
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			echo := func() bool {
				tio, err := unix.IoctlGetTermios(int(tty.Fd()), unix.TCGETS)
				if err != nil {
					t.Fatal(err)
				}
				return tio.Lflag&unix.ECHO != 0
			}
			deadline := time.Now().Add(30 * time.Second)
			var rec authHelperRecord
			for {
				if recs := authHelperRecords(t, calls); len(recs) == 1 && !echo() {
					rec = recs[0]
					break
				}
				if time.Now().After(deadline) {
					_ = cmd.Process.Kill()
					t.Fatal("the helper never turned echo off")
				}
				time.Sleep(10 * time.Millisecond)
			}
			// Two signals 100ms apart, inside the 500ms grace.
			_ = cmd.Process.Signal(sig)
			time.Sleep(100 * time.Millisecond)
			_ = cmd.Process.Signal(sig)
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatal("bd did not exit after two interrupts")
			}
			if !echo() {
				t.Error("bd exited leaving the terminal with echo off")
			}
			gone := false
			for i := 0; i < 100; i++ {
				if unix.Kill(rec.PID, 0) != nil {
					gone = true
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if !gone {
				_ = unix.Kill(rec.PID, unix.SIGKILL)
				t.Error("the login helper outlived bd")
			}
		})
	}
}

// drainPTY drains the pty master so writes to the terminal never block.
func drainPTY(r *os.File) (int64, error) {
	buf := make([]byte, 4096)
	var n int64
	for {
		m, err := r.Read(buf)
		n += int64(m)
		if err != nil {
			return n, err
		}
	}
}
