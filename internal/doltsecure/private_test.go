package doltsecure

import (
	"bytes"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func skipOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("no Unix owners or modes are checked on Windows")
	}
}

// TestDirIsOutsideTheWorkspace: the directory is in a private parent under
// ~/.beads, one per root, never under the root or its parent.
func TestDirIsOutsideTheWorkspace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	ws := t.TempDir()
	a, err := Dir(filepath.Join(ws, ".beads", "dolt"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Dir(filepath.Join(ws, "other", ".beads", "dolt"))
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Errorf("two roots share %s", a)
	}
	for _, dir := range []string{a, b} {
		if !strings.HasPrefix(dir, filepath.Join(home, ".beads", baseDirName)+string(filepath.Separator)) || filepath.Base(dir) != FilesDirName {
			t.Errorf("Dir = %s, want <home>/.beads/%s/<id>/%s", dir, baseDirName, FilesDirName)
		}
	}
}

// TestEnsureDirCreatesThePrivateParent: the base and the root's parent are
// created 0700; the files directory is not created.
func TestEnsureDirCreatesThePrivateParent(t *testing.T) {
	skipOnWindows(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	root := filepath.Join(t.TempDir(), "dolt")
	dir, err := EnsureDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := Dir(root); dir != want {
		t.Errorf("EnsureDir = %s, want %s", dir, want)
	}
	for _, p := range []string{filepath.Dir(dir), filepath.Dir(filepath.Dir(dir))} {
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: mode %v, want a 0700 directory", p, info.Mode())
		}
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Errorf("%s was created (err %v)", dir, err)
	}
	if _, err := EnsureDir(root); err != nil {
		t.Errorf("a second EnsureDir: %v", err)
	}
}

// TestEnsureDirRestrictsAReadableParent: a parent only others can read is
// restricted to 0700 and used.
func TestEnsureDirRestrictsAReadableParent(t *testing.T) {
	skipOnWindows(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	root := filepath.Join(t.TempDir(), "dolt")
	dir, err := EnsureDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(dir), 0o755); err != nil { //nolint:gosec // G302: the open mode is the point
		t.Fatal(err)
	}
	if _, err := EnsureDir(root); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Dir(dir))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Errorf("mode %v, want 0700", info.Mode().Perm())
	}
}

// TestEnsureDirRefusesWhatItCannotTrust: a symlink, a directory others can
// write, or a symlink inside, stops the launch, and nothing is removed.
func TestEnsureDirRefusesWhatItCannotTrust(t *testing.T) {
	skipOnWindows(t)
	for name, tc := range map[string]struct {
		plant func(t *testing.T, parent string)
		want  string
	}{
		"the parent is a symlink": {func(t *testing.T, parent string) {
			mustDo(t, os.MkdirAll(filepath.Dir(parent), 0o700))
			mustDo(t, os.Symlink(t.TempDir(), parent))
		}, "is a symlink"},
		"the base is a symlink": {func(t *testing.T, parent string) {
			mustDo(t, os.MkdirAll(filepath.Dir(filepath.Dir(parent)), 0o750))
			mustDo(t, os.Symlink(t.TempDir(), filepath.Dir(parent)))
		}, "is a symlink"},
		"the parent is writable by others": {func(t *testing.T, parent string) {
			mustDo(t, os.MkdirAll(parent, 0o700))
			mustDo(t, os.Chmod(parent, 0o777)) //nolint:gosec // G302: the open mode is the point
		}, "writable by any user"},
		"the parent is a file": {func(t *testing.T, parent string) {
			mustDo(t, os.MkdirAll(filepath.Dir(parent), 0o700))
			mustDo(t, os.WriteFile(parent, nil, 0o600))
		}, "not a directory"},
		"files is a symlink": {func(t *testing.T, parent string) {
			mustDo(t, os.MkdirAll(parent, 0o700))
			mustDo(t, os.Symlink("/", filepath.Join(parent, FilesDirName)))
		}, "is a symlink"},
		"another entry is a symlink": {func(t *testing.T, parent string) {
			mustDo(t, os.MkdirAll(parent, 0o700))
			mustDo(t, os.Symlink("/", filepath.Join(parent, "other")))
		}, "is a symlink"},
		"a symlink inside files": {func(t *testing.T, parent string) {
			mustDo(t, os.MkdirAll(filepath.Join(parent, FilesDirName), 0o700))
			mustDo(t, os.Symlink("/", filepath.Join(parent, FilesDirName, "sub")))
		}, "is a symlink"},
		"files is a file": {func(t *testing.T, parent string) {
			mustDo(t, os.MkdirAll(parent, 0o700))
			mustDo(t, os.WriteFile(filepath.Join(parent, FilesDirName), nil, 0o600))
		}, "not a directory"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("USERPROFILE", os.Getenv("HOME"))
			root := filepath.Join(t.TempDir(), "dolt")
			parent, err := ParentDir(root)
			if err != nil {
				t.Fatal(err)
			}
			tc.plant(t, parent)
			_, before := os.Lstat(parent)
			_, err = EnsureDir(root)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("EnsureDir = %v, want an error saying %q", err, tc.want)
			}
			if _, after := os.Lstat(parent); (before == nil) != (after == nil) {
				t.Errorf("EnsureDir changed what it refused: before %v, after %v", before, after)
			}
		})
	}
}

