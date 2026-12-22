//go:build cgo && integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/linear"
	"github.com/steveyegge/beads/internal/storage/dolt"
	"github.com/steveyegge/beads/internal/tracker"
	"github.com/steveyegge/beads/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockLinearServer is a stateful mock that only stores what the Linear client
// actually sends — no fabricated fields. This keeps the round-trip test honest.
type mockLinearServer struct {
	mu       sync.Mutex
	issues   map[string]*linear.Issue // keyed by Linear UUID
	nextSeq  int
	teamID   string
	teamKey  string // e.g. "MOCK"
	states   []linear.State
	stateMap map[string]linear.State // state type → State
}

func newMockLinearServer(teamID, teamKey string) *mockLinearServer {
	states := []linear.State{
		{ID: "state-backlog", Name: "Backlog", Type: "backlog"},
		{ID: "state-unstarted", Name: "Todo", Type: "unstarted"},
		{ID: "state-started", Name: "In Progress", Type: "started"},
		{ID: "state-completed", Name: "Done", Type: "completed"},
		{ID: "state-canceled", Name: "Canceled", Type: "canceled"},
	}
	stateMap := make(map[string]linear.State, len(states))
	for _, s := range states {
		stateMap[s.Type] = s
	}
	return &mockLinearServer{
		issues:   make(map[string]*linear.Issue),
		teamID:   teamID,
		teamKey:  teamKey,
		states:   states,
		stateMap: stateMap,
	}
}

func (m *mockLinearServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req linear.GraphQLRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	var data interface{}
	var err error

	switch {
	case strings.Contains(req.Query, "issueCreate"):
		data, err = m.handleCreate(req)
	case strings.Contains(req.Query, "issueUpdate"):
		data, err = m.handleUpdate(req)
	case strings.Contains(req.Query, "issueBatchCreate"):
		data, err = m.handleBatchCreate(req)
	case strings.Contains(req.Query, "TeamLabels"):
		// Batch push builds a label cache first; the mock team has none.
		data = m.handleTeamLabels()
	case strings.Contains(req.Query, "TeamStates") || strings.Contains(req.Query, "team(id:") || (strings.Contains(req.Query, "team(") && strings.Contains(req.Query, "states")):
		data = m.handleTeamStates()
	case strings.Contains(req.Query, "issues"):
		data, err = m.handleFetchIssues(req)
	default:
		http.Error(w, fmt.Sprintf("unhandled query: %s", req.Query[:min(80, len(req.Query))]), http.StatusBadRequest)
		return
	}

	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	respBytes, _ := json.Marshal(data)
	resp := map[string]json.RawMessage{"data": respBytes}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (m *mockLinearServer) handleCreate(req linear.GraphQLRequest) (interface{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	vars := req.Variables
	inputRaw, ok := vars["input"]
	if !ok {
		return nil, fmt.Errorf("missing input")
	}
	input, ok := inputRaw.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("input is not a map")
	}

	return map[string]interface{}{
		"issueCreate": map[string]interface{}{
			"success": true,
			"issue":   m.createLocked(input),
		},
	}, nil
}

// handleBatchCreate serves issueBatchCreate, which batch push uses.
func (m *mockLinearServer) handleBatchCreate(req linear.GraphQLRequest) (interface{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	input, ok := req.Variables["input"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("missing input")
	}
	rawIssues, ok := input["issues"].([]interface{})
	if !ok {
		return nil, fmt.Errorf("input.issues is not a list")
	}
	created := make([]*linear.Issue, 0, len(rawIssues))
	for _, raw := range rawIssues {
		one, ok := raw.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("input.issues entry is not a map")
		}
		created = append(created, m.createLocked(one))
	}
	return map[string]interface{}{
		"issueBatchCreate": map[string]interface{}{
			"success": true,
			"issues":  created,
		},
	}, nil
}

// createLocked records one created issue; m.mu must be held.
func (m *mockLinearServer) createLocked(input map[string]interface{}) *linear.Issue {
	m.nextSeq++
	id := fmt.Sprintf("uuid-%d", m.nextSeq)
	identifier := fmt.Sprintf("%s-%d", m.teamKey, m.nextSeq)
	now := time.Now().UTC().Format(time.RFC3339)

	issue := &linear.Issue{
		ID:          id,
		Identifier:  identifier,
		Title:       strVal(input, "title"),
		Description: strVal(input, "description"),
		URL:         fmt.Sprintf("https://linear.app/mock/issue/%s", identifier),
		CreatedAt:   now,
		UpdatedAt:   now,
	}

	if p, ok := input["priority"]; ok {
		if pf, ok := p.(float64); ok {
			issue.Priority = int(pf)
		}
	}

	if stateID := strVal(input, "stateId"); stateID != "" {
		for _, s := range m.states {
			if s.ID == stateID {
				issue.State = &linear.State{ID: s.ID, Name: s.Name, Type: s.Type}
				break
			}
		}
	}

	m.issues[id] = issue
	return issue
}

func (m *mockLinearServer) handleUpdate(req linear.GraphQLRequest) (interface{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	vars := req.Variables
	id := ""
	if v, ok := vars["id"]; ok {
		id, _ = v.(string)
	}

	issue, exists := m.issues[id]
	if !exists {
		return nil, fmt.Errorf("issue %s not found", id)
	}

	inputRaw, ok := vars["input"]
	if !ok {
		return nil, fmt.Errorf("missing input")
	}
	input, ok := inputRaw.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("input is not a map")
	}

	if v := strVal(input, "title"); v != "" {
		issue.Title = v
	}
	if v := strVal(input, "description"); v != "" {
		issue.Description = v
	}
	if p, ok := input["priority"]; ok {
		if pf, ok := p.(float64); ok {
			issue.Priority = int(pf)
		}
	}
	if stateID := strVal(input, "stateId"); stateID != "" {
		for _, s := range m.states {
			if s.ID == stateID {
				issue.State = &linear.State{ID: s.ID, Name: s.Name, Type: s.Type}
				break
			}
		}
	}
	issue.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

	return map[string]interface{}{
		"issueUpdate": map[string]interface{}{
			"success": true,
			"issue":   issue,
		},
	}, nil
}

func (m *mockLinearServer) handleTeamStates() interface{} {
	return map[string]interface{}{
		"team": map[string]interface{}{
			"id": m.teamID,
			"states": map[string]interface{}{
				"nodes": m.states,
			},
		},
	}
}

func (m *mockLinearServer) handleTeamLabels() interface{} {
	return map[string]interface{}{
		"team": map[string]interface{}{
			"labels": map[string]interface{}{
				"nodes":    []interface{}{},
				"pageInfo": map[string]interface{}{"hasNextPage": false, "endCursor": ""},
			},
		},
	}
}

func (m *mockLinearServer) handleFetchIssues(req linear.GraphQLRequest) (interface{}, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Check for identifier filter (FetchIssueByIdentifier)
	vars := req.Variables
	if filterRaw, ok := vars["filter"]; ok {
		if filter, ok := filterRaw.(map[string]interface{}); ok {
			if idFilter, ok := filter["identifier"]; ok {
				if idMap, ok := idFilter.(map[string]interface{}); ok {
					if eqVal, ok := idMap["eq"]; ok {
						identifier, _ := eqVal.(string)
						for _, issue := range m.issues {
							if issue.Identifier == identifier {
								return map[string]interface{}{
									"issues": map[string]interface{}{
										"nodes":    []interface{}{issue},
										"pageInfo": map[string]interface{}{"hasNextPage": false, "endCursor": ""},
									},
								}, nil
							}
						}
						return map[string]interface{}{
							"issues": map[string]interface{}{
								"nodes":    []interface{}{},
								"pageInfo": map[string]interface{}{"hasNextPage": false, "endCursor": ""},
							},
						}, nil
					}
				}
			}
		}
	}

	// Return all issues
	nodes := make([]*linear.Issue, 0, len(m.issues))
	for _, issue := range m.issues {
		nodes = append(nodes, issue)
	}

	return map[string]interface{}{
		"issues": map[string]interface{}{
			"nodes":    nodes,
			"pageInfo": map[string]interface{}{"hasNextPage": false, "endCursor": ""},
		},
	}, nil
}

func (m *mockLinearServer) issueCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.issues)
}

