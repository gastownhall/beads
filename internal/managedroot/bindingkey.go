package managedroot

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/steveyegge/beads/internal/doltsecure"
	"github.com/steveyegge/beads/internal/lockfile"
)

// bindingKeyName is the per-user key file binding MACs are made under. It
// lives in bd's private per-user directory (doltsecure.PrivateDir:
// ~/.beads/private, or <temp dir>/bd-<uid>/private when the home directory
// is unusable or a git work tree), a 0700 directory bd checks at every use.
// It holds 32 random bytes, hex-encoded, mode 0600. No error or log line
// carries it.
const bindingKeyName = "root-binding.key"

const bindingKeyBytes = 32

// BindingKeyPath is where this user's binding key lives, creating and
// checking the private directory that holds it.
func BindingKeyPath() (string, error) {
	dir, err := doltsecure.PrivateDir()
	if err != nil {
		return "", fmt.Errorf("root password: the binding key's directory: %w", err)
	}
	return filepath.Join(dir, bindingKeyName), nil
}

// bindingKey reads this user's binding key, creating it when it does not
// exist yet: random, written to a private temp file that is synced and
// linked into place (an O_EXCL single write where the filesystem has no hard
// links, with a reader waiting briefly for the writer), so concurrent
// creators agree on one key. An existing key must be this user's regular
// file, not a symlink.
func bindingKey() ([]byte, error) {
	// Before anything is created or read under the home directory.
	if err := refuseForeignHome(); err != nil {
		return nil, err
	}
	path, err := BindingKeyPath()
	if err != nil {
		return nil, err
	}
	key, err := readOrCreateBindingKey(path)
	if errors.Is(err, os.ErrNotExist) {
		// Another process set a loose key aside between the link and the
		// read: once more, which reads (or links) the key replacing it.
		key, err = readOrCreateBindingKey(path)
	}
	return key, err
}

