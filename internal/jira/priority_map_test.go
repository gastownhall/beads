package jira

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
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

// TestInitRejectsMalformedPriorityMapKeys: priority-map keys bd never looks
// up are refused at Init, before any Jira request, instead of being silently
// ignored; a partial 0-4 map still loads.
func TestInitRejectsMalformedPriorityMapKeys(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	newStore := func(extra map[string]string) *configStore {
		data := map[string]string{"jira.url": srv.URL, "jira.project": "QAA"}
		for k, v := range extra {
			data[k] = v
		}
		return &configStore{data: data}
	}

	for _, key := range []string{
		"jira.priority_map",
		"jira.priority_map.5",
		"jira.priority_map.-1",
		"jira.priority_map.P1",
		"jira.priority_map.QAA.2",
	} {
		t.Run(key, func(t *testing.T) {
			setupEndpointTrustWorkspace(t)
			t.Setenv("JIRA_API_TOKEN", "token123")
			t.Setenv("JIRA_URL", srv.URL)
			tr := &Tracker{}
			err := tr.Init(context.Background(), newStore(map[string]string{
				"jira.priority_map.2": "P3 - Major",
				key:                   "P1 - Blocker",
			}))
			if err == nil {
				t.Fatalf("Init accepted %s", key)
			}
			if !strings.Contains(err.Error(), key+" ") || !strings.Contains(err.Error(), "jira.priority_map.<0-4>") {
				t.Errorf("Init error %q should name %s and jira.priority_map.<0-4>", err.Error(), key)
			}
		})
	}

	t.Run("partial map loads", func(t *testing.T) {
		setupEndpointTrustWorkspace(t)
		t.Setenv("JIRA_API_TOKEN", "token123")
		t.Setenv("JIRA_URL", srv.URL)
		tr := &Tracker{}
		if err := tr.Init(context.Background(), newStore(map[string]string{
			"jira.priority_map.1": "P2 - Critical",
			"jira.priority_map":   "", // empty values are ignored, as before
		})); err != nil {
			t.Fatalf("Init error: %v", err)
		}
		if tr.priorityMap["1"] != "P2 - Critical" || len(tr.priorityMap) != 1 {
			t.Errorf("priorityMap = %#v", tr.priorityMap)
		}
	})

	if n := atomic.LoadInt32(&requests); n != 0 {
		t.Errorf("Jira server saw %d requests during Init, want 0", n)
	}
}

// TestPriorityMapSharedNamePullsLowestLevel: when several bd levels share one
// Jira name, a pull maps it back to the lowest (most severe) level, every time.
func TestPriorityMapSharedNamePullsLowestLevel(t *testing.T) {
	pm := map[string]string{"0": "High", "1": "High", "2": "Medium", "3": "Low", "4": "Low"}
	mapper := &jiraFieldMapper{priorityMap: pm}
	for i := 0; i < 200; i++ {
		if got := mapper.PriorityToBeads("High"); got != 0 {
			t.Fatalf("iteration %d: PriorityToBeads(High) = %d, want 0", i, got)
		}
		if got := mapper.PriorityToBeads("Low"); got != 3 {
			t.Fatalf("iteration %d: PriorityToBeads(Low) = %d, want 3", i, got)
		}
		if got := jiraPriorityToNumeric("High", pm); got != 0 {
			t.Fatalf("iteration %d: jiraPriorityToNumeric(High) = %d, want 0", i, got)
		}
		if got := jiraPriorityToNumeric("Low", pm); got != 3 {
			t.Fatalf("iteration %d: jiraPriorityToNumeric(Low) = %d, want 3", i, got)
		}
	}
}

// TestPriorityMapFivePriorityExampleRoundTrips pins the documented
// `bd jira --help` example for a P1-P5 scheme.
func TestPriorityMapFivePriorityExampleRoundTrips(t *testing.T) {
	names := []string{"P1 - Blocker", "P2 - Critical", "P3 - Major", "P4 - Minor", "P5 - Trivial"}
	pm := map[string]string{}
	for i, n := range names {
		pm[strconv.Itoa(i)] = n
	}
	mapper := &jiraFieldMapper{priorityMap: pm}
	if got := mapper.PriorityToTracker(2); got != "P3 - Major" {
		t.Errorf("PriorityToTracker(2) = %v, want P3 - Major", got)
	}
	for i, n := range names {
		if got := mapper.PriorityToBeads(n); got != i {
			t.Errorf("PriorityToBeads(%q) = %d, want %d", n, got, i)
		}
		if got := jiraPriorityToNumeric(n, pm); got != i {
			t.Errorf("jiraPriorityToNumeric(%q) = %d, want %d", n, got, i)
		}
	}
}
