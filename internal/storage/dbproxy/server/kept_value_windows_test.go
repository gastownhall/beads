//go:build windows

package server

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/steveyegge/beads/internal/doltsecure"
	"github.com/stretchr/testify/require"
)

// shortPathName is the 8.3 spelling Windows gives path ("" when it has
// none: 8.3 names are off on the path's volume).
func shortPathName(t *testing.T, path string) string {
	t.Helper()
	p, err := syscall.UTF16PtrFromString(path)
	require.NoError(t, err)
	buf := make([]uint16, syscall.MAX_LONG_PATH)
	n, err := syscall.GetShortPathName(p, &buf[0], uint32(len(buf)))
	require.NoError(t, err)
	short := syscall.UTF16ToString(buf[:n])
	if strings.EqualFold(short, path) {
		return ""
	}
	return short
}

// homeWithShortName is a long-named directory that has an 8.3 spelling,
// in its long form: one of the test's own, else the runner's real profile
// directory (only its name is used; nothing is written there).
func homeWithShortName(t *testing.T) (long, short string) {
	t.Helper()
	candidates := []string{filepath.Join(t.TempDir(), "bd-kept-value-long-home")}
	require.NoError(t, os.Mkdir(candidates[0], 0o700))
	if profile := os.Getenv("USERPROFILE"); profile != "" {
		candidates = append(candidates, profile)
	}
	for _, c := range candidates {
		long, err := filepath.EvalSymlinks(c)
		require.NoError(t, err)
		if short := shortPathName(t, long); short != "" {
			return long, short
		}
	}
	t.Skip("no directory here has an 8.3 short name (8.3 names are off on these volumes)")
	return "", ""
}

// TestKeptValueRefusesWindowsSpellingsOfHome: on Windows a kept
// secure_file_priv that does not exist yet, spelled through the home's 8.3
// short name or in another case, is still inside the home: its deepest
// existing directory is resolved to its long name before the comparison,
// and paths are compared without regard to case.
func TestKeptValueRefusesWindowsSpellingsOfHome(t *testing.T) {
	t.Setenv(doltsecure.KeepEnv, "keep")
	home, short := homeWithShortName(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Logf("home %s, short name %s", home, short)

	for name, value := range map[string]string{
		"short name, missing tail":       filepath.Join(short, "bd-not-yet", "files"),
		"short name of home":             short,
		"upper case, missing tail":       filepath.Join(strings.ToUpper(home), "bd-not-yet"),
		"lower case, missing tail":       filepath.Join(strings.ToLower(home), "bd-not-yet"),
		"short name upper, missing tail": filepath.Join(strings.ToUpper(short), "bd-not-yet"),
	} {
		t.Run(name, func(t *testing.T) {
			err := doltsecure.CheckKeptValue(value, "", "")
			require.Error(t, err, "%s must be refused as inside home %s", value, home)
			require.ErrorContains(t, err, "home directory")
		})
	}

	t.Run("a different-case spelling of a home that does not exist yet", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "Missing-Home")
		t.Setenv("HOME", missing)
		t.Setenv("USERPROFILE", missing)
		err := doltsecure.CheckKeptValue(strings.ToUpper(missing), "", "")
		require.Error(t, err)
		require.ErrorContains(t, err, "home directory")
	})

	t.Run("a missing tail outside home is accepted", func(t *testing.T) {
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		outside, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		if rel, err := filepath.Rel(home, outside); err == nil && !strings.HasPrefix(rel, "..") {
			t.Skipf("the temp directory %s is inside the home %s here", outside, home)
		}
		require.NoError(t, doltsecure.CheckKeptValue(filepath.Join(outside, "bd-not-yet"), "", ""))
	})
}
