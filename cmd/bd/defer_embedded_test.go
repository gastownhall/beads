//go:build cgo

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

// bdDefer runs "bd defer" with the given args and returns stdout.
func bdDefer(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"defer"}, args...)
	cmd := exec.Command(bd, fullArgs...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	stdout, stderr, err := runCommandBuffers(t, cmd)
	if err != nil {
		t.Fatalf("bd defer %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// bdUndefer runs "bd undefer" with the given args and returns stdout.
func bdUndefer(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"undefer"}, args...)
	cmd := exec.Command(bd, fullArgs...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	stdout, stderr, err := runCommandBuffers(t, cmd)
	if err != nil {
		t.Fatalf("bd undefer %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// bdStderrAllowError runs bd with the given args and returns stderr and the
// exit error without failing the test. BD_NO_PARTIAL_ID_NOTICE is dropped so
// an inherited opt-out cannot hide the partial-ID notice a caller counts.
func bdStderrAllowError(t *testing.T, bd, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(bd, args...)
	cmd.Dir = dir
	cmd.Env = envWithout(bdEnv(dir), "BD_NO_PARTIAL_ID_NOTICE")
	_, stderr, err := runCommandBuffers(t, cmd)
	return stderr.String(), err
}

// getIssueStatus returns the status of an issue via bd show --json.
func getIssueStatus(t *testing.T, bd, dir, id string) string {
	t.Helper()
	cmd := exec.Command(bd, "show", id, "--json")
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	stdout, stderr, err := runCommandBuffers(t, cmd)
	if err != nil {
		t.Fatalf("bd show %s --json failed: %v\nstdout:\n%s\nstderr:\n%s", id, err, stdout.String(), stderr.String())
	}
	s := strings.TrimSpace(stdout.String())
	// show --json may return an array or object
	start := strings.IndexAny(s, "[{")
	if start < 0 {
		t.Fatalf("no JSON in show output: %s", s)
	}
	if s[start] == '[' {
		var arr []map[string]interface{}
		if err := json.Unmarshal([]byte(s[start:]), &arr); err != nil {
			t.Fatalf("parse show JSON array: %v\n%s", err, s)
		}
		if len(arr) == 0 {
			t.Fatalf("empty JSON array in show output")
		}
		status, _ := arr[0]["status"].(string)
		return status
	}
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(s[start:]), &m); err != nil {
		t.Fatalf("parse show JSON: %v\n%s", err, s)
	}
	status, _ := m["status"].(string)
	return status
}

func TestEmbeddedDefer(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, beadsDir, _ := bdInit(t, bd, "--prefix", "df")

	// ===== Single Issue =====

	t.Run("defer_single", func(t *testing.T) {
		issue := bdCreate(t, bd, dir, "Defer single test", "--type", "task")
		out := bdDefer(t, bd, dir, issue.ID)
		if !strings.Contains(out, "Deferred") {
			t.Errorf("expected 'Deferred' in output: %s", out)
		}
		status := getIssueStatus(t, bd, dir, issue.ID)
		if status != "deferred" {
			t.Errorf("expected status=deferred, got %q", status)
		}
	})

	// ===== Multiple Issues =====

	t.Run("defer_multiple", func(t *testing.T) {
		issue1 := bdCreate(t, bd, dir, "Defer multi 1", "--type", "task")
		issue2 := bdCreate(t, bd, dir, "Defer multi 2", "--type", "task")
		out := bdDefer(t, bd, dir, issue1.ID, issue2.ID)
		if !strings.Contains(out, issue1.ID) || !strings.Contains(out, issue2.ID) {
			t.Errorf("expected both IDs in output: %s", out)
		}
		for _, id := range []string{issue1.ID, issue2.ID} {
			status := getIssueStatus(t, bd, dir, id)
			if status != "deferred" {
				t.Errorf("expected %s status=deferred, got %q", id, status)
			}
		}
	})

	// ===== With --until =====

	t.Run("defer_until", func(t *testing.T) {
		issue := bdCreate(t, bd, dir, "Defer until test", "--type", "task")
		out := bdDefer(t, bd, dir, issue.ID, "--until", "+1h")
		if !strings.Contains(out, "Deferred") {
			t.Errorf("expected 'Deferred' in output: %s", out)
		}
		status := getIssueStatus(t, bd, dir, issue.ID)
		if status != "deferred" {
			t.Errorf("expected status=deferred, got %q", status)
		}
	})

	// ===== Already Deferred =====

	t.Run("defer_already_deferred", func(t *testing.T) {
		issue := bdCreate(t, bd, dir, "Defer idempotent", "--type", "task")
		bdDefer(t, bd, dir, issue.ID)
		// Defer again — should succeed
		out := bdDefer(t, bd, dir, issue.ID)
		if !strings.Contains(out, "Deferred") {
			t.Errorf("expected 'Deferred' on second defer: %s", out)
		}
	})

	// ===== Closed issue (bd-g416b2) =====

	t.Run("refuse_closed", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			extra []string
		}{
			{name: "dateless"},
			{name: "until", extra: []string{"--until", "+1h"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				issue := bdCreate(t, bd, dir, "Defer closed "+tc.name, "--type", "task")
				bdClose(t, bd, dir, issue.ID, "--reason", "shipped")
				before := bdShow(t, bd, dir, issue.ID)
				if before.Status != "closed" || before.ClosedAt == nil {
					t.Fatalf("precondition: %s status=%q closed_at=%v; want closed", issue.ID, before.Status, before.ClosedAt)
				}

				args := append([]string{"defer", issue.ID}, tc.extra...)
				stderr, err := bdStderrAllowError(t, bd, dir, args...)
				assertDeferClosedRefused(t, issue.ID, stderr, err)
				assertStillClosed(t, bdShow(t, bd, dir, issue.ID), before)
			})
		}

		t.Run("mixed_batch", func(t *testing.T) {
			closed := bdCreate(t, bd, dir, "Defer closed in batch", "--type", "task")
			bdClose(t, bd, dir, closed.ID, "--reason", "shipped")
			openIssue := bdCreate(t, bd, dir, "Defer open in batch", "--type", "task")
			before := bdShow(t, bd, dir, closed.ID)

			cmd := exec.Command(bd, "defer", closed.ID, openIssue.ID, "--reason", "r", "--json")
			cmd.Dir = dir
			cmd.Env = bdEnv(dir)
			stdout, stderr, err := runCommandBuffers(t, cmd)
			assertDeferClosedRefused(t, closed.ID, stderr.String(), err)
			assertDeferredOnly(t, stdout.Bytes(), openIssue.ID, "r")
			assertStillClosed(t, bdShow(t, bd, dir, closed.ID), before)
			if got := bdShow(t, bd, dir, openIssue.ID); got.Status != types.StatusDeferred {
				t.Errorf("open issue %s status=%q after mixed batch; want deferred", openIssue.ID, got.Status)
			}
		})

		// A refusal exits 1, and cobra skips PersistentPostRunE on a RunE
		// error, so the defers that did succeed must be committed by the
		// command itself: one new Dolt commit, nothing left dirty. A batch of
		// closed issues alone writes nothing and commits nothing.
		for _, tc := range []struct {
			name        string
			withOpen    bool
			wantCommits int
		}{
			{name: "mixed_batch_commits", withOpen: true, wantCommits: 1},
			{name: "all_closed_no_commit", withOpen: false, wantCommits: 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				closed := bdCreate(t, bd, dir, "Defer closed "+tc.name, "--type", "task")
				bdClose(t, bd, dir, closed.ID, "--reason", "shipped")
				args := []string{"defer", closed.ID}
				var openID string
				if tc.withOpen {
					openID = bdCreate(t, bd, dir, "Defer open "+tc.name, "--type", "task").ID
					args = append(args, openID)
				}

				beforeCommits, beforeDirty := embeddedLogCountAndDirtyTables(t, beadsDir)
				if len(beforeDirty) != 0 {
					t.Fatalf("fixture setup left a dirty working set: %v", beforeDirty)
				}
				stderr, err := bdStderrAllowError(t, bd, dir, args...)
				assertDeferClosedRefused(t, closed.ID, stderr, err)
				afterCommits, afterDirty := embeddedLogCountAndDirtyTables(t, beadsDir)
				if got := afterCommits - beforeCommits; got != tc.wantCommits {
					t.Errorf("refused defer made %d Dolt commits; want %d", got, tc.wantCommits)
				}
				if len(afterDirty) != 0 {
					t.Errorf("refused defer left tables dirty: %v", afterDirty)
				}
				if tc.withOpen {
					if got := bdShow(t, bd, dir, openID); got.Status != types.StatusDeferred {
						t.Errorf("open issue %s status=%q; want deferred", openID, got.Status)
					}
				}
			})
		}
	})

	// ===== Partial ID (mc-qec7j) =====

	t.Run("defer_partial_id_notice_once", func(t *testing.T) {
		// An explicit ID keeps the abbreviation unambiguous in this workspace.
		issue := bdCreate(t, bd, dir, "Defer partial ID", "--type", "task", "--id", "df-qec7jnotice")

		// Every argument is resolved before any write, so one unresolvable
		// argument still aborts the whole command.
		if stderr, err := bdStderrAllowError(t, bd, dir, "defer", "qec7jnot", "df-qec7jmissing"); err == nil {
			t.Errorf("bd defer with an unresolvable ID succeeded; want a non-zero exit\nstderr:\n%s", stderr)
		}
		if status := getIssueStatus(t, bd, dir, issue.ID); status != "open" {
			t.Errorf("aborted bd defer changed %s to %q; want it left open", issue.ID, status)
		}

		stderr, err := bdStderrAllowError(t, bd, dir, "defer", "qec7jnot")
		if err != nil {
			t.Fatalf("bd defer qec7jnot failed: %v\nstderr:\n%s", err, stderr)
		}
		if n := strings.Count(stderr, `"qec7jnot" is not an exact issue ID`); n != 1 {
			t.Errorf("partial-ID notice printed %d times; want exactly once\nstderr:\n%s", n, stderr)
		}
		if status := getIssueStatus(t, bd, dir, issue.ID); status != "deferred" {
			t.Errorf("expected status=deferred, got %q", status)
		}
	})
}

// assertDeferClosedRefused checks that a bd defer run exited 1 with the
// closed-issue refusal for id on stderr (bd-g416b2).
func assertDeferClosedRefused(t *testing.T, id, stderr string, err error) {
	t.Helper()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Errorf("bd defer on closed %s: err=%v, want exit 1\nstderr:\n%s", id, err, stderr)
	}
	for _, want := range []string{"Cannot defer " + id, "it is closed", "bd reopen " + id} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr missing %q\nstderr:\n%s", want, stderr)
		}
	}
}

