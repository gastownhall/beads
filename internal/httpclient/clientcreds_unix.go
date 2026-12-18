//go:build unix

package httpclient

import (
	"fmt"
	"os"
	"syscall"
)

// openSecretFile opens a client secret file without blocking: a FIFO or a
// terminal named by mistake fails the regular-file check instead of hanging
// the command on open or read.
func openSecretFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // G304: the path is the user's own credentials-file setting
}

// checkSecretFile refuses a client secret file that is not owned by the user
// bd runs as, or whose mode grants anything to group or other. info is the
// opened file's fstat, so the file checked is the file read.
func checkSecretFile(path string, info os.FileInfo) error {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s is not owned by the user bd runs as", path)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%s has mode %04o, which grants access to group or other; chmod 600 it", path, perm)
	}
	return nil
}
