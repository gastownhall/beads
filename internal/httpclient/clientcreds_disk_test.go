package httpclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/lockfile"
	"github.com/steveyegge/beads/internal/testutil/bazeltest"
)

// The client_credentials disk cache (clientcreds_disk.go). Each test's
// credentials file sits in its own temporary directory, which is the private
// dir: the cache is <dir>/auth/cc.

func ccDiskDir(f *ccFixture) string { return filepath.Join(filepath.Dir(f.path), "auth", "cc") }

// ccEntries lists the entry files under f's cache.
func ccEntries(t *testing.T, f *ccFixture) []string {
	t.Helper()
	des, err := os.ReadDir(ccDiskDir(f))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []string
	for _, de := range des {
		if ccEntryName.MatchString(de.Name()) {
			out = append(out, de.Name())
		}
	}
	return out
}

func readCCEntry(t *testing.T, path string) ccEntry {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var e ccEntry
	if err := json.Unmarshal(b, &e); err != nil {
		t.Fatal(err)
	}
	return e
}

// newProcess forgets everything this test process cached in memory, as a
// new bd process would start: only the disk is shared.
func newProcess(t *testing.T) { resetClientCredentialsCache(t) }

func mustAuthorize(t *testing.T, f *ccFixture) string {
	t.Helper()
	got, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/")
	if err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	return got
}

// A second process reuses the first one's token from disk, and the entry
// holds what the spec lists.
func TestClientCredentialsDiskCacheIsSharedAcrossProcesses(t *testing.T) {
	f := newCCFixture(t, nil)
	first := mustAuthorize(t, f)
	newProcess(t)
	if got := mustAuthorize(t, f); got != first {
		t.Fatalf("second process sent %q, want the cached %q", redact(got), redact(first))
	}
	if n := f.as.mints.Load(); n != 1 {
		t.Fatalf("mints = %d, want 1", n)
	}
	names := ccEntries(t, f)
	if len(names) != 1 {
		t.Fatalf("entries = %v, want one", names)
	}
	e := readCCEntry(t, filepath.Join(ccDiskDir(f), names[0]))
	if "Bearer "+e.AccessToken != first || e.ExpiresIn != 3600 || e.ClientID != ccClientID ||
		e.TokenEndpoint != f.as.endpoint() || e.Scope != "beads:read beads:write" || len(e.SecretHMAC) != 64 ||
		!e.ExpiresAt.Equal(e.IssuedAt.Add(time.Hour)) {
		t.Errorf("entry = %+v", e)
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{filepath.Dir(ccDiskDir(f)), ccDiskDir(f)} {
			if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o700 {
				t.Errorf("%s: mode %v (%v), want 0700", p, fi.Mode().Perm(), err)
			}
		}
		for _, n := range []string{names[0], "hmac.key"} {
			if fi, err := os.Stat(filepath.Join(ccDiskDir(f), n)); err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("%s: mode %v (%v), want 0600", n, fi.Mode().Perm(), err)
			}
		}
	}
}

const ccDiskChildEnv = "BD_TEST_CC_DISK_CHILD"

// Eight bd processes started together against a cold cache mint once: the
// first takes the entry's lock and mints, the rest wait, re-read and reuse.
func TestClientCredentialsDiskCacheEightProcessesMintOnce(t *testing.T) {
	if target := os.Getenv(ccDiskChildEnv); target != "" {
		ccDiskChild(t, target)
		return
	}
	f := newCCFixture(t, nil)
	// Set under the server's lock: the requests come from other processes,
	// so nothing else orders this write before the handler's read.
	f.as.mu.Lock()
	f.as.respond = func(int64, http.ResponseWriter, *http.Request) bool {
		time.Sleep(300 * time.Millisecond) // a slow endpoint widens the race
		return false
	}
	f.as.mu.Unlock()
	env := append(bazeltest.ShardFreeEnv(os.Environ()), ccDiskChildEnv+"="+f.data.srv.URL)
	const n = 8
	outs := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=^TestClientCredentialsDiskCacheEightProcessesMintOnce$", "-test.v")
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			outs[i], errs[i] = string(out), err
		}()
	}
	wg.Wait()
	var hashes []string
	for i := range n {
		noCanary(t, "a child's output", outs[i])
		if errs[i] != nil {
			t.Fatalf("child %d: %v\n%s", i, errs[i], outs[i])
		}
		_, rest, ok := strings.Cut(outs[i], "cc-disk-child token-sha256=")
		if !ok {
			t.Fatalf("child %d did not run:\n%s", i, outs[i])
		}
		hashes = append(hashes, strings.Fields(rest)[0])
	}
	if m := f.as.mints.Load(); m != 1 {
		t.Fatalf("eight cold processes minted %d times, want 1", m)
	}
	for _, h := range hashes[1:] {
		if h != hashes[0] {
			t.Fatalf("children sent different tokens: %v", hashes)
		}
	}
}

