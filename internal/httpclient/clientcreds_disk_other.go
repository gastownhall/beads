//go:build !unix

package httpclient

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
)

var errCCSymlink = errors.New("is a symbolic link or a reparse point")

// ccOpen opens a disk-cache path, refusing one whose last element is a
// symbolic link, a junction or another reparse point (Go reports a junction
// as ModeIrregular). There is no O_NOFOLLOW here, so the check is an Lstat
// before the open; the disk cache is used only inside the user's profile
// (ccPlatformProblem), whose default ACL keeps other users from swapping it.
func ccOpen(path string, flag int, perm os.FileMode) (*os.File, error) {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return nil, &os.PathError{Op: "open", Path: path, Err: errCCSymlink}
	}
	return os.OpenFile(path, flag, perm) //nolint:gosec // G304: the path is under the user's own credentials directory
}

// ccOwnerProblem has no owner or mode bits to check on this platform, and bd
// has no ACL check yet; ccPlatformProblem limits the disk cache instead.
func ccOwnerProblem(os.FileInfo) string { return "" }

// ccPlatformProblem allows the disk cache on Windows only when the private
// dir is inside the user's profile directory, whose default ACL is per-user.
func ccPlatformProblem(privateDir string) string {
	if runtime.GOOS != "windows" {
		return "is not supported on this platform"
	}
	if !underUserProfile(privateDir) && !sameUserProfile(privateDir) {
		return "is not used because it is outside your user profile, and bd cannot check its access on this platform"
	}
	return ""
}

// sameUserProfile reports whether dir is %USERPROFILE% itself, which
// qualifies for the disk cache as any directory inside it does.
func sameUserProfile(dir string) bool {
	profile := os.Getenv("USERPROFILE")
	if profile == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(profile), filepath.Clean(dir))
	return err == nil && rel == "."
}

// ccDirWritable cannot be predicted without an ACL check here; a request
// that cannot write falls back with a warning.
func ccDirWritable(string) bool { return true }

// ccLinkUnsupported: any hard-link failure other than an existing hmac.key
// falls back to creating it directly (FAT and some network shares have no
// hard links).
func ccLinkUnsupported(err error) bool { return !errors.Is(err, os.ErrExist) }
