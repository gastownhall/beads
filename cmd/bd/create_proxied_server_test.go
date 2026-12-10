package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/hooks"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

func TestBuildCreateIssueFromInput_PopulatesAllFields(t *testing.T) {
	due := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	defer1 := time.Now().UTC().Add(24 * time.Hour)
	est := 90
	meta := json.RawMessage(`{"k":"v"}`)

	in := createInput{
		explicitID:         "bd-1",
		title:              "Title",
		description:        "Desc",
		design:             "Design",
		acceptanceCriteria: "Accept",
		notes:              "Notes",
		specID:             "spec-1",
		priority:           1,
		issueType:          "feat",
		assignee:           "alice",
		externalRef:        "gh-9",
		estimatedMinutes:   &est,
		ephemeral:          true,
		noHistory:          false,
		createdBy:          "tester",
		owner:              "tester@example.com",
		molType:            types.MolType("work"),
		wispType:           types.WispType("heartbeat"),
		eventCategory:      "patrol.muted",
		eventActor:         "agent:foo",
		eventTarget:        "bd-2",
		eventPayload:       `{"x":1}`,
		dueAt:              &due,
		deferUntil:         &defer1,
		metadata:           meta,
	}

	got := buildCreateIssueFromInput(in)

	if got.ID != "bd-1" {
		t.Errorf("ID = %q, want bd-1", got.ID)
	}
	if got.Title != "Title" {
		t.Errorf("Title = %q", got.Title)
	}
	if got.Description != "Desc" || got.Design != "Design" || got.AcceptanceCriteria != "Accept" || got.Notes != "Notes" || got.SpecID != "spec-1" {
		t.Errorf("content fields = %+v", got)
	}
	if got.IssueType != types.TypeFeature {
		t.Errorf("IssueType = %q, want feature (normalized from feat)", got.IssueType)
	}
	if got.Priority != 1 {
		t.Errorf("Priority = %d", got.Priority)
	}
	if got.Assignee != "alice" {
		t.Errorf("Assignee = %q, want alice", got.Assignee)
	}
	if got.Status != types.StatusDeferred {
		t.Errorf("Status = %q, want %q", got.Status, types.StatusDeferred)
	}
	if got.ExternalRef == nil || *got.ExternalRef != "gh-9" {
		t.Errorf("ExternalRef = %v, want pointer to gh-9", got.ExternalRef)
	}
	if got.EstimatedMinutes == nil || *got.EstimatedMinutes != 90 {
		t.Errorf("EstimatedMinutes = %v, want 90", got.EstimatedMinutes)
	}
	if !got.Ephemeral || got.NoHistory {
		t.Errorf("storage flags = ephemeral:%t no_history:%t, want true:false", got.Ephemeral, got.NoHistory)
	}
	if got.CreatedBy != "tester" || got.Owner != "tester@example.com" {
		t.Errorf("identity fields wrong: %q / %q", got.CreatedBy, got.Owner)
	}
	if got.MolType != types.MolType("work") || got.WispType != types.WispType("heartbeat") {
		t.Errorf("mol/wisp wrong: %q / %q", got.MolType, got.WispType)
	}
	if got.EventKind != "patrol.muted" || got.Actor != "agent:foo" || got.Target != "bd-2" || got.Payload != `{"x":1}` {
		t.Errorf("event fields wrong: %+v", got)
	}
	if got.DueAt == nil || !got.DueAt.Equal(due) {
		t.Errorf("DueAt = %v, want %v", got.DueAt, due)
	}
	if got.DeferUntil == nil || !got.DeferUntil.Equal(defer1) {
		t.Errorf("DeferUntil = %v, want %v", got.DeferUntil, defer1)
	}
	if string(got.Metadata) != `{"k":"v"}` {
		t.Errorf("Metadata = %s", string(got.Metadata))
	}
}

func TestBuildCreateIssueFromInput_EmptyExternalRefIsNilPointer(t *testing.T) {
	got := buildCreateIssueFromInput(createInput{title: "T", priority: 2, issueType: "task"})
	if got.ExternalRef != nil {
		t.Errorf("ExternalRef = %v, want nil for empty input", got.ExternalRef)
	}
}

