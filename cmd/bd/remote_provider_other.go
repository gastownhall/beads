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
