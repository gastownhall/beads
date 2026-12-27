package scripts_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// The keychains the stub security(1) starts with: the login keychain, which is
// the default, then one whose path has a space in it.
const (
	stubLoginKeychain  = "/Users/runner/Library/Keychains/login.keychain-db"
	stubSpacedKeychain = "/Library/Keychains/Team Shared.keychain-db"
	// What the stub `openssl rand -hex 16` prints: the throwaway keychain's
	// password.
	stubKeychainPassword = "5d1c7a2ecafe0canary0keychain0pw0"
)

// TestOSKeychainScriptUsesAThrowawayMacOSKeychain: on macOS,
// scripts/ci/test-os-keychain.sh runs TestRealKeychainRoundTrip in a keychain
// of its own. A CI runner's login keychain can be locked with no one to
// unlock it, and security(1) then waits on its dialog. The script must:
//   - create the keychain under RUNNER_TEMP with a password it never prints,
//     set it never to lock, and unlock it;
//   - make it the user's default keychain and the whole of the user's search
//     list, so no lookup that finds nothing falls through to the login
//     keychain;
//   - on exit, whether the round trip passed or failed, restore the search
//     list and the default (when there was one), and delete the keychain.
//
// On Windows, and when a store test fails first, it touches no keychain.
// Run against a stub security(1), openssl and go that record every call.
func TestOSKeychainScriptUsesAThrowawayMacOSKeychain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("runs the script's macOS branch under a Unix shell with a stub security(1); the Windows leg runs the script itself")
	}
	t.Run("round trip passes", func(t *testing.T) {
		run := runOSKeychainScript(t, osKeychainScenario{host: "macOS", hasDefault: true})
		if run.err != nil {
			t.Fatalf("script failed: %v\n%s", run.err, run.output)
		}
		run.checkMacOS(t, true)
	})
	t.Run("round trip fails", func(t *testing.T) {
		run := runOSKeychainScript(t, osKeychainScenario{host: "macOS", hasDefault: true, failTest: "TestRealKeychainRoundTrip"})
		if exitCode(run.err) != 1 {
			t.Fatalf("exit = %v, want 1\n%s", run.err, run.output)
		}
		run.checkMacOS(t, true)
	})
	t.Run("no default keychain", func(t *testing.T) {
		// Nothing to restore the default to: the script leaves it alone.
		run := runOSKeychainScript(t, osKeychainScenario{host: "macOS"})
		if run.err != nil {
			t.Fatalf("script failed: %v\n%s", run.err, run.output)
		}
		run.checkMacOS(t, false)
	})
	t.Run("a store test fails", func(t *testing.T) {
		run := runOSKeychainScript(t, osKeychainScenario{host: "macOS", hasDefault: true, failTest: "TestNamedRemoteKeyring"})
		if exitCode(run.err) != 1 {
			t.Fatalf("exit = %v, want 1\n%s", run.err, run.output)
		}
		if got := run.securityCalls(); len(got) != 0 {
			t.Fatalf("the script used security(1) before the round trip: %q", got)
		}
		if got := run.goCalls(); len(got) != 1 || strings.Contains(got[0], "TestRealKeychainRoundTrip") {
			t.Fatalf("go calls = %q, want the store tests alone", got)
		}
		run.checkStateUnchanged(t, true)
	})
	t.Run("Windows", func(t *testing.T) {
		run := runOSKeychainScript(t, osKeychainScenario{host: "Windows", hasDefault: true})
		if run.err != nil {
			t.Fatalf("script failed: %v\n%s", run.err, run.output)
		}
		if got := run.securityCalls(); len(got) != 0 {
			t.Fatalf("the Windows leg used security(1): %q", got)
		}
		calls := run.goCalls()
		if len(calls) != 2 || calls[1] != "go\ttest\tTestRealKeychainRoundTrip\tBD_TEST_REAL_KEYCHAIN=1" {
			t.Fatalf("go calls = %q, want the store tests, then the round trip", calls)
		}
	})
}

type osKeychainScenario struct {
	host       string // macOS or Windows, the script's argument
	hasDefault bool   // the user has a default keychain to begin with
	failTest   string // the test the stub go fails, or ""
}

type osKeychainRun struct {
	output     string
	err        error
	calls      []string // every security and go call, arguments tab-separated
	state      string   // the stub security(1)'s state directory
	runnerTemp string
}

func (r osKeychainRun) securityCalls() []string {
	var out []string
	for _, c := range r.calls {
		if strings.HasPrefix(c, "security\t") {
			out = append(out, c)
		}
	}
	return out
}

