//go:build cgo

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

// bdUnclaim runs "bd unclaim" with the given args and returns stdout.
// Retries on flock contention.
func bdUnclaim(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"unclaim"}, args...)
	out, err := bdRunWithFlockRetry(t, bd, dir, fullArgs...)
	if err != nil {
		t.Fatalf("bd unclaim %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// bdUnclaimFail runs "bd unclaim" expecting failure.
func bdUnclaimFail(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"unclaim"}, args...)
	cmd := exec.Command(bd, fullArgs...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected bd unclaim %s to fail, but it succeeded:\n%s", strings.Join(args, " "), out)
	}
	return string(out)
}

func TestEmbeddedUnclaimSuccess(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "tu")

	// ===== Basic Success =====

	t.Run("unclaim_from_in_progress", func(t *testing.T) {
		issue := bdCreate(t, bd, dir, "Unclaim test", "--type", "task")
		bdUpdate(t, bd, dir, issue.ID, "--claim")
		bdUnclaim(t, bd, dir, issue.ID)
		got := bdShow(t, bd, dir, issue.ID)
		if got.Assignee != "" {
			t.Errorf("expected assignee to be empty after unclaim, got %q", got.Assignee)
		}
		if got.Status != types.StatusOpen {
			t.Errorf("expected status open after unclaim, got %s", got.Status)
		}
	})

	t.Run("unclaim_from_open_stuck_claim", func(t *testing.T) {
		issue := bdCreate(t, bd, dir, "Stuck claim test", "--type", "task")
		// Manually set assignee without changing status (simulates stuck claim).
		bdUpdate(t, bd, dir, issue.ID, "--assignee", "alice")
		// Release as the owner: ownership enforcement (fe908d40b) rejects a
		// non-owner release without --force.
		bdUnclaim(t, bd, dir, issue.ID, "--actor", "alice")
		got := bdShow(t, bd, dir, issue.ID)
		if got.Assignee != "" {
			t.Errorf("expected assignee to be empty after unclaim, got %q", got.Assignee)
		}
		if got.Status != types.StatusOpen {
			t.Errorf("expected status open after unclaim, got %s", got.Status)
		}
	})

	// ===== With Reason =====

	t.Run("unclaim_with_reason", func(t *testing.T) {
		issue := bdCreate(t, bd, dir, "Reason test", "--type", "task")
		bdUpdate(t, bd, dir, issue.ID, "--claim")
		out := bdUnclaim(t, bd, dir, issue.ID, "--reason", "Agent crashed")
		if !strings.Contains(out, "Agent crashed") {
			t.Errorf("expected reason in output, got: %s", out)
		}
		got := bdShow(t, bd, dir, issue.ID)
		if got.Assignee != "" {
			t.Errorf("expected assignee to be empty after unclaim, got %q", got.Assignee)
		}
		if got.Status != types.StatusOpen {
			t.Errorf("expected status open after unclaim, got %s", got.Status)
		}
	})

	// ===== JSON Output =====

	t.Run("unclaim_json_output", func(t *testing.T) {
		issue := bdCreate(t, bd, dir, "JSON test", "--type", "task")
		bdUpdate(t, bd, dir, issue.ID, "--claim")
		out := bdUnclaim(t, bd, dir, issue.ID, "--json")
		// bd unclaim --json emits an array of the affected issues. A cleared
		// assignee is empty and omitempty drops it from the payload, so parse
		// and assert on the decoded fields rather than raw substrings.
		var unclaimed []struct {
			Assignee string `json:"assignee"`
			Status   string `json:"status"`
		}
		if err := json.Unmarshal([]byte(out), &unclaimed); err != nil {
			t.Fatalf("failed to parse unclaim --json output: %v\n%s", err, out)
		}
		if len(unclaimed) != 1 {
			t.Fatalf("expected 1 issue in unclaim --json output, got %d:\n%s", len(unclaimed), out)
		}
		if unclaimed[0].Assignee != "" {
			t.Errorf("expected empty assignee after unclaim, got %q", unclaimed[0].Assignee)
		}
		if unclaimed[0].Status != "open" {
			t.Errorf("expected status open after unclaim, got %q", unclaimed[0].Status)
		}
	})
}

