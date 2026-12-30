//go:build cgo && unix

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/configfile"
)

// publishedProxiedSource is a managed-local proxied workspace whose history
// is published to remote's refs/dolt/data, with one issue.
type publishedProxiedSource struct {
	dir, projectID, prefix, issueID string
}

func newPublishedProxiedSource(t *testing.T, bd, remote, prefix string) publishedProxiedSource {
	t.Helper()
	dir := newProxiedSyncRepo(t, remote)
	if out, err := bdProxiedSyncInit(t, bd, dir, prefix, "--non-interactive", "--quiet"); err != nil {
		t.Fatalf("bd init in the source: %v\n%s", err, out)
	}
	issue := bdProxiedCreate(t, bd, dir, "published from the source")
	bdProxiedSQLExec(t, bd, dir, "CALL DOLT_PUSH('origin','main')")
	return publishedProxiedSource{dir: dir, projectID: proxiedProjectIDOf(t, dir), prefix: prefix, issueID: issue.ID}
}

func proxiedProjectIDOf(t *testing.T, dir string) string {
	t.Helper()
	cfg, err := configfile.Load(filepath.Join(dir, ".beads"))
	if err != nil || cfg == nil {
		t.Fatalf("load %s in %s: %v", configfile.ConfigFileName, dir, err)
	}
	return cfg.ProjectID
}

// assertProxiedCloneOf checks that dir's workspace shares src's identity and
// history: same issue prefix and project id, the source's issue visible, and
// Dolt remote origin wired.
func assertProxiedCloneOf(t *testing.T, bd, dir string, src publishedProxiedSource) {
	t.Helper()
	if got := proxiedProjectIDOf(t, dir); got != src.projectID {
		t.Errorf("project_id = %q, want the source's %q", got, src.projectID)
	}
	if got := bdProxiedSQLValue(t, bd, dir, "SELECT value FROM config WHERE `key` = 'issue_prefix'"); got != src.prefix {
		t.Errorf("issue_prefix = %q, want the source's %q", got, src.prefix)
	}
	if got := bdProxiedShow(t, bd, dir, src.issueID); got.Title != "published from the source" {
		t.Errorf("the source's issue in the clone: %+v", got)
	}
	if got := bdProxiedSQLValue(t, bd, dir, "SELECT COUNT(*) FROM dolt_remotes WHERE name = 'origin'"); got != "1" {
		t.Errorf("dolt remote origin count = %s, want 1", got)
	}
}

