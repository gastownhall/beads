package doltsecure

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const (
	// baseDirName is the directory under ~/.beads that holds one private
	// directory per proxied server root.
	baseDirName = "secure-file-priv"

	// FilesDirName is the directory inside a root's private directory that
	// secure_file_priv names. Keeping it inside a private parent keeps
	// everything near it private too.
	FilesDirName = "files"
)

// homeDir is os.UserHomeDir; tests replace it.
var homeDir = os.UserHomeDir

// ParentDir is the private directory bd keeps for the server whose root (or
// state directory) is rootDir: ~/.beads/secure-file-priv/<id>, where id is
// derived from the root's absolute path, outside the workspace. It does no
// I/O; EnsureDir creates it. The home directory must be absolute: Dolt would
// resolve a relative secure_file_priv against its own working directory.
func ParentDir(rootDir string) (string, error) {
	abs, err := filepath.Abs(rootDir)
	if err != nil {
		return "", fmt.Errorf("%s: resolve %s: %w", Variable, rootDir, err)
	}
	root, _, err := Root()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(filepath.Clean(abs)))
	return filepath.Join(root, baseDirName, hex.EncodeToString(sum[:8])), nil
}

// Root is the per-user directory that holds bd's private directories:
// ~/.beads when the home directory is absolute and ~/.beads exists and can
// be written (or can be created there); otherwise (no HOME, a relative one,
// a read-only home: containers, a nix build's /homeless-shelter, a systemd
// DynamicUser or ProtectHome unit) fallback is set and it is
// <temp dir>/bd-<uid>, which EnsureDir requires to be a directory the user
// owns with mode 0700, never a symlink. It creates nothing.
func Root() (root string, fallback bool, err error) {
	if home, herr := Home(); herr == nil {
		dot := filepath.Join(home, ".beads")
		if info, serr := os.Stat(dot); serr == nil {
			if info.IsDir() && dirWritable(dot) {
				return dot, false, nil
			}
		} else if errors.Is(serr, fs.ErrNotExist) && dirWritable(home) {
			return dot, false, nil
		}
	}
	return FallbackRoot(), true, nil
}

// FallbackRoot is <temp dir>/bd-<uid>, the private per-user directory Root
// falls back to.
//
// The directory it is in is $XDG_RUNTIME_DIR when that is set to an
// absolute directory the user owns that no one else can write (a per-user
// runtime directory, emptied at logout), else $TMPDIR when that is absolute,
// else /tmp: a relative TMPDIR would name a different directory in every
// working directory.
func FallbackRoot() string {
	return filepath.Join(fallbackParent(), fmt.Sprintf("bd-%d", os.Getuid()))
}

func fallbackParent() string {
	if runtime.GOOS == "windows" {
		return os.TempDir()
	}
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" && filepath.IsAbs(d) {
		if info, err := os.Lstat(d); err == nil && info.IsDir() && info.Mode()&fs.ModeSymlink == 0 && info.Mode().Perm()&0o022 == 0 {
			if uid, ok := fileOwner(info); ok && uid == os.Getuid() {
				return filepath.Clean(d)
			}
		}
	}
	if d := os.Getenv("TMPDIR"); d != "" && filepath.IsAbs(d) {
		return filepath.Clean(d)
	}
	return "/tmp"
}

// ensureFallbackRoot creates dir (FallbackRoot) 0700, or checks it: a real
// directory (not a symlink) the user owns, with mode exactly 0700, in a temp
// directory no other user can replace it in. Anything else is refused, with
// what to remove.
func ensureFallbackRoot(dir string) error {
	tmp := filepath.Dir(dir)
	if runtime.GOOS == "windows" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("%s: create %s: %w", Variable, dir, err)
		}
		return nil
	}
	if err := checkAncestors(tmp); err != nil {
		return err
	}
	if err := mkdirPrivate(dir); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("%s: %w", Variable, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%s: %s is not a directory of bd's own (a symlink or a file); refusing to start the server: remove it", Variable, dir)
	}
	if uid, ok := fileOwner(info); ok && uid != os.Getuid() {
		return fmt.Errorf("%s: %s belongs to another user; refusing to start the server: set TMPDIR to a directory you own (or HOME to one you can write), or have it removed", Variable, dir)
	}
	if info.Mode().Perm() != 0o700 {
		return fmt.Errorf("%s: %s has mode %#o, not 0700; refusing to start the server: remove it (bd recreates it), or chmod 700 %s", Variable, dir, info.Mode().Perm(), dir)
	}
	return nil
}

// ensureRoot creates or checks root (Root): ~/.beads as below, or the
// fallback directory.
func ensureRoot(root string, fallback bool) error {
	if fallback {
		return ensureFallbackRoot(root)
	}
	if runtime.GOOS == "windows" {
		if err := os.MkdirAll(root, 0o700); err != nil {
			return fmt.Errorf("%s: create %s: %w", Variable, root, err)
		}
		return nil
	}
	// Check what holds ~/.beads before changing anything in it.
	if err := os.MkdirAll(filepath.Dir(root), 0o700); err != nil {
		return fmt.Errorf("%s: create %s: %w", Variable, filepath.Dir(root), err)
	}
	if err := checkAncestors(filepath.Dir(root)); err != nil {
		return err
	}
	if err := ensureDotBeads(root); err != nil {
		return err
	}
	return checkAncestors(root)
}