func TestEmbeddedUnclaimBatchAndRefusals(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "tu")

	// ===== Multiple IDs =====

	t.Run("unclaim_multiple_ids", func(t *testing.T) {
		issue1 := bdCreate(t, bd, dir, "Multi test 1", "--type", "task")
		issue2 := bdCreate(t, bd, dir, "Multi test 2", "--type", "task")
		bdUpdate(t, bd, dir, issue1.ID, "--claim")
		bdUpdate(t, bd, dir, issue2.ID, "--claim")
		bdUnclaim(t, bd, dir, issue1.ID, issue2.ID)
		got1 := bdShow(t, bd, dir, issue1.ID)
		got2 := bdShow(t, bd, dir, issue2.ID)
		if got1.Assignee != "" {
			t.Errorf("expected assignee to be empty for issue1, got %q", got1.Assignee)
		}
		if got2.Assignee != "" {
			t.Errorf("expected assignee to be empty for issue2, got %q", got2.Assignee)
		}
		if got1.Status != types.StatusOpen {
			t.Errorf("expected status open for issue1, got %s", got1.Status)
		}
		if got2.Status != types.StatusOpen {
			t.Errorf("expected status open for issue2, got %s", got2.Status)
		}
	})

	// ===== Error Cases =====

	t.Run("unclaim_non_existent_issue", func(t *testing.T) {
		out := bdUnclaimFail(t, bd, dir, "nonexistent")
		if !strings.Contains(out, "not found") && !strings.Contains(out, "Error") {
			t.Errorf("expected error about non-existent issue, got: %s", out)
		}
	})

	t.Run("unclaim_closed_issue", func(t *testing.T) {
		issue := bdCreate(t, bd, dir, "Closed test", "--type", "task")
		bdUpdate(t, bd, dir, issue.ID, "--claim")
		// Close the issue first
		bdClose(t, bd, dir, issue.ID)
		out := bdUnclaimFail(t, bd, dir, issue.ID)
		// The Releaser role's ErrNotReleasable sentence (GH#8796).
		if !strings.Contains(out, issue.ID+` has status "closed", which is neither "open" nor "in_progress"`) {
			t.Errorf("expected error about closed issue, got: %s", out)
		}
		if got := bdShow(t, bd, dir, issue.ID); got.Status != types.StatusClosed {
			t.Errorf("refused unclaim of a closed issue changed its status to %s", got.Status)
		}
	})

	t.Run("unclaim_unassigned_issue", func(t *testing.T) {
		issue := bdCreate(t, bd, dir, "Unassigned test", "--type", "task")
		out := bdUnclaimFail(t, bd, dir, issue.ID)
		// The Releaser role's ErrNotClaimed sentence (GH#8796).
		if !strings.Contains(out, issue.ID+" has no assignee to release") {
			t.Errorf("expected error about unassigned issue, got: %s", out)
		}
		if got := bdShow(t, bd, dir, issue.ID); got.Status != types.StatusOpen || got.Assignee != "" {
			t.Errorf("refused unclaim of an unassigned issue changed it to %s/%q", got.Status, got.Assignee)
		}
	})

	// ===== Ownership =====

	// A non-owner may not release another agent's claim: the release is rejected
	// with ErrNotOwner (non-zero exit) and the claim is left intact.
	t.Run("unclaim_non_owner_rejected", func(t *testing.T) {
		issue := bdCreate(t, bd, dir, "Owned by alice", "--type", "task")
		bdUpdate(t, bd, dir, issue.ID, "--claim", "--actor", "alice")

		out := bdUnclaimFail(t, bd, dir, issue.ID, "--actor", "bob")
		// ErrNotOwner surfaces as "issue claimed by a different actor: ... held by alice".
		if !strings.Contains(out, "held by alice") && !strings.Contains(out, "claimed by a different actor") {
			t.Errorf("expected ownership-rejection error, got: %s", out)
		}
		// The rejection should frame --force as an abandoned-claim escape
		// hatch, not a routine override (bd-at6rc / wy-zs5s2).
		if !strings.Contains(out, "coordinate with the holder") {
			t.Errorf("rejection should say coordinate-with-holder, got: %s", out)
		}

		// The claim must be untouched after the rejected release.
		got := bdShow(t, bd, dir, issue.ID)
		if got.Assignee != "alice" {
			t.Errorf("expected assignee to remain alice after rejected unclaim, got %q", got.Assignee)
		}
		if got.Status != types.StatusInProgress {
			t.Errorf("expected status to remain in_progress after rejected unclaim, got %s", got.Status)
		}
	})

	// --force lets a non-owner (admin/reaper) release someone else's claim.
	t.Run("unclaim_non_owner_force_succeeds", func(t *testing.T) {
		issue := bdCreate(t, bd, dir, "Force release", "--type", "task")
		bdUpdate(t, bd, dir, issue.ID, "--claim", "--actor", "alice")

		bdUnclaim(t, bd, dir, issue.ID, "--force", "--actor", "bob")

		got := bdShow(t, bd, dir, issue.ID)
		if got.Assignee != "" {
			t.Errorf("expected assignee to be cleared after --force unclaim, got %q", got.Assignee)
		}
		if got.Status != types.StatusOpen {
			t.Errorf("expected status open after --force unclaim, got %s", got.Status)
		}
	})

	// A mismatched --if-assignee is the compare-and-set refusing: nothing
	// changes, bd exits nonzero, and the error names the actual holder.
	t.Run("unclaim_if_assignee_mismatch_rejected", func(t *testing.T) {
		issue := bdCreate(t, bd, dir, "CAS release", "--type", "task")
		bdUpdate(t, bd, dir, issue.ID, "--claim", "--actor", "alice")

		out := bdUnclaimFail(t, bd, dir, issue.ID, "--if-assignee", "carol", "--actor", "bob")
		if !strings.Contains(out, "alice") {
			t.Errorf("mismatch refusal should name the holder alice, got: %s", out)
		}
		got := bdShow(t, bd, dir, issue.ID)
		if got.Assignee != "alice" || got.Status != types.StatusInProgress {
			t.Errorf("refused --if-assignee release changed %s to %s/%q", issue.ID, got.Status, got.Assignee)
		}

		// Naming the real holder releases it, though bob is not the holder.
		bdUnclaim(t, bd, dir, issue.ID, "--if-assignee", "alice", "--actor", "bob")
		got = bdShow(t, bd, dir, issue.ID)
		if got.Assignee != "" || got.Status != types.StatusOpen {
			t.Errorf("--if-assignee alice left %s as %s/%q, want open/unassigned", issue.ID, got.Status, got.Assignee)
		}
	})

	// The owner may release its own claim under a different spelling of its own
	// identity (ga-5ksp5): dot vs underscore separator is the same Gas Town
	// identity at two different layers, and both the Go-side ownership
	// precheck and the SQL CAS predicate must recognize that — not just the
	// former, or the UPDATE would silently affect zero rows and the release
	// would fail even though the Go precheck said it should succeed.
	t.Run("unclaim_owner_different_spelling_succeeds", func(t *testing.T) {
		issue := bdCreate(t, bd, dir, "Owner spelling variant", "--type", "task")
		bdUpdate(t, bd, dir, issue.ID, "--claim", "--actor", "gastown.mayor")

		bdUnclaim(t, bd, dir, issue.ID, "--actor", "gastown_mayor")

		got := bdShow(t, bd, dir, issue.ID)
		if got.Assignee != "" {
			t.Errorf("expected assignee to be cleared after same-identity unclaim, got %q", got.Assignee)
		}
		if got.Status != types.StatusOpen {
			t.Errorf("expected status open after same-identity unclaim, got %s", got.Status)
		}
	})

	// The refusal matrix (GH#8796, AC-8): every exit code and resulting row is
	// what the raw verb produced, through the Releaser role. (a) and (c) still
	// name the holder; only (d) and (e) changed wording, to the role's
	// sentences pinned above.
	t.Run("unclaim_refusal_matrix", func(t *testing.T) {
		held := func(t *testing.T) *types.Issue {
			t.Helper()
			issue := bdCreate(t, bd, dir, "Matrix "+t.Name(), "--type", "task")
			bdUpdate(t, bd, dir, issue.ID, "--claim", "--actor", "alice")
			return issue
		}
		unchanged := func(t *testing.T, id string) {
			t.Helper()
			got := bdShow(t, bd, dir, id)
			if got.Assignee != "alice" || got.Status != types.StatusInProgress {
				t.Errorf("%s = %s/%q after the refused release, want in_progress/alice", id, got.Status, got.Assignee)
			}
		}

		t.Run("(a) another actor's claim without --force", func(t *testing.T) {
			issue := held(t)
			out, code := bdRunFailCode(t, bd, dir, "unclaim", issue.ID, "--actor", "bob")
			if code != 1 {
				t.Fatalf("exit %d, want 1:\n%s", code, out)
			}
			if !strings.Contains(out, "held by alice") {
				t.Errorf("refusal does not name the holder:\n%s", out)
			}
			unchanged(t, issue.ID)
		})

		t.Run("(b) the same with --force releases", func(t *testing.T) {
			issue := held(t)
			bdUnclaim(t, bd, dir, issue.ID, "--force", "--actor", "bob")
			got := bdShow(t, bd, dir, issue.ID)
			if got.Assignee != "" || got.Status != types.StatusOpen {
				t.Errorf("%s = %s/%q after --force, want open/unassigned", issue.ID, got.Status, got.Assignee)
			}
		})

		t.Run("(c) a mismatched --if-assignee", func(t *testing.T) {
			issue := held(t)
			out, code := bdRunFailCode(t, bd, dir, "unclaim", issue.ID, "--actor", "supervisor", "--if-assignee", "carol")
			if code != 1 {
				t.Fatalf("exit %d, want 1:\n%s", code, out)
			}
			if !strings.Contains(out, "alice") {
				t.Errorf("refusal does not name the holder:\n%s", out)
			}
			unchanged(t, issue.ID)
		})

		t.Run("(d) an unassigned open row", func(t *testing.T) {
			issue := bdCreate(t, bd, dir, "Matrix unassigned", "--type", "task")
			out, code := bdRunFailCode(t, bd, dir, "unclaim", issue.ID)
			if code != 1 {
				t.Fatalf("exit %d, want 1:\n%s", code, out)
			}
			if !strings.Contains(out, "has no assignee to release") {
				t.Errorf("refusal is not the role's unheld sentence:\n%s", out)
			}
		})

		t.Run("(e) a closed row", func(t *testing.T) {
			issue := held(t)
			// The row is alice's; the harness actor is not, so close it the
			// way the front-door seed closes claimed rows.
			bdClose(t, bd, dir, issue.ID, "--force")
			out, code := bdRunFailCode(t, bd, dir, "unclaim", issue.ID)
			if code != 1 {
				t.Fatalf("exit %d, want 1:\n%s", code, out)
			}
			if !strings.Contains(out, `has status "closed", which is neither "open" nor "in_progress"`) {
				t.Errorf("refusal is not the role's status sentence:\n%s", out)
			}
		})
	})
}