func strVal(m map[string]interface{}, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// TestLinearRoundTripCoreFields tests push→pull fidelity for fields that the
// Linear integration currently supports: title, description, priority, status,
// and external_ref. See upstream #3187.
func TestLinearRoundTripCoreFields(t *testing.T) {

	ctx := context.Background()
	teamID := "test-team-uuid"

	// --- 1. Setup source DB ---
	// linear.api_key is a secret, read from config.yaml or LINEAR_API_KEY
	// and never from the database (config.IsYamlOnlyKey).
	t.Setenv("LINEAR_API_KEY", "test-api-key")
	// The endpoint trust gate needs a workspace to key the pin on and
	// isolated HOME/XDG to write it into.
	setupEndpointTrustWorkspaceForTest(t)
	sourceStore, cleanup := setupTestDB(t)
	defer cleanup()

	// Configure Linear settings in source store
	// Push refuses without an explicit linear.state_map (it no longer
	// guesses from defaults); map the mock team's states by name.
	for k, v := range map[string]string{
		"linear.team_id":               teamID,
		"issue_prefix":                 "bd",
		"linear.state_map.todo":        "open",
		"linear.state_map.in progress": "in_progress",
		"linear.state_map.done":        "closed",
	} {
		if err := sourceStore.SetConfig(ctx, k, v); err != nil {
			t.Fatalf("SetConfig(%s): %v", k, err)
		}
	}

	// Start mock server
	mock := newMockLinearServer(teamID, "MOCK")
	server := httptest.NewServer(mock)
	defer server.Close()
	// The store-config linear.api_endpoint is shared configuration; a
	// private source must confirm the endpoint before the key goes out.
	t.Setenv("LINEAR_API_ENDPOINT", server.URL)

	if err := sourceStore.SetConfig(ctx, "linear.api_endpoint", server.URL); err != nil {
		t.Fatalf("SetConfig(endpoint): %v", err)
	}

	// --- 2. Seed source DB with varied issues ---
	type seedIssue struct {
		title       string
		description string
		priority    int
		status      types.Status
	}
	seeds := []seedIssue{
		{"Critical security fix", "Fix the auth bypass vulnerability", 0, types.StatusOpen},
		{"Add search feature", "Implement full-text search for issues", 1, types.StatusInProgress},
		{"Update dependencies", "Routine dep update for Q2", 3, types.StatusClosed},
	}

	sourceIssueIDs := make([]string, 0, len(seeds))
	for i, s := range seeds {
		issue := &types.Issue{
			ID:          fmt.Sprintf("bd-rt-%d", i),
			Title:       s.title,
			Description: s.description,
			Priority:    s.priority,
			Status:      s.status,
			IssueType:   types.TypeTask,
		}
		if s.status == types.StatusClosed {
			now := time.Now()
			issue.ClosedAt = &now
		}
		if err := sourceStore.CreateIssue(ctx, issue, "test-actor"); err != nil {
			t.Fatalf("CreateIssue(%s): %v", issue.ID, err)
		}
		sourceIssueIDs = append(sourceIssueIDs, issue.ID)
	}

	// --- 3. Push to mock Linear ---
	lt := &linear.Tracker{}
	lt.SetTeamIDs([]string{teamID})
	if err := lt.Init(ctx, sourceStore); err != nil {
		t.Fatalf("Tracker.Init: %v", err)
	}

	pushEngine := tracker.NewEngine(lt, sourceStore, "test-actor")
	pushEngine.PushHooks = buildLinearPushHooksForTest(ctx, lt)

	pushResult, err := pushEngine.Sync(ctx, tracker.SyncOptions{Push: true})
	if err != nil {
		t.Fatalf("Push sync failed: %v", err)
	}
	if pushResult.Stats.Created != len(seeds) {
		t.Fatalf("expected %d pushed, got created=%d", len(seeds), pushResult.Stats.Created)
	}

	// Verify external refs were written
	for _, id := range sourceIssueIDs {
		issue, err := sourceStore.GetIssue(ctx, id)
		if err != nil {
			t.Fatalf("GetIssue(%s) after push: %v", id, err)
		}
		if issue.ExternalRef == nil || *issue.ExternalRef == "" {
			t.Errorf("issue %s: expected external_ref after push, got nil", id)
		}
	}

	// Verify mock server received all issues
	if got := mock.issueCount(); got != len(seeds) {
		t.Fatalf("mock server has %d issues, want %d", got, len(seeds))
	}

	// --- 4. Setup target DB (fresh) ---
	targetStore, cleanup2 := setupTestDB(t)
	defer cleanup2()

	for k, v := range map[string]string{
		"linear.team_id":      teamID,
		"linear.api_endpoint": server.URL,
		"issue_prefix":        "bd",
	} {
		if err := targetStore.SetConfig(ctx, k, v); err != nil {
			t.Fatalf("SetConfig(%s) target: %v", k, err)
		}
	}

	// --- 5. Pull from mock Linear into fresh DB ---
	lt2 := &linear.Tracker{}
	lt2.SetTeamIDs([]string{teamID})
	if err := lt2.Init(ctx, targetStore); err != nil {
		t.Fatalf("Tracker.Init (target): %v", err)
	}

	pullEngine := tracker.NewEngine(lt2, targetStore, "test-actor")
	pullEngine.PullHooks = buildLinearPullHooksForTest(ctx, targetStore)

	pullResult, err := pullEngine.Sync(ctx, tracker.SyncOptions{Pull: true})
	if err != nil {
		t.Fatalf("Pull sync failed: %v", err)
	}
	if pullResult.Stats.Created != len(seeds) {
		t.Fatalf("expected %d pulled/created, got created=%d", len(seeds), pullResult.Stats.Created)
	}

	// --- 6. Assert fidelity ---
	// Build a map of pulled issues keyed by external_ref
	pulledIssues, err := targetStore.SearchIssues(ctx, "", types.IssueFilter{})
	if err != nil {
		t.Fatalf("SearchIssues on target: %v", err)
	}
	if len(pulledIssues) != len(seeds) {
		t.Fatalf("target has %d issues, want %d", len(pulledIssues), len(seeds))
	}

	pulledByRef := make(map[string]*types.Issue)
	for _, issue := range pulledIssues {
		if issue.ExternalRef != nil && *issue.ExternalRef != "" {
			pulledByRef[*issue.ExternalRef] = issue
		}
	}

	// For each source issue, find the corresponding pulled issue and compare
	for i, id := range sourceIssueIDs {
		source, err := sourceStore.GetIssue(ctx, id)
		if err != nil {
			t.Fatalf("GetIssue(%s) from source: %v", id, err)
		}
		if source.ExternalRef == nil {
			t.Fatalf("source issue %s has no external_ref", id)
		}

		pulled, ok := pulledByRef[*source.ExternalRef]
		if !ok {
			t.Fatalf("seed[%d] %s: no pulled issue with external_ref %s", i, id, *source.ExternalRef)
		}

		t.Run(fmt.Sprintf("seed_%d_%s", i, source.Title), func(t *testing.T) {
			// Title
			if pulled.Title != source.Title {
				t.Errorf("title: got %q, want %q", pulled.Title, source.Title)
			}

			// Priority round-trip (beads→linear→beads)
			if pulled.Priority != source.Priority {
				t.Errorf("priority: got %d, want %d", pulled.Priority, source.Priority)
			}

			// Status round-trip
			// Note: StatusOpen→unstarted→open, StatusInProgress→started→in_progress,
			// StatusClosed→completed→closed
			if pulled.Status != source.Status {
				t.Errorf("status: got %q, want %q", pulled.Status, source.Status)
			}

			// External ref preserved
			if pulled.ExternalRef == nil || *pulled.ExternalRef != *source.ExternalRef {
				pulledRef := "<nil>"
				if pulled.ExternalRef != nil {
					pulledRef = *pulled.ExternalRef
				}
				t.Errorf("external_ref: got %q, want %q", pulledRef, *source.ExternalRef)
			}
		})
	}
}

func TestLinearPullMilestonesCreatesEpicHierarchy(t *testing.T) {

	ctx := context.Background()
	teamID := "test-team-uuid"

	// linear.api_key is a secret, read from config.yaml or LINEAR_API_KEY
	// and never from the database (config.IsYamlOnlyKey).
	t.Setenv("LINEAR_API_KEY", "test-api-key")
	// The endpoint trust gate needs a workspace to key the pin on and
	// isolated HOME/XDG to write it into.
	setupEndpointTrustWorkspaceForTest(t)
	targetStore, cleanup := setupTestDB(t)
	defer cleanup()

	mock := newMockLinearServer(teamID, "MOCK")
	server := httptest.NewServer(mock)
	defer server.Close()
	// The store-config linear.api_endpoint is shared configuration; a
	// private source must confirm the endpoint before the key goes out.
	t.Setenv("LINEAR_API_ENDPOINT", server.URL)

	for k, v := range map[string]string{
		"linear.team_id":      teamID,
		"linear.api_endpoint": server.URL,
		"issue_prefix":        "bd",
	} {
		if err := targetStore.SetConfig(ctx, k, v); err != nil {
			t.Fatalf("SetConfig(%s): %v", k, err)
		}
	}

	milestone := &linear.ProjectMilestone{
		ID:          "milestone-1",
		Name:        "M7: Team-Ready",
		Description: "Everything the team needs before handoff.",
		Progress:    60.61,
		TargetDate:  "2026-05-12",
	}
	now := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)

	mock.mu.Lock()
	mock.issues["uuid-1"] = &linear.Issue{
		ID:               "uuid-1",
		Identifier:       "MOCK-1",
		Title:            "Build checklist",
		Description:      "Create the readiness checklist.",
		URL:              "https://linear.app/mock/issue/MOCK-1",
		Priority:         2,
		State:            &linear.State{ID: "state-started", Name: "In Progress", Type: "started"},
		ProjectMilestone: milestone,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	mock.issues["uuid-2"] = &linear.Issue{
		ID:               "uuid-2",
		Identifier:       "MOCK-2",
		Title:            "Write docs",
		Description:      "Document the handoff process.",
		URL:              "https://linear.app/mock/issue/MOCK-2",
		Priority:         3,
		State:            &linear.State{ID: "state-unstarted", Name: "Todo", Type: "unstarted"},
		ProjectMilestone: milestone,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	mock.mu.Unlock()

	lt := &linear.Tracker{}
	lt.SetTeamIDs([]string{teamID})
	if err := lt.Init(ctx, targetStore); err != nil {
		t.Fatalf("Tracker.Init: %v", err)
	}

	pullEngine := tracker.NewEngine(lt, targetStore, "test-actor")
	pullEngine.PullHooks = buildLinearPullHooksForStore(ctx, targetStore, linearPullHookOptions{
		Milestones: true,
		Actor:      "test-actor",
	})

	pullResult, err := pullEngine.Sync(ctx, tracker.SyncOptions{Pull: true})
	if err != nil {
		t.Fatalf("Pull sync failed: %v", err)
	}
	if pullResult.Stats.Created != 2 {
		t.Fatalf("expected 2 Linear issues pulled, got created=%d", pullResult.Stats.Created)
	}

	epicRef := linearMilestoneExternalRef("milestone-1")
	epic, err := targetStore.GetIssueByExternalRef(ctx, epicRef)
	if err != nil {
		t.Fatalf("GetIssueByExternalRef(%s): %v", epicRef, err)
	}
	if epic.Title != milestone.Name {
		t.Errorf("epic title = %q, want %q", epic.Title, milestone.Name)
	}
	if epic.Description != milestone.Description {
		t.Errorf("epic description = %q, want %q", epic.Description, milestone.Description)
	}
	if epic.IssueType != types.TypeEpic {
		t.Errorf("epic type = %q, want %q", epic.IssueType, types.TypeEpic)
	}

	all, err := targetStore.SearchIssues(ctx, "", types.IssueFilter{})
	if err != nil {
		t.Fatalf("SearchIssues: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("expected 3 local issues (1 epic + 2 tasks), got %d", len(all))
	}

	for _, ref := range []string{
		"https://linear.app/mock/issue/MOCK-1",
		"https://linear.app/mock/issue/MOCK-2",
	} {
		issue, err := targetStore.GetIssueByExternalRef(ctx, ref)
		if err != nil {
			t.Fatalf("GetIssueByExternalRef(%s): %v", ref, err)
		}
		deps, err := targetStore.GetDependenciesWithMetadata(ctx, issue.ID)
		if err != nil {
			t.Fatalf("GetDependenciesWithMetadata(%s): %v", issue.ID, err)
		}
		foundParent := false
		for _, dep := range deps {
			if dep.ID == epic.ID && dep.DependencyType == types.DepParentChild {
				foundParent = true
				break
			}
		}
		if !foundParent {
			t.Errorf("issue %s is not parented to milestone epic %s", issue.ID, epic.ID)
		}
	}

	pushHooks := buildLinearPushHooksForTest(ctx, lt)
	if !pushHooks.ShouldPush(&types.Issue{
		Title:       "normal",
		Status:      types.StatusOpen,
		Priority:    2,
		IssueType:   types.TypeTask,
		ExternalRef: strPtr(""),
	}) {
		t.Fatal("expected normal issue to be pushable")
	}
	if pushHooks.ShouldPush(epic) {
		t.Fatal("milestone epic should be excluded from Linear push")
	}
}

// TestLinearCLIPullReconcilesMilestoneParents drives the milestone-parent
// reconciliation end to end through the bd CLI over embedded Dolt: a move, a
// dry run that changes nothing, a failed swap (the child already has a related
// edge to the new milestone epic) that keeps the old parent but still pulls the
// new title, the selective pull the warning names, and an unassignment. A
// hand-added non-milestone parent survives every step. Contributed with PR
// #8792.
func TestLinearCLIPullReconcilesMilestoneParents(t *testing.T) {
	const teamID = "12345678-1234-1234-1234-123456789abc"
	const issueRef = "https://linear.app/mock/issue/MOCK-1"

	mock := newMockLinearServer(teamID, "MOCK")
	server := httptest.NewServer(mock)
	defer server.Close()
	dir, home := t.TempDir(), t.TempDir()
	env := append(bdEnv(home),
		"XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"BEADS_DIR="+filepath.Join(dir, ".beads"),
		"BEADS_CEILING_DIRECTORIES="+filepath.Dir(dir),
		"BD_DOLT_MODE=embedded",
		"LINEAR_API_KEY=test-api-key",
		"LINEAR_API_ENDPOINT="+server.URL,
		"LINEAR_OAUTH_CLIENT_ID=", "LINEAR_OAUTH_CLIENT_SECRET=", "LINEAR_TEAM_IDS=",
		"LINEAR_TEAM_ID="+teamID,
	)
	bin := buildEmbeddedBD(t)
	run := func(args ...string) string {
		t.Helper()
		stdout, stderr, err := runBDExecSeparated(t, bin, dir, env, args...)
		require.NoError(t, err, "bd %v\n%s\n%s", args, stdout, stderr)
		return stdout
	}
	run("init", "--prefix", "test", "--quiet", "--skip-hooks", "--skip-agents", "--non-interactive")
	run("config", "set", "linear.api_endpoint", server.URL)
	require.Contains(t, run("config", "get", "linear.api_endpoint"), server.URL)

	title := "Build checklist"
	setMilestone := func(milestone *linear.ProjectMilestone) {
		t.Helper()
		updated := time.Now().UTC().Format(time.RFC3339Nano)
		mock.mu.Lock()
		mock.issues["uuid-1"] = &linear.Issue{
			ID: "uuid-1", Identifier: "MOCK-1", Title: title, URL: issueRef,
			Priority: 2, State: &linear.State{ID: "state-started", Name: "In Progress", Type: "started"},
			CreatedAt: updated, UpdatedAt: updated, ProjectMilestone: milestone,
		}
		mock.mu.Unlock()
	}
	issueID := func(ref string) string {
		t.Helper()
		var issues []types.Issue
		require.NoError(t, json.Unmarshal([]byte(run("list", "--json")), &issues))
		for _, issue := range issues {
			if issue.ExternalRef != nil && *issue.ExternalRef == ref {
				return issue.ID
			}
		}
		t.Fatalf("issue with ref %s not found", ref)
		return ""
	}
	parents := func(child string) []string {
		t.Helper()
		var issues []types.Issue
		require.NoError(t, json.Unmarshal([]byte(run("dep", "list", child, "--type", "parent-child", "--json")), &issues))
		var titles []string
		for _, issue := range issues {
			titles = append(titles, issue.Title)
		}
		return titles
	}

	first := &linear.ProjectMilestone{ID: "milestone-1", Name: "Milestone one"}
	second := &linear.ProjectMilestone{ID: "milestone-2", Name: "Milestone two"}
	setMilestone(first)
	run("linear", "sync", "--pull", "--milestones")
	child := issueID(issueRef)
	require.ElementsMatch(t, []string{first.Name}, parents(child))

	const localRef = "local:parent"
	run("create", "Local parent", "--type", "epic", "--external-ref", localRef)
	run("dep", "add", child, issueID(localRef), "--type", "parent-child")
	secondRef := linearMilestoneExternalRef(second.ID)
	run("create", second.Name, "--type", "epic", "--external-ref", secondRef)
	secondID := issueID(secondRef)
	run("dep", "add", child, secondID, "--type", "related")

	// The tracker stores its end-of-sync cursor at the next whole second.
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
	title = "Build checklist v2"
	setMilestone(second)
	run("linear", "sync", "--pull", "--milestones", "--dry-run")
	require.ElementsMatch(t, []string{first.Name, "Local parent"}, parents(child))
	_, stderr, err := runBDExecSeparated(t, bin, dir, env, "linear", "sync", "--pull", "--milestones")
	require.NoError(t, err, "one issue's failed replacement must not fail the pull\n%s", stderr)
	require.Contains(t, stderr, child)
	require.Contains(t, stderr, "bd linear sync --pull --milestones --issues "+child)
	require.Contains(t, stderr, "related")
	require.ElementsMatch(t, []string{first.Name, "Local parent"}, parents(child), "a failed replacement must retain the previous parent")
	var listed []types.Issue
	require.NoError(t, json.Unmarshal([]byte(run("list", "--json")), &listed))
	pulledTitle := ""
	for _, issue := range listed {
		if issue.ID == child {
			pulledTitle = issue.Title
		}
	}
	require.Equal(t, title, pulledTitle, "a failed replacement must not drop the issue's other pulled changes")

	run("dep", "remove", child, secondID)
	run("linear", "sync", "--pull", "--milestones", "--issues", child)
	assert.ElementsMatch(t, []string{second.Name, "Local parent"}, parents(child), "a selective pull should replace only the milestone parent")

	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
	setMilestone(nil)
	run("linear", "sync", "--pull", "--milestones")
	assert.ElementsMatch(t, []string{"Local parent"}, parents(child), "explicitly unassigning should remove only the milestone parent")
}

// TestLinearRoundTripRelationships is a spec test documenting that parent-child
// hierarchy, blocking dependencies, and issue type do not survive a push→pull
// round-trip because the Linear push path does not yet send these fields.
// When those features are implemented, remove the Skip and this test becomes
// a regression gate. See upstream #3187.
func TestLinearRoundTripRelationships(t *testing.T) {
	t.Skip("push does not yet support parent/relations/type — see upstream #3187")

	// When enabled, this test should:
	// 1. Create an epic + child tasks + blocking dep
	// 2. Push to mock Linear
	// 3. Verify mock received parent and relation fields
	// 4. Pull into fresh DB
	// 5. Assert:
	//    - Epic exists with IssueType=epic
	//    - Child tasks have parent-child dep to epic
	//    - Blocking dep preserved
	//    - Issue types preserved via label round-trip
}

// buildLinearPushHooksForTest mirrors buildLinearPushHooks from linear.go
// but works with an explicit store instead of the global.
func buildLinearPushHooksForTest(ctx context.Context, lt *linear.Tracker) *tracker.PushHooks {
	return &tracker.PushHooks{
		FormatDescription: func(issue *types.Issue) string {
			return linear.BuildLinearDescription(issue)
		},
		ContentEqual: func(local *types.Issue, remote *tracker.TrackerIssue) bool {
			localComparable := linear.NormalizeIssueForLinearHash(local)
			remoteConv := lt.FieldMapper().IssueToBeads(remote)
			if remoteConv == nil || remoteConv.Issue == nil {
				return false
			}
			return localComparable.ComputeContentHash() == remoteConv.Issue.ComputeContentHash()
		},
		BuildStateCache: func(ctx context.Context) (interface{}, error) {
			return linear.BuildStateCacheFromTracker(ctx, lt)
		},
		ResolveState: func(cache interface{}, status types.Status) (string, bool) {
			sc, ok := cache.(*linear.StateCache)
			if !ok || sc == nil {
				return "", false
			}
			id := sc.FindStateForBeadsStatus(status)
			return id, id != ""
		},
		ShouldPush: func(issue *types.Issue) bool {
			return !isLinearMilestoneIssue(issue)
		},
	}
}

// buildLinearPullHooksForTest mirrors buildLinearPullHooks from linear.go
// but works with an explicit store.
func buildLinearPullHooksForTest(ctx context.Context, store interface {
	SearchIssues(ctx context.Context, query string, filter types.IssueFilter) ([]*types.Issue, error)
}) *tracker.PullHooks {
	hooks := &tracker.PullHooks{}

	existingIssues, err := store.SearchIssues(ctx, "", types.IssueFilter{})
	usedIDs := make(map[string]bool)
	if err == nil {
		for _, issue := range existingIssues {
			if issue.ID != "" {
				usedIDs[issue.ID] = true
			}
		}
	}

	hooks.GenerateID = func(_ context.Context, issue *types.Issue) error {
		ids := []*types.Issue{issue}
		idOpts := linear.IDGenerationOptions{
			BaseLength: 6,
			MaxLength:  8,
			UsedIDs:    usedIDs,
		}
		if err := linear.GenerateIssueIDs(ids, "bd", "linear-import", idOpts); err != nil {
			return err
		}
		usedIDs[issue.ID] = true
		return nil
	}

	return hooks
}

// linearMilestoneHarness drives --milestones pulls against a mock Linear team
// and a real local store, for the milestone-parent reconciliation tests
// (bd-rfjghy).
type linearMilestoneHarness struct {
	t     *testing.T
	ctx   context.Context
	store *dolt.DoltStore
	mock  *mockLinearServer
	lt    *linear.Tracker
	clock time.Time
}

var (
	testMilestoneM1 = &linear.ProjectMilestone{ID: "milestone-1", Name: "M1"}
	testMilestoneM2 = &linear.ProjectMilestone{ID: "milestone-2", Name: "M2"}
)

func newLinearMilestoneHarness(t *testing.T) *linearMilestoneHarness {
	t.Helper()
	ctx := context.Background()
	teamID := "test-team-uuid"
	t.Setenv("LINEAR_API_KEY", "test-api-key")
	setupEndpointTrustWorkspaceForTest(t)
	targetStore, cleanup := setupTestDB(t)
	t.Cleanup(cleanup)

	mock := newMockLinearServer(teamID, "MOCK")
	server := httptest.NewServer(mock)
	t.Cleanup(server.Close)
	t.Setenv("LINEAR_API_ENDPOINT", server.URL)
	for k, v := range map[string]string{
		"linear.team_id":      teamID,
		"linear.api_endpoint": server.URL,
		"issue_prefix":        "bd",
	} {
		if err := targetStore.SetConfig(ctx, k, v); err != nil {
			t.Fatalf("SetConfig(%s): %v", k, err)
		}
	}
	lt := &linear.Tracker{}
	lt.SetTeamIDs([]string{teamID})
	if err := lt.Init(ctx, targetStore); err != nil {
		t.Fatalf("Tracker.Init: %v", err)
	}
	return &linearMilestoneHarness{t: t, ctx: ctx, store: targetStore, mock: mock, lt: lt}
}

func linearMilestoneTestRef(n int) string {
	return fmt.Sprintf("https://linear.app/mock/issue/MOCK-%d", n)
}

// setIssue writes MOCK-n into the mock stamped now, after the previous pull's
// last_sync (which the engine records at the next whole second) and strictly
// later than any earlier call, so the next pull applies the row instead of
// skipping it as an overlap-window echo.
func (h *linearMilestoneHarness) setIssue(n int, ms *linear.ProjectMilestone, title string) {
	h.t.Helper()
	if raw, err := h.store.GetLocalMetadata(h.ctx, "linear.last_sync"); err != nil {
		h.t.Fatalf("read linear.last_sync: %v", err)
	} else if raw != "" {
		lastSync, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			h.t.Fatalf("parse linear.last_sync %q: %v", raw, err)
		}
		if wait := time.Until(lastSync); wait >= 0 {
			time.Sleep(wait + 10*time.Millisecond)
		}
	}
	if now := time.Now().UTC(); now.After(h.clock) {
		h.clock = now
	} else {
		h.clock = h.clock.Add(time.Millisecond)
	}
	h.mock.mu.Lock()
	defer h.mock.mu.Unlock()
	h.mock.issues[fmt.Sprintf("uuid-%d", n)] = &linear.Issue{
		ID: fmt.Sprintf("uuid-%d", n), Identifier: fmt.Sprintf("MOCK-%d", n), Title: title, URL: linearMilestoneTestRef(n), Priority: 2,
		State:            &linear.State{ID: "state-started", Name: "In Progress", Type: "started"},
		ProjectMilestone: ms,
		CreatedAt:        h.clock.Add(-time.Hour).Format(time.RFC3339Nano),
		UpdatedAt:        h.clock.Format(time.RFC3339Nano),
	}
}

// pull runs one engine pull with the Linear pull hooks, collecting hook
// warnings the way runLinearSync does (stderr, here a buffer, and
// result.Warnings), and returns the result and the stderr text.
func (h *linearMilestoneHarness) pull(syncOpts tracker.SyncOptions, hookOpts linearPullHookOptions) (*tracker.SyncResult, string) {
	h.t.Helper()
	var stderr bytes.Buffer
	warnings := newLinearPullWarnings(&stderr)
	hookOpts.Actor = "test-actor"
	hookOpts.Warn = warnings.warn
	eng := tracker.NewEngine(h.lt, h.store, "test-actor")
	eng.OnWarning = func(msg string) { fmt.Fprintf(&stderr, "Warning: %s\n", msg) }
	eng.PullHooks = buildLinearPullHooksForStore(h.ctx, h.store, hookOpts)
	syncOpts.Pull = true
	result, err := eng.Sync(h.ctx, syncOpts)
	if err != nil {
		h.t.Fatalf("pull: %v", err)
	}
	warnings.appendTo(result)
	return result, stderr.String()
}

func (h *linearMilestoneHarness) milestonePull() *tracker.SyncResult {
	h.t.Helper()
	result, _ := h.pull(tracker.SyncOptions{}, linearPullHookOptions{Milestones: true})
	return result
}

func (h *linearMilestoneHarness) issue(ref string) *types.Issue {
	h.t.Helper()
	issue, err := h.store.GetIssueByExternalRef(h.ctx, ref)
	if err != nil {
		h.t.Fatalf("GetIssueByExternalRef(%s): %v", ref, err)
	}
	return issue
}

func (h *linearMilestoneHarness) beadID(n int) string { return h.issue(linearMilestoneTestRef(n)).ID }

func (h *linearMilestoneHarness) epicID(ms *linear.ProjectMilestone) string {
	return h.issue(linearMilestoneExternalRef(ms.ID)).ID
}

// edges returns the sorted "target:type" outgoing edges of id.
func (h *linearMilestoneHarness) edges(id string) []string {
	h.t.Helper()
	deps, err := h.store.GetDependenciesWithMetadata(h.ctx, id)
	if err != nil {
		h.t.Fatalf("GetDependenciesWithMetadata(%s): %v", id, err)
	}
	out := make([]string, 0, len(deps))
	for _, dep := range deps {
		out = append(out, dep.ID+":"+string(dep.DependencyType))
	}
	sort.Strings(out)
	return out
}

func (h *linearMilestoneHarness) expectEdges(step, id string, want ...string) {
	h.t.Helper()
	want = append([]string{}, want...)
	sort.Strings(want)
	if got := h.edges(id); !reflect.DeepEqual(got, want) {
		h.t.Fatalf("%s: edges of %s = %v, want %v", step, id, got, want)
	}
}

func (h *linearMilestoneHarness) addEdge(from, to string, typ types.DependencyType) {
	h.t.Helper()
	if err := h.store.AddDependency(h.ctx, &types.Dependency{IssueID: from, DependsOnID: to, Type: typ}, "test-actor"); err != nil {
		h.t.Fatalf("AddDependency(%s -> %s %s): %v", from, to, typ, err)
	}
}

func pc(id string) string { return id + ":" + string(types.DepParentChild) }

// TestLinearPullMilestonesMoveReplacesParent: AC-1. A --milestones pull of an
// issue Linear moved from M1 to M2 leaves M2's epic as its only milestone
// parent.
func TestLinearPullMilestonesMoveReplacesParent(t *testing.T) {
	h := newLinearMilestoneHarness(t)
	h.setIssue(1, testMilestoneM1, "one")
	h.setIssue(2, testMilestoneM2, "two")
	h.milestonePull()
	e1, e2, child := h.epicID(testMilestoneM1), h.epicID(testMilestoneM2), h.beadID(1)
	h.expectEdges("first pull", child, pc(e1))

	h.setIssue(1, testMilestoneM2, "one")
	if result := h.milestonePull(); !result.Success {
		t.Fatalf("move pull result = %+v", result)
	}
	h.expectEdges("after move", child, pc(e2))
}

// TestLinearPullMilestonesClearRemovesParent: AC-2. A --milestones pull of an
// issue Linear took out of its milestone removes the milestone parent and
// keeps the epic.
func TestLinearPullMilestonesClearRemovesParent(t *testing.T) {
	h := newLinearMilestoneHarness(t)
	h.setIssue(1, testMilestoneM1, "one")
	h.milestonePull()
	e1, child := h.epicID(testMilestoneM1), h.beadID(1)
	h.expectEdges("first pull", child, pc(e1))

	h.setIssue(1, nil, "one")
	if result := h.milestonePull(); !result.Success {
		t.Fatalf("clear pull result = %+v", result)
	}
	h.expectEdges("after clear", child)
	if got := h.epicID(testMilestoneM1); got != e1 {
		t.Fatalf("milestone epic %s replaced by %s", e1, got)
	}
}

// TestLinearPullMilestonesReconcilesMovedAndRemovedParent: after an issue moves
// to a different Linear milestone (or loses its milestone), a --milestones pull
// must leave exactly the current milestone epic as its parent (bd-rfjghy).
//
// Adopted from the triage repro. Its mock timestamps are stamped by the
// harness (now, strictly increasing): a row stamped hours before the previous
// pull's last_sync is skipped as an overlap-window echo, so the repro's
// original past timestamps never reached the hook at all.
func TestLinearPullMilestonesReconcilesMovedAndRemovedParent(t *testing.T) {
	h := newLinearMilestoneHarness(t)
	ref := linearMilestoneTestRef(1)
	milestoneParents := func() []string {
		t.Helper()
		deps, err := h.store.GetDependenciesWithMetadata(h.ctx, h.issue(ref).ID)
		if err != nil {
			t.Fatalf("deps: %v", err)
		}
		var out []string
		for _, d := range deps {
			if d.DependencyType == types.DepParentChild && d.ExternalRef != nil && isLinearMilestoneExternalRef(*d.ExternalRef) {
				out = append(out, *d.ExternalRef)
			}
		}
		return out
	}

	h.setIssue(1, testMilestoneM1, "v1")
	h.milestonePull()
	if got := milestoneParents(); len(got) != 1 || got[0] != linearMilestoneExternalRef("milestone-1") {
		t.Fatalf("after first pull milestone parents = %v, want [milestone-1]", got)
	}

	h.setIssue(1, testMilestoneM2, "v2")
	h.milestonePull()
	if got := milestoneParents(); len(got) != 1 || got[0] != linearMilestoneExternalRef("milestone-2") {
		t.Errorf("after move milestone parents = %v, want only [milestone-2]", got)
	}

	h.setIssue(1, nil, "v3")
	h.milestonePull()
	if got := milestoneParents(); len(got) != 0 {
		t.Errorf("after unassignment milestone parents = %v, want none", got)
	}
	if got := h.issue(ref).Title; got != "v3" {
		t.Errorf("title = %q, want v3: the pull did not apply the row", got)
	}
}

// TestLinearPullMilestonesUnchangedKeepsDependencyRows: AC-3. A pull of an
// issue whose milestone did not change leaves every dependency row as it was
// (no remove-and-re-add: created_at/created_by/metadata are unchanged).
func TestLinearPullMilestonesUnchangedKeepsDependencyRows(t *testing.T) {
	h := newLinearMilestoneHarness(t)
	h.setIssue(1, testMilestoneM1, "one")
	h.milestonePull()
	child := h.beadID(1)
	before, err := h.store.GetDependencyRecords(h.ctx, child)
	if err != nil {
		t.Fatalf("GetDependencyRecords: %v", err)
	}
	if len(before) != 1 {
		t.Fatalf("first pull dependency records = %+v, want the milestone parent", before)
	}

	h.setIssue(1, testMilestoneM1, "one, retitled")
	if result := h.milestonePull(); !result.Success {
		t.Fatalf("pull result = %+v", result)
	}
	if got := h.issue(linearMilestoneTestRef(1)).Title; got != "one, retitled" {
		t.Fatalf("title = %q: the pull did not apply the row", got)
	}
	after, err := h.store.GetDependencyRecords(h.ctx, child)
	if err != nil {
		t.Fatalf("GetDependencyRecords: %v", err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("dependency rows changed on an unchanged milestone:\nbefore %+v\nafter  %+v", before, after)
	}
}

// TestLinearPullMilestonesKeepsNonMilestoneParent: AC-4. A parent-child edge
// to an issue that is not a Linear milestone epic survives a milestone move
// and a milestone clear.
func TestLinearPullMilestonesKeepsNonMilestoneParent(t *testing.T) {
	h := newLinearMilestoneHarness(t)
	h.setIssue(1, testMilestoneM1, "one")
	h.setIssue(2, testMilestoneM2, "two")
	h.milestonePull()
	e1, e2, child := h.epicID(testMilestoneM1), h.epicID(testMilestoneM2), h.beadID(1)
	plain := &types.Issue{Title: "plain epic", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeEpic}
	if err := h.store.CreateIssue(h.ctx, plain, "test-actor"); err != nil {
		t.Fatalf("CreateIssue(plain epic): %v", err)
	}
	h.addEdge(child, plain.ID, types.DepParentChild)
	h.expectEdges("seed", child, pc(e1), pc(plain.ID))

	h.setIssue(1, testMilestoneM2, "one")
	h.milestonePull()
	h.expectEdges("after move", child, pc(e2), pc(plain.ID))

	h.setIssue(1, nil, "one")
	h.milestonePull()
	h.expectEdges("after clear", child, pc(plain.ID))
}

// TestLinearPullMilestonesReplacesHandAddedMilestoneParent: AC-4. The pull
// keys milestone parents on milestone-epic identity, not on who linked them:
// a parent-child link someone added by hand to a different milestone epic
// (E3) is replaced on a move and removed on a clear like the imported one,
// while a hand-added link to a plain epic survives both.
func TestLinearPullMilestonesReplacesHandAddedMilestoneParent(t *testing.T) {
	h := newLinearMilestoneHarness(t)
	m3 := &linear.ProjectMilestone{ID: "milestone-3", Name: "M3"}
	h.setIssue(1, testMilestoneM1, "one")
	h.setIssue(2, testMilestoneM2, "two")
	h.setIssue(3, m3, "three")
	h.milestonePull()
	e1, e2, e3, child := h.epicID(testMilestoneM1), h.epicID(testMilestoneM2), h.epicID(m3), h.beadID(1)
	plain := &types.Issue{Title: "plain epic", Status: types.StatusOpen, Priority: 2, IssueType: types.TypeEpic}
	if err := h.store.CreateIssue(h.ctx, plain, "test-actor"); err != nil {
		t.Fatalf("CreateIssue(plain epic): %v", err)
	}
	h.addEdge(child, plain.ID, types.DepParentChild)
	h.addEdge(child, e3, types.DepParentChild)
	h.expectEdges("seed", child, pc(e1), pc(e3), pc(plain.ID))

	h.setIssue(1, testMilestoneM2, "one")
	h.milestonePull()
	h.expectEdges("after move", child, pc(e2), pc(plain.ID))

	h.setIssue(1, nil, "one")
	h.milestonePull()
	h.expectEdges("after clear", child, pc(plain.ID))
	if got := h.epicID(m3); got != e3 {
		t.Fatalf("milestone epic %s replaced by %s", e3, got)
	}
}

// TestLinearPullMilestonesFailedSwapWarnsAndPullsFields: AC-5. When the swap
// to the new milestone epic fails (the issue already has a blocks edge to it),
// the issue keeps its old parent and the blocks edge, its other fields are
// still pulled, the sync succeeds, and exactly one warning names the bead and
// the selective-pull repair command, on stderr and in the result's warnings
// (which --json prints).
func TestLinearPullMilestonesFailedSwapWarnsAndPullsFields(t *testing.T) {
	h := newLinearMilestoneHarness(t)
	h.setIssue(1, testMilestoneM1, "one")
	h.setIssue(2, testMilestoneM2, "two")
	h.milestonePull()
	e1, e2, child := h.epicID(testMilestoneM1), h.epicID(testMilestoneM2), h.beadID(1)
	h.addEdge(child, e2, types.DepBlocks)
	blocks := e2 + ":" + string(types.DepBlocks)
	h.expectEdges("seed", child, pc(e1), blocks)

	h.setIssue(1, testMilestoneM2, "one, moved")
	result, stderr := h.pull(tracker.SyncOptions{}, linearPullHookOptions{Milestones: true})
	h.expectEdges("after failed swap", child, pc(e1), blocks)
	if got := h.issue(linearMilestoneTestRef(1)).Title; got != "one, moved" {
		t.Errorf("title = %q, want %q: a failed swap must not drop the row's other fields", got, "one, moved")
	}
	if !result.Success {
		t.Errorf("result.Success = false: %+v", result)
	}
	repair := "bd linear sync --pull --milestones --issues " + child
	if len(result.Warnings) != 1 {
		t.Fatalf("result.Warnings = %q, want exactly one", result.Warnings)
	}
	if w := result.Warnings[0]; !strings.Contains(w, child) || !strings.Contains(w, repair) {
		t.Errorf("warning %q does not name %s and %q", w, child, repair)
	}
	if n := strings.Count(stderr, "Warning: "); n != 1 || !strings.Contains(stderr, repair) {
		t.Errorf("stderr = %q, want exactly one warning naming %q", stderr, repair)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var decoded struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if len(decoded.Warnings) != 1 || !strings.Contains(decoded.Warnings[0], repair) {
		t.Errorf("--json warnings = %q, want exactly one naming %q", decoded.Warnings, repair)
	}
}

// TestLinearPullMilestonesSelectivePullRepairsAfterConflict: AC-6. From the
// AC-5 state, once the conflicting blocks edge is removed, the selective pull
// the warning names (--issues <bead-id>) leaves the new milestone epic as the
// issue's only milestone parent.
func TestLinearPullMilestonesSelectivePullRepairsAfterConflict(t *testing.T) {
	h := newLinearMilestoneHarness(t)
	h.setIssue(1, testMilestoneM1, "one")
	h.setIssue(2, testMilestoneM2, "two")
	h.milestonePull()
	e1, e2, child := h.epicID(testMilestoneM1), h.epicID(testMilestoneM2), h.beadID(1)
	h.addEdge(child, e2, types.DepBlocks)
	h.setIssue(1, testMilestoneM2, "one, moved")
	if result, _ := h.pull(tracker.SyncOptions{}, linearPullHookOptions{Milestones: true}); len(result.Warnings) != 1 {
		t.Fatalf("conflicting pull warnings = %q, want one", result.Warnings)
	}
	h.expectEdges("after failed swap", child, pc(e1), e2+":"+string(types.DepBlocks))

	if err := h.store.RemoveDependency(h.ctx, child, e2, "test-actor"); err != nil {
		t.Fatalf("RemoveDependency(%s -> %s): %v", child, e2, err)
	}
	result, _ := h.pull(tracker.SyncOptions{IssueIDs: []string{child}}, linearPullHookOptions{Milestones: true})
	if !result.Success || len(result.Warnings) != 0 {
		t.Fatalf("selective repair pull result = %+v", result)
	}
	h.expectEdges("after selective repair", child, pc(e2))
}

// TestLinearPullMilestonesDryRunChangesNothing: AC-7. A --milestones
// --dry-run pull of a moved and a cleared issue changes no dependency, epic or
// issue row (the moved-to milestone's epic is not even created).
func TestLinearPullMilestonesDryRunChangesNothing(t *testing.T) {
	h := newLinearMilestoneHarness(t)
	h.setIssue(1, testMilestoneM1, "one")
	h.setIssue(2, testMilestoneM1, "two")
	h.milestonePull()
	snapshot := func() map[string]string {
		t.Helper()
		issues, err := h.store.SearchIssues(h.ctx, "", types.IssueFilter{})
		if err != nil {
			t.Fatalf("SearchIssues: %v", err)
		}
		out := make(map[string]string, len(issues))
		for _, issue := range issues {
			out[issue.ID] = fmt.Sprintf("%s|%s|%s|%v", issue.Title, issue.IssueType, issue.UpdatedAt.UTC().Format(time.RFC3339Nano), h.edges(issue.ID))
		}
		return out
	}
	before := snapshot()

	h.setIssue(1, testMilestoneM2, "one, moved")
	h.setIssue(2, nil, "two, cleared")
	result, _ := h.pull(tracker.SyncOptions{DryRun: true}, linearPullHookOptions{Milestones: true, DryRun: true})
	if !result.Success {
		t.Fatalf("dry-run result = %+v", result)
	}
	if after := snapshot(); !reflect.DeepEqual(before, after) {
		t.Fatalf("dry run changed local rows:\nbefore %v\nafter  %v", before, after)
	}
	if _, err := h.store.GetIssueByExternalRef(h.ctx, linearMilestoneExternalRef(testMilestoneM2.ID)); err == nil {
		t.Fatal("dry run created the M2 milestone epic")
	}

	// Hook-level dry run on a live engine pull: the engine writes the rows'
	// fields, but the milestone reconcile creates no epic and changes no
	// parent.
	e1 := h.epicID(testMilestoneM1)
	one, two := h.beadID(1), h.beadID(2)
	result, _ = h.pull(tracker.SyncOptions{}, linearPullHookOptions{Milestones: true, DryRun: true})
	if !result.Success {
		t.Fatalf("hook-dry pull result = %+v", result)
	}
	if got := h.issue(linearMilestoneTestRef(1)).Title; got != "one, moved" {
		t.Fatalf("title after hook-dry pull = %q, want %q: the engine pull did not apply the row", got, "one, moved")
	}
	if got := h.issue(linearMilestoneTestRef(2)).Title; got != "two, cleared" {
		t.Fatalf("title after hook-dry pull = %q, want %q: the engine pull did not apply the row", got, "two, cleared")
	}
	h.expectEdges("moved issue after hook-dry pull", one, pc(e1))
	h.expectEdges("cleared issue after hook-dry pull", two, pc(e1))
	if _, err := h.store.GetIssueByExternalRef(h.ctx, linearMilestoneExternalRef(testMilestoneM2.ID)); err == nil {
		t.Fatal("hook-dry pull created the M2 milestone epic")
	}
}