// PrivateDir creates or checks, and returns, <Root>/private: a directory only
// the user can enter (0700, owned, not a symlink) for small secrets of bd's
// own, such as the key internal/managedroot binds files with. When Root is
// inside a git work tree (a home directory kept as a dotfiles repository),
// the fallback root is used instead, so such a secret is never in a place a
// commit could pick up.
func PrivateDir() (string, error) {
	root, fallback, err := Root()
	if err != nil {
		return "", err
	}
	if !fallback {
		// Judge where ~/.beads really is: a symlinked ~/.beads into a
		// dotfiles repository is inside that work tree too.
		resolved := root
		if r, rerr := filepath.EvalSymlinks(root); rerr == nil {
			resolved = r
		}
		if inGitWorkTree(resolved) || inGitWorkTree(root) {
			root, fallback = FallbackRoot(), true
		}
	}
	if err := ensureRoot(root, fallback); err != nil {
		return "", err
	}
	dir := filepath.Join(root, "private")
	if runtime.GOOS == "windows" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("%s: create %s: %w", Variable, dir, err)
		}
		return dir, nil
	}
	if err := ensurePrivate(dir); err != nil {
		return "", err
	}
	writePrivateGitignore(dir)
	return dir, nil
}

// writePrivateGitignore keeps a .gitignore of "*" in dir, so nothing bd
// keeps there is ever picked up by a commit of a repository that holds it.
// It replaces whatever is there (a symlink included) and never writes
// through it.
func writePrivateGitignore(dir string) {
	path := filepath.Join(dir, ".gitignore")
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
		if b, rerr := os.ReadFile(path); rerr == nil && string(b) == "*\n" { //nolint:gosec // G304: fixed name in bd's private directory
			return
		}
	}
	tmp, err := os.CreateTemp(dir, ".gitignore.tmp-*")
	if err != nil {
		return
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	_, werr := tmp.WriteString("*\n")
	cerr := tmp.Close()
	if werr == nil && cerr == nil {
		_ = os.Rename(name, path)
	}
}

// Home is the user's home directory, which holds every private directory.
// It refuses one that is unset or not absolute, saying why, so a launch that
// needs it fails before it spawns anything.
func Home() (string, error) {
	home, err := homeDir()
	if err != nil {
		return "", fmt.Errorf("%s: cannot determine home directory (bd keeps the server's %s directory under ~/.beads): %w", Variable, Variable, err)
	}
	if !filepath.IsAbs(home) {
		return "", fmt.Errorf("%s: the home directory %q is not an absolute path; set HOME to an absolute path "+
			"(bd keeps the server's %s directory under ~/.beads)", Variable, home, Variable)
	}
	return filepath.Clean(home), nil
}

// Dir is the directory secure_file_priv names for the proxied server whose
// root is rootDir: FilesDirName inside ParentDir. It does no I/O.
func Dir(rootDir string) (string, error) {
	parent, err := ParentDir(rootDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, FilesDirName), nil
}

// EnsureDir creates, or checks, the private directories that hold Dir for the
// proxied server whose root is rootDir, and returns Dir. bd calls it at every
// launch. Every directory from / down to ~/.beads (and, through any symlink,
// the directory it resolves to) must belong to root or the current user and
// be writable by no other user unless it has the sticky bit. Each of
// ~/.beads/secure-file-priv and ParentDir must be a real directory (not a
// symlink) that the current user owns, and that no other user can write; one
// only readable by others is restricted to 0700. Nothing in
// ParentDir, nor directly in Dir, may be a symlink or belong to another user.
// It refuses (returns an error) otherwise, and never removes anything: the
// error says what to delete. Dir itself is not created, as bd creates no
// secure_file_priv directory: SQL file statements fail until the user creates
// it.
func EnsureDir(rootDir string) (string, error) {
	parent, err := ParentDir(rootDir)
	if err != nil {
		return "", err
	}
	root, fallback, err := Root()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		// No Unix owners or modes to check: the directories inherit the
		// user profile's ACL.
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return "", fmt.Errorf("%s: create %s: %w", Variable, parent, err)
		}
		return filepath.Join(parent, FilesDirName), nil
	}
	base := filepath.Dir(parent)
	if err := ensureRoot(root, fallback); err != nil {
		return "", err
	}
	for _, dir := range []string{base, parent} {
		if err := ensurePrivate(dir); err != nil {
			return "", err
		}
	}
	files := filepath.Join(parent, FilesDirName)
	if err := checkEntries(parent, files); err != nil {
		return "", err
	}
	return files, nil
}

// mkdirPrivate creates dir 0700 whatever the umask; an existing dir is left
// as it is.
func mkdirPrivate(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return fmt.Errorf("%s: create %s: %w", Variable, dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a directory needs its search bit
		return fmt.Errorf("%s: restrict %s to 0700: %w", Variable, dir, err)
	}
	return nil
}