func ccDiskChild(t *testing.T, target string) {
	p := NewBearerProvider(mustParseURL(t, target))
	got, err := authorizeTo(t, p, target+"/")
	if err != nil {
		t.Fatalf("child Authorize: %v", err)
	}
	sum := sha256.Sum256([]byte(got))
	fmt.Printf("cc-disk-child token-sha256=%s\n", hex.EncodeToString(sum[:]))
}

// A holder that never lets go of the entry's lock delays a mint by at most
// ccDiskLockWait; then bd mints without the lock.
func TestClientCredentialsDiskLockTimeoutMintsAnyway(t *testing.T) {
	f := newCCFixture(t, nil)
	clock := fakeCCClock(t)
	mustAuthorize(t, f)
	clock.Add(int64(2 * time.Hour)) // the entry is now expired
	newProcess(t)
	prev := ccDiskLockWait
	ccDiskLockWait = 300 * time.Millisecond
	t.Cleanup(func() { ccDiskLockWait = prev })

	lock := holdCCLock(t, filepath.Join(ccDiskDir(f), ccLockFileName(ccEntries(t, f)[0])))
	defer ccUnlock(lock)
	start := time.Now()
	mustAuthorize(t, f)
	if waited := time.Since(start); waited < 300*time.Millisecond {
		t.Errorf("minted after %v, before the lock wait ran out", waited)
	}
	if m := f.as.mints.Load(); m != 2 {
		t.Fatalf("mints = %d, want 2 (one more, without the lock)", m)
	}
}

// holdCCLock takes path's lock through its own descriptor, as another
// process would.
func holdCCLock(t *testing.T, path string) *os.File {
	t.Helper()
	lf, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := lockfile.FlockExclusiveNonBlocking(lf); err != nil {
		t.Fatalf("lock %s: %v", path, err)
	}
	return lf
}

// A 401 invalidates the shared entry under its lock, only if it still holds
// the refused token, so the next process reads the new token rather than
// minting again.
func TestClientCredentialsDisk401InvalidatesTheSharedEntryUnderTheLock(t *testing.T) {
	f := newCCFixture(t, newDataServer(t, ccTokenPre+"1"))
	mustAuthorize(t, f)
	newProcess(t)
	if err := f.client(t).Do(context.Background(), listIssuesRequest(), &struct{}{}); err != nil {
		t.Fatalf("the 401 retry did not succeed: %v", err)
	}
	if m := f.as.mints.Load(); m != 2 {
		t.Fatalf("mints = %d, want 2", m)
	}
	name := ccEntries(t, f)[0]
	path := filepath.Join(ccDiskDir(f), name)
	if e := readCCEntry(t, path); e.AccessToken != ccTokenPre+"2" {
		t.Fatalf("the entry holds %s, want the re-minted token", secretState(e.AccessToken))
	}
	newProcess(t)
	if got := mustAuthorize(t, f); got != "Bearer "+ccTokenPre+"2" || f.as.mints.Load() != 2 {
		t.Fatalf("a third process sent %s after %d mints, want the shared re-mint", redact(got), f.as.mints.Load())
	}

	// A stale 401 for a token the entry no longer holds is a no-op.
	ccInvalidateIf(context.Background(), ccTokenPre+"1")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("a stale 401 deleted the entry: %v", err)
	}

	// The compare-and-invalidate waits for the entry's lock.
	lock := holdCCLock(t, filepath.Join(ccDiskDir(f), ccLockFileName(name)))
	done := make(chan struct{})
	go func() { ccInvalidateIf(context.Background(), ccTokenPre+"2"); close(done) }()
	select {
	case <-done:
		t.Fatal("the invalidation did not wait for the entry's lock")
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the entry went while another process held its lock: %v", err)
	}
	ccUnlock(lock)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the invalidation never finished")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the refused entry survived: %v", err)
	}
}