func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// TestInjectIntoConfigReplacesAGeneratedValue: a value bd names as its own
// earlier one (replace) is replaced by the directory, whatever its quoting;
// any other value is the operator's and stays.
func TestInjectIntoConfigReplacesAGeneratedValue(t *testing.T) {
	const old = "/ws/.beads/dolt-server-files"
	for name, tc := range map[string]struct{ raw, want string }{
		"plain": {"system_variables:\n    secure_file_priv: " + old + "\n",
			"system_variables:\n    secure_file_priv: " + q + "\n"},
		"double quoted": {"system_variables:\n  secure_file_priv: \"" + old + "\" # x\n",
			"system_variables:\n  secure_file_priv: " + q + " # x\n"},
		"single quoted, flow": {"system_variables: {secure_file_priv: '" + old + "', max_connections: 3}\n",
			"system_variables: {secure_file_priv: " + q + ", max_connections: 3}\n"},
	} {
		t.Run(name, func(t *testing.T) {
			got, changed, err := InjectIntoConfig([]byte(tc.raw), testDir, is(old))
			if err != nil || !changed || string(got) != tc.want {
				t.Fatalf("InjectIntoConfig = %q, %v, %v; want %q", got, changed, err, tc.want)
			}
		})
	}
	own := "system_variables:\n  secure_file_priv: /srv/imports\n"
	if got, changed, err := InjectIntoConfig([]byte(own), testDir, is(old)); err != nil || changed || string(got) != own {
		t.Errorf("an operator's own value came back %q, %v, %v", got, changed, err)
	}
	already := "system_variables:\n  secure_file_priv: " + q + "\n"
	if got, changed, err := InjectIntoConfig([]byte(already), testDir, is(testDir)); err != nil || changed || string(got) != already {
		t.Errorf("a config that already names the directory came back %q, %v, %v", got, changed, err)
	}
}

// TestHomeUnusableFallsBackToAPrivateTempDir: with a relative, unset or
// read-only HOME, the private directories go under <temp dir>/bd-<uid>
// (absolute, so no relative secure_file_priv is ever written), which must be
// the user's own 0700 directory: one with another mode, or a symlink, is
// refused.
func TestHomeUnusableFallsBackToAPrivateTempDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX owners and modes")
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("XDG_RUNTIME_DIR", "")
	want := filepath.Join(tmp, fmt.Sprintf("bd-%d", os.Getuid()))
	ro := t.TempDir()
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })
	for _, home := range []string{"relhome", "", ro} {
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		dir, err := EnsureDir("/ws/.beads/dolt")
		if os.Geteuid() == 0 && home == ro {
			continue // root can write a 0555 directory
		}
		if err != nil {
			t.Fatalf("EnsureDir with HOME=%q: %v", home, err)
		}
		if !strings.HasPrefix(dir, want+string(filepath.Separator)) {
			t.Errorf("EnsureDir with HOME=%q = %q, want under %q", home, dir, want)
		}
		info, err := os.Lstat(want)
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("fallback dir: %v %v", info, err)
		}
	}
	t.Setenv("HOME", "")
	if err := os.Chmod(want, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureDir("/ws/.beads/dolt"); err == nil || !strings.Contains(err.Error(), "not 0700") {
		t.Errorf("EnsureDir with a 0755 fallback dir = %v, want a refusal", err)
	}
	if err := os.RemoveAll(want); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), want); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureDir("/ws/.beads/dolt"); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("EnsureDir with a symlinked fallback dir = %v, want a refusal", err)
	}
}