// noticeOutput receives the one-time notices EnsureDir writes when it
// tightens a directory's mode; tests replace it.
var noticeOutput io.Writer = os.Stderr

// tightened notes, once per process per directory, that bd changed dir's
// mode from was to now.
func tightened(dir string, was, now fs.FileMode) {
	WarnOnce(noticeOutput, "tightened:"+dir, fmt.Sprintf("Note: bd restricted %s from mode %#o to %#o, so that only you can write it (bd keeps the %s directory there).\n",
		dir, was, now, Variable))
}

// ensureDotBeads creates ~/.beads 0700 when it is missing, the home directory
// too if need be. An existing ~/.beads that is a real directory the user owns
// loses any group or other write permission (a umask of 002 creates it
// group-writable); one any user can write without the sticky bit is refused.
// A symlinked ~/.beads is left as it is: checkAncestors checks where it
// points.
func ensureDotBeads(dotBeads string) error {
	if err := mkdirPrivate(dotBeads); err != nil {
		return err
	}
	info, err := os.Lstat(dotBeads)
	if err != nil {
		return fmt.Errorf("%s: %w", Variable, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return nil
	}
	if uid, ok := fileOwner(info); ok && uid != os.Getuid() {
		return nil // checkAncestors refuses it
	}
	perm := info.Mode().Perm()
	if perm&0o002 != 0 && info.Mode()&fs.ModeSticky == 0 {
		return fmt.Errorf("%s: %s can be written by any user (mode %#o); refusing to start the server: "+
			"remove group and other write permission from it (chmod go-w %s)", Variable, dotBeads, perm, dotBeads)
	}
	if perm&0o022 != 0 {
		if err := chmodNoFollow(dotBeads, info, perm&^0o022); err != nil {
			return fmt.Errorf("%s: remove group write permission from %s: %w", Variable, dotBeads, err)
		}
		tightened(dotBeads, perm, perm&^0o022)
	}
	return nil
}

// ensurePrivate creates dir 0700 when it is missing, and checks it: a
// directory, not a symlink, owned by the current user. One any user can write
// without the sticky bit is refused, since what is in it cannot be trusted;
// any other mode is restricted to 0700 (with a notice when it was
// group-writable, as a umask of 002 leaves it).
func ensurePrivate(dir string) error {
	if err := mkdirPrivate(dir); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("%s: %w", Variable, err)
	}
	if err := checkOwnedNode(dir, info); err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s: %s is not a directory; refusing to start the server: delete it, and bd creates it again", Variable, dir)
	}
	return restrictPrivate(dir, info)
}

// restrictPrivate refuses dir (info is its Lstat) when any user can write it,
// and otherwise restricts it to 0700.
func restrictPrivate(dir string, info fs.FileInfo) error {
	perm := info.Mode().Perm()
	if perm&0o002 != 0 {
		return fmt.Errorf("%s: %s is writable by any user (mode %#o), so what is in it cannot be trusted; "+
			"refusing to start the server: delete it, and bd creates it again", Variable, dir, perm)
	}
	if perm != 0o700 {
		if err := chmodNoFollow(dir, info, 0o700); err != nil {
			return fmt.Errorf("%s: restrict %s to 0700: %w", Variable, dir, err)
		}
		if perm&0o020 != 0 {
			tightened(dir, perm, 0o700)
		}
	}
	return nil
}

// checkOwnedNode refuses a symlink, or a file another user owns.
func checkOwnedNode(path string, info fs.FileInfo) error {
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s: %s is a symlink; refusing to start the server: delete it, and bd creates its own directory", Variable, path)
	}
	if uid, ok := fileOwner(info); ok && uid != os.Getuid() {
		return fmt.Errorf("%s: %s belongs to another user; refusing to start the server", Variable, path)
	}
	return nil
}

