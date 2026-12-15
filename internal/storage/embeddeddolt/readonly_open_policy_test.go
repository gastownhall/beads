package embeddeddolt

import "testing"

// TestLockFreeReadOnlyOpenPolicy pins the platform gate of OpenSQLReadOnly:
// the lock-free read-only open is POSIX-only; Windows keeps the waiting
// opener, because a lock-free reader there can block a concurrent writer's
// gc journal delete and panic the writer.
func TestLockFreeReadOnlyOpenPolicy(t *testing.T) {
	for _, tc := range [...]struct {
		goos string
		want bool
	}{
		{"windows", false},
		{"linux", true},
		{"darwin", true},
		{"freebsd", true},
	} {
		if got := lockFreeReadOnlyOpen(tc.goos); got != tc.want {
			t.Errorf("lockFreeReadOnlyOpen(%q) = %v; want %v", tc.goos, got, tc.want)
		}
	}
}
