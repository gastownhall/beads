package dolt

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/doltversion"
	"github.com/steveyegge/beads/internal/githooksenv"
)

// The bootstrap clone does not route through prepareDoltCLITransferCommand;
// its env needs the git-trace scrub and the no-hooks override itself.
func TestBootstrapCloneCmdEnvIsGuarded(t *testing.T) {
	t.Setenv("GIT_TRACE", "1")
	t.Setenv("GIT_CURL_VERBOSE", "1")

	cmd := bootstrapCloneCmd(context.Background(), "dolt", "git+https://example.com/repo.git", filepath.Join(t.TempDir(), "beads"), "")
	if cmd.Env == nil {
		t.Fatal("bootstrapCloneCmd() left cmd.Env nil; the clone would inherit stderr-directed git tracing")
	}
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "GIT_TRACE=") || strings.HasPrefix(kv, "GIT_CURL_VERBOSE=") {
			t.Errorf("bootstrapCloneCmd() kept %q; stderr-directed git tracing must be scrubbed", kv)
		}
	}
	if got := githooksenv.Extract(cmd.Env); !strings.Contains(got, githooksenv.NoHooksParam) {
		t.Errorf("bootstrapCloneCmd() effective %s = %q, want the no-hooks override", githooksenv.ParametersEnv, got)
	}
}

// TestBootstrapFromRemoteWithDB_RejectsEmptyDatabase verifies that
// BootstrapFromRemoteWithDB returns an error when called with an
// empty database name. Callers should use cfg.GetDoltDatabase() which
// applies the fallback chain (env var -> config -> default). A silent
// fallback to "beads" here previously masked misconfiguration (GH#3029).
func TestBootstrapFromRemoteWithDB_RejectsEmptyDatabase(t *testing.T) {
	doltDir := t.TempDir()

	_, err := BootstrapFromRemoteWithDB(context.Background(), doltDir, "file:///dev/null", "")
	if err == nil {
		t.Fatal("expected error for empty database name, got nil")
	}
	if !strings.Contains(err.Error(), "invalid database name") {
		t.Errorf("unexpected error message: %v", err)
	}
}

// TestBootstrapFromRemoteWithDB_RejectsWhitespaceDatabase verifies that
// whitespace-only database names are also rejected (defense-in-depth).
func TestBootstrapFromRemoteWithDB_RejectsWhitespaceDatabase(t *testing.T) {
	doltDir := t.TempDir()

	_, err := BootstrapFromRemoteWithDB(context.Background(), doltDir, "file:///dev/null", "   ")
	if err == nil {
		t.Fatal("expected error for whitespace-only database name, got nil")
	}
	if !strings.Contains(err.Error(), "invalid database name") {
		t.Errorf("unexpected error message: %v", err)
	}
}

// TestBootstrapFromRemoteWithDB_RejectsPathLikeDatabase verifies that
// database names containing path separators or traversal segments are
// rejected before a clone is attempted. Such names would let the pre-clone
// doltExists() existence check miss a database that was already cloned
// under a different-looking path, which previously allowed the
// failed-clone cleanup to RemoveAll a pre-existing Dolt repo
// (P1 data-loss finding, cross-vendor review 2026-07-07).
func TestBootstrapFromRemoteWithDB_RejectsPathLikeDatabase(t *testing.T) {
	for _, name := range []string{"foo/bar", "../other-db", "foo\\bar"} {
		doltDir := t.TempDir()
		_, err := BootstrapFromRemoteWithDB(context.Background(), doltDir, "file:///dev/null", name)
		if err == nil {
			t.Fatalf("expected error for path-like database name %q, got nil", name)
		}
		if !strings.Contains(err.Error(), "invalid database name") {
			t.Errorf("database name %q: unexpected error message: %v", name, err)
		}
	}
}

// TestBootstrapFromRemote_UsesDefaultDatabase verifies that the
// convenience wrapper BootstrapFromRemote explicitly passes the
// default database name rather than an empty string.
func TestBootstrapFromRemote_UsesDefaultDatabase(t *testing.T) {
	// Create a doltDir that already contains a database so the function
	// returns early (skips clone) without needing the dolt CLI.
	doltDir := t.TempDir()

	// BootstrapFromRemote should not error with "invalid database name"
	// because it passes configfile.DefaultDoltDatabase explicitly.
	// It will return false (skipped) because doltExists returns false for an
	// empty dir, then it will fail trying to run dolt clone — but the error
	// should be about dolt CLI, not about an invalid database name.
	_, err := BootstrapFromRemote(context.Background(), doltDir, "file:///dev/null")
	if err != nil && strings.Contains(err.Error(), "invalid database name") {
		t.Fatal("BootstrapFromRemote should pass an explicit, valid database name")
	}
	// Any other error (dolt CLI not found, clone failure) is fine — we only care
	// that the empty-database guard didn't fire.
}