// checkEntries refuses a symlink, or an entry another user owns, directly in
// parent or in files (which may not exist). files itself must be a directory
// when it exists.
func checkEntries(parent, files string) error {
	for _, dir := range []string{parent, files} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if dir == files && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("%s: read %s: %w", Variable, dir, err)
		}
		for _, entry := range entries {
			path := filepath.Join(dir, entry.Name())
			info, err := os.Lstat(path)
			if err != nil {
				return fmt.Errorf("%s: %w", Variable, err)
			}
			if err := checkOwnedNode(path, info); err != nil {
				return err
			}
			if path == files {
				if !info.IsDir() {
					return fmt.Errorf("%s: %s is not a directory; refusing to start the server: delete it", Variable, path)
				}
				if err := restrictPrivate(path, info); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// checkAncestors checks dir and every directory above it, and, when a symlink
// is on the way, every directory of the path it resolves to: each must belong
// to root or the current user and be writable by no other user unless it has
// the sticky bit. Another user who could write one of them could replace what
// is below it after bd checked it.
func checkAncestors(dir string) error {
	if err := checkPathDirs(dir, true); err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fmt.Errorf("%s: resolve %s: %w", Variable, dir, err)
	}
	if resolved == dir {
		return nil
	}
	return checkPathDirs(resolved, false)
}

// checkPathDirs checks each component of path from / down. A symlink is
// allowed only when allowLinks is set (the resolved path is checked too), and
// then only one root or the current user owns.
func checkPathDirs(path string, allowLinks bool) error {
	path = filepath.Clean(path)
	home, _ := Home()
	var components []string
	for p := path; ; p = filepath.Dir(p) {
		components = append(components, p)
		if filepath.Dir(p) == p {
			break
		}
	}
	for i := len(components) - 1; i >= 0; i-- {
		p := components[i]
		info, err := os.Lstat(p)
		if err != nil {
			return fmt.Errorf("%s: %w", Variable, err)
		}
		uid, hasOwner := fileOwner(info)
		// In a user namespace (unshare -r, bubblewrap, a rootless
		// container) a root-owned directory shows the kernel's overflow
		// uid. Above the home directory it is trusted as root is.
		ownerOK := !hasOwner || ownerTrusted(uid, p, home)
		if info.Mode()&fs.ModeSymlink != 0 {
			if !allowLinks || !ownerOK {
				return fmt.Errorf("%s: %s is a symlink bd cannot trust; refusing to start the server", Variable, p)
			}
			continue
		}
		if !info.IsDir() {
			return fmt.Errorf("%s: %s is not a directory; refusing to start the server", Variable, p)
		}
		if !ownerOK {
			return fmt.Errorf("%s: %s belongs to another user; refusing to start the server: "+
				"keep ~/.beads in directories only you (or root) own", Variable, p)
		}
		perm := info.Mode().Perm()
		if perm&0o022 == 0 || info.Mode()&fs.ModeSticky != 0 {
			continue
		}
		if perm&0o002 != 0 {
			return fmt.Errorf("%s: %s can be written by other users (mode %#o); refusing to start the server: "+
				"remove group and other write permission from it (chmod go-w %s)", Variable, p, perm, p)
		}
		if gid, ok := fileGroup(info); !ok || !privateGroup(gid) {
			return fmt.Errorf("%s: %s can be written by other users through its group (mode %#o); refusing to start the server: "+
				"remove group write permission from it (chmod g-w %s)", Variable, p, perm, p)
		}
	}
	return nil
}

// CheckOperatorValue refuses a secure_file_priv value an operator's config
// sets that cannot confine anything: one that is not a string, not an
// absolute path (Dolt resolves a relative one against its working
// directory), or the file system root.
func CheckOperatorValue(value any) error {
	s, ok := value.(string)
	if !ok {
		return fmt.Errorf("the config sets %s to %v, which is not a directory path; set it to an absolute directory, "+
			"or leave it out and bd sets its own", Variable, value)
	}
	if !filepath.IsAbs(s) {
		return fmt.Errorf("the config sets %s to %q, which is not an absolute path; set it to an absolute directory, "+
			"or leave it out and bd sets its own", Variable, s)
	}
	if filepath.Dir(filepath.Clean(s)) == filepath.Clean(s) {
		return fmt.Errorf("the config sets %s to %q, the file system root, which confines nothing; "+
			"set it to a directory of its own, or leave it out and bd sets its own", Variable, s)
	}
	return nil
}

// WideValue reports why an absolute secure_file_priv value is wide enough
// to warn about, or "" when it is not: the home directory or one that holds
// it, a directory other users can write, or (except on Windows) one in a
// directory other users can write. It reads the file system only to stat
// value and the directory that holds it.
func WideValue(value string) string {
	clean := filepath.Clean(value)
	if info, err := os.Stat(clean); err == nil && info.IsDir() && info.Mode().Perm()&0o022 != 0 {
		return "other users can write it"
	}
	// The server takes a file as inside the value when the file's path
	// starts with the value's text, so a directory someone else creates
	// beside it with a longer name (<value>-x) counts as inside it.
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(filepath.Dir(clean)); err == nil && info.Mode().Perm()&0o022 != 0 && !groupWritableOnlyByMe(info) {
			return "other users can write the directory that holds it, and a directory created there whose name starts with this one's counts as inside it"
		}
	}
	if home, err := Home(); err == nil {
		if rel, err := filepath.Rel(clean, home); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "it is your home directory or holds it"
		}
	}
	return ""
}

// warned holds the keys WarnOnce has written in this process.
var warned sync.Map

// WarnOnce writes msg to w the first time it is called for key in this
// process.
func WarnOnce(w io.Writer, key, msg string) {
	if _, done := warned.LoadOrStore(key, true); done {
		return
	}
	_, _ = io.WriteString(w, msg)
}

// groupFile and passwdFile are read (never written) by privateGroup; tests
// replace them.
var (
	groupFile  = "/etc/group"
	passwdFile = "/etc/passwd"
)

