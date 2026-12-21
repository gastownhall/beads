//go:build unix

package doltsecure

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// fileOwner is the owner's user ID of info, from Lstat or Stat.
func fileOwner(info fs.FileInfo) (uid int, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}

// fileGroup is the group ID of info, from Lstat or Stat.
func fileGroup(info fs.FileInfo) (gid int, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Gid), true
}

// chmodNoFollow sets the mode of dir, which Lstat reported as info, through
// a descriptor opened without following a symlink, and only when that
// descriptor is still the directory bd checked.
func chmodNoFollow(dir string, info fs.FileInfo, mode fs.FileMode) error {
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), dir)
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return fmt.Errorf("%s changed while bd checked it", dir)
	}
	return f.Chmod(mode)
}

// dirWritable reports whether this process can create entries in dir (a
// read-only file system or mount fails this too).
func dirWritable(dir string) bool {
	return syscall.Access(dir, 0x2) == nil // W_OK
}
