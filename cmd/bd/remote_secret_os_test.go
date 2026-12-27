package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zalando/go-keyring"
)

// realKeychainEnv opts in to TestRealKeychainRoundTrip, which saves and
// removes test entries in the OS keychain of the user running it: on macOS
// the user's default keychain, on Windows the user's Credential Manager,
// elsewhere the Secret Service's default collection. CI sets it on its macOS
// and Windows runners; on macOS, scripts/ci/test-os-keychain.sh first makes a
// throwaway keychain the user's default, so CI never writes to a runner's
// login keychain.
const realKeychainEnv = "BD_TEST_REAL_KEYCHAIN"

// realKeychainLimit is the largest token the OS keychain takes for bd's key
// shapes (a 72-byte service and a 26-byte account handle), or 0 for none:
// on macOS go-keyring writes one `security -i` line of at most 4095 bytes,
// holding the token base64-encoded; the Windows Credential Manager holds at
// most 2560 bytes.
var realKeychainLimit = map[string]int{"darwin": 2955, "windows": 2560}

// TestRealKeychainRoundTrip: bd's keychain store saves, reads, replaces and
// removes a login in the real OS keychain (see realKeychainEnv for which),
// under a service name no one else uses, and maps a missing login to
// errSecretNotFound. The largest token the keychain takes is kept there; one
// byte more is refused as too large, and bd keeps it in its file store with
// a note that says so. Every entry is removed at the end. It runs only when
// BD_TEST_REAL_KEYCHAIN=1, and alone in its process (go test -run
// '^TestRealKeychainRoundTrip$'): a test that installs go-keyring's mock
// leaves it in place for the rest of the process.
func TestRealKeychainRoundTrip(t *testing.T) {
	if os.Getenv(realKeychainEnv) != "1" {
		// The skip census classifies a skip that starts "set VAR=" as env-gated.
		t.Skipf("set %s=1 to run it: it saves and removes test entries in your OS keychain (on macOS, your default keychain)", realKeychainEnv)
	}
	if runtime.GOOS == "darwin" {
		// security(1) finds the user's keychain search list and default
		// keychain under HOME (~/Library/Preferences/com.apple.security.plist),
		// and TestMain points HOME at the suite's empty home. Under it a
		// lookup finds nothing at once, and a save, with no default keychain,
		// waits on a dialog no one answers. So the round trip runs with the
		// caller's HOME, set here before the cleanups below are registered:
		// cleanups run last-registered first, so the removals run while HOME
		// is still the caller's, and find the entries they remove.
		switch suiteHome := os.Getenv("HOME"); {
		case callerHome == "":
			t.Fatal("HOME was empty when the test binary started; security(1) needs the user's home to find their keychains")
		case callerHome == suiteHome:
			t.Fatalf("HOME is still the suite's own home %s, not the one the test binary started with", suiteHome)
		}
		t.Setenv("HOME", callerHome)
		logMacOSKeychains(t)
	}
	// A cold keychain on a CI runner can be slow to answer; the bound is not
	// what this test checks.
	prev := keychainTimeout
	keychainTimeout = 20 * time.Second
	t.Cleanup(func() { keychainTimeout = prev })

	service := keyringService("https://bd-real-keychain-test.invalid/" + rand.Text())
	login, fits, tooLarge := rand.Text(), rand.Text(), rand.Text()
	if len(service) != 72 || len(login) != 26 {
		t.Fatalf("bd's key shapes changed (service %d bytes, account %d): recompute realKeychainLimit", len(service), len(login))
	}
	k := boundedStore{inner: keychainStore{}}
	t.Cleanup(func() {
		for _, account := range []string{login, fits, tooLarge} {
			if err := k.Delete(service, account); err != nil && !errors.Is(err, errSecretNotFound) {
				t.Errorf("cleanup of %s/%s: %v", service, account, err)
			}
		}
	})

	if _, err := k.Get(service, login); !errors.Is(err, errSecretNotFound) {
		t.Fatalf("Get before Set = %v, want errSecretNotFound", err)
	}
	for _, value := range []string{secretCanary, secretCanary + "-replaced"} {
		if err := k.Set(service, login, value); err != nil {
			t.Fatalf("Set: %v", err)
		}
		if got, err := k.Get(service, login); err != nil || got != value {
			t.Fatalf("Get after Set = %v (value matches: %t)", err, got == value)
		}
	}
	if err := k.Delete(service, login); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := k.Get(service, login); !errors.Is(err, errSecretNotFound) {
		t.Fatalf("Get after Delete = %v, want errSecretNotFound", err)
	}
	if err := k.Delete(service, login); !errors.Is(err, errSecretNotFound) {
		t.Fatalf("Delete of a removed login = %v, want errSecretNotFound", err)
	}

	limit := realKeychainLimit[runtime.GOOS]
	if limit == 0 {
		t.Logf("the keychain on %s has no size limit to check", runtime.GOOS)
		return
	}
	token := func(n int) string { return secretCanary + strings.Repeat("x", n-len(secretCanary)) }
	files := filepath.Join(t.TempDir(), "secrets")
	var notes bytes.Buffer
	l := &layeredStore{keychain: k, file: fileStore{dir: func() (string, error) { return files, nil }}, stderr: &notes}
	if where, err := l.Save(service, fits, token(limit)); err != nil || where != inKeychain {
		t.Fatalf("a %d-byte token was kept in %q (%v), want the keychain", limit, where, err)
	}
	if got, err := k.Get(service, fits); err != nil || got != token(limit) {
		t.Fatalf("Get of the %d-byte token = %v (value matches: %t)", limit, err, got == token(limit))
	}
	if err := k.Set(service, tooLarge, token(limit+1)); !errors.Is(err, keyring.ErrSetDataTooBig) {
		t.Fatalf("Set of a %d-byte token = %v, want keyring.ErrSetDataTooBig", limit+1, err)
	}
	if where, err := l.Save(service, tooLarge, token(limit+1)); err != nil || where != inFileStore {
		t.Fatalf("a %d-byte token was kept in %q (%v), want the file store", limit+1, where, err)
	}
	if note := notes.String(); !strings.Contains(note, "the token is too large for the OS keychain") || !strings.Contains(note, files) {
		t.Fatalf("note = %q, want it to say the token is too large and name %s", note, files)
	}
	assertNoCanary(t, "the note", notes.String())
	for _, saved := range []struct{ account, where string }{{fits, inKeychain}, {tooLarge, inFileStore}} {
		if got, err := l.Load(saved.where, service, saved.account); err != nil || !strings.HasPrefix(got, secretCanary) {
			t.Fatalf("Load from the %s = %v", saved.where, err)
		}
		if err := l.Delete(service, saved.account); err != nil {
			t.Fatalf("Delete from the %s: %v", saved.where, err)
		}
		if _, err := l.Get(service, saved.account); !errors.Is(err, errSecretNotFound) {
			t.Fatalf("Get after Delete from the %s = %v, want errSecretNotFound", saved.where, err)
		}
	}
}

// logMacOSKeychains logs the keychains security(1) uses for the round trip:
// the user's default keychain and the first entry of the user's search list,
// so a failure shows which keychain the round trip saw.
func logMacOSKeychains(t *testing.T) {
	t.Helper()
	for _, args := range [][]string{{"default-keychain", "-d", "user"}, {"list-keychains", "-d", "user"}} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		out, err := exec.CommandContext(ctx, "/usr/bin/security", args...).CombinedOutput() //nolint:gosec // security(1) with fixed arguments
		cancel()
		first, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
		t.Logf("security %s: %s (error: %v)", args[0], strings.TrimSpace(first), err)
	}
}
