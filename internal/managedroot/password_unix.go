//go:build !windows

package managedroot

import (
	"os"
	"syscall"
)

// linkUnsupportedErrnos are the link(2) errors of a filesystem that has no
// hard links: EPERM (FAT, exFAT, vboxsf), ENOTSUP/EOPNOTSUPP and ENOSYS
// (FUSE and network mounts), EXDEV and EMLINK (bind and overlay setups).
var linkUnsupportedErrnos = []syscall.Errno{syscall.EPERM, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOSYS, syscall.EXDEV, syscall.EMLINK}

// openLockFile opens (creating, 0600) a lock file without following a
// symlink in its last element.
func openLockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600) //nolint:gosec // G304: fixed file name in bd's private directory
}

// openNoFollow opens path read-only without following a symlink in its last
// element, and without blocking on a FIFO.
func openNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // G304: fixed file name under the managed server's root
}

// ownedByMe reports whether info is of a file this process's effective user
// owns.
func ownedByMe(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}

// fileIdentity returns the device and inode of info, which with its size and
// mtime fingerprint the file across rewrites. ok is false when the platform
// does not expose them.
func fileIdentity(info os.FileInfo) (dev, ino uint64, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), true //nolint:unconvert // Dev/Ino are not uint64 on every platform (darwin, 32-bit)
}

// ownedOrNoOwners reports whether info is of a file this user owns.
func ownedOrNoOwners(info os.FileInfo) bool { return ownedByMe(info) }

// OpenNoFollowFlag is the open(2) flag that makes opening a path whose last
// element is a symlink fail instead of following it.
const OpenNoFollowFlag = syscall.O_NOFOLLOW

// fileOwnerUID is info's owner uid.
func fileOwnerUID(info os.FileInfo) (int, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}
