package issueops

import (
	"path/filepath"
	"testing"
)

// TestExpandAndAbsPath pins the path ClearRepoMtimeInTx deletes the cached
// file time of (GH#8973). bd repo sync stores a time under the home
// directory joined with all after the tilde, so ~name has to be its name
// directory: read as ~/ame it kept the time, and ~b cleared the time of the
// home directory itself.
func TestExpandAndAbsPath(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// os.UserHomeDir reads USERPROFILE on Windows and HOME elsewhere.
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Chdir(home)
	for _, tc := range []struct{ in, want string }{
		{"~", home},
		{"~/b", filepath.Join(home, "b")},
		{"~b", filepath.Join(home, "b")},
		{"~name", filepath.Join(home, "name")},
		{filepath.Join(home, "abs"), filepath.Join(home, "abs")},
		{"rel", filepath.Join(home, "rel")},
	} {
		if got := expandAndAbsPath(tc.in); got != tc.want {
			t.Errorf("expandAndAbsPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