// writeCCEntryFile writes an entry for a foreign configuration that expired
// at exp, and returns its path.
func writeCCEntryFile(t *testing.T, dir, client string, issued time.Time, lifetime time.Duration) string {
	t.Helper()
	key := ccKey{endpoint: "https://as.example/token", clientID: client, secretMAC: strings.Repeat("a", 64)}
	e := ccEntry{AccessToken: "other-token-" + client, IssuedAt: issued, ExpiresIn: int64(lifetime / time.Second), ExpiresAt: issued.Add(lifetime),
		TokenEndpoint: key.endpoint, ClientID: client, SecretHMAC: key.secretMAC}
	b, _ := json.Marshal(e)
	path := filepath.Join(dir, ccEntryFileName(key))
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A writer deletes other entries that expired more than an hour ago, and
// only those; a busy entry is skipped and no .lock file is ever deleted.
func TestClientCredentialsDiskCleanup(t *testing.T) {
	f := newCCFixture(t, nil)
	clock := fakeCCClock(t)
	mustAuthorize(t, f) // creates the directory
	dir := ccDiskDir(f)
	clock.Add(int64(2 * time.Hour)) // own token expired: the next request writes
	now := ccNow()
	fresh := writeCCEntryFile(t, dir, "fresh", now.Add(-time.Minute), time.Hour)
	recent := writeCCEntryFile(t, dir, "recent", now.Add(-90*time.Minute), time.Hour) // expired 30 min ago
	old := writeCCEntryFile(t, dir, "old", now.Add(-3*time.Hour), time.Hour)          // expired 2 h ago
	busy := writeCCEntryFile(t, dir, "busy", now.Add(-3*time.Hour), time.Hour)
	oldLock := strings.TrimSuffix(old, ".json") + ".lock"
	lock := holdCCLock(t, strings.TrimSuffix(busy, ".json")+".lock")
	defer ccUnlock(lock)

	newProcess(t)
	mustAuthorize(t, f)
	if f.as.mints.Load() != 2 {
		t.Fatalf("mints = %d, want 2", f.as.mints.Load())
	}
	for _, p := range []string{fresh, recent, busy} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("cleanup deleted %s: %v", filepath.Base(p), err)
		}
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("an entry expired two hours ago survived: %v", err)
	}
	if _, err := os.Stat(oldLock); err != nil {
		t.Errorf("cleanup deleted a .lock file: %v", err)
	}
	locks, _ := filepath.Glob(filepath.Join(dir, "*.lock"))
	if len(locks) < 3 {
		t.Errorf("lock files = %v, want every one kept", locks)
	}
}

// token_cache = process writes nothing to disk.
func TestClientCredentialsTokenCacheProcessOptOut(t *testing.T) {
	f := newCCFixture(t, nil,
		"method = client_credentials",
		"token_endpoint = {endpoint}",
		"client_id = "+ccClientID,
		"client_secret_file = {secret_file}",
		"token_cache = process",
	)
	mustAuthorize(t, f)
	newProcess(t)
	mustAuthorize(t, f)
	if m := f.as.mints.Load(); m != 2 {
		t.Fatalf("mints = %d, want one per process", m)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(f.path), "auth")); !os.IsNotExist(err) {
		t.Fatalf("token_cache = process created auth/: %v", err)
	}
}

