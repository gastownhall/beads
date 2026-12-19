package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// hookProcessBDStub is a scripted bd stand-in: it prints the argv it received,
// for assertHookProcessBDInvocation, and exits with HOOK_TEST_BD_EXIT.
const hookProcessBDStub = `#!/bin/sh
printf 'bd-argc=%s\n' "$#"
_bd_test_index=0
for _bd_test_arg
do
  printf 'bd-arg-%s=<%s>\n' "$_bd_test_index" "$_bd_test_arg"
  _bd_test_index=$((_bd_test_index + 1))
done
exit "${HOOK_TEST_BD_EXIT:-0}"
`

// hookProcessTimeoutHelperStub stands in for every timeout helper a host may
// put on PATH. The generated section must not call one: bounding hook work is
// bd's job (hookWorkTimeoutDefault).
const hookProcessTimeoutHelperStub = `#!/bin/sh
printf 'timeout-helper-invoked\n' >&2
exit 97
`

type hookProcessCase struct {
	bdExit      int
	shellOption string
	usePOSIXSh  bool
	args        []string
	// bdStub replaces hookProcessBDStub as the stand-in bd.
	bdStub string
	// hostTimeout links the host's real timeout into PATH in place of
	// hookProcessTimeoutHelperStub, the way a user's machine has it.
	hostTimeout string
	env         []string
}

type hookProcessResult struct {
	output   string
	exitCode int
}

// TestGeneratedHookProcessBoundary runs the generated section in a real shell
// with a stand-in bd. The section is thin by design: argv reaches bd intact,
// bd's status reaches git unchanged, and only exit 3 is translated.
func TestGeneratedHookProcessBoundary(t *testing.T) {
	t.Run("shell options preserve argv and status", testHookProcessShellOptions)
	t.Run("POSIX sh preserves argv and status", testHookProcessPOSIXShell)
	t.Run("statuses pass through unchanged", testHookProcessStatuses)
	t.Run("a slow bd is not cut off", testHookProcessSlowBDIsNotCutOff)
}

func testHookProcessShellOptions(t *testing.T) {
	const wantExit = 37
	args := []string{"argument with space", "second-argument"}
	for _, option := range []string{"", "e", "u", "eu"} {
		name := option
		if name == "" {
			name = "default"
		}
		t.Run("set-"+name, func(t *testing.T) {
			result := runGeneratedHookProcess(t, hookProcessCase{
				bdExit:      wantExit,
				shellOption: option,
				args:        args,
			})
			if result.exitCode != wantExit {
				t.Fatalf("generated hook exit = %d, want bd exit %d\n%s", result.exitCode, wantExit, result.output)
			}
			assertHookProcessBDInvocation(t, result.output, "pre-push", args...)
		})
	}
}

func testHookProcessPOSIXShell(t *testing.T) {
	const wantExit = 37
	args := []string{"argument with space", "second-argument"}
	result := runGeneratedHookProcess(t, hookProcessCase{
		bdExit:      wantExit,
		shellOption: "eu",
		usePOSIXSh:  true,
		args:        args,
	})
	if result.exitCode != wantExit {
		t.Fatalf("generated hook exit = %d, want bd exit %d\n%s", result.exitCode, wantExit, result.output)
	}
	assertHookProcessBDInvocation(t, result.output, "pre-push", args...)
}

// testHookProcessStatuses pins that no status but 3 is reinterpreted. 124 and
// 142 were the sentinels of the shell-side timeout helpers, and a bd that
// exited with one of them was reported as timed out and let through
// (GH#7087).
func testHookProcessStatuses(t *testing.T) {
	tests := []struct {
		name          string
		bdExit        int
		wantExit      int
		wantDBWarning bool
	}{
		{name: "success", bdExit: 0, wantExit: 0},
		{name: "database-not-initialized is skipped", bdExit: 3, wantDBWarning: true},
		{name: "chained hook failure", bdExit: 1, wantExit: 1},
		{name: "former coreutils sentinel 124", bdExit: 124, wantExit: 124},
		{name: "SIGKILL status 137", bdExit: 137, wantExit: 137},
		{name: "former Perl sentinel 142", bdExit: 142, wantExit: 142},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := runGeneratedHookProcess(t, hookProcessCase{bdExit: tt.bdExit})
			if result.exitCode != tt.wantExit {
				t.Errorf("generated hook exit = %d, want %d\n%s", result.exitCode, tt.wantExit, result.output)
			}
			if got := strings.Contains(result.output, "database not initialized"); got != tt.wantDBWarning {
				t.Errorf("database warning presence = %v, want %v\n%s", got, tt.wantDBWarning, result.output)
			}
			if strings.Contains(result.output, "timeout-helper-invoked") {
				t.Errorf("generated hook invoked a host timeout helper\n%s", result.output)
			}
		})
	}
}

// testHookProcessSlowBDIsNotCutOff is the regression test for GH#2732: the
// section used to run bd hooks run, and with it the user's chained hook, under
// the host's timeout, so a gate that ran past BEADS_HOOK_TIMEOUT and then
// failed was killed and reported as passed. With the host's real timeout on
// PATH, a bd that outlasts the budget and fails must fail the hook.
func testHookProcessSlowBDIsNotCutOff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows' timeout.exe is another program (GH#5503), and Git Bash may not create symlinks")
	}
	timeoutPath, err := exec.LookPath("timeout")
	if err != nil {
		t.Skip("no host timeout to tempt the section with")
	}
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not available")
	}
	result := runGeneratedHookProcess(t, hookProcessCase{
		bdStub:      "#!/bin/sh\n'" + hookProcessShellPath(t, sleepPath) + "' 2\nexit 1\n",
		hostTimeout: timeoutPath,
		env:         []string{hookWorkTimeoutEnv + "=1"},
	})
	if result.exitCode != 1 {
		t.Errorf("generated hook exit = %d, want the slow gate's own status 1\n%s", result.exitCode, result.output)
	}
}

