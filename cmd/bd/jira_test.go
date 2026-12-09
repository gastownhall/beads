package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/tracker"
)

func TestJiraSyncStats(t *testing.T) {
	stats := tracker.SyncStats{}

	if stats.Pulled != 0 {
		t.Errorf("expected Pulled to be 0, got %d", stats.Pulled)
	}
	if stats.Pushed != 0 {
		t.Errorf("expected Pushed to be 0, got %d", stats.Pushed)
	}
	if stats.Created != 0 {
		t.Errorf("expected Created to be 0, got %d", stats.Created)
	}
	if stats.Updated != 0 {
		t.Errorf("expected Updated to be 0, got %d", stats.Updated)
	}
	if stats.Skipped != 0 {
		t.Errorf("expected Skipped to be 0, got %d", stats.Skipped)
	}
	if stats.Errors != 0 {
		t.Errorf("expected Errors to be 0, got %d", stats.Errors)
	}
	if stats.Conflicts != 0 {
		t.Errorf("expected Conflicts to be 0, got %d", stats.Conflicts)
	}
}

func TestJiraSyncResult(t *testing.T) {
	result := tracker.SyncResult{
		Success: true,
		Stats: tracker.SyncStats{
			Created: 5,
			Updated: 3,
		},
		LastSync: "2025-01-15T10:30:00Z",
	}

	if !result.Success {
		t.Error("expected Success to be true")
	}
	if result.Stats.Created != 5 {
		t.Errorf("expected Created to be 5, got %d", result.Stats.Created)
	}
	if result.Stats.Updated != 3 {
		t.Errorf("expected Updated to be 3, got %d", result.Stats.Updated)
	}
	if result.LastSync != "2025-01-15T10:30:00Z" {
		t.Errorf("unexpected LastSync value: %s", result.LastSync)
	}
	if result.Error != "" {
		t.Errorf("expected Error to be empty, got %s", result.Error)
	}
	if len(result.Warnings) != 0 {
		t.Errorf("expected Warnings to be empty, got %v", result.Warnings)
	}
}

// droppedJiraSyncResult is a sync the engine finished without an error but
// in which Jira refused one issue (#8700): Stats.Errors counts it and a
// warning names it.
func droppedJiraSyncResult() *tracker.SyncResult {
	return &tracker.SyncResult{
		Success: true,
		Stats:   tracker.SyncStats{Pushed: 2, Errors: 1},
		Warnings: []string{
			`Failed to update wat-k55 in Jira: update issue QAA-77: jira API returned 400: {"priority":"The priority selected is invalid."}`,
		},
	}
}

func runJiraFinish(t *testing.T, asJSON bool, fn func() error) (stdout, stderr string, err error) {
	t.Helper()
	savedJSON := jsonOutput
	jsonOutput = asJSON
	t.Cleanup(func() { jsonOutput = savedJSON })
	stdout, stderr = captureStdio(t, func() { err = fn() })
	return stdout, stderr, err
}

func requireExitCode(t *testing.T, err error, want int) {
	t.Helper()
	if want == 0 {
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		return
	}
	code, ok := exitCodeFromError(err)
	if !ok || code != want {
		t.Fatalf("err = %v, want exit code %d", err, want)
	}
}

// TestFinishJiraSyncFailsWhenAnIssueWasDropped pins that `bd jira sync`
// does not report success when the engine dropped an issue (#8700).
func TestFinishJiraSyncFailsWhenAnIssueWasDropped(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		t.Run(fmt.Sprintf("dryRun=%v", dryRun), func(t *testing.T) {
			stdout, stderr, err := runJiraFinish(t, false, func() error {
				return finishJiraSync(droppedJiraSyncResult(), dryRun)
			})
			requireExitCode(t, err, 1)
			for _, banned := range []string{"Jira sync complete", "Dry run complete"} {
				if strings.Contains(stdout, banned) {
					t.Errorf("stdout reports success %q:\n%s", banned, stdout)
				}
			}
			if !strings.Contains(stdout, "Warnings:") || !strings.Contains(stdout, "wat-k55") {
				t.Errorf("stdout does not list the dropped issue:\n%s", stdout)
			}
			if !strings.Contains(stderr, "Error: Jira sync failed for 1 issue(s)") {
				t.Errorf("stderr = %q, want the sync failure", stderr)
			}
		})
	}
}

// TestJiraTargetedSyncFailsWhenAnIssueWasDropped pins the same for
// `bd jira push` and `bd jira pull`, documented as equivalent to
// `bd jira sync --push|--pull --issues`.
func TestJiraTargetedSyncFailsWhenAnIssueWasDropped(t *testing.T) {
	for _, op := range []string{"push", "pull"} {
		for _, dryRun := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/dryRun=%v", op, dryRun), func(t *testing.T) {
				_, stderr, err := runJiraFinish(t, false, func() error {
					return finishJiraTargetedSync(op, droppedJiraSyncResult(), dryRun)
				})
				requireExitCode(t, err, 1)
				want := fmt.Sprintf("Error: Jira %s failed for 1 issue(s)", op)
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr = %q, want %q", stderr, want)
				}
			})
		}
	}
}