// assertDeferredOnly checks that bd defer --json printed exactly the issue
// id, deferred, with notes ending in reason.
func assertDeferredOnly(t *testing.T, stdout []byte, id, reason string) {
	t.Helper()
	var deferred []types.Issue
	if err := json.Unmarshal(stdout, &deferred); err != nil {
		t.Fatalf("parse defer --json stdout: %v\n%s", err, stdout)
	}
	ids := make([]string, len(deferred))
	for i := range deferred {
		ids[i] = deferred[i].ID
	}
	if len(ids) != 1 || ids[0] != id {
		t.Fatalf("defer --json listed %v; want only %s", ids, id)
	}
	if deferred[0].Status != types.StatusDeferred {
		t.Errorf("%s status=%q in defer --json; want deferred", id, deferred[0].Status)
	}
	if !strings.HasSuffix(deferred[0].Notes, reason) {
		t.Errorf("%s notes=%q; want the reason %q appended", id, deferred[0].Notes, reason)
	}
}

// assertStillClosed checks that got is the closed issue before was: still
// closed, same closed_at and close_reason, and no defer_until.
func assertStillClosed(t *testing.T, got, before *types.Issue) {
	t.Helper()
	if got.Status != types.StatusClosed {
		t.Errorf("%s status=%q after refused defer; want closed", got.ID, got.Status)
	}
	if got.ClosedAt == nil || before.ClosedAt == nil || !got.ClosedAt.Equal(*before.ClosedAt) {
		t.Errorf("%s closed_at=%v after refused defer; want %v", got.ID, got.ClosedAt, before.ClosedAt)
	}
	if got.CloseReason != before.CloseReason {
		t.Errorf("%s close_reason=%q after refused defer; want %q", got.ID, got.CloseReason, before.CloseReason)
	}
	if got.DeferUntil != nil {
		t.Errorf("%s defer_until=%v after refused defer; want unset", got.ID, got.DeferUntil)
	}
}

