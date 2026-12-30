//go:build !unix

package main

import (
	"os"
	"path/filepath"
)

// ownerChecked is false: this build has no portable owner check. bd remote
// ignores the provider catalog (authn.json) and the credentials file's
// provider sections and refuses --token-file; bearer logins work, kept in
// the keychain or in a file store the user profile's ACL keeps private (on
// Windows). A variable for symmetry with the unix build's.
var ownerChecked = false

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
