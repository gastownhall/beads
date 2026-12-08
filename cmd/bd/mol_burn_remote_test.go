package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// burnRemoteStore is a network client of a remote bd serve (`bd connect`): it
// serves the deletion role and, like the HTTP backend, refuses
// RunInTransaction.
type burnRemoteStore struct {
	storage.DoltStorage
	deleter      *burnRecordingDeleter
	transactions int
	// rows answers GetIssue with the full row; reads records each id read.
	rows  map[string]*types.Issue
	reads []string
}

func (s *burnRemoteStore) GetIssue(_ context.Context, id string) (*types.Issue, error) {
	s.reads = append(s.reads, id)
	row, ok := s.rows[id]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return row, nil
}

// SearchIssues answers the exact-id lookup ResolvePartialID starts with.
func (s *burnRemoteStore) SearchIssues(_ context.Context, _ string, filter types.IssueFilter) ([]*types.Issue, error) {
	var out []*types.Issue
	for _, id := range filter.IDs {
		if row, ok := s.rows[id]; ok {
			out = append(out, row)
		}
	}
	return out, nil
}

func (*burnRemoteStore) IsRemoteBackendStore() bool { return true }

func (s *burnRemoteStore) RunInTransaction(context.Context, string, func(storage.Transaction) error) error {
	s.transactions++
	return &storage.ErrUnsupported{Op: "RunInTransaction", Backend: "http"}
}

func (s *burnRemoteStore) Deleter() (issueops.Deleter, error) { return s.deleter, nil }

type burnRecordingDeleter struct {
	requests []issueops.DeleteRequest
	fail     error
}

func (d *burnRecordingDeleter) Delete(_ context.Context, req issueops.DeleteRequest) (issueops.DeleteResult, error) {
	d.requests = append(d.requests, req)
	if d.fail != nil {
		return issueops.DeleteResult{}, d.fail
	}
	ids := slices.Clone(req.IDs)
	slices.Sort(ids)
	return issueops.DeleteResult{Deleted: len(ids), DeletedIDs: ids}, nil
}

// TestBurnWispsRemoteBackendUsesDeleter pins OSS-2: on an HTTP-backed
// workspace `bd mol burn <wisp-molecule>` burned through RunInTransaction,
// which the http backend refuses. It must go through the deletion role in ONE
// request, so the served side removes the whole wisp set or none of it.
func TestBurnWispsRemoteBackendUsesDeleter(t *testing.T) {
	ctx := context.Background()
	s := &burnRemoteStore{deleter: &burnRecordingDeleter{}}

	ids := []string{"bd-wisp-m", "bd-wisp-m.2", "bd-wisp-m.1"}
	result, err := burnWisps(ctx, s, ids, "worker")
	if err != nil {
		t.Fatalf("burnWisps on a remote backend: %v", err)
	}
	if s.transactions != 0 {
		t.Errorf("burnWisps opened %d transaction(s) on a remote backend, want 0", s.transactions)
	}
	if got := len(s.deleter.requests); got != 1 {
		t.Fatalf("deletion requests = %d, want exactly 1 (one atomic request)", got)
	}
	req := s.deleter.requests[0]
	if !slices.Equal(req.IDs, ids) {
		t.Errorf("request ids = %v, want %v", req.IDs, ids)
	}
	if req.Actor != "worker" {
		t.Errorf("request actor = %q, want worker", req.Actor)
	}
	// The transactional path deletes each wisp unconditionally: a burn is
	// forced, never cascaded beyond the ids the molecule resolved, never a
	// preview.
	if !req.Force || req.Cascade || req.DryRun || req.ExpectedVersion != nil {
		t.Errorf("request = %+v, want Force only", req)
	}
	if result.DeletedCount != len(ids) || !slices.Equal(result.DeletedIDs, ids) {
		t.Errorf("result = %+v, want all %d ids in request order", result, len(ids))
	}
}

