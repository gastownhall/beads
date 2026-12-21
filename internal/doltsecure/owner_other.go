//go:build !unix

package doltsecure

import (
	"io/fs"
	"os"
)

// fileOwner has no owner to report where the platform has no Unix owner
// (Windows: the directories inherit the user profile's ACL, and EnsureDir
// checks neither owners nor modes there).
func fileOwner(fs.FileInfo) (uid int, ok bool) { return 0, false }

// fileGroup has no group to report off Unix.
func fileGroup(fs.FileInfo) (gid int, ok bool) { return 0, false }

// chmodNoFollow sets dir's mode; off Unix there is no O_NOFOLLOW to use.
func chmodNoFollow(dir string, _ fs.FileInfo, mode fs.FileMode) error {
	return os.Chmod(dir, mode)
}

// dirWritable is true off Unix: creating the directory reports any failure.
func dirWritable(string) bool { return true }
