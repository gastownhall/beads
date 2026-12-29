package main

// The real go-keyring and godbus stack behind bd's keychain bounds, on Linux.
// Each scenario runs in its own process: godbus keeps one session bus
// connection per process and holds its lock while it connects, so a bus that
// never answers poisons the process that dialed it.

import (
	"bytes"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const realKeychainScenarioEnv = "BD_TEST_REAL_KEYCHAIN_SCENARIO"

// TestRealKeychainStackFallsBackWithoutHanging: with a session bus that
// accepts and never answers, and with no session bus at all, the real
// keychain stack saves, reads and removes a login through the file store
// within one (shortened) keychain timeout per process, says so once, and
// never runs dbus-launch.
func TestRealKeychainStackFallsBackWithoutHanging(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the Secret Service keychain; Linux only")
	}
	if scenario := os.Getenv(realKeychainScenarioEnv); scenario != "" {
		realKeychainChild(t, scenario)
		return
	}
	for _, scenario := range []string{"silent-bus", "no-bus"} {
		t.Run(scenario, func(t *testing.T) {
			if scenario == "no-bus" {
				for _, name := range []string{"bus", "dbus-session"} {
					if _, err := os.Stat(filepath.Join("/run/user", strconv.Itoa(os.Getuid()), name)); err == nil {
						t.Skipf("this host has a session bus (/run/user/<uid>/%s)", name)
					}
				}
			}
			c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRealKeychainStackFallsBackWithoutHanging$", "-test.v") //nolint:gosec // re-runs this test binary
			c.Env = append(os.Environ(), realKeychainScenarioEnv+"="+scenario)
			out, err := c.CombinedOutput()
			if err != nil {
				t.Fatalf("%s: %v\n%s", scenario, err, out)
			}
			assertNoCanary(t, "the child's output", string(out))
		})
	}
}

func realKeychainChild(t *testing.T, scenario string) {
	keychainTimeout = 500 * time.Millisecond
	// A dbus-launch that records that it ran and then hangs, first on PATH.
	launched := filepath.Join(t.TempDir(), "dbus-launch-ran")
	bin := t.TempDir()
	script := "#!/bin/sh\necho ran > '" + launched + "'\nexec sleep 30\n"
	if err := os.WriteFile(filepath.Join(bin, "dbus-launch"), []byte(script), 0o700); err != nil { //nolint:gosec // a test double that must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	want := ""
	switch scenario {
	case "silent-bus":
		// A unix socket path must stay short; /tmp keeps it so.
		short, err := os.MkdirTemp("/tmp", "bdbus")
		if err != nil {
			short = t.TempDir()
		}
		t.Cleanup(func() { _ = os.RemoveAll(short) })
		ln, err := net.Listen("unix", filepath.Join(short, "b"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		// Accept and never answer, holding every connection open.
		var mu sync.Mutex
		var held []net.Conn
		t.Cleanup(func() {
			mu.Lock()
			defer mu.Unlock()
			for _, c := range held {
				_ = c.Close()
			}
		})
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				mu.Lock()
				held = append(held, c)
				mu.Unlock()
			}
		}()
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path="+filepath.Join(short, "b"))
		want = "did not answer in time"
	case "no-bus":
		t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
		want = "no D-Bus session bus"
	default:
		t.Fatalf("unknown scenario %q", scenario)
	}

	dir := filepath.Join(t.TempDir(), "bd", "secrets")
	var stderr bytes.Buffer
	l := &layeredStore{
		keychain: boundedStore{inner: keychainStore{}},
		file:     fileStore{dir: func() (string, error) { return dir, nil }},
		stderr:   &stderr,
	}
	start := time.Now()
	if err := l.Set("svc", "acct", secretCanary); err != nil {
		t.Fatalf("Set: %v", err)
	}
	for i := 0; i < 5; i++ {
		if v, err := l.Get("svc", "acct"); err != nil || v != secretCanary {
			t.Fatalf("Get #%d = %v (value matches: %t)", i+1, err, v == secretCanary)
		}
	}
	if err := l.Delete("svc", "acct"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if d := time.Since(start); d >= 2*keychainTimeout {
		t.Fatalf("Set, 5 reads and Delete took %s; want at most one %s", d, keychainTimeout)
	}
	note := stderr.String()
	if strings.Count(note, "Note:") != 1 || !strings.Contains(note, dir) || !strings.Contains(note, want) {
		t.Fatalf("want one note naming %s and saying %q, got %q", dir, want, note)
	}
	assertNoCanary(t, "the note", note)
	if _, err := os.Stat(launched); err == nil {
		t.Fatal("dbus-launch ran: godbus autolaunched a session bus")
	}
	t.Logf("%s: %s, note %q", scenario, time.Since(start).Round(time.Millisecond), note)
}
