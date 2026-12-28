package managedroot

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func TestEnsureCreatesPrivateFile(t *testing.T) {
	root := t.TempDir()
	pw, created, err := Ensure(root)
	require.NoError(t, err)
	assert.True(t, created, "the first Ensure creates the file")
	assert.Regexp(t, hex64, pw)

	info, err := os.Lstat(Path(root))
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular())
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	again, created, err := Ensure(root)
	require.NoError(t, err)
	assert.False(t, created, "an existing password is reused, not re-created")
	assert.Equal(t, pw, again)

	leftovers, err := filepath.Glob(filepath.Join(root, tempPrefix+"*"))
	require.NoError(t, err)
	assert.Empty(t, leftovers, "no temp file is left behind")
}

func TestEnsureConcurrentCallersAgree(t *testing.T) {
	root := t.TempDir()
	const n = 16
	got := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i], _, errs[i] = Ensure(root)
		}(i)
	}
	wg.Wait()
	for i := 0; i < n; i++ {
		require.NoError(t, errs[i])
		assert.Equal(t, got[0], got[i])
	}
}

func TestReadFileRefusesUnsafe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits and symlinks")
	}
	t.Run("group or world access", func(t *testing.T) {
		root := t.TempDir()
		pw, _, err := Ensure(root)
		require.NoError(t, err)
		require.NoError(t, os.Chmod(Path(root), 0o644))
		_, err = ReadFile(Path(root))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "chmod 600")
		assert.NotContains(t, err.Error(), pw, "the error must not print the password")
	})
	t.Run("symlink", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(t.TempDir(), "elsewhere")
		require.NoError(t, os.WriteFile(target, []byte(strings.Repeat("a", 64)+"\n"), 0o600))
		require.NoError(t, os.Symlink(target, Path(root)))
		_, err := ReadFile(Path(root))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not a regular file")
	})
	t.Run("malformed", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.WriteFile(Path(root), []byte("\n"), 0o600))
		_, err := ReadFile(Path(root))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "well-formed")
	})
	t.Run("missing wraps ErrNotExist", func(t *testing.T) {
		_, err := ReadFile(Path(t.TempDir()))
		assert.True(t, errors.Is(err, os.ErrNotExist))
	})
}

// TestEnsureFallsBackWhenLinkUnsupported is the filesystem seam: on a
// filesystem whose link(2) fails as a modeless/linkless one does (EPERM),
// Ensure creates the file in place with O_EXCL instead of returning the
// error. It fails before the fix (os.Link's error is returned) and passes
// after. A seam, not a real vfat mount, which the test host cannot make.
func TestEnsureFallsBackWhenLinkUnsupported(t *testing.T) {
	root := t.TempDir()
	restore := setLinkFile(func(string, string) error { return &os.LinkError{Op: "link", Err: syscall.EPERM} })
	defer restore()

	pw, created, err := Ensure(root)
	require.NoError(t, err, "a link EPERM must fall back to O_EXCL, not fail")
	assert.True(t, created)
	assert.Regexp(t, hex64, pw)
	// The file is in place and readable, with the same value.
	again, err := ReadFile(Path(root))
	require.NoError(t, err)
	assert.Equal(t, pw, again)
	// A later Ensure under the fallback still reuses it.
	reused, created, err := Ensure(root)
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, pw, reused)
}

