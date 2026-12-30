package managedroot

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/lockfile"
)

// A file bd keeps in a managed server's root (the password file, the pending
// account audit) and the shared-root record carry a binding line: an
// HMAC-SHA256, under a per-user key only this user can read
// (bindingKey), of the file's purpose, the directory's canonical path, and
// the directory's device and inode and the file's own inode where the
// platform exposes them. Someone who cannot read the key cannot write a
// line that verifies, however much of the rest they can see or predict, so
// a file a clone, a checkout or another local user put in the root is not
// taken for one bd wrote there. Moving the directory (its path changes) or
// copying the file unbinds it; EnsureBound then keeps a password the
// server's privileges file already gives root, and says so.
const bindingPrefix = "bound "

// Binding purposes.
const (
	purposeRootPassword = "root_password"
	purposePendingAudit = "pending_audit"
	// PurposeSharedRoot is the shared-root record's purpose
	// (internal/doltserver).
	PurposeSharedRoot = "shared_root"
	// PurposePasswordlessNotice is the passwordless-root notice record's
	// purpose (internal/storage/dbproxy/server).
	PurposePasswordlessNotice = "passwordless_notice"
)

// BindingMAC is the hex MAC binding a file of purpose, whose own FileInfo is
// file, to the directory dir. It fails when the key cannot be read or made;
// the error never carries the key.
func BindingMAC(purpose, dir string, file os.FileInfo) (string, error) {
	key, err := bindingKey()
	if err != nil {
		return "", err
	}
	canon, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("root password: resolve %s: %w", dir, err)
	}
	if abs, aerr := filepath.Abs(canon); aerr == nil {
		canon = abs
	}
	info, err := os.Stat(canon)
	if err != nil {
		return "", fmt.Errorf("root password: stat %s: %w", dir, err)
	}
	ident := ""
	if dev, ino, ok := fileIdentity(info); ok {
		ident = fmt.Sprintf("%d:%d", dev, ino)
	}
	fileIdent := ""
	if file != nil {
		if _, fino, ok := fileIdentity(file); ok {
			fileIdent = fmt.Sprintf("%d", fino)
		}
	}
	m := hmac.New(sha256.New, key)
	_, _ = m.Write([]byte("bd binding v2\x00" + purpose + "\x00" + filepath.Clean(canon) + "\x00" + ident + "\x00" + fileIdent))
	return hex.EncodeToString(m.Sum(nil)), nil
}

// BindingMatches reports, in constant time, whether got is the MAC
// BindingMAC gives for purpose, dir and file.
func BindingMatches(purpose, dir string, file os.FileInfo, got string) bool {
	want, err := BindingMAC(purpose, dir, file)
	if err != nil {
		return false
	}
	return hmac.Equal([]byte(want), []byte(got))
}

// bindingLine is the line a file of purpose in dir whose own FileInfo is
// file carries ("bound unavailable" when the key cannot be had; such a file
// never verifies).
func bindingLine(purpose, dir string, file os.FileInfo) string {
	mac, err := BindingMAC(purpose, dir, file)
	if err != nil {
		return bindingPrefix + "unavailable"
	}
	return bindingPrefix + "v2 " + mac
}

// isBound reports whether line, the binding line of the file of purpose at
// path, binds it to rootDir.
func isBound(purpose, rootDir, path, line string) bool {
	file, err := os.Lstat(path)
	return err == nil && isBoundFile(purpose, rootDir, file, line)
}

// isBoundFile reports whether line binds the file of purpose whose own
// FileInfo is file (the file line was read from) to rootDir.
func isBoundFile(purpose, rootDir string, file os.FileInfo, line string) bool {
	mac, ok := strings.CutPrefix(line, bindingPrefix+"v2 ")
	return ok && BindingMatches(purpose, rootDir, file, mac)
}

// ErrUnbound reports a password file in a root that bd did not create
// there.
var ErrUnbound = errors.New("was not created by bd for this directory")

// Stored is the root password bd keeps in the Dolt data directory rootDir.
// It is "" when there is no such file, which is the case for a data
// directory no proxied-server workspace ever served. A file that exists but
// is unsafe, malformed, or not bound to rootDir (ErrUnbound) is not used:
// the error says why.
func Stored(rootDir string) (string, error) {
	if rootDir == "" {
		return "", nil
	}
	pw, line, err := readPasswordFile(Path(rootDir))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !isBound(purposeRootPassword, rootDir, Path(rootDir), line) {
		forget(pw)
		return "", fmt.Errorf("root password: %s %w", Path(rootDir), ErrUnbound)
	}
	return pw, nil
}

