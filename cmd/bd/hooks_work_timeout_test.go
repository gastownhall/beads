package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/config"
)

func TestHookWorkTimeout(t *testing.T) {
	tests := []struct {
		name        string
		value       string
		want        time.Duration
		wantWarning bool
	}{
		{name: "unset uses default", value: "", want: hookWorkTimeoutDefault},
		{name: "positive whole seconds", value: "17", want: 17 * time.Second},
		{name: "leading zero", value: "017", want: 17 * time.Second},
		{name: "zero", value: "0", want: hookWorkTimeoutDefault, wantWarning: true},
		{name: "all-zero digits", value: "000", want: hookWorkTimeoutDefault, wantWarning: true},
		{name: "negative", value: "-5", want: hookWorkTimeoutDefault, wantWarning: true},
		{name: "explicit plus sign", value: "+5", want: hookWorkTimeoutDefault, wantWarning: true},
		{name: "unit suffix", value: "12s", want: hookWorkTimeoutDefault, wantWarning: true},
		{name: "option-looking value", value: "--help", want: hookWorkTimeoutDefault, wantWarning: true},
		{name: "surrounding space", value: " 5", want: hookWorkTimeoutDefault, wantWarning: true},
		{name: "overflows a duration", value: "9223372036854775807", want: hookWorkTimeoutDefault, wantWarning: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(hookWorkTimeoutEnv, tt.value)
			var got time.Duration
			stderr := captureHookStderr(t, func() { got = hookWorkTimeout() })
			if got != tt.want {
				t.Errorf("hookWorkTimeout() = %s, want %s", got, tt.want)
			}
			if warned := strings.Contains(stderr, "invalid "+hookWorkTimeoutEnv); warned != tt.wantWarning {
				t.Errorf("invalid-value warning = %v, want %v; stderr:\n%s", warned, tt.wantWarning, stderr)
			}
		})
	}
}

// importHookFixture prepares a workspace whose post-merge import runs stub as
// bd, with a one-second work budget, and returns the file stub touches when
// it starts so a test can prove the stand-in ran.
func importHookFixture(t *testing.T, stub string) (started string) {
	t.Helper()
	tmp := t.TempDir()
	beadsDir := filepath.Join(tmp, ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "issues.jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A project file makes this a beads directory beads.FindBeadsDir accepts.
	if err := os.WriteFile(filepath.Join(beadsDir, "config.yaml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEADS_DIR", beadsDir)

	binDir := t.TempDir()
	started = filepath.Join(t.TempDir(), "bd-started")
	writeHookProcessFixture(t, binDir, "bd", "#!/bin/sh\ntouch '"+started+"'\n"+stub)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(hookWorkTimeoutEnv, "1")

	t.Chdir(tmp)
	initConfigForTest(t)
	config.Set("import.auto", true)
	config.Set("sync.remote", "")
	return started
}

// A post-merge `bd import` that stalls must not hold the merge: at the work
// budget it is stopped and the hook continues with a warning. The stand-in
// ignores SIGTERM (and passes that on to the sleep it execs), so only the kill
// that follows hookWorkKillAfter ends it, and it stalls for far longer than
// the test allows.
func TestImportJSONLForSync_StalledImportIsStopped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the bd stand-in is a POSIX shell script")
	}
	started := importHookFixture(t, "trap '' TERM\nexec sleep 60\n")

	begin := time.Now()
	stderr := captureHookStderr(t, func() { importJSONLForSync("post-merge") })
	elapsed := time.Since(begin)

	if _, err := os.Stat(started); err != nil {
		t.Fatalf("the bd import stand-in never ran, so the test proves nothing: %v\nstderr:\n%s", err, stderr)
	}
	if limit := time.Second + hookWorkKillAfter + 5*time.Second; elapsed > limit {
		t.Errorf("stalled import held the hook for %s, want under %s", elapsed, limit)
	}
	if want := "beads: post-merge hook: bd import did not finish within 1s"; !strings.Contains(stderr, want) {
		t.Errorf("stderr missing %q:\n%s", want, stderr)
	}
	if strings.Contains(stderr, "import warning") {
		t.Errorf("a timed-out import was also reported as an ordinary failure:\n%s", stderr)
	}
}

