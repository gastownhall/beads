package main

import (
	"encoding/json"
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

// jiraDroppedIssueWarning mirrors what the engine records when Jira rejects
// one update (#8700): the bead, the Jira issue and Jira's own error.
const jiraDroppedIssueWarning = `Failed to update wat-k55 in Jira: update issue QAA-77: jira API returned 400: {"priority":"The priority selected is invalid."}`

// newDroppedJiraSyncResult is a finished sync whose engine run returned no
// error but counted one dropped issue.
func newDroppedJiraSyncResult() *tracker.SyncResult {
	return &tracker.SyncResult{
		Success: true,
		Stats: tracker.SyncStats{
			Pushed: 2,
			Errors: 1,
		},
		Warnings: []string{jiraDroppedIssueWarning},
	}
}

// runFinishJiraSync runs finishJiraSync under captured stdio with the JSON
// mode the case asks for, restoring jsonOutput afterwards.
func runFinishJiraSync(t *testing.T, result *tracker.SyncResult, dryRun, asJSON bool) (stdout, stderr string, err error) {
	t.Helper()
	savedJSON := jsonOutput
	jsonOutput = asJSON
	t.Cleanup(func() { jsonOutput = savedJSON })

	stdout, stderr = captureStdio(t, func() {
		err = finishJiraSync(result, dryRun)
	})
	return stdout, stderr, err
}

func TestFinishJiraSyncFailsWhenAnIssueWasDropped(t *testing.T) {
	for _, tc := range []struct {
		name   string
		dryRun bool
		asJSON bool
	}{
		{name: "text"},
		{name: "dry-run text", dryRun: true},
		{name: "json", asJSON: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, err := runFinishJiraSync(t, newDroppedJiraSyncResult(), tc.dryRun, tc.asJSON)

			if code, exited := exitCodeFromError(err); !exited || code != 1 {
				t.Fatalf("finishJiraSync err = %v, want exit code 1", err)
			}
			if tc.asJSON {
				var doc tracker.SyncResult
				if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &doc); err != nil {
					t.Fatalf("stdout is not one JSON result: %v\n%s", err, stdout)
				}
				if doc.Success {
					t.Errorf("JSON result still reports success: %s", stdout)
				}
				if doc.Error == "" {
					t.Errorf("JSON result carries no error: %s", stdout)
				}
				if doc.Stats.Errors != 1 {
					t.Errorf("JSON stats.errors = %d, want 1", doc.Stats.Errors)
				}
				if len(doc.Warnings) != 1 || !strings.Contains(doc.Warnings[0], "wat-k55") {
					t.Errorf("JSON warnings = %v, want the dropped issue named", doc.Warnings)
				}
				if stderr != "" {
					t.Errorf("stderr = %q, want none: --json prints the result, then exits", stderr)
				}
				return
			}
			if strings.Contains(stdout, "Jira sync complete") || strings.Contains(stdout, "Dry run complete") {
				t.Errorf("stdout still reports success: %q", stdout)
			}
			if !strings.Contains(stdout, jiraDroppedIssueWarning) {
				t.Errorf("stdout no longer names the dropped issue: %q", stdout)
			}
			if !strings.Contains(stderr, "Jira sync failed for 1 issue(s)") {
				t.Errorf("stderr = %q, want the dropped-issue failure summary", stderr)
			}
		})
	}
}