// Nothing on disk holds the client secret, and the token appears only in its
// 0600 entry.
func TestClientCredentialsDiskHoldsNoSecret(t *testing.T) {
	f := newCCFixture(t, newDataServer(t, ccTokenPre+"1"))
	mustAuthorize(t, f)
	if err := f.client(t).Do(context.Background(), listIssuesRequest(), &struct{}{}); err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(f.path)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		s := string(b)
		if strings.Contains(s, ccSecret) {
			t.Errorf("%s holds the client secret", path)
		}
		if strings.Contains(s, ccTokenPre) {
			fi, _ := os.Stat(path)
			if !ccEntryName.MatchString(d.Name()) || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
				t.Errorf("%s (mode %v) holds a token", path, fi.Mode().Perm())
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Logout deletes the section's entries whatever secret made them, and keeps
// another section's.
func TestClientCredentialsLogoutDeletesRotatedSecretEntries(t *testing.T) {
	f := newCCFixture(t, nil)
	mustAuthorize(t, f)
	rewriteSecret(t, f, "canary-rotated-secret\n", 0o600)
	newProcess(t)
	mustAuthorize(t, f)
	if n := len(ccEntries(t, f)); n != 2 {
		t.Fatalf("entries = %d, want one per secret", n)
	}
	other := writeCCEntryFile(t, ccDiskDir(f), "someone-else", ccNow(), time.Hour)
	sec, err := configfile.ReadCredentialsSection(mustParseURL(t, f.data.srv.URL).Hostname(), portOf(t, f.data.srv.URL))
	if err != nil || sec == nil {
		t.Fatalf("section: %v", err)
	}
	removed, err := clientCredentialsMethod{}.Logout(context.Background(), SectionRequest{Section: sec})
	if err != nil || removed != 2 {
		t.Fatalf("Logout = %d, %v; want 2 entries removed", removed, err)
	}
	if names := ccEntries(t, f); len(names) != 1 || filepath.Join(ccDiskDir(f), names[0]) != other {
		t.Fatalf("entries left = %v, want only the other section's", names)
	}
	mustAuthorize(t, f)
	if m := f.as.mints.Load(); m != 3 {
		t.Fatalf("mints = %d: logout kept the in-process token", m)
	}
}

func portOf(t *testing.T, raw string) int {
	t.Helper()
	var p int
	if _, err := fmt.Sscanf(mustParseURL(t, raw).Port(), "%d", &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// Concurrent first users of a private dir agree on one hmac.key.
func TestClientCredentialsHMACKeyCreationRace(t *testing.T) {
	dir := t.TempDir()
	const n = 16
	keys := make([][]byte, n)
	problems := make([]string, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			keys[i], problems[i] = ccLoadHMACKey(dir)
		}()
	}
	close(start)
	wg.Wait()
	for i := range n {
		if problems[i] != "" || len(keys[i]) != 32 || string(keys[i]) != string(keys[0]) {
			t.Fatalf("loader %d: %q, %d bytes, same=%v", i, problems[i], len(keys[i]), string(keys[i]) == string(keys[0]))
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, "hmac.key"))
	if err != nil || string(b) != string(keys[0]) {
		t.Fatalf("hmac.key on disk differs from the loaded key: %v", err)
	}
}

// hmac.key is published by a hard link, so it never exists short: a short or
// long key that is not seconds old is corruption, refused at once without
// waiting.
func TestClientCredentialsHMACKeyShortOrLongIsRefusedAtOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hmac.key")
	for _, tc := range []struct {
		content, want string
	}{
		{"", "shorter than 32 bytes"},
		{"short", "shorter than 32 bytes"},
		{strings.Repeat("k", 33), "longer than 32 bytes"},
	} {
		if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-time.Hour) // not a key still being written
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		key, problem := ccLoadHMACKey(dir)
		if key != nil || !strings.Contains(problem, tc.want) {
			t.Errorf("%d bytes: key %d bytes, problem %q; want %q", len(tc.content), len(key), problem, tc.want)
		}
		if el := time.Since(start); el > 100*time.Millisecond {
			t.Errorf("%d bytes: took %v, want no wait", len(tc.content), el)
		}
	}
}

// A short hmac.key written seconds ago may be a no-hard-link creator's
// still being written: it is re-read briefly, and the finished key used.
func TestClientCredentialsHMACKeyFreshShortKeyIsWaitedOn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hmac.key")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	want := []byte(strings.Repeat("k", 32))
	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = os.WriteFile(path, want, 0o600)
	}()
	key, problem := ccLoadHMACKey(dir)
	if problem != "" || string(key) != string(want) {
		t.Fatalf("got %d bytes, %q; want the creator's key", len(key), problem)
	}

	// One that never fills is reported after the brief wait.
	if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := ccHMACKeyRetries
	ccHMACKeyRetries = 2
	t.Cleanup(func() { ccHMACKeyRetries = prev })
	if _, problem := ccLoadHMACKey(dir); !strings.Contains(problem, "shorter than 32 bytes") {
		t.Fatalf("problem = %q", problem)
	}
}