// privateGroup reports whether gid is the current user's primary group and
// no other user belongs to it: /etc/group lists no other member, and no
// other /etc/passwd entry has it as its primary group. A group-writable
// directory of such a group (a umask of 002 with per-user groups) is
// writable by the user alone.
func privateGroup(gid int) bool {
	if gid != os.Getgid() {
		return false
	}
	me, err := user.Current()
	if err != nil {
		return false
	}
	id := strconv.Itoa(gid)
	groups, err := os.ReadFile(groupFile)
	if err != nil {
		return false
	}
	listed := false
	for _, line := range strings.Split(string(groups), "\n") {
		if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
			return false // NIS compat: members bd cannot see
		}
		f := strings.Split(line, ":")
		if len(f) < 4 || f[2] != id {
			continue
		}
		listed = true
		for _, m := range strings.Split(f[3], ",") {
			if m = strings.TrimSpace(m); m != "" && m != me.Username {
				return false
			}
		}
	}
	users, err := os.ReadFile(passwdFile)
	if err != nil || !listed {
		return false
	}
	found := false
	for _, line := range strings.Split(string(users), "\n") {
		if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
			return false
		}
		f := strings.Split(line, ":")
		if len(f) < 4 {
			continue
		}
		if f[0] == me.Username {
			found = true
			continue
		}
		if f[3] == id {
			return false
		}
	}
	// A group or user the files do not list (NSS, LDAP) may have members
	// bd cannot see.
	return found
}

// overflowUIDFile holds the uid a user namespace shows for an unmapped
// owner; tests replace it.
var overflowUIDFile = "/proc/sys/kernel/overflowuid"

// overflowUID is the kernel's overflow uid (65534 unless configured), or -1
// off Linux.
func overflowUID() int {
	if runtime.GOOS != "linux" {
		return -1
	}
	if body, err := os.ReadFile(overflowUIDFile); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(body))); err == nil {
			return n
		}
	}
	return 65534
}

