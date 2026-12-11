//go:build cgo

package main

import (
	"encoding/json"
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

func checkDeferClosed(t *testing.T, bd, dir, closedID, openID string, env []string, show func(*testing.T, string, string, string) *types.Issue) {
	t.Helper()
	before := show(t, bd, dir, closedID)
	if before.Status != types.StatusClosed || before.ClosedAt == nil || before.CloseReason != "finished" {
		t.Fatalf("expected a closed issue with a timestamp and reason, got %+v", before)
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"dateless", nil},
		{"until", []string{"--until", "+1h"}},
		{"mixed", []string{openID, "--reason", "waiting", "--json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(bd, append([]string{"defer", closedID}, tc.args...)...)
			cmd.Dir, cmd.Env = dir, env
			stdout, stderr, err := runCommandBuffers(t, cmd)
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
				t.Errorf("bd defer: got %v, want exit 1; stdout=%s stderr=%s", err, stdout.String(), stderr.String())
			}
			if !strings.Contains(stderr.String(), "cannot defer closed issue "+closedID) || !strings.Contains(stderr.String(), "reopen") {
				t.Errorf("missing refusal and reopen hint in stderr: %s", stderr.String())
			}
			got := show(t, bd, dir, closedID)
			if got.Status != before.Status || got.CloseReason != before.CloseReason || got.ClosedAt == nil || !got.ClosedAt.Equal(*before.ClosedAt) ||
				got.DeferUntil != nil || got.Notes != before.Notes {
				t.Errorf("defer changed closed issue: %+v", got)
			}
			if tc.name == "mixed" {
				var issues []types.Issue
				if err := json.Unmarshal(stdout.Bytes(), &issues); err != nil || len(issues) != 1 || issues[0].ID != openID {
					t.Errorf("want only %s in success output, got %s (err %v)", openID, stdout.String(), err)
				}
				if got := show(t, bd, dir, openID); got.Status != types.StatusDeferred || got.Notes != "waiting" {
					t.Errorf("open issue was not deferred with the reason: %+v", got)
				}
			}
		})
	}
}

func TestEmbeddedDefer(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "df")

	t.Run("refuse_closed", func(t *testing.T) {
		closed := bdCreate(t, bd, dir, "Finished")
		open := bdCreate(t, bd, dir, "Still open")
		bdClose(t, bd, dir, closed.ID, "--reason", "finished")
		checkDeferClosed(t, bd, dir, closed.ID, open.ID, bdEnv(dir), bdShow)
	})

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
