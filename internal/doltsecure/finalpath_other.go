//go:build !windows

package doltsecure

import "errors"

// finalPath is only needed on Windows, where EvalSymlinks may not follow a
// junction; elsewhere EvalSymlinks follows every link.
func finalPath(string) (string, error) {
	return "", errors.New("not supported on this platform")
}
