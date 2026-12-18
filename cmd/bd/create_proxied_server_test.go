package main

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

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

// depResolveProvider is a proxied-server provider for the single-create
// route's --deps resolution: its units of work answer the partial-id
// resolver from a fixed id set (depTargetResolverStore), and its lifecycle
// records the create it is asked for. events records the order of unit-of-work
// opens, closes and creates.
type depResolveProvider struct {
	store   depTargetResolverStore
	events  []string
	creates []issueops.CreateRequest
}

func (p *depResolveProvider) NewUOW(context.Context) (uow.UnitOfWork, error) {
	p.events = append(p.events, "open")
	return depResolveUOW{p: p}, nil
}

func (p *depResolveProvider) Close(context.Context) error { return nil }

func (p *depResolveProvider) IssueLifecycle() (issueops.Lifecycle, error) {
	return depResolveLifecycle{p: p}, nil
}

// depResolveUOW serves the two use cases the resolver reads; anything else is
// a nil call, which is the assertion that resolution reads nothing more.
type depResolveUOW struct {
	uow.UnitOfWork
	p *depResolveProvider
}

func (u depResolveUOW) Close(context.Context) { u.p.events = append(u.p.events, "close") }

func (u depResolveUOW) IssueUseCase() domain.IssueUseCase {
	return depResolveIssues{store: u.p.store}
}

func (u depResolveUOW) ConfigUseCase() domain.ConfigUseCase {
	return depResolveConfig{store: u.p.store}
}

type depResolveIssues struct {
	domain.IssueUseCase
	store depTargetResolverStore
}

func (s depResolveIssues) SearchIssues(ctx context.Context, query string, filter types.IssueFilter) (domain.SearchPage, error) {
	items, err := s.store.SearchIssues(ctx, query, filter)
	return domain.SearchPage{Items: items}, err
}

func (s depResolveIssues) SearchIssueIDs(ctx context.Context, query string, filter types.IssueFilter) ([]string, error) {
	return s.store.SearchIssueIDs(ctx, query, filter)
}

type depResolveConfig struct {
	domain.ConfigUseCase
	store depTargetResolverStore
}

func (s depResolveConfig) GetConfig(ctx context.Context, key string) (string, error) {
	return s.store.GetConfig(ctx, key)
}

type depResolveLifecycle struct {
	issueops.Lifecycle
	p *depResolveProvider
}

func (l depResolveLifecycle) Create(_ context.Context, request issueops.CreateRequest) (issueops.CreateResult, error) {
	l.p.events = append(l.p.events, "create")
	l.p.creates = append(l.p.creates, request)
	return issueops.CreateResult{Issue: &types.Issue{ID: "mf-new", Title: request.Issue.Title}}, nil
}

// runProxiedCreateWithDeps runs the proxied single-create route against a
// fresh depResolveProvider whose workspace prefix is mf and whose store holds
// ids, and returns the provider, the route's stderr and its error.
func runProxiedCreateWithDeps(t *testing.T, ids []string, deps ...string) (*depResolveProvider, string, error) {
	t.Helper()
	p := &depResolveProvider{store: depTargetResolverStore{prefix: "mf", ids: ids}}
	oldProvider, oldJSON := uowProvider, jsonOutput
	uowProvider = p
	jsonOutput = false
	t.Cleanup(func() {
		uowProvider = oldProvider
		jsonOutput = oldJSON
	})
	in := createInput{title: "x", issueType: "task", createdBy: "tester", silent: true, deps: deps}
	var err error
	stderr := captureStderr(t, func() {
		err = runCreateProxiedSingle(nil, context.Background(), in)
	})
	return p, stderr, err
}

