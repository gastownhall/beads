// Package managedroot keeps the password of the root account of the Dolt
// server bd manages in proxied-server mode, and the rules for presenting it.
//
// A proxied-server workspace's server root (.beads/dolt by default) holds
// the password in FileName, mode 0600. Dolt keeps the account, with only the
// password's hash, in the privileges file of that server's config (the
// root's .doltcfg by default). Only proxied-server mode uses the password in
// this release: the migrations from proxied-server to server and
// shared-server mode take it off the account (ClearRoot) and remove the file
// (Remove), since those modes do not present it.
//
// The package is a leaf: the proxied server in
// internal/storage/dbproxy/server, the proxy and its DSN builder in
// internal/storage/dbproxy, the unit-of-work provider in internal/storage/uow
// and the reader wrappers in internal/doltserver import it, and it imports
// none of them.
package managedroot

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// FileName is the file in a managed Dolt server's data directory that holds
// the password of the server's root account. It is the one copy of the
// password: Dolt keeps only its hash.
const FileName = "root_password"

// tempPrefix starts the name of every file this package writes beside
// FileName before it is in place. A crash can leave one behind, so
// .beads/.gitignore ignores the pattern and Ensure removes stale ones.
const tempPrefix = "." + FileName + "."

// passwordBytes is the entropy of a generated password; it is stored
// hex-encoded, so the password itself is twice as long.
const passwordBytes = 32

// maxFileSize bounds how much of a password file is read.
const maxFileSize = 4096

var passwordRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// errMalformed is ReadFile's refusal of a file that does not hold a
// well-formed password. A file another caller is still writing in place
// (createInPlace) reads that way too, until the write finishes.
var errMalformed = errors.New("does not hold a well-formed password")

// Valid reports whether password has the form of a managed server's root
// password: 64 lowercase hex characters.
func Valid(password string) bool {
	return passwordRE.MatchString(password)
}

// Path is where the managed Dolt server rooted at dataDir keeps its root
// password.
func Path(dataDir string) string {
	return filepath.Join(dataDir, FileName)
}

// The filesystem calls Ensure and ReadFile make that differ by filesystem;
// tests replace them to stand in for one without hard links or modes.
var (
	linkFile  = os.Link
	chmodFile = func(f *os.File, mode os.FileMode) error { return f.Chmod(mode) }
	// exclCreatePerm is the mode Ensure's O_EXCL fallback creates a file
	// with, before its explicit chmod.
	exclCreatePerm os.FileMode = 0o600
)

// ReadFile reads a managed server's root password from path. The file must
// be a regular file (not a symlink, FIFO or device) that only its owner can
// read or write, and must hold a well-formed password. A missing file is an
// error that wraps os.ErrNotExist. No error carries the file's contents.
//
// A password ReadFile returns is remembered (see Protect), so every DSN this
// process builds with it gets the managed root's protections.
func ReadFile(path string) (string, error) {
	pw, _, err := readPasswordFile(path)
	return pw, err
}

// readPasswordFile is ReadFile, also returning the binding line the file
// carries after the password ("" when it has none).
func readPasswordFile(path string) (string, string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", "", err
	}
	if !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("root password: %s is not a regular file", path)
	}
	if err := checkPrivate(path, info); err != nil {
		return "", "", err
	}
	// O_NOFOLLOW and O_NONBLOCK (unix): a symlink or FIFO swapped in since
	// the Lstat fails the open, or opens without blocking, instead of the
	// open following or hanging on it.
	f, err := openNoFollow(path)
	if err != nil {
		return "", "", fmt.Errorf("root password: read %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	// What was opened must be the file just checked, not one swapped in
	// since the Lstat.
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return "", "", fmt.Errorf("root password: %s changed while it was being read", path)
	}
	if err := checkPrivate(path, opened); err != nil {
		return "", "", err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileSize))
	if err != nil {
		return "", "", fmt.Errorf("root password: read %s: %w", path, err)
	}
	first, rest, _ := strings.Cut(string(data), "\n")
	pw := strings.TrimSpace(first)
	if !Valid(pw) {
		return "", "", fmt.Errorf("root password: %s %w", path, errMalformed)
	}
	remember(pw, path)
	return pw, strings.TrimSpace(rest), nil
}

// checkPrivate refuses a password file other users can read or write, with
// one exception: on a filesystem that keeps no POSIX modes (FAT, exFAT, WSL
// drvfs without the metadata option, CIFS without unix extensions, vboxsf)
// every file shows a loose mode and chmod cannot change it, so refusing would
// break proxied mode for those users. There, when the file is the current
// user's own, bd accepts it with a loud one-time warning: the password, and
// the server's data files beside it, are no better protected than on bd 1.4.0
// (which kept no password at all), so accepting is no less safe than before.
// It still refuses a loose-mode file on a filesystem that does keep modes (the
// user can chmod it), a file owned by another user, and (in ReadFile) a
// symlink, a non-regular file or malformed content. Windows has no mode bits
// to check.
func checkPrivate(path string, info os.FileInfo) error {
	if runtime.GOOS == "windows" || info.Mode().Perm()&0o077 == 0 {
		return nil
	}
	mode := info.Mode().Perm()
	if ownedByMe(info) && modesIgnored(filepath.Dir(path), info) {
		warnModeless(path, mode)
		return nil
	}
	if !ownedByMe(info) {
		return fmt.Errorf("root password: %s has mode %04o and is owned by another user; bd will not use it", path, mode)
	}
	return fmt.Errorf("root password: %s has mode %04o; it must be readable and writable by its owner only (chmod 600 %s)", path, mode, path)
}

