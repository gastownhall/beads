package main

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/validation"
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

func TestRunCreateProxiedSingle_ValidatesPostCompletionSectionsByInitialStatus(t *testing.T) {
	installDryrunProbe(t)
	t.Chdir(t.TempDir())
	config.ResetForTesting()
	if err := config.Initialize(); err != nil {
		t.Fatalf("config.Initialize: %v", err)
	}
	t.Cleanup(config.ResetForTesting)

	tests := []struct {
		name              string
		validationMode    string
		title             string
		args              []string
		wantErr           bool
		wantStderrSubstrs []string
		forbidStderr      []string
	}{
		{
			name:  "decision omitted status with context only passes --validate",
			title: "Pick cache open",
			args:  []string{"--type", "decision", "--description", "## Context\nCompare stores", "--validate", "--dry-run"},
		},
		{
			name:  "spike omitted status with goal only passes --validate",
			title: "Benchmark cache open",
			args:  []string{"--type", "spike", "--description", "## Goal\nBenchmark stores", "--validate", "--dry-run"},
		},
		{
			name:              "decision explicit closed without outcomes fails --validate",
			title:             "Pick cache closed incomplete",
			args:              []string{"--type", "decision", "--status", "closed", "--description", "## Context\nCompare stores", "--validate", "--dry-run"},
			wantErr:           true,
			wantStderrSubstrs: []string{"## Decision", "## Rationale", "## Alternatives Considered"},
			forbidStderr:      []string{"## Context"},
		},
		{
			name:              "spike explicit closed without findings fails --validate",
			title:             "Benchmark cache closed incomplete",
			args:              []string{"--type", "spike", "--status", "closed", "--description", "## Goal\nBenchmark stores", "--validate", "--dry-run"},
			wantErr:           true,
			wantStderrSubstrs: []string{"## Findings"},
			forbidStderr:      []string{"## Goal"},
		},
		{
			name:              "decision explicit closed without outcomes warns under validation.on-create=warn",
			validationMode:    "warn",
			title:             "Pick cache closed warn",
			args:              []string{"--type", "decision", "--status", "closed", "--description", "## Context\nCompare stores", "--dry-run"},
			wantStderrSubstrs: []string{"## Decision", "## Rationale", "## Alternatives Considered"},
			forbidStderr:      []string{"## Context"},
		},
		{
			name:           "spike omitted status with goal only emits no warning under validation.on-create=warn",
			validationMode: "warn",
			title:          "Benchmark cache open warn",
			args:           []string{"--type", "spike", "--description", "## Goal\nBenchmark stores", "--dry-run"},
		},
		{
			name:  "decision explicit closed with complete outcomes passes --validate",
			title: "Pick cache closed complete",
			args: []string{
				"--type", "decision",
				"--status", "closed",
				"--description", "## Context\nCompare stores\n## Decision\nRedis\n## Rationale\nLow latency\n## Alternatives Considered\nMemcached",
				"--validate",
				"--dry-run",
			},
		},
		{
			name:  "spike explicit closed with complete outcomes passes --validate",
			title: "Benchmark cache closed complete",
			args: []string{
				"--type", "spike",
				"--status", "closed",
				"--description", "## Goal\nBenchmark stores\n## Findings\nRedis won",
				"--validate",
				"--dry-run",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mode := tt.validationMode
			if mode == "" {
				mode = "none"
			}
			config.Set("validation.on-create", mode)

			cmd := newCreateFlagsCommand(t, tt.args...)
			in, err := gatherCreateInput(cmd, []string{tt.title})
			if err != nil {
				t.Fatalf("gatherCreateInput: %v", err)
			}

			var runErr error
			stderr := captureStderr(t, func() {
				runErr = runCreateProxiedServer(cmd, context.Background(), in)
			})
			if (runErr != nil) != tt.wantErr {
				t.Fatalf("runCreateProxiedServer err = %v, wantErr %v (stderr=%q)", runErr, tt.wantErr, stderr)
			}
			if len(tt.wantStderrSubstrs) == 0 && stderr != "" {
				t.Errorf("unexpected stderr = %q, want empty", stderr)
			}
			for _, sub := range tt.wantStderrSubstrs {
				if !strings.Contains(stderr, sub) {
					t.Errorf("stderr = %q, missing %q", stderr, sub)
				}
			}
			for _, sub := range tt.forbidStderr {
				if strings.Contains(stderr, sub) {
					t.Errorf("stderr = %q, unexpectedly mentioned %q", stderr, sub)
				}
			}
			if !tt.wantErr && tt.validationMode != "warn" {
				built := buildCreateIssueFromInput(in)
				if lintErr := validation.LintIssue(built); lintErr != nil {
					t.Errorf("accepted proxied issue failed subsequent LintIssue: %v", lintErr)
				}
			}
		})
	}
}