func TestBurnWispsRemoteBackendEmptyIsNoop(t *testing.T) {
	s := &burnRemoteStore{deleter: &burnRecordingDeleter{}}
	result, err := burnWisps(context.Background(), s, nil, "worker")
	if err != nil {
		t.Fatalf("burnWisps(nil): %v", err)
	}
	if result.DeletedCount != 0 || len(s.deleter.requests) != 0 || s.transactions != 0 {
		t.Errorf("empty burn: result=%+v requests=%d transactions=%d, want a no-op", result, len(s.deleter.requests), s.transactions)
	}
}

func TestBurnWispsRemoteBackendPropagatesRefusal(t *testing.T) {
	refusal := errors.New("not found: bd-gone")
	s := &burnRemoteStore{deleter: &burnRecordingDeleter{fail: refusal}}
	if _, err := burnWisps(context.Background(), s, []string{"bd-gone", "bd-w"}, "worker"); !errors.Is(err, refusal) {
		t.Fatalf("burnWisps error = %v, want the role's refusal", err)
	}
}

// TestHydrateRemoteSubgraphEphemeral pins the second half of OSS-2: the served
// dependents listing projects each child shallowly, without its Ephemeral
// flag, so a wisp molecule's steps looked durable and the burn deleted its
// root alone. Members read as non-ephemeral are re-read in full; a durable
// member stays durable, so it is still kept out of the burn.
func TestHydrateRemoteSubgraphEphemeral(t *testing.T) {
	root := &types.Issue{ID: "bd-wm", Ephemeral: true}
	step := &types.Issue{ID: "bd-wm.1"}       // a wisp, flag lost in the listing
	durable := &types.Issue{ID: "bd-durable"} // a durable member bonded in
	flagged := &types.Issue{ID: "bd-wm.2", Ephemeral: true}
	subgraph := &TemplateSubgraph{Root: root, Issues: []*types.Issue{root, step, durable, flagged}}
	s := &burnRemoteStore{rows: map[string]*types.Issue{
		"bd-wm.1":    {ID: "bd-wm.1", Ephemeral: true},
		"bd-durable": {ID: "bd-durable"},
	}}

	if err := hydrateRemoteSubgraphEphemeral(context.Background(), s, subgraph); err != nil {
		t.Fatalf("hydrate: %v", err)
	}
	if !step.Ephemeral {
		t.Error("bd-wm.1 is still non-ephemeral after hydration")
	}
	if durable.Ephemeral {
		t.Error("bd-durable became ephemeral")
	}
	if want := []string{"bd-wm.1", "bd-durable"}; !slices.Equal(s.reads, want) {
		t.Errorf("re-read %v, want only the members read as non-ephemeral %v", s.reads, want)
	}
}

func TestHydrateRemoteSubgraphEphemeralLocalIsNoop(t *testing.T) {
	root := &types.Issue{ID: "bd-wm", Ephemeral: true}
	durable := &types.Issue{ID: "bd-durable"}
	subgraph := &TemplateSubgraph{Root: root, Issues: []*types.Issue{root, durable}}
	local := &burnLocalStore{}
	if err := hydrateRemoteSubgraphEphemeral(context.Background(), local, subgraph); err != nil {
		t.Fatalf("hydrate: %v", err)
	}
	if durable.Ephemeral {
		t.Error("a local store's subgraph was rewritten")
	}
}

// burnLocalStore is a store that is not a remote backend; any read panics
// through the nil embedded interface, which is the assertion.
type burnLocalStore struct{ storage.DoltStorage }

// withBurnGlobals points the command globals burnMultipleMolecules reads at s
// for one test and restores them afterwards.
func withBurnGlobals(t *testing.T, s storage.DoltStorage, json bool) {
	t.Helper()
	oldStore, oldJSON := store, jsonOutput
	store, jsonOutput = s, json
	t.Cleanup(func() { store, jsonOutput = oldStore, oldJSON })
}

