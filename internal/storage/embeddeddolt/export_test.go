//go:build cgo

package embeddeddolt

import "testing"

// SetReadOnlyOpenGOOSForTest makes OpenSQLReadOnly, and so every strict
// read-only store open, apply lockFreeReadOnlyOpen as if it ran on goos, until
// t ends. It sets a package variable, so a test that calls it must not run in
// parallel with another test that opens a store.
func SetReadOnlyOpenGOOSForTest(t testing.TB, goos string) {
	t.Helper()
	saved := readOnlyOpenGOOS
	readOnlyOpenGOOS = goos
	t.Cleanup(func() { readOnlyOpenGOOS = saved })
}