// TestEnsureConcurrentCallersAgreeWithoutLinks runs the concurrent agreement
// under the O_EXCL fallback: of many first-starters, exactly one creates the
// file and the rest read its value, so none ends up with a password the file
// does not hold.
func TestEnsureConcurrentCallersAgreeWithoutLinks(t *testing.T) {
	root := t.TempDir()
	restore := setLinkFile(func(string, string) error { return &os.LinkError{Op: "link", Err: syscall.EPERM} })
	defer restore()
	const n = 16
	got := make([]string, n)
	creates := make([]bool, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i], creates[i], errs[i] = Ensure(root)
		}(i)
	}
	wg.Wait()
	createdCount := 0
	for i := 0; i < n; i++ {
		require.NoError(t, errs[i])
		assert.Equal(t, got[0], got[i], "every caller returns the one password")
		if creates[i] {
			createdCount++
		}
	}
	assert.Equal(t, 1, createdCount, "exactly one caller creates the file")
	stored, err := ReadFile(Path(root))
	require.NoError(t, err)
	assert.Equal(t, got[0], stored, "the file holds the password every caller returned")
}

// TestReadFileAcceptsLooseModeOnModelessFilesystem is the second half of the
// seam: when chmod cannot change a loose mode (a modeless filesystem), ReadFile
// ACCEPTS the current user's own file with a one-time stderr warning rather
// than refusing it, so proxied mode still works on FAT, exFAT, WSL /mnt/c
// without metadata, CIFS and vboxsf (where the data files are equally
// exposed and 1.4.0 kept no password at all). The warning names the
// filesystem limitation and the remedies, not "chmod 600". Before the 1.4.1
// scope decision ReadFile refused; now it accepts.
func TestReadFileAcceptsLooseModeOnModelessFilesystem(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no POSIX modes on Windows")
	}
	root := t.TempDir()
	pw := strings.Repeat("c", 64)
	require.NoError(t, os.WriteFile(Path(root), []byte(pw+"\n"), 0o644))
	// WriteFile's mode is masked by the umask; force the loose mode so the
	// test does not depend on umask 022.
	require.NoError(t, os.Chmod(Path(root), 0o644))
	// Stand in for a filesystem that ignores chmod.
	defer setModesIgnored(func(string, os.FileInfo) bool { return true })()
	resetModelessWarn()

	got, warn := captureStderr(t, func() string {
		g, err := ReadFile(Path(root))
		require.NoError(t, err, "a modeless filesystem's own file must be accepted, not refused")
		return g
	})
	assert.Equal(t, pw, got, "the password is used")
	assert.Contains(t, warn, "does not keep file permissions")
	assert.NotContains(t, warn, "chmod 600", "the warning must not advise the impossible chmod")
	assert.NotContains(t, warn, pw, "the warning must not print the password")
	for _, remedy := range []string{"dolt_data_dir", "BEADS_PROXIED_SERVER_ROOT_PATH", "metadata"} {
		assert.Contains(t, warn, remedy)
	}
	// The warning is once per file and process.
	warn2 := captureStderrString(t, func() { _, _ = ReadFile(Path(root)) })
	assert.Empty(t, warn2, "the modeless warning is printed only once")

	// And once per file across processes: clearing the in-process record
	// (as a fresh bd process would start) still prints nothing, because the
	// marker file records that the warning was given.
	resetModelessWarn()
	warn3 := captureStderrString(t, func() { _, _ = ReadFile(Path(root)) })
	assert.Empty(t, warn3, "the modeless warning must not reprint in a new process")
	assert.FileExists(t, modelessWarnedMarker(Path(root)))
}

// TestReadFileStillRefusesLooseModeWhereChmodWorks pins that on a filesystem
// that does keep modes, a loose-mode file is still refused with chmod advice
// (the user can fix it), and a file owned by another user is always refused.
func TestReadFileStillRefusesLooseModeWhereChmodWorks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no POSIX modes on Windows")
	}
	root := t.TempDir()
	require.NoError(t, os.WriteFile(Path(root), []byte(strings.Repeat("d", 64)+"\n"), 0o644))
	require.NoError(t, os.Chmod(Path(root), 0o644))
	// modesIgnored is the real probe here (tmpfs keeps modes), so it returns
	// false and the file is refused.
	_, err := ReadFile(Path(root))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "chmod 600")
}