func TestCreateDirectMode_ValidatesPostCompletionSectionsByInitialStatus(t *testing.T) {
	saveAndRestoreGlobals(t)
	ensureCleanGlobalState(t)

	savedRootCtx, savedJSONOutput, savedActor, savedProxied := rootCtx, jsonOutput, actor, proxiedServerMode
	t.Cleanup(func() {
		rootCtx, jsonOutput, actor, proxiedServerMode = savedRootCtx, savedJSONOutput, savedActor, savedProxied
		readonlyMode = false
		config.ResetForTesting()
	})

	t.Chdir(t.TempDir())
	config.ResetForTesting()
	if err := config.Initialize(); err != nil {
		t.Fatalf("config.Initialize: %v", err)
	}
	store = nil
	proxiedServerMode = false
	rootCtx = context.Background()
	jsonOutput = false
	readonlyMode = false
	actor = "test-actor"

	flagNames := []string{"type", "status", "description", "validate", "dry-run"}
	resetFlags := func() {
		for _, name := range flagNames {
			f := createCmd.Flags().Lookup(name)
			_ = f.Value.Set(f.DefValue)
			f.Changed = false
		}
	}
	t.Cleanup(resetFlags)

	tests := []struct {
		name              string
		validationMode    string
		title             string
		issueType         string
		status            string
		description       string
		validateFlag      bool
		wantErr           bool
		wantStderrSubstrs []string
		forbidStderr      []string
	}{
		{
			name:         "decision omitted status with context only passes --validate",
			title:        "Direct decision open",
			issueType:    "decision",
			description:  "## Context\nCompare stores",
			validateFlag: true,
		},
		{
			name:         "spike omitted status with goal only passes --validate",
			title:        "Direct spike open",
			issueType:    "spike",
			description:  "## Goal\nBenchmark stores",
			validateFlag: true,
		},
		{
			name:              "decision explicit closed without outcomes fails --validate",
			title:             "Direct decision closed incomplete",
			issueType:         "decision",
			status:            "closed",
			description:       "## Context\nCompare stores",
			validateFlag:      true,
			wantErr:           true,
			wantStderrSubstrs: []string{"## Decision", "## Rationale", "## Alternatives Considered"},
			forbidStderr:      []string{"## Context"},
		},
		{
			name:              "spike explicit closed without findings fails --validate",
			title:             "Direct spike closed incomplete",
			issueType:         "spike",
			status:            "closed",
			description:       "## Goal\nBenchmark stores",
			validateFlag:      true,
			wantErr:           true,
			wantStderrSubstrs: []string{"## Findings"},
			forbidStderr:      []string{"## Goal"},
		},
		{
			name:              "decision explicit closed without outcomes warns under validation.on-create=warn",
			validationMode:    "warn",
			title:             "Direct decision closed warn",
			issueType:         "decision",
			status:            "closed",
			description:       "## Context\nCompare stores",
			wantStderrSubstrs: []string{"## Decision", "## Rationale", "## Alternatives Considered"},
			forbidStderr:      []string{"## Context"},
		},
		{
			name:           "spike omitted status with goal only emits no warning under validation.on-create=warn",
			validationMode: "warn",
			title:          "Direct spike open warn",
			issueType:      "spike",
			description:    "## Goal\nBenchmark stores",
		},
		{
			name:         "decision explicit closed with complete outcomes passes --validate",
			title:        "Direct decision closed complete",
			issueType:    "decision",
			status:       "closed",
			description:  "## Context\nCompare stores\n## Decision\nRedis\n## Rationale\nLow latency\n## Alternatives Considered\nMemcached",
			validateFlag: true,
		},
		{
			name:         "spike explicit closed with complete outcomes passes --validate",
			title:        "Direct spike closed complete",
			issueType:    "spike",
			status:       "closed",
			description:  "## Goal\nBenchmark stores\n## Findings\nRedis won",
			validateFlag: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetFlags()
			mode := tt.validationMode
			if mode == "" {
				mode = "none"
			}
			config.Set("validation.on-create", mode)

			if err := createCmd.Flags().Set("type", tt.issueType); err != nil {
				t.Fatalf("set --type: %v", err)
			}
			if err := createCmd.Flags().Set("description", tt.description); err != nil {
				t.Fatalf("set --description: %v", err)
			}
			if err := createCmd.Flags().Set("dry-run", "true"); err != nil {
				t.Fatalf("set --dry-run: %v", err)
			}
			if tt.status != "" {
				if err := createCmd.Flags().Set("status", tt.status); err != nil {
					t.Fatalf("set --status: %v", err)
				}
			}
			if tt.validateFlag {
				if err := createCmd.Flags().Set("validate", "true"); err != nil {
					t.Fatalf("set --validate: %v", err)
				}
			}

			var runErr error
			stderr := captureStderr(t, func() {
				runErr = createCmd.RunE(createCmd, []string{tt.title})
			})
			if (runErr != nil) != tt.wantErr {
				t.Fatalf("createCmd.RunE err = %v, wantErr %v (stderr=%q)", runErr, tt.wantErr, stderr)
			}
			if len(tt.wantStderrSubstrs) == 0 && stderr != "" {
				t.Errorf("unexpected stderr = %q, want empty", stderr)
			}
			for _, sub := range tt.wantStderrSubstrs {
				if !strings.Contains(stderr, sub) {
					t.Errorf("stderr = %q, missing %q", stderr, sub)
				}
			}
			for _, sub := range tt.forbidStderr {
				if strings.Contains(stderr, sub) {
					t.Errorf("stderr = %q, unexpectedly mentioned %q", stderr, sub)
				}
			}
			if !tt.wantErr && tt.validationMode != "warn" {
				built := buildCreateIssue(createIssueParams{
					Title:         tt.title,
					IssueType:     types.IssueType(tt.issueType).Normalize(),
					Description:   tt.description,
					InitialStatus: tt.status,
				})
				if lintErr := validation.LintIssue(built); lintErr != nil {
					t.Errorf("accepted direct issue failed subsequent LintIssue: %v", lintErr)
				}
			}
		})
	}
}
