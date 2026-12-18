//go:build !unix

package httpclient

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// openSecretFile opens a client secret file. The caller requires a regular
// file before reading it.
func openSecretFile(path string) (*os.File, error) {
	return os.Open(path) //nolint:gosec // G304: the path is the user's own credentials-file setting
}

// checkSecretFile cannot check a client secret file's ACL on this platform
// yet. A file under the user's profile directory, whose default ACL is
// per-user, passes quietly; any other warns once per file.
func checkSecretFile(path string, _ os.FileInfo) error {
	if underUserProfile(path) {
		return nil
	}
	warnSectionOnce("secret-file "+path, fmt.Sprintf("Warning: the client secret file %s is outside your user profile and cannot be checked for owner-only access on this platform; make sure only you can read it.\n", path))
	return nil
}

// underUserProfile reports whether path is inside %USERPROFILE%, compared
// case-insensitively as Windows paths are.
func underUserProfile(path string) bool {
	profile := os.Getenv("USERPROFILE")
	if profile == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(profile), filepath.Clean(path))
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