// setLinkFile and setChmodFile replace the filesystem seams for one test.
func setLinkFile(fn func(string, string) error) func() {
	old := linkFile
	linkFile = fn
	return func() { linkFile = old }
}

func setModesIgnored(fn func(string, os.FileInfo) bool) func() {
	old := modesIgnored
	modesIgnored = fn
	return func() { modesIgnored = old }
}

// resetModelessWarn clears the once-per-file modeless warning record so a
// test can observe the warning.
func resetModelessWarn() {
	modelessWarnMu.Lock()
	modelessWarnSeen = map[string]bool{}
	modelessWarnMu.Unlock()
}

// captureStderr runs fn with os.Stderr redirected to a pipe and returns fn's
// result and what it wrote to stderr.
func captureStderr(t *testing.T, fn func() string) (string, string) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	old := os.Stderr
	os.Stderr = w
	var out string
	func() {
		defer func() { os.Stderr = old; _ = w.Close() }()
		out = fn()
	}()
	data, _ := io.ReadAll(r)
	_ = r.Close()
	return out, string(data)
}

func captureStderrString(t *testing.T, fn func()) string {
	t.Helper()
	_, s := captureStderr(t, func() string { fn(); return "" })
	return s
}

// TestRemoveDeletesThePasswordAndItsTemps pins what the migration out of
// proxied-server mode leaves: no root_password and no temp file it was
// written through (each a second copy of the password), nothing else
// touched, and a second Remove is a no-op.
func TestRemoveDeletesThePasswordAndItsTemps(t *testing.T) {
	root := t.TempDir()
	_, _, err := Ensure(root)
	require.NoError(t, err)
	for _, name := range []string{tempPrefix + "123456", tempPrefix + "modeprobe-7", "keep-me"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("x"), 0o600))
	}

	require.NoError(t, Remove(root))
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	assert.Equal(t, []string{"keep-me"}, left)
	pw, err := Stored(root)
	require.NoError(t, err)
	assert.Empty(t, pw)

	require.NoError(t, Remove(root), "removing again is a no-op")
	require.NoError(t, Remove(filepath.Join(root, "missing")), "a missing root is a no-op")
}

// TestSweepStaleTempsRunsWhenThePasswordExists pins that a crash between the
// link and the temp's removal leaves a second name for the live password.
// Ensure only sweeps before it creates the file, so SweepStaleTemps (which
// the proxy child runs under the root lock on every start) must remove an
// old temp, linked to the live password, even though the password file
// exists. A young temp may belong to a concurrent Ensure and is kept, and so
// is the password file itself and anything else in the root.
func TestSweepStaleTempsRunsWhenThePasswordExists(t *testing.T) {
	root := t.TempDir()
	pw, created, err := Ensure(root)
	require.NoError(t, err)
	require.True(t, created)

	stale := filepath.Join(root, tempPrefix+"crashed")
	if err := os.Link(Path(root), stale); err != nil {
		t.Skipf("no hard links here: %v", err)
	}
	old := time.Now().Add(-2 * staleTempAge)
	require.NoError(t, os.Chtimes(stale, old, old))
	young := filepath.Join(root, tempPrefix+"inflight")
	require.NoError(t, os.WriteFile(young, []byte("x"), 0o600))
	other := filepath.Join(root, "keep-me")
	require.NoError(t, os.WriteFile(other, []byte("x"), 0o600))

	// Ensure on an existing file returns early and does not sweep.
	_, created, err = Ensure(root)
	require.NoError(t, err)
	require.False(t, created)
	require.FileExists(t, stale, "precondition: Ensure leaves the temp when the password exists")

	SweepStaleTemps(root)
	assert.NoFileExists(t, stale, "an old temp linked to the live password must be removed")
	assert.FileExists(t, young, "a young temp may be a concurrent Ensure's and is kept")
	assert.FileExists(t, other)
	got, err := Stored(root)
	require.NoError(t, err)
	assert.Equal(t, pw, got, "the live password is untouched")
}
