//go:build unix

package doltsecure

import "syscall"

// syscallUmask sets the process umask and returns the previous one.
func syscallUmask(mask int) int { return syscall.Umask(mask) }