var (
	modelessWarnMu   sync.Mutex
	modelessWarnSeen = map[string]bool{}
)

// modelessWarnedMarker names the file that records bd has given the
// no-modes-filesystem warning for a password file, so it is not reprinted on
// every command (every proxied open reads the password). It sits beside the
// password file and is not under tempPrefix, so removeStaleTemps never sweeps
// it. It holds no secret.
func modelessWarnedMarker(path string) string {
	return filepath.Join(filepath.Dir(path), ".bd_root_password_modeless_warned")
}

// warnModeless warns, once per file across bd processes, that bd is using a
// root password on a filesystem that cannot keep it private. The first caller
// records it by creating modelessWarnedMarker; a later caller, here or in
// another process, finds the record and prints nothing.
func warnModeless(path string, mode os.FileMode) {
	modelessWarnMu.Lock()
	seen := modelessWarnSeen[path]
	modelessWarnSeen[path] = true
	modelessWarnMu.Unlock()
	if seen {
		return
	}
	marker := modelessWarnedMarker(path)
	f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: fixed name beside the password file; not a secret
	if errors.Is(err, os.ErrExist) {
		return // another process (or an earlier run) already warned
	}
	if err == nil {
		_, _ = f.WriteString("bd has warned that this root password is on a filesystem that keeps no modes\n")
		_ = f.Close()
	}
	//nolint:gosec // G705: a warning on stderr, not a web-output sink.
	fmt.Fprintf(os.Stderr, "Warning: the bd-managed Dolt server's root password at %s has mode %04o, and the filesystem it is on does not keep file "+
		"permissions (chmod does not change them), so other local accounts may be able to read the password, and the server's data files beside it, alike. "+
		"bd is using it anyway (this release's proxied-server mode on such a filesystem is no less exposed than before it had a password). "+
		"To protect it, put the Dolt server root on a filesystem with POSIX permissions: point dolt_data_dir (BEADS_DOLT_DATA_DIR), or for a "+
		"proxied-server workspace BEADS_PROXIED_SERVER_ROOT_PATH, at a directory on one; on WSL, mount the Windows drive with the drvfs metadata option "+
		"(/etc/wsl.conf: [automount] options = \"metadata\").\n", path, mode)
}

// modesIgnored reports whether the filesystem holding the loose-mode file at
// dir (whose info is given) ignores chmod: a file created there and chmod-ed
// to 0600 still shows group or other bits. It is a var so a filesystem seam
// test can stand in for a modeless filesystem without one. It is false when
// it cannot tell (dir not writable, say).
var modesIgnored = func(dir string, _ os.FileInfo) bool {
	f, err := os.CreateTemp(dir, tempPrefix+"modeprobe-*")
	if err != nil {
		return false
	}
	name := f.Name()
	defer func() { _ = os.Remove(name) }()
	if err := chmodFile(f, 0o600); err != nil {
		_ = f.Close()
		return false
	}
	_ = f.Close()
	probe, err := os.Lstat(name)
	return err == nil && probe.Mode().Perm()&0o077 != 0
}

// staleTempAge is how old a leftover temp file beside FileName must be
// before Ensure removes it; younger ones may belong to a concurrent Ensure.
const staleTempAge = 10 * time.Minute