// isStrictAncestor reports whether dir holds path and is not path itself.
func isStrictAncestor(dir, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// CheckRootParent applies the ancestor rule to dir, the directory that holds
// a server root (a workspace's .beads): one the user owns loses group write
// permission, with a one-time note (a umask of 002 makes a cloned
// repository's .beads 0775); one any user can write without the sticky bit is
// refused, and one with the sticky bit is warned about. One the user does not
// own may be group-writable only through the user's private group; anything
// else is refused with the chmod to run.
func CheckRootParent(dir string) (warning string, err error) {
	if runtime.GOOS == "windows" {
		return "", nil
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("%s: %w", Variable, err)
	}
	link := info.Mode()&fs.ModeSymlink != 0
	if link {
		if info, err = os.Stat(dir); err != nil {
			return "", fmt.Errorf("%s: %w", Variable, err)
		}
	}
	perm := info.Mode().Perm()
	if perm&0o022 == 0 {
		return "", nil
	}
	uid, hasOwner := fileOwner(info)
	mine := !hasOwner || uid == os.Getuid()
	switch {
	case perm&0o002 != 0 && info.Mode()&fs.ModeSticky != 0:
		return fmt.Sprintf("Warning: the server root's directory %s is one any user can create entries in; "+
			"move the root to a directory only you can write.\n", dir), nil
	case perm&0o002 != 0:
		return "", fmt.Errorf("%s: the server root's directory %s can be written by any user (mode %#o); "+
			"refusing to start the server: remove group and other write permission from it (chmod go-w %s)", Variable, dir, perm, dir)
	case mine && !link:
		if err := chmodNoFollow(dir, info, perm&^0o022); err != nil {
			return "", fmt.Errorf("%s: remove group write permission from %s: %w", Variable, dir, err)
		}
		tightened(dir, perm, perm&^0o022)
		return "", nil
	}
	if gid, ok := fileGroup(info); ok && privateGroup(gid) {
		return "", nil
	}
	return "", fmt.Errorf("%s: the server root's directory %s can be written by other users through its group (mode %#o); "+
		"refusing to start the server: remove group write permission from it (chmod g-w %s)", Variable, dir, perm, dir)
}

// KeepEnv, set to "keep", makes bd launch a proxied server with the
// secure_file_priv its config names (checked by CheckKeptValue) instead of
// bd's private directory.
const KeepEnv = "BEADS_DOLT_SECURE_FILE_PRIV"

// KeepOperatorValue reports whether KeepEnv asks to keep the config's own
// secure_file_priv.
func KeepOperatorValue() bool { return os.Getenv(KeepEnv) == "keep" }

// CheckKeptValue refuses a config's own secure_file_priv (kept by KeepEnv)
// that confines nothing (CheckOperatorValue), or that resolves, through any
// symlink, to /, to the home directory or anything in it other than
// ~/.beads, or to a directory that holds the home directory or ~/.beads,
// or that lies inside workspace (the directory that holds the server root;
// "" skips this) or holds it, or that lies inside any git work tree. It also refuses when configPath, the
// config that names the value, lies in the workspace or a git work tree: a
// repository must not choose it.
//
// A value that does not exist yet is judged where it will be made: its
// deepest existing directory is resolved and the rest joined back on
// (canonicalPath), and the home directory and the workspace are compared in
// their resolved form as well as as given. On Windows the resolution also
// expands 8.3 short names and takes each name's case from the disk, and
// paths compare without regard to case. Every directory on the value's path
// that exists is also compared by identity (os.SameFile) with the home
// directory, ~/.beads and the workspace, so a spelling no text comparison
// sees (a Windows junction or mount point, a case-insensitive macOS volume,
// a bind mount) is judged too. A value with a ".." element is refused (the
// system applies ".." after following a symlink, so the cleaned path is not
// where the server would write), and so is one whose existing part cannot
// be reached (a dangling or looping link, a directory bd cannot search, a
// file used as a directory).
func CheckKeptValue(value any, workspace, configPath string) error {
	var workspaces []string
	var wsInfo os.FileInfo
	if workspace != "" {
		workspaces = spellings(workspace)
		wsInfo, _ = os.Stat(workspace)
	}
	if configPath != "" {
		cp, err := canonicalPath(configPath)
		if err != nil {
			cp = filepath.Clean(configPath)
		}
		inWorkspace := false
		for _, ws := range workspaces {
			inWorkspace = inWorkspace || isStrictAncestor(ws, cp)
		}
		for _, d := range existingDirsOnPath(configPath) {
			inWorkspace = inWorkspace || (d.path != filepath.Clean(configPath) && sameDir(d.info, wsInfo))
		}
		if inWorkspace {
			return fmt.Errorf("%s=keep: the config %s is inside the workspace; a kept %s must come from a config outside it "+
				"(BEADS_PROXIED_SERVER_CONFIG), or unset %s", KeepEnv, configPath, Variable, KeepEnv)
		}
		if inGitWorkTree(cp) {
			return fmt.Errorf("%s=keep: the config %s is inside a git work tree; a kept %s must come from a config outside it "+
				"(BEADS_PROXIED_SERVER_CONFIG), or unset %s", KeepEnv, configPath, Variable, KeepEnv)
		}
	}
	if err := CheckOperatorValue(value); err != nil {
		return err
	}
	raw := value.(string)
	v := filepath.Clean(raw)
	refuse := func(why string) error {
		return fmt.Errorf("%s=keep: the config sets %s to %q, which %s; set it to a directory of its own outside your home "+
			"directory (or under ~/.beads) and outside any workspace, or unset %s and bd confines the server to its private directory",
			KeepEnv, Variable, v, why, KeepEnv)
	}
	// Dolt gets the value as written, and the system applies ".." after
	// following a symlink before it, so the cleaned path need not be where
	// the server writes.
	if slices.Contains(strings.Split(filepath.ToSlash(raw), "/"), "..") {
		return refuse(`has a ".." element, which the system resolves after symlinks; spell the directory without ".."`)
	}
	resolved, err := canonicalPath(v)
	if err != nil {
		return refuse(fmt.Sprintf("cannot be resolved (%v)", err))
	}
	var homes []string
	home, homeErr := Home()
	if homeErr == nil {
		homes = spellings(home)
	}
	protected := protectedDirs(homes)
	for _, p := range []string{v, resolved} {
		if filepath.Dir(p) == p {
			return refuse("resolves to the file system root")
		}
		for _, home := range homes {
			dotBeads := filepath.Join(home, ".beads")
			if samePath(p, home) || isStrictAncestor(p, home) {
				return refuse("resolves to your home directory or a directory that holds it")
			}
			if isStrictAncestor(home, p) && !isStrictAncestor(dotBeads, p) {
				return refuse("resolves inside your home directory")
			}
		}
		for _, ws := range workspaces {
			if samePath(p, ws) || isStrictAncestor(ws, p) {
				return refuse("is inside the workspace")
			}
			if isStrictAncestor(p, ws) {
				return refuse("holds the workspace, so SQL could read and write it")
			}
		}
		for _, home := range homes {
			for _, b := range spellings(filepath.Join(home, ".beads")) {
				if isStrictAncestor(p, b) {
					return refuse("holds ~/.beads, where bd keeps its private files")
				}
			}
		}
		if inGitWorkTree(p) {
			return refuse("is inside a git work tree")
		}
		// The server takes a file as inside secure_file_priv when its path
		// starts with the value's text, with no separator boundary, so a
		// value that is a leading part of the home's, ~/.beads's or the
		// workspace's text (/home/m for /home/me) admits files in them.
		// (A directory above the home is a leading part of the home's text
		// too, so the home's spellings cover those.)
		for _, home := range homes {
			for _, t := range append([]string{home}, spellings(filepath.Join(home, ".beads"))...) {
				if textPrefix(p, t) {
					return refuse("is a leading part of the text of your home directory's path, and the server compares paths as text")
				}
			}
		}
		for _, ws := range workspaces {
			if textPrefix(p, ws) {
				return refuse("is a leading part of the text of the workspace's path, and the server compares paths as text")
			}
		}
		for _, t := range protected {
			if samePath(p, t) || isStrictAncestor(t, p) || isStrictAncestor(p, t) || textPrefix(p, t) {
				return refuse(fmt.Sprintf("reaches %s, where bd keeps its own private files: it is that directory, is inside it, holds it, "+
					"or is a leading part of its path's text (the server compares paths as text)", t))
			}
		}
	}
	if homeErr == nil {
		if why := homeIdentity(v, home); why != "" {
			return refuse(why)
		}
	}
	dirs := existingDirsOnPath(v)
	for _, t := range protected {
		info, err := os.Stat(t)
		if err != nil {
			continue
		}
		reaches := len(dirs) > 0 && dirs[0].path == v && holdsByIdentity(dirs[0].info, t)
		for _, d := range dirs {
			reaches = reaches || sameDir(d.info, info)
		}
		if reaches {
			return refuse(fmt.Sprintf("reaches %s, where bd keeps its own private files: it is that directory, is inside it, or holds it", t))
		}
	}
	for _, d := range dirs {
		if sameDir(d.info, wsInfo) {
			return refuse("is inside the workspace")
		}
	}
	if workspace != "" && len(dirs) > 0 && dirs[0].path == v && holdsByIdentity(dirs[0].info, workspace) {
		return refuse("holds the workspace, so SQL could read and write it")
	}
	return nil
}

// protectedDirNames are the directories under ~/.beads that hold bd's own
// files a kept secure_file_priv must not reach: the binding key's private
// directory, the private secure_file_priv directories of every server, and
// the shared server's data (which BEADS_SHARED_SERVER_DIR may also put
// elsewhere: protectedDirs adds it).
var protectedDirNames = []string{"private", baseDirName, "shared-server"}

// protectedDirs is every spelling (as given and resolved) of the
// directories a kept secure_file_priv must not be, be inside, hold or be a
// leading part of the text of: protectedDirNames under each home's ~/.beads,
// the shared server's directory BEADS_SHARED_SERVER_DIR names
// (SharedServerDirFromEnv), and the fallback root (FallbackRoot) when it
// exists.
func protectedDirs(homes []string) []string {
	var dirs []string
	for _, home := range homes {
		for _, name := range protectedDirNames {
			dirs = append(dirs, spellings(filepath.Join(home, ".beads", name))...)
		}
	}
	if shared, _ := SharedServerDirFromEnv(); shared != "" {
		dirs = append(dirs, spellings(shared)...)
	}
	if fb := FallbackRoot(); fb != "" {
		if _, err := os.Stat(fb); err == nil {
			dirs = append(dirs, spellings(fb)...)
		}
	}
	return dirs
}

// holdsByIdentity reports whether info is the directory of a strict
// ancestor of p (os.SameFile with each directory above p on its path).
func holdsByIdentity(info os.FileInfo, p string) bool {
	for a := filepath.Dir(filepath.Clean(p)); ; a = filepath.Dir(a) {
		if ai, err := os.Stat(a); err == nil && sameDir(ai, info) {
			return true
		}
		if filepath.Dir(a) == a {
			return false
		}
	}
}

// homeIdentity is why v is refused when compared with home by identity
// rather than by spelling, or "" when it is not: v, or a directory above it
// on its path, is the home directory (other than through ~/.beads below it),
// or v is a directory that holds the home directory.
func homeIdentity(v, home string) string {
	homeInfo, err := os.Stat(home)
	if err != nil {
		return ""
	}
	beadsInfo, _ := os.Stat(filepath.Join(home, ".beads"))
	dirs := existingDirsOnPath(v)
	for _, d := range dirs {
		if d.path != v && sameDir(d.info, beadsInfo) {
			break
		}
		if sameDir(d.info, homeInfo) {
			if d.path == v {
				return "resolves to your home directory or a directory that holds it"
			}
			if under := filepath.Join(d.path, ".beads"); isStrictAncestor(under, v) {
				break // ~/.beads, not created yet, spelled through this
			}
			return "resolves inside your home directory"
		}
	}
	if len(dirs) == 0 || dirs[0].path != v {
		return ""
	}
	if holdsByIdentity(dirs[0].info, home) {
		return "resolves to your home directory or a directory that holds it"
	}
	return ""
}

// dirOnPath is a directory on a path and what os.Stat reports for it.
type dirOnPath struct {
	path string
	info os.FileInfo
}

// existingDirsOnPath is p and every directory above it on its path as
// written that os.Stat reaches (through any symlink, junction or mount
// point), deepest first.
func existingDirsOnPath(p string) []dirOnPath {
	var dirs []dirOnPath
	for d := filepath.Clean(p); ; d = filepath.Dir(d) {
		if info, err := os.Stat(d); err == nil {
			dirs = append(dirs, dirOnPath{d, info})
		}
		if filepath.Dir(d) == d {
			return dirs
		}
	}
}

// SharedServerDirEnv names the shared server's directory in place of
// ~/.beads/shared-server.
const SharedServerDirEnv = "BEADS_SHARED_SERVER_DIR"

// SharedServerDirFromEnv is the shared server's directory as
// SharedServerDirEnv sets it in bd's environment: dir is the value when it
// is an absolute path, and "" when it is unset or relative; relative is a
// relative value, which bd ignores (it would name a different directory in
// every working directory). internal/doltserver's SharedServerPath resolves
// the directory through it, so the two cannot disagree.
func SharedServerDirFromEnv() (dir, relative string) {
	d := os.Getenv(SharedServerDirEnv)
	if d == "" {
		return "", ""
	}
	if filepath.IsAbs(d) {
		return d, ""
	}
	return "", d
}

// groupWritableOnlyByMe reports whether info, a directory others cannot
// write, is group-writable only through the user's own private group (a
// umask of 002 with per-user groups), which lets no one else in.
func groupWritableOnlyByMe(info os.FileInfo) bool {
	if info.Mode().Perm()&0o002 != 0 {
		return false
	}
	gid, ok := fileGroup(info)
	return ok && privateGroup(gid)
}

// sameDir reports whether a and b, both non-nil, are the same file.
func sameDir(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b)
}

