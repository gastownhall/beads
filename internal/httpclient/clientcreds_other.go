//go:build !unix

package httpclient

import (
	"fmt"
	"os"
)

// checkSecretFile cannot check a client secret file's ACL on this platform
// yet, so it warns once per file instead of refusing.
func checkSecretFile(path string, _ os.FileInfo) error {
	warnSectionOnce("secret-file "+path, fmt.Sprintf("Warning: the client secret file %s cannot be checked for owner-only access on this platform; make sure only you can read it.\n", path))
	return nil
}
