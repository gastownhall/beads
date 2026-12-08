package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// squashRemoteStore is a network client of a remote bd serve (`bd connect`):
// it refuses RunInTransaction, as the HTTP backend does, and serves the
// lifecycle and deletion roles over one shared row set, recording every
// request, so a test can see what a squash left behind.
type squashRemoteStore struct {
	storage.DoltStorage
	lifecycle    *squashRecordingLifecycle
	deleter      *squashRecordingDeleter
	transactions int
	// live holds the rows that exist; a create adds one, a delete removes.
	live    map[string]bool
	minted  int
	digests []string
	gets    []string
	getErr  error
}

func (*squashRemoteStore) IsRemoteBackendStore() bool { return true }

func (s *squashRemoteStore) RunInTransaction(context.Context, string, func(storage.Transaction) error) error {
	s.transactions++
	return &storage.ErrUnsupported{Op: "RunInTransaction", Backend: "http"}
}

// getErr answers GetIssue instead of the rows when set.
func (s *squashRemoteStore) GetIssue(_ context.Context, id string) (*types.Issue, error) {
	s.gets = append(s.gets, id)
	if s.getErr != nil {
		return nil, s.getErr
	}
	if !s.live[id] {
		return nil, fmt.Errorf("%w: issue %s", issueops.ErrNotFound, id)
	}
	return &types.Issue{ID: id}, nil
}

func (s *squashRemoteStore) IssueLifecycle() (issueops.Lifecycle, error) { return s.lifecycle, nil }
func (s *squashRemoteStore) Deleter() (issueops.Deleter, error)          { return s.deleter, nil }

type squashRecordingDeleter struct {
	store    *squashRemoteStore
	requests []issueops.DeleteRequest
	// fail answers a request with an error; nil lets it through.
	fail func(issueops.DeleteRequest) error
	// failAfter answers a request with an error AFTER applying it: a
	// timeout or reset once the server has committed.
	failAfter func(issueops.DeleteRequest) error
}

func (d *squashRecordingDeleter) Delete(_ context.Context, req issueops.DeleteRequest) (issueops.DeleteResult, error) {
	d.requests = append(d.requests, req)
	if d.fail != nil {
		if err := d.fail(req); err != nil {
			return issueops.DeleteResult{}, err
		}
	}
	for _, id := range req.IDs {
		if !d.store.live[id] {
			return issueops.DeleteResult{}, errors.New("not found: " + id)
		}
	}
	if !req.DryRun {
		for _, id := range req.IDs {
			delete(d.store.live, id)
		}
	}
	if d.failAfter != nil {
		if err := d.failAfter(req); err != nil {
			return issueops.DeleteResult{}, err
		}
	}
	return issueops.DeleteResult{Deleted: len(req.IDs), DeletedIDs: slices.Clone(req.IDs)}, nil
}

type squashRecordingLifecycle struct {
	issueops.Lifecycle
	store   *squashRemoteStore
	calls   []string
	creates []issueops.CreateRequest
	closes  []issueops.CloseRequest
	updates []issueops.UpdateRequest
	// closeErr answers a Close of the named issue.
	closeErr map[string]error
	// updateErr answers Update; the HTTP backend answers a plane move to a
	// server without issues.update.persistence with a capability refusal.
	updateErr error
}

func (l *squashRecordingLifecycle) Create(_ context.Context, req issueops.CreateRequest) (issueops.CreateResult, error) {
	l.calls = append(l.calls, "create")
	l.creates = append(l.creates, req)
	l.store.minted++
	created := *req.Issue
	created.ID = fmt.Sprintf("bd-digest-%d", l.store.minted)
	l.store.live[created.ID] = true
	l.store.digests = append(l.store.digests, created.ID)
	return issueops.CreateResult{Issue: &created}, nil
}

