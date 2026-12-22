//go:build unix

package httpclient

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
)

// cacheGeteuid is the effective uid the cache's ownership checks compare
// against: os.Geteuid, replaceable in tests.
var cacheGeteuid = os.Geteuid

// readPrivateCacheFile reads at most limit bytes of path, which must be a
// regular file (not a symlink, FIFO or device) owned by the effective uid with
// no group or other permission bits. The open never follows a final symlink
// and never blocks (O_NONBLOCK, so a FIFO planted at the path does not hang
// the caller), and the checks are made on the opened descriptor, so a swap
// between check and read is not possible.
func readPrivateCacheFile(path string, limit int64) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close() //nolint:errcheck // read-only fd
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", path)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(cacheGeteuid()) { //nolint:gosec // G115: euid fits in uint32
		return nil, fmt.Errorf("%s: not owned by the current user", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s: readable or writable by group or others", path)
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("%s: larger than %d bytes", path, limit)
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("%s: larger than %d bytes", path, limit)
	}
	return raw, nil
}

// ensurePrivateCacheDir checks dir without following it: it must be a real
// directory (not a symlink) owned by the effective uid. One with group or
// other permission bits is tightened to 0700; if that fails it is refused.
// When create is set a missing directory (and its parents) is created 0700.
func ensurePrivateCacheDir(dir string, create bool) error {
	st, err := statCAPathFn(dir)
	if errors.Is(err, os.ErrNotExist) && create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		st, err = statCAPathFn(dir)
	}
	if err != nil {
		return err
	}
	if st.mode&os.ModeSymlink != 0 || !st.mode.IsDir() {
		return fmt.Errorf("%s: not a directory", dir)
	}
	if st.uid != uint32(cacheGeteuid()) { //nolint:gosec // G115: euid fits in uint32
		return fmt.Errorf("%s: not owned by the current user", dir)
	}
	if st.mode.Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a directory needs its search bit; 0700 is owner-only
			return fmt.Errorf("%s: open to group or others and cannot be tightened: %w", dir, err)
		}
	}
	return nil
}
