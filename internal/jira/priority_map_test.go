package jira

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

// TestNonPriorityFieldRejectionKeepsJiraError pins that a 400 rejecting a
// field other than priority keeps today's error text (no priority hint) while
// exposing the typed *APIError to callers (gastownhall/beads#8700).
func TestNonPriorityFieldRejectionKeepsJiraError(t *testing.T) {
	const body = `{"errorMessages":[],"errors":{"customfield_10042":"Field is required."}}`
	tests := []struct {
		name     string
		wantText string
		call     func(tr *Tracker) error
	}{
		{
			name:     "update",
			wantText: "update issue QAA-77: jira API returned 400: " + body,
			call: func(tr *Tracker) error {
				_, err := tr.UpdateIssue(context.Background(), "QAA-77", &types.Issue{Title: "t", Priority: 2, Status: types.StatusOpen})
				return err
			},
		},
		{
			name:     "create",
			wantText: "create issue: jira API returned 400: " + body,
			call: func(tr *Tracker) error {
				_, err := tr.CreateIssue(context.Background(), &types.Issue{Title: "t", Priority: 2, Status: types.StatusOpen})
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()

			tr := newTrackerWithServer(srv.URL, "3")
			tr.projectKeys = []string{"QAA"}
			err := tt.call(tr)
			if err == nil {
				t.Fatal("expected error")
			}
			if err.Error() != tt.wantText {
				t.Errorf("error text = %q, want %q", err.Error(), tt.wantText)
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("errors.As(*APIError) = false for %v", err)
			}
			if apiErr.StatusCode != http.StatusBadRequest {
				t.Errorf("StatusCode = %d, want 400", apiErr.StatusCode)
			}
			if got := apiErr.FieldErrors["customfield_10042"]; got != "Field is required." {
				t.Errorf("FieldErrors[customfield_10042] = %q, want %q", got, "Field is required.")
			}
			if apiErr.Error() != "jira API returned 400: "+body {
				t.Errorf("APIError.Error() = %q", apiErr.Error())
			}
		})
	}
}