func TestJiraTargetedSyncFailsWhenAnIssueWasDropped(t *testing.T) {
	for _, tc := range []struct {
		name    string
		op      string
		asJSON  bool
		stats   tracker.SyncStats
		wantErr string // empty: the run must succeed
		wantOut string
	}{
		{
			name:    "push text",
			op:      "push",
			stats:   tracker.SyncStats{Pushed: 1, Errors: 2},
			wantErr: "Jira push failed for 2 issue(s)",
			wantOut: "✓ Pushed 1 issues",
		},
		{
			name:    "pull text",
			op:      "pull",
			stats:   tracker.SyncStats{Pulled: 1, Created: 1, Errors: 1},
			wantErr: "Jira pull failed for 1 issue(s)",
			wantOut: "✓ Pulled 1 issues (1 created, 0 updated)",
		},
		{
			name:    "push json",
			op:      "push",
			asJSON:  true,
			stats:   tracker.SyncStats{Pushed: 1, Errors: 2},
			wantErr: "Jira push failed for 2 issue(s)",
		},
		{
			name:    "pull json",
			op:      "pull",
			asJSON:  true,
			stats:   tracker.SyncStats{Pulled: 1, Created: 1, Errors: 1},
			wantErr: "Jira pull failed for 1 issue(s)",
		},
		{
			name:    "push clean",
			op:      "push",
			stats:   tracker.SyncStats{Pushed: 1},
			wantOut: "✓ Pushed 1 issues",
		},
		{
			name:    "pull clean",
			op:      "pull",
			stats:   tracker.SyncStats{Pulled: 1, Created: 1},
			wantOut: "✓ Pulled 1 issues (1 created, 0 updated)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			savedJSON := jsonOutput
			jsonOutput = tc.asJSON
			t.Cleanup(func() { jsonOutput = savedJSON })

			result := &tracker.SyncResult{Success: true, Stats: tc.stats}
			var err error
			stdout, stderr := captureStdio(t, func() {
				err = finishJiraTargetedSync(tc.op, result, false)
			})

			if tc.asJSON {
				var doc tracker.SyncResult
				if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &doc); err != nil {
					t.Fatalf("stdout is not one JSON result: %v\n%s", err, stdout)
				}
				if code, exited := exitCodeFromError(err); !exited || code != 1 {
					t.Fatalf("finishJiraTargetedSync err = %v, want exit code 1", err)
				}
				if doc.Success || doc.Error != tc.wantErr || doc.Stats.Errors != tc.stats.Errors {
					t.Fatalf("JSON result = %+v, want success:false, error %q, stats.errors %d",
						doc, tc.wantErr, tc.stats.Errors)
				}
				if stderr != "" {
					t.Errorf("stderr = %q, want none: --json prints the result, then exits", stderr)
				}
				return
			}
			if !strings.Contains(stdout, tc.wantOut) {
				t.Errorf("stdout = %q, want %q", stdout, tc.wantOut)
			}
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("clean run err = %v, want nil (exit 0)", err)
				}
				if stderr != "" {
					t.Errorf("clean run stderr = %q, want none", stderr)
				}
				return
			}
			if code, exited := exitCodeFromError(err); !exited || code != 1 {
				t.Fatalf("finishJiraTargetedSync err = %v, want exit code 1", err)
			}
			if !strings.Contains(stderr, tc.wantErr) {
				t.Errorf("stderr = %q, want %q", stderr, tc.wantErr)
			}
		})
	}
}

func TestFinishJiraSyncSucceedsWithoutErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		dryRun bool
		asJSON bool
	}{
		{name: "text"},
		{name: "dry-run text", dryRun: true},
		{name: "json", asJSON: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := &tracker.SyncResult{
				Success: true,
				Stats:   tracker.SyncStats{Pulled: 2, Created: 1, Updated: 1, Pushed: 3},
			}
			stdout, stderr, err := runFinishJiraSync(t, result, tc.dryRun, tc.asJSON)
			if err != nil {
				t.Fatalf("err = %v, want nil (exit 0)", err)
			}
			if stderr != "" {
				t.Errorf("stderr = %q, want none", stderr)
			}
			if tc.asJSON {
				var doc tracker.SyncResult
				if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &doc); err != nil {
					t.Fatalf("stdout is not one JSON result: %v\n%s", err, stdout)
				}
				if !doc.Success || doc.Error != "" || doc.Stats.Errors != 0 {
					t.Fatalf("JSON result = %+v, want a clean success", doc)
				}
				return
			}
			if tc.dryRun {
				if strings.TrimSpace(stdout) != "✓ Dry run complete (no changes made)" {
					t.Errorf("dry-run stdout = %q, want only the dry-run line", stdout)
				}
				return
			}
			for _, want := range []string{
				"✓ Pulled 2 issues (1 created, 1 updated)",
				"✓ Pushed 3 issues",
				"✓ Jira sync complete",
			} {
				if !strings.Contains(stdout, want) {
					t.Errorf("stdout = %q, want %q", stdout, want)
				}
			}
		})
	}
}
