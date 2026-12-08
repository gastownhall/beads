package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// squashRemoteStore is a network client of a remote bd serve (`bd connect`):
// it refuses RunInTransaction, as the HTTP backend does, and serves the
// lifecycle and deletion roles, recording every request.
type squashRemoteStore struct {
	storage.DoltStorage
	lifecycle    *squashRecordingLifecycle
	deleter      *burnRecordingDeleter
	transactions int
}

func (*squashRemoteStore) IsRemoteBackendStore() bool { return true }

func (s *squashRemoteStore) RunInTransaction(context.Context, string, func(storage.Transaction) error) error {
	s.transactions++
	return &storage.ErrUnsupported{Op: "RunInTransaction", Backend: "http"}
}

func (s *squashRemoteStore) IssueLifecycle() (issueops.Lifecycle, error) { return s.lifecycle, nil }
func (s *squashRemoteStore) Deleter() (issueops.Deleter, error)          { return s.deleter, nil }

type squashRecordingLifecycle struct {
	issueops.Lifecycle
	calls   []string
	creates []issueops.CreateRequest
	closes  []issueops.CloseRequest
	updates []issueops.UpdateRequest
	// updateErr answers Update; the HTTP backend answers a plane move to a
	// server without issues.update.persistence with a capability refusal.
	updateErr error
}

func (l *squashRecordingLifecycle) Create(_ context.Context, req issueops.CreateRequest) (issueops.CreateResult, error) {
	l.calls = append(l.calls, "create")
	l.creates = append(l.creates, req)
	created := *req.Issue
	created.ID = "bd-digest"
	return issueops.CreateResult{Issue: &created}, nil
}

func (l *squashRecordingLifecycle) Close(_ context.Context, req issueops.CloseRequest) (issueops.CloseResult, error) {
	l.calls = append(l.calls, "close "+req.IssueID)
	l.closes = append(l.closes, req)
	return issueops.CloseResult{Changed: true}, nil
}

func (l *squashRecordingLifecycle) Update(_ context.Context, req issueops.UpdateRequest) (issueops.UpdateResult, error) {
	l.calls = append(l.calls, "update "+req.IssueID)
	l.updates = append(l.updates, req)
	if l.updateErr != nil {
		return issueops.UpdateResult{}, l.updateErr
	}
	return issueops.UpdateResult{Changed: true}, nil
}

func newSquashRemoteStore() *squashRemoteStore {
	return &squashRemoteStore{lifecycle: &squashRecordingLifecycle{}, deleter: &burnRecordingDeleter{}}
}

func squashFixture() (*types.Issue, []*types.Issue) {
	root := &types.Issue{ID: "bd-wm", Title: "Wisp molecule", Priority: 1, Ephemeral: true}
	children := []*types.Issue{
		{ID: "bd-wm.1", Title: "step one", Status: types.StatusClosed, Ephemeral: true, Description: "first step text", CloseReason: "done"},
		{ID: "bd-wm.2", Title: "step two", Status: types.StatusOpen, Ephemeral: true, Description: "second step text"},
	}
	return root, children
}

