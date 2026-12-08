//go:build !unix

package doltsecure

// syscallUmask has no umask to set off Unix.
func syscallUmask(int) int { return 0 }
