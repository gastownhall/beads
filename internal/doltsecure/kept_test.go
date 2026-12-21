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

// TestCheckKeptValueRefusesDotDot: the system applies ".." after following
// the symlink before it, and dolt gets the value as written, so a value
// with a ".." element is refused whatever it cleans to: <link to ~/sub>/../x
// is ~/x to the server, not <links>/x.
func TestCheckKeptValueRefusesDotDot(t *testing.T) {
	home := keptHome(t)
	sub := filepath.Join(home, "sub")
	if err := os.MkdirAll(filepath.Join(home, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	links := t.TempDir()
	toSub := filepath.Join(links, "to-sub")
	symlinkOrSkip(t, sub, toSub)
	sep := string(filepath.Separator)
	for name, value := range map[string]string{
		"an existing directory after a link":   toSub + sep + ".." + sep + "x",
		"a missing tail after a link":          toSub + sep + ".." + sep + "not-yet" + sep + "files",
		"a trailing ..":                        toSub + sep + "..",
		"a .. under an ordinary directory too": filepath.Join(t.TempDir(), "a") + sep + ".." + sep + "b",
	} {
		t.Run(name, func(t *testing.T) {
			wantKeptRefusal(t, CheckKeptValue(value, "", ""), `has a ".." element`)
		})
	}
	t.Run("a name that only starts with ..", func(t *testing.T) {
		if err := CheckKeptValue(filepath.Join(t.TempDir(), "..not-a-parent"), "", ""); err != nil {
			t.Fatalf("CheckKeptValue: %v; want it accepted", err)
		}
	})
}

// TestCheckKeptValueRefusesWhatItCannotReach: a value past an existing
// component the system cannot go through (a file used as a directory, a
// directory bd cannot search) is refused, not judged as if the rest did
// not exist yet.
func TestCheckKeptValueRefusesWhatItCannotReach(t *testing.T) {
	keptHome(t)
	t.Run("a file used as a directory", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "a-file")
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		wantKeptRefusal(t, CheckKeptValue(filepath.Join(f, "files"), "", ""), "cannot be resolved")
	})
	t.Run("a directory bd cannot search", func(t *testing.T) {
		skipOnWindows(t)
		if os.Geteuid() == 0 {
			t.Skip("root searches any directory")
		}
		locked := filepath.Join(t.TempDir(), "locked")
		if err := os.Mkdir(locked, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
		wantKeptRefusal(t, CheckKeptValue(filepath.Join(locked, "files"), "", ""), "cannot be resolved")
	})
}

// TestCheckKeptValueResolvesTheConfigPath: a config spelled through a link
// into the workspace is inside the workspace.
func TestCheckKeptValueResolvesTheConfigPath(t *testing.T) {
	keptHome(t)
	ws := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "config.yaml"), []byte("x: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "ws-link")
	symlinkOrSkip(t, ws, link)
	err := CheckKeptValue(filepath.Join(t.TempDir(), "imports"), ws, filepath.Join(link, "config.yaml"))
	wantKeptRefusal(t, err, "the config")
	wantKeptRefusal(t, err, "inside the workspace")
}

// TestCheckKeptValueJudgesTheValueAsWritten: the value as written is judged
// as well as resolved: one spelled inside the home is refused even when a
// link in it leads out.
func TestCheckKeptValueJudgesTheValueAsWritten(t *testing.T) {
	home := keptHome(t)
	out := filepath.Join(home, "link-out")
	symlinkOrSkip(t, t.TempDir(), out)
	wantKeptRefusal(t, CheckKeptValue(filepath.Join(out, "files"), "", ""), "inside your home directory")
}

// TestCheckKeptValueRefusesALeadingPartOfTheText: the server takes a file
// as inside secure_file_priv when its path starts with the value's text, so
// a value that is a leading part of the home's, ~/.beads's or the
// workspace's text (.../00 beside a home .../001) is refused; one the home
// is a leading part of (.../001x, beside it) is not.
func TestCheckKeptValueRefusesALeadingPartOfTheText(t *testing.T) {
	home := keptHome(t)
	sibling := home[:len(home)-1]
	t.Run("of the home, existing", func(t *testing.T) {
		if err := os.Mkdir(sibling, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(sibling) })
		wantKeptRefusal(t, CheckKeptValue(sibling, "", ""), "leading part of the text of your home directory's path")
	})
	t.Run("of the home, not created yet", func(t *testing.T) {
		wantKeptRefusal(t, CheckKeptValue(sibling, "", ""), "leading part of the text of your home directory's path")
	})
	t.Run("of ~/.beads where it leads elsewhere", func(t *testing.T) {
		real, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(real, "beads-store")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		symlinkOrSkip(t, target, filepath.Join(home, ".beads"))
		t.Cleanup(func() { _ = os.Remove(filepath.Join(home, ".beads")) })
		wantKeptRefusal(t, CheckKeptValue(filepath.Join(real, "beads-st"), "", ""), "leading part of the text of your home directory's path")
		if err := CheckKeptValue(filepath.Join(real, "beads-store-imports"), "", ""); err != nil {
			t.Fatalf("CheckKeptValue: %v; ~/.beads's text is a leading part of this one, not the other way", err)
		}
	})
	t.Run("of the workspace", func(t *testing.T) {
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		ws := filepath.Join(base, "repo")
		if err := os.Mkdir(ws, 0o700); err != nil {
			t.Fatal(err)
		}
		wantKeptRefusal(t, CheckKeptValue(filepath.Join(base, "rep"), ws, ""), "leading part of the text of the workspace's path")
		if err := CheckKeptValue(filepath.Join(base, "repo-imports"), ws, ""); err != nil {
			t.Fatalf("CheckKeptValue: %v; want a value beside the workspace that does not lead its text accepted", err)
		}
	})
	t.Run("the home leading the value is not refused", func(t *testing.T) {
		if err := CheckKeptValue(home+"x", "", ""); err != nil {
			t.Fatalf("CheckKeptValue: %v; want it accepted", err)
		}
	})
}