// TestSquashMoleculeRemoteBackend pins the 1.4.1 squash fix: on an
// HTTP-backed workspace squashMolecule opened a client-side transaction, which
// the http backend refuses. Over the roles it creates the digest under the
// root, closes it, deletes the wisps in ONE forced, non-cascaded request, and
// then closes and promotes the wisp root.
func TestSquashMoleculeRemoteBackend(t *testing.T) {
	ctx := context.Background()
	s := newSquashRemoteStore()
	root, children := squashFixture()

	result, err := squashMolecule(ctx, s, root, children, false, "", "worker")
	if err != nil {
		t.Fatalf("squashMolecule on a remote backend: %v", err)
	}
	if s.transactions != 0 {
		t.Errorf("squash opened %d transaction(s) on a remote backend, want 0", s.transactions)
	}
	l := s.lifecycle
	if want := []string{"create", "close bd-digest", "close bd-wm", "update bd-wm"}; !slices.Equal(l.calls, want) {
		t.Fatalf("lifecycle calls = %v, want %v", l.calls, want)
	}

	create := l.creates[0]
	if create.ParentID != "bd-wm" || create.Actor != "worker" {
		t.Errorf("digest create parent=%q actor=%q, want bd-wm/worker", create.ParentID, create.Actor)
	}
	digest := create.Issue
	if digest.Title != "Digest: Wisp molecule" || digest.Ephemeral || digest.IssueType != types.TypeTask || digest.Priority != 1 {
		t.Errorf("digest = %+v", digest)
	}
	for _, text := range []string{"first step text", "second step text", "*Outcome: done*", "**Completed**: 1/2"} {
		if !strings.Contains(digest.Description, text) {
			t.Errorf("digest description lacks %q:\n%s", text, digest.Description)
		}
	}
	// The create wire carries no close reason, so the digest is closed by the
	// lifecycle's own verb with the reason a local squash stores on it.
	if c := l.closes[0]; c.Reason != "Squashed from 2 wisps" || !c.Force {
		t.Errorf("digest close = %+v", c)
	}

	if got := len(s.deleter.requests); got != 1 {
		t.Fatalf("deletion requests = %d, want exactly 1", got)
	}
	del := s.deleter.requests[0]
	if !slices.Equal(del.IDs, []string{"bd-wm.1", "bd-wm.2"}) || !del.Force || del.Cascade || del.DryRun || del.Actor != "worker" {
		t.Errorf("delete request = %+v, want the two wisps, forced, not cascaded", del)
	}

	if c := l.closes[1]; c.Reason != "Squashed: 2 steps → digest bd-digest" || !c.Force {
		t.Errorf("root close = %+v", c)
	}
	if u := l.updates[0]; !u.Patch.Persistence.Set || u.Patch.Persistence.Value != issueops.PersistenceModePersistent {
		t.Errorf("root update = %+v, want the plane move to persistent", u)
	}

	if result.DigestID != "bd-digest" || result.SquashedCount != 2 || result.DeletedCount != 2 ||
		!result.WispSquash || result.KeptChildren || !slices.Equal(result.SquashedIDs, []string{"bd-wm.1", "bd-wm.2"}) {
		t.Errorf("result = %+v", result)
	}
}

// TestSquashMoleculeRemoteKeepChildrenDurableRoot: --keep-children deletes
// nothing, and a durable root is neither closed nor moved.
func TestSquashMoleculeRemoteKeepChildrenDurableRoot(t *testing.T) {
	s := newSquashRemoteStore()
	root, children := squashFixture()
	root.Ephemeral = false
	result, err := squashMolecule(context.Background(), s, root, children, true, "agent summary", "worker")
	if err != nil {
		t.Fatalf("squashMolecule: %v", err)
	}
	if len(s.deleter.requests) != 0 {
		t.Errorf("--keep-children sent %d deletion request(s)", len(s.deleter.requests))
	}
	if want := []string{"create", "close bd-digest"}; !slices.Equal(s.lifecycle.calls, want) {
		t.Errorf("lifecycle calls = %v, want %v", s.lifecycle.calls, want)
	}
	if got := s.lifecycle.creates[0].Issue.Description; got != "agent summary" {
		t.Errorf("digest description = %q, want the --summary text", got)
	}
	if result.DeletedCount != 0 || !result.KeptChildren || result.WispSquash {
		t.Errorf("result = %+v", result)
	}
}

// TestSquashMoleculeRemoteRootStaysWispWithoutPlaneMove: a server that does
// not advertise issues.update.persistence cannot take the root off the wisp
// plane. Everything else the squash did stands; the root stays a closed wisp
// and the command still succeeds.
func TestSquashMoleculeRemoteRootStaysWispWithoutPlaneMove(t *testing.T) {
	s := newSquashRemoteStore()
	s.lifecycle.updateErr = &issueops.ErrUnsupported{Op: "updateIssue", Backend: "http", Capability: "issues.update.persistence"}
	root, children := squashFixture()
	result, err := squashMolecule(context.Background(), s, root, children, false, "", "worker")
	if err != nil {
		t.Fatalf("squashMolecule: %v", err)
	}
	if !result.WispSquash || result.DeletedCount != 2 {
		t.Errorf("result = %+v", result)
	}
}

// TestSquashMoleculeRemoteDeleteRefusalStops: a refused deletion fails the
// squash before the root is touched.
func TestSquashMoleculeRemoteDeleteRefusalStops(t *testing.T) {
	s := newSquashRemoteStore()
	refusal := errors.New("not found: bd-wm.2")
	s.deleter.fail = refusal
	root, children := squashFixture()
	if _, err := squashMolecule(context.Background(), s, root, children, false, "", "worker"); !errors.Is(err, refusal) {
		t.Fatalf("squash error = %v, want the deletion refusal", err)
	}
	if want := []string{"create", "close bd-digest"}; !slices.Equal(s.lifecycle.calls, want) {
		t.Errorf("lifecycle calls = %v, want %v (root untouched)", s.lifecycle.calls, want)
	}
}