// The chained <hook>.old is the user's own gate: beads' work budget must not
// cut it short, and its status must reach git (GH#2732). This guards the Go
// side, which never bounded the chained hook; the shell deadline that did is
// covered by testHookProcessSlowBDIsNotCutOff.
func TestRunChainedHookIsNotBoundedByHookWorkTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chained .old fixtures are POSIX shell scripts")
	}
	repoDir := setupGuardTestRepo(t)
	hooksDir := filepath.Join(repoDir, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nsleep 2\nexit 7\n"
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-commit.old"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(hookWorkTimeoutEnv, "1")

	if code := runChainedHook("pre-commit", nil); code != 7 {
		t.Fatalf("runChainedHook() = %d, want the chained hook's own status 7", code)
	}
}

// exportHookFixture prepares a repository whose pre-commit export runs stub as
// bd, with a one-second work budget and a staged .beads file so the export
// gate opens. It returns the repository root and the JSONL path the export
// writes; stub receives that path as $3.
func exportHookFixture(t *testing.T, stub string) (repo, jsonl string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo = filepath.Join(root, "repo")
	beadsDir := filepath.Join(repo, ".beads")
	jsonl = filepath.Join(beadsDir, "issues.jsonl")
	writeFileForWorktreeTest(t, filepath.Join(beadsDir, "metadata.json"), []byte("{}\n"))
	runGitForWorktreeTest(t, repo, "init", "-q", "-b", "main")
	runGitForWorktreeTest(t, repo, "config", "user.email", "test@example.com")
	runGitForWorktreeTest(t, repo, "config", "user.name", "test")
	runGitForWorktreeTest(t, repo, "add", ".beads/metadata.json")

	binDir := t.TempDir()
	writeHookProcessFixture(t, binDir, "bd", "#!/bin/sh\n"+stub)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(hookWorkTimeoutEnv, "1")
	t.Setenv("BEADS_DIR", beadsDir)
	t.Chdir(repo)

	initConfigForTest(t)
	config.Set("export.auto", true)
	config.Set("export.git-add", true)
	config.Set("export.path", "issues.jsonl")
	config.Set("no-git-ops", false)
	config.Set("sync.remote", "")
	config.Set("sync.git-remote", "")
	return repo, jsonl
}

// A pre-commit `bd export` that stalls is stopped at the work budget, and what
// it may have written is not staged: the commit goes ahead without the export
// rather than with a half-written one.
func TestExportJSONLForCommit_StalledExportIsNotStaged(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the bd stand-in is a POSIX shell script")
	}
	repo, jsonl := exportHookFixture(t, `printf '%s\n' '{"id":"bd-partial"}' > "$3"
trap '' TERM
exec sleep 60
`)

	begin := time.Now()
	stderr := captureHookStderr(t, exportJSONLForCommit)
	elapsed := time.Since(begin)

	if _, err := os.Stat(jsonl); err != nil {
		t.Fatalf("the bd export stand-in never wrote the JSONL, so the test proves nothing: %v\nstderr:\n%s", err, stderr)
	}
	if limit := time.Second + hookWorkKillAfter + 5*time.Second; elapsed > limit {
		t.Errorf("stalled export held the commit for %s, want under %s", elapsed, limit)
	}
	if want := "beads: pre-commit hook: bd export did not finish within 1s"; !strings.Contains(stderr, want) {
		t.Errorf("stderr missing %q:\n%s", want, stderr)
	}
	if staged := stagedPathsForWorktreeTest(t, repo); slices.Contains(staged, ".beads/issues.jsonl") {
		t.Errorf("staged paths = %v: a timed-out export was staged", staged)
	}
}

// An export that answers the deadline's SIGTERM by finishing and exiting 0
// succeeded: Wait reports the deadline, but the JSONL is complete and is
// staged like any other export.
func TestExportJSONLForCommit_ExportFinishingOnSIGTERMIsStaged(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the bd stand-in is a POSIX shell script")
	}
	repo, jsonl := exportHookFixture(t, `trap 'printf "%s\n" "{\"id\":\"bd-flushed\"}" > "$3"; exit 0' TERM
sleep 60 &
wait
`)

	stderr := captureHookStderr(t, exportJSONLForCommit)

	if got, want := readFileForWorktreeTest(t, jsonl), `{"id":"bd-flushed"}`+"\n"; got != want {
		t.Fatalf("JSONL = %q, want the stand-in's flushed %q (did the SIGTERM trap run?)\nstderr:\n%s", got, want, stderr)
	}
	if strings.Contains(stderr, "did not finish") || strings.Contains(stderr, "beads: pre-commit export warning:") {
		t.Errorf("an export that exited 0 was reported as failed:\n%s", stderr)
	}
	if staged := stagedPathsForWorktreeTest(t, repo); !slices.Contains(staged, ".beads/issues.jsonl") {
		t.Errorf("staged paths = %v, want .beads/issues.jsonl among them", staged)
	}
}