// TestCheckKeptValueRefusesAValueThatHoldsTheWorkspace: a value above the
// workspace lets SQL read and write the workspace (its .beads, the server
// root's root_password, the repository), so it is refused, as one that holds
// the home is; one that holds a ~/.beads that leads elsewhere is refused
// too. A sibling whose name only shares the start of the workspace's text
// falls to the leading-text rule instead, and one that shares none is
// accepted.
func TestCheckKeptValueRefusesAValueThatHoldsTheWorkspace(t *testing.T) {
	home := keptHome(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(base, "projects", "repo")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"its parent":      filepath.Dir(ws),
		"its grandparent": base,
	} {
		t.Run(name, func(t *testing.T) {
			wantKeptRefusal(t, CheckKeptValue(value, ws, ""), "holds the workspace")
		})
	}
	t.Run("its parent through a link", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "to-projects")
		symlinkOrSkip(t, filepath.Dir(ws), link)
		wantKeptRefusal(t, CheckKeptValue(link, ws, ""), "holds the workspace")
	})
	t.Run("a sibling sharing the start of its text", func(t *testing.T) {
		wantKeptRefusal(t, CheckKeptValue(filepath.Join(base, "projects", "re"), ws, ""), "leading part of the text of the workspace's path")
	})
	t.Run("a sibling sharing none of it", func(t *testing.T) {
		if err := CheckKeptValue(filepath.Join(base, "projects", "imports"), ws, ""); err != nil {
			t.Fatalf("CheckKeptValue: %v; want it accepted", err)
		}
	})
	t.Run("a directory that holds a ~/.beads leading elsewhere", func(t *testing.T) {
		store := filepath.Join(t.TempDir(), "outside", "beads-store")
		if err := os.MkdirAll(store, 0o700); err != nil {
			t.Fatal(err)
		}
		store, err := filepath.EvalSymlinks(store)
		if err != nil {
			t.Fatal(err)
		}
		symlinkOrSkip(t, store, filepath.Join(home, ".beads"))
		t.Cleanup(func() { _ = os.Remove(filepath.Join(home, ".beads")) })
		wantKeptRefusal(t, CheckKeptValue(filepath.Dir(store), "", ""), "holds ~/.beads")
	})
}