// TestBootstrapFromGitRemoteWithDB_DeprecatedWrapper verifies that the
// deprecated BootstrapFromGitRemoteWithDB wrapper delegates correctly.
func TestBootstrapFromGitRemoteWithDB_DeprecatedWrapper(t *testing.T) {
	doltDir := t.TempDir()

	_, err := BootstrapFromGitRemoteWithDB(context.Background(), doltDir, "file:///dev/null", "")
	if err == nil {
		t.Fatal("expected error for empty database name, got nil")
	}
	if !strings.Contains(err.Error(), "invalid database name") {
		t.Errorf("unexpected error message: %v", err)
	}
}

// TestBootstrapFromRemoteWithDB_PreservesPreExistingCloneTarget verifies
// that a failed clone never runs cleanup on a clone target that already
// existed before this bootstrap attempt started. This is the defense in
// depth requested alongside database-name validation for the P1 data-loss
// finding (cross-vendor review 2026-07-07): a target directory not created
// by this attempt must be left untouched, even if `dolt clone` fails
// because the target already exists.
func TestBootstrapFromRemoteWithDB_PreservesPreExistingCloneTarget(t *testing.T) {
	if _, err := exec.LookPath("dolt"); err != nil {
		t.Skip("dolt CLI not available")
	}

	doltDir := t.TempDir()
	cloneTarget := filepath.Join(doltDir, "beads")
	if err := os.MkdirAll(cloneTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(cloneTarget, "README.txt")
	if err := os.WriteFile(marker, []byte("pre-existing content"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := BootstrapFromRemoteWithDB(context.Background(), doltDir, "file:///dev/null", "beads")
	if err == nil {
		t.Fatal("expected error from failed clone, got nil")
	}
	if !strings.Contains(err.Error(), "already existed before this attempt") {
		t.Errorf("expected error to note the pre-existing target, got: %v", err)
	}
	if data, statErr := os.ReadFile(marker); statErr != nil || string(data) != "pre-existing content" {
		t.Fatalf("pre-existing clone target content was not preserved: data=%q err=%v", data, statErr)
	}
}

// An invalid --ref is refused on a host whose database already exists, not
// only on a fresh one: the ref check runs before the already-exists early
// return, so the same argument is accepted or refused the same way everywhere.
// The valid-ref control proves the early return still fires, so the refusal
// comes from the ref and not from the call failing for some other reason.
// Needs no dolt binary — both outcomes are decided before the CLI lookup.
func TestBootstrapFromRemoteWithDBRef_RefusesInvalidRefOnBootstrappedHost(t *testing.T) {
	doltDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(doltDir, "beads", ".dolt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !doltExists(doltDir) {
		t.Fatal("test setup: doltExists should see the pre-existing database")
	}

	for _, ref := range []string{"-x", "refs/heads/issue data"} {
		cloned, err := BootstrapFromRemoteWithDBRef(context.Background(), doltDir, "git+https://example.com/repo.git", "beads", ref)
		if err == nil || !strings.Contains(err.Error(), "invalid git data ref") {
			t.Errorf("BootstrapFromRemoteWithDBRef(ref=%q) = %v, %v; want the invalid-ref error", ref, cloned, err)
		}
	}

	cloned, err := BootstrapFromRemoteWithDBRef(context.Background(), doltDir, "git+https://example.com/repo.git", "beads", "refs/dolt/units/team-12542")
	if cloned || err != nil {
		t.Fatalf("BootstrapFromRemoteWithDBRef with a valid ref on an existing database = %v, %v; want false, nil", cloned, err)
	}
}

func TestDoltCloneArgs(t *testing.T) {
	t.Setenv("DOLT_REMOTE_USER", "")
	got := doltCloneArgs("https://example.com/repo", "/tmp/clone", "")
	want := []string{"clone", "https://example.com/repo", "/tmp/clone"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("doltCloneArgs() = %q, want %q", got, want)
	}

	t.Setenv("DOLT_REMOTE_USER", "alice")
	got = doltCloneArgs("https://example.com/repo", "/tmp/clone", "")
	want = []string{"clone", "--user", "alice", "https://example.com/repo", "/tmp/clone"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("doltCloneArgs() = %q, want %q", got, want)
	}
}

// A git data ref reaches `dolt clone` as --ref, verbatim, whether it is a
// branch under refs/heads/ or a ref elsewhere in the namespace.
func TestDoltCloneArgsWithRef(t *testing.T) {
	t.Setenv("DOLT_REMOTE_USER", "")
	for _, ref := range []string{"refs/heads/issue-data", "refs/dolt/units/team-12542"} {
		got := doltCloneArgs("git+https://example.com/repo.git", "/tmp/clone", ref)
		want := []string{"clone", "--ref", ref, "git+https://example.com/repo.git", "/tmp/clone"}
		if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
			t.Fatalf("doltCloneArgs(ref=%q) = %q, want %q", ref, got, want)
		}
	}

	t.Setenv("DOLT_REMOTE_USER", "alice")
	got := doltCloneArgs("git+https://example.com/repo.git", "/tmp/clone", " refs/heads/issue-data ")
	want := []string{"clone", "--user", "alice", "--ref", "refs/heads/issue-data", "git+https://example.com/repo.git", "/tmp/clone"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("doltCloneArgs() = %q, want %q", got, want)
	}
}

func TestRemoveFailedCloneTargetWithRetryRemovesPartialClone(t *testing.T) {
	oldDelays := failedCloneCleanupRetryDelays
	failedCloneCleanupRetryDelays = []time.Duration{0}
	t.Cleanup(func() { failedCloneCleanupRetryDelays = oldDelays })

	target := filepath.Join(t.TempDir(), "beads")
	if err := os.MkdirAll(filepath.Join(target, ".dolt", "noms"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, ".dolt", "noms", "LOCK"), []byte("lock"), 0o600); err != nil {
		t.Fatal(err)
	}

	cleaned, err := removeFailedCloneTargetWithRetry(target)
	if err != nil {
		t.Fatalf("removeFailedCloneTargetWithRetry() error = %v", err)
	}
	if !cleaned {
		t.Fatal("expected cleanup to report removing a partial Dolt clone")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("expected failed clone target to be removed, stat err=%v", err)
	}
}

func TestRemoveFailedCloneTargetWithRetryPreservesNonDoltTarget(t *testing.T) {
	target := filepath.Join(t.TempDir(), "beads")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "README.txt"), []byte("not a dolt clone"), 0o600); err != nil {
		t.Fatal(err)
	}

	cleaned, err := removeFailedCloneTargetWithRetry(target)
	if err != nil {
		t.Fatalf("removeFailedCloneTargetWithRetry() error = %v", err)
	}
	if cleaned {
		t.Fatal("non-Dolt target should not report cleanup")
	}
	if _, err := os.Stat(filepath.Join(target, "README.txt")); err != nil {
		t.Fatalf("non-Dolt target should be preserved, stat err=%v", err)
	}
}

