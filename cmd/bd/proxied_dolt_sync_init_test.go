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

// TestManagedLocalProxiedReinitLocal (#6312): on a managed-local proxied
// workspace `bd init --proxied-server --reinit-local` takes ADR-0002's destroy
// confirmation (no token non-interactively: exit 12, the database untouched),
// moves the database aside with the token and starts a working empty one, and
// still refuses with exit 10 when the remote has Dolt history and
// --discard-remote was not passed.
func TestManagedLocalProxiedReinitLocal(t *testing.T) {
	requireManagedLocalProxiedEnv(t)
	bd := buildEmbeddedBD(t)

	dir := newProxiedSyncRepo(t, "")
	if out, err := bdProxiedSyncInit(t, bd, dir, "ri", "--non-interactive", "--quiet"); err != nil {
		t.Fatalf("bd init: %v\n%s", err, out)
	}
	kept := bdProxiedCreate(t, bd, dir, "before reinit")
	root := filepath.Join(dir, ".beads", "dolt")
	asides := func() []string {
		m, _ := filepath.Glob(filepath.Join(root, ".reinit", "ri-*"))
		return m
	}

	out, err := bdProxiedSyncInit(t, bd, dir, "ri", "--non-interactive", "--reinit-local")
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != ExitDestroyTokenMissing {
		t.Fatalf("reinit-local without a token: err=%v, want exit %d\n%s", err, ExitDestroyTokenMissing, out)
	}
	if len(asides()) != 0 {
		t.Fatalf("the refused reinit moved the database aside: %v", asides())
	}
	if got := bdProxiedShow(t, bd, dir, kept.ID); got.Title != "before reinit" {
		t.Fatalf("the database after the refused reinit: %+v", got)
	}

	if out, err := bdProxiedSyncInit(t, bd, dir, "ri", "--non-interactive", "--reinit-local", "--destroy-token", FormatDestroyToken("ri")); err != nil {
		t.Fatalf("reinit-local with the token: %v\n%s", err, out)
	}
	moved := asides()
	if len(moved) != 1 {
		t.Fatalf("want the old database moved aside to one .reinit/ri-* directory, got %v", moved)
	}
	if _, err := os.Stat(filepath.Join(moved[0], ".dolt")); err != nil {
		t.Fatalf("the moved-aside database is not intact: %v", err)
	}
	// The holding directory is not a database the server loads.
	stdout, stderr, err := bdProxiedRunBuffers(t, bd, dir, "sql", "--csv", "SHOW DATABASES")
	if err != nil {
		t.Fatalf("bd sql SHOW DATABASES: %v\n%s%s", err, stdout, stderr)
	}
	if strings.Contains(stdout, "reinit") || !strings.Contains(stdout, "ri") {
		t.Fatalf("SHOW DATABASES after the reinit:\n%s", stdout)
	}
	if m, _ := filepath.Glob(filepath.Join(root, "ri*")); len(m) != 1 {
		t.Fatalf("the root holds %v, want only the new ri database", m)
	}
	if issues := bdProxiedListJSON(t, bd, proxiedProject{dir: dir}); len(issues) != 0 {
		t.Fatalf("the new database has issues: %+v", issues)
	}
	if got := bdProxiedCreate(t, bd, dir, "after reinit"); got.ID == "" {
		t.Fatal("bd create in the reinitialized workspace returned no id")
	}

	// Remote safety comes first: a remote with Dolt history refuses.
	src := newPublishedProxiedSource(t, bd, newDoltGitRemote(t), "rs")
	out, err = bdProxiedSyncInit(t, bd, src.dir, "rs", "--non-interactive", "--reinit-local", "--destroy-token", FormatDestroyToken("rs"))
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != ExitRemoteDivergenceRefused {
		t.Fatalf("reinit-local over a remote with Dolt history: err=%v, want exit %d\n%s", err, ExitRemoteDivergenceRefused, out)
	}
	if m, _ := filepath.Glob(filepath.Join(src.dir, ".beads", "dolt", ".reinit", "rs-*")); len(m) != 0 {
		t.Fatalf("the refused reinit moved the database aside: %v", m)
	}
	if got := bdProxiedShow(t, bd, src.dir, src.issueID); got.Title != "published from the source" {
		t.Fatalf("the database after the refused reinit: %+v", got)
	}
}
