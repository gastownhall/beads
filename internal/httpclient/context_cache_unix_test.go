//go:build unix

package httpclient

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
)

func storedContextCache(t *testing.T) (*diskContextCache, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "http-context")
	c := testContextCache(t, dir, "prj_a", time.Now())
	c.Store("bearer:one", apigen.ContextResponse{ApiVersion: "v0", ProjectId: "prj_a"})
	if _, ok := c.Load("bearer:one"); !ok {
		t.Fatal("setup: the stored entry is not served")
	}
	return c, c.path("bearer:one")
}

// A FIFO planted at the entry path is a miss, not a hang.
func TestContextCacheLoadDoesNotBlockOnAFIFO(t *testing.T) {
	c, path := storedContextCache(t)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan bool, 1)
	go func() { _, ok := c.Load("bearer:one"); done <- ok }()
	select {
	case ok := <-done:
		if ok {
			t.Error("a FIFO was served as an entry")
		}
	case <-time.After(5 * time.Second):
		// Unblock the reader so the test can finish.
		if f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
		t.Fatal("Load blocked on a FIFO at the entry path")
	}
}

// With a writer attached, a FIFO's read would park rather than see EOF, so
// O_NONBLOCK alone does not keep Load from hanging; Load must refuse the
// entry for not being a regular file before it reads.
func TestContextCacheLoadRefusesAFIFOWithAWriter(t *testing.T) {
	c, path := storedContextCache(t)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	// O_RDWR opens a FIFO without blocking and holds a writer on it.
	writer, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan bool, 1)
	go func() { _, ok := c.Load("bearer:one"); done <- ok }()
	select {
	case ok := <-done:
		_ = writer.Close()
		if ok {
			t.Error("a FIFO was served as an entry")
		}
	case <-time.After(2 * time.Second):
		_ = writer.Close() // the last writer gone, the parked read sees EOF
		t.Fatal("Load blocked reading a FIFO with a writer attached")
	}
}

func TestContextCacheLoadRefusesAnythingButAPrivateRegularFile(t *testing.T) {
	t.Run("a symlink", func(t *testing.T) {
		c, path := storedContextCache(t)
		elsewhere := filepath.Join(t.TempDir(), "planted.json")
		raw, _ := os.ReadFile(path)
		if err := os.WriteFile(elsewhere, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(elsewhere, path); err != nil {
			t.Fatal(err)
		}
		if _, ok := c.Load("bearer:one"); ok {
			t.Error("an entry reached through a symlink was served")
		}
	})
	t.Run("a group-readable file", func(t *testing.T) {
		c, path := storedContextCache(t)
		if err := os.Chmod(path, 0o640); err != nil {
			t.Fatal(err)
		}
		if _, ok := c.Load("bearer:one"); ok {
			t.Error("a group-readable entry was served")
		}
	})
	t.Run("an oversized file", func(t *testing.T) {
		c, path := storedContextCache(t)
		if err := os.WriteFile(path, make([]byte, contextCacheMaxFileSize+1), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readPrivateCacheFile(path, contextCacheMaxFileSize); err == nil {
			t.Error("an entry over the size cap was read")
		}
		if _, ok := c.Load("bearer:one"); ok {
			t.Error("an entry over the size cap was served")
		}
	})
}

func TestContextCacheDirectoryIsPrivate(t *testing.T) {
	t.Run("a loose directory is tightened", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "http-context")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o777); err != nil {
			t.Fatal(err)
		}
		c := testContextCache(t, dir, "prj_a", time.Now())
		c.Store("bearer:one", apigen.ContextResponse{ApiVersion: "v0", ProjectId: "prj_a"})
		info, err := os.Stat(dir)
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("dir mode = %v, %v; want tightened to 0700", info.Mode().Perm(), err)
		}
		if _, ok := c.Load("bearer:one"); !ok {
			t.Error("the entry stored into the tightened directory is not served")
		}
	})
	t.Run("a symlinked directory is refused", func(t *testing.T) {
		root := t.TempDir()
		real := filepath.Join(root, "real")
		if err := os.MkdirAll(real, 0o700); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, "http-context")
		if err := os.Symlink(real, dir); err != nil {
			t.Fatal(err)
		}
		c := testContextCache(t, dir, "prj_a", time.Now())
		c.Store("bearer:one", apigen.ContextResponse{ApiVersion: "v0", ProjectId: "prj_a"})
		if entries, _ := os.ReadDir(real); len(entries) != 0 {
			t.Errorf("Store wrote through a symlinked cache dir: %v", entries)
		}
		other := testContextCache(t, real, "prj_a", time.Now())
		other.Store("bearer:one", apigen.ContextResponse{ApiVersion: "v0", ProjectId: "prj_a"})
		if _, ok := c.Load("bearer:one"); ok {
			t.Error("Load served an entry through a symlinked cache dir")
		}
	})
	t.Run("a directory owned by someone else is refused", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "http-context")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		saved := statCAPathFn
		t.Cleanup(func() { statCAPathFn = saved })
		statCAPathFn = func(path string) (caFileStat, error) {
			st, err := saved(path)
			st.uid = uint32(os.Geteuid()) + 1 //nolint:gosec // G115: test uid
			return st, err
		}
		if err := ensurePrivateCacheDir(dir, true); err == nil {
			t.Error("a cache dir owned by another uid was accepted")
		}
	})
}

// An entry file owned by another uid is refused, even with a private mode.
// The euid is faked (cacheGeteuid) since a test cannot chown to another user.
func TestContextCacheLoadRefusesAnEntryOwnedBySomeoneElse(t *testing.T) {
	_, path := storedContextCache(t)
	if _, err := readPrivateCacheFile(path, contextCacheMaxFileSize); err != nil {
		t.Fatalf("setup: the entry is refused for its own owner: %v", err)
	}
	saved := cacheGeteuid
	t.Cleanup(func() { cacheGeteuid = saved })
	cacheGeteuid = func() int { return saved() + 1 }
	if _, err := readPrivateCacheFile(path, contextCacheMaxFileSize); err == nil {
		t.Error("an entry owned by another uid was read")
	}
}