func (r osKeychainRun) goCalls() []string {
	var out []string
	for _, c := range r.calls {
		if strings.HasPrefix(c, "go\t") {
			out = append(out, c)
		}
	}
	return out
}

// checkMacOS checks the macOS sequence: the store tests; the throwaway
// keychain's setup and its check; the round trip, which sees it as the
// unlocked default and the only entry of the search list; then the restore.
func (r osKeychainRun) checkMacOS(t *testing.T, hadDefault bool) {
	t.Helper()
	if strings.Contains(r.output, stubKeychainPassword) {
		t.Fatalf("the script printed the keychain password:\n%s", r.output)
	}
	var keychain string
	for _, c := range r.calls {
		if f := strings.Split(c, "\t"); len(f) == 5 && f[1] == "create-keychain" {
			keychain = f[4]
		}
	}
	if keychain == "" {
		t.Fatalf("no create-keychain call: %q\n%s", r.calls, r.output)
	}
	physicalTemp, err := filepath.EvalSymlinks(r.runnerTemp)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(keychain, physicalTemp+string(filepath.Separator)) || filepath.Base(keychain) != "bd-test.keychain-db" {
		t.Fatalf("throwaway keychain %q is not a bd-test.keychain-db under RUNNER_TEMP %q", keychain, physicalTemp)
	}
	want := []string{
		"go\ttest\t" + osKeychainStoreSelector(t) + "\tBD_TEST_REAL_KEYCHAIN=",
		"security\tlist-keychains\t-d\tuser",
		"security\tdefault-keychain\t-d\tuser",
		"security\tcreate-keychain\t-p\t" + stubKeychainPassword + "\t" + keychain,
		"security\tset-keychain-settings\t" + keychain,
		"security\tunlock-keychain\t-p\t" + stubKeychainPassword + "\t" + keychain,
		"security\tlist-keychains\t-d\tuser\t-s\t" + keychain,
		"security\tdefault-keychain\t-d\tuser\t-s\t" + keychain,
		"security\tdefault-keychain\t-d\tuser",
		"security\tlist-keychains\t-d\tuser",
		"go\ttest\tTestRealKeychainRoundTrip\tBD_TEST_REAL_KEYCHAIN=1\tdefault=" + keychain + "\tsearch=" + keychain + "\tunlocked=" + keychain,
	}
	if hadDefault {
		want = append(want, "security\tdefault-keychain\t-d\tuser\t-s\t"+stubLoginKeychain)
	}
	want = append(want,
		"security\tlist-keychains\t-d\tuser\t-s\t"+stubLoginKeychain+"\t"+stubSpacedKeychain,
		"security\tdelete-keychain\t"+keychain,
	)
	if !slices.Equal(r.calls, want) {
		t.Fatalf("calls:\n%s\nwant:\n%s\noutput:\n%s", strings.Join(r.calls, "\n"), strings.Join(want, "\n"), r.output)
	}
	if _, err := os.Stat(filepath.Dir(keychain)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the throwaway keychain's directory is still there: %v", err)
	}
	r.checkStateUnchanged(t, hadDefault)
}

// checkStateUnchanged checks that the user's search list, and the default
// keychain when there was one, are as the stub started them.
func (r osKeychainRun) checkStateUnchanged(t *testing.T, hadDefault bool) {
	t.Helper()
	search, err := os.ReadFile(filepath.Join(r.state, "search"))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(search); got != stubLoginKeychain+"\n"+stubSpacedKeychain+"\n" {
		t.Fatalf("search list after the script = %q", got)
	}
	if !hadDefault {
		return
	}
	defaultKeychain, err := os.ReadFile(filepath.Join(r.state, "default"))
	if err != nil || string(defaultKeychain) != stubLoginKeychain+"\n" {
		t.Fatalf("default keychain after the script = %q, %v; want %s", defaultKeychain, err, stubLoginKeychain)
	}
}

// osKeychainStoreSelector is the stub go's record of the store tests' run:
// the script's store list, then the mode-bit test.
func osKeychainStoreSelector(t *testing.T) string {
	t.Helper()
	script, err := os.ReadFile(filepath.Join(sourceRepoRoot(t), "scripts", "ci", "test-os-keychain.sh"))
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile(`(?s)\nstores=\(\n(.*?)\n\)\n`).FindSubmatch(script)
	if block == nil {
		t.Fatal("no stores=( ... ) list in scripts/ci/test-os-keychain.sh")
	}
	return strings.Join(append(strings.Fields(string(block[1])), "TestFileStoreRefusesAFileOthersCanRead"), "|")
}

