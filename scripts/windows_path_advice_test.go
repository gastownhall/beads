package scripts_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The Windows PATH advice that replaced install.ps1's setx lines (#8706, PR
// #8707): the installer must put bd's directory on the user PATH itself -
// appending to the raw HKCU\Environment\Path value - and must never tell the
// user to run a command that stores the merged process PATH, which corrupts
// the user PATH twice (the setx tool stores at most 1024 characters, so the
// appended directory was silently dropped, and the merged machine + user
// PATH was copied into the user PATH, duplicating every system entry and
// freezing %VAR% references). Comments are exempt in install.ps1 itself, so
// its header may explain what the old advice did wrong.

// TestInstallPS1NeverAdvisesSetx pins that the installer never tells the
// user to run the setx tool: it puts bd on PATH itself.
func TestInstallPS1NeverAdvisesSetx(t *testing.T) {
	ps1 := readAdviceFile(t, "install.ps1")
	for i, line := range strings.Split(ps1, "\n") {
		if strings.TrimLeft(line, " \t") == "" || strings.HasPrefix(strings.TrimLeft(line, " \t"), "#") {
			continue
		}
		if setxMentionRe.MatchString(line) {
			t.Errorf("install.ps1:%d advises the setx tool (%q); the installer puts bd on PATH itself (Ensure-DirOnPath, #8706)", i+1, line)
		}
	}
}

var setxMentionRe = regexp.MustCompile(`(?i)\bsetx\b`)

// TestWindowsPathAdviceNeverPersistsTheProcessPath pins that no Windows PATH
// advice - the installer or the docs - contains a command line that runs the
// setx tool on PATH, or a call that writes the merged process PATH back into
// the user PATH. Both would replace the user PATH with a truncated,
// system-duplicated copy.
func TestWindowsPathAdviceNeverPersistsTheProcessPath(t *testing.T) {
	for _, rel := range []string{
		"install.ps1",
		"docs/getting-started/installation.md",
		"docs/reference/troubleshooting.md",
	} {
		src := readAdviceFile(t, rel)
		// Whole-file matching: the SetEnvironmentVariable form spans lines
		// (its arguments are one per line), so a per-line scan would pass a
		// multi-line call that persists the process PATH.
		if m := setxPathCommandLineRe.FindStringIndex(src); m != nil {
			t.Errorf("%s:%d is a setx PATH command line (%q)", rel, lineNo(src, m[0]), src[m[0]:m[1]])
		}
		if m := persistProcessPathRe.FindStringIndex(src); m != nil {
			t.Errorf("%s:%d persists the merged process PATH with SetEnvironmentVariable (%q)", rel, lineNo(src, m[0]), firstLineFrom(src, m[0]))
		}
	}
}

var (
	// setx PATH <value> and setx /m PATH <value>, as a command line.
	setxPathCommandLineRe = regexp.MustCompile(`(?im)^\s*setx\s+(/m\s+)?PATH\b`)
	// [Environment]::SetEnvironmentVariable('Path', $env:Path, ...): writing
	// the merged process PATH back.
	persistProcessPathRe = regexp.MustCompile(`(?i)SetEnvironmentVariable\(\s*["']Path["']\s*,\s*\$env:Path`)
)

func lineNo(src string, offset int) int {
	return 1 + strings.Count(src[:offset], "\n")
}

func firstLineFrom(src string, offset int) string {
	end := strings.IndexByte(src[offset:], '\n')
	if end < 0 {
		return src[offset:]
	}
	return src[offset : offset+end]
}

// TestInstallPS1RoutesEveryInstallThroughEnsureDirOnPath pins the shape of
// the #8706 PATH step: every install route goes through Ensure-DirOnPath, the
// BEADS_INSTALL_NO_MODIFY_PATH opt-out is wired and documented, the
// changelog carries the fix, and the offline assertion script runs under
// both PowerShell editions (which is also the target that ships it as data).
func TestInstallPS1RoutesEveryInstallThroughEnsureDirOnPath(t *testing.T) {
	ps1 := readAdviceFile(t, "install.ps1")
	for _, fn := range []string{"Install-WithGo", "Install-FromRelease", "Install-FromSource"} {
		body := psFunctionBody(t, ps1, fn)
		if !strings.Contains(body, "Ensure-DirOnPath -Dir ") {
			t.Errorf("install.ps1: %s does not call Ensure-DirOnPath (the #8706 PATH step)", fn)
		}
	}
	if !strings.Contains(ps1, "BEADS_INSTALL_NO_MODIFY_PATH") {
		t.Error("install.ps1 does not read BEADS_INSTALL_NO_MODIFY_PATH (the #8706 opt-out)")
	}

	installation := readAdviceFile(t, "docs/getting-started/installation.md")
	if !strings.Contains(installation, "BEADS_INSTALL_NO_MODIFY_PATH") {
		t.Error("docs/getting-started/installation.md does not document BEADS_INSTALL_NO_MODIFY_PATH")
	}

	if !changelogFixedMentions(readAdviceFile(t, "CHANGELOG.md"), "#8706") {
		t.Error("CHANGELOG.md has no ### Fixed entry for #8706 (installer's setx PATH advice replaced by its own PATH step)")
	}

	// The offline assertion script (AC-7): it must name the edition it
	// expects, run under Set-StrictMode, and fail a run under the wrong
	// edition or one that executes no case.
	pathTest := readAdviceFile(t, "scripts/ci/test-install-ps1-path.ps1")
	for _, want := range []string{"$ExpectEdition", "PSEdition", "Set-StrictMode"} {
		if !strings.Contains(pathTest, want) {
			t.Errorf("scripts/ci/test-install-ps1-path.ps1 does not mention %s", want)
		}
	}
}

func psFunctionBody(t *testing.T, ps1, name string) string {
	t.Helper()
	re := regexp.MustCompile(`(?s)function\s+` + regexp.QuoteMeta(name) + `\s*\{.*?\n\}`)
	m := re.FindString(ps1)
	if m == "" {
		t.Fatalf("install.ps1 has no function %s", name)
	}
	return m
}

func readAdviceFile(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(sourceRepoRoot(t), filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
