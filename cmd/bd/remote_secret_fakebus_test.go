//go:build linux

package main

// A fake D-Bus session bus with a misbehaving Secret Service, for driving the
// real go-keyring and godbus stack behind bd's keychain store. It completes
// SASL EXTERNAL, answers the bus's own Hello and AddMatch, and then plays one
// of these Secret Service behaviours:
//
//	bad-collections  the Collections property has the wrong type, which
//	                 go-keyring v0.2.9 asserts without checking
//	prompt-close     Unlock asks for a prompt, and the connection closes
//	                 while it is up, so go-keyring reads a nil signal
//	prompt-hang      Unlock asks for a prompt that never completes (a locked
//	                 keyring whose unlock dialog nobody answers)
//	dismiss          every prompt completes as dismissed, with the result
//	                 ["/"], as KWallet answers a cancel; searches find an
//	                 item, whose own unlock then fails

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dbus "github.com/godbus/dbus/v5"
)

type fakeSecretService struct {
	addr    string
	mode    string
	calls   atomic.Int32 // method calls to org.freedesktop.secrets
	prompts atomic.Int32 // Prompt calls

	mu    sync.Mutex
	conns []net.Conn
}

// startFakeSecretService listens on a unix socket under /tmp (a socket path
// must stay short) and serves every connection in mode.
func startFakeSecretService(t *testing.T, mode string) *fakeSecretService {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "bdss")
	if err != nil {
		dir = t.TempDir()
	} else {
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
	}
	sock := filepath.Join(dir, "bus")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	b := &fakeSecretService{addr: "unix:path=" + sock, mode: mode}
	t.Cleanup(func() {
		_ = ln.Close()
		b.closeAll()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			b.mu.Lock()
			b.conns = append(b.conns, c)
			b.mu.Unlock()
			go b.serve(c)
		}
	}()
	return b
}

// closeAll closes every connection, as the session bus does when the desktop
// session ends.
func (b *fakeSecretService) closeAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.conns {
		_ = c.Close()
	}
	b.conns = nil
}

func (b *fakeSecretService) serve(c net.Conn) {
	r := bufio.NewReader(c)
	if _, err := r.ReadByte(); err != nil { // the credentials NUL byte
		return
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		switch line = strings.TrimRight(line, "\r\n"); {
		case line == "AUTH":
			fmt.Fprint(c, "REJECTED EXTERNAL\r\n")
		case strings.HasPrefix(line, "AUTH EXTERNAL"):
			fmt.Fprint(c, "OK 0123456789abcdef0123456789abcdef\r\n")
		case line == "BEGIN":
			b.messages(c, r)
			return
		default: // NEGOTIATE_UNIX_FD and anything else
			fmt.Fprint(c, "ERROR\r\n")
		}
	}
}