// TestManagedLocalProxiedInitClonesPopulatedRemote: `bd init
// --proxied-server --remote <url>` in a fresh repository clones a remote with
// Dolt history instead of minting an unrelated one.
func TestManagedLocalProxiedInitClonesPopulatedRemote(t *testing.T) {
	requireManagedLocalProxiedEnv(t)
	bd := buildEmbeddedBD(t)
	remote := newDoltGitRemote(t)
	src := newPublishedProxiedSource(t, bd, remote, "src")

	dir := newProxiedSyncRepo(t, "")
	out, err := bdProxiedSyncInit(t, bd, dir, "tgt", "--non-interactive", "--remote", remote)
	if err != nil {
		t.Fatalf("bd init --proxied-server --remote: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, ".beads", "dolt", "tgt", ".dolt")); err != nil {
		t.Fatalf("init did not clone into the proxied root: %v", err)
	}
	assertProxiedRootSecured(t, filepath.Join(dir, ".beads", "dolt"), out)
	assertProxiedCloneOf(t, bd, dir, src)
}

// TestManagedLocalProxiedInitEmptyRemoteFirstPush: a git remote with a
// branch and no refs/dolt/data is an empty remote, so init starts fresh and
// wires origin; the first publish creates refs/dolt/data, and the next
// workspace's init then clones it. A remote with no branch at all is refused
// with an error that says so.
func TestManagedLocalProxiedInitEmptyRemoteFirstPush(t *testing.T) {
	requireManagedLocalProxiedEnv(t)
	bd := buildEmbeddedBD(t)

	noBranches := filepath.Join(t.TempDir(), "nobranch.git")
	runGitForBootstrapTest(t, "", "init", "--bare", "-b", "main", noBranches)
	refused := newProxiedSyncRepo(t, "")
	out, err := bdProxiedSyncInit(t, bd, refused, "nb", "--non-interactive", "--remote", "file://"+noBranches)
	if err == nil || !strings.Contains(out, "no branches") {
		t.Fatalf("init against a remote with no branches: err=%v, want a refusal naming it\n%s", err, out)
	}

	remote := newDoltGitRemote(t)
	first := newProxiedSyncRepo(t, "")
	if out, err := bdProxiedSyncInit(t, bd, first, "em", "--non-interactive", "--remote", remote); err != nil {
		t.Fatalf("bd init against an empty remote: %v\n%s", err, out)
	}
	if got := bdProxiedSQLValue(t, bd, first, "SELECT COUNT(*) FROM dolt_remotes WHERE name = 'origin'"); got != "1" {
		t.Fatalf("dolt remote origin count = %s, want 1", got)
	}
	issue := bdProxiedCreate(t, bd, first, "published from the source")
	bdProxiedSQLExec(t, bd, first, "CALL DOLT_PUSH('origin','main')")
	ls := exec.Command("git", "ls-remote", remote, "refs/dolt/data")
	lsOut, err := ls.CombinedOutput()
	if err != nil || !strings.Contains(string(lsOut), "refs/dolt/data") {
		t.Fatalf("the first publish did not create refs/dolt/data: %v\n%s", err, lsOut)
	}
	src := publishedProxiedSource{dir: first, projectID: proxiedProjectIDOf(t, first), prefix: "em", issueID: issue.ID}

	second := newProxiedSyncRepo(t, "")
	if out, err := bdProxiedSyncInit(t, bd, second, "em2", "--non-interactive", "--remote", remote); err != nil {
		t.Fatalf("bd init against the published remote: %v\n%s", err, out)
	}
	assertProxiedCloneOf(t, bd, second, src)
}

// TestManagedLocalProxiedInitOriginAdoptionConsent: a git origin with Dolt
// history and no --remote needs the 1.5 adoption consent on this route too:
// a non-interactive run refuses with exit 1 and writes nothing, --yes clones,
// and --no-adopt starts a fresh database with no origin remote.
func TestManagedLocalProxiedInitOriginAdoptionConsent(t *testing.T) {
	requireManagedLocalProxiedEnv(t)
	bd := buildEmbeddedBD(t)
	remote := newDoltGitRemote(t)
	src := newPublishedProxiedSource(t, bd, remote, "org")

	refused := newProxiedSyncRepo(t, remote)
	out, err := bdProxiedSyncInit(t, bd, refused, "rf", "--non-interactive")
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("non-interactive init over an origin with Dolt history: err=%v, want exit 1\n%s", err, out)
	}
	for _, path := range []string{filepath.Join(refused, ".beads", "metadata.json"), filepath.Join(refused, ".beads", "dolt", "rf")} {
		if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("the refused init wrote %s (stat err=%v)", path, statErr)
		}
	}

	adopted := newProxiedSyncRepo(t, remote)
	if out, err := bdProxiedSyncInit(t, bd, adopted, "ad", "--non-interactive", "--yes"); err != nil {
		t.Fatalf("bd init --yes: %v\n%s", err, out)
	}
	assertProxiedCloneOf(t, bd, adopted, src)

	fresh := newProxiedSyncRepo(t, remote)
	if out, err := bdProxiedSyncInit(t, bd, fresh, "fr", "--non-interactive", "--no-adopt"); err != nil {
		t.Fatalf("bd init --no-adopt: %v\n%s", err, out)
	}
	if got := proxiedProjectIDOf(t, fresh); got == src.projectID {
		t.Fatalf("--no-adopt adopted the origin's project id %q", got)
	}
	if got := bdProxiedSQLValue(t, bd, fresh, "SELECT COUNT(*) FROM dolt_remotes"); got != "0" {
		t.Fatalf("--no-adopt wired %s Dolt remote(s), want none", got)
	}
	if got := bdProxiedSQLValue(t, bd, fresh, "SELECT COUNT(*) FROM issues"); got != "0" {
		t.Fatalf("--no-adopt imported %s issue(s)", got)
	}
}
