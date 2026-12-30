package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/steveyegge/beads/internal/httpclient"
)

// hangingStore never answers: a keychain waiting on an unlock prompt in a
// session with no one to answer it.
type hangingStore struct{ release chan struct{} }

func (h hangingStore) Get(string, string) (string, error) { <-h.release; return "", errSecretNotFound }
func (h hangingStore) Set(string, string, string) error   { <-h.release; return nil }
func (h hangingStore) Delete(string, string) error        { <-h.release; return nil }

// failingStore is a keychain that refuses every call, as a session with no
// D-Bus Secret Service or no Credential Manager does.
type failingStore struct{ err error }

func (f failingStore) Get(string, string) (string, error) { return "", f.err }
func (f failingStore) Set(string, string, string) error   { return f.err }
func (f failingStore) Delete(string, string) error        { return f.err }

// mapStore is a working keychain.
type mapStore struct {
	mu sync.Mutex
	m  map[string]string
}

func newMapStore() *mapStore { return &mapStore{m: map[string]string{}} }

func (s *mapStore) Get(service, account string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[service+"/"+account]
	if !ok {
		return "", errSecretNotFound
	}
	return v, nil
}

func (s *mapStore) Set(service, account, secret string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[service+"/"+account] = secret
	return nil
}

func (s *mapStore) Delete(service, account string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[service+"/"+account]; !ok {
		return errSecretNotFound
	}
	delete(s.m, service+"/"+account)
	return nil
}

func shortKeychainTimeout(t *testing.T) {
	t.Helper()
	prev := keychainTimeout
	keychainTimeout = 50 * time.Millisecond
	t.Cleanup(func() { keychainTimeout = prev })
}

func testLayered(t *testing.T, keychain secretStore) (*layeredStore, string, *bytes.Buffer) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "bd", "secrets")
	var stderr bytes.Buffer
	return &layeredStore{
		keychain: boundedStore{inner: keychain},
		file:     fileStore{dir: func() (string, error) { return dir, nil }},
		stderr:   &stderr,
	}, dir, &stderr
}

const secretCanary = "canary-secret-7d1f"

func assertNoCanary(t *testing.T, what string, s string) {
	t.Helper()
	if strings.Contains(s, secretCanary) {
		t.Fatalf("%s carries the secret: %q", what, s)
	}
}

