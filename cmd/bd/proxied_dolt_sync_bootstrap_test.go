//go:build cgo && unix

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
	"github.com/steveyegge/beads/internal/storage/dbproxy/server"
	"github.com/steveyegge/beads/internal/testutil"
)

// Shared fixtures for the managed-local proxied-server Dolt sync tests
// (bootstrap and init cloning into the proxied root).

// newDoltGitRemote creates a bare git repository with one commit on main,
// which Dolt treats as a git remote (file://<path>.git) with no Dolt data yet.
func newDoltGitRemote(t *testing.T) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "remote.git")
	runGitForBootstrapTest(t, "", "init", "--bare", "-b", "main", bare)
	seed := t.TempDir()
	initGitRepoAt(t, seed)
	runGitForBootstrapTest(t, seed, "commit", "--allow-empty", "-m", "init")
	runGitForBootstrapTest(t, seed, "branch", "-M", "main")
	runGitForBootstrapTest(t, seed, "push", "file://"+bare, "main")
	return "file://" + bare
}

// newProxiedSyncRepo is a git repository whose origin is remote (none when
// remote is empty), checked out on main, with its proxied root stopped at
// cleanup.
func newProxiedSyncRepo(t *testing.T, remote string) string {
	t.Helper()
	dir := t.TempDir()
	initGitRepoAt(t, dir)
	runGitForBootstrapTest(t, dir, "commit", "--allow-empty", "-m", "init")
	runGitForBootstrapTest(t, dir, "branch", "-M", "main")
	if remote != "" {
		runGitForBootstrapTest(t, dir, "remote", "add", "origin", remote)
	}
	stopProxiedRootAtCleanup(t, filepath.Join(dir, ".beads", "dolt"))
	return dir
}

func stopProxiedRootAtCleanup(t *testing.T, root string) {
	t.Helper()
	t.Cleanup(func() {
		if _, err := os.Stat(root); err != nil {
			return // nothing was ever served there
		}
		if err := proxy.Shutdown(root); err != nil {
			t.Logf("proxy.Shutdown(%s): %v", root, err)
		}
	})
	shutdownProxyOnInterrupt(t, root)
}

// bdProxiedSyncInit runs `bd init --proxied-server` in dir with the flags
// every one of these tests uses, and returns its output and error.
func bdProxiedSyncInit(t *testing.T, bd, dir, prefix string, extra ...string) (string, error) {
	t.Helper()
	args := append([]string{"init", "--proxied-server", "--prefix", prefix, "--skip-agents", "--skip-hooks",
		"--proxied-server-idle-timeout", "5m"}, extra...)
	stdout, stderr, err := bdProxiedRunBuffers(t, bd, dir, args...)
	return stdout + stderr, err
}