// EnsureBound is Ensure for the server rooted at rootDir whose privileges
// file is consulted through holds. An existing password file bd created there is used. One
// that bd did not create there is used only when the privileges file already gives a
// root account its password (a restored or copied root, whose server knows
// it): the file is then rewritten bound to rootDir. Any other is moved aside
// (FileName.unbound-<time>, never read again) and a new password is
// created, so a password someone else chose never becomes the root
// account's. holds reports whether the server's privileges file gives a
// root account a password (nil: nothing to consult).
//
// bd processes with different binding keys (two HOMEs) that open one root
// each see the file the other bound as not bound to them, and re-bind it in
// turn. So a file that is not bound to this key is re-bound or moved aside
// only under the root's password lock (FileName.lock), on one read of the
// file: the very password that read found, and the server holds, is written
// back (a temp file renamed over it), and only the file that read judged is
// moved aside. A read that meets a concurrent replacement decides nothing:
// the file is looked at again (rebindAttempts times at most, after which
// EnsureBound fails and leaves it as it is), so an empty or partial password
// is never written and a password the server has is never moved aside.
func EnsureBound(rootDir string, holds func(password string) bool) (password string, created bool, err error) {
	if _, kerr := bindingKey(); kerr != nil {
		return "", false, kerr
	}
	path := Path(rootDir)
	if _, lerr := os.Lstat(path); lerr != nil {
		return ensureNew(rootDir, path)
	}
	pw, line, rerr := readPasswordFile(path)
	if rerr == nil && isBound(purposeRootPassword, rootDir, path, line) {
		return pw, false, nil
	}
	if rerr == nil {
		forget(pw)
	}
	return ensureBoundLocked(rootDir, path, holds)
}

// rebindAttempts bounds how many times EnsureBound looks again at a password
// file that changed while it decided whether to re-bind it or set it aside.
// Under the lock only a process that does not take it (an older bd) changes
// the file, so a second look nearly always settles it.
const rebindAttempts = 10

// rebindRetryWait is how long EnsureBound waits before it looks again.
const rebindRetryWait = 10 * time.Millisecond

// rebindRead is the read EnsureBound decides on before it re-binds a
// password file or sets it aside (readCandidateFile); a test replaces it to
// stand in for a read that meets a concurrent replacement.
var rebindRead = readCandidateFile

// ensureBoundLocked is EnsureBound for a password file that is not bound to
// this key (or could not be read): it re-binds the file, moves it aside, or
// says why it does neither, holding the root's password lock.
func ensureBoundLocked(rootDir, path string, holds func(string) bool) (string, bool, error) {
	unlock, err := lockPasswordFile(path)
	if err != nil {
		return "", false, err
	}
	defer unlock()
	for attempt := 0; attempt < rebindAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(rebindRetryWait)
		}
		judged, lerr := os.Lstat(path)
		if lerr != nil {
			// Gone since (an older bd moved it aside, say): as for a root
			// with none.
			return ensureNew(rootDir, path)
		}
		// A process with this key may have re-bound it meanwhile, or the
		// unlocked read met a re-bind.
		pw, line, rerr := readPasswordFile(path)
		if rerr == nil && isBound(purposeRootPassword, rootDir, path, line) {
			return pw, false, nil
		}
		if rerr == nil {
			forget(pw)
		}
		cand, candLine, info, ok, cerr := rebindRead(path)
		if readRaced(rerr) || readRaced(cerr) || !stillFile(path, judged) {
			continue
		}
		if rerr != nil && ok && isBoundFile(purposeRootPassword, rootDir, info, candLine) {
			// bd's own file for this root, refused for its mode or the like:
			// say why rather than replace the password the server has.
			return "", false, rerr
		}
		if ok && serverHolds(holds, cand) {
			if werr := writeBoundPassword(rootDir, path, cand); werr != nil {
				return "", false, werr
			}
			noteRebindOnce(rootDir, path)
			got, gerr := ReadFile(path)
			if gerr == nil && got == cand {
				return got, false, nil
			}
			if gerr == nil {
				forget(got)
			} else if !readRaced(gerr) {
				return "", false, gerr
			}
			// Replaced since it was written: look again.
			continue
		}
		// Not a password the server has: set aside the file judged, unless
		// it was replaced while the privileges file was read.
		if !stillFile(path, judged) {
			continue
		}
		aside := fmt.Sprintf("%s.unbound-%d", path, time.Now().UnixNano())
		if mverr := os.Rename(path, aside); mverr != nil && !errors.Is(mverr, os.ErrNotExist) {
			return "", false, fmt.Errorf("root password: move aside %s, which bd did not create here: %w", path, mverr)
		}
		return ensureNew(rootDir, path)
	}
	return "", false, fmt.Errorf("root password: %s %w each time bd looked at it; bd left it as it is", path, errFileChanged)
}

// ensureNew is Ensure for EnsureBound, which uses only a file bound to
// rootDir.
func ensureNew(rootDir, path string) (string, bool, error) {
	pw, created, err := Ensure(rootDir)
	if err != nil {
		return "", false, err
	}
	// A concurrent caller created it (or something replaced it since):
	// it must be bound too.
	if _, line, rerr := readPasswordFile(path); rerr != nil || !isBound(purposeRootPassword, rootDir, path, line) {
		forget(pw)
		return "", false, fmt.Errorf("root password: %s %w", path, ErrUnbound)
	}
	return pw, created, nil
}