// TestWideValueWarnsAboutAnOpenParent: a value in a directory other users
// can write is warned about (a directory they create beside it whose name
// starts with the value's counts as inside it); one in a private directory
// is not.
func TestWideValueWarnsAboutAnOpenParent(t *testing.T) {
	skipOnWindows(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	open := filepath.Join(t.TempDir(), "open")
	mustDo(t, os.Mkdir(open, 0o700))
	mustDo(t, os.Chmod(open, 0o1777)) //nolint:gosec // G302: the open mode is the point
	for _, v := range []string{filepath.Join(open, "imports"), filepath.Join(open, "not-yet")} {
		if v == filepath.Join(open, "imports") {
			mustDo(t, os.Mkdir(v, 0o700))
		}
		if got := WideValue(v); !strings.Contains(got, "directory that holds it") {
			t.Errorf("WideValue(%s) = %q, want the open parent named", v, got)
		}
	}
	private := filepath.Join(t.TempDir(), "private")
	mustDo(t, os.Mkdir(private, 0o700))
	mustDo(t, os.Chmod(private, 0o700))
	if got := WideValue(filepath.Join(private, "imports")); got != "" {
		t.Errorf("WideValue(private/imports) = %q, want \"\"", got)
	}
}

// TestCheckKeptValueRefusesBdsOwnDirectories: ~/.beads/private (the binding
// key), ~/.beads/secure-file-priv (every server's private directory),
// ~/.beads/shared-server and the fallback root are treated like the home,
// with no ~/.beads exception: a value that is one, is inside one, holds one
// or is a leading part of one's text is refused.
func TestCheckKeptValueRefusesBdsOwnDirectories(t *testing.T) {
	home := keptHome(t)
	beads := filepath.Join(home, ".beads")
	for _, name := range []string{"private", "secure-file-priv", "shared-server"} {
		if err := os.MkdirAll(filepath.Join(beads, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	const why = "where bd keeps its own private files"
	for name, value := range map[string]string{
		"~/.beads/private":                   filepath.Join(beads, "private"),
		"inside ~/.beads/private":            filepath.Join(beads, "private", "x"),
		"a leading part of ~/.beads/private": filepath.Join(beads, "p"),
		"~/.beads/secure-file-priv":          filepath.Join(beads, "secure-file-priv"),
		"a server's own directory":           filepath.Join(beads, "secure-file-priv", "0123456789abcdef", "files"),
		"~/.beads/shared-server":             filepath.Join(beads, "shared-server"),
		"inside ~/.beads/shared-server":      filepath.Join(beads, "shared-server", "dolt"),
		"a leading part of shared-server":    filepath.Join(beads, "shared"),
	} {
		t.Run(name, func(t *testing.T) {
			wantKeptRefusal(t, CheckKeptValue(value, "", ""), why)
		})
	}
	t.Run("~/.beads/private through a link", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "to-private")
		symlinkOrSkip(t, filepath.Join(beads, "private"), link)
		wantKeptRefusal(t, CheckKeptValue(filepath.Join(link, "x"), "", ""), why)
	})
	t.Run("other directories under ~/.beads are still accepted", func(t *testing.T) {
		for _, ok := range []string{filepath.Join(beads, "imports"), filepath.Join(beads, "files-for-sql")} {
			if err := CheckKeptValue(ok, "", ""); err != nil {
				t.Errorf("CheckKeptValue(%s): %v; want it accepted", ok, err)
			}
		}
	})
}

// TestCheckKeptValueRefusesTheFallbackRoot: with the fallback root in use
// (<temp>/bd-<uid>), a value that holds it or is a leading part of its text
// is refused.
func TestCheckKeptValueRefusesTheFallbackRoot(t *testing.T) {
	skipOnWindows(t)
	keptHome(t)
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("TMPDIR", tmp)
	fb := FallbackRoot()
	if filepath.Dir(fb) != tmp {
		t.Fatalf("FallbackRoot() = %s, want it in %s", fb, tmp)
	}
	t.Run("not created: a value beside it is accepted", func(t *testing.T) {
		if err := CheckKeptValue(filepath.Join(tmp, "bd-"), "", ""); err != nil {
			t.Fatalf("CheckKeptValue: %v; with no fallback root there is nothing to reach", err)
		}
	})
	if err := os.Mkdir(fb, 0o700); err != nil {
		t.Fatal(err)
	}
	const why = "where bd keeps its own private files"
	for name, value := range map[string]string{
		"the fallback root":          fb,
		"inside it":                  filepath.Join(fb, "private"),
		"its temp directory":         tmp,
		"a leading part of its text": filepath.Join(tmp, "bd-"),
	} {
		t.Run(name, func(t *testing.T) {
			wantKeptRefusal(t, CheckKeptValue(value, "", ""), why)
		})
	}
	t.Run("a sibling that does not lead its text", func(t *testing.T) {
		if err := CheckKeptValue(filepath.Join(tmp, "imports"), "", ""); err != nil {
			t.Fatalf("CheckKeptValue: %v; want it accepted", err)
		}
	})
}

// TestWideValueIgnoresAPrivateGroupParent: a parent that is group-writable
// only through the user's own private group (umask 002) lets no one else
// in, so it is not warned about; one another user's group can write is.
func TestWideValueIgnoresAPrivateGroupParent(t *testing.T) {
	skipOnWindows(t)
	for name, tc := range map[string]struct {
		group, passwd string
		warn          bool
	}{
		"a private group": {"%[1]s:x:%[2]d:\n", "%[1]s:x:1000:%[2]d::/h:/bin/sh\n", false},
		"another member":  {"%[1]s:x:%[2]d:%[1]s,mallory\n", "%[1]s:x:1000:%[2]d::/h:/bin/sh\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			fakeAccounts(t, tc.group, tc.passwd)
			parent := filepath.Join(t.TempDir(), "data")
			mustDo(t, os.Mkdir(parent, 0o700))
			mustDo(t, os.Chmod(parent, 0o775)) //nolint:gosec // G302: a umask-002 mode is the point
			if info, err := os.Lstat(parent); err == nil {
				if gid, ok := fileGroup(info); !ok || gid != os.Getgid() {
					t.Skip("the test directory's group is not the primary group")
				}
			}
			got := WideValue(filepath.Join(parent, "dolt-files"))
			if tc.warn != (got != "") {
				t.Errorf("WideValue = %q, want a warning: %v", got, tc.warn)
			}
		})
	}
}

// TestCheckKeptValueRefusesTheConfiguredSharedServerDir: a shared server
// directory BEADS_SHARED_SERVER_DIR puts outside ~/.beads is protected like
// ~/.beads/shared-server; a relative value, which bd ignores, protects
// nothing.
func TestCheckKeptValueRefusesTheConfiguredSharedServerDir(t *testing.T) {
	keptHome(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	shared := filepath.Join(base, "shared-dolt")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Run("relative: ignored", func(t *testing.T) {
		t.Setenv(SharedServerDirEnv, "shared-dolt")
		if dir, rel := SharedServerDirFromEnv(); dir != "" || rel != "shared-dolt" {
			t.Fatalf("SharedServerDirFromEnv() = %q, %q", dir, rel)
		}
		if err := CheckKeptValue(filepath.Join(shared, "files"), "", ""); err != nil {
			t.Fatalf("CheckKeptValue: %v; a relative BEADS_SHARED_SERVER_DIR protects nothing", err)
		}
	})
	t.Setenv(SharedServerDirEnv, shared)
	const why = "where bd keeps its own private files"
	for name, value := range map[string]string{
		"the directory":              shared,
		"inside it":                  filepath.Join(shared, "dolt"),
		"its parent":                 base,
		"a leading part of its text": filepath.Join(base, "shared-d"),
	} {
		t.Run(name, func(t *testing.T) {
			wantKeptRefusal(t, CheckKeptValue(value, "", ""), why)
		})
	}
	t.Run("through a link", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "to-shared")
		symlinkOrSkip(t, shared, link)
		wantKeptRefusal(t, CheckKeptValue(filepath.Join(link, "x"), "", ""), why)
	})
	t.Run("a sibling that does not lead its text", func(t *testing.T) {
		if err := CheckKeptValue(filepath.Join(base, "imports"), "", ""); err != nil {
			t.Fatalf("CheckKeptValue: %v; want it accepted", err)
		}
	})
}