// spellings is p as given and, when it differs, as canonicalPath resolves
// it.
func spellings(p string) []string {
	clean := filepath.Clean(p)
	if r, err := canonicalPath(clean); err == nil && r != clean {
		return []string{clean, r}
	}
	return []string{clean}
}

// textPrefix reports whether p is a leading part of t's text that does not
// end at a separator in t (t is longer, and the next character of t is not
// a separator): t is not under p as a directory, but a comparison of text
// takes it for one. On Windows and macOS, whose file systems usually ignore
// case, the text compares without regard to case.
func textPrefix(p, t string) bool {
	if len(t) <= len(p) || os.IsPathSeparator(t[len(p)]) {
		return false
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(t[:len(p)], p)
	}
	return strings.HasPrefix(t, p)
}

// samePath reports whether a and b name the same path, by the platform's
// rules for comparing names (filepath.Rel's: without regard to case on
// Windows).
func samePath(a, b string) bool {
	rel, err := filepath.Rel(filepath.Clean(a), filepath.Clean(b))
	return err == nil && rel == "."
}

// canonicalPath is p, an absolute path, with its deepest existing ancestor
// (p itself when it exists) resolved through every symlink
// (filepath.EvalSymlinks, which on Windows also expands 8.3 short names and
// takes each name's case from the disk) and the part that does not exist yet
// joined back on, so a directory still to be created is judged where it
// will be. A component that exists but does not resolve (a dangling or
// looping link, a directory it cannot search, a file used as a directory) is
// an error: what lies past it cannot be known. On Windows the resolved
// part then goes through the system's own resolution (finalPath), which
// follows the junctions and mount points EvalSymlinks leaves as written or
// fails on; one that cannot be resolved that way either is kept as written
// for CheckKeptValue's identity check.
func canonicalPath(p string) (string, error) {
	d := filepath.Clean(p)
	var tail []string
	for {
		r, err := filepath.EvalSymlinks(d)
		if err == nil {
			// EvalSymlinks leaves a Windows junction or mount point as
			// written (Go does not treat one as a link); the system's
			// own resolution follows it.
			if fp, ferr := finalPath(r); ferr == nil {
				r = fp
			}
			return filepath.Join(append([]string{r}, tail...)...), nil
		}
		if _, lerr := os.Lstat(d); !errors.Is(lerr, fs.ErrNotExist) {
			// It exists. One EvalSymlinks cannot follow but the system
			// reaches as a directory (a Windows junction or mount point)
			// is resolved by the system itself (finalPath), or, failing
			// that, kept as written for CheckKeptValue's identity check. Anything else (a dangling or looping link, a directory
			// it cannot search, a file used as a directory) is an error.
			if info, serr := os.Stat(d); serr == nil && info.IsDir() {
				if fp, ferr := finalPath(d); ferr == nil {
					return filepath.Join(append([]string{fp}, tail...)...), nil
				}
				return filepath.Join(append([]string{d}, tail...)...), nil
			}
			return "", err
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", err
		}
		tail = append([]string{filepath.Base(d)}, tail...)
		d = parent
	}
}

// inGitWorkTree reports whether p or a directory above it holds .git.
func inGitWorkTree(p string) bool {
	for d := filepath.Clean(p); ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return true
		}
		if filepath.Dir(d) == d {
			return false
		}
	}
}

// ownerTrusted reports whether a directory at p owned by uid may hold the
// private directory: root's, the user's, or, strictly above the home
// directory, the kernel's overflow uid (how a root-owned directory shows
// inside a user namespace).
func ownerTrusted(uid int, p, home string) bool {
	return uid == 0 || uid == os.Getuid() ||
		(uid == overflowUID() && inUserNamespace() && home != "" && isStrictAncestor(p, home))
}

// uidMapFile is the current process's uid map; tests replace it.
var uidMapFile = "/proc/self/uid_map"

// inUserNamespace reports whether this process runs in a user namespace other
// than the initial one, whose uid map is the identity "0 0 4294967295"; only
// there does a root-owned directory show the overflow uid.
func inUserNamespace() bool {
	body, err := os.ReadFile(uidMapFile)
	if err != nil {
		return false
	}
	f := strings.Fields(string(body))
	return !(len(f) == 3 && f[0] == "0" && f[1] == "0" && f[2] == "4294967295")
}