// writeBoundPassword replaces the password file at path with pw bound to
// rootDir, through a temp file renamed over it, so a concurrent reader sees
// the old file or the new one, never a partial one. It refuses to write a
// password that is not well-formed.
func writeBoundPassword(rootDir, path, pw string) error {
	if !Valid(pw) {
		return fmt.Errorf("root password: refusing to write %s %w", path, errMalformed)
	}
	return WritePrivateFileFunc(path, func(info os.FileInfo) []byte {
		return []byte(pw + "\n" + bindingLine(purposeRootPassword, rootDir, info) + "\n")
	})
}

// serverHolds reports whether holds gives a root account pw. A no is asked
// again before it is believed: the server replaces its privileges file when
// an account changes, and a read that meets the replacement says no.
func serverHolds(holds func(string) bool, pw string) bool {
	return holds != nil && (holds(pw) || holds(pw))
}

// readRaced reports whether err is a read that met a concurrent replacement
// of the file: it changed between its check and its open, or was gone by
// then.
func readRaced(err error) bool {
	return errors.Is(err, errFileChanged) || errors.Is(err, os.ErrNotExist)
}

// stillFile reports whether path is still the file judged (its FileInfo).
func stillFile(path string, judged os.FileInfo) bool {
	cur, err := os.Lstat(path)
	return err == nil && os.SameFile(judged, cur)
}

// passwordLockSuffix names the lock file beside a root's password file that
// EnsureBound holds while it re-binds the file or sets it aside. It is never
// removed: a lock file removed while held would let a second holder in. It
// is not under tempPrefix, so no sweep removes it.
const passwordLockSuffix = ".lock"

// lockPasswordFile takes the password lock of the password file at path,
// waiting for another holder, and returns its release.
func lockPasswordFile(path string) (func(), error) {
	lock, err := openLockFile(path + passwordLockSuffix)
	if err != nil {
		return nil, fmt.Errorf("root password: open the lock for %s: %w", path, err)
	}
	if err := lockfile.FlockExclusiveBlocking(lock); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("root password: lock %s: %w", path, err)
	}
	return func() {
		_ = lockfile.FlockUnlock(lock)
		_ = lock.Close()
	}, nil
}

// ReadUnbound reads the password from rootDir's password file whatever its
// binding (this user's regular file, not a symlink, any mode), without
// remembering it, for a caller that only takes that password back off an
// account. ok is false when there is no usable password.
func ReadUnbound(rootDir string) (string, bool) {
	return readCandidate(Path(rootDir))
}

// readCandidate reads the password from a file that is this user's regular
// file (not a symlink), whatever its mode, without remembering it.
func readCandidate(path string) (string, bool) {
	pw, _, ok := readCandidateLines(path)
	return pw, ok
}

// readCandidateLines is readCandidate, also returning the binding line.
func readCandidateLines(path string) (string, string, bool) {
	pw, line, _, ok, _ := readCandidateFile(path)
	return pw, line, ok
}

// readCandidateFile is readCandidateLines, also returning the FileInfo of
// the file the password was read from and the read's error (ok is false
// whenever err is not nil).
func readCandidateFile(path string) (pw, line string, info os.FileInfo, ok bool, err error) {
	data, info, err := readPrivateFileInfo(path, maxFileSize)
	if err != nil {
		return "", "", nil, false, err
	}
	first, rest, _ := strings.Cut(string(data), "\n")
	pw = strings.TrimSpace(first)
	return pw, strings.TrimSpace(rest), info, Valid(pw), nil
}

// rebindNoticeName records in a root that bd has said it re-bound its
// password, so a workspace opened from two configurations (two keys) is not
// told again on every switch.
const rebindNoticeName = ".bd_root_rebind_noticed"

func noteRebindOnce(rootDir, path string) {
	marker := filepath.Join(rootDir, rebindNoticeName)
	if _, err := os.Lstat(marker); err == nil {
		return
	}
	_ = WritePrivateFile(marker, []byte("bd has said it re-bound this root's password\n"))
	fmt.Fprintf(os.Stderr, "Note: bd kept the root password in %s, which the server's privileges file already uses, and bound it to this directory (bd did not create it here, or created it with another user configuration: a restored, copied or moved root, or another HOME).\n", path)
}

// InUse reports whether rootDir holds a root password file bd uses for the
// server rooted there: one bd bound to rootDir (EnsureBound uses it, or says
// what to fix, such as its mode), or one bound elsewhere whose password the
// server's privileges file already gives a root account (holds: a restored,
// copied or moved root, or another HOME's bd), which EnsureBound re-binds.
// A missing file is not in use, and neither is any other file (one a
// checkout or another user put there): it does not make bd give an existing
// passwordless server a password (internal/storage/dbproxy/server
// ManagesRootPassword).
func InUse(rootDir string, holds func(password string) bool) bool {
	path := Path(rootDir)
	if _, err := os.Lstat(path); err != nil {
		return false
	}
	pw, line, ok := readCandidateLines(path)
	if isBound(purposeRootPassword, rootDir, path, line) {
		return true
	}
	return ok && holds != nil && holds(pw)
}