// TestBoundedStoreAnswersWhenTheKeychainHangs: a keychain call that never
// answers returns errKeychainTimeout within keychainTimeout; it never hangs bd.
func TestBoundedStoreAnswersWhenTheKeychainHangs(t *testing.T) {
	shortKeychainTimeout(t)
	h := hangingStore{release: make(chan struct{})}
	t.Cleanup(func() { close(h.release) })
	b := boundedStore{inner: h}
	for name, call := range map[string]func() error{
		"get":    func() error { _, err := b.Get("svc", "acct"); return err },
		"set":    func() error { return b.Set("svc", "acct", secretCanary) },
		"delete": func() error { return b.Delete("svc", "acct") },
	} {
		start := time.Now()
		err := call()
		if !errors.Is(err, errKeychainTimeout) {
			t.Fatalf("%s = %v, want errKeychainTimeout", name, err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("%s took %s; the bound is %s", name, d, keychainTimeout)
		}
	}
}

// TestLayeredStoreFallsBackToTheFileStore: with no keychain (refusing or not
// answering), a login is saved in, read from and removed from owner-only
// files, without a hang, and a note names the directory once.
func TestLayeredStoreFallsBackToTheFileStore(t *testing.T) {
	shortKeychainTimeout(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	for name, keychain := range map[string]secretStore{
		"unsupported platform": failingStore{err: keyring.ErrUnsupportedPlatform},
		"no secret service":    failingStore{err: errors.New("org.freedesktop.DBus.Error.ServiceUnknown")},
		"hung keychain":        hangingStore{release: release},
	} {
		t.Run(name, func(t *testing.T) {
			l, dir, stderr := testLayered(t, keychain)
			start := time.Now()
			if err := l.Set("svc", "acct", secretCanary); err != nil {
				t.Fatalf("Set: %v", err)
			}
			got, err := l.Get("svc", "acct")
			if err != nil || got != secretCanary {
				t.Fatalf("Get = %q, %v", got, err)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Fatalf("fallback took %s", d)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 {
				t.Fatalf("file store holds %d entries (%v), want 1", len(entries), err)
			}
			if n := entries[0].Name(); strings.Contains(n, "svc") || strings.Contains(n, "acct") || len(n) != 64 {
				t.Fatalf("file name %q reveals the key or is not a SHA-256", n)
			}
			if runtime.GOOS != "windows" {
				info, _ := os.Stat(filepath.Join(dir, entries[0].Name()))
				if perm := info.Mode().Perm(); perm != 0o600 {
					t.Fatalf("file mode %v, want 0600", perm)
				}
				dinfo, _ := os.Stat(dir)
				if perm := dinfo.Mode().Perm(); perm != 0o700 {
					t.Fatalf("directory mode %v, want 0700", perm)
				}
			}
			if strings.Count(stderr.String(), "Note:") != 1 || !strings.Contains(stderr.String(), dir) {
				t.Fatalf("want one note naming %s, got %q", dir, stderr.String())
			}
			assertNoCanary(t, "the note", stderr.String())
			if err := l.Delete("svc", "acct"); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			if _, err := l.Get("svc", "acct"); !errors.Is(err, errSecretNotFound) && !strings.Contains(err.Error(), "holds no saved login") {
				t.Fatalf("Get after Delete = %v", err)
			}
		})
	}
}

// TestLayeredStorePrefersTheKeychain: a working keychain holds the login, the
// file store stays empty, and a copy an earlier fallback left on disk is
// removed when the keychain takes the login.
func TestLayeredStorePrefersTheKeychain(t *testing.T) {
	keychain := newMapStore()
	l, dir, stderr := testLayered(t, keychain)
	if err := l.file.Set("svc", "acct", "stale-"+secretCanary); err != nil {
		t.Fatal(err)
	}
	if err := l.Set("svc", "acct", secretCanary); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if v, _ := keychain.Get("svc", "acct"); v != secretCanary {
		t.Fatal("the keychain does not hold the login")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("the file store still holds %d entries", len(entries))
	}
	if got, err := l.Get("svc", "acct"); err != nil || got != secretCanary {
		t.Fatalf("Get = %q, %v", got, err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("a working keychain printed %q", stderr.String())
	}
}

// TestLayeredDeleteFailsClosed: a logout that cannot reach the keychain, with
// no copy in the file store, refuses rather than reporting a removal it could
// not make; one whose copy was in the file store succeeds.
func TestLayeredDeleteFailsClosed(t *testing.T) {
	l, _, _ := testLayered(t, failingStore{err: errors.New("no keychain")})
	err := l.Delete("svc", "acct")
	if err == nil || !strings.Contains(err.Error(), "run bd remote logout where it is available") {
		t.Fatalf("Delete with an unreachable keychain and no file copy = %v", err)
	}
	if err := l.file.Set("svc", "acct", secretCanary); err != nil {
		t.Fatal(err)
	}
	if err := l.Delete("svc", "acct"); err != nil {
		t.Fatalf("Delete with the file copy = %v", err)
	}
}

// TestFileStoreRefusesAFileOthersCanRead: a saved login readable by group or
// other is not trusted.
func TestFileStoreRefusesAFileOthersCanRead(t *testing.T) {
	if !ownerChecked {
		t.Skip("owner and mode bits are checked on unix only")
	}
	dir := filepath.Join(t.TempDir(), "secrets")
	f := fileStore{dir: func() (string, error) { return dir, nil }}
	if err := f.Set("svc", "acct", secretCanary); err != nil {
		t.Fatal(err)
	}
	p, _ := f.path("svc", "acct")
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := f.Get("svc", "acct")
	if err == nil {
		t.Fatal("a group- and world-readable saved login was read")
	}
	assertNoCanary(t, "the refusal", err.Error())
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.Set("svc", "other", secretCanary); err == nil {
		t.Fatal("a login was written into a directory others can read")
	}
}

// TestKeychainStoreThroughGoKeyring: the go-keyring adapter round-trips with
// its mock, maps a missing entry to errSecretNotFound, and a keychain the
// mock makes fail sends the layered store to the file store.
func TestKeychainStoreThroughGoKeyring(t *testing.T) {
	// Where the keychain is the Secret Service, bd asks it only when a
	// session bus is configured (keychainReachable); the mock needs none.
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent-bd-test-bus")
	keyring.MockInit()
	// The mock is process-wide: put the platform's own keychain back after.
	t.Cleanup(keyring.MockRestore)
	k := keychainStore{}
	if err := k.Set("svc", "acct", secretCanary); err != nil {
		t.Fatal(err)
	}
	if v, err := k.Get("svc", "acct"); err != nil || v != secretCanary {
		t.Fatalf("Get = %q, %v", v, err)
	}
	if err := k.Delete("svc", "acct"); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Get("svc", "acct"); !errors.Is(err, errSecretNotFound) {
		t.Fatalf("Get of a deleted entry = %v", err)
	}
	keyring.MockInitWithError(errors.New("private-canary keychain failure"))
	l, _, stderr := testLayered(t, keychainStore{})
	if err := l.Set("svc", "acct", secretCanary); err != nil {
		t.Fatalf("Set with a failing keychain: %v", err)
	}
	if strings.Contains(stderr.String(), "private-canary") {
		t.Fatalf("the note echoes the keychain's own error: %q", stderr.String())
	}
}

// gateStore is a keychain whose calls never answer until release is closed,
// counting how often it was asked.
type gateStore struct {
	release chan struct{}
	asked   atomic.Int32
}

func (g *gateStore) Get(string, string) (string, error) {
	g.asked.Add(1)
	<-g.release
	return "", errSecretNotFound
}

func (g *gateStore) Set(string, string, string) error {
	g.asked.Add(1)
	<-g.release
	return nil
}

func (g *gateStore) Delete(string, string) error {
	g.asked.Add(1)
	<-g.release
	return nil
}

// blockedInGate counts goroutines still waiting in a gateStore call.
func blockedInGate() int {
	buf := make([]byte, 1<<22)
	return strings.Count(string(buf[:runtime.Stack(buf, true)]), "(*gateStore).")
}

// countingStore counts the reads that reach the vault behind it.
type countingStore struct {
	bearerVault
	gets atomic.Int32
}

func (c *countingStore) Load(where, service, account string) (string, error) {
	c.gets.Add(1)
	return c.bearerVault.Load(where, service, account)
}

// TestHungKeychainCostsOneTimeoutPerProcess: with a keychain that never
// answers, many reads of a login kept in the file store, directly or through
// the HTTP bearer provider, cost at most one keychainTimeout and leave at most
// one keychain call blocked: the store remembers the keychain's first failure,
// and a provider reads its bearer once. Reads print no note.
func TestHungKeychainCostsOneTimeoutPerProcess(t *testing.T) {
	prev := keychainTimeout
	keychainTimeout = 300 * time.Millisecond
	t.Cleanup(func() { keychainTimeout = prev })
	before := blockedInGate()

	gate := &gateStore{release: make(chan struct{})}
	t.Cleanup(func() { close(gate.release) })
	l, _, stderr := testLayered(t, gate)
	if err := l.file.Set("svc", "acct", secretCanary); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for i := 0; i < 8; i++ {
		if v, err := l.Get("svc", "acct"); err != nil || v != secretCanary {
			t.Fatalf("Get #%d = %q, %v", i+1, v, err)
		}
	}
	if d := time.Since(start); d >= 2*keychainTimeout {
		t.Fatalf("8 reads took %s; a keychain that does not answer must cost at most one %s", d, keychainTimeout)
	}
	if n := gate.asked.Load(); n != 1 {
		t.Fatalf("the keychain was asked %d times, want once", n)
	}
	if grown := blockedInGate() - before; grown > 1 {
		t.Fatalf("%d keychain calls are left blocked, want at most 1", grown)
	}
	if stderr.Len() != 0 {
		t.Fatalf("a read printed %q; only saving or removing a login notes the file store", stderr.String())
	}
	// Delete keeps failing closed on the remembered failure: with no copy in
	// the file store it cannot tell the login is gone.
	if err := l.Delete("svc", "other"); err == nil || !strings.Contains(err.Error(), "did not answer in time") {
		t.Fatalf("Delete after a remembered keychain failure, no file copy = %v", err)
	}
	if n := gate.asked.Load(); n != 1 {
		t.Fatalf("Delete asked the keychain again (%d calls)", n)
	}

	// The same through httpclient's bearer provider, with a URL-default
	// login whose bearer is in the file store.
	home := t.TempDir()
	isolateUserConfigDirs(t, home)
	prior := selectedLogin.Swap(nil)
	t.Cleanup(func() { selectedLogin.Store(prior) })
	providerGate := &gateStore{release: make(chan struct{})}
	t.Cleanup(func() { close(providerGate.release) })
	layered, _, providerStderr := testLayered(t, providerGate)
	counted := &countingStore{bearerVault: layered}
	prevSecrets := remoteSecrets
	remoteSecrets = counted
	t.Cleanup(func() { remoteSecrets = prevSecrets })
	base, err := url.Parse("https://example.org/team")
	if err != nil {
		t.Fatal(err)
	}
	scope, err := httpclient.LoginScope(base)
	if err != nil {
		t.Fatal(err)
	}
	file, err := loginFile()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	book := loginBook{Version: 1, Scopes: map[string]*remoteLogins{scope: {Default: "acct", Accounts: map[string]remoteAccount{"acct": {}}}}}
	if err := book.save(file); err != nil {
		t.Fatal(err)
	}
	if err := layered.file.Set(keyringService(scope), "acct", secretCanary); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	for p := 0; p < 2; p++ {
		provider := httpclient.NewBearerProvider(base)
		for i := 0; i < 4; i++ {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.org/team/issues", nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := provider.Authorize(t.Context(), req); err != nil || req.Header.Get("Authorization") != "Bearer "+secretCanary {
				t.Fatalf("Authorize = %v (header set: %t)", err, req.Header.Get("Authorization") != "")
			}
		}
	}
	if d := time.Since(start); d >= 2*keychainTimeout {
		t.Fatalf("8 requests on 2 connections took %s; want at most one %s", d, keychainTimeout)
	}
	if n := counted.gets.Load(); n != 2 {
		t.Fatalf("the bearer was read %d times for 2 connections, want once per connection", n)
	}
	if n := providerGate.asked.Load(); n != 1 {
		t.Fatalf("the keychain was asked %d times by 2 connections, want once", n)
	}
	if grown := blockedInGate() - before; grown > 2 {
		t.Fatalf("%d keychain calls are left blocked, want one per store", grown)
	}
	if providerStderr.Len() != 0 {
		t.Fatalf("requests printed %q", providerStderr.String())
	}
}

// sizedStore is a working keychain that refuses values over max bytes, as
// macOS (security -i's line limit) and Windows (2560-byte blobs) do.
type sizedStore struct {
	*mapStore
	max int
}

func (s sizedStore) Set(service, account, secret string) error {
	if len(secret) > s.max {
		return keyring.ErrSetDataTooBig
	}
	return s.mapStore.Set(service, account, secret)
}

// TestTokenTooLargeForTheKeychain: a token the keychain cannot hold goes to
// the file store with a note saying the token is too large (not that the
// keychain is unavailable), and the keychain still takes other logins.
func TestTokenTooLargeForTheKeychain(t *testing.T) {
	keychain := sizedStore{mapStore: newMapStore(), max: 32}
	l, dir, stderr := testLayered(t, keychain)
	big := secretCanary + strings.Repeat("x", 64)
	if err := l.Set("svc", "big", big); err != nil {
		t.Fatalf("Set of a token too large for the keychain: %v", err)
	}
	if got, err := l.Get("svc", "big"); err != nil || got != big {
		t.Fatalf("Get = %v (value matches: %t)", err, got == big)
	}
	note := stderr.String()
	if !strings.Contains(note, "the token is too large for the OS keychain") || !strings.Contains(note, dir) || strings.Contains(note, "unavailable") {
		t.Fatalf("note = %q, want it to say the token is too large and name %s", note, dir)
	}
	assertNoCanary(t, "the note", note)
	if err := l.Set("svc", "small", "small-token"); err != nil {
		t.Fatal(err)
	}
	if v, err := keychain.Get("svc", "small"); err != nil || v != "small-token" {
		t.Fatalf("after a too-large token the keychain no longer takes logins: %q, %v", v, err)
	}
}

// dismissingStore is a keychain whose prompts the user dismisses, as
// go-keyring v0.2.9 reports them: Set and Delete return success while nothing
// is stored or removed.
type dismissingStore struct{ *mapStore }

func (dismissingStore) Set(string, string, string) error { return nil }
func (dismissingStore) Delete(string, string) error      { return nil }

// TestLayeredStoreConfirmsKeychainChanges: a keychain save counts only when a
// read returns the value, so a dismissed save goes to the file store; a
// keychain removal counts only when a read finds nothing, so a dismissed
// removal of a login the keychain holds is refused, not reported done, even
// when the file store held a copy too (it is removed). A failure an earlier
// call left behind does not make a file-store login's removal refuse.
func TestLayeredStoreConfirmsKeychainChanges(t *testing.T) {
	keychain := dismissingStore{mapStore: newMapStore()}
	l, _, stderr := testLayered(t, keychain)
	if err := l.Set("svc", "acct", secretCanary); err != nil {
		t.Fatalf("Set with a dismissed keychain save: %v", err)
	}
	if v, err := l.file.Get("svc", "acct"); err != nil || v != secretCanary {
		t.Fatalf("the login was not kept in the file store: %v", err)
	}
	if note := stderr.String(); !strings.Contains(note, "the OS keychain did not confirm the save") {
		t.Fatalf("note = %q", note)
	}
	assertNoCanary(t, "the note", stderr.String())

	other, _, _ := testLayered(t, keychain)
	if err := keychain.mapStore.Set("svc", "kept", secretCanary); err != nil {
		t.Fatal(err)
	}
	err := other.Delete("svc", "kept")
	if err == nil || !strings.Contains(err.Error(), "the OS keychain did not confirm the removal") {
		t.Fatalf("Delete with a dismissed keychain removal = %v, want the refusal", err)
	}
	assertNoCanary(t, "the refusal", err.Error())

	// The keychain holds the login and the file store a copy: the dismissed
	// removal is still refused, and the file copy is gone.
	both, _, bothStderr := testLayered(t, keychain)
	if err := keychain.mapStore.Set("svc", "both", secretCanary); err != nil {
		t.Fatal(err)
	}
	if err := both.file.Set("svc", "both", secretCanary); err != nil {
		t.Fatal(err)
	}
	err = both.Delete("svc", "both")
	if err == nil || !strings.Contains(err.Error(), "the OS keychain did not confirm the removal") {
		t.Fatalf("Delete with a dismissed keychain removal and a file copy = %v, want the refusal", err)
	}
	if v, _ := keychain.mapStore.Get("svc", "both"); v != secretCanary {
		t.Fatal("the keychain copy is gone; the test's keychain lost it")
	}
	if _, ferr := both.file.Get("svc", "both"); !errors.Is(ferr, errSecretNotFound) {
		t.Fatalf("the file copy survived the refused removal: %v", ferr)
	}
	if bothStderr.Len() != 0 {
		t.Fatalf("a refused removal printed the fallback note %q", bothStderr.String())
	}

	// After that refusal the keychain is not asked again in this command. A
	// login kept in the file store is then removed with the note, and one
	// with no file copy is refused, neither for the earlier login's reason.
	if err := both.file.Set("svc", "file-login", secretCanary); err != nil {
		t.Fatal(err)
	}
	if err := both.Delete("svc", "file-login"); err != nil {
		t.Fatalf("Delete of a file-store login after an earlier refusal = %v", err)
	}
	if note := bothStderr.String(); !strings.Contains(note, "did not ask the OS keychain again") || strings.Contains(note, "did not confirm the removal") {
		t.Fatalf("note = %q, want it to say the keychain was not asked again", note)
	}
	err = both.Delete("svc", "keychain-login")
	if err == nil || !strings.Contains(err.Error(), "did not ask the OS keychain again") {
		t.Fatalf("Delete with no file copy after an earlier refusal = %v, want the not-asked refusal", err)
	}
}

// TestFileStoreLoginsNeverAskTheKeychain: publish records where the bearer
// was kept, and a later command reads a login kept in the file store without
// asking the keychain, so a keychain that would wait on an unlock dialog
// costs it nothing; a login kept in the keychain still reads it.
func TestFileStoreLoginsNeverAskTheKeychain(t *testing.T) {
	const scope = "https://example.org:443/team"
	dir := filepath.Join(t.TempDir(), "secrets")
	files := fileStore{dir: func() (string, error) { return dir, nil }}
	prevSecrets := remoteSecrets
	t.Cleanup(func() { remoteSecrets = prevSecrets })

	// A login while the keychain is locked and its dialog unanswered.
	remoteSecrets = &layeredStore{keychain: failingStore{err: errKeychainTimeout}, file: files, stderr: io.Discard}
	row := &remoteLogins{Accounts: map[string]remoteAccount{}}
	staged := stagedLogin{scope: scope, account: "acct", token: secretCanary}
	if err := staged.publish(row, func() error { return nil }, nil); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if got := row.Accounts["acct"].Store; got != inFileStore {
		t.Fatalf("the login book records Store %q, want %q", got, inFileStore)
	}

	// A later command, whose keychain would hang on that dialog.
	gate := &gateStore{release: make(chan struct{})}
	t.Cleanup(func() { close(gate.release) })
	remoteSecrets = &layeredStore{keychain: boundedStore{inner: gate}, file: files, stderr: io.Discard}
	start := time.Now()
	if got, err := row.Accounts["acct"].token(scope, "acct"); err != nil || got != secretCanary {
		t.Fatalf("token = %v (value matches: %t)", err, got == secretCanary)
	}
	if n := gate.asked.Load(); n != 0 {
		t.Fatalf("reading a file-store login asked the keychain %d times", n)
	}
	if d := time.Since(start); d >= keychainTimeout {
		t.Fatalf("reading a file-store login took %s", d)
	}

	// A login saved while the keychain works is recorded there and read there.
	keychain := newMapStore()
	remoteSecrets = &layeredStore{keychain: keychain, file: files, stderr: io.Discard}
	staged.account = "kept"
	if err := staged.publish(row, func() error { return nil }, nil); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if got := row.Accounts["kept"].Store; got != inKeychain {
		t.Fatalf("the login book records Store %q, want %q", got, inKeychain)
	}
	if v, err := keychain.Get(keyringService(scope), "kept"); err != nil || v != secretCanary {
		t.Fatal("the keychain does not hold the login")
	}
	if got, err := row.Accounts["kept"].token(scope, "kept"); err != nil || got != secretCanary {
		t.Fatalf("token of a keychain login = %v", err)
	}
}

// slowWriteStore is a keychain that answers a save or removal just inside
// keychainTimeout, and never answers a read until release is closed.
type slowWriteStore struct {
	release chan struct{}
	write   time.Duration
}

func (s slowWriteStore) Get(string, string) (string, error) {
	<-s.release
	return "", errSecretNotFound
}
func (s slowWriteStore) Set(string, string, string) error { time.Sleep(s.write); return nil }
func (s slowWriteStore) Delete(string, string) error      { time.Sleep(s.write); return nil }

// TestKeychainSaveAndRemovalWaitOneTimeout: a save or removal and its read
// back share one keychainTimeout, so the documented bound holds for each of
// them: a write that answers just inside the timeout, then a read back that
// never answers, cost about one timeout, not two.
func TestKeychainSaveAndRemovalWaitOneTimeout(t *testing.T) {
	prev := keychainTimeout
	keychainTimeout = time.Second
	t.Cleanup(func() { keychainTimeout = prev })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	keychain := slowWriteStore{release: release, write: 800 * time.Millisecond}
	bound := keychainTimeout + keychainTimeout/2

	l, _, stderr := testLayered(t, keychain)
	start := time.Now()
	where, err := l.Save("svc", "acct", secretCanary)
	if d := time.Since(start); err != nil || where != inFileStore || d >= bound {
		t.Fatalf("Save = %q, %v after %s; want the file store within about one %s", where, err, d, keychainTimeout)
	}
	if note := stderr.String(); !strings.Contains(note, "the OS keychain did not answer in time") {
		t.Fatalf("note = %q", note)
	}

	other, _, _ := testLayered(t, keychain)
	if err := other.file.Set("svc", "acct", secretCanary); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if err := other.Delete("svc", "acct"); err != nil {
		t.Fatalf("Delete with a file copy = %v", err)
	}
	if d := time.Since(start); d >= bound {
		t.Fatalf("Delete took %s; want about one %s", d, keychainTimeout)
	}
}
