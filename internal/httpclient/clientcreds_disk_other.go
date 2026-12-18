//go:build !unix

package httpclient

import (
	"errors"
	"os"
	"runtime"
)

var errCCSymlink = errors.New("is a symbolic link")

// ccOpen opens a disk-cache path, refusing one whose last element is a
// symbolic link. There is no O_NOFOLLOW here, so the check is an Lstat
// before the open; the disk cache is used only inside the user's profile
// (ccPlatformProblem), whose default ACL keeps other users from swapping it.
func ccOpen(path string, flag int, perm os.FileMode) (*os.File, error) {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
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
	if !underUserProfile(privateDir) {
		return "is not used because it is outside your user profile, and bd cannot check its access on this platform"
	}
	return ""
}