// Ensure returns the root password of the managed Dolt server rooted at
// rootDir, creating it when the file does not exist yet, and reports whether
// this call created it. A new password is random. It is written to a private
// temp file and linked into place, so concurrent callers agree on one value
// and none reads a partly written file. Where the filesystem has no hard
// links (FAT, exFAT, vboxsf, some network and FUSE mounts), the file is
// created in place with O_EXCL in a single write instead, and a caller that
// finds it short or malformed waits briefly for the writer to finish. An
// existing file must pass ReadFile's checks.
func Ensure(rootDir string) (password string, created bool, err error) {
	path := Path(rootDir)
	pw, err := ReadFile(path)
	if err == nil {
		return pw, false, nil
	}
	if errors.Is(err, errMalformed) {
		// On a filesystem without hard links a concurrent caller creates
		// the file in place, so it can be seen empty or short until that
		// caller's write lands: wait for it as a caller that lost the race
		// does. A file that stays malformed is still refused.
		return readSettled(path)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	if err := os.MkdirAll(rootDir, 0o700); err != nil {
		return "", false, fmt.Errorf("root password: mkdir %s: %w", rootDir, err)
	}
	removeStaleTemps(rootDir)
	buf := make([]byte, passwordBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", false, fmt.Errorf("root password: generate: %w", err)
	}
	pw = hex.EncodeToString(buf)

	tmp, err := os.CreateTemp(rootDir, tempPrefix+"*")
	if err != nil {
		return "", false, fmt.Errorf("root password: create temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := writePrivate(tmp, pw); err != nil {
		return "", false, err
	}
	if err := linkFile(tmpName, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			// Another process created it first; use its value.
			return readSettled(path)
		}
		if !linkUnsupported(err) {
			return "", false, fmt.Errorf("root password: install %s: %w", path, err)
		}
		_ = os.Remove(tmpName)
		return createInPlace(rootDir, path, pw)
	}
	// The server records the password in its own privileges file once it
	// starts; make the file's directory entry durable first, so a crash
	// cannot leave the account with a password whose file is gone.
	syncDir(rootDir)
	// Remember it so every DSN built with it gets the managed root's
	// protections (Protect), as a password ReadFile returns is remembered.
	remember(pw, path)
	return pw, true, nil
}

// linkUnsupported reports whether a link error means the filesystem cannot
// make the hard link at all (linkUnsupportedErrnos), rather than that
// something is wrong with the paths.
func linkUnsupported(err error) bool {
	for _, errno := range linkUnsupportedErrnos {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}

// createInPlace is Ensure on a filesystem without hard links: the password
// file is created with O_EXCL, so of concurrent callers exactly one creates
// it, written in one call and synced. A caller that loses the race reads the
// winner's file, waiting briefly while it is still being written.
func createInPlace(rootDir, path, pw string) (string, bool, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, exclCreatePerm) //nolint:gosec // G304: fixed file name under the managed server's root
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return readSettled(path)
		}
		return "", false, fmt.Errorf("root password: create %s: %w", path, err)
	}
	if err := writePrivate(f, pw); err != nil {
		// Leave no empty or partial file behind for the next caller to
		// trip over.
		_ = os.Remove(path)
		return "", false, err
	}
	syncDir(rootDir)
	// Read it back through the same checks every reader applies, so a
	// filesystem that cannot keep the file private is reported here, by the
	// caller that made it, with its remedy.
	if _, err := ReadFile(path); err != nil {
		return "", false, err
	}
	return pw, true, nil
}

// writePrivate restricts f to its owner, writes pw to it in one call, syncs
// and closes it.
func writePrivate(f *os.File, pw string) error {
	name := f.Name()
	if err := chmodFile(f, 0o600); err != nil {
		_ = f.Close()
		return fmt.Errorf("root password: chmod %s: %w", name, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("root password: stat %s: %w", name, err)
	}
	if _, err := f.WriteString(pw + "\n" + bindingLine(purposeRootPassword, filepath.Dir(name), info) + "\n"); err != nil {
		_ = f.Close()
		return fmt.Errorf("root password: write %s: %w", name, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("root password: sync %s: %w", name, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("root password: close %s: %w", name, err)
	}
	return nil
}

// settleWait bounds how long readSettled waits for a concurrent creator.
const settleWait = 2 * time.Second

// readSettled reads the password file another caller created. Where it was
// created in place rather than linked, that caller may still be writing it,
// so a short or malformed read is retried for up to settleWait. Any other
// refusal (mode, symlink) is final.
func readSettled(path string) (string, bool, error) {
	deadline := time.Now().Add(settleWait)
	for {
		pw, err := ReadFile(path)
		if err == nil || !errors.Is(err, errMalformed) || time.Now().After(deadline) {
			return pw, false, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Remove deletes the root password kept in rootDir (FileName) and every
// temp file it was written through, for a caller that has taken the password
// off the server's root accounts (ClearRoot) and holds the server's locks,
// so no Ensure runs beside it. A missing file is not an error; a file that
// cannot be removed is, since it would be another copy of the password.
func Remove(rootDir string) error {
	if err := os.Remove(Path(rootDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("root password: remove %s: %w", Path(rootDir), err)
	}
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("root password: list %s: %w", rootDir, err)
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), tempPrefix) {
			continue
		}
		p := filepath.Join(rootDir, e.Name())
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("root password: remove %s: %w", p, err)
		}
	}
	syncDir(rootDir)
	return nil
}

// SweepStaleTemps removes temp files an earlier Ensure left beside the
// password file in rootDir when it was interrupted, whether or not the
// password file exists. Ensure sweeps only before it creates the file, so a
// crash between linking the file into place and removing the temp would
// otherwise leave a second name for the live password, which any backup or
// rsync of the root copies. The proxy child calls it on every start, holding
// the root lock. Temps younger than staleTempAge may belong to a concurrent
// Ensure and are kept.
func SweepStaleTemps(rootDir string) {
	removeStaleTemps(rootDir)
}

// removeStaleTemps removes temp files an earlier Ensure left beside the
// password file when it was interrupted. A linked one is a second name for
// the live password.
func removeStaleTemps(rootDir string) {
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), tempPrefix) {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || time.Since(info.ModTime()) < staleTempAge {
			continue
		}
		_ = os.Remove(filepath.Join(rootDir, e.Name()))
	}
}

// syncDir flushes dir's entries to disk, best-effort. Windows cannot fsync a
// directory.
func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	d, err := os.Open(dir) // #nosec G304 - dir is the managed server's root directory
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
