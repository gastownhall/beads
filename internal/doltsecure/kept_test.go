package doltsecure

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// keptHome gives the test a home of its own in the form a resolved path
// takes, and turns KeepEnv on.
func keptHome(t *testing.T) string {
	t.Helper()
	t.Setenv(KeepEnv, "keep")
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
}

func wantKeptRefusal(t *testing.T, err error, why string) {
	t.Helper()
	if err == nil {
		t.Fatalf("CheckKeptValue accepted the value; want a refusal containing %q", why)
	}
	if !strings.Contains(err.Error(), why) {
		t.Fatalf("CheckKeptValue: %v; want a refusal containing %q", err, why)
	}
}

// TestCheckKeptValueResolvesAMissingTail: a kept value that does not exist
// yet is judged where it will be created: its deepest existing directory is
// resolved through every symlink and the rest joined back on, so a directory
// still to be made through a link into the home (or the workspace) is
// refused as if it were spelled there, and one under an ordinary directory
// is accepted.
func TestCheckKeptValueResolvesAMissingTail(t *testing.T) {
	home := keptHome(t)
	links := t.TempDir()
	toHome := filepath.Join(links, "to-home")
	symlinkOrSkip(t, home, toHome)

	t.Run("a missing tail under a link to home", func(t *testing.T) {
		err := CheckKeptValue(filepath.Join(toHome, "not-yet", "files"), "", "")
		wantKeptRefusal(t, err, "inside your home directory")
	})
	t.Run("a missing tail under a link to ~/.beads is still under ~/.beads", func(t *testing.T) {
		if err := os.Mkdir(filepath.Join(home, ".beads"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := CheckKeptValue(filepath.Join(toHome, ".beads", "not-yet"), "", ""); err != nil {
			t.Fatalf("CheckKeptValue: %v; want a value under ~/.beads accepted", err)
		}
	})
	t.Run("a missing tail under a legitimate directory", func(t *testing.T) {
		if err := CheckKeptValue(filepath.Join(t.TempDir(), "not-yet", "files"), "", ""); err != nil {
			t.Fatalf("CheckKeptValue: %v; want it accepted", err)
		}
	})
	t.Run("a missing tail under a link to a legitimate directory", func(t *testing.T) {
		elsewhere := filepath.Join(links, "to-elsewhere")
		symlinkOrSkip(t, t.TempDir(), elsewhere)
		if err := CheckKeptValue(filepath.Join(elsewhere, "not-yet"), "", ""); err != nil {
			t.Fatalf("CheckKeptValue: %v; want it accepted", err)
		}
	})
	t.Run("a missing tail under a link to the workspace", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "repo") // no .git: only the workspace rule can refuse it
		if err := os.MkdirAll(filepath.Join(ws, ".beads"), 0o700); err != nil {
			t.Fatal(err)
		}
		toWs := filepath.Join(links, "to-ws")
		symlinkOrSkip(t, ws, toWs)
		err := CheckKeptValue(filepath.Join(toWs, ".beads", "not-yet"), ws, "")
		wantKeptRefusal(t, err, "inside the workspace")
	})
	t.Run("a missing tail under a dangling link", func(t *testing.T) {
		dangling := filepath.Join(links, "dangling")
		symlinkOrSkip(t, filepath.Join(home, "made-later"), dangling)
		err := CheckKeptValue(filepath.Join(dangling, "files"), "", "")
		wantKeptRefusal(t, err, "cannot be resolved")
	})
}

// TestCheckKeptValueResolvesHomeAndWorkspaceSpellings: the home and the
// workspace are compared in their resolved form too, so a HOME or a
// workspace reached through a link still holds a kept value spelled through
// its real path.
func TestCheckKeptValueResolvesHomeAndWorkspaceSpellings(t *testing.T) {
	t.Setenv(KeepEnv, "keep")
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	links := t.TempDir()

	t.Run("HOME through a link", func(t *testing.T) {
		linkedHome := filepath.Join(links, "home-link")
		symlinkOrSkip(t, real, linkedHome)
		t.Setenv("HOME", linkedHome)
		t.Setenv("USERPROFILE", linkedHome)
		err := CheckKeptValue(filepath.Join(real, "not-yet"), "", "")
		wantKeptRefusal(t, err, "inside your home directory")
	})
	t.Run("the workspace through a link", func(t *testing.T) {
		keptHome(t)
		ws := filepath.Join(real, "repo")
		if err := os.MkdirAll(ws, 0o700); err != nil {
			t.Fatal(err)
		}
		linkedWs := filepath.Join(links, "ws-link")
		symlinkOrSkip(t, ws, linkedWs)
		err := CheckKeptValue(filepath.Join(ws, "not-yet"), linkedWs, "")
		wantKeptRefusal(t, err, "inside the workspace")
	})
	t.Run("a config in the workspace through a link", func(t *testing.T) {
		keptHome(t)
		ws := filepath.Join(real, "repo2")
		if err := os.MkdirAll(ws, 0o700); err != nil {
			t.Fatal(err)
		}
		linkedWs := filepath.Join(links, "ws2-link")
		symlinkOrSkip(t, ws, linkedWs)
		err := CheckKeptValue(filepath.Join(t.TempDir(), "imports"), linkedWs, filepath.Join(ws, "config.yaml"))
		wantKeptRefusal(t, err, "inside the workspace")
	})
}

// TestCanonicalPath pins the resolution itself.
func TestCanonicalPath(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(base, "real"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	symlinkOrSkip(t, filepath.Join(base, "real"), link)
	for _, tc := range []struct{ in, want string }{
		{filepath.Join(base, "real"), filepath.Join(base, "real")},
		{link, filepath.Join(base, "real")},
		{filepath.Join(link, "a", "b"), filepath.Join(base, "real", "a", "b")},
		{filepath.Join(base, "missing", "a"), filepath.Join(base, "missing", "a")},
	} {
		got, err := canonicalPath(tc.in)
		if err != nil {
			t.Fatalf("canonicalPath(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("canonicalPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
