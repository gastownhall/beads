package scripts_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// gitRepoLocationEnvKeys mirrors internal/testutil's gitRepoLocationKeys: the
// git variables that name a repository, work tree, index, object store, ref
// namespace or config file outright, and so override what git finds from a
// fixture's working directory or -C.
var gitRepoLocationEnvKeys = []string{
	"GIT_ALTERNATE_OBJECT_DIRECTORIES",
	"GIT_COMMON_DIR",
	"GIT_CONFIG",
	"GIT_DIR",
	"GIT_INDEX_FILE",
	"GIT_NAMESPACE",
	"GIT_OBJECT_DIRECTORY",
	"GIT_WORK_TREE",
}

// fixtureGitScript is what a test fixture does to its own t.TempDir()
// repository: init it and write config. Its argument is that directory. With
// an inherited GIT_DIR, `git init <dir>` reinitializes GIT_DIR instead and
// `git -C <dir> config` writes GIT_DIR's config (or GIT_CONFIG's file): the
// test.value=hello-world and Test User identity that landed in a developer's
// own beads clone. It then prints every location key it still sees.
const fixtureGitScript = `set -eu
fixture="$1"
git init -q "$fixture"
git -C "$fixture" config test.value hello-world
git -C "$fixture" config user.name "Test User"
for key in ` + "GIT_ALTERNATE_OBJECT_DIRECTORIES GIT_COMMON_DIR GIT_CONFIG GIT_DIR GIT_INDEX_FILE GIT_NAMESPACE GIT_OBJECT_DIRECTORY GIT_WORK_TREE" + `; do
	if printenv "$key" >/dev/null; then
		printf 'inherited %s\n' "$key"
	fi
done
`