// runOSKeychainScript runs the script in a copy of the repository layout it
// needs, with stub go, security and openssl first on PATH.
func runOSKeychainScript(t *testing.T, scenario osKeychainScenario) osKeychainRun {
	t.Helper()
	bash := requireHostTool(t, "bash")
	src := sourceRepoRoot(t)
	root, bin, state := t.TempDir(), t.TempDir(), t.TempDir()
	runnerTemp := filepath.Join(t.TempDir(), "runner temp")
	if err := os.MkdirAll(runnerTemp, 0o700); err != nil {
		t.Fatal(err)
	}

	script, err := os.ReadFile(filepath.Join(src, "scripts", "ci", "test-os-keychain.sh"))
	if err != nil {
		t.Fatal(err)
	}
	buildflags, err := os.ReadFile(filepath.Join(src, ".buildflags"))
	if err != nil {
		t.Fatal(err)
	}
	// The script requires every test it runs to be declared in cmd/bd.
	var decls strings.Builder
	decls.WriteString("package main\n\nimport \"testing\"\n\n")
	for _, name := range slices.Compact(slices.Sorted(slices.Values(regexp.MustCompile(`\bTest[A-Z][A-Za-z0-9_]*`).FindAllString(string(script), -1)))) {
		decls.WriteString("func " + name + "(t *testing.T) {}\n")
	}
	for path, body := range map[string]string{
		filepath.Join(root, "scripts", "ci", "test-os-keychain.sh"): string(script),
		filepath.Join(root, ".buildflags"):                          string(buildflags),
		filepath.Join(root, "cmd", "bd", "stores_test.go"):          decls.String(),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	search := stubLoginKeychain + "\n" + stubSpacedKeychain + "\n"
	if err := os.WriteFile(filepath.Join(state, "search"), []byte(search), 0o600); err != nil {
		t.Fatal(err)
	}
	if scenario.hasDefault {
		if err := os.WriteFile(filepath.Join(state, "default"), []byte(stubLoginKeychain+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(state, "calls"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	writeExecutable(t, filepath.Join(bin, "security"), stubSecurity)
	writeExecutable(t, filepath.Join(bin, "go"), stubKeychainGo)
	writeExecutable(t, filepath.Join(bin, "openssl"), "#!/bin/sh\nif [ \"$*\" != 'rand -hex 16' ]; then echo \"openssl: unexpected $*\" >&2; exit 2; fi\necho "+stubKeychainPassword+"\n")

	goos := "darwin"
	if scenario.host == "Windows" {
		goos = "windows"
	}
	commandPath := bin + ":" + os.Getenv("PATH") + ":/usr/bin:/bin"
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"BEADS_TEST_COMMAND_PATH=" + commandPath,
		"LC_ALL=C",
		"LANG=C",
		"BASH_ENV=",
		"ENV=",
		"HOME=" + t.TempDir(),
		"TMPDIR=" + t.TempDir(),
		"RUNNER_TEMP=" + runnerTemp,
		"STUB_KEYCHAIN_STATE=" + state,
		"STUB_GOOS=" + goos,
		"STUB_FAIL_TEST=" + scenario.failTest,
	}
	for _, tool := range []string{"go", "security", "openssl"} {
		requireShellCommandPath(t, bash, root, env, tool, filepath.Join(bin, tool))
	}
	cmd := exec.Command(bash, "--noprofile", "--norc", "-c", `PATH="$BEADS_TEST_COMMAND_PATH"; export PATH; exec "$BASH" --noprofile --norc "$@"`, "script-test", "scripts/ci/test-os-keychain.sh", scenario.host)
	cmd.Dir = root
	cmd.Env = env
	output, runErr := cmd.CombinedOutput()
	return osKeychainRun{output: string(output), err: runErr, calls: readCallLines(t, filepath.Join(state, "calls")), state: state, runnerTemp: runnerTemp}
}

// stubSecurity keeps the user's keychain search list and default keychain in
// $STUB_KEYCHAIN_STATE, prints them the way security(1) does (each path
// quoted on an indented line), and records every call.
const stubSecurity = `#!/bin/sh
set -eu
state="$STUB_KEYCHAIN_STATE"
{
  printf 'security'
  for arg in "$@"; do printf '\t%s' "$arg"; done
  printf '\n'
} >>"$state/calls"
listing() {
  while IFS= read -r path; do
    if [ -n "$path" ]; then printf '    "%s"\n' "$path"; fi
  done <"$1"
}
command=$1
shift
case "$command" in
list-keychains|default-keychain)
  if [ "${1-}" != -d ] || [ "${2-}" != user ]; then echo "security: expected -d user" >&2; exit 2; fi
  shift 2
  file=search
  if [ "$command" = default-keychain ]; then file=default; fi
  if [ "${1-}" = -s ]; then
    shift
    if [ "$command" = default-keychain ] && [ $# -gt 1 ]; then echo "security: one default keychain" >&2; exit 2; fi
    : >"$state/$file.new"
    for path in "$@"; do printf '%s\n' "$path" >>"$state/$file.new"; done
    if [ -s "$state/$file.new" ] || [ "$file" = search ]; then mv "$state/$file.new" "$state/$file"; else rm -f "$state/$file.new" "$state/$file"; fi
  elif [ -s "$state/$file" ]; then
    listing "$state/$file"
  elif [ "$file" = default ]; then
    echo 'security: SecKeychainCopyDomainDefault: A default keychain could not be found.' >&2
    exit 50
  fi
  ;;
create-keychain)
  if [ "${1-}" != -p ] || [ $# -ne 3 ]; then echo "security: expected -p PASSWORD KEYCHAIN" >&2; exit 2; fi
  printf '%s\n' "$2" >"$state/password"
  : >"$3"
  ;;
set-keychain-settings)
  if [ $# -ne 1 ]; then echo "security: expected the keychain alone" >&2; exit 2; fi
  ;;
unlock-keychain)
  if [ "${1-}" != -p ] || [ $# -ne 3 ]; then echo "security: expected -p PASSWORD KEYCHAIN" >&2; exit 2; fi
  if [ "$2" != "$(cat "$state/password")" ]; then echo "security: wrong password" >&2; exit 51; fi
  printf '%s\n' "$3" >"$state/unlocked"
  ;;
delete-keychain)
  if [ $# -ne 1 ]; then echo "security: expected one keychain" >&2; exit 2; fi
  rm -f "$1"
  grep -vxF -- "$1" "$state/search" >"$state/search.new" || true
  mv "$state/search.new" "$state/search"
  ;;
*)
  echo "security: unexpected command $command" >&2
  exit 64
  ;;
esac
`

// stubKeychainGo answers go env with $STUB_GOOS and go test with a result
// line per selected test: SKIP for the mode-bit test on Windows, FAIL for
// $STUB_FAIL_TEST, PASS otherwise. It records each test run, with what the
// macOS round trip would find: the default keychain, the search list and the
// unlocked keychain.
const stubKeychainGo = `#!/bin/sh
set -eu
state="$STUB_KEYCHAIN_STATE"
case "${1-}" in
env) printf '%s\n%s\n' "$STUB_GOOS" "$STUB_GOOS"; exit 0 ;;
test) ;;
*) echo "go: unexpected $*" >&2; exit 64 ;;
esac
selector=''
previous=''
for arg in "$@"; do
  if [ "$previous" = -run ]; then selector=$arg; fi
  previous=$arg
done
names=$(printf '%s' "$selector" | sed -e 's/^\^(//' -e 's/)\$$//')
{
  printf 'go\ttest\t%s\tBD_TEST_REAL_KEYCHAIN=%s' "$names" "${BD_TEST_REAL_KEYCHAIN-}"
  if [ "${BD_TEST_REAL_KEYCHAIN-}" = 1 ] && [ "$STUB_GOOS" = darwin ]; then
    printf '\tdefault=%s\tsearch=%s\tunlocked=%s' "$(cat "$state/default" 2>/dev/null || true)" "$(tr '\n' '|' <"$state/search" | sed 's/|$//')" "$(cat "$state/unlocked" 2>/dev/null || true)"
  fi
  printf '\n'
} >>"$state/calls"
status=0
for name in $(printf '%s' "$names" | tr '|' ' '); do
  if [ "$name" = TestFileStoreRefusesAFileOthersCanRead ] && [ "$STUB_GOOS" = windows ]; then
    printf '%s\n' "--- SKIP: $name (0.00s)"
  elif [ "$name" = "${STUB_FAIL_TEST-}" ]; then
    printf '%s\n' "--- FAIL: $name (0.00s)"
    status=1
  else
    printf '%s\n' "=== RUN   $name" "--- PASS: $name (0.01s)"
  fi
done
exit "$status"
`
