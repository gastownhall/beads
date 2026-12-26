package embeddeddolt

import "testing"

// TestLockFreeReadOnlyOpenPolicy pins which platforms let a strict read-only
// open take Dolt's lock-free read-only fallback (GH#8814). Windows keeps the
// waiting open: a lock-free reader's journal handle, opened without
// FILE_SHARE_DELETE, would make a concurrent writer's gc fail to delete the
// old journal, which Dolt treats as fatal.
func TestLockFreeReadOnlyOpenPolicy(t *testing.T) {
	for _, tc := range []struct {
		goos string
		want bool
	}{
		{"windows", false},
		{"linux", true},
		{"darwin", true},
		{"freebsd", true},
	} {
		if got := lockFreeReadOnlyOpen(tc.goos); got != tc.want {
			t.Errorf("lockFreeReadOnlyOpen(%q) = %v, want %v", tc.goos, got, tc.want)
		}
	}
}