func runGeneratedHookProcess(t *testing.T, tc hookProcessCase) hookProcessResult {
	t.Helper()

	binDir := t.TempDir()
	bdStub := hookProcessBDStub
	if tc.bdStub != "" {
		bdStub = tc.bdStub
	}
	writeHookProcessFixture(t, binDir, "bd", bdStub)
	for _, helper := range []string{"timeout", "gtimeout"} {
		if tc.hostTimeout != "" {
			if err := os.Symlink(tc.hostTimeout, filepath.Join(binDir, helper)); err != nil {
				t.Fatal(err)
			}
			continue
		}
		writeHookProcessFixture(t, binDir, helper, hookProcessTimeoutHelperStub)
	}

	hookPath := filepath.Join(t.TempDir(), "pre-push")
	writeHookProcessFixture(t, filepath.Dir(hookPath), filepath.Base(hookPath), "#!/bin/sh\n"+generateHookSection("pre-push"))
	controlledPath := hookProcessShellPath(t, binDir)

	controlScript := `PATH=$1
export PATH
shift
case "$1" in
  "") ;;
  e) set -e ;;
  u) set -u ;;
  eu) set -eu ;;
  *) exit 95 ;;
esac
shift
_bd_test_hook=$1
shift
. "$_bd_test_hook"
`
	shellPath := hookProcessShell(t)
	commandArgs := []string{"--noprofile", "--norc", "-c", controlScript, "generated-hook-test", controlledPath, tc.shellOption, hookProcessShellPath(t, hookPath)}
	if tc.usePOSIXSh {
		shellPath = hookProcessPOSIXShell(t)
		commandArgs = []string{"-c", controlScript, "generated-hook-test", controlledPath, tc.shellOption, hookProcessShellPath(t, hookPath)}
	}
	commandArgs = append(commandArgs, tc.args...)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, shellPath, commandArgs...)
	cmd.WaitDelay = time.Second
	cmd.Env = append(append(hookProcessEnv(), "HOOK_TEST_BD_EXIT="+strconv.Itoa(tc.bdExit)), tc.env...)
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("generated hook exceeded process-test deadline: %v\n%s", ctx.Err(), string(output))
	}
	exitCode := 0
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run generated hook: %v\n%s", err, string(output))
		}
		exitCode = exitErr.ExitCode()
	}
	return hookProcessResult{output: string(output), exitCode: exitCode}
}

func writeHookProcessFixture(t *testing.T, dir, name, body string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write %s fixture: %v", name, err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatalf("make %s fixture executable: %v", name, err)
	}
}

func assertHookProcessBDInvocation(t *testing.T, output, hookName string, hookArgs ...string) {
	t.Helper()
	wantArgs := append([]string{"hooks", "run", hookName}, hookArgs...)
	if marker := fmt.Sprintf("bd-argc=%d", len(wantArgs)); !strings.Contains(output, marker) {
		t.Errorf("output missing %q\n%s", marker, output)
	}
	for index, arg := range wantArgs {
		marker := fmt.Sprintf("bd-arg-%d=<%s>", index, arg)
		if !strings.Contains(output, marker) {
			t.Errorf("output missing argument marker %q\n%s", marker, output)
		}
	}
}

func hookProcessShell(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		gitPath, err := exec.LookPath("git.exe")
		if err != nil {
			t.Fatalf("Git for Windows is required to locate Git Bash: %v", err)
		}
		dir := filepath.Dir(gitPath)
		for range 5 {
			for _, candidate := range []string{filepath.Join(dir, "bash.exe"), filepath.Join(dir, "bin", "bash.exe")} {
				if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
					return candidate
				}
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
		t.Fatalf("could not locate Git Bash beside %s", gitPath)
	}
	shell, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("Bash is required to exercise generated hooks: %v", err)
	}
	return shell
}

func hookProcessPOSIXShell(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		bashPath := hookProcessShell(t)
		gitRoot := filepath.Dir(filepath.Dir(bashPath))
		candidate := filepath.Join(gitRoot, "usr", "bin", "sh.exe")
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
		t.Fatalf("could not locate Git for Windows POSIX sh beside %s", bashPath)
	}
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Fatalf("POSIX sh is required to exercise generated hooks: %v", err)
	}
	return shell
}

func hookProcessShellPath(t *testing.T, path string) string {
	t.Helper()
	absolute, err := filepath.Abs(path)
	if err != nil {
		t.Fatalf("resolve shell path %s: %v", path, err)
	}
	if runtime.GOOS != "windows" {
		return filepath.ToSlash(absolute)
	}
	volume := filepath.VolumeName(absolute)
	if len(volume) != 2 || volume[1] != ':' {
		t.Fatalf("Git Bash fixture path must use a drive-letter volume: %q", absolute)
	}
	return "/" + strings.ToLower(volume[:1]) + filepath.ToSlash(absolute[len(volume):])
}

func hookProcessEnv() []string {
	env := make([]string, 0, len(os.Environ())+2)
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		if upper == "BASH_ENV" || upper == "BASHOPTS" || upper == "ENV" || upper == "SHELLOPTS" ||
			upper == "BEADS_HOOK_TIMEOUT" || upper == "HOOK_TEST_BD_EXIT" {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "BASH_ENV=", "ENV=")
}
