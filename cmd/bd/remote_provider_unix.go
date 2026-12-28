//go:build unix

package main

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// ownerChecked reports that this build checks who owns bd's personal files
// (providerOwner, openPersonalFile). The provider catalog (authn.json), the
// credentials file's provider sections and --token-file rely on it. A
// variable so a test can stand in for a build without it.
var ownerChecked = true

func providerOwner(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int64(stat.Uid) == int64(os.Geteuid())
}

func openPersonalFile(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || !providerOwner(st) || st.Mode().Perm()&0077 != 0 {
		_ = f.Close()
		return nil, errTrust
	}
	return f, nil
}

func trustedLoginExecutable(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && (stat.Uid == 0 || providerOwner(info))
}

// privateDirOK reports whether info is a directory the user owns that grants
// nothing to group or other, so no one else can swap files bd keeps there.
func privateDirOK(info os.FileInfo) bool {
	return info.IsDir() && providerOwner(info) && info.Mode().Perm()&0o077 == 0
}
