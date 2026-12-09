package embeddeddolt

import (
	"testing"
	"time"
)

// TestLockWaitFromEnv pins the BEADS_LOCK_TIMEOUT grammar (GH#8682): a Go
// duration or bare seconds; unset, empty, malformed and negative values fall
// back to the 60 s default; 0 means no wait. No value is unbounded.
func TestLockWaitFromEnv(t *testing.T) {
	cases := []struct {
		raw  string
		set  bool
		want time.Duration
	}{
		{set: false, want: 60 * time.Second},
		{raw: "", set: true, want: 60 * time.Second},
		{raw: "   ", set: true, want: 60 * time.Second},
		{raw: "abc", set: true, want: 60 * time.Second},
		{raw: "1x", set: true, want: 60 * time.Second},
		{raw: "-5", set: true, want: 60 * time.Second},
		{raw: "-5s", set: true, want: 60 * time.Second},
		{raw: "90", set: true, want: 90 * time.Second},
		{raw: "90s", set: true, want: 90 * time.Second},
		{raw: " 90s ", set: true, want: 90 * time.Second},
		{raw: "2m", set: true, want: 2 * time.Minute},
		{raw: "0", set: true, want: 0},
		{raw: "0s", set: true, want: 0},
	}
	for _, tc := range cases {
		name := tc.raw
		if !tc.set {
			name = "unset"
		}
		t.Run(name, func(t *testing.T) {
			if tc.set {
				t.Setenv(lockWaitEnv, tc.raw)
			} else {
				t.Setenv(lockWaitEnv, "")
			}
			if got := lockWaitFromEnv(); got != tc.want {
				t.Errorf("%s=%q: got %s, want %s", lockWaitEnv, tc.raw, got, tc.want)
			}
		})
	}
}