func (b *fakeSecretService) messages(c net.Conn, r *bufio.Reader) {
	serial := uint32(1000)
	send := func(m *dbus.Message) {
		var buf bytes.Buffer
		if err := m.EncodeTo(&buf, binary.LittleEndian); err != nil {
			return
		}
		raw := buf.Bytes()
		serial++
		binary.LittleEndian.PutUint32(raw[8:12], serial) // the header's serial
		_, _ = c.Write(raw)
	}
	reply := func(call *dbus.Message, body ...any) {
		m := &dbus.Message{Type: dbus.TypeMethodReply, Headers: map[dbus.HeaderField]dbus.Variant{
			dbus.FieldReplySerial: dbus.MakeVariant(call.Serial()),
			dbus.FieldDestination: dbus.MakeVariant(":1.42"),
		}, Body: body}
		if len(body) > 0 {
			m.Headers[dbus.FieldSignature] = dbus.MakeVariant(dbus.SignatureOf(body...))
		}
		send(m)
	}
	completed := func(path dbus.ObjectPath, body ...any) {
		send(&dbus.Message{Type: dbus.TypeSignal, Headers: map[dbus.HeaderField]dbus.Variant{
			dbus.FieldPath:        dbus.MakeVariant(path),
			dbus.FieldInterface:   dbus.MakeVariant("org.freedesktop.Secret.Prompt"),
			dbus.FieldMember:      dbus.MakeVariant("Completed"),
			dbus.FieldSender:      dbus.MakeVariant(":1.1"),
			dbus.FieldDestination: dbus.MakeVariant(":1.42"),
			dbus.FieldSignature:   dbus.MakeVariant(dbus.SignatureOf(body...)),
		}, Body: body})
	}
	for {
		msg, err := dbus.DecodeMessage(r)
		if err != nil {
			return
		}
		if msg.Type != dbus.TypeMethodCall {
			continue
		}
		header := func(f dbus.HeaderField) string {
			if v, ok := msg.Headers[f]; ok {
				if s, ok := v.Value().(string); ok {
					return s
				}
			}
			return ""
		}
		dest, member := header(dbus.FieldDestination), header(dbus.FieldMember)
		if dest == "org.freedesktop.DBus" {
			if member == "Hello" {
				reply(msg, ":1.42")
			} else { // AddMatch, RemoveMatch
				reply(msg)
			}
			continue
		}
		if dest != "org.freedesktop.secrets" {
			continue
		}
		b.calls.Add(1)
		switch member {
		case "Get": // Properties.Get of Collections
			if b.mode == "bad-collections" {
				reply(msg, dbus.MakeVariant("not-a-list"))
			} else {
				reply(msg, dbus.MakeVariant([]dbus.ObjectPath{}))
			}
		case "OpenSession":
			reply(msg, dbus.MakeVariant(""), dbus.ObjectPath("/org/freedesktop/secrets/session/s1"))
		case "Unlock":
			reply(msg, []dbus.ObjectPath{}, dbus.ObjectPath("/org/freedesktop/secrets/prompt/p1"))
		case "CreateItem":
			reply(msg, dbus.ObjectPath("/"), dbus.ObjectPath("/org/freedesktop/secrets/prompt/c1"))
		case "SearchItems":
			if b.mode == "dismiss" {
				reply(msg, []dbus.ObjectPath{"/org/freedesktop/secrets/collection/login/1"})
			} else {
				reply(msg, []dbus.ObjectPath{})
			}
		case "Delete":
			reply(msg, dbus.ObjectPath("/org/freedesktop/secrets/prompt/d1"))
		case "Prompt":
			b.prompts.Add(1)
			reply(msg)
			switch b.mode {
			case "prompt-close":
				time.Sleep(200 * time.Millisecond)
				_ = c.Close() // the bus goes away while the prompt is up
				return
			case "dismiss": // KWallet's answer to a cancel
				if path, ok := msg.Headers[dbus.FieldPath].Value().(dbus.ObjectPath); ok {
					completed(path, true, dbus.MakeVariant([]dbus.ObjectPath{"/"}))
				}
			case "bad-completed": // a Completed of the wrong signature
				if path, ok := msg.Headers[dbus.FieldPath].Value().(dbus.ObjectPath); ok {
					completed(path, "dismissed", "/")
				}
			} // otherwise the Completed signal never follows
		default:
			reply(msg)
		}
	}
}

const fakeSecretServiceEnv = "BD_TEST_FAKE_SECRET_SERVICE"

// TestKeychainDismissedPromptsAreNotSuccess: go-keyring v0.2.9 reports a
// dismissed prompt as success. A save whose prompt is dismissed goes to the
// file store, and a removal whose prompt is dismissed is refused rather than
// reported done, against the real go-keyring and godbus stack.
func TestKeychainDismissedPromptsAreNotSuccess(t *testing.T) {
	if scenario := os.Getenv(fakeSecretServiceEnv); scenario != "" {
		fakeSecretServiceChild(t, scenario)
		return
	}
	for _, scenario := range []string{"dismiss-save", "dismiss-delete"} {
		t.Run(scenario, func(t *testing.T) {
			c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestKeychainDismissedPromptsAreNotSuccess$", "-test.v") //nolint:gosec // re-runs this test binary
			c.Env = append(os.Environ(), fakeSecretServiceEnv+"="+scenario)
			out, err := c.CombinedOutput()
			if err != nil {
				t.Fatalf("%s: %v\n%s", scenario, err, out)
			}
			assertNoCanary(t, "the child's output", string(out))
		})
	}
}

