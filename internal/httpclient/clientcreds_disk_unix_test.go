//go:build unix

package httpclient

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/testutil/bazeltest"
)

// ccTrustCase sets up one untrusted cache and checks the fallback: requests
// still succeed, exactly one warning names the cache, bd reuses its token in
// process, and never fixes the mode or owner of what it found.
func ccTrustCase(t *testing.T, breakIt func(t *testing.T, f *ccFixture), want string) {
	t.Helper()
	f := newCCFixture(t, nil)
	mustAuthorize(t, f) // a trusted cache with one entry
	breakIt(t, f)
	before := snapshotTree(t, filepath.Dir(f.path))
	newProcess(t)
	warns := captureSectionWarnings(t)
	for range 3 {
		mustAuthorize(t, f)
	}
	if after := snapshotTree(t, filepath.Dir(f.path)); after != before {
		t.Errorf("after the fallback bd still wrote to the disk cache:\n%s\nwas\n%s", after, before)
	}
	if m := f.as.mints.Load(); m != 2 {
		t.Errorf("mints = %d, want 2 (one in the new process, then reused in memory)", m)
	}
	out := warns.String()
	if n := strings.Count(out, "Warning:"); n != 1 || !strings.Contains(out, ccDiskDir(f)) || !strings.Contains(out, want) || !strings.Contains(out, "this process only") {
		t.Errorf("warnings = %q, want exactly one naming %s and %q", out, ccDiskDir(f), want)
	}
	noCanary(t, "the trust warning", out)
}

// snapshotTree lists every path under root with its type, mode and content
// hash (lock files by name only: locking may create one).
func snapshotTree(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if strings.HasSuffix(p, ".lock") {
			return nil
		}
		fi, _ := os.Lstat(p)
		b.WriteString(p + " " + fi.Mode().String())
		if fi.Mode().IsRegular() {
			c, _ := os.ReadFile(p)
			b.WriteString(" " + redact(string(c)))
		}
		b.WriteString("\n")
		return nil
	})
	return b.String()
}

func TestClientCredentialsDiskGroupReadableAuthDirFallsBack(t *testing.T) {
	ccTrustCase(t, func(t *testing.T, f *ccFixture) {
		if err := os.Chmod(filepath.Dir(ccDiskDir(f)), 0o750); err != nil {
			t.Fatal(err)
		}
	}, "grants access to group or other")
}

// A directory in place of an entry is not a regular file.
func TestClientCredentialsDiskEntryThatIsADirectoryFallsBack(t *testing.T) {
	ccTrustCase(t, func(t *testing.T, f *ccFixture) {
		p := filepath.Join(ccDiskDir(f), ccEntries(t, f)[0])
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}, "is not a regular file")
}

// A lock file bd cannot open turns the disk off with one warning.
func TestClientCredentialsDiskSymlinkedLockFileFallsBack(t *testing.T) {
	ccTrustCase(t, func(t *testing.T, f *ccFixture) {
		dir := ccDiskDir(f)
		name := ccEntries(t, f)[0]
		if err := os.Remove(filepath.Join(dir, name)); err != nil { // force a mint, which locks
			t.Fatal(err)
		}
		lock := filepath.Join(dir, ccLockFileName(name))
		_ = os.Remove(lock)
		if err := os.Symlink(filepath.Join(t.TempDir(), "elsewhere"), lock); err != nil {
			t.Fatal(err)
		}
	}, "is a symbolic link")
}