// TestEnsureDirChecksAncestors: every directory above ~/.beads, and what a
// symlinked ~/.beads resolves to, must be writable by no other user unless
// it has the sticky bit.
func TestEnsureDirChecksAncestors(t *testing.T) {
	skipOnWindows(t)
	for name, tc := range map[string]struct {
		setup func(t *testing.T, home string)
		ok    bool
	}{
		"a private home": {func(t *testing.T, home string) {}, true},
		"home writable by others": {func(t *testing.T, home string) {
			mustDo(t, os.Chmod(home, 0o777)) //nolint:gosec // G302: the open mode is the point
		}, false},
		"home writable by others, sticky": {func(t *testing.T, home string) {
			mustDo(t, os.Chmod(home, 0o777|os.ModeSticky)) //nolint:gosec // G302: the open mode is the point
		}, true},
		".beads writable by others": {func(t *testing.T, home string) {
			mustDo(t, os.Mkdir(filepath.Join(home, ".beads"), 0o700))
			mustDo(t, os.Chmod(filepath.Join(home, ".beads"), 0o777)) //nolint:gosec // G302: the open mode is the point
		}, false},
		".beads a symlink to a directory others can write": {func(t *testing.T, home string) {
			shared := filepath.Join(t.TempDir(), "shared")
			mustDo(t, os.Mkdir(shared, 0o700))
			mustDo(t, os.Chmod(shared, 0o777)) //nolint:gosec // G302: the open mode is the point
			mustDo(t, os.Symlink(shared, filepath.Join(home, ".beads")))
		}, false},
		".beads a symlink to a private directory": {func(t *testing.T, home string) {
			private := filepath.Join(t.TempDir(), "private")
			mustDo(t, os.Mkdir(private, 0o700))
			mustDo(t, os.Symlink(private, filepath.Join(home, ".beads")))
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "home")
			mustDo(t, os.Mkdir(home, 0o700))
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			tc.setup(t, home)
			_, err := EnsureDir(filepath.Join(t.TempDir(), "dolt"))
			if tc.ok && err != nil {
				t.Errorf("EnsureDir = %v, want success", err)
			}
			if !tc.ok && (err == nil || !strings.Contains(err.Error(), "user")) {
				t.Errorf("EnsureDir = %v, want a refusal naming other users", err)
			}
		})
	}
}

// is reports a value equal to want.
func is(want string) func(string) bool { return func(s string) bool { return s == want } }

