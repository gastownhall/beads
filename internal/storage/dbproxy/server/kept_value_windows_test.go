//go:build windows

package server

import (
	"os"
	"os/exec"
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

	const inside, itself = "inside your home directory", "resolves to your home directory"
	for name, tc := range map[string]struct{ value, want string }{
		"short name, missing tail":       {filepath.Join(short, "bd-not-yet", "files"), inside},
		"short name of home":             {short, itself},
		"upper case, missing tail":       {filepath.Join(strings.ToUpper(home), "bd-not-yet"), inside},
		"lower case, missing tail":       {filepath.Join(strings.ToLower(home), "bd-not-yet"), inside},
		"short name upper, missing tail": {filepath.Join(strings.ToUpper(short), "bd-not-yet"), inside},
	} {
		t.Run(name, func(t *testing.T) {
			err := doltsecure.CheckKeptValue(tc.value, "", "")
			require.Error(t, err, "%s must be refused as inside home %s", tc.value, home)
			require.ErrorContains(t, err, tc.want)
		})
	}

	t.Run("a different-case spelling of a home that does not exist yet", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "Missing-Home")
		t.Setenv("HOME", missing)
		t.Setenv("USERPROFILE", missing)
		err := doltsecure.CheckKeptValue(strings.ToUpper(missing), "", "")
		require.Error(t, err)
		require.ErrorContains(t, err, "resolves to your home directory")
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

// junction makes link a directory junction to target (cmd's mklink /J; no
// privilege needed), or skips.
func junction(t *testing.T, target, link string) {
	t.Helper()
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Skipf("cannot create a junction here: %v: %s", err, out)
	}
}

// TestKeptValueThroughAJunction: a junction (which EvalSymlinks may not
// follow) is judged by the identity of the directory it reaches: a value
// through a junction into the home, existing or not, is refused, and one
// through a junction to an ordinary directory is accepted, as 1.4.1 did.
func TestKeptValueThroughAJunction(t *testing.T) {
	t.Setenv(doltsecure.KeepEnv, "keep")
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	links := t.TempDir()
	toHome := filepath.Join(links, "to-home")
	junction(t, home, toHome)
	require.NoError(t, os.Mkdir(filepath.Join(home, "sub"), 0o700))

	toSub := filepath.Join(links, "to-home-sub")
	junction(t, filepath.Join(home, "sub"), toSub)
	const inside, itself = "inside your home directory", "resolves to your home directory"
	for name, tc := range map[string]struct{ value, want string }{
		"the junction itself":                  {toHome, itself},
		"an existing directory past it":        {filepath.Join(toHome, "sub"), inside},
		"a missing tail past it":               {filepath.Join(toHome, "bd-not-yet", "files"), inside},
		"a missing tail under an existing dir": {filepath.Join(toHome, "sub", "bd-not-yet"), inside},
		"a junction to a subdirectory":         {toSub, inside},
		"a missing tail past that junction":    {filepath.Join(toSub, "bd-not-yet"), inside},
	} {
		t.Run("into home: "+name, func(t *testing.T) {
			err := doltsecure.CheckKeptValue(tc.value, "", "")
			require.Error(t, err, "%s reaches the home %s", tc.value, home)
			require.ErrorContains(t, err, tc.want)
		})
	}

	t.Run("into a git work tree", func(t *testing.T) {
		repo := filepath.Join(t.TempDir(), "repo")
		require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o700))
		require.NoError(t, os.MkdirAll(filepath.Join(repo, "data"), 0o700))
		toData := filepath.Join(links, "to-repo-data")
		junction(t, filepath.Join(repo, "data"), toData)
		for _, v := range []string{toData, filepath.Join(toData, "bd-not-yet")} {
			err := doltsecure.CheckKeptValue(v, "", "")
			require.Error(t, err, "%s is in the git work tree %s", v, repo)
			require.ErrorContains(t, err, "git work tree")
		}
	})

	t.Run("into the workspace", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "repo")
		require.NoError(t, os.MkdirAll(ws, 0o700))
		toWs := filepath.Join(links, "to-ws")
		junction(t, ws, toWs)
		err := doltsecure.CheckKeptValue(filepath.Join(toWs, "bd-not-yet"), ws, "")
		require.Error(t, err)
		require.ErrorContains(t, err, "inside the workspace")
	})

	t.Run("to a directory that holds the workspace", func(t *testing.T) {
		parent := filepath.Join(t.TempDir(), "projects")
		ws := filepath.Join(parent, "repo")
		require.NoError(t, os.MkdirAll(ws, 0o700))
		toParent := filepath.Join(links, "to-projects")
		junction(t, parent, toParent)
		err := doltsecure.CheckKeptValue(toParent, ws, "")
		require.Error(t, err)
		require.ErrorContains(t, err, "holds the workspace")
	})

	outside, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	if rel, err := filepath.Rel(home, outside); err == nil && !strings.HasPrefix(rel, "..") {
		t.Skipf("the temp directory %s is inside the home %s here", outside, home)
	}
	toOutside := filepath.Join(links, "to-outside")
	junction(t, outside, toOutside)
	require.NoError(t, os.Mkdir(filepath.Join(outside, "imports"), 0o700))
	for name, value := range map[string]string{
		"the junction itself":                    toOutside,
		"a missing tail past it":                 filepath.Join(toOutside, "bd-not-yet"),
		"an existing ordinary directory past it": filepath.Join(toOutside, "imports"),
	} {
		t.Run("elsewhere: "+name, func(t *testing.T) {
			require.NoError(t, doltsecure.CheckKeptValue(value, "", ""))
		})
	}
}