func TestClientCredentialsDiskGroupReadableDirFallsBack(t *testing.T) {
	var dir string
	ccTrustCase(t, func(t *testing.T, f *ccFixture) {
		dir = ccDiskDir(f)
		if err := os.Chmod(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}, "grants access to group or other")
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o750 {
		t.Errorf("bd changed the directory's mode: %v %v", fi.Mode().Perm(), err)
	}
}

func TestClientCredentialsDiskGroupReadableEntryFallsBack(t *testing.T) {
	ccTrustCase(t, func(t *testing.T, f *ccFixture) {
		p := filepath.Join(ccDiskDir(f), ccEntries(t, f)[0])
		if err := os.Chmod(p, 0o640); err != nil {
			t.Fatal(err)
		}
	}, "grants access to group or other")
}

// An entry owned by another user (a faked fstat) is never used.
func TestClientCredentialsDiskOtherOwnedEntryFallsBack(t *testing.T) {
	ccTrustCase(t, func(t *testing.T, f *ccFixture) {
		entry := ccEntries(t, f)[0]
		prev := ccFstat
		ccFstat = func(file *os.File) (os.FileInfo, error) {
			info, err := prev(file)
			if err == nil && filepath.Base(file.Name()) == entry {
				return fakeSecretInfo{mode: 0o600, uid: uint32(os.Geteuid()) + 1}, nil
			}
			return info, err
		}
		t.Cleanup(func() { ccFstat = prev })
	}, "is not owned by the user bd runs as")
}

// A symbolic link in place of an entry is never followed, even to a valid,
// trusted entry.
func TestClientCredentialsDiskSymlinkedEntryFallsBack(t *testing.T) {
	ccTrustCase(t, func(t *testing.T, f *ccFixture) {
		p := filepath.Join(ccDiskDir(f), ccEntries(t, f)[0])
		moved := filepath.Join(t.TempDir(), "entry.json")
		if err := os.Rename(p, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(moved, p); err != nil {
			t.Fatal(err)
		}
	}, "is a symbolic link")
}

func TestClientCredentialsDiskSymlinkedHMACKeyFallsBack(t *testing.T) {
	ccTrustCase(t, func(t *testing.T, f *ccFixture) {
		p := filepath.Join(ccDiskDir(f), "hmac.key")
		moved := filepath.Join(t.TempDir(), "hmac.key")
		if err := os.Rename(p, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(moved, p); err != nil {
			t.Fatal(err)
		}
	}, "is a symbolic link")
}

// A credentials file in a directory bd cannot write still works, with one
// warning, in process only.
func TestClientCredentialsDiskUnwritableDirFallsBack(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	f := newCCFixture(t, nil)
	dir := filepath.Dir(f.path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	warns := captureSectionWarnings(t)
	mustAuthorize(t, f)
	mustAuthorize(t, f)
	if m := f.as.mints.Load(); m != 1 {
		t.Errorf("mints = %d, want 1", m)
	}
	if n := strings.Count(warns.String(), "Warning:"); n != 1 || !strings.Contains(warns.String(), "cannot be created") {
		t.Errorf("warnings = %q", warns.String())
	}
}

// bd auth status reports the disk cache, a fresh entry's expiry, and why the
// cache is refused, without reading the secret.
func TestClientCredentialsStatusReportsTheDiskCache(t *testing.T) {
	f := newCCFixture(t, nil)
	mustAuthorize(t, f)
	st := LadderStatusFor(mustParseURL(t, f.data.srv.URL))
	r := rungOf(t, st, RungCredentialsFile)
	if r.Cache == nil || r.Cache.Mode != CacheDisk || r.Cache.State != "fresh" || r.Cache.Expires == nil || !strings.Contains(r.Cache.Detail, ccDiskDir(f)) {
		t.Fatalf("cache = %+v", r.Cache)
	}
	noCanary(t, "bd auth status", statusText(t, st))

	if err := os.Chmod(ccDiskDir(f), 0o750); err != nil {
		t.Fatal(err)
	}
	st = LadderStatusFor(mustParseURL(t, f.data.srv.URL))
	r = rungOf(t, st, RungCredentialsFile)
	if r.Cache == nil || r.Cache.Mode != CacheProcess || !strings.Contains(r.Cache.Detail, "grants access to group or other") {
		t.Fatalf("cache = %+v", r.Cache)
	}
	if f.as.mints.Load() != 1 {
		t.Errorf("status minted")
	}
}

// Where the filesystem has no hard links, hmac.key is created directly.
func TestClientCredentialsHMACKeyWithoutHardLinks(t *testing.T) {
	dir := t.TempDir()
	prev := ccLink
	ccLink = func(string, string) error { return &os.LinkError{Op: "link", Err: syscall.EPERM} }
	t.Cleanup(func() { ccLink = prev })
	key, problem := ccLoadHMACKey(dir)
	if problem != "" || len(key) != 32 {
		t.Fatalf("got %d bytes, %q", len(key), problem)
	}
	again, problem := ccLoadHMACKey(dir)
	if problem != "" || string(again) != string(key) {
		t.Fatalf("a second loader got another key (%q)", problem)
	}
	assertOnlyHMACKey(t, dir)
}

// A first user whose hmac.key write fails (disk full, quota, a file size
// limit; here RLIMIT_FSIZE=0) leaves nothing behind: the next process
// creates the key and uses the disk cache.
func TestClientCredentialsHMACKeyFailedWriteDoesNotStick(t *testing.T) {
	if dir := os.Getenv("BD_TEST_HMAC_FSIZE_CHILD"); dir != "" {
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 0, Max: 0}); err != nil {
			t.Fatal(err)
		}
		_, problem := ccLoadHMACKey(dir)
		os.Stdout.WriteString("child problem: " + problem + "\n")
		return
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestClientCredentialsHMACKeyFailedWriteDoesNotStick$", "-test.v")
	cmd.Env = append(bazeltest.ShardFreeEnv(os.Environ()), "BD_TEST_HMAC_FSIZE_CHILD="+dir)
	out, _ := cmd.CombinedOutput()
	if !strings.Contains(string(out), "child problem: cannot be written") {
		t.Fatalf("the child's write did not fail as set up:\n%s", out)
	}
	if des, _ := os.ReadDir(dir); len(des) != 0 {
		t.Fatalf("the failed write left %d files", len(des))
	}
	start := time.Now()
	key, problem := ccLoadHMACKey(dir)
	if problem != "" || len(key) != 32 || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("a later process: %q after %v", problem, time.Since(start))
	}
}

func statusCache(t *testing.T, f *ccFixture) *CacheStatus {
	t.Helper()
	r := rungOf(t, LadderStatusFor(mustParseURL(t, f.data.srv.URL)), RungCredentialsFile)
	if r.Cache == nil {
		t.Fatal("no cache status")
	}
	return r.Cache
}

// bd auth status agrees with what a request would do.
func TestClientCredentialsStatusAgreesWithRequests(t *testing.T) {
	t.Run("short hmac.key", func(t *testing.T) {
		f := newCCFixture(t, nil)
		mustAuthorize(t, f)
		if err := os.WriteFile(filepath.Join(ccDiskDir(f), "hmac.key"), []byte("short"), 0o600); err != nil {
			t.Fatal(err)
		}
		if c := statusCache(t, f); c.Mode != CacheProcess || !strings.Contains(c.Detail, "shorter than 32 bytes") {
			t.Errorf("cache = %+v", c)
		}
	})
	t.Run("group-readable hmac.key", func(t *testing.T) {
		f := newCCFixture(t, nil)
		mustAuthorize(t, f)
		if err := os.Chmod(filepath.Join(ccDiskDir(f), "hmac.key"), 0o640); err != nil {
			t.Fatal(err)
		}
		if c := statusCache(t, f); c.Mode != CacheProcess || !strings.Contains(c.Detail, "group or other") {
			t.Errorf("cache = %+v", c)
		}
	})
	t.Run("read-only private dir", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root writes anywhere")
		}
		f := newCCFixture(t, nil)
		dir := filepath.Dir(f.path)
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		if c := statusCache(t, f); c.Mode != CacheProcess || !strings.Contains(c.Detail, "not writable") {
			t.Errorf("cache = %+v", c)
		}
	})
	t.Run("expired", func(t *testing.T) {
		f := newCCFixture(t, nil)
		clock := fakeCCClock(t)
		mustAuthorize(t, f)
		clock.Add(int64(2 * time.Hour))
		if c := statusCache(t, f); c.Mode != CacheDisk || c.State != "expired" || c.Expires != nil {
			t.Errorf("cache = %+v", c)
		}
	})
	t.Run("another configuration's untrusted entry", func(t *testing.T) {
		f := newCCFixture(t, nil)
		mustAuthorize(t, f)
		other := writeCCEntryFile(t, ccDiskDir(f), "someone-else", ccNow(), time.Hour)
		if err := os.Chmod(other, 0o644); err != nil {
			t.Fatal(err)
		}
		c := statusCache(t, f)
		if c.Mode != CacheDisk || c.State != "fresh" || !strings.Contains(c.Detail, "1 untrusted entry skipped") {
			t.Errorf("cache = %+v", c)
		}
		// A request agrees: it never reads that entry, and cleanup skips it.
		newProcess(t)
		warns := captureSectionWarnings(t)
		mustAuthorize(t, f)
		if f.as.mints.Load() != 1 || warns.Len() != 0 {
			t.Errorf("mints = %d, warnings %q", f.as.mints.Load(), warns.String())
		}
		if _, err := os.Stat(other); err != nil {
			t.Errorf("the other entry went: %v", err)
		}
	})
}

