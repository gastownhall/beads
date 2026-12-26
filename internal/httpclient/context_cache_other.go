//go:build !unix

package httpclient

import (
	"fmt"
	"io"
	"os"
)

// readPrivateCacheFile reads at most limit bytes of path, which must be a
// regular file and not a symlink, and must still be the same file once
// opened. This platform has no unix ownership or mode bits to check; the file
// lives under the per-user cache directory.
func readPrivateCacheFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", path)
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("%s: larger than %d bytes", path, limit)
	}
	f, err := os.Open(path) //nolint:gosec // G304: path is built from the user cache dir and a digest
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // read-only fd
	// The Lstat and the Open are two lookups: check that what was opened is
	// the regular file that was checked, not something swapped in between.
	opened, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("%s: changed while it was opened", path)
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

// ensurePrivateCacheDir requires dir to be a real directory (not a symlink),
// creating it when create is set.
func ensurePrivateCacheDir(dir string, create bool) error {
	info, err := os.Lstat(dir)
	if os.IsNotExist(err) && create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		info, err = os.Lstat(dir)
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%s: not a directory", dir)
	}
	return nil
}
