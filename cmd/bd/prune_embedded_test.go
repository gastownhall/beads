//go:build cgo

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// bdPrune runs "bd prune" with the given args and returns stdout.
func bdPrune(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"prune"}, args...)
	cmd := exec.Command(bd, fullArgs...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	stdout, stderr, err := runCommandBuffers(t, cmd)
	if err != nil {
		t.Fatalf("bd prune %s failed: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// bdPruneFail runs "bd prune" expecting failure and returns combined output.
func bdPruneFail(t *testing.T, bd, dir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"prune"}, args...)
	cmd := exec.Command(bd, fullArgs...)
	cmd.Dir = dir
	cmd.Env = bdEnv(dir)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected bd prune %s to fail, got success:\n%s", strings.Join(args, " "), out)
	}
	return string(out)
}

// createAndClose creates a non-ephemeral task issue and closes it. Returns the ID.
func createAndClose(t *testing.T, bd, dir, title string) string {
	t.Helper()
	issue := bdCreate(t, bd, dir, title)
	bdClose(t, bd, dir, issue.ID)
	return issue.ID
}

// TestEmbeddedPruneSafetyAndScope was split from TestEmbeddedPrune
// (originally ~256.67s, measured under --config=embedded) into 2 top-level
// tests over disjoint subtest groups, for CI shard balance (see
// scripts/ci/embedded_cmd_test_durations.json and engdocs/TESTING.md). Every original
// subtest is preserved exactly once.
func TestEmbeddedPruneSafetyAndScope(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)

	// ===== Safety gate =====

	t.Run("prune_requires_older_than_or_pattern", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "pr")
		createAndClose(t, bd, dir, "Some closed task")

		// `bd prune --force` alone should fail — the gate blocks it.
		out := bdPruneFail(t, bd, dir, "--force")
		if !strings.Contains(out, "--older-than or --pattern") {
			t.Errorf("expected safety-gate error to mention --older-than or --pattern, got: %s", out)
		}

		// Confirm the bead wasn't deleted.
		listing := bdList(t, bd, dir, "--status=closed", "--json")
		if !strings.Contains(listing, "Some closed task") {
			t.Error("bd prune --force without a filter must be a no-op, but the bead was deleted")
		}
	})

	// ===== Scope: non-ephemeral closed only =====

	t.Run("prune_deletes_closed_non_ephemeral", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "pnx")
		target := createAndClose(t, bd, dir, "Closed non-ephemeral task")

		// --pattern is a scope filter AND the safety gate.
		out := bdPrune(t, bd, dir, "--pattern", "pnx-*", "--force")
		if !strings.Contains(out, "Pruned") && !strings.Contains(out, "pruned") {
			t.Errorf("expected success message, got: %s", out)
		}

		// The target should be gone from the closed list.
		listing := bdList(t, bd, dir, "--status=closed", "--json")
		if strings.Contains(listing, target) {
			t.Errorf("expected %s to be deleted, still present in: %s", target, listing)
		}
	})

	t.Run("prune_last_issue_removes_gitignored_auto_export", func(t *testing.T) {
		dir, beadsDir, _ := bdInit(t, bd, "--prefix", "pjx")
		// Create and close the issue before export.auto and export.git-add
		// are on: with .beads/ ignored, an auto-export that writes issues
		// fails its command at git add (GH#3970). Prune's empty export
		// removes the file without staging anything.
		target := createAndClose(t, bd, dir, "Closed exported task")
		if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".beads/\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{
			{"config", "set", "export.auto", "true"},
			{"config", "set", "export.git-add", "true"},
		} {
			cmd := exec.Command(bd, args...)
			cmd.Dir = dir
			cmd.Env = bdEnv(dir)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("bd %s failed: %v\n%s", strings.Join(args, " "), err, out)
			}
		}

		jsonlPath := filepath.Join(beadsDir, "issues.jsonl")
		cmd := exec.Command(bd, "export", "-o", jsonlPath)
		cmd.Dir = dir
		cmd.Env = bdEnv(dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("bd export failed: %v\n%s", err, out)
		}
		if _, err := os.Stat(jsonlPath); err != nil {
			t.Fatalf("expected stale JSONL before prune: %v", err)
		}
		if err := os.Remove(filepath.Join(beadsDir, exportAutoStateFile)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}

		bdPrune(t, bd, dir, "--pattern", target, "--force")
		if _, err := os.Stat(jsonlPath); !os.IsNotExist(err) {
			t.Fatalf("expected prune of last issue to remove stale JSONL, stat err=%v", err)
		}
	})

	// ===== Scope: must NOT touch ephemeral =====

	t.Run("prune_leaves_closed_ephemeral_for_purge", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "pw")
		wispID := createAndCloseEphemeral(t, bd, dir, "Closed wisp")

		out := bdPrune(t, bd, dir, "--pattern", "pw-*", "--force")
		// Prune's non-ephemeral scope must not match the wisp at all.
		if strings.Contains(out, wispID) {
			t.Errorf("prune wrongly touched ephemeral %s: %s", wispID, out)
		}
		if !strings.Contains(strings.ToLower(out), "no closed beads to prune") {
			t.Errorf("expected prune to skip closed ephemeral %s; got: %s", wispID, out)
		}
	})

	// ===== Scope: must NOT delete the state record of a live bead =====

	t.Run("prune_keeps_state_events_of_a_live_bead", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "pe")

		// bd set-state writes a closed event under its subject and a label
		// beside it. The event points at the subject and nothing points at the
		// event, so the read of incoming edges never held it.
		eventOf := func(subject, state string) string {
			t.Helper()
			out := bdSetState(t, bd, dir, subject, state, "--reason", "prune test", "--json")
			start := strings.Index(out, "{")
			if start < 0 {
				t.Fatalf("no JSON object in set-state output:\n%s", out)
			}
			var result struct {
				EventID string `json:"event_id"`
			}
			if err := json.Unmarshal([]byte(out[start:]), &result); err != nil || result.EventID == "" {
				t.Fatalf("set-state %s %s: no event_id (err %v) in: %s", subject, state, err, out[start:])
			}
			return result.EventID
		}
		pruneJSON := func(args ...string) map[string]any {
			t.Helper()
			out := bdPrune(t, bd, dir, append([]string{"--json", "--pattern", "pe-*"}, args...)...)
			start := strings.Index(out, "{")
			if start < 0 {
				t.Fatalf("no JSON object in prune output:\n%s", out)
			}
			var stats map[string]any
			if err := json.Unmarshal([]byte(out[start:]), &stats); err != nil {
				t.Fatalf("parse prune JSON: %v\nraw: %s", err, out[start:])
			}
			return stats
		}
		count := func(stats map[string]any, key string) int {
			n, _ := stats[key].(float64)
			return int(n)
		}

		live := bdCreate(t, bd, dir, "Live subject")
		armed := eventOf(live.ID, "launch=embargoed")
		cleared := eventOf(live.ID, "launch=cleared")
		done := bdCreate(t, bd, dir, "Closed subject")
		doneEvent := eventOf(done.ID, "launch=embargoed")
		bdClose(t, bd, dir, done.ID)

		preview := pruneJSON("--dry-run")
		if count(preview, "prune_count") != 2 || count(preview, "live_dependent_skipped") != 2 {
			t.Fatalf("dry run = %v; want prune_count 2 (the closed subject and its event) and live_dependent_skipped 2", preview)
		}
		result := pruneJSON("--force")
		if count(result, "pruned_count") != 2 || count(result, "live_dependent_skipped") != 2 {
			t.Fatalf("prune = %v; want pruned_count 2 and live_dependent_skipped 2", result)
		}
		for _, id := range []string{live.ID, armed, cleared} {
			if got := bdShow(t, bd, dir, id); got.ID != id {
				t.Errorf("expected %s to survive prune, got %q", id, got.ID)
			}
		}
		for _, id := range []string{done.ID, doneEvent} {
			bdShowFail(t, bd, dir, id)
		}

		// Once the subject closes its events are an ordinary closed bead's
		// children, and the next prune takes all three.
		bdClose(t, bd, dir, live.ID)
		after := pruneJSON("--force")
		if count(after, "pruned_count") != 3 || count(after, "live_dependent_skipped") != 0 {
			t.Fatalf("prune after the subject closed = %v; want pruned_count 3 and no live_dependent_skipped", after)
		}
		for _, id := range []string{live.ID, armed, cleared} {
			bdShowFail(t, bd, dir, id)
		}
	})

	// ===== Scope: must NOT delete what a live bead still depends on =====

	t.Run("prune_keeps_closed_bead_a_live_bead_depends_on", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "pl")

		// A closed epic whose child is still open. The child names its parent
		// by a parent-child edge and its dotted id, never in its text, so the
		// reference scan cannot see the link.
		parent := bdCreate(t, bd, dir, "Closed epic", "--type", "epic")
		child := bdCreate(t, bd, dir, "Open child", "--parent", parent.ID)
		bdClose(t, bd, dir, parent.ID, "--force")

		// A closed blocker of a bead that is still open.
		blocker := bdCreate(t, bd, dir, "Closed blocker")
		waiter := bdCreate(t, bd, dir, "Open bead that waited on it")
		bdDepAdd(t, bd, dir, waiter.ID, blocker.ID)
		bdClose(t, bd, dir, blocker.ID)

		// Controls: a closed parent whose child is closed too, and a closed
		// bead nothing depends on. All three go, which proves the sweep ran
		// and that an edge from a closed bead protects nothing.
		doneParent := bdCreate(t, bd, dir, "Closed epic, closed child", "--type", "epic")
		doneChild := bdCreate(t, bd, dir, "Closed child", "--parent", doneParent.ID)
		bdClose(t, bd, dir, doneChild.ID)
		bdClose(t, bd, dir, doneParent.ID)
		lone := createAndClose(t, bd, dir, "Closed bead nothing depends on")

		pruneJSON := func(args ...string) map[string]any {
			t.Helper()
			out := bdPrune(t, bd, dir, append([]string{"--json", "--pattern", "pl-*"}, args...)...)
			start := strings.Index(out, "{")
			if start < 0 {
				t.Fatalf("no JSON object in prune output:\n%s", out)
			}
			var stats map[string]any
			if err := json.Unmarshal([]byte(out[start:]), &stats); err != nil {
				t.Fatalf("parse prune JSON: %v\nraw: %s", err, out[start:])
			}
			return stats
		}
		count := func(stats map[string]any, key string) int {
			n, _ := stats[key].(float64)
			return int(n)
		}

		// --ignore-references covers citations in text only: the stored edges
		// still protect.
		preview := pruneJSON("--dry-run", "--ignore-references")
		if count(preview, "prune_count") != 3 || count(preview, "live_dependent_skipped") != 2 {
			t.Fatalf("dry run = %v; want prune_count 3 and live_dependent_skipped 2", preview)
		}

		result := pruneJSON("--force")
		if count(result, "pruned_count") != 3 || count(result, "live_dependent_skipped") != 2 {
			t.Fatalf("prune = %v; want pruned_count 3 and live_dependent_skipped 2", result)
		}
		for _, id := range []string{parent.ID, child.ID, blocker.ID, waiter.ID} {
			if got := bdShow(t, bd, dir, id); got.ID != id {
				t.Errorf("expected %s to survive prune, got %q", id, got.ID)
			}
		}
		for _, id := range []string{doneParent.ID, doneChild.ID, lone} {
			bdShowFail(t, bd, dir, id)
		}

		// Once the child closes, nothing live depends on the epic and the next
		// prune takes both.
		bdClose(t, bd, dir, child.ID)
		after := pruneJSON("--force")
		if count(after, "pruned_count") != 2 || count(after, "live_dependent_skipped") != 1 {
			t.Fatalf("prune after the child closed = %v; want pruned_count 2 and live_dependent_skipped 1 (the blocker)", after)
		}
		bdShowFail(t, bd, dir, parent.ID)
		bdShowFail(t, bd, dir, child.ID)
	})
}

