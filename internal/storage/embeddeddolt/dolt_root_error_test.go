package embeddeddolt

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

// TestDoltRootErrorTextAndSentinel covers the refusal's rendering for every
// source label, with no engine involved: it names the variable and the path,
// carries Dolt's cause, states that nothing was opened, appends the hint,
// and never reports the 1049 symptom it exists to replace (GH#8819).
func TestDoltRootErrorTextAndSentinel(t *testing.T) {
	cause := errors.New("stat /home/gone: no such file or directory")

	cases := []struct {
		name       string
		source     string
		path       string
		wantIn     []string
		wantHintIn []string
	}{
		{
			name:   "dolt_root_path",
			source: "DOLT_ROOT_PATH",
			path:   "/srv/droot",
			wantIn: []string{
				"DOLT_ROOT_PATH at /srv/droot",
				"no such file or directory",
				"no database was opened",
				"the store is unchanged",
			},
			wantHintIn: []string{"DOLT_ROOT_PATH", "unset it"},
		},
		{
			name:   "home",
			source: "HOME",
			path:   "/home/gone",
			wantIn: []string{
				"HOME at /home/gone",
				"no such file or directory",
			},
			wantHintIn: []string{"HOME", "DOLT_ROOT_PATH"},
		},
		{
			name:       "account_home",
			source:     "",
			path:       "/home/gone",
			wantIn:     []string{"the account's home directory at /home/gone"},
			wantHintIn: []string{"set HOME", "DOLT_ROOT_PATH"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := &DoltRootError{Source: tc.source, Path: tc.path, Cause: cause}

			msg := err.Error()
			for _, want := range tc.wantIn {
				if !strings.Contains(msg, want) {
					t.Errorf("Error() missing %q:\n%s", want, msg)
				}
			}
			if strings.Contains(msg, "database not found") || strings.Contains(msg, "1049") {
				t.Errorf("Error() reports the 1049 symptom it replaces:\n%s", msg)
			}

			hint := err.Hint()
			if hint == "" {
				t.Error("Hint() is empty")
			}
			for _, want := range tc.wantHintIn {
				if !strings.Contains(hint, want) {
					t.Errorf("Hint() missing %q: %s", want, hint)
				}
			}

			if !errors.Is(err, ErrDoltRootUnusable) {
				t.Error("errors.Is(err, ErrDoltRootUnusable) = false")
			}
		})
	}
}

// TestDoltRootErrorNeverReadsAsNotExist pins Unwrap: a missing home fails
// Dolt's load with an error that wraps os.ErrNotExist, but the refusal must
// not satisfy errors.Is(err, os.ErrNotExist) — isBootstrapPreviewErr above
// the open would misroute it to "no store here". The sentinel, not Cause, is
// what errors.Is sees.
func TestDoltRootErrorNeverReadsAsNotExist(t *testing.T) {
	cause := fmt.Errorf("stat /home/gone: %w", os.ErrNotExist)
	err := &DoltRootError{Source: "HOME", Path: "/home/gone", Cause: cause}

	if !errors.Is(cause, os.ErrNotExist) {
		t.Fatal("fixture: the cause does not wrap os.ErrNotExist")
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Fatal("DoltRootError with an os.ErrNotExist cause reads as os.ErrNotExist")
	}
	if !errors.Is(err, ErrDoltRootUnusable) {
		t.Fatal("DoltRootError does not match its sentinel")
	}
	var rootErr *DoltRootError
	if !errors.As(err, &rootErr) || rootErr.Cause != cause {
		t.Fatal("errors.As did not recover the typed error with its cause")
	}
}
