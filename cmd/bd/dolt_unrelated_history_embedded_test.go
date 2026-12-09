//go:build cgo

package main

import (
	"bytes"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/storage/versioncontrolops"
)

// GH#8733 (bd-f72aet): bd flatten / compact squash onto a commit that
// predates the beads schema, so a clone still holding the old history and
// the squashed remote share only a schema-less merge base. Dolt merges the
// two cleanly; bd must refuse instead, on pull and on push.

func skipUnlessEmbeddedDolt(t *testing.T) {
	t.Helper()
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded integration tests")
	}
}

// bdRunSeparate runs bd <args> in dir and returns stdout, stderr and the
// exit code (-1 when the process did not exit normally).
func bdRunSeparate(t *testing.T, bd, dir string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(bd, args...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		code = -1
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
	}
	return stdout.String(), stderr.String(), code
}

// doltState is a clone's branch head, commit count and working set.
type doltState struct {
	Head    string
	Commits int
	Status  string
}

func openCloneSQL(t *testing.T, dir, prefix string) (*sql.Conn, func()) {
	t.Helper()
	db, cleanup, err := embeddeddolt.OpenSQL(t.Context(), filepath.Join(dir, ".beads", "embeddeddolt"), dbNameFromPrefix(prefix), "main")
	if err != nil {
		t.Fatalf("OpenSQL %s: %v", dir, err)
	}
	conn, err := db.Conn(t.Context())
	if err != nil {
		_ = cleanup()
		t.Fatalf("conn: %v", err)
	}
	return conn, func() { _ = conn.Close(); _ = cleanup() }
}

func readDoltState(t *testing.T, dir, prefix string) doltState {
	t.Helper()
	c, done := openCloneSQL(t, dir, prefix)
	defer done()
	var s doltState
	if err := c.QueryRowContext(t.Context(), "SELECT HASHOF('HEAD'), (SELECT COUNT(*) FROM dolt_log)").Scan(&s.Head, &s.Commits); err != nil {
		t.Fatalf("read head: %v", err)
	}
	rows, err := c.QueryContext(t.Context(), "SELECT table_name, staged, status FROM dolt_status ORDER BY table_name, staged")
	if err != nil {
		t.Fatalf("read dolt_status: %v", err)
	}
	defer rows.Close()
	var parts []string
	for rows.Next() {
		var name, status string
		var staged bool
		if err := rows.Scan(&name, &staged, &status); err != nil {
			t.Fatalf("scan dolt_status: %v", err)
		}
		parts = append(parts, name+"/"+status)
	}
	s.Status = strings.Join(parts, ",")
	return s
}

// staleCloneFixture is the GH#8733 setup: A with three beads pushed to a
// git remote, B a byte copy of A, then A flattens and resets the remote's
// data plane onto its squashed history.
type staleCloneFixture struct {
	bd, prefix           string
	dirA, dirB, remote   string
	flattenOut, resetOut string
	dataAfterReset       string
}

func newStaleCloneFixture(t *testing.T, prefix string) *staleCloneFixture {
	t.Helper()
	f := &staleCloneFixture{bd: buildEmbeddedBD(t), prefix: prefix}
	f.dirA, _, _ = bdInit(t, f.bd, "--prefix", prefix)
	f.remote = setupBareGitRemote(t)
	if _, stderr, err := bdDoltSeparate(t, f.bd, f.dirA, "remote", "add", "origin", "git+file://"+f.remote); err != nil {
		t.Fatalf("bd dolt remote add: %v\n%s", err, stderr)
	}
	for _, title := range []string{"one", "two", "three"} {
		bdCreate(t, f.bd, f.dirA, title, "--type", "task")
	}
	if stdout, stderr, err := bdDoltSeparate(t, f.bd, f.dirA, "push"); err != nil {
		t.Fatalf("bd dolt push: %v\n%s\n%s", err, stdout, stderr)
	}
	f.dirB = filepath.Join(t.TempDir(), "clone-b")
	if out, err := exec.Command("cp", "-a", f.dirA, f.dirB).CombinedOutput(); err != nil {
		t.Fatalf("copy clone: %v\n%s", err, out)
	}
	f.flattenOut = bdFlatten(t, f.bd, f.dirA, "--force")
	stdout, stderr, err := bdDoltSeparate(t, f.bd, f.dirA, "remote", "reset-data", "origin", "--yes")
	if err != nil {
		t.Fatalf("reset-data: %v\n%s\n%s", err, stdout, stderr)
	}
	f.resetOut = stdout
	f.dataAfterReset = lsRemoteRef(t, f.remote, "refs/dolt/data")
	return f
}