// On a filesystem without hard links, a first user whose direct hmac.key
// write fails leaves nothing behind. The temporary key's write succeeds; the
// fake link turns on RLIMIT_FSIZE=0 and reports EPERM, so only the
// fallback's direct write fails.
func TestClientCredentialsNoLinkFallbackFailedWriteLeavesNothing(t *testing.T) {
	if dir := os.Getenv("BD_TEST_NOLINK_CHILD"); dir != "" {
		ccLink = func(string, string) error {
			if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 0, Max: 0}); err != nil {
				return err
			}
			return &os.LinkError{Op: "link", Err: syscall.EPERM}
		}
		_, problem := ccLoadHMACKey(dir)
		os.Stdout.WriteString("child problem: " + problem + "\n")
		return
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestClientCredentialsNoLinkFallbackFailedWriteLeavesNothing$", "-test.v")
	cmd.Env = append(bazeltest.ShardFreeEnv(os.Environ()), "BD_TEST_NOLINK_CHILD="+dir)
	out, _ := cmd.CombinedOutput()
	if !strings.Contains(string(out), "child problem: cannot be written") {
		t.Fatalf("the child's direct write did not fail as set up:\n%s", out)
	}
	if des, _ := os.ReadDir(dir); len(des) != 0 {
		var names []string
		for _, de := range des {
			names = append(names, de.Name())
		}
		t.Fatalf("the failed fallback write left %v", names)
	}
	if key, problem := ccLoadHMACKey(dir); problem != "" || len(key) != 32 {
		t.Fatalf("a later process: %q", problem)
	}
}