// TestTestWrappersDropInheritedGitRepoLocation pins that both hermetic test
// wrappers, tools/bazel/test_env.sh (every `bazel test` action) and
// scripts/ci/lib/test-env.sh (scripts/test.sh and pr-core's `go test`), drop
// the git repository-location variables before the test runs. A git hook
// exports GIT_DIR and GIT_INDEX_FILE to its children, and `--test_env=GIT_DIR`
// forwards one into a Bazel action; either way every fixture that runs git with
// only a working directory then writes into the outer repository (GH#7706).
// Per-package TestMain scrubs cover the packages that have them; the wrappers
// cover every package they run, including ones that cannot import testutil.
func TestTestWrappersDropInheritedGitRepoLocation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not preserve Unix executable bits")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatalf("bash is required to exercise the test wrappers: %v", err)
	}
	repoRoot := sourceRepoRoot(t)

	wrappers := []struct {
		name string
		argv func(t *testing.T) (args []string, env []string)
	}{
		{
			name: "tools/bazel/test_env.sh",
			argv: func(t *testing.T) ([]string, []string) {
				// The wrapper refuses to run without the hermetic dolt in its
				// runfiles; a stub stands in for it.
				runfiles := t.TempDir()
				hermeticBin := filepath.Join(runfiles, "_main", "tools", "bazel", "hermetic_bin")
				if err := os.MkdirAll(hermeticBin, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(hermeticBin, "dolt"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				args := []string{filepath.Join(repoRoot, "tools", "bazel", "test_env.sh"), bash, "-c", fixtureGitScript, "fixture"}
				env := []string{"RUNFILES_DIR=" + runfiles, "TEST_WORKSPACE=_main"}
				return args, env
			},
		},
		{
			name: "scripts/ci/lib/test-env.sh",
			argv: func(t *testing.T) ([]string, []string) {
				enter := `set -eu
source "$1"
beads_test_env_enter
shift
"$@"
`
				args := []string{"-c", enter, "enter", filepath.Join(repoRoot, "scripts", "ci", "lib", "test-env.sh"), bash, "-c", fixtureGitScript, "fixture"}
				return args, nil
			},
		},
	}

	// hook is what git hands every hook it runs: GIT_DIR and GIT_INDEX_FILE.
	// With only these, the fixture's writes land in the outer .git/config.
	// every adds the other location keys; GIT_CONFIG then takes the config
	// writes to the file it names.
	shapes := []struct {
		name string
		env  func(outerGit, outer, decoyConfig string) []string
	}{
		{
			name: "hook",
			env: func(outerGit, _, _ string) []string {
				return []string{"GIT_DIR=" + outerGit, "GIT_INDEX_FILE=" + filepath.Join(outerGit, "index")}
			},
		},
		{
			name: "every",
			env: func(outerGit, outer, decoyConfig string) []string {
				return []string{
					"GIT_DIR=" + outerGit,
					"GIT_WORK_TREE=" + outer,
					"GIT_INDEX_FILE=" + filepath.Join(outerGit, "index"),
					"GIT_COMMON_DIR=" + outerGit,
					"GIT_OBJECT_DIRECTORY=" + filepath.Join(outerGit, "objects"),
					"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + filepath.Join(outerGit, "objects"),
					"GIT_NAMESPACE=outer",
					"GIT_CONFIG=" + decoyConfig,
				}
			},
		},
	}

	for _, wrapper := range wrappers {
		for _, shape := range shapes {
			t.Run(wrapper.name+"/"+shape.name, func(t *testing.T) {
				// The outer repository a hook would name: the developer's own clone.
				outer := t.TempDir()
				initCmd := exec.Command("git", "init", "-q", outer)
				initCmd.Env = filterEnv(os.Environ(), gitRepoLocationEnvKeys...)
				if out, err := initCmd.CombinedOutput(); err != nil {
					t.Fatalf("git init outer: %v\n%s", err, out)
				}
				outerGit := filepath.Join(outer, ".git")
				outerConfig := filepath.Join(outerGit, "config")
				outerConfigBefore := readFileBytes(t, outerConfig)
				decoyConfig := filepath.Join(t.TempDir(), "leaked.gitconfig")
				const decoyConfigBefore = "[user]\n\tname = decoy\n"
				if err := os.WriteFile(decoyConfig, []byte(decoyConfigBefore), 0o600); err != nil {
					t.Fatal(err)
				}
				fixture := filepath.Join(t.TempDir(), "fixture")

				args, extraEnv := wrapper.argv(t)
				args = append(args, fixture)
				env := filterEnv(os.Environ(), append([]string{
					"BEADS_TEST_ENV_ACTIVE", "BEADS_TEST_ENV_ROOT", "BEADS_TEST_ENV_DISABLE", "BEADS_TEST_ENV_KEEP",
					"BEADS_CI_TEST_ENV_SH_LOADED", "RUNFILES_DIR", "RUNFILES_MANIFEST_FILE", "TEST_WORKSPACE",
				}, gitRepoLocationEnvKeys...)...)
				env = append(env, extraEnv...)
				env = append(env, shape.env(outerGit, outer, decoyConfig)...)

				cmd := exec.Command(bash, args...)
				cmd.Dir = t.TempDir()
				cmd.Env = env
				out, runErr := cmd.CombinedOutput()

				// Check the outer repository first: a fixture that fails half
				// way has still written whatever it wrote.
				if got := readFileBytes(t, outerConfig); !bytes.Equal(got, outerConfigBefore) {
					t.Errorf("%s let an inherited GIT_DIR route the fixture into the outer repository; %s is now:\n%s", wrapper.name, outerConfig, got)
				}
				if got := readFileBytes(t, decoyConfig); string(got) != decoyConfigBefore {
					t.Errorf("%s let an inherited GIT_CONFIG route the fixture's config writes into %s:\n%s", wrapper.name, decoyConfig, got)
				}
				for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
					if key, ok := strings.CutPrefix(line, "inherited "); ok {
						t.Errorf("%s passed %s through to the test process", wrapper.name, key)
					}
				}
				if runErr != nil {
					t.Fatalf("fixture under %s failed: %v\n%s", wrapper.name, runErr, out)
				}
				// The fixture really ran, in its own repository.
				getCmd := exec.Command("git", "config", "--file", filepath.Join(fixture, ".git", "config"), "--get", "test.value")
				getCmd.Env = filterEnv(os.Environ(), gitRepoLocationEnvKeys...)
				got, err := getCmd.CombinedOutput()
				if err != nil || strings.TrimSpace(string(got)) != "hello-world" {
					t.Fatalf("fixture repository %s has test.value %q (err %v), want hello-world; wrapper output:\n%s", fixture, got, err, out)
				}
			})
		}
	}
}

func readFileBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}