// TestEmbeddedPruneDryRunAndFilters was split from TestEmbeddedPrune
// (originally ~256.67s, measured under --config=embedded) into 2 top-level
// tests over disjoint subtest groups, for CI shard balance (see
// scripts/ci/embedded_cmd_test_durations.json and engdocs/TESTING.md). Every original
// subtest is preserved exactly once.
func TestEmbeddedPruneDryRunAndFilters(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)

	// ===== Scope: must NOT touch open beads =====

	t.Run("prune_leaves_open_beads_alone", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "po")
		openID := bdCreate(t, bd, dir, "Still-open task").ID

		out := bdPrune(t, bd, dir, "--pattern", "po-*", "--force")
		if strings.Contains(out, openID) {
			t.Errorf("prune wrongly touched open bead %s: %s", openID, out)
		}
	})

	// ===== Dry-run shows stats, doesn't touch data =====

	t.Run("prune_dry_run_reports_without_deleting", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "pd")
		target := createAndClose(t, bd, dir, "For dry-run")

		out := bdPrune(t, bd, dir, "--pattern", "pd-*", "--dry-run")
		if !strings.Contains(out, "Would prune") {
			t.Errorf("expected 'Would prune' in dry-run output, got: %s", out)
		}

		// The bead must still exist.
		listing := bdList(t, bd, dir, "--status=closed", "--json")
		if !strings.Contains(listing, target) {
			t.Errorf("dry-run deleted %s; listing: %s", target, listing)
		}
	})

	// ===== Preview mode (no --force) fails without deleting =====

	t.Run("prune_preview_fails_without_force", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "pp")
		target := createAndClose(t, bd, dir, "For preview")

		// Passing a scope filter but no --force: preview-and-abort path.
		out := bdPruneFail(t, bd, dir, "--pattern", "pp-*")
		if !strings.Contains(out, "would prune") && !strings.Contains(out, "Found") {
			t.Errorf("expected preview output, got: %s", out)
		}

		listing := bdList(t, bd, dir, "--status=closed", "--json")
		if !strings.Contains(listing, target) {
			t.Errorf("preview deleted %s; listing: %s", target, listing)
		}
	})

	// ===== --older-than excludes recent beads =====

	t.Run("prune_older_than_skips_recent", func(t *testing.T) {
		dir, _, _ := bdInit(t, bd, "--prefix", "pot")
		// Just-closed — should NOT match --older-than 30d.
		target := createAndClose(t, bd, dir, "Recent close")

		out := bdPrune(t, bd, dir, "--older-than", "30d", "--force")
		if strings.Contains(out, target) {
			t.Errorf("prune with --older-than 30d wrongly touched just-closed %s: %s", target, out)
		}

		// A "no beads to prune" message (or a zero-count result) is the
		// expected outcome.
		lower := strings.ToLower(out)
		if !strings.Contains(lower, "no ") && !strings.Contains(lower, "0 ") {
			// Not fatal — wording may vary. Ensure target survives.
			listing := bdList(t, bd, dir, "--status=closed", "--json")
			if !strings.Contains(listing, target) {
				t.Errorf("--older-than 30d deleted recent bead %s; listing: %s", target, listing)
			}
		}
	})
}