func TestBuildCreateIssueFromInput_ExplicitStatusWinsOverDefer(t *testing.T) {
	deferUntil := time.Now().UTC().Add(24 * time.Hour)
	got := buildCreateIssueFromInput(createInput{
		title:      "T",
		priority:   2,
		issueType:  "task",
		status:     "blocked",
		deferUntil: &deferUntil,
	})
	if got.Status != types.StatusBlocked {
		t.Errorf("Status = %q, want %q", got.Status, types.StatusBlocked)
	}
	if got.DeferUntil == nil || !got.DeferUntil.Equal(deferUntil) {
		t.Errorf("DeferUntil = %v, want %v", got.DeferUntil, deferUntil)
	}
}

// nodeIssueFromInput mirrors buildDomainGraphPlan's per-node materialization
// so unit tests can exercise graphApplyNodeIssue with createInput-level opts.
func nodeIssueFromInput(t *testing.T, node GraphApplyNode, in createInput) *types.Issue {
	t.Helper()
	issue, err := graphApplyNodeIssue(node, in.graphApplyOptions(), in.createdBy, in.owner)
	if err != nil {
		t.Fatalf("graphApplyNodeIssue: %v", err)
	}
	return issue
}

func TestGraphApplyNodeIssue_DefaultsAndOpts(t *testing.T) {
	t.Run("type and priority defaults", func(t *testing.T) {
		node := GraphApplyNode{Key: "n", Title: "N"}
		issue := nodeIssueFromInput(t, node, createInput{createdBy: "t"})
		if issue.IssueType != types.TypeTask {
			t.Errorf("type default = %q, want task", issue.IssueType)
		}
		// A node without a priority leaves it to the role's default
		// (CreateItem.DefaultPriority), so the materialized issue carries none;
		// the dry-run preview shows the library default the apply will store.
		if issue.Priority != 0 {
			t.Errorf("materialized priority = %d, want 0 (the role applies the default)", issue.Priority)
		}
		if got := graphApplyPreviewPriority(node, issue); got != issueops.DefaultCreatePriority {
			t.Errorf("preview priority = %d, want the library default %d", got, issueops.DefaultCreatePriority)
		}
		if issue.Status != types.StatusOpen {
			t.Errorf("status = %q, want open", issue.Status)
		}
	})

	t.Run("explicit priority and type", func(t *testing.T) {
		p := 0
		issue := nodeIssueFromInput(t, GraphApplyNode{
			Key: "n", Title: "N", Type: "bug", Priority: &p,
		}, createInput{})
		if issue.IssueType != types.TypeBug {
			t.Errorf("type = %q, want bug", issue.IssueType)
		}
		if issue.Priority != 0 {
			t.Errorf("priority = %d, want 0", issue.Priority)
		}
	})

	t.Run("ephemeral and no-history propagate", func(t *testing.T) {
		issue := nodeIssueFromInput(t, GraphApplyNode{Key: "n", Title: "N"}, createInput{
			ephemeral: true,
			noHistory: false,
		})
		if !issue.Ephemeral {
			t.Errorf("ephemeral not propagated")
		}
		issue2 := nodeIssueFromInput(t, GraphApplyNode{Key: "n", Title: "N"}, createInput{
			noHistory: true,
		})
		if !issue2.NoHistory {
			t.Errorf("no_history not propagated")
		}
	})

	t.Run("per-node storage class overrides plan flags", func(t *testing.T) {
		off := false
		issue := nodeIssueFromInput(t, GraphApplyNode{Key: "n", Title: "N", Ephemeral: &off}, createInput{
			ephemeral: true,
		})
		if issue.Ephemeral {
			t.Errorf("node-level ephemeral=false should override --ephemeral")
		}
		on := true
		issue2 := nodeIssueFromInput(t, GraphApplyNode{Key: "n", Title: "N", NoHistory: &on}, createInput{})
		if !issue2.NoHistory {
			t.Errorf("node-level no_history=true not applied")
		}
	})

	t.Run("conflicting effective storage class errors", func(t *testing.T) {
		on := true
		_, err := graphApplyNodeIssue(GraphApplyNode{Key: "n", Title: "N", NoHistory: &on}, GraphApplyOptions{Ephemeral: true}, "", "")
		if err == nil {
			t.Fatal("expected error for effective ephemeral+no_history")
		}
	})

	t.Run("metadata marshalled to JSON", func(t *testing.T) {
		issue := nodeIssueFromInput(t, GraphApplyNode{
			Key: "n", Title: "N",
			Metadata: map[string]json.RawMessage{"a": json.RawMessage(`"1"`), "b": json.RawMessage(`2`)},
		}, createInput{})
		var roundTrip map[string]any
		if err := json.Unmarshal(issue.Metadata, &roundTrip); err != nil {
			t.Fatalf("metadata not valid JSON: %v", err)
		}
		if roundTrip["a"] != "1" || roundTrip["b"] != float64(2) {
			t.Errorf("metadata round-trip wrong: %v", roundTrip)
		}
	})

	t.Run("empty metadata leaves Metadata nil", func(t *testing.T) {
		issue := nodeIssueFromInput(t, GraphApplyNode{Key: "n", Title: "N"}, createInput{})
		if issue.Metadata != nil {
			t.Errorf("Metadata = %s, want nil for empty input", string(issue.Metadata))
		}
	})

	t.Run("identity fields copied", func(t *testing.T) {
		issue := nodeIssueFromInput(t, GraphApplyNode{Key: "n", Title: "N"}, createInput{
			createdBy: "alice",
			owner:     "alice@example.com",
		})
		if issue.CreatedBy != "alice" || issue.Owner != "alice@example.com" {
			t.Errorf("identity copy wrong: %q / %q", issue.CreatedBy, issue.Owner)
		}
	})

	t.Run("node owner overrides ambient owner", func(t *testing.T) {
		issue := nodeIssueFromInput(t, GraphApplyNode{Key: "n", Title: "N", Owner: "bob@example.com"}, createInput{
			owner: "alice@example.com",
		})
		if issue.Owner != "bob@example.com" {
			t.Errorf("Owner = %q, want node override", issue.Owner)
		}
	})

	t.Run("native content and planning fields copied", func(t *testing.T) {
		est := 90
		issue := nodeIssueFromInput(t, GraphApplyNode{
			Key: "n", Title: "N",
			Design:             "d",
			AcceptanceCriteria: "ac",
			Notes:              "notes",
			SpecID:             "spec-1",
			ExternalRef:        "gh-9",
			EstimatedMinutes:   &est,
			WispType:           "heartbeat",
			MolType:            "swarm",
			Pinned:             true,
			Status:             "in_progress",
			ID:                 "bd-abc123",
		}, createInput{})
		if issue.Design != "d" || issue.AcceptanceCriteria != "ac" || issue.Notes != "notes" || issue.SpecID != "spec-1" {
			t.Errorf("content fields lost: %+v", issue)
		}
		if issue.ExternalRef == nil || *issue.ExternalRef != "gh-9" {
			t.Errorf("ExternalRef = %v", issue.ExternalRef)
		}
		if issue.EstimatedMinutes == nil || *issue.EstimatedMinutes != 90 {
			t.Errorf("EstimatedMinutes = %v", issue.EstimatedMinutes)
		}
		if issue.WispType != types.WispType("heartbeat") || issue.MolType != types.MolType("swarm") {
			t.Errorf("wisp/mol type lost: %q %q", issue.WispType, issue.MolType)
		}
		if !issue.Pinned {
			t.Errorf("Pinned lost")
		}
		if issue.Status != types.StatusInProgress {
			t.Errorf("Status = %q, want in_progress", issue.Status)
		}
		if issue.ID != "bd-abc123" {
			t.Errorf("ID = %q, want explicit ID", issue.ID)
		}
	})
}

