package scripts_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The Windows PATH advice that #8706 fixed (bd-wf2e60). `setx PATH
// "$Env:PATH;<dir>"` truncates at 1024 characters (dropping the appended bd
// directory) and copies the merged machine + user PATH into the user PATH;
// writing $env:Path back with SetEnvironmentVariable does the same without
// the cap, and freezes every %VAR% entry. install.ps1 now appends to the raw
// user PATH itself (Ensure-DirOnPath); scripts/ci/test-install-ps1-path.ps1
// proves its behavior on a Windows host against a scratch registry key.
// These tests pin, on Linux, the structure each of those behaviors needs:
// the registry itself exists only on Windows.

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

// TestInstallPS1AppendsToRawUserPathAndBroadcasts pins AC-1: the PATH step
// appends the directory to the raw user PATH, keeping the stored value's
// kind and changing nothing else in it, broadcasts the change exactly once,
// and puts the directory on the session PATH so Verify-Install finds bd.
func TestInstallPS1AppendsToRawUserPathAndBroadcasts(t *testing.T) {
	script := readWindowsPathAdviceFile(t, "install.ps1")

	for _, fn := range []string{"Add-DirToUserPath", "Send-EnvironmentChange", "Ensure-DirOnPath"} {
		if powershellFunctionBody(script, fn) == "" {
			t.Errorf("install.ps1 defines no %s function", fn)
		}
	}

	add := powershellFunctionBody(script, "Add-DirToUserPath")
	if !strings.Contains(add, "DoNotExpandEnvironmentNames") {
		t.Error("Add-DirToUserPath must read the raw value with DoNotExpandEnvironmentNames so %VAR% entries survive")
	}
	if !strings.Contains(add, `GetValueKind("Path")`) {
		t.Error("Add-DirToUserPath must write the value back with its stored kind")
	}
	if !strings.Contains(add, "Join-PathListEntry") {
		t.Error("Add-DirToUserPath must append through Join-PathListEntry, which changes nothing else in the list")
	}
	if got := strings.Count(add, "Send-EnvironmentChange"); got != 1 {
		t.Errorf("Add-DirToUserPath calls Send-EnvironmentChange %d times; a write must broadcast exactly once", got)
	}

	broadcast := powershellFunctionBody(script, "Send-EnvironmentChange")
	for _, want := range []string{
		`SetEnvironmentVariable("BEADS_INSTALL_PATH_REFRESH", "1", "User")`,
		`SetEnvironmentVariable("BEADS_INSTALL_PATH_REFRESH", [NullString]::Value, "User")`,
	} {
		if !strings.Contains(broadcast, want) {
			t.Errorf("Send-EnvironmentChange lost %q", want)
		}
	}

	ensure := powershellFunctionBody(script, "Ensure-DirOnPath")
	if !strings.Contains(ensure, "$env:Path = Join-PathListEntry -PathList $env:Path -Dir $Dir") {
		t.Error("Ensure-DirOnPath must append the directory to the session PATH")
	}
}

// TestInstallPS1MatchesPathEntriesTheWayWindowsReadsThem pins AC-2: a
// directory already on the raw user PATH or the machine PATH — in another
// case, with a trailing '\', in surrounding quotes, with '/' separators, or
// spelled with %VAR% — counts as present, so nothing is written, nothing is
// broadcast, and the session PATH gains the directory only if it lacks it.
func TestInstallPS1MatchesPathEntriesTheWayWindowsReadsThem(t *testing.T) {
	script := readWindowsPathAdviceFile(t, "install.ps1")

	for _, fn := range []string{"ConvertTo-PathListKey", "Get-RawUserPath"} {
		if powershellFunctionBody(script, fn) == "" {
			t.Errorf("install.ps1 defines no %s function", fn)
		}
	}

	key := powershellFunctionBody(script, "ConvertTo-PathListKey")
	for _, want := range []string{
		"ExpandEnvironmentVariables",
		`.Replace('/', '\')`,
		`StartsWith('"')`,
	} {
		if !strings.Contains(key, want) {
			t.Errorf("ConvertTo-PathListKey lost %q: entries must be compared the way Windows reads them", want)
		}
	}
	contains := powershellFunctionBody(script, "Test-PathListContainsDir")
	if !strings.Contains(contains, "ConvertTo-PathListKey") || !strings.Contains(contains, "OrdinalIgnoreCase") {
		t.Error("Test-PathListContainsDir must compare normalized entries case-insensitively")
	}

	raw := powershellFunctionBody(script, "Get-RawUserPath")
	if !strings.Contains(raw, "DoNotExpandEnvironmentNames") {
		t.Error("Get-RawUserPath must read the value without expanding %VAR% references")
	}

	ensure := powershellFunctionBody(script, "Ensure-DirOnPath")
	for _, want := range []string{
		"Get-RawUserPath -SubKey $SubKey",
		`GetEnvironmentVariable("Path", "Machine")`,
		"if (-not $persisted)",
	} {
		if !strings.Contains(ensure, want) {
			t.Errorf("Ensure-DirOnPath lost %q: persisted means the raw user PATH or the machine PATH", want)
		}
	}
}