// TestJiraSyncJSONFailsWhenAnIssueWasDropped pins that under --json the
// three Jira sync commands print one result with "success": false and exit 1
// when the engine dropped an issue.
func TestJiraSyncJSONFailsWhenAnIssueWasDropped(t *testing.T) {
	for _, tc := range []struct {
		op  string
		run func(*tracker.SyncResult) error
	}{
		{"sync", func(r *tracker.SyncResult) error { return finishJiraSync(r, false) }},
		{"push", func(r *tracker.SyncResult) error { return finishJiraTargetedSync("push", r, false) }},
		{"pull", func(r *tracker.SyncResult) error { return finishJiraTargetedSync("pull", r, false) }},
	} {
		t.Run(tc.op, func(t *testing.T) {
			stdout, stderr, err := runJiraFinish(t, true, func() error {
				return tc.run(droppedJiraSyncResult())
			})
			requireExitCode(t, err, 1)
			// The result document carries the error; a text Error: line
			// would be a second, unstructured report.
			if stderr != "" {
				t.Errorf("stderr = %q, want empty under --json", stderr)
			}
			var got struct {
				Success  bool     `json:"success"`
				Error    string   `json:"error"`
				Warnings []string `json:"warnings"`
				Stats    struct {
					Errors int `json:"errors"`
				} `json:"stats"`
			}
			dec := json.NewDecoder(strings.NewReader(stdout))
			if err := dec.Decode(&got); err != nil {
				t.Fatalf("stdout is not a JSON result: %v\n%s", err, stdout)
			}
			if dec.More() {
				t.Errorf("stdout holds more than one JSON document:\n%s", stdout)
			}
			if got.Success {
				t.Errorf("success = true, want false:\n%s", stdout)
			}
			if got.Error == "" {
				t.Errorf("error is empty:\n%s", stdout)
			}
			if got.Stats.Errors != 1 {
				t.Errorf("stats.errors = %d, want 1", got.Stats.Errors)
			}
			if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "wat-k55") {
				t.Errorf("warnings = %q, want the dropped wat-k55", got.Warnings)
			}
		})
	}
}

// TestFinishJiraSyncSucceedsWithoutErrors pins that a Jira sync, push or pull
// that dropped no issue keeps today's success output and exit code.
func TestFinishJiraSyncSucceedsWithoutErrors(t *testing.T) {
	clean := func() *tracker.SyncResult {
		return &tracker.SyncResult{Success: true, Stats: tracker.SyncStats{Pushed: 2}}
	}
	for _, tc := range []struct {
		name   string
		asJSON bool
		run    func(*tracker.SyncResult) error
		want   string
	}{
		{"sync", false, func(r *tracker.SyncResult) error { return finishJiraSync(r, false) }, "✓ Pushed 2 issues\n\n✓ Jira sync complete\n"},
		{"sync/dry-run", false, func(r *tracker.SyncResult) error { return finishJiraSync(r, true) }, "\n✓ Dry run complete (no changes made)\n"},
		{"push", false, func(r *tracker.SyncResult) error { return finishJiraTargetedSync("push", r, false) }, "✓ Pushed 2 issues\n"},
		{"pull/dry-run", false, func(r *tracker.SyncResult) error { return finishJiraTargetedSync("pull", r, true) }, "Dry run mode - no changes will be made\n✓ Pushed 2 issues\n\nRun without --dry-run to apply changes\n"},
		{"sync/json", true, func(r *tracker.SyncResult) error { return finishJiraSync(r, false) }, `"success": true`},
		{"push/json", true, func(r *tracker.SyncResult) error { return finishJiraTargetedSync("push", r, false) }, `"success": true`},
		{"pull/json", true, func(r *tracker.SyncResult) error { return finishJiraTargetedSync("pull", r, false) }, `"success": true`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, err := runJiraFinish(t, tc.asJSON, func() error { return tc.run(clean()) })
			requireExitCode(t, err, 0)
			if tc.asJSON {
				if !strings.Contains(stdout, tc.want) || strings.Contains(stdout, `"error"`) {
					t.Errorf("stdout = %q, want %s and no error", stdout, tc.want)
				}
			} else if stdout != tc.want {
				t.Errorf("stdout = %q, want %q", stdout, tc.want)
			}
			if stderr != "" {
				t.Errorf("stderr = %q, want empty", stderr)
			}
		})
	}
}