func TestParseMarkdownDependencies(t *testing.T) {
	tests := []struct {
		name    string
		in      []string
		want    []issueops.CreateDependency
		wantErr bool
	}{
		{"empty", nil, nil, false},
		{"whitespace skipped", []string{"  ", ""}, nil, false},
		{"bare id → blocks edge", []string{"bd-1"},
			[]issueops.CreateDependency{{Type: types.DepBlocks, TargetID: "bd-1"}}, false},
		// GH#7508: the --deps aliases gate ready work in a file too.
		{"depends-on alias → blocks edge", []string{"depends-on:bd-2"},
			[]issueops.CreateDependency{{Type: types.DepBlocks, TargetID: "bd-2"}}, false},
		{"blocked-by alias → blocks edge", []string{"blocked-by:bd-2"},
			[]issueops.CreateDependency{{Type: types.DepBlocks, TargetID: "bd-2"}}, false},
		{"discovered-from preserved", []string{"discovered-from:bd-3"},
			[]issueops.CreateDependency{{Type: types.DepDiscoveredFrom, TargetID: "bd-3"}}, false},
		{"whitespace trimmed", []string{"  blocks : bd-4 "},
			[]issueops.CreateDependency{{Type: types.DepBlocks, TargetID: "bd-4", Reverse: true}}, false},
		{"empty type rejected", []string{":bd-1"}, nil, true},
		// One edge spelled three ways is written once, as --deps writes it.
		{"repeated edge deduped", []string{"depends-on:bd-1", "blocked-by:bd-1", "bd-1"},
			[]issueops.CreateDependency{{Type: types.DepBlocks, TargetID: "bd-1"}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseMarkdownDependencies(tt.in, "Test Title")
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

// TestParseMarkdownDependencies_RefusesWhatDepsRefuses pins GH#7508: a type
// `bd create --deps` refuses is refused in a file too, naming the template.
func TestParseMarkdownDependencies_RefusesWhatDepsRefuses(t *testing.T) {
	tests := []struct {
		name              string
		in                []string
		wantErrSubstrings []string
	}{
		{"misspelled type", []string{"blokcs:bd-1"},
			[]string{"unknown dependency type", "blokcs", "Test Title", "blocked-by"}},
		{"custom type", []string{"implements:bd-1"},
			[]string{"unknown dependency type", "implements", "Test Title", "blocked-by"}},
		// `depends-on: bd-1` arrives split on the space.
		{"type with no target", []string{"depends-on:", "bd-1"},
			[]string{"no target", "Test Title"}},
		// GH#4626: one target cannot carry two types.
		{"two types on one target", []string{"discovered-from:bd-1", "blocked-by:bd-1"},
			[]string{"discovered-from", "blocks", "Test Title"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseMarkdownDependencies(tt.in, "Test Title")
			if err == nil {
				t.Fatalf("parseMarkdownDependencies(%v) = %#v, want an error", tt.in, got)
			}
			for _, want := range tt.wantErrSubstrings {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("parseMarkdownDependencies(%v) error = %q, want to contain %q", tt.in, err, want)
				}
			}
		})
	}
}

// TestParseMarkdownDependencies_BlocksReversesDirection pins GH#7508: as with
// `bd create --deps blocks:<id>`, the target depends on the new issue.
func TestParseMarkdownDependencies_BlocksReversesDirection(t *testing.T) {
	got, err := parseMarkdownDependencies([]string{"blocks:bd-5"}, "T")
	if err != nil {
		t.Fatalf("error: %v", err)
	}
	want := []issueops.CreateDependency{{Type: types.DepBlocks, TargetID: "bd-5", Reverse: true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v (reversed, like --deps)", got, want)
	}
}

// GH#7519: a closed or in_progress node's status timestamp must not predate
// its created_at. graphApplyNodeIssue stamps ClosedAt/StartedAt at plan time;
// if it leaves CreatedAt zero, the insert stamps created_at later (one row at
// a time), so a load crossing a second boundary stores closed_at < created_at.
func TestGraphApplyNodeIssue_StatusTimestampsDoNotPredateCreatedAt(t *testing.T) {
	for _, status := range []string{string(types.StatusClosed), string(types.StatusInProgress)} {
		t.Run(status, func(t *testing.T) {
			node := GraphApplyNode{Key: "n", Title: "N", Status: status}
			issue := nodeIssueFromInput(t, node, createInput{createdBy: "t"})

			// Mirror the insert (issueops/create.go, domain/db/issue.go): a zero
			// CreatedAt is filled with the insert's own, later, clock reading.
			insertNow := time.Now().UTC().Add(time.Second)
			createdAt := issue.CreatedAt
			if createdAt.IsZero() {
				createdAt = insertNow
			}

			var stamped *time.Time
			if status == string(types.StatusClosed) {
				stamped = issue.ClosedAt
			} else {
				stamped = issue.StartedAt
			}
			if stamped == nil {
				t.Fatalf("%s: status timestamp not stamped", status)
			}
			if stamped.Before(createdAt) {
				t.Errorf("%s: status timestamp %v predates created_at %v (plan CreatedAt zero=%v)",
					status, *stamped, createdAt, issue.CreatedAt.IsZero())
			}
		})
	}
}

// resolveDepsIssueUC answers exactly the two lookups utils.ResolvePartialID
// makes through a PartialIDResolverStore: exact-id probes (SearchIssues with
// filter.IDs) and the substring id search (SearchIssueIDs). Anything else is a
// nil call — these paths must not reach it.
type resolveDepsIssueUC struct {
	domain.IssueUseCase // nil for the rest: the resolver asks nothing else
	known               map[string]bool
}

func (uc resolveDepsIssueUC) SearchIssues(_ context.Context, _ string, filter types.IssueFilter) (domain.SearchPage, error) {
	var page domain.SearchPage
	for _, want := range filter.IDs {
		if uc.known[want] {
			page.Items = append(page.Items, &types.Issue{ID: want})
		}
	}
	return page, nil
}

func (uc resolveDepsIssueUC) SearchIssueIDs(_ context.Context, query string, _ types.IssueFilter) ([]string, error) {
	var ids []string
	for id := range uc.known {
		if strings.Contains(id, query) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// resolveDepsConfigUC hands the resolver the workspace prefix.
type resolveDepsConfigUC struct {
	domain.ConfigUseCase // nil for the rest
}

func (resolveDepsConfigUC) GetConfig(_ context.Context, key string) (string, error) {
	if key == "issue_prefix" {
		return "mf", nil
	}
	return "", nil
}

// resolveDepsUOW is the short read unit of work the create opens: it serves
// the issue and config use cases and records its close.
type resolveDepsUOW struct {
	uow.UnitOfWork // nil for the use cases this path must not touch
	events         *[]string
	known          map[string]bool
}

func (u resolveDepsUOW) Close(context.Context) { *u.events = append(*u.events, "close") }

func (u resolveDepsUOW) IssueUseCase() domain.IssueUseCase {
	return resolveDepsIssueUC{known: u.known}
}

func (u resolveDepsUOW) ConfigUseCase() domain.ConfigUseCase { return resolveDepsConfigUC{} }

// recordingCreateLifecycle records the create the route issued.
type recordingCreateLifecycle struct {
	issueops.Lifecycle
	requests []issueops.CreateRequest
	events   *[]string
}

func (l *recordingCreateLifecycle) Create(_ context.Context, request issueops.CreateRequest) (issueops.CreateResult, error) {
	l.requests = append(l.requests, request)
	*l.events = append(*l.events, "create")
	return issueops.CreateResult{Issue: &types.Issue{ID: "mf-new1", Title: request.Issue.Title, Status: types.StatusOpen}}, nil
}

// createDepsRoleProvider swaps the global uowProvider: it hands out the read
// UOW above and the recording lifecycle, and records the order the route
// touches them.
type createDepsRoleProvider struct {
	lifecycle *recordingCreateLifecycle
	known     map[string]bool
	events    *[]string
	uows      int
}

func (p *createDepsRoleProvider) NewUOW(context.Context) (uow.UnitOfWork, error) {
	p.uows++
	*p.events = append(*p.events, "open")
	return resolveDepsUOW{events: p.events, known: p.known}, nil
}

func (p *createDepsRoleProvider) Close(context.Context) error { return nil }

func (p *createDepsRoleProvider) IssueLifecycle() (issueops.Lifecycle, error) {
	return p.lifecycle, nil
}

func (p *createDepsRoleProvider) IssueReader() (issueops.Reader, error) {
	return &stubIssueReader{}, nil
}

func withCreateDepsRoleProvider(t *testing.T, known map[string]bool) (*createDepsRoleProvider, *[]string) {
	t.Helper()
	events := &[]string{}
	p := &createDepsRoleProvider{
		lifecycle: &recordingCreateLifecycle{events: events},
		known:     known,
		events:    events,
	}
	oldProvider, oldHookRunner := uowProvider, hookRunner
	uowProvider = p
	hookRunner = hooks.NewRunner(t.TempDir()) // no hooks installed: RunSync no-ops
	t.Cleanup(func() {
		uowProvider = oldProvider
		hookRunner = oldHookRunner
	})
	return p, events
}

func runCreateProxiedSingleDeps(t *testing.T, deps ...string) error {
	t.Helper()
	return runCreateProxiedSingle(nil, context.Background(), createInput{
		title:           "x",
		issueType:       "task",
		deps:            deps,
		priorityDefault: true,
	})
}

func captureStdoutDuring(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(r)
		done <- string(data)
	}()
	defer func() {
		os.Stdout = old
		_ = r.Close()
	}()
	fn()
	_ = w.Close()
	return <-done
}

// TestCreateProxiedSingleResolvesDepTargets pins GH#8693: the proxied
// single-create route resolves --deps targets through the same shared
// resolver as the direct route (resolveDepSpecTargets over one short read
// unit of work), so a target that does not resolve — including a
// foreign-prefix one — is refused before anything is written, and a bare hash
// is stored as the qualified id.
func TestCreateProxiedSingleResolvesDepTargets(t *testing.T) {
	known := map[string]bool{"mf-abc123": true, "zz-real": true}

	t.Run("deps_missing_foreign_prefix_target_refused", func(t *testing.T) {
		p, events := withCreateDepsRoleProvider(t, known)
		var err error
		stderr := captureStderrDuring(t, func() { err = runCreateProxiedSingleDeps(t, "related:zz-gone") })
		if err == nil {
			t.Fatal("bd create --deps related:zz-gone was accepted; want the direct route's refusal")
		}
		want := `resolving --deps target "zz-gone": no issue found matching "zz-gone"`
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want it to contain %q", stderr, want)
		}
		if n := len(p.lifecycle.requests); n != 0 {
			t.Errorf("the refused create still reached the contract %d time(s): %+v", n, p.lifecycle.requests)
		}
		if got, want := strings.Join(*events, ","), "open,close"; got != want {
			t.Errorf("events = %q, want %q (the read UOW must be closed before anything writes)", got, want)
		}
	})

	t.Run("deps_blocks_missing_target_refused", func(t *testing.T) {
		p, _ := withCreateDepsRoleProvider(t, known)
		var err error
		stderr := captureStderrDuring(t, func() { err = runCreateProxiedSingleDeps(t, "blocks:zz-gone") })
		if err == nil {
			t.Fatal("bd create --deps blocks:zz-gone was accepted; want the same refusal as related:")
		}
		if !strings.Contains(stderr, `resolving --deps target "zz-gone"`) {
			t.Errorf("stderr = %q, want the resolver refusal", stderr)
		}
		if len(p.lifecycle.requests) != 0 {
			t.Errorf("the refused create still reached the contract: %+v", p.lifecycle.requests)
		}
	})

	t.Run("deps_mixed_good_and_missing_refuses_whole_create", func(t *testing.T) {
		p, _ := withCreateDepsRoleProvider(t, known)
		var err error
		stderr := captureStderrDuring(t, func() {
			err = runCreateProxiedSingleDeps(t, "related:mf-abc123", "related:zz-gone")
		})
		if err == nil {
			t.Fatal("a --deps list with one unresolvable target was accepted; want the whole create refused")
		}
		if !strings.Contains(stderr, `resolving --deps target "zz-gone"`) {
			t.Errorf("stderr = %q, want the resolver refusal", stderr)
		}
		if len(p.lifecycle.requests) != 0 {
			t.Errorf("the refused create still reached the contract: %+v", p.lifecycle.requests)
		}
	})

	t.Run("deps_json_refusal_renders_through_HandleErrorRespectJSON", func(t *testing.T) {
		_, _ = withCreateDepsRoleProvider(t, known)
		setJSONOutput(true)
		t.Cleanup(func() { setJSONOutput(false) })
		var err error
		stdout := captureStdoutDuring(t, func() { err = runCreateProxiedSingleDeps(t, "related:zz-gone") })
		if err == nil {
			t.Fatal("--json create --deps related:zz-gone was accepted; want a refusal")
		}
		want := `resolving --deps target "zz-gone": no issue found matching "zz-gone"`
		var payload struct {
			Error string `json:"error"`
		}
		if jerr := json.Unmarshal([]byte(stdout), &payload); jerr != nil {
			t.Fatalf("stdout is not the JSON error object: %v\n%s", jerr, stdout)
		}
		if payload.Error != want {
			t.Errorf("JSON error = %q, want %q", payload.Error, want)
		}
	})

	t.Run("deps_bare_hash_resolves_to_full_id", func(t *testing.T) {
		p, events := withCreateDepsRoleProvider(t, known)
		var err error
		stderr := captureStderrDuring(t, func() { err = runCreateProxiedSingleDeps(t, "related:abc123") })
		if err != nil {
			t.Fatalf("bd create --deps related:abc123 failed: %v\n%s", err, stderr)
		}
		if len(p.lifecycle.requests) != 1 {
			t.Fatalf("create reached the contract %d time(s); want exactly 1", len(p.lifecycle.requests))
		}
		deps := p.lifecycle.requests[0].Dependencies
		if len(deps) != 1 || deps[0].TargetID != "mf-abc123" {
			t.Errorf("request dependencies = %+v, want one edge to the resolved mf-abc123", deps)
		}
		if got, want := strings.Join(*events, ","), "open,close,create"; got != want {
			t.Errorf("events = %q, want %q (resolve over one closed read UOW, then the create's own transaction)", got, want)
		}
	})

	t.Run("deps_present_foreign_prefix_target_accepted", func(t *testing.T) {
		p, _ := withCreateDepsRoleProvider(t, known)
		var err error
		stderr := captureStderrDuring(t, func() { err = runCreateProxiedSingleDeps(t, "related:zz-real") })
		if err != nil {
			t.Fatalf("bd create --deps related:zz-real failed: %v\n%s", err, stderr)
		}
		deps := p.lifecycle.requests[0].Dependencies
		if len(deps) != 1 || deps[0].TargetID != "zz-real" {
			t.Errorf("request dependencies = %+v, want one edge to zz-real unchanged", deps)
		}
	})

	t.Run("deps_external_ref_passes_through_unchanged", func(t *testing.T) {
		p, _ := withCreateDepsRoleProvider(t, known)
		var err error
		stderr := captureStderrDuring(t, func() { err = runCreateProxiedSingleDeps(t, "related:external:proj:cap") })
		if err != nil {
			t.Fatalf("bd create --deps related:external:proj:cap failed: %v\n%s", err, stderr)
		}
		deps := p.lifecycle.requests[0].Dependencies
		if len(deps) != 1 || deps[0].TargetID != "external:proj:cap" {
			t.Errorf("request dependencies = %+v, want the external ref unchanged", deps)
		}
	})

	t.Run("deps_flag_absent_opens_no_unit_of_work", func(t *testing.T) {
		p, _ := withCreateDepsRoleProvider(t, known)
		var err error
		stderr := captureStderrDuring(t, func() { err = runCreateProxiedSingleDeps(t) })
		if err != nil {
			t.Fatalf("bd create without --deps failed: %v\n%s", err, stderr)
		}
		if p.uows != 0 {
			t.Errorf("a create without --deps opened %d unit(s) of work; the guard should skip the read", p.uows)
		}
		if len(p.lifecycle.requests) != 1 {
			t.Errorf("create reached the contract %d time(s); want exactly 1", len(p.lifecycle.requests))
		}
	})
}
