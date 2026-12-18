//go:build unix

package httpclient

import (
	"errors"
	"os"
	"syscall"
)

// ccOpen opens a disk-cache path without following a symbolic link in its
// last element (O_NOFOLLOW) and without blocking on a FIFO, so the file the
// caller checks (ccFstat) is the file it reads.
func ccOpen(path string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, perm) //nolint:gosec // G304: the path is under the user's own credentials directory
}

// ccOwnerProblem refuses a disk-cache file or directory that is not owned by
// the user bd runs as, or whose mode grants anything to group or other. It
// never changes either: bd does not chmod what it finds.
func ccOwnerProblem(info os.FileInfo) string {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return "is not owned by the user bd runs as"
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "grants access to group or other"
	}
	return ""
}

// ccPlatformProblem: every unix private dir may hold the disk cache; the
// owner and mode checks above guard it.
func ccPlatformProblem(string) string { return "" }

// ccDirWritable reports whether bd could create files in dir (bd auth
// status, which creates nothing, predicting what a request would do).
func ccDirWritable(dir string) bool {
	const wOK, xOK = 0x2, 0x1
	return syscall.Access(dir, wOK|xOK) == nil
}

// ccLinkUnsupported reports a hard-link failure that means the filesystem
// has no hard links (FAT, some network and FUSE filesystems), where
// ccLoadHMACKey falls back to creating hmac.key directly.
func ccLinkUnsupported(err error) bool {
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOSYS)
}
