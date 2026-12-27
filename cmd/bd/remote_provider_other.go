//go:build !darwin && !linux

package main

import (
	"os"
	"path/filepath"
)

func providerOwner(os.FileInfo) bool { return false }

func openPersonalFile(path string) (*os.File, error) {
	dir, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	return dir.Open(filepath.Base(path))
}

func trustedLoginExecutable(os.FileInfo) bool { return false }

// privateDirOK can check only that info is a directory here: this build has
// no portable owner check (on Windows the user profile's ACL is what keeps
// the file store private).
func privateDirOK(info os.FileInfo) bool { return info.IsDir() }