// A process that publishes second loses: it gets the winner's key, never
// replaces it, and leaves no temporary file.
func TestClientCredentialsHMACKeyLoserReadsTheWinnersKey(t *testing.T) {
	dir := t.TempDir()
	var started atomic.Bool
	var winner []byte
	prev := ccHMACKeyBeforePublish
	ccHMACKeyBeforePublish = func() {
		// The first loader pauses with its key written but not published
		// while a second one runs to completion.
		if started.CompareAndSwap(false, true) {
			winner, _ = ccLoadHMACKey(dir)
		}
	}
	t.Cleanup(func() { ccHMACKeyBeforePublish = prev })
	loser, problem := ccLoadHMACKey(dir)
	if problem != "" || len(winner) != 32 || string(loser) != string(winner) {
		t.Fatalf("loser got %d bytes (%q), want the winner's key", len(loser), problem)
	}
	b, err := os.ReadFile(filepath.Join(dir, "hmac.key"))
	if err != nil || string(b) != string(winner) {
		t.Fatalf("hmac.key is not the winner's key: %v", err)
	}
	assertOnlyHMACKey(t, dir)
}

func assertOnlyHMACKey(t *testing.T, dir string) {
	t.Helper()
	des, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range des {
		if de.Name() != "hmac.key" {
			t.Errorf("left behind %s", de.Name())
		}
	}
}

// A 401 for a token this process read from an entry another process has
// since replaced leaves the replacement alone: only the compare in
// invalidateEntry guards it.
func TestClientCredentialsDisk401LeavesAReplacedEntry(t *testing.T) {
	f := newCCFixture(t, nil)
	first := strings.TrimPrefix(mustAuthorize(t, f), "Bearer ")
	path := filepath.Join(ccDiskDir(f), ccEntries(t, f)[0])
	e := readCCEntry(t, path)
	e.AccessToken = ccTokenPre + "replaced-by-another-process"
	writeEntry(t, path, e)
	ccInvalidateIf(context.Background(), first)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("a 401 for the old token deleted another process's replacement: %v", err)
	}
	if got := mustAuthorize(t, f); got != "Bearer "+e.AccessToken || f.as.mints.Load() != 1 {
		t.Fatalf("after the 401 bd sent %s after %d mints, want the replacement and no mint", redact(got), f.as.mints.Load())
	}
}

func writeEntry(t *testing.T, path string, e ccEntry) {
	t.Helper()
	b, _ := json.Marshal(e)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// An entry is reused only if its issue time is not in the future and its
// lifetime is in range; a new process mints instead.
func TestClientCredentialsDiskEntryBoundsAreChecked(t *testing.T) {
	for name, edit := range map[string]func(*ccEntry){
		"issued two hours ahead": func(e *ccEntry) {
			e.IssuedAt = e.IssuedAt.Add(2 * time.Hour)
			e.ExpiresIn = 4 * 3600
		},
		"expires_in over the maximum": func(e *ccEntry) { e.ExpiresIn = 31536000 + 1 },
	} {
		t.Run(name, func(t *testing.T) {
			f := newCCFixture(t, nil)
			mustAuthorize(t, f)
			path := filepath.Join(ccDiskDir(f), ccEntries(t, f)[0])
			e := readCCEntry(t, path)
			edit(&e)
			writeEntry(t, path, e)
			newProcess(t)
			mustAuthorize(t, f)
			if m := f.as.mints.Load(); m != 2 {
				t.Fatalf("mints = %d: the out-of-bounds entry was reused", m)
			}
		})
	}
}

// A relative BEADS_CREDENTIALS_FILE keeps tokens in the process, with one
// warning, and creates nothing.
func TestClientCredentialsDiskRelativeCredentialsPathFallsBack(t *testing.T) {
	f := newCCFixture(t, nil)
	t.Chdir(filepath.Dir(f.path))
	t.Setenv("BEADS_CREDENTIALS_FILE", filepath.Base(f.path))
	warns := captureSectionWarnings(t)
	mustAuthorize(t, f)
	mustAuthorize(t, f)
	if m := f.as.mints.Load(); m != 1 {
		t.Errorf("mints = %d, want 1", m)
	}
	if !strings.Contains(warns.String(), "is relative") || strings.Count(warns.String(), "Warning:") != 1 {
		t.Errorf("warnings = %q", warns.String())
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(f.path), "auth")); !os.IsNotExist(err) {
		t.Errorf("a relative path created auth/: %v", err)
	}
}