// TestCheckOperatorValue: a value that confines nothing is refused; a wide
// one is reported.
func TestCheckOperatorValue(t *testing.T) {
	for _, bad := range []any{"/", " ", ".", "rel/dir", "${HOME}", 7} {
		if err := CheckOperatorValue(bad); err == nil {
			t.Errorf("CheckOperatorValue(%v) = nil, want a refusal", bad)
		}
	}
	if err := CheckOperatorValue("/srv/imports"); err != nil {
		t.Errorf("CheckOperatorValue(/srv/imports) = %v", err)
	}
	skipOnWindows(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	open := filepath.Join(t.TempDir(), "open")
	mustDo(t, os.Mkdir(open, 0o700))
	mustDo(t, os.Chmod(open, 0o777)) //nolint:gosec // G302: the open mode is the point
	for _, wide := range []string{home, filepath.Dir(home), open} {
		if WideValue(wide) == "" {
			t.Errorf("WideValue(%s) = \"\", want a reason", wide)
		}
	}
	if got := WideValue(filepath.Join(home, "imports")); got != "" {
		t.Errorf("WideValue(home/imports) = %q, want \"\"", got)
	}
}

// fakeAccounts points privateGroup at group and passwd files with the given
// bodies; %[1]s is the current user's name and %[2]d its primary group.
func fakeAccounts(t *testing.T, group, passwd string) {
	t.Helper()
	me, err := user.Current()
	if err != nil {
		t.Skipf("no current user: %v", err)
	}
	dir := t.TempDir()
	g, p := filepath.Join(dir, "group"), filepath.Join(dir, "passwd")
	mustDo(t, os.WriteFile(g, []byte(fmt.Sprintf(group, me.Username, os.Getgid())), 0o600))
	mustDo(t, os.WriteFile(p, []byte(fmt.Sprintf(passwd, me.Username, os.Getgid())), 0o600))
	oldG, oldP := groupFile, passwdFile
	groupFile, passwdFile = g, p
	t.Cleanup(func() { groupFile, passwdFile = oldG, oldP })
}

// captureNotices collects what EnsureDir writes about modes it tightened.
func captureNotices(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	old := noticeOutput
	noticeOutput = &b
	t.Cleanup(func() { noticeOutput = old })
	return &b
}

// TestEnsureDirTightensWhatBdOwns: ~/.beads, the private directories and
// files, created group-writable by a umask of 002, lose group write (the
// private ones go to 0700), with one notice each, and the launch goes on.
func TestEnsureDirTightensWhatBdOwns(t *testing.T) {
	skipOnWindows(t)
	home := filepath.Join(t.TempDir(), "home")
	mustDo(t, os.Mkdir(home, 0o700))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(t.TempDir(), "dolt")
	parent, err := ParentDir(root)
	mustDo(t, err)
	for _, d := range []string{filepath.Join(home, ".beads"), filepath.Dir(parent), parent, filepath.Join(parent, FilesDirName)} {
		mustDo(t, os.Mkdir(d, 0o700))
		mustDo(t, os.Chmod(d, 0o775)) //nolint:gosec // G302: a umask-002 mode is the point
	}
	notices := captureNotices(t)
	if _, err := EnsureDir(root); err != nil {
		t.Fatalf("EnsureDir = %v, want it to tighten and go on", err)
	}
	want := map[string]os.FileMode{
		filepath.Join(home, ".beads"): 0o755, filepath.Dir(parent): 0o700, parent: 0o700, filepath.Join(parent, FilesDirName): 0o700,
	}
	for d, mode := range want {
		info, err := os.Lstat(d)
		mustDo(t, err)
		if info.Mode().Perm() != mode {
			t.Errorf("%s: mode %#o, want %#o", d, info.Mode().Perm(), mode)
		}
		if !strings.Contains(notices.String(), d+" from mode") {
			t.Errorf("no notice for %s:\n%s", d, notices.String())
		}
	}
	notices.Reset()
	if _, err := EnsureDir(root); err != nil || notices.Len() != 0 {
		t.Errorf("second EnsureDir = %v, notices %q; want success and no notice", err, notices.String())
	}
}

// TestEnsureDirCreatesPrivateWhateverTheUmask: what bd creates is 0700 even
// under a umask of 002 (the base and private directories; ~/.beads too).
func TestEnsureDirCreatesPrivateWhateverTheUmask(t *testing.T) {
	skipOnWindows(t)
	home := filepath.Join(t.TempDir(), "home")
	mustDo(t, os.Mkdir(home, 0o700))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	old := syscallUmask(0o002)
	defer syscallUmask(old)
	dir, err := EnsureDir(filepath.Join(t.TempDir(), "dolt"))
	mustDo(t, err)
	for _, d := range []string{filepath.Join(home, ".beads"), filepath.Dir(filepath.Dir(dir)), filepath.Dir(dir)} {
		info, err := os.Lstat(d)
		mustDo(t, err)
		if info.Mode().Perm() != 0o700 {
			t.Errorf("%s: mode %#o, want 0700", d, info.Mode().Perm())
		}
	}
}

// TestEnsureDirGroupWritableAncestor: a group-writable home is accepted only
// when the group is the user's primary group and nobody else is in it.
func TestEnsureDirGroupWritableAncestor(t *testing.T) {
	skipOnWindows(t)
	for name, tc := range map[string]struct {
		group, passwd string
		ok            bool
	}{
		"a private group":            {"%[1]s:x:%[2]d:\n", "%[1]s:x:1000:%[2]d::/h:/bin/sh\n", true},
		"the user listed as member":  {"%[1]s:x:%[2]d:%[1]s\n", "%[1]s:x:1000:%[2]d::/h:/bin/sh\n", true},
		"another member":             {"%[1]s:x:%[2]d:%[1]s,mallory\n", "%[1]s:x:1000:%[2]d::/h:/bin/sh\n", false},
		"another user's primary gid": {"%[1]s:x:%[2]d:\n", "%[1]s:x:1000:%[2]d::/h:/bin/sh\nmallory:x:1001:%[2]d::/m:/bin/sh\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			fakeAccounts(t, tc.group, tc.passwd)
			home := filepath.Join(t.TempDir(), "home")
			mustDo(t, os.Mkdir(home, 0o700))
			mustDo(t, os.Chmod(home, 0o775)) //nolint:gosec // G302: a umask-002 mode is the point
			if info, err := os.Lstat(home); err == nil {
				if gid, ok := fileGroup(info); !ok || gid != os.Getgid() {
					t.Skip("the test directory's group is not the primary group")
				}
			}
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			_, err := EnsureDir(filepath.Join(t.TempDir(), "dolt"))
			if tc.ok && err != nil {
				t.Errorf("EnsureDir = %v, want success", err)
			}
			if !tc.ok && (err == nil || !strings.Contains(err.Error(), "chmod g-w "+home)) {
				t.Errorf("EnsureDir = %v, want a refusal with a chmod g-w hint", err)
			}
		})
	}
	if privateGroup(os.Getgid() + 1) {
		t.Error("privateGroup accepted a group that is not the primary group")
	}
}