func readOrCreateBindingKey(path string) ([]byte, error) {
	// A concurrent creator on a file system without hard links creates the
	// file before it writes it: wait for it rather than fail.
	if key, err := readBindingKeySettled(path); err == nil {
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	dir := filepath.Dir(path)
	buf := make([]byte, bindingKeyBytes)
	if _, err := rand.Read(buf); err != nil {
		return nil, fmt.Errorf("root password: generate the binding key: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "."+bindingKeyName+".tmp-*")
	if err != nil {
		return nil, fmt.Errorf("root password: create the binding key: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := writeKeyFile(tmp, hex.EncodeToString(buf)); err != nil {
		return nil, err
	}
	if err := linkFile(tmpName, path); err != nil && !errors.Is(err, os.ErrExist) {
		if !linkUnsupported(err) {
			return nil, fmt.Errorf("root password: install the binding key at %s: %w", path, err)
		}
		f, cerr := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: fixed name in bd's private directory
		if cerr == nil {
			if werr := writeKeyFile(f, hex.EncodeToString(buf)); werr != nil {
				_ = os.Remove(path)
				return nil, werr
			}
		} else if !errors.Is(cerr, os.ErrExist) {
			return nil, fmt.Errorf("root password: create the binding key at %s: %w", path, cerr)
		}
	}
	syncDir(dir)
	return readBindingKeySettled(path)
}

// readBindingKeySettled is readBindingKey, waiting briefly while a
// concurrent creator (O_EXCL, no hard links) is still writing the key or
// another process is replacing a loose one.
func readBindingKeySettled(path string) ([]byte, error) {
	deadline := time.Now().Add(settleWait)
	for {
		key, err := readBindingKey(path)
		if err == nil || !(errors.Is(err, errKeyMalformed) || errors.Is(err, errFileChanged)) || time.Now().After(deadline) {
			return key, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

var errKeyMalformed = errors.New("malformed")

// refuseForeignHome refuses to create a key when bd runs as root with
// another user's home (sudo -E): the key would be root's file in that
// user's directory.
func refuseForeignHome() error {
	if runtime.GOOS == "windows" || os.Geteuid() != 0 {
		return nil
	}
	root, fallback, err := doltsecure.Root()
	if err != nil || fallback {
		return nil
	}
	info, err := os.Stat(filepath.Dir(root))
	if err != nil {
		return nil
	}
	if uid, ok := fileOwnerUID(info); ok && uid != 0 {
		return fmt.Errorf("root password: bd is running as root with another user's home directory (%s; sudo -E?); "+
			"run bd as that user, or as root with root's own HOME (sudo -H)", filepath.Dir(root))
	}
	return nil
}

var keyModeNoticed sync.Map

// readBindingKey reads and checks the key at path. A key found with a
// looser mode is removed (os.ErrNotExist: the caller makes a new one), with
// a one-time note, unless the file system keeps no modes, where it is used
// with a one-time warning (bd's private directory holding it is 0700).
func readBindingKey(path string) ([]byte, error) {
	data, info, err := readPrivateFileInfo(path, 1<<10)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, errFileChanged) {
			return nil, err
		}
		return nil, fmt.Errorf("root password: the binding key %s cannot be used (%s); remove it and bd makes a new one", path, keyReadReason(err))
	}
	if runtime.GOOS != "windows" {
		// info is the file the key was read from.
		if info.Mode().Perm()&0o077 != 0 {
			if !modesIgnored(filepath.Dir(path), info) {
				// Someone may have read it while it was open: make a new
				// one. Files bound under the old key are re-bound (once per
				// root) where the server's privileges file agrees.
				if err := setLooseKeyAside(path, info); err != nil {
					return nil, fmt.Errorf("root password: the binding key %s has mode %04o; remove it and bd makes a new one: %w", path, info.Mode().Perm(), err)
				}
				noteKeyOnce(path, fmt.Sprintf("Note: bd's binding key %s had mode %04o, so bd made a new one.\n", path, info.Mode().Perm()))
				return nil, os.ErrNotExist
			}
			noteKeyOnce(path, fmt.Sprintf("Warning: bd's binding key %s has mode %04o on a file system that keeps no modes; "+
				"it is used because bd's private directory holding it is open to you only.\n", path, info.Mode().Perm()))
		}
	}
	first, _, _ := strings.Cut(string(data), "\n")
	key, err := hex.DecodeString(strings.TrimSpace(first))
	if err != nil || len(key) != bindingKeyBytes {
		return nil, fmt.Errorf("root password: the binding key %s is %w; remove it and bd makes a new one", path, errKeyMalformed)
	}
	return key, nil
}

// setLooseKeyAside takes the loose key (loose, the file just read) out of
// path: under a lock in the key's directory, and only while path is still
// that file, it is renamed aside and removed. Of several processes that
// found it, one takes it; the others leave alone the new key that may
// already be in its place, and all go on to read or link a new one.
func setLooseKeyAside(path string, loose os.FileInfo) error {
	lock, err := openLockFile(path + ".lock")
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err := lockfile.FlockExclusiveBlocking(lock); err != nil {
		return err
	}
	defer func() { _ = lockfile.FlockUnlock(lock) }()
	// Still the loose file (a new key may reuse its inode number, but it
	// is not loose).
	if cur, err := os.Lstat(path); err != nil || !os.SameFile(cur, loose) || cur.Mode().Perm()&0o077 == 0 {
		return nil
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	aside := path + ".loose-" + hex.EncodeToString(suffix[:])
	if err := os.Rename(path, aside); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	_ = os.Remove(aside)
	syncDir(filepath.Dir(path))
	return nil
}

func noteKeyOnce(path, msg string) {
	if _, seen := keyModeNoticed.LoadOrStore(path, struct{}{}); !seen {
		fmt.Fprint(os.Stderr, msg)
	}
}

// keyReadReason is err's reason without any file content.
func keyReadReason(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "not a regular file"):
		return "not a regular file"
	case strings.Contains(msg, "another user"):
		return "owned by another user"
	case strings.Contains(msg, "larger than"):
		return "too large"
	}
	return "unreadable"
}

// writeKeyFile restricts f to its owner, writes s to it, syncs and closes
// it. Its errors name the step, never the content.
func writeKeyFile(f *os.File, s string) error {
	if err := chmodFile(f, 0o600); err != nil {
		_ = f.Close()
		return fmt.Errorf("root password: chmod the binding key: %w", err)
	}
	if _, err := f.WriteString(s + "\n"); err != nil {
		_ = f.Close()
		return errors.New("root password: write the binding key failed")
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("root password: sync the binding key: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("root password: close the binding key: %w", err)
	}
	return nil
}