// Logout deletes an entry only under its lock.
func TestClientCredentialsLogoutWaitsForTheEntryLock(t *testing.T) {
	f := newCCFixture(t, nil)
	mustAuthorize(t, f)
	name := ccEntries(t, f)[0]
	path := filepath.Join(ccDiskDir(f), name)
	sec, err := configfile.ReadCredentialsSection(mustParseURL(t, f.data.srv.URL).Hostname(), portOf(t, f.data.srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	lock := holdCCLock(t, filepath.Join(ccDiskDir(f), ccLockFileName(name)))
	done := make(chan int)
	go func() {
		n, _ := clientCredentialsMethod{}.Logout(context.Background(), SectionRequest{Section: sec})
		done <- n
	}()
	select {
	case <-done:
		t.Fatal("logout did not wait for the entry's lock")
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the entry went while another process held its lock: %v", err)
	}
	ccUnlock(lock)
	if n := <-done; n != 1 {
		t.Fatalf("logout removed %d", n)
	}
}

// Cleanup re-reads an entry under its lock: one another process refreshed
// meanwhile is kept.
func TestClientCredentialsDiskCleanupRereadsUnderTheLock(t *testing.T) {
	f := newCCFixture(t, nil)
	clock := fakeCCClock(t)
	mustAuthorize(t, f)
	dir := ccDiskDir(f)
	clock.Add(int64(3 * time.Hour))
	other := writeCCEntryFile(t, dir, "refreshed", ccNow().Add(-3*time.Hour), time.Hour)
	prev := ccCleanupLocked
	ccCleanupLocked = func(name string) {
		if name == filepath.Base(other) {
			e := readCCEntry(t, other)
			e.IssuedAt, e.ExpiresAt = ccNow(), ccNow().Add(time.Hour)
			writeEntry(t, other, e)
		}
	}
	t.Cleanup(func() { ccCleanupLocked = prev })
	newProcess(t)
	mustAuthorize(t, f)
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("cleanup deleted an entry refreshed before it took the lock: %v", err)
	}
}

// Cleanup deletes temporary files a crashed writer left, once they are an
// hour old.
func TestClientCredentialsDiskCleanupRemovesOldTempFiles(t *testing.T) {
	f := newCCFixture(t, nil)
	clock := fakeCCClock(t)
	mustAuthorize(t, f)
	dir := ccDiskDir(f)
	hex64 := strings.Repeat("ab", 32)
	oldEntry := filepath.Join(dir, ".~"+hex64+".json.123")
	oldKey := filepath.Join(dir, ".~hmac.key.456")
	fresh := filepath.Join(dir, ".~"+hex64+".json.789")
	for _, p := range []string{oldEntry, oldKey, fresh} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-2 * time.Hour)
	for _, p := range []string{oldEntry, oldKey} {
		if err := os.Chtimes(p, past, past); err != nil {
			t.Fatal(err)
		}
	}
	clock.Add(int64(2 * time.Hour))
	newProcess(t)
	mustAuthorize(t, f)
	for _, p := range []string{oldEntry, oldKey} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s survived: %v", filepath.Base(p), err)
		}
	}
	if _, err := os.Lstat(fresh); err != nil {
		t.Errorf("a fresh temporary file was deleted: %v", err)
	}
}

// A refused token whose entry cannot be deleted (Windows refuses a delete
// while another process reads the file) is never sent again by this process.
func TestClientCredentialsDisk401WithAFailedDeleteMarksTheTokenStale(t *testing.T) {
	f := newCCFixture(t, newDataServer(t, ccTokenPre+"1"))
	mustAuthorize(t, f)
	newProcess(t)
	prev := ccRemove
	ccRemove = func(string) error { return &os.PathError{Op: "remove", Err: errNoLinks} }
	t.Cleanup(func() { ccRemove = prev })
	if err := f.client(t).Do(context.Background(), listIssuesRequest(), &struct{}{}); err != nil {
		t.Fatalf("the 401 retry re-sent the refused token: %v", err)
	}
	if sent := f.data.sent(); len(sent) != 2 || sent[1] != "Bearer "+ccTokenPre+"2" {
		t.Fatalf("server saw %v", redactAll(sent))
	}
}

