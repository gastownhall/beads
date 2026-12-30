//go:build windows

package managedroot

import (
	"os"
	"syscall"
)

// linkUnsupportedErrnos are the CreateHardLink errors of a volume that has
// no hard links (FAT, exFAT, some network shares): ERROR_INVALID_FUNCTION,
// ERROR_NOT_SAME_DEVICE and ERROR_NOT_SUPPORTED.
var linkUnsupportedErrnos = []syscall.Errno{1, 17, 50}

// openLockFile opens (creating) a lock file.
func openLockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // G304: fixed file name in bd's private directory
}

// openNoFollow opens path read-only. ReadFile has already refused a symlink
// (Lstat), and the SameFile check after the open catches one swapped in.
func openNoFollow(path string) (*os.File, error) {
	return os.Open(path) //nolint:gosec // G304: fixed file name under the managed server's root
}

// ownedByMe is unused on Windows, which has no mode bits to check.
func ownedByMe(os.FileInfo) bool {
	return false
}

// fileIdentity has no device/inode on Windows; the fingerprint falls back to
// size and mtime only.
func fileIdentity(os.FileInfo) (dev, ino uint64, ok bool) {
	return 0, 0, false
}

// ownedOrNoOwners is true on Windows, which has no file owner bd checks
// (the file inherits its directory's access control list).
func ownedOrNoOwners(os.FileInfo) bool { return true }

// OpenNoFollowFlag is 0 on Windows: Go's os.OpenFile has no no-follow flag
// there.
const OpenNoFollowFlag = 0

// fileOwnerUID has no Unix owner to report on Windows.
func fileOwnerUID(os.FileInfo) (int, bool) { return 0, false }