func TestRemoveFailedCloneTargetWithRetryPreservesDotDoltFile(t *testing.T) {
	target := filepath.Join(t.TempDir(), "beads")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, ".dolt"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}

	cleaned, err := removeFailedCloneTargetWithRetry(target)
	if err != nil {
		t.Fatalf("removeFailedCloneTargetWithRetry() error = %v", err)
	}
	if cleaned {
		t.Fatal("target with non-directory .dolt marker should not report cleanup")
	}
	if _, err := os.Stat(filepath.Join(target, ".dolt")); err != nil {
		t.Fatalf("non-directory .dolt marker should be preserved, stat err=%v", err)
	}
}

func TestFormatFailedCloneTargetErrorCleanupSucceeded(t *testing.T) {
	err := formatFailedCloneTargetError(errors.New("exit status 1"), []byte("clone failed"), `C:\tmp\beads`, true, nil)

	msg := err.Error()
	if !strings.Contains(msg, "Cleaned up failed clone target") {
		t.Fatalf("expected cleanup success note, got:\n%s", msg)
	}
	if !strings.Contains(msg, "retry `bd bootstrap`") {
		t.Fatalf("expected retry guidance, got:\n%s", msg)
	}
}

func TestFormatFailedCloneTargetErrorNoCleanup(t *testing.T) {
	err := formatFailedCloneTargetError(errors.New("exit status 1"), []byte("clone failed before target"), `C:\tmp\beads`, false, nil)

	msg := err.Error()
	if strings.Contains(msg, "Cleaned up failed clone target") {
		t.Fatalf("should not claim cleanup when no cleanup ran, got:\n%s", msg)
	}
	if !strings.Contains(msg, "clone failed before target") {
		t.Fatalf("expected original output, got:\n%s", msg)
	}
}

