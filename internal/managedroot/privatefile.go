package managedroot

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// ReadPrivateFile reads a small bookkeeping file bd keeps in a managed
// server's root (the shared-root decision, the pending account audit) the
// way ReadFile reads the password: path must be a regular file, not a
// symlink, owned by this user (unix), no larger than max; it is opened
// without following a symlink and must be the file just checked. A file a
// clone, a checkout or another process put there as a link to something
// else is refused, never read through. A missing file wraps os.ErrNotExist.
func ReadPrivateFile(path string, max int64) ([]byte, error) {
	data, _, err := readPrivateFileInfo(path, max)
	return data, err
}

// errFileChanged: the file at a path was replaced between its check and
// its open.
var errFileChanged = errors.New("changed while it was being read")

// readPrivateFileInfo is ReadPrivateFile, also returning the opened file's
// info (the file the data came from).
func readPrivateFileInfo(path string, max int64) ([]byte, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if err := checkPrivateBookkeeping(path, info, max); err != nil {
		return nil, nil, err
	}
	f, err := openNoFollow(path)
	if err != nil {
		return nil, nil, fmt.Errorf("root password: read %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, nil, fmt.Errorf("root password: %s %w", path, errFileChanged)
	}
	if err := checkPrivateBookkeeping(path, opened, max); err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, nil, fmt.Errorf("root password: read %s: %w", path, err)
	}
	if int64(len(data)) > max {
		return nil, nil, fmt.Errorf("root password: %s is larger than %d bytes", path, max)
	}
	return data, opened, nil
}

func checkPrivateBookkeeping(path string, info os.FileInfo, max int64) error {
	if !info.Mode().IsRegular() {
		return fmt.Errorf("root password: %s is not a regular file", path)
	}
	if !ownedOrNoOwners(info) {
		return fmt.Errorf("root password: %s is owned by another user", path)
	}
	if info.Size() > max {
		return fmt.Errorf("root password: %s is larger than %d bytes", path, max)
	}
	return nil
}

// WritePrivateFile replaces path with data, mode 0600, through a private
// temp file in the same directory renamed over it, so a symlink (or any
// other file) planted at path is replaced, never written through. The temp
// file and the directory are synced before and after the rename.
func WritePrivateFile(path string, data []byte) error {
	return WritePrivateFileFunc(path, func(os.FileInfo) []byte { return data })
}

// WritePrivateFileFunc is WritePrivateFile with the content made from the
// temp file's own FileInfo, which is the final file's (the rename keeps the
// inode), so the content can name the file it is in.
func WritePrivateFileFunc(path string, content func(os.FileInfo) []byte) error {
	dir, base := filepath.Split(path)
	if dir == "" {
		dir = "."
	}
	tmp, err := os.CreateTemp(dir, "."+base+".tmp-*")
	if err != nil {
		return fmt.Errorf("root password: write %s: %w", path, err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("root password: write %s: %w", path, err)
	}
	info, err := tmp.Stat()
	if err != nil {
		_ = tmp.Close()
		return fmt.Errorf("root password: write %s: %w", path, err)
	}
	if _, err := tmp.Write(content(info)); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("root password: write %s: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("root password: sync %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("root password: write %s: %w", path, err)
	}
	syncDir(filepath.Clean(dir))
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("root password: write %s: %w", path, err)
	}
	syncDir(filepath.Clean(dir))
	return nil
}

// RemovePrivateFile removes path (a symlink there is removed, not its
// target). A missing file is not an error.
func RemovePrivateFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// FileIdentity is the device and inode of info; ok is false where the
// platform does not expose them (Windows).
func FileIdentity(info os.FileInfo) (dev, ino uint64, ok bool) {
	return fileIdentity(info)
}