func (l *squashRecordingLifecycle) Close(_ context.Context, req issueops.CloseRequest) (issueops.CloseResult, error) {
	l.calls = append(l.calls, "close "+req.IssueID)
	l.closes = append(l.closes, req)
	if err := l.closeErr[req.IssueID]; err != nil {
		return issueops.CloseResult{}, err
	}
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
	s := &squashRemoteStore{live: map[string]bool{"bd-wm": true, "bd-wm.1": true, "bd-wm.2": true}}
	s.lifecycle = &squashRecordingLifecycle{store: s, closeErr: map[string]error{}}
	s.deleter = &squashRecordingDeleter{store: s}
	return s
}

// liveDigests are the digests a squash created that still exist.
func (s *squashRemoteStore) liveDigests() []string {
	var out []string
	for _, id := range s.digests {
		if s.live[id] {
			out = append(out, id)
		}
	}
	return out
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
// the http backend refuses. Over the roles it previews the wisp deletion,
// creates the digest under the root, closes it, deletes the wisps in ONE
// forced, non-cascaded request, and then closes and promotes the wisp root.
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
	if want := []string{"create", "close bd-digest-1", "close bd-wm", "update bd-wm"}; !slices.Equal(l.calls, want) {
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

	// A dry run first, then the one real deletion.
	if got := len(s.deleter.requests); got != 2 {
		t.Fatalf("deletion requests = %d, want the preview and exactly 1 deletion", got)
	}
	for i, del := range s.deleter.requests {
		if !slices.Equal(del.IDs, []string{"bd-wm.1", "bd-wm.2"}) || !del.Force || del.Cascade || del.DryRun != (i == 0) || del.Actor != "worker" {
			t.Errorf("delete request %d = %+v, want the two wisps, forced, not cascaded, dry run first", i, del)
		}
	}

	if c := l.closes[1]; c.Reason != "Squashed: 2 steps → digest bd-digest-1" || !c.Force {
		t.Errorf("root close = %+v", c)
	}
	if u := l.updates[0]; !u.Patch.Persistence.Set || u.Patch.Persistence.Value != issueops.PersistenceModePersistent {
		t.Errorf("root update = %+v, want the plane move to persistent", u)
	}

	if result.DigestID != "bd-digest-1" || result.SquashedCount != 2 || result.DeletedCount != 2 ||
		!result.WispSquash || result.KeptChildren || !slices.Equal(result.SquashedIDs, []string{"bd-wm.1", "bd-wm.2"}) {
		t.Errorf("result = %+v", result)
	}
	if s.live["bd-wm.1"] || s.live["bd-wm.2"] || !slices.Equal(s.liveDigests(), []string{"bd-digest-1"}) {
		t.Errorf("after the squash live=%v, want the wisps gone and one digest", s.live)
	}
}

// TestSquashMoleculeRemoteKeepChildrenDurableRoot: --keep-children deletes
// nothing (and previews nothing), and a durable root is neither closed nor
// moved.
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
	if want := []string{"create", "close bd-digest-1"}; !slices.Equal(s.lifecycle.calls, want) {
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

// TestSquashMoleculeRemotePreviewRefusalWritesNothing: a deletion the server
// would refuse (the 1000-id cap, a server without issues.delete, a missing
// wisp) is found by the dry run, before the digest exists.
func TestSquashMoleculeRemotePreviewRefusalWritesNothing(t *testing.T) {
	s := newSquashRemoteStore()
	refusal := &issueops.ErrUnsupported{Op: "deleteIssues", Backend: "http", Capability: "issues.delete"}
	s.deleter.fail = func(issueops.DeleteRequest) error { return refusal }
	root, children := squashFixture()
	_, err := squashMolecule(context.Background(), s, root, children, false, "", "worker")
	if !errors.Is(err, refusal) || !strings.Contains(err.Error(), "nothing was written") {
		t.Fatalf("squash error = %v, want the preview's refusal, saying nothing was written", err)
	}
	if len(s.lifecycle.calls) != 0 || len(s.digests) != 0 {
		t.Errorf("a refused preview still wrote: calls=%v digests=%v", s.lifecycle.calls, s.digests)
	}
}

// TestSquashMoleculeRemoteUndoesDigestOnFailure: a failure at step 2 (closing
// the digest) or step 3 (deleting the wisps) deletes the digest step 1
// created, so the molecule is as it was, and says so.
func TestSquashMoleculeRemoteUndoesDigestOnFailure(t *testing.T) {
	for _, step := range []string{"close digest", "delete wisps"} {
		t.Run(step, func(t *testing.T) {
			s := newSquashRemoteStore()
			stepErr := errors.New("server said no")
			if step == "close digest" {
				s.lifecycle.closeErr["bd-digest-1"] = stepErr
			} else {
				s.deleter.fail = func(req issueops.DeleteRequest) error {
					if !req.DryRun && slices.Contains(req.IDs, "bd-wm.1") {
						return stepErr
					}
					return nil
				}
			}
			root, children := squashFixture()
			_, err := squashMolecule(context.Background(), s, root, children, false, "", "worker")
			if !errors.Is(err, stepErr) || !strings.Contains(err.Error(), "digest bd-digest-1 removed") {
				t.Fatalf("squash error = %v, want the step's error and the digest's removal", err)
			}
			if got := s.liveDigests(); len(got) != 0 {
				t.Errorf("digest left behind: %v", got)
			}
			if !s.live["bd-wm.1"] || !s.live["bd-wm.2"] || slices.Contains(s.lifecycle.calls, "close bd-wm") {
				t.Errorf("molecule touched: live=%v calls=%v", s.live, s.lifecycle.calls)
			}
		})
	}
}

// TestSquashMoleculeRemoteUndoFailureReportsBoth: when removing the digest
// fails too, both errors are reported and the digest is named.
func TestSquashMoleculeRemoteUndoFailureReportsBoth(t *testing.T) {
	s := newSquashRemoteStore()
	stepErr := errors.New("close refused")
	undoErr := errors.New("delete refused")
	s.lifecycle.closeErr["bd-digest-1"] = stepErr
	s.deleter.fail = func(req issueops.DeleteRequest) error {
		if slices.Contains(req.IDs, "bd-digest-1") {
			return undoErr
		}
		return nil
	}
	root, children := squashFixture()
	_, err := squashMolecule(context.Background(), s, root, children, false, "", "worker")
	if err == nil || !errors.Is(err, stepErr) || !strings.Contains(err.Error(), undoErr.Error()) ||
		!strings.Contains(err.Error(), "bd-digest-1") {
		t.Fatalf("squash error = %v, want both errors and the digest id", err)
	}
}

// TestSquashMoleculeRemoteRetryAfterFailureMakesOneDigest: a squash that
// failed at the wisp deletion, run again, ends with exactly one digest.
// Before the undo it left the first digest behind and the retry made a
// second.
func TestSquashMoleculeRemoteRetryAfterFailureMakesOneDigest(t *testing.T) {
	s := newSquashRemoteStore()
	failOnce := true
	s.deleter.fail = func(req issueops.DeleteRequest) error {
		if !req.DryRun && slices.Contains(req.IDs, "bd-wm.1") && failOnce {
			failOnce = false
			return errors.New("transient")
		}
		return nil
	}
	root, children := squashFixture()
	if _, err := squashMolecule(context.Background(), s, root, children, false, "", "worker"); err == nil {
		t.Fatal("first squash succeeded, want the injected failure")
	}
	if _, err := squashMolecule(context.Background(), s, root, children, false, "", "worker"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got := s.liveDigests(); len(got) != 1 {
		t.Errorf("digests after a failed squash and a retry = %v, want exactly one", got)
	}
}

// TestSquashMoleculeRemoteLateFailureSaysWhatHappened: a failure at step 4 or
// 5 comes after the wisps are deleted, so it cannot be undone; the error says
// what already happened.
func TestSquashMoleculeRemoteLateFailureSaysWhatHappened(t *testing.T) {
	for _, step := range []string{"close root", "promote root"} {
		t.Run(step, func(t *testing.T) {
			s := newSquashRemoteStore()
			stepErr := errors.New("server said no")
			if step == "close root" {
				s.lifecycle.closeErr["bd-wm"] = stepErr
			} else {
				s.lifecycle.updateErr = stepErr
			}
			root, children := squashFixture()
			_, err := squashMolecule(context.Background(), s, root, children, false, "", "worker")
			if !errors.Is(err, stepErr) || !strings.Contains(err.Error(), "digest bd-digest-1 was created and 2 wisp(s) deleted") {
				t.Fatalf("squash error = %v, want the step's error and what already happened", err)
			}
			if got := s.liveDigests(); !slices.Equal(got, []string{"bd-digest-1"}) {
				t.Errorf("digests = %v, want the one kept", got)
			}
		})
	}
}

func isWispDelete(req issueops.DeleteRequest) bool {
	return !req.DryRun && slices.Contains(req.IDs, "bd-wm.1")
}

// TestSquashMoleculeRemoteDeleteCommittedDespiteError: the wisp delete went
// through but its answer was lost (504, timeout, reset). The squash must not
// undo the digest — that left neither wisps nor digest, said "the molecule
// is unchanged", and kept the root an open wisp. It reads a wisp back, finds
// it gone, keeps the digest and completes the root.
func TestSquashMoleculeRemoteDeleteCommittedDespiteError(t *testing.T) {
	s := newSquashRemoteStore()
	s.deleter.failAfter = func(req issueops.DeleteRequest) error {
		if isWispDelete(req) {
			return errors.New("504 gateway timeout")
		}
		return nil
	}
	root, children := squashFixture()
	result, err := squashMolecule(context.Background(), s, root, children, false, "", "worker")
	if err != nil {
		t.Fatalf("squash error = %v, want the squash to complete", err)
	}
	if got := s.liveDigests(); !slices.Equal(got, []string{"bd-digest-1"}) {
		t.Errorf("digests = %v, want the one digest kept", got)
	}
	if !slices.Contains(s.lifecycle.calls, "close bd-wm") || !slices.Contains(s.lifecycle.calls, "update bd-wm") {
		t.Errorf("root not completed: calls=%v", s.lifecycle.calls)
	}
	if result.DeletedCount != 2 || !result.WispSquash {
		t.Errorf("result = %+v", result)
	}
}

// TestSquashMoleculeRemoteDeleteOutcomeUnknown: the delete failed and the
// read-back fails too, so nobody knows whether the wisps are gone. The
// digest is kept and the error says the outcome is unknown and names it.
func TestSquashMoleculeRemoteDeleteOutcomeUnknown(t *testing.T) {
	s := newSquashRemoteStore()
	s.deleter.failAfter = func(req issueops.DeleteRequest) error {
		if isWispDelete(req) {
			s.getErr = errors.New("connection reset")
			return errors.New("504 gateway timeout")
		}
		return nil
	}
	root, children := squashFixture()
	_, err := squashMolecule(context.Background(), s, root, children, false, "", "worker")
	if err == nil || !strings.Contains(err.Error(), "unknown outcome") || !strings.Contains(err.Error(), "bd-digest-1") {
		t.Fatalf("squash error = %v, want an unknown outcome naming the digest", err)
	}
	if got := s.liveDigests(); !slices.Equal(got, []string{"bd-digest-1"}) {
		t.Errorf("digests = %v, want the digest kept", got)
	}
	if slices.Contains(s.lifecycle.calls, "close bd-wm") {
		t.Errorf("root closed on an unknown outcome: calls=%v", s.lifecycle.calls)
	}
}

// TestSquashMoleculeRemoteNoDeleteCapabilityHintsKeepChildren: a server
// with deletion off (Beads Cloud's default) refuses the preview; the error
// points at --keep-children.
func TestSquashMoleculeRemoteNoDeleteCapabilityHintsKeepChildren(t *testing.T) {
	s := newSquashRemoteStore()
	s.deleter.fail = func(issueops.DeleteRequest) error {
		return &issueops.ErrUnsupported{Op: "deleteIssues", Backend: "http", Capability: "issues.delete"}
	}
	root, children := squashFixture()
	_, err := squashMolecule(context.Background(), s, root, children, false, "", "worker")
	if err == nil || !strings.Contains(err.Error(), "--keep-children") {
		t.Fatalf("squash error = %v, want a --keep-children hint", err)
	}
}