// TestInstallPS1NoModifyPathOptOutPrintsARegistrySafeCommand pins AC-3: with
// BEADS_INSTALL_NO_MODIFY_PATH=1 the PATH step changes neither the registry
// nor the session PATH, and prints one command that appends only the
// directory to the raw user PATH as REG_EXPAND_SZ — a line without setx and
// without $env:Path, with the directory escaped for a quote in its name.
func TestInstallPS1NoModifyPathOptOutPrintsARegistrySafeCommand(t *testing.T) {
	script := readWindowsPathAdviceFile(t, "install.ps1")

	if !strings.Contains(script, `$Script:NoModifyPath = $env:BEADS_INSTALL_NO_MODIFY_PATH -eq "1"`) {
		t.Error("install.ps1 does not read BEADS_INSTALL_NO_MODIFY_PATH next to the other BEADS_INSTALL_* switches")
	}

	ensure := powershellFunctionBody(script, "Ensure-DirOnPath")
	optOut := strings.Index(ensure, "if ($Script:NoModifyPath) {")
	if optOut < 0 {
		t.Fatal("Ensure-DirOnPath has no BEADS_INSTALL_NO_MODIFY_PATH branch")
	}
	optReturn := strings.Index(ensure[optOut:], "return")
	if optReturn < 0 {
		t.Fatal("the BEADS_INSTALL_NO_MODIFY_PATH branch does not return")
	}
	if write := strings.Index(ensure, "Add-DirToUserPath -Dir $Dir"); write >= 0 && write < optOut+optReturn {
		t.Error("the registry write must sit after the opt-out branch returns, so the opt-out writes nothing")
	}
	if !strings.Contains(ensure, "Write-ManualPathInstructions -Dir $Dir -SubKey $SubKey") {
		t.Error("the opt-out must print the manual command when the directory is not persisted")
	}

	manual := powershellFunctionBody(script, "Format-ManualPathCommand")
	for _, want := range []string{
		"EscapeSingleQuotedStringContent",
		"-Type ExpandString",
		"DoNotExpandEnvironmentNames",
		"BEADS_INSTALL_PATH_REFRESH",
	} {
		if !strings.Contains(manual, want) {
			t.Errorf("Format-ManualPathCommand lost %q", want)
		}
	}
	for _, banned := range []string{"setx", "$env:Path"} {
		if strings.Contains(manual, banned) {
			t.Errorf("Format-ManualPathCommand must not contain %q", banned)
		}
	}
	if powershellFunctionBody(script, "Write-ManualPathInstructions") == "" {
		t.Error("install.ps1 defines no Write-ManualPathInstructions function")
	}
}

// TestInstallPS1PathStepNeverFailsAnInstall pins AC-4: the PATH step never
// throws — bd is already installed when it runs, and a throw would turn a
// finished release install into the Go or source fallback. An empty
// directory or one holding ';' or '"' is refused with a warning, a non-string
// user Path value or a failed write is a warning plus the manual command,
// and the session PATH is still updated.
func TestInstallPS1PathStepNeverFailsAnInstall(t *testing.T) {
	script := readWindowsPathAdviceFile(t, "install.ps1")
	ensure := powershellFunctionBody(script, "Ensure-DirOnPath")

	for _, want := range []string{
		`$Dir.Contains(';')`,
		`$Dir.Contains('"')`,
		"cannot be empty or contain",
		"Could not add $Dir to your user PATH",
		"Could not update PATH for ${Dir}",
	} {
		if !strings.Contains(ensure, want) {
			t.Errorf("Ensure-DirOnPath lost %q: every PATH-step failure must be a warning, not a throw", want)
		}
	}
	body := strings.TrimSuffix(strings.TrimPrefix(ensure, "function Ensure-DirOnPath {\n"), "\n}")
	if !strings.Contains(body, ")\n\n    try {") {
		t.Error("Ensure-DirOnPath's body must be one try block, so nothing escapes it")
	}
	if !strings.Contains(body, "} catch {") {
		t.Error("Ensure-DirOnPath must catch what its own reporting cannot")
	}

	add := powershellFunctionBody(script, "Add-DirToUserPath")
	if !strings.Contains(add, "not a string; leaving it unchanged") {
		t.Error("Add-DirToUserPath must refuse a non-string Path value instead of overwriting it")
	}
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
