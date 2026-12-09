package scripts_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The Windows PATH advice that #8706 fixed. `setx PATH "$Env:PATH;<dir>"`
// truncates at 1024 characters (dropping the appended bd directory) and copies
// the merged machine + user PATH into the user PATH; writing $env:Path back
// with SetEnvironmentVariable does the same without the cap, and freezes every
// %VAR% entry. install.ps1 now appends to the raw user PATH itself
// (Ensure-DirOnPath); scripts/ci/test-install-ps1-path.ps1 proves its
// behavior on a Windows host, and pr.yml's pr-preflight-platforms Windows leg
// runs it under both PowerShell editions. These tests pin the advice out of
// the installer and the docs.

var windowsPathAdviceFiles = []string{
	"install.ps1",
	"docs/getting-started/installation.md",
	"docs/reference/troubleshooting.md",
}

func readWindowsPathAdviceFile(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(sourceRepoRoot(t), filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

var setxWord = regexp.MustCompile(`(?i)\bsetx\b`)

// TestInstallPS1NeverAdvisesSetx fails on any install.ps1 line that is not a
// comment and mentions setx: a printed hint is how #8706's advice reached
// users.
func TestInstallPS1NeverAdvisesSetx(t *testing.T) {
	for i, line := range strings.Split(readWindowsPathAdviceFile(t, "install.ps1"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if setxWord.MatchString(line) {
			t.Errorf("install.ps1:%d mentions setx outside a comment: %s", i+1, strings.TrimSpace(line))
		}
	}
}

var (
	setEnvPathFromProcess = regexp.MustCompile(`(?i)SetEnvironmentVariable\(\s*["']Path["']\s*,\s*\$env:Path`)
	setxPathCommand       = regexp.MustCompile(`(?im)^\s*setx\s+(/m\s+)?PATH\b`)
)

// TestWindowsPathAdviceNeverPersistsTheProcessPath fails when the installer or
// a doc tells users to persist the process PATH: a `setx PATH` command line or
// a SetEnvironmentVariable('Path', $env:Path ...) call.
func TestWindowsPathAdviceNeverPersistsTheProcessPath(t *testing.T) {
	for _, rel := range windowsPathAdviceFiles {
		text := readWindowsPathAdviceFile(t, rel)
		for _, re := range []*regexp.Regexp{setEnvPathFromProcess, setxPathCommand} {
			for _, loc := range re.FindAllStringIndex(text, -1) {
				line := strings.Count(text[:loc[0]], "\n") + 1
				t.Errorf("%s:%d persists the process PATH: %s", rel, line, strings.TrimSpace(text[loc[0]:loc[1]]))
			}
		}
	}
}

// powershellFunctionBody returns the text of `function name {` up to its
// closing brace at column 0, or "" when script has no such function.
func powershellFunctionBody(script, name string) string {
	start := strings.Index(script, "\nfunction "+name+" {")
	if start < 0 {
		return ""
	}
	end := strings.Index(script[start:], "\n}\n")
	if end < 0 {
		return script[start:]
	}
	return script[start : start+end+3]
}

// TestInstallPS1RoutesEveryInstallThroughEnsureDirOnPath fails unless each
// install path ends in Ensure-DirOnPath, the opt-out is read and documented,
// and the changelog records the fix.
func TestInstallPS1RoutesEveryInstallThroughEnsureDirOnPath(t *testing.T) {
	script := readWindowsPathAdviceFile(t, "install.ps1")
	if powershellFunctionBody(script, "Ensure-DirOnPath") == "" {
		t.Error("install.ps1 defines no Ensure-DirOnPath function")
	}
	for _, fn := range []string{"Install-WithGo", "Install-FromRelease", "Install-FromSource"} {
		body := powershellFunctionBody(script, fn)
		if body == "" {
			t.Errorf("install.ps1 defines no %s function", fn)
			continue
		}
		if !strings.Contains(body, "Ensure-DirOnPath -Dir ") {
			t.Errorf("install.ps1 %s does not call Ensure-DirOnPath", fn)
		}
	}
	if !strings.Contains(script, "$env:BEADS_INSTALL_NO_MODIFY_PATH") {
		t.Error("install.ps1 does not read $env:BEADS_INSTALL_NO_MODIFY_PATH")
	}
	if !strings.Contains(readWindowsPathAdviceFile(t, "docs/getting-started/installation.md"), "BEADS_INSTALL_NO_MODIFY_PATH") {
		t.Error("docs/getting-started/installation.md does not document BEADS_INSTALL_NO_MODIFY_PATH")
	}
	if !changelogFixedMentions(readWindowsPathAdviceFile(t, "CHANGELOG.md"), "#8706") {
		t.Error("CHANGELOG.md has no ### Fixed entry for #8706 (install.ps1 setx PATH advice)")
	}
}
