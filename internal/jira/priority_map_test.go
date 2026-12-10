package jira

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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

const priorityRejectedBody = `{"errorMessages":[],"errors":{"priority":"The priority selected is invalid."}}`

// TestUpdateIssuePriorityRejectionNamesMapKey: a Jira 400 rejecting the
// priority on update names the sent name, the bd level, and the
// jira.priority_map.<n> key to set, and stops before any GET or transition
// (gastownhall/beads#8700).
func TestUpdateIssuePriorityRejectionNamesMapKey(t *testing.T) {
	var after []string
	rejected := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !rejected && r.Method == http.MethodPut && r.URL.Path == "/rest/api/3/issue/QAA-77" {
			rejected = true
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(priorityRejectedBody))
			return
		}
		after = append(after, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	tr := newTrackerWithServer(srv.URL, "3")
	tr.projectKeys = []string{"PROJ"} // the hint must use QAA from the key, not the primary project
	_, err := tr.UpdateIssue(context.Background(), "QAA-77", &types.Issue{Title: "t", Priority: 2, Status: types.StatusOpen})
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{
		`"Medium"`, "bd priority 2", "default name", "jira.priority_map.2", "QAA",
		"The priority selected is invalid.", "jira API returned 400",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err.Error(), want)
		}
	}
	if strings.Contains(err.Error(), "PROJ") {
		t.Errorf("error %q names the primary project, want the key's project QAA", err.Error())
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		t.Errorf("errors.As(*APIError) lost through the hint wrap: %v", err)
	}
	if !rejected {
		t.Error("PUT /rest/api/3/issue/QAA-77 was never sent")
	}
	if len(after) != 0 {
		t.Errorf("requests after the rejected PUT = %v, want none", after)
	}
}

// TestCreateIssuePriorityRejectionNamesMapKey: a configured mapping that the
// project still rejects names the mapped value, its config key, and the
// primary project.
func TestCreateIssuePriorityRejectionNamesMapKey(t *testing.T) {
	var sentPriority string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/rest/api/3/issue" {
			var payload struct {
				Fields struct {
					Priority map[string]string `json:"priority"`
				} `json:"fields"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			sentPriority = payload.Fields.Priority["name"]
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(priorityRejectedBody))
			return
		}
		t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	tr := newTrackerWithServer(srv.URL, "3")
	tr.projectKeys = []string{"QAA"}
	tr.priorityMap = map[string]string{"2": "P3 - Major"}
	_, err := tr.CreateIssue(context.Background(), &types.Issue{Title: "t", Priority: 2, Status: types.StatusOpen})
	if err == nil {
		t.Fatal("expected error")
	}
	if sentPriority != "P3 - Major" {
		t.Errorf("sent priority = %q, want %q", sentPriority, "P3 - Major")
	}
	for _, want := range []string{`"P3 - Major"`, "bd priority 2", "from jira.priority_map.2", "project QAA", "jira API returned 400"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err.Error(), want)
		}
	}
	if strings.Contains(err.Error(), "is not set") {
		t.Errorf("error %q claims the map key is unset", err.Error())
	}
}