// TestOwnerTrusted: the overflow uid counts as root only strictly above the
// home directory.
func TestOwnerTrusted(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the overflow uid is Linux's")
	}
	f := filepath.Join(t.TempDir(), "overflowuid")
	mustDo(t, os.WriteFile(f, []byte("65534\n"), 0o600))
	old := overflowUIDFile
	overflowUIDFile = f
	m := filepath.Join(t.TempDir(), "uid_map")
	mustDo(t, os.WriteFile(m, []byte("         0       1000          1\n"), 0o600))
	oldMap := uidMapFile
	uidMapFile = m
	t.Cleanup(func() { overflowUIDFile, uidMapFile = old, oldMap })
	home := "/home/u"
	for _, tc := range []struct {
		uid  int
		p    string
		want bool
	}{
		{0, "/", true}, {os.Getuid(), "/home/u", true}, {65534, "/", true}, {65534, "/home", true},
		{65534, "/home/u", false}, {65534, "/home/u/.beads", false}, {65534, "/elsewhere", false}, {4242, "/", os.Getuid() == 4242},
	} {
		if got := ownerTrusted(tc.uid, tc.p, home); got != tc.want {
			t.Errorf("ownerTrusted(%d, %s) = %t, want %t", tc.uid, tc.p, got, tc.want)
		}
	}
}

// TestPrivateGroupFailsClosed: a group or user the files do not list, or NIS
// compat lines, are not private.
func TestPrivateGroupFailsClosed(t *testing.T) {
	for name, tc := range map[string]struct{ group, passwd string }{
		"group not listed":                     {"other:x:1:\n", "%[1]s:x:1000:%[2]d::/h:/bin/sh\n"},
		"user not listed":                      {"%[1]s:x:%[2]d:\n", "root:x:0:0::/root:/bin/sh\n"},
		"NIS group lines":                      {"%[1]s:x:%[2]d:\n+:::\n", "%[1]s:x:1000:%[2]d::/h:/bin/sh\n"},
		"NIS passwd lines":                     {"%[1]s:x:%[2]d:\n", "%[1]s:x:1000:%[2]d::/h:/bin/sh\n+::::::\n"},
		"same gid, second group with a member": {"%[1]s:x:%[2]d:\ndevs:x:%[2]d:bob\n", "%[1]s:x:1000:%[2]d::/h:/bin/sh\n"},
	} {
		t.Run(name, func(t *testing.T) {
			fakeAccounts(t, tc.group, tc.passwd)
			if privateGroup(os.Getgid()) {
				t.Error("privateGroup = true, want false")
			}
		})
	}
	fakeAccounts(t, "%[1]s:x:%[2]d:\n", "%[1]s:x:1000:%[2]d::/h:/bin/sh\n")
	if !privateGroup(os.Getgid()) {
		t.Error("privateGroup of a listed private group = false")
	}
}