// TestCreateProxiedSingleRefusesMissingDepTarget pins GH#8693 at the route:
// a --deps target that does not exist is refused before the create is asked
// for, with the direct route's error, whatever its prefix. The role files a
// foreign-prefix target as an FK-free external edge, so only this resolution
// keeps it from persisting.
func TestCreateProxiedSingleRefusesMissingDepTarget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		deps   []string
		target string
	}{
		{"related_foreign_prefix", []string{"related:zz-gone"}, "zz-gone"},
		{"discovered_from_foreign_prefix", []string{"discovered-from:zz-gone"}, "zz-gone"},
		{"blocks_foreign_prefix", []string{"blocks:zz-gone"}, "zz-gone"},
		{"one_good_one_missing", []string{"related:mf-abc123", "related:zz-gone"}, "zz-gone"},
		{"own_prefix", []string{"related:mf-gone"}, "mf-gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, stderr, err := runProxiedCreateWithDeps(t, []string{"mf-abc123"}, tc.deps...)
			if err == nil {
				t.Fatalf("create --deps %v succeeded; want a refusal", tc.deps)
			}
			want := `resolving --deps target "` + tc.target + `": no issue found matching "` + tc.target + `"`
			if !strings.Contains(stderr, want) {
				t.Errorf("stderr = %q, want it to contain %q", stderr, want)
			}
			if len(p.creates) != 0 {
				t.Errorf("Create was called with %+v; a refused --deps target must write nothing", p.creates[0].Dependencies)
			}
			if got := strings.Join(p.events, ","); got != "open,close" {
				t.Errorf("events = %q, want open,close (the read unit of work closed, no create)", got)
			}
		})
	}

	t.Run("no_deps_opens_nothing", func(t *testing.T) {
		p, stderr, err := runProxiedCreateWithDeps(t, nil)
		if err != nil {
			t.Fatalf("create without --deps: %v\nstderr: %s", err, stderr)
		}
		if got := strings.Join(p.events, ","); got != "create" {
			t.Errorf("events = %q, want only create: a create without --deps opens no read unit of work", got)
		}
	})

	t.Run("deps_json_refusal_renders_through_HandleErrorRespectJSON", func(t *testing.T) {
		p := &depResolveProvider{store: depTargetResolverStore{prefix: "mf", ids: []string{"mf-abc123"}}}
		oldProvider, oldJSON := uowProvider, jsonOutput
		uowProvider = p
		jsonOutput = true
		t.Cleanup(func() {
			uowProvider = oldProvider
			jsonOutput = oldJSON
		})
		in := createInput{title: "x", issueType: "task", createdBy: "tester", silent: true, deps: []string{"related:zz-gone"}}
		var err error
		stdout := captureStdout(t, func() error {
			err = runCreateProxiedSingle(nil, context.Background(), in)
			return nil
		})
		if err == nil {
			t.Fatal("--json create --deps related:zz-gone was accepted; want a refusal")
		}
		var payload struct {
			Error string `json:"error"`
		}
		if jerr := json.Unmarshal([]byte(stdout), &payload); jerr != nil {
			t.Fatalf("stdout is not the JSON error object: %v\n%s", jerr, stdout)
		}
		want := `resolving --deps target "zz-gone": no issue found matching "zz-gone"`
		if payload.Error != want {
			t.Errorf("JSON error = %q, want %q", payload.Error, want)
		}
		if len(p.creates) != 0 {
			t.Errorf("Create was called with %+v; a refused --deps target must write nothing", p.creates[0].Dependencies)
		}
	})
}

// TestCreateProxiedSingleResolvesBareHashDepTarget pins that the proxied route
// hands the role a full id for a bare-hash --deps target, as the direct route
// does (GH#5005), and that the read unit of work it resolves in is closed
// before the create opens its own. Unresolved, the role files the bare hash
// (no prefix) as an external edge.
func TestCreateProxiedSingleResolvesBareHashDepTarget(t *testing.T) {
	p, stderr, err := runProxiedCreateWithDeps(t, []string{"mf-abc123"}, "related:abc123")
	if err != nil {
		t.Fatalf("create --deps related:abc123: %v\nstderr: %s", err, stderr)
	}
	if len(p.creates) != 1 {
		t.Fatalf("Create called %d times, want 1", len(p.creates))
	}
	deps := p.creates[0].Dependencies
	if len(deps) != 1 || deps[0].TargetID != "mf-abc123" || deps[0].Type != types.DepRelated {
		t.Errorf("Create got dependencies %+v, want one related edge to mf-abc123", deps)
	}
	if got := strings.Join(p.events, ","); got != "open,close,create" {
		t.Errorf("events = %q, want open,close,create: resolution's unit of work closes before the write", got)
	}
}

// TestCreateProxiedSingleKeepsPresentForeignPrefixDepTarget pins that
// resolution refuses only what is missing: a foreign-prefix issue that exists
// in this database resolves to itself and reaches the create unchanged.
func TestCreateProxiedSingleKeepsPresentForeignPrefixDepTarget(t *testing.T) {
	p, stderr, err := runProxiedCreateWithDeps(t, []string{"zz-real"}, "related:zz-real")
	if err != nil {
		t.Fatalf("create --deps related:zz-real: %v\nstderr: %s", err, stderr)
	}
	if len(p.creates) != 1 {
		t.Fatalf("Create called %d times, want 1", len(p.creates))
	}
	deps := p.creates[0].Dependencies
	if len(deps) != 1 || deps[0].TargetID != "zz-real" {
		t.Errorf("Create got dependencies %+v, want one edge to zz-real", deps)
	}
}

// TestCreateProxiedSingleKeepsExternalDepTarget pins that an external:
// reference is not looked up locally: it reaches the create exactly as given.
func TestCreateProxiedSingleKeepsExternalDepTarget(t *testing.T) {
	p, stderr, err := runProxiedCreateWithDeps(t, nil, "related:external:proj:cap")
	if err != nil {
		t.Fatalf("create --deps related:external:proj:cap: %v\nstderr: %s", err, stderr)
	}
	if len(p.creates) != 1 {
		t.Fatalf("Create called %d times, want 1", len(p.creates))
	}
	deps := p.creates[0].Dependencies
	if len(deps) != 1 || deps[0].TargetID != "external:proj:cap" {
		t.Errorf("Create got dependencies %+v, want one edge to external:proj:cap", deps)
	}
}