// TestEmbeddedPrune_protectsBeadCitedByCustomStatusBead is a regression test for the
// maphew review of PR #4023 (be-e2nb): reference-aware prune must scan beads in
// active *custom* statuses, not only the built-in non-closed statuses. A closed
// bead cited by a bead in an active custom status must be protected from prune,
// exactly like one cited by a built-in open bead.
func TestEmbeddedPrune_protectsBeadCitedByCustomStatusBead(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "rcs")

	// Define an active custom status.
	bdRunWithFlockRetry(t, bd, dir, "config", "set", "status.custom", "in_review:active") //nolint:errcheck

	// A closed bead that will be cited, and a closed bead nobody cites.
	cited := createAndClose(t, bd, dir, "Closed bead cited by a reviewer bead")
	orphan := createAndClose(t, bd, dir, "Closed orphan bead")

	// An open bead moved into the active custom status, whose description cites
	// the closed bead. With the fix this protects `cited`; without it `cited`
	// is pruned because the custom status is never scanned.
	citing := bdCreate(t, bd, dir, "Reviewer bead", "--description", "depends on "+cited)
	bdRunWithFlockRetry(t, bd, dir, "update", citing.ID, "--status", "in_review") //nolint:errcheck

	// Guard the test's own premise: the citing bead must really be in the custom
	// status, not a built-in non-closed status (which would protect `cited`
	// regardless of the fix and make this test vacuous).
	if got := bdShow(t, bd, dir, citing.ID); got.Status != "in_review" {
		t.Fatalf("setup: expected citing bead %s in custom status in_review, got %q", citing.ID, got.Status)
	}

	bdPrune(t, bd, dir, "--pattern", "rcs-*", "--force")

	// `cited` must survive (protected by the in_review reference); `orphan` must
	// be gone (proving prune actually deleted something).
	if got := bdShow(t, bd, dir, cited); got.ID != cited {
		t.Errorf("expected cited bead %s to survive prune, got %q", cited, got.ID)
	}
	bdShowFail(t, bd, dir, orphan)
}