// bdProxiedSQLValue runs one query through `bd sql --csv` in dir and returns
// the first column of its first row.
func bdProxiedSQLValue(t *testing.T, bd, dir, query string) string {
	t.Helper()
	stdout, stderr, err := bdProxiedRunBuffers(t, bd, dir, "sql", "--csv", query)
	if err != nil {
		t.Fatalf("bd sql %q in %s: %v\nstdout:\n%s\nstderr:\n%s", query, dir, err, stdout, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) < 2 {
		t.Fatalf("bd sql %q returned no row:\n%s", query, stdout)
	}
	return strings.TrimSpace(strings.SplitN(lines[1], ",", 2)[0])
}

func bdProxiedSQLExec(t *testing.T, bd, dir, query string) {
	t.Helper()
	if stdout, stderr, err := bdProxiedRunBuffers(t, bd, dir, "sql", query); err != nil {
		t.Fatalf("bd sql %q in %s: %v\nstdout:\n%s\nstderr:\n%s", query, dir, err, stdout, stderr)
	}
}

func gitStatusPorcelain(t *testing.T, dir string) string {
	t.Helper()
	cmd := exec.Command("git", "status", "--porcelain")
	cmd.Dir = dir
	cmd.Env = testutil.WithoutGitRepoLocationEnv(os.Environ())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git status in %s: %v\n%s", dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestManagedLocalProxiedBootstrapJoiningClone: a git clone of a
// proxied-server workspace that publishes to refs/dolt/data bootstraps into
// its proxied root, not .beads/embeddeddolt, leaves the team's tracked files
// alone, shares the source's history, and round-trips a write back to the
// source.
func TestManagedLocalProxiedBootstrapJoiningClone(t *testing.T) {
	requireManagedLocalProxiedEnv(t)
	bd := buildEmbeddedBD(t)
	remote := newDoltGitRemote(t)

	a := newProxiedSyncRepo(t, remote)
	if out, err := bdProxiedSyncInit(t, bd, a, "pj", "--non-interactive", "--quiet"); err != nil {
		t.Fatalf("bd init in A: %v\n%s", err, out)
	}
	issueA := bdProxiedCreate(t, bd, a, "from A")
	bdProxiedSQLExec(t, bd, a, "CALL DOLT_PUSH('origin','main')")
	headA := bdProxiedSQLValue(t, bd, a, "SELECT HASHOF('main')")
	runGitForBootstrapTest(t, a, "push", "origin", "main")

	b := filepath.Join(t.TempDir(), "b")
	runGitForBootstrapTest(t, "", "clone", "-q", remote, b)
	runGitForBootstrapTest(t, b, "config", "user.email", "test@test.com")
	runGitForBootstrapTest(t, b, "config", "user.name", "Test")
	stopProxiedRootAtCleanup(t, filepath.Join(b, ".beads", "dolt"))
	// bdProxiedEnv makes the repository bd's HOME; what bd keeps there
	// (~/.cache) is not the workspace's.
	if err := os.WriteFile(filepath.Join(b, ".git", "info", "exclude"), []byte("/.cache/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(b, ".beads", "metadata.json")); err != nil {
		t.Fatalf("the clone does not carry A's tracked metadata.json: %v", err)
	}

	stdout, stderr, err := bdProxiedRunBuffers(t, bd, b, "bootstrap", "--yes")
	if err != nil {
		t.Fatalf("bd bootstrap --yes in B: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(b, ".beads", "dolt", "pj", ".dolt")); err != nil {
		t.Fatalf("bootstrap did not put the database at .beads/dolt/pj: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(b, ".beads", "embeddeddolt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bootstrap created .beads/embeddeddolt (stat err=%v)", err)
	}
	if status := gitStatusPorcelain(t, b); status != "" {
		t.Fatalf("bootstrap changed the clone's tracked files:\n%s", status)
	}
	assertProxiedRootSecured(t, filepath.Join(b, ".beads", "dolt"), stderr)

	p := proxiedProject{dir: b}
	issues := bdProxiedListJSON(t, bd, p)
	if len(issues) != 1 || issues[0].ID != issueA.ID {
		t.Fatalf("B's issues = %+v, want only A's %s", issues, issueA.ID)
	}
	if got := bdProxiedSQLValue(t, bd, b, "SELECT COUNT(*) FROM dolt_log WHERE commit_hash = '"+headA+"'"); got != "1" {
		t.Fatalf("B's dolt_log does not contain A's head %s (count %s)", headA, got)
	}

	// B writes and publishes; A fetches, merges and sees it.
	issueB := bdProxiedCreate(t, bd, b, "from B")
	bdProxiedSQLExec(t, bd, b, "CALL DOLT_PUSH('origin','main')")
	// Name the branch: on this git remote a bare DOLT_FETCH('origin') left
	// remotes/origin/main where it was.
	bdProxiedSQLExec(t, bd, a, "CALL DOLT_FETCH('origin','main')")
	bdProxiedSQLExec(t, bd, a, "CALL DOLT_MERGE('origin/main')")
	if got := bdProxiedShow(t, bd, a, issueB.ID); got.Title != "from B" {
		t.Fatalf("A after the merge: %+v", got)
	}
}

// assertProxiedRootSecured checks that a proxied root bd cloned into got the
// managed root password a root bd creates gets (secureNewProxiedRoot): its
// root_password file exists, and the command did not print the note for an
// older bd's passwordless root.
func assertProxiedRootSecured(t *testing.T, root, output string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(root, server.RootPasswordFileName)); err != nil {
		t.Fatalf("the cloned root %s has no managed root password: %v\n%s", root, err, output)
	}
	if strings.Contains(output, "has a root account with no password") {
		t.Fatalf("the cloned root was treated as an older bd's passwordless root:\n%s", output)
	}
}
