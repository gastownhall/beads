package scripts_test

import (
	"os"
	"path/filepath"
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