// TestEmbeddedDeferConcurrent exercises defer operations concurrently.
func TestEmbeddedDeferConcurrent(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "dx")

	// Pre-create issues
	var issueIDs []string
	for i := 0; i < 8; i++ {
		issue := bdCreate(t, bd, dir, fmt.Sprintf("defer-concurrent-%d", i), "--type", "task")
		issueIDs = append(issueIDs, issue.ID)
	}

	const numWorkers = 8
	type workerResult struct {
		worker int
		err    error
	}
	results := make([]workerResult, numWorkers)
	var wg sync.WaitGroup
	wg.Add(numWorkers)

	for w := 0; w < numWorkers; w++ {
		go func(worker int) {
			defer wg.Done()
			r := workerResult{worker: worker}
			id := issueIDs[worker]

			cmd := exec.Command(bd, "defer", id)
			cmd.Dir = dir
			cmd.Env = bdEnv(dir)
			out, err := cmd.CombinedOutput()
			if err != nil {
				r.err = fmt.Errorf("defer %s (worker %d): %v\n%s", id, worker, err, out)
			}
			results[worker] = r
		}(w)
	}
	wg.Wait()

	var successes int
	for _, r := range results {
		if r.err != nil {
			if !strings.Contains(r.err.Error(), "one writer at a time") {
				t.Errorf("worker %d failed: %v", r.worker, r.err)
			}
			continue
		}
		successes++
	}
	if successes == 0 {
		t.Fatal("all workers failed; expected at least 1 success")
	}
	t.Logf("%d/%d workers succeeded (flock contention expected)", successes, numWorkers)

	// Verify only successful workers' issues are deferred
	for _, r := range results {
		if r.err != nil {
			continue
		}
		id := issueIDs[r.worker]
		status := getIssueStatus(t, bd, dir, id)
		if status != "deferred" {
			t.Errorf("issue %d (%s): expected status=deferred, got %q", r.worker, id, status)
		}
	}
}