// TestCheckRootParent: the directory that holds a root is tightened when the
// user owns it (umask 002 clones), refused when any user can write it, and
// warned about with the sticky bit.
func TestCheckRootParent(t *testing.T) {
	skipOnWindows(t)
	for name, tc := range map[string]struct {
		mode    os.FileMode
		want    os.FileMode
		errWant string
		warn    bool
	}{
		"private":                   {0o755, 0o755, "", false},
		"group-writable, tightened": {0o775, 0o755, "", false},
		"world-writable":            {0o777, 0o777, "chmod go-w", false},
		"sticky":                    {0o777 | os.ModeSticky, 0o777, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "beads")
			mustDo(t, os.Mkdir(dir, 0o700))
			mustDo(t, os.Chmod(dir, tc.mode)) //nolint:gosec // G302: the mode is the point
			notices := captureNotices(t)
			warning, err := CheckRootParent(dir)
			if tc.errWant != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errWant) {
					t.Fatalf("CheckRootParent = %v, want an error with %q", err, tc.errWant)
				}
				return
			}
			mustDo(t, err)
			if (warning != "") != tc.warn {
				t.Errorf("warning = %q, want one: %t", warning, tc.warn)
			}
			info, err := os.Stat(dir)
			mustDo(t, err)
			if info.Mode().Perm() != tc.want {
				t.Errorf("mode %#o, want %#o", info.Mode().Perm(), tc.want)
			}
			if tc.mode == 0o775 && !strings.Contains(notices.String(), dir) {
				t.Errorf("no notice for the tightened %s", dir)
			}
		})
	}
}

// TestOwnerTrustedOutsideAUserNamespace: with the identity uid map (the
// initial namespace), the overflow uid is just another user.
func TestOwnerTrustedOutsideAUserNamespace(t *testing.T) {
	m := filepath.Join(t.TempDir(), "uid_map")
	mustDo(t, os.WriteFile(m, []byte("         0          0 4294967295\n"), 0o600))
	old := uidMapFile
	uidMapFile = m
	t.Cleanup(func() { uidMapFile = old })
	if ownerTrusted(overflowUID(), "/", "/home/u") && overflowUID() != os.Getuid() {
		t.Error("the overflow uid is trusted outside a user namespace")
	}
}

// TestFallbackRootParent: a private $XDG_RUNTIME_DIR is preferred, then an
// absolute $TMPDIR, else /tmp (a relative TMPDIR is never used).
func TestFallbackRootParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX")
	}
	name := fmt.Sprintf("bd-%d", os.Getuid())
	run := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", run)
	t.Setenv("TMPDIR", t.TempDir())
	if got := FallbackRoot(); got != filepath.Join(run, name) {
		t.Errorf("FallbackRoot with XDG_RUNTIME_DIR = %q", got)
	}
	if err := os.Chmod(run, 0o777); err != nil {
		t.Fatal(err)
	}
	if got := FallbackRoot(); strings.HasPrefix(got, run) {
		t.Errorf("a runtime dir others can write was used: %q", got)
	}
	t.Setenv("XDG_RUNTIME_DIR", "rel")
	t.Setenv("TMPDIR", "relative/tmp")
	if got := FallbackRoot(); got != filepath.Join("/tmp", name) {
		t.Errorf("FallbackRoot with a relative TMPDIR = %q, want /tmp/%s", got, name)
	}
}

// TestPrivateDirAvoidsAGitWorkTreeAndIgnoresItsContent: with ~/.beads a
// symlink into a git work tree, the private directory is the fallback one;
// either way it holds a .gitignore of "*".
func TestPrivateDirAvoidsAGitWorkTreeAndIgnoresItsContent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX")
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("XDG_RUNTIME_DIR", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir, err := PrivateDir()
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, ".gitignore")); err != nil || string(b) != "*\n" {
		t.Errorf(".gitignore = %q, %v", b, err)
	}
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(repo, "dot-beads")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	home2 := t.TempDir()
	if err := os.Symlink(target, filepath.Join(home2, ".beads")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home2)
	t.Setenv("USERPROFILE", home2)
	dir, err = PrivateDir()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(dir, tmp+string(filepath.Separator)) {
		t.Errorf("PrivateDir with ~/.beads linked into a git work tree = %q, want under %q", dir, tmp)
	}
}
