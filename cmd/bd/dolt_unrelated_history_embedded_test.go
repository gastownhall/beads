//go:build cgo

package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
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
	// ids are the beads "one", "two" and "three", which both clones hold.
	ids []string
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
		f.ids = append(f.ids, bdCreate(t, f.bd, f.dirA, title, "--type", "task").ID)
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
		"bd import --dry-run --json stale-clone.jsonl",
		"bd import stale-clone.jsonl",
		"only when this clone's copy was updated later",
		"Only in this clone (1):",
		fresh.ID + "  only on the stale clone",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("guidance lacks %q\nstderr:\n%s", want, stderr)
		}
	}
	// sync.remote already names origin, which bd bootstrap clones.
	if strings.Contains(stderr, "bd config set sync.remote") {
		t.Errorf("guidance re-points sync.remote at the remote it already names\nstderr:\n%s", stderr)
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

// AC-6: once such a merge is on the remote, the squasher's pull refuses it,
// and so does the pull of another stale clone, which reaches the merge
// through its old parent: only the squasher is told to publish its history
// again (GH#8733 review), the stale clone never to push.
func TestEmbeddedUnrelatedHistoryMergeRefusedOnPull(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Parallel()
	f := newStaleCloneFixture(t, "uhremote")
	// C: a third clone, still on the old history, as B was before it merged.
	dirC := filepath.Join(t.TempDir(), "clone-c")
	if out, err := exec.Command("cp", "-a", f.dirB, dirC).CombinedOutput(); err != nil {
		t.Fatalf("copy clone: %v\n%s", err, out)
	}
	stale := bdCreate(t, f.bd, f.dirB, "written on the stale clone", "--type", "task")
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
	// A force push would drop the bead the stale clone pushed with the
	// merge: the guidance lists it, and only then gives the steps, with
	// reset-data, which makes the drop permanent, last.
	requireInOrder(t, stderr,
		"This clone holds the squashed history",
		"A force push drops what origin/main holds beyond this clone:",
		"Only in origin/main (1):",
		stale.ID+"  written on the stale clone",
		"Carry over first",
		"bd dolt push --force origin",
		"Re-create every other clone, the one that made commit "+merge[:12]+" first:",
		"bd dolt remote reset-data origin --yes",
		"first if another clone pushed since step 2",
	)

	// The stale clone C meets the same merge: it is told it holds the old
	// history, never to push, and to save its beads and wait for the squash.
	before = readDoltState(t, dirC, f.prefix)
	stdout, stderr, err = bdDoltSeparate(t, f.bd, dirC, "pull")
	if err == nil {
		t.Fatalf("a stale clone pulled a remote holding an unrelated merge\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	requireInOrder(t, stderr,
		"it carries commit "+merge[:12],
		"This clone holds the old history",
		"Do not push from this clone, not even with --force",
		"Wait until origin holds the squashed history again",
		"bd export --all -o stale-clone.jsonl",
		"bd bootstrap",
	)
	for _, never := range []string{"such as this one", "bd dolt push --force", "This clone holds the squashed history"} {
		if strings.Contains(stderr, never) {
			t.Errorf("the stale clone's guidance says %q\nstderr:\n%s", never, stderr)
		}
	}
	if after := readDoltState(t, dirC, f.prefix); after != before {
		t.Fatalf("refused pull changed the stale clone:\nbefore %+v\nafter  %+v", before, after)
	}
}

// A clone that published its merge (as an older bd would) keeps naming it in
// origin/main after the squasher publishes the squash again with a force
// push, and Dolt would fast-forward the remote from the squash onto it. Its
// plain push, with a new bead or without, and its bd sync must be refused:
// the push checks against the remote as its fetch finds it.
func TestEmbeddedUnrelatedHistoryPushAfterTheSquashIsPublishedAgainRefused(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Parallel()
	f := newStaleCloneFixture(t, "uhrepub")
	merge := mergeUnrelatedLikeAnOlderBd(t, f)
	if stdout, stderr, err := bdDoltSeparate(t, f.bd, f.dirB, "push", "--force"); err != nil {
		t.Fatalf("publish the merge: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if stdout, stderr, err := bdDoltSeparate(t, f.bd, f.dirA, "push", "--force"); err != nil {
		t.Fatalf("publish the squash again: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	data := lsRemoteRef(t, f.remote, "refs/dolt/data")
	requireRemote := func(what string) {
		t.Helper()
		if got := lsRemoteRef(t, f.remote, "refs/dolt/data"); got != data {
			t.Fatalf("%s moved the remote %s -> %s: the merge was published again", what, data, got)
		}
	}

	for _, withBead := range []bool{false, true} {
		if withBead {
			bdCreate(t, f.bd, f.dirB, "written after the merge", "--type", "task")
		}
		stdout, stderr, err := bdDoltSeparate(t, f.bd, f.dirB, "push")
		if err == nil {
			t.Fatalf("plain push (new bead: %v) exited 0\nstdout:\n%s\nstderr:\n%s", withBead, stdout, stderr)
		}
		requireGuidance(t, stderr, "Refusing to push to origin/main", merge[:12], "Re-bootstrap this clone from origin")
		requireRemote("the refused push")
	}
	stdout, stderr, code := bdRunSeparate(t, f.bd, f.dirB, "sync", "--remote", "origin")
	if code != 1 || !strings.Contains(stderr, merge[:12]) {
		t.Fatalf("bd sync exit %d, want 1 naming merge %s\nstdout:\n%s\nstderr:\n%s", code, merge[:12], stdout, stderr)
	}
	requireRemote("the refused sync")
}

// bd federation sync's push leg must refuse the merge too: the merge leg has
// nothing to merge (the peer's squash is already in this clone's history),
// and a refused push must fail the command with the guidance, in --json mode
// too, not pass as "Push skipped".
func TestEmbeddedUnrelatedHistoryFederationSyncPushRefused(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Parallel()
	f := newStaleCloneFixture(t, "uhfedpush")
	merge := mergeUnrelatedLikeAnOlderBd(t, f)
	bdStdoutOK(t, f.bd, f.dirB, "federation", "add-peer", "squashed", "git+file://"+f.remote)

	stdout, stderr, code := bdRunSeparate(t, f.bd, f.dirB, "federation", "sync", "--peer", "squashed")
	if code != 1 {
		t.Fatalf("federation sync with a refused push: exit %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	requireGuidance(t, stdout, "Push refused", merge[:12])
	requireGuidance(t, stderr, "Refusing to push to squashed/main", "Re-bootstrap this clone from squashed")
	if strings.Contains(stdout, "Push skipped") {
		t.Errorf("the refused push is reported as skipped\nstdout:\n%s", stdout)
	}
	f.requireRemoteUnchanged(t)

	stdout, stderr, code = bdRunSeparate(t, f.bd, f.dirB, "federation", "sync", "--peer", "squashed", "--json")
	if code != 1 {
		t.Fatalf("federation sync --json with a refused push: exit %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	var out struct {
		Results []struct {
			Merged, Pushed bool
		} `json:"results"`
	}
	start := strings.Index(stdout, "{")
	if start < 0 {
		t.Fatalf("federation sync --json printed no JSON\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if err := json.Unmarshal([]byte(stdout[start:]), &out); err != nil || len(out.Results) != 1 || !out.Results[0].Merged || out.Results[0].Pushed {
		t.Fatalf("federation sync --json output = %+v (%v), want one merged, unpushed result\nstdout:\n%s", out, err, stdout)
	}
	f.requireRemoteUnchanged(t)
}

// The federation command fails on a sync whose push bd refused as an
// unrelated history, and only on that push failure.
func TestFederationSyncFailsOnlyOnARefusedPush(t *testing.T) {
	oldJSON := jsonOutput
	jsonOutput = true // print nothing
	t.Cleanup(func() { jsonOutput = oldJSON })
	refusal := &versioncontrolops.UnrelatedHistoryError{
		Op: "push", Ref: "peer/main", LocalHead: "localhead", RemoteHead: "remotehead",
		Merge: &versioncontrolops.CommitInfo{Hash: "0123456789abcdef"}, MergeParents: [2]string{"a", "b"},
	}
	for _, tc := range []struct {
		name   string
		result *storage.SyncResult
		want   bool
	}{
		{"refused push", &storage.SyncResult{Merged: true, PushError: fmt.Errorf("push to peer: %w", refusal)}, true},
		{"push skipped", &storage.SyncResult{Merged: true, PushError: errors.New("peer does not accept pushes")}, false},
		{"pushed", &storage.SyncResult{Merged: true, Pushed: true}, false},
		{"no result", nil, false},
	} {
		if got := reportFederationPushRefusal(t.Context(), nil, tc.result); got != tc.want {
			t.Errorf("%s: reportFederationPushRefusal = %v, want %v", tc.name, got, tc.want)
		}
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
		"Other clones must be re-created before they sync again",
		"bd bootstrap alone keeps an existing store",
		"bd refuses to pull the squashed history into a clone still holding the old",
		"refuses a plain push of a merge of the two from it",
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

// bdStdoutOK runs bd <args> in dir, fails the test unless it exits 0, and
// returns its stdout alone.
func bdStdoutOK(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	stdout, stderr, code := bdRunSeparate(t, bd, dir, args...)
	if code != 0 {
		t.Fatalf("bd %s: exit %d\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), code, stdout, stderr)
	}
	return stdout
}

// historyHolds reports whether dir's branch history holds commit.
func historyHolds(t *testing.T, dir, prefix, commit string) bool {
	t.Helper()
	c, done := openCloneSQL(t, dir, prefix)
	defer done()
	var n int
	if err := c.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM dolt_log WHERE commit_hash = ?", commit).Scan(&n); err != nil {
		t.Fatalf("read history: %v", err)
	}
	return n > 0
}

// requireGuidance fails unless out holds every want.
func requireGuidance(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("guidance lacks %q\noutput:\n%s", want, out)
		}
	}
}

// bd federation sync fetches and merges the peer itself, outside every pull
// route: it must refuse the squashed remote too, fail, and leave the clone
// and the remote as they were.
func TestEmbeddedUnrelatedHistoryFederationSyncRefused(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Parallel()
	f := newStaleCloneFixture(t, "uhfed")
	bdStdoutOK(t, f.bd, f.dirB, "federation", "add-peer", "squashed", "git+file://"+f.remote)
	squashed := readDoltState(t, f.dirA, f.prefix).Head
	before := readDoltState(t, f.dirB, f.prefix)

	stdout, stderr, code := bdRunSeparate(t, f.bd, f.dirB, "federation", "sync", "--peer", "squashed")
	if code != 1 {
		t.Fatalf("federation sync of a squashed peer: exit %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	requireGuidance(t, stdout+stderr, "unrelated", "squashed/main", "Re-bootstrap this clone from squashed")
	if strings.Contains(stdout, "Merged") {
		t.Errorf("federation sync reports a merge it refused\nstdout:\n%s", stdout)
	}
	if historyHolds(t, f.dirB, f.prefix, squashed) {
		t.Fatalf("the refused federation sync merged the squashed history %s", squashed)
	}
	if after := readDoltState(t, f.dirB, f.prefix); after != before {
		t.Fatalf("stale clone changed by a refused federation sync:\nbefore %+v\nafter  %+v", before, after)
	}
	f.requireRemoteUnchanged(t)
}

// AC-5 through a remote name this clone never fetched: the push fetches it
// first and checks against what it finds. To a new, empty remote there is
// nothing to fetch, and the push checks every merge in the clone's history.
func TestEmbeddedUnrelatedHistoryPushThroughUnfetchedRemoteRefused(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Parallel()
	f := newStaleCloneFixture(t, "uhmirror")
	merge := mergeUnrelatedLikeAnOlderBd(t, f)
	bdStdoutOK(t, f.bd, f.dirB, "dolt", "remote", "add", "mirror", "git+file://"+f.remote)

	stdout, stderr, err := bdDoltSeparate(t, f.bd, f.dirB, "push", "mirror")
	if err == nil {
		t.Fatalf("push of an unrelated merge through a second remote name exited 0\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	requireGuidance(t, stderr, merge[:12], "Pushing it would bring the old history back", "Re-bootstrap this clone from mirror")
	f.requireRemoteUnchanged(t)

	fresh := setupBareGitRemote(t)
	bdStdoutOK(t, f.bd, f.dirB, "dolt", "remote", "add", "fresh", "git+file://"+fresh)
	stdout, stderr, err = bdDoltSeparate(t, f.bd, f.dirB, "push", "fresh")
	if err == nil {
		t.Fatalf("push of an unrelated merge to a new, empty remote exited 0\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	requireGuidance(t, stderr, merge[:12], "fresh has no main branch yet (a new remote has none)", "bd dolt push --force fresh")
	// An empty remote holds no history to re-create this clone from.
	for _, never := range []string{"Re-bootstrap this clone", "mv ", "bd bootstrap"} {
		if strings.Contains(stderr, never) {
			t.Errorf("the guidance for a remote with no branch says %q\nstderr:\n%s", never, stderr)
		}
	}
	if got := lsRemoteRef(t, fresh, "refs/dolt/data"); got != "" {
		t.Fatalf("the refused push wrote %s to the empty remote", got)
	}
}

// A push whose fetch fails for any other reason than the remote lacking the
// branch (here the remote is moved away) cannot tell whether the remote
// already holds the merge: the refusal names the failed fetch and offers no
// force push, which would overwrite what other clones pushed, nor the steps
// that replace this clone's database, which, followed while the remote is
// away, leave the clone with none (GH#8733 review). Once the remote is back,
// the push goes through: the remote holds the merge already.
func TestEmbeddedUnrelatedHistoryPushWithAnUnreachableRemoteRefused(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Parallel()
	f := newStaleCloneFixture(t, "uhaway")
	merge := mergeUnrelatedLikeAnOlderBd(t, f)
	// B publishes the merge, as an older bd would: the remote now holds it.
	if stdout, stderr, err := bdDoltSeparate(t, f.bd, f.dirB, "push", "--force"); err != nil {
		t.Fatalf("publish the merge: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	bdCreate(t, f.bd, f.dirB, "written while the remote is away", "--type", "task")
	away := f.remote + ".away"
	if err := os.Rename(f.remote, away); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := bdDoltSeparate(t, f.bd, f.dirB, "push")
	if err == nil {
		t.Fatalf("push with the remote moved away exited 0\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	requireGuidance(t, stderr, "Refusing to push to origin/main", merge[:12],
		"bd could not fetch origin/main to see what the remote holds", "The fetch failed:",
		"Push again once origin can be fetched: if it already holds this merge",
		"Until then, keep this clone's database as it is.")
	for _, never := range []string{"bd dolt push --force", "a new remote has none", "new, empty remote",
		"Re-bootstrap this clone", "mv ", "bd bootstrap"} {
		if strings.Contains(stderr, never) {
			t.Errorf("the guidance after a failed fetch says %q\nstderr:\n%s", never, stderr)
		}
	}
	if err := os.Rename(away, f.remote); err != nil {
		t.Fatal(err)
	}
	if stdout, stderr, err := bdDoltSeparate(t, f.bd, f.dirB, "push"); err != nil {
		t.Fatalf("push with the remote back: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
}

// The refusal's recipe re-creates a clone from the remote that refused it,
// not from the one bd bootstrap would pick (sync.remote, here another
// remote): following it, the clone ends up on the squashed history with its
// own bead carried over, and syncs again.
func TestEmbeddedUnrelatedHistoryRecoveryFromANamedRemote(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Parallel()
	f := newStaleCloneFixture(t, "uhnamed")
	fresh := bdCreate(t, f.bd, f.dirB, "only on the stale clone", "--type", "task")
	squashed := readDoltState(t, f.dirA, f.prefix).Head
	staleCommits := readDoltState(t, f.dirB, f.prefix).Commits

	// From here on B's origin, and so sync.remote, is another remote; the
	// squashed one is B's "peer".
	other := setupBareGitRemote(t)
	peerURL := "git+file://" + f.remote
	bdStdoutOK(t, f.bd, f.dirB, "dolt", "remote", "remove", "origin")
	bdStdoutOK(t, f.bd, f.dirB, "dolt", "remote", "add", "origin", "git+file://"+other)
	bdStdoutOK(t, f.bd, f.dirB, "dolt", "remote", "add", "peer", peerURL)

	_, stderr, err := bdDoltSeparate(t, f.bd, f.dirB, "pull", "peer")
	if err == nil {
		t.Fatalf("stale clone pull from peer exited 0\nstderr:\n%s", stderr)
	}
	storeDir := filepath.Join(f.dirB, ".beads", "embeddeddolt")
	requireGuidance(t, stderr,
		"Re-bootstrap this clone from peer",
		"bd config set sync.remote "+peerURL,
		"mv "+storeDir+" "+storeDir+".stale",
		"bd import --dry-run --json stale-clone.jsonl",
	)
	if t.Failed() {
		t.FailNow()
	}

	// Follow the recipe.
	bdStdoutOK(t, f.bd, f.dirB, "export", "--all", "-o", "stale-clone.jsonl")
	bdStdoutOK(t, f.bd, f.dirB, "config", "set", "sync.remote", peerURL)
	if err := os.Rename(storeDir, storeDir+".stale"); err != nil {
		t.Fatal(err)
	}
	bdStdoutOK(t, f.bd, f.dirB, "bootstrap", "--yes")
	bdStdoutOK(t, f.bd, f.dirB, "import", "stale-clone.jsonl")

	state := readDoltState(t, f.dirB, f.prefix)
	if !historyHolds(t, f.dirB, f.prefix, squashed) || state.Commits >= staleCommits {
		t.Fatalf("the re-created clone is not on the squashed history %s: %+v (the stale clone had %d commits)", squashed, state, staleCommits)
	}
	if got := bdShow(t, f.bd, f.dirB, fresh.ID); got.Title != "only on the stale clone" {
		t.Fatalf("carried-over bead %s = %+v", fresh.ID, got)
	}
	bdStdoutOK(t, f.bd, f.dirB, "dolt", "push")
	if got := lsRemoteRef(t, f.remote, "refs/dolt/data"); got == f.dataAfterReset {
		t.Fatalf("the re-created clone's push left the squashed remote unchanged")
	}
}

// The recipe's import rule: for a bead both sides edited since the squash,
// the copy updated later wins as a whole. The dry run lists the bead the
// import would replace, and deleting its line keeps the remote's copy.
func TestEmbeddedUnrelatedHistoryRecoveryBothSidesEdited(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	t.Parallel()
	f := newStaleCloneFixture(t, "uhboth")
	id := f.ids[0]
	bdUpdate(t, f.bd, f.dirA, id, "--title", "remote title", "--notes", "remote notes")
	bdStdoutOK(t, f.bd, f.dirA, "dolt", "push")
	time.Sleep(1100 * time.Millisecond) // updated_at has second granularity
	bdUpdate(t, f.bd, f.dirB, id, "--title", "stale title")

	_, stderr, err := bdDoltSeparate(t, f.bd, f.dirB, "pull")
	if err == nil {
		t.Fatalf("stale clone pull exited 0\nstderr:\n%s", stderr)
	}
	requireGuidance(t, stderr, "only when this clone's copy was updated later", "delete its line")

	bdStdoutOK(t, f.bd, f.dirB, "export", "--all", "-o", "stale-clone.jsonl")
	storeDir := filepath.Join(f.dirB, ".beads", "embeddeddolt")
	if err := os.Rename(storeDir, storeDir+".stale"); err != nil {
		t.Fatal(err)
	}
	bdStdoutOK(t, f.bd, f.dirB, "bootstrap", "--yes")

	dry := bdStdoutOK(t, f.bd, f.dirB, "import", "--dry-run", "--json", "stale-clone.jsonl")
	var plan struct {
		UpdatedIssues []struct {
			ID string `json:"id"`
		} `json:"updated_issues"`
	}
	start := strings.Index(dry, "{")
	if start < 0 {
		t.Fatalf("the dry run printed no JSON:\n%s", dry)
	}
	if err := json.Unmarshal([]byte(dry[start:]), &plan); err != nil {
		t.Fatalf("dry run output: %v\n%s", err, dry)
	}
	listed := false
	for _, u := range plan.UpdatedIssues {
		listed = listed || u.ID == id
	}
	if !listed {
		t.Fatalf("the dry run does not list %s, whose newer stale copy the import would put over the remote's\n%s", id, dry)
	}

	// Keep the remote's copy, as the guidance says: drop the bead's line.
	jsonl := filepath.Join(f.dirB, "stale-clone.jsonl")
	raw, err := os.ReadFile(jsonl)
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var row struct {
			ID string `json:"id"`
		}
		if json.Unmarshal([]byte(line), &row) == nil && row.ID == id {
			continue
		}
		kept = append(kept, line)
	}
	if err := os.WriteFile(jsonl, []byte(strings.Join(kept, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bdStdoutOK(t, f.bd, f.dirB, "import", "stale-clone.jsonl")
	if got := bdShow(t, f.bd, f.dirB, id); got.Title != "remote title" || got.Notes != "remote notes" {
		t.Fatalf("%s after the import = title %q, notes %q; want the remote's copy", id, got.Title, got.Notes)
	}
}
