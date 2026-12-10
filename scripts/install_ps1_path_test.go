package scripts_test

import (
	"regexp"
	"strings"
	"testing"
)

// TestInstallPS1NeverSuggestsSetxWithFullPath pins GH#8706 (bd-wf2e60): when
// the install directory is not on PATH, install.ps1 must not tell the user to
// run `setx PATH "$Env:PATH;<dir>"`. $Env:PATH is the merged machine + user
// process PATH and setx truncates values at 1024 characters, so following
// that advice drops the bd directory (appended last) and copies every system
// entry into the user PATH.
func TestInstallPS1NeverSuggestsSetxWithFullPath(t *testing.T) {
	root := bazelPolicyRoot(t)
	script := readPolicyFile(t, root, "install.ps1")

	setxFullPath := regexp.MustCompile("(?i)setx\\s+PATH\\s+`?\"\\$Env:PATH")
	var bad []string
	for _, line := range strings.Split(script, "\n") {
		if setxFullPath.MatchString(line) {
			bad = append(bad, strings.TrimSpace(line))
		}
	}
	if len(bad) > 0 {
		t.Fatalf("install.ps1 suggests `setx PATH \"$Env:PATH;...\"` (truncates at 1024 chars, duplicates system PATH into user PATH) in %d place(s):\n%s",
			len(bad), strings.Join(bad, "\n"))
	}
}