func TestFormatFailedCloneTargetErrorCleanupFailed(t *testing.T) {
	err := formatFailedCloneTargetError(errors.New("exit status 1"), []byte("unable to clean up failed clone"), `C:\tmp\beads`, true, errors.New("file is in use"))

	msg := err.Error()
	for _, want := range []string{"Could not clean up failed clone target", "Windows", ".dolt/noms/LOCK", "Stop stuck dolt/bd processes"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("expected %q in error, got:\n%s", want, msg)
		}
	}
}

// TestBootstrapFromRemoteWithDBRefusesDoltBelowRequiredMin pins the binary
// floor the CLI clone checks: a dolt on PATH whose `dolt version` reports a
// release below doltversion.RequiredMin is refused before `dolt clone` runs,
// and nothing is created under the data directory.
func TestBootstrapFromRemoteWithDBRefusesDoltBelowRequiredMin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the dolt stub is a POSIX shell script")
	}
	binDir := t.TempDir()
	calls := filepath.Join(t.TempDir(), "calls")
	stub := "#!/bin/sh\nif [ \"$1\" = version ]; then echo 'dolt version 2.5.1'; exit 0; fi\necho \"$@\" >> '" + calls + "'\nexit 1\n"
	if err := os.WriteFile(filepath.Join(binDir, "dolt"), []byte(stub), 0o755); err != nil { //nolint:gosec // G306: the stub must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	doltDir := filepath.Join(t.TempDir(), "dolt")

	_, err := BootstrapFromRemoteWithDB(context.Background(), doltDir, "file:///dev/null", "beads")
	if !errors.Is(err, doltversion.ErrBelowRequiredMin) {
		t.Fatalf("BootstrapFromRemoteWithDB = %v, want ErrBelowRequiredMin", err)
	}
	if !strings.Contains(err.Error(), "2.5.1") {
		t.Errorf("refusal = %q, want it to name the version the binary reported", err)
	}
	if got, readErr := os.ReadFile(calls); readErr == nil {
		t.Errorf("the dolt stub ran %q after the refusal, want only `dolt version`", got)
	}
	if _, statErr := os.Stat(doltDir); !os.IsNotExist(statErr) {
		t.Errorf("stat %s = %v, want nothing created before the refusal", doltDir, statErr)
	}
}

// TestBootstrapFromRemoteIntoDB pins the proxied-root clone: it runs the
// dolt binary it is given (not the one on PATH), it clones into
// <doltDir>/<database> beside another workspace's database, which a
// whole-directory skip would have read as "already bootstrapped", and it
// skips only when <doltDir>/<database> itself holds a Dolt database.
func TestBootstrapFromRemoteIntoDB(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the dolt stub is a POSIX shell script")
	}
	calls := filepath.Join(t.TempDir(), "calls")
	stub := filepath.Join(t.TempDir(), "served-dolt")
	body := "#!/bin/sh\nif [ \"$1\" = version ]; then echo 'dolt version 99.0.0'; exit 0; fi\n" +
		"echo \"$@\" >> '" + calls + "'\nfor a; do last=$a; done\n/bin/mkdir -p \"$last/.dolt\"\n"
	if err := os.WriteFile(stub, []byte(body), 0o755); err != nil { //nolint:gosec // G306: the stub must be executable
		t.Fatal(err)
	}
	// No dolt on PATH: the clone must use the binary it was given.
	t.Setenv("PATH", t.TempDir())

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "other", ".dolt"), 0o750); err != nil {
		t.Fatal(err)
	}
	synced, err := BootstrapFromRemoteIntoDB(context.Background(), stub, root, "file:///tmp/remote.git", "proj", "")
	if err != nil || !synced {
		t.Fatalf("BootstrapFromRemoteIntoDB beside another database = (%v, %v), want (true, nil)", synced, err)
	}
	got, err := os.ReadFile(calls)
	if err != nil {
		t.Fatalf("the given dolt binary never ran the clone: %v", err)
	}
	if want := "clone file:///tmp/remote.git " + filepath.Join(root, "proj"); !strings.Contains(string(got), want) {
		t.Fatalf("clone argv = %q, want it to contain %q", got, want)
	}

	if err := os.Remove(calls); err != nil {
		t.Fatal(err)
	}
	synced, err = BootstrapFromRemoteIntoDB(context.Background(), stub, root, "file:///tmp/remote.git", "proj", "")
	if err != nil || synced {
		t.Fatalf("BootstrapFromRemoteIntoDB over an existing <root>/proj = (%v, %v), want (false, nil)", synced, err)
	}
	if _, err := os.Stat(calls); !os.IsNotExist(err) {
		t.Fatalf("the clone ran over an existing database (calls file stat = %v)", err)
	}
}