// bd writes auth/.gitignore with "*" whenever it is missing: with a new
// auth/, and in an existing auth/ that lacks one.
func TestClientCredentialsDiskWritesAGitignore(t *testing.T) {
	f := newCCFixture(t, nil)
	mustAuthorize(t, f)
	gi := filepath.Join(filepath.Dir(f.path), "auth", ".gitignore")
	b, err := os.ReadFile(gi)
	if err != nil || string(b) != "*\n" {
		t.Fatalf(".gitignore = %q, %v", b, err)
	}
	if err := os.Remove(gi); err != nil {
		t.Fatal(err)
	}
	newProcess(t)
	mustAuthorize(t, f)
	if b, err := os.ReadFile(gi); err != nil || string(b) != "*\n" {
		t.Fatalf("a missing .gitignore was not rewritten: %q, %v", b, err)
	}
	// One the user edited is left alone.
	if err := os.WriteFile(gi, []byte("custom\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	newProcess(t)
	mustAuthorize(t, f)
	if b, _ := os.ReadFile(gi); string(b) != "custom\n" {
		t.Fatalf("bd rewrote an existing .gitignore: %q", b)
	}
}

// A request that starts with an entry from a configuration change (another
// scope) does not reuse it: every key field must match.
func TestClientCredentialsDiskEntryMustMatchEveryKeyField(t *testing.T) {
	f := newCCFixture(t, nil)
	mustAuthorize(t, f)
	name := ccEntries(t, f)[0]
	path := filepath.Join(ccDiskDir(f), name)
	e := readCCEntry(t, path)
	e.Scope = "beads:admin"
	b, _ := json.Marshal(e)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	newProcess(t)
	mustAuthorize(t, f)
	if m := f.as.mints.Load(); m != 2 {
		t.Fatalf("mints = %d: an entry with another scope was reused", m)
	}
}

var errNoLinks = errors.New("operation not supported (test)")

// TestClientCredentialsDisk401WaitEndsWithTheRequest: on a 401 the shared
// entry is dropped under its lock, but the wait for another process's lock
// lasts only as long as the request: a canceled request returns at once
// rather than holding the provider, whose mutex RefreshChallenge holds, for
// the whole lock wait. While it waits, another provider in this process
// cannot load the refused token back from the entry that still holds it.
func TestClientCredentialsDisk401WaitEndsWithTheRequest(t *testing.T) {
	f := newCCFixture(t, nil)
	p := f.provider(t)
	got, err := authorizeTo(t, p, f.data.srv.URL+"/")
	if err != nil {
		t.Fatal(err)
	}
	refused := strings.TrimPrefix(got, "Bearer ")
	entries := ccEntries(t, f)
	if len(entries) != 1 {
		t.Fatalf("cache holds %d entries, want 1", len(entries))
	}
	lock := holdCCLock(t, filepath.Join(ccDiskDir(f), ccLockFileName(entries[0])))
	defer ccUnlock(lock)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = p.RefreshChallenge(ctx, wire.RefreshInfo{Refused: "Bearer " + refused})
	}()
	// Wait until the refresh has dropped the refused token from memory, so
	// the second provider's only source for it is the entry on disk.
	for deadline := time.Now().Add(5 * time.Second); ccProcess.holds(refused); {
		if time.Now().After(deadline) {
			t.Fatal("the 401 never dropped the refused token from memory")
		}
		time.Sleep(5 * time.Millisecond)
	}
	octx, ocancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer ocancel()
	req, err := http.NewRequestWithContext(octx, http.MethodGet, f.data.srv.URL+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.provider(t).Authorize(octx, req)
	if req.Header.Get("Authorization") == "Bearer "+refused {
		t.Error("another provider in this process loaded the refused token back from disk")
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a canceled request kept waiting for another process's lock")
	}
}

// TestClientCredentialsDiskLockWaitOutlastsARetryingHolder pins the lock
// wait: one full mint, its one retry after a Retry-After of at most
// ccMaxRetryAfter included, so a waiter normally sees the holder's entry
// rather than minting a second token.
func TestClientCredentialsDiskLockWaitOutlastsARetryingHolder(t *testing.T) {
	if want := 2*ccAttemptTimeout + ccMaxRetryAfter; ccDiskLockWait != want {
		t.Errorf("ccDiskLockWait = %s, want %s", ccDiskLockWait, want)
	}
	if ccDiskLockWait != 65*time.Second {
		t.Errorf("ccDiskLockWait = %s, want the 65 s the CHANGELOG and the spec give", ccDiskLockWait)
	}
}

// TestClientCredentialsLogoutClearsAHeldFailure: bd auth logout forgets a
// held mint failure with the section's tokens, so the first request after a
// logout mints at once rather than replaying the held error.
func TestClientCredentialsLogoutClearsAHeldFailure(t *testing.T) {
	f := newCCFixture(t, nil)
	var failing atomic.Bool
	failing.Store(true)
	f.as.respond = func(_ int64, w http.ResponseWriter, _ *http.Request) bool {
		if !failing.Load() {
			return false
		}
		w.WriteHeader(http.StatusInternalServerError)
		return true
	}
	target := f.data.srv.URL + "/"
	if _, err := authorizeTo(t, f.provider(t), target); err == nil {
		t.Fatal("a mint against a failing endpoint succeeded")
	}
	failing.Store(false)
	if _, err := authorizeTo(t, f.provider(t), target); err == nil || !strings.Contains(err.Error(), "bd asks the token endpoint again") {
		t.Fatalf("the failure was not held: %v", err)
	}
	sec, err := configfile.ReadCredentialsSection(mustParseURL(t, f.data.srv.URL).Hostname(), portOf(t, f.data.srv.URL))
	if err != nil || sec == nil {
		t.Fatalf("section: %v", err)
	}
	if _, err := (clientCredentialsMethod{}).Logout(context.Background(), SectionRequest{Section: sec}); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if got, err := authorizeTo(t, f.provider(t), target); err != nil || got != "Bearer "+ccTokenPre+"1" {
		t.Fatalf("after logout: %s, %v; want a mint at once", redact(got), err)
	}
}

// All three users share every OAuth field. Only the named mount differs.
func TestNamedCredentialMountCacheAndLogout(t *testing.T) {
	f := newCCFixture(t, nil)
	p := f.provider(t)
	legacy := mustAuthorize(t, f)
	named := func(mount string) NamedSection {
		t.Helper()
		sec, err := configfile.ReadCredentialsSection(p.host, p.port)
		if err != nil || sec == nil {
			t.Fatal("missing fixture section")
		}
		sec.NamedMount = f.data.srv.URL + mount
		n, err := NewNamedSection(sec)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	a, b := named("/team"), named("/team/")
	get := func(n NamedSection) string {
		t.Helper()
		token, err := n.Resolve(t.Context())
		if err != nil || token == "" {
			t.Fatal("resolve failed")
		}
		return token
	}
	first, second := get(a), get(b)
	// A refusal is local to one machine, even if the issuer hands two
	// clients at the same mount an identical bearer.
	key := a.machine.sectionKey()
	other := key
	other.clientID += "-other"
	if other.matchesSelection(&key) || key.matchesSelection(nil) || !key.matchesSelection(&key) {
		t.Fatal("wrong machine invalidation scope")
	}
	if first == second || f.as.mints.Load() != 3 || len(ccEntries(t, f)) != 3 {
		t.Fatal("cache crossed a mount")
	}
	newProcess(t)
	if get(a) != first || get(b) != second || mustAuthorize(t, f) != legacy || f.as.mints.Load() != 3 {
		t.Fatal("disk reuse failed")
	}
	if err := a.Session(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	newProcess(t)
	if len(ccEntries(t, f)) != 2 || get(b) != second || mustAuthorize(t, f) != legacy || f.as.mints.Load() != 3 {
		t.Fatal("logout removed another grant")
	}
	if get(a) == first || f.as.mints.Load() != 4 {
		t.Fatal("logout retained the grant")
	}
}
