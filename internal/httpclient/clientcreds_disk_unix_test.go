//go:build unix

package httpclient

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ccTrustCase sets up one untrusted cache and checks the fallback: requests
// still succeed, exactly one warning names the cache, bd reuses its token in
// process, and never fixes the mode or owner of what it found.
func ccTrustCase(t *testing.T, breakIt func(t *testing.T, f *ccFixture), want string) {
	t.Helper()
	f := newCCFixture(t, nil)
	mustAuthorize(t, f) // a trusted cache with one entry
	breakIt(t, f)
	newProcess(t)
	warns := captureSectionWarnings(t)
	for range 3 {
		mustAuthorize(t, f)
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