// TestKeychainLibraryPanicsFallBackToTheFileStore: go-keyring v0.2.9 panics
// on a Collections property of the wrong type, on a prompt's Completed
// signal of the wrong signature, and on a session bus that goes away while
// an unlock prompt is up, including one bd already stopped waiting for. Each is a failed keychain call: the login is saved in, read
// from and removed from the file store, with one note, and bd does not crash.
// One process per scenario: godbus keeps one session bus connection per
// process.
func TestKeychainLibraryPanicsFallBackToTheFileStore(t *testing.T) {
	if scenario := os.Getenv(fakeSecretServiceEnv); scenario != "" {
		fakeSecretServiceChild(t, scenario)
		return
	}
	for _, scenario := range []string{"bad-collections", "bad-completed", "prompt-close", "prompt-hang-then-close"} {
		t.Run(scenario, func(t *testing.T) {
			c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestKeychainLibraryPanicsFallBackToTheFileStore$", "-test.v") //nolint:gosec // re-runs this test binary
			c.Env = append(os.Environ(), fakeSecretServiceEnv+"="+scenario)
			out, err := c.CombinedOutput()
			if err != nil {
				t.Fatalf("%s: %v\n%s", scenario, err, out)
			}
			assertNoCanary(t, "the child's output", string(out))
		})
	}
}

func fakeSecretServiceChild(t *testing.T, scenario string) {
	keychainTimeout = 500 * time.Millisecond
	mode, wantNote := scenario, "the OS keychain failed"
	switch scenario {
	case "prompt-hang-then-close":
		mode, wantNote = "prompt-hang", "the OS keychain did not answer in time"
	case "dismiss-save":
		mode, wantNote = "dismiss", "the OS keychain did not confirm the save"
	case "dismiss-delete":
		mode = "dismiss"
	}
	bus := startFakeSecretService(t, mode)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", bus.addr)
	dir := filepath.Join(t.TempDir(), "bd", "secrets")
	var stderr bytes.Buffer
	l := &layeredStore{
		keychain: boundedStore{inner: keychainStore{}},
		file:     fileStore{dir: func() (string, error) { return dir, nil }},
		stderr:   &stderr,
	}
	if scenario == "dismiss-delete" {
		// A login saved in the keychain from another session, whose removal
		// prompt the user dismisses: the logout must not report it removed.
		err := l.Delete("svc", "acct")
		if err == nil || !strings.Contains(err.Error(), "the OS keychain did not confirm the removal") {
			t.Fatalf("Delete with a dismissed prompt = %v, want the refusal", err)
		}
		if bus.prompts.Load() == 0 {
			t.Fatal("the removal never reached a prompt")
		}
		return
	}
	if err := l.Set("svc", "acct", secretCanary); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if bus.calls.Load() == 0 || (mode != "bad-collections" && bus.prompts.Load() == 0) {
		t.Fatalf("the keychain call never reached the fake Secret Service (%d calls, %d prompts)", bus.calls.Load(), bus.prompts.Load())
	}
	if v, err := l.file.Get("svc", "acct"); err != nil || v != secretCanary {
		t.Fatalf("the login is not in the file store: %v", err)
	}
	if scenario == "prompt-hang-then-close" {
		// The call bd stopped waiting for is still parked on the prompt.
		// The bus going away (a desktop logout) makes it read a nil signal.
		bus.closeAll()
		deadline := time.Now().Add(10 * time.Second)
		for parkedOnPrompt() {
			if time.Now().After(deadline) {
				t.Fatal("the parked keychain call never ended")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	for i := 0; i < 3; i++ {
		if v, err := l.Get("svc", "acct"); err != nil || v != secretCanary {
			t.Fatalf("Get #%d = %v (value matches: %t)", i+1, err, v == secretCanary)
		}
	}
	if err := l.Delete("svc", "acct"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := l.Get("svc", "acct"); err == nil {
		t.Fatal("the login survived Delete")
	}
	note := stderr.String()
	if strings.Count(note, "Note:") != 1 || !strings.Contains(note, wantNote) || !strings.Contains(note, dir) {
		t.Fatalf("want one note naming %s and saying %q, got %q", dir, wantNote, note)
	}
	assertNoCanary(t, "the note", note)
	if errors.Is(l.failed, errSecretNotFound) || l.failed == nil {
		t.Fatalf("the keychain failure was not remembered: %v", l.failed)
	}
}

// parkedOnPrompt reports whether a goroutine still waits in go-keyring's
// prompt handling.
func parkedOnPrompt() bool {
	buf := make([]byte, 1<<22)
	return strings.Contains(string(buf[:runtime.Stack(buf, true)]), "(*SecretService).handlePrompt")
}