func (f *staleCloneFixture) requireRemoteUnchanged(t *testing.T) {
	t.Helper()
	if got := lsRemoteRef(t, f.remote, "refs/dolt/data"); got != f.dataAfterReset {
		t.Fatalf("remote refs/dolt/data moved %s -> %s: the old history was re-published", f.dataAfterReset, got)
	}
}

// AC-1: a stale clone's bd dolt pull refuses without merging.
func TestEmbeddedUnrelatedHistoryStaleClonePullRefused(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Parallel()
	f := newStaleCloneFixture(t, "uhpull")

	before := readDoltState(t, f.dirB, f.prefix)
	stdout, stderr, err := bdDoltSeparate(t, f.bd, f.dirB, "pull")
	if err == nil {
		t.Fatalf("stale clone pull exited 0; want a refusal\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if !strings.Contains(stderr, "unrelated") {
		t.Fatalf("pull failed for another reason; want the unrelated-history refusal\nstderr:\n%s", stderr)
	}
	if after := readDoltState(t, f.dirB, f.prefix); after != before {
		t.Fatalf("stale clone changed by a refused pull:\nbefore %+v\nafter  %+v", before, after)
	}
	f.requireRemoteUnchanged(t)
}

// AC-2: bd sync stops at the pull with exit 1, without retrying or pushing.
func TestEmbeddedUnrelatedHistoryStaleCloneSyncRefused(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Parallel()
	f := newStaleCloneFixture(t, "uhsync")

	for _, withBead := range []bool{false, true} {
		if withBead {
			bdCreate(t, f.bd, f.dirB, "made after the squash", "--type", "task")
		}
		stdout, stderr, code := bdRunSeparate(t, f.bd, f.dirB, "sync", "--remote", "origin")
		if code != 1 {
			t.Fatalf("bd sync (new bead: %v) exit %d, want 1\nstdout:\n%s\nstderr:\n%s", withBead, code, stdout, stderr)
		}
		if !strings.Contains(stderr, "unrelated") {
			t.Fatalf("bd sync (new bead: %v) failed for another reason\nstderr:\n%s", withBead, stderr)
		}
		if strings.Contains(stdout+stderr, "attempt 2/") {
			t.Fatalf("bd sync retried an unrelated-history refusal\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		f.requireRemoteUnchanged(t)
	}
}

// AC-3: the refusal explains itself and lists the clone's local-only beads.
func TestEmbeddedUnrelatedHistoryRefusalGuidance(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Parallel()
	f := newStaleCloneFixture(t, "uhguide")
	fresh := bdCreate(t, f.bd, f.dirB, "only on the stale clone", "--type", "task")

	_, stderr, err := bdDoltSeparate(t, f.bd, f.dirB, "pull")
	if err == nil {
		t.Fatalf("stale clone pull exited 0; want a refusal\nstderr:\n%s", stderr)
	}
	for _, want := range []string{
		"origin/main",
		"This clone's history starts at:",
		"origin/main's history starts at:",
		"squashed or re-created",
		"after this clone was made",
		"bd export --all -o",
		"bd bootstrap",
		"bd import",
		"Only in this clone (1):",
		fresh.ID + "  only on the stale clone",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("guidance lacks %q\nstderr:\n%s", want, stderr)
		}
	}
}

// AC-4: the squasher pulling before it force-pushed keeps its squash and is
// told how to publish it.
func TestEmbeddedUnrelatedHistorySquasherPullRefused(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Parallel()
	bd := buildEmbeddedBD(t)
	const prefix = "uhsquash"
	dir, _, _ := bdInit(t, bd, "--prefix", prefix)
	remote := setupBareGitRemote(t)
	if _, stderr, err := bdDoltSeparate(t, bd, dir, "remote", "add", "origin", "git+file://"+remote); err != nil {
		t.Fatalf("remote add: %v\n%s", err, stderr)
	}
	for _, title := range []string{"one", "two"} {
		bdCreate(t, bd, dir, title, "--type", "task")
	}
	if stdout, stderr, err := bdDoltSeparate(t, bd, dir, "push"); err != nil {
		t.Fatalf("push: %v\n%s\n%s", err, stdout, stderr)
	}
	bdFlatten(t, bd, dir, "--force")
	before := readDoltState(t, dir, prefix)
	data := lsRemoteRef(t, remote, "refs/dolt/data")

	_, pullErr, err := bdDoltSeparate(t, bd, dir, "pull")
	if err == nil {
		t.Fatalf("squasher pull exited 0; want a refusal\nstderr:\n%s", pullErr)
	}
	for _, want := range []string{"unrelated", "bd dolt push --force", "bd bootstrap"} {
		if !strings.Contains(pullErr, want) {
			t.Errorf("pull guidance lacks %q\nstderr:\n%s", want, pullErr)
		}
	}
	if after := readDoltState(t, dir, prefix); after != before {
		t.Fatalf("refused pull changed the flattened history:\nbefore %+v\nafter  %+v", before, after)
	}

	stdout, stderr, code := bdRunSeparate(t, bd, dir, "sync", "--remote", "origin")
	if code != 1 || !strings.Contains(stderr, "bd dolt push --force") {
		t.Fatalf("bd sync exit %d, want 1 with publish guidance\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if after := readDoltState(t, dir, prefix); after != before {
		t.Fatalf("refused sync changed the flattened history:\nbefore %+v\nafter  %+v", before, after)
	}
	if got := lsRemoteRef(t, remote, "refs/dolt/data"); got != data {
		t.Fatalf("remote moved %s -> %s", data, got)
	}
}

// mergeUnrelatedLikeAnOlderBd merges origin/main into the stale clone the
// way bd's pull did before GH#8733 (fetch, then MergeAndSettle), and
// returns the merge commit's hash.
func mergeUnrelatedLikeAnOlderBd(t *testing.T, f *staleCloneFixture) string {
	t.Helper()
	// The refused pull still fetched, so origin/main is the squashed tip.
	if _, stderr, err := bdDoltSeparate(t, f.bd, f.dirB, "pull"); err == nil {
		t.Fatalf("stale clone pull exited 0; want a refusal\nstderr:\n%s", stderr)
	}
	c, done := openCloneSQL(t, f.dirB, f.prefix)
	defer done()
	if err := versioncontrolops.MergeAndSettle(t.Context(), c, "origin/main"); err != nil {
		t.Fatalf("merge origin/main the pre-fix way: %v", err)
	}
	var head string
	var parents int
	if err := c.QueryRowContext(t.Context(), "SELECT HASHOF('HEAD'), (SELECT COUNT(*) FROM dolt_commit_ancestors WHERE commit_hash = HASHOF('HEAD'))").Scan(&head, &parents); err != nil {
		t.Fatalf("read merge: %v", err)
	}
	if parents != 2 {
		t.Fatalf("pre-fix merge made a commit with %d parents, want a merge", parents)
	}
	return head
}

// AC-5: a clone already holding an unrelated merge cannot push it; --force can.
func TestEmbeddedUnrelatedHistoryMergeRefusedOnPush(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Parallel()
	f := newStaleCloneFixture(t, "uhpush")
	merge := mergeUnrelatedLikeAnOlderBd(t, f)
	short := merge[:12]

	stdout, stderr, err := bdDoltSeparate(t, f.bd, f.dirB, "push")
	if err == nil {
		t.Fatalf("push of an unrelated merge exited 0\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if !strings.Contains(stderr, short) {
		t.Errorf("push refusal does not name merge %s\nstderr:\n%s", short, stderr)
	}
	f.requireRemoteUnchanged(t)

	stdout, stderr, code := bdRunSeparate(t, f.bd, f.dirB, "sync", "--remote", "origin")
	if code != 1 || !strings.Contains(stderr, short) {
		t.Fatalf("bd sync exit %d, want 1 naming merge %s\nstdout:\n%s\nstderr:\n%s", code, short, stdout, stderr)
	}
	f.requireRemoteUnchanged(t)

	if stdout, stderr, err := bdDoltSeparate(t, f.bd, f.dirB, "push", "--force"); err != nil {
		t.Fatalf("push --force refused: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if got := lsRemoteRef(t, f.remote, "refs/dolt/data"); got == f.dataAfterReset {
		t.Fatalf("push --force left the remote unchanged")
	}
}

// AC-6: once such a merge is on the remote, the squasher's pull refuses it.
func TestEmbeddedUnrelatedHistoryMergeRefusedOnPull(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Parallel()
	f := newStaleCloneFixture(t, "uhremote")
	merge := mergeUnrelatedLikeAnOlderBd(t, f)
	if stdout, stderr, err := bdDoltSeparate(t, f.bd, f.dirB, "push", "--force"); err != nil {
		t.Fatalf("push --force: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	before := readDoltState(t, f.dirA, f.prefix)
	stdout, stderr, err := bdDoltSeparate(t, f.bd, f.dirA, "pull")
	if err == nil {
		t.Fatalf("squasher pulled a remote holding an unrelated merge\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if !strings.Contains(stderr, merge[:12]) {
		t.Errorf("pull refusal does not name merge %s\nstderr:\n%s", merge[:12], stderr)
	}
	if after := readDoltState(t, f.dirA, f.prefix); after != before {
		t.Fatalf("refused pull changed the squasher:\nbefore %+v\nafter  %+v", before, after)
	}
}

// AC-7: clones that share a data commit still merge, including clones of a
// flattened remote and a fast-forward pull.
func TestEmbeddedUnrelatedHistoryRelatedClonesStillMerge(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Parallel()
	bd := buildEmbeddedBD(t)
	dirA, _, _ := bdInit(t, bd, "--prefix", "uhok")
	remote := setupBareGitRemote(t)
	if _, stderr, err := bdDoltSeparate(t, bd, dirA, "remote", "add", "origin", "git+file://"+remote); err != nil {
		t.Fatalf("remote add: %v\n%s", err, stderr)
	}
	bdCreate(t, bd, dirA, "seed", "--type", "task")
	push := func(dir string, args ...string) {
		t.Helper()
		if stdout, stderr, err := bdDoltSeparate(t, bd, dir, append([]string{"push"}, args...)...); err != nil {
			t.Fatalf("push %s: %v\nstdout:\n%s\nstderr:\n%s", dir, err, stdout, stderr)
		}
	}
	clone := func(name string) string {
		t.Helper()
		dst := filepath.Join(t.TempDir(), name)
		if out, err := exec.Command("cp", "-a", dirA, dst).CombinedOutput(); err != nil {
			t.Fatalf("copy clone: %v\n%s", err, out)
		}
		return dst
	}
	push(dirA)

	// Diverged after a common data commit: pull and sync both merge.
	dirB := clone("b")
	bdCreate(t, bd, dirA, "from a", "--type", "task")
	push(dirA)
	bdCreate(t, bd, dirB, "from b", "--type", "task")
	if stdout, stderr, code := bdRunSeparate(t, bd, dirB, "sync", "--remote", "origin"); code != 0 {
		t.Fatalf("diverged clone sync exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if stdout, stderr, err := bdDoltSeparate(t, bd, dirA, "pull"); err != nil {
		t.Fatalf("diverged clone pull: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	// Clones of a flattened remote share the squash commit, a data commit.
	bdFlatten(t, bd, dirA, "--force")
	push(dirA, "--force")
	dirC := clone("c")
	dirD := clone("d")
	bdCreate(t, bd, dirA, "after the squash, from a", "--type", "task")
	push(dirA)
	if stdout, stderr, err := bdDoltSeparate(t, bd, dirD, "pull"); err != nil {
		t.Fatalf("fast-forward pull: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	bdCreate(t, bd, dirC, "after the squash, from c", "--type", "task")
	if stdout, stderr, err := bdDoltSeparate(t, bd, dirC, "pull"); err != nil {
		t.Fatalf("diverged pull over a flattened remote: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	push(dirC)
	if stdout, stderr, code := bdRunSeparate(t, bd, dirA, "sync", "--remote", "origin"); code != 0 {
		t.Fatalf("sync after the squash exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
}

// AC-8: reset-data and flatten (with a remote) tell the operator what
// happens to the other clones.
func TestEmbeddedUnrelatedHistorySquashNotice(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Parallel()
	f := newStaleCloneFixture(t, "uhnote")
	wants := []string{
		"Other clones must re-bootstrap",
		"bd refuses to pull into or push from a clone still holding the old history",
		"Clones running an older bd are not protected",
	}
	for name, out := range map[string]string{"reset-data": f.resetOut, "flatten": f.flattenOut} {
		for _, want := range wants {
			if !strings.Contains(out, want) {
				t.Errorf("%s output lacks %q\n%s", name, want, out)
			}
		}
	}
	if !strings.Contains(f.flattenOut, "bd dolt push --force") {
		t.Errorf("flatten output does not name the publish step\n%s", f.flattenOut)
	}

	// No remote, nobody else to warn.
	dir, _, _ := bdInit(t, f.bd, "--prefix", "uhlocal")
	bdCreate(t, f.bd, dir, "one", "--type", "task")
	bdCreate(t, f.bd, dir, "two", "--type", "task")
	if out := bdFlatten(t, f.bd, dir, "--force"); strings.Contains(out, "Other clones") {
		t.Errorf("flatten without a remote warns about other clones\n%s", out)
	}
}