// TestBurnMultipleMoleculesWispFailureCounts pins the multi-id half of the
// #8723 review: when the wisp batch fails (a server without issues.delete,
// more wisps than one request carries, an id deleted meanwhile) the command
// reported failed_count 0, printed "Burned N molecule(s)" and exited 0.
func TestBurnMultipleMoleculesWispFailureCounts(t *testing.T) {
	rows := map[string]*types.Issue{
		"bd-a": {ID: "bd-a", Ephemeral: true},
		"bd-b": {ID: "bd-b", Ephemeral: true},
	}
	refusal := errors.New("server refused the delete")

	t.Run("json", func(t *testing.T) {
		s := &burnRemoteStore{rows: rows, deleter: &burnRecordingDeleter{fail: refusal}}
		withBurnGlobals(t, s, true)
		out, err := captureStdoutWithError(t, func() error {
			return burnMultipleMolecules(context.Background(), []string{"bd-a", "bd-b"}, false, true)
		})
		if code, ok := exitCodeFromError(err); !ok || code == 0 {
			t.Errorf("burn error = %v, want a non-zero exit", err)
		}
		var got BatchBurnResult
		if jerr := json.Unmarshal([]byte(out), &got); jerr != nil {
			t.Fatalf("stdout is not a BatchBurnResult: %v\n%s", jerr, out)
		}
		if got.FailedCount != 2 || got.TotalDeleted != 0 || len(got.Results) != 0 {
			t.Errorf("result = %+v, want failed_count 2 and nothing deleted", got)
		}
		if !slices.ContainsFunc(got.Errors, func(e string) bool { return strings.Contains(e, refusal.Error()) }) {
			t.Errorf("errors = %v, want the refusal", got.Errors)
		}
	})

	t.Run("text", func(t *testing.T) {
		s := &burnRemoteStore{rows: rows, deleter: &burnRecordingDeleter{fail: refusal}}
		withBurnGlobals(t, s, false)
		out, err := captureStdoutWithError(t, func() error {
			return burnMultipleMolecules(context.Background(), []string{"bd-a", "bd-b"}, false, true)
		})
		if code, ok := exitCodeFromError(err); !ok || code == 0 {
			t.Errorf("burn error = %v, want a non-zero exit", err)
		}
		if !strings.Contains(out, "Burned 0 molecule(s)") || !strings.Contains(out, "2 failed") {
			t.Errorf("stdout = %q, want 0 burned and 2 failed", out)
		}
	})

	t.Run("success exits zero", func(t *testing.T) {
		s := &burnRemoteStore{rows: rows, deleter: &burnRecordingDeleter{}}
		withBurnGlobals(t, s, true)
		out, err := captureStdoutWithError(t, func() error {
			return burnMultipleMolecules(context.Background(), []string{"bd-a", "bd-b"}, false, true)
		})
		if err != nil {
			t.Fatalf("burn: %v", err)
		}
		var got BatchBurnResult
		if jerr := json.Unmarshal([]byte(out), &got); jerr != nil {
			t.Fatalf("stdout is not a BatchBurnResult: %v\n%s", jerr, out)
		}
		if got.FailedCount != 0 || got.TotalDeleted != 2 || len(got.Errors) != 0 {
			t.Errorf("result = %+v, want 2 deleted and no failure", got)
		}
	})
}

// TestFinishBatchBurnExitsNonZeroOnlyOnAFailedBurn pins the report both
// routes (direct and proxied) share: an id that failed to resolve is counted
// but was never attempted, so it alone keeps exit 0, as before; a failed burn
// attempt exits non-zero after the report.
func TestFinishBatchBurnExitsNonZeroOnlyOnAFailedBurn(t *testing.T) {
	withBurnGlobals(t, nil, true)

	unresolved := BatchBurnResult{Results: []BurnResult{}, FailedCount: 1}
	if _, err := captureStdoutWithError(t, func() error { return finishBatchBurn(unresolved, 1) }); err != nil {
		t.Errorf("resolve failure only: err = %v, want exit 0", err)
	}

	failed := BatchBurnResult{Results: []BurnResult{}}
	failed.recordFailure(3, errors.New("boom"))
	out, err := captureStdoutWithError(t, func() error { return finishBatchBurn(failed, 0) })
	if code, ok := exitCodeFromError(err); !ok || code != 1 {
		t.Errorf("failed burn: err = %v, want exit 1", err)
	}
	if !strings.Contains(out, `"failed_count": 3`) || !strings.Contains(out, "boom") {
		t.Errorf("failed burn report = %s, want failed_count 3 and the error", out)
	}
}
