package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient/wire"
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
	live map[string]bool
	// closed holds the rows a close went through for.
	closed  map[string]bool
	minted  int
	digests []string
	// reads records the ids of every read-back; readErr answers it instead
	// when set.
	reads   [][]string
	readErr error
}

func (*squashRemoteStore) IsRemoteBackendStore() bool { return true }

func (s *squashRemoteStore) RunInTransaction(context.Context, string, func(storage.Transaction) error) error {
	s.transactions++
	return &storage.ErrUnsupported{Op: "RunInTransaction", Backend: "http"}
}

func (s *squashRemoteStore) IssueLifecycle() (issueops.Lifecycle, error) { return s.lifecycle, nil }
func (s *squashRemoteStore) Deleter() (issueops.Deleter, error)          { return s.deleter, nil }
func (s *squashRemoteStore) BatchGetter() (issueops.BatchGetter, error) {
	return squashBatchGetter{s}, nil
}

// squashBatchGetter reads the live rows back in one snapshot, as the
// batchGetIssues role does: a missing id is a Missing entry, not an error.
type squashBatchGetter struct{ store *squashRemoteStore }

func (g squashBatchGetter) GetMany(_ context.Context, req issueops.GetManyRequest) (issueops.GetManyResult, error) {
	g.store.reads = append(g.store.reads, slices.Clone(req.IDs))
	if g.store.readErr != nil {
		return issueops.GetManyResult{}, g.store.readErr
	}
	out := issueops.GetManyResult{Issues: []*issueops.Issue{}, Missing: []string{}}
	for _, id := range req.IDs {
		if g.store.live[id] {
			out.Issues = append(out.Issues, &issueops.Issue{ID: id})
		} else {
			out.Missing = append(out.Missing, id)
		}
	}
	return out, nil
}

// servedRefusal is bd serve's own coded refusal of a request, as the http
// client decodes it: proof that the request applied nothing.
func servedRefusal(op string, status int, code string, sentinel error) error {
	return &wire.ProblemError{Op: op, ServerURL: "http://bd.test", Status: status, Code: code, Err: sentinel}
}

// gatewayAnswer is a non-2xx from something in front of bd serve, with no
// problem code, which the http client classifies by status alone. It says
// nothing about whether the request was applied.
func gatewayAnswer(status int) error {
	var sentinel error = wire.ErrServerFault
	switch status {
	case http.StatusServiceUnavailable:
		sentinel = wire.ErrBusy
	case http.StatusNotImplemented:
		sentinel = &issueops.ErrUnsupported{Op: "deleteIssues", Backend: "http"}
	}
	return &wire.ProblemError{Op: "deleteIssues", ServerURL: "http://bd.test", Status: status, Err: sentinel}
}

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
			// One missing id refuses the whole request, and nothing is
			// deleted.
			return issueops.DeleteResult{}, servedRefusal("deleteIssues", http.StatusNotFound, "not_found", fmt.Errorf("%w: %s", issueops.ErrNotFound, id))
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
	// createErr answers Create before the digest exists; createErrAfter
	// answers it AFTER: a timeout or reset once the server has committed.
	createErr      error
	createErrAfter error
	// closeErr answers a Close of the named issue.
	closeErr map[string]error
	// updateErr answers Update; the HTTP backend answers a plane move to a
	// server without issues.update.persistence with a capability refusal.
	updateErr error
}

func (l *squashRecordingLifecycle) Create(_ context.Context, req issueops.CreateRequest) (issueops.CreateResult, error) {
	l.calls = append(l.calls, "create")
	l.creates = append(l.creates, req)
	if l.createErr != nil {
		return issueops.CreateResult{}, l.createErr
	}
	l.store.minted++
	created := *req.Issue
	created.ID = fmt.Sprintf("bd-digest-%d", l.store.minted)
	l.store.live[created.ID] = true
	l.store.digests = append(l.store.digests, created.ID)
	if l.createErrAfter != nil {
		return issueops.CreateResult{}, l.createErrAfter
	}
	return issueops.CreateResult{Issue: &created}, nil
}

func (l *squashRecordingLifecycle) Close(_ context.Context, req issueops.CloseRequest) (issueops.CloseResult, error) {
	l.calls = append(l.calls, "close "+req.IssueID)
	l.closes = append(l.closes, req)
	if err := l.closeErr[req.IssueID]; err != nil {
		return issueops.CloseResult{}, err
	}
	l.store.closed[req.IssueID] = true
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
	s := &squashRemoteStore{live: map[string]bool{"bd-wm": true, "bd-wm.1": true, "bd-wm.2": true}, closed: map[string]bool{}}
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

// openDigests are the live digests no close went through for: ready work
// that a squash left behind.
func (s *squashRemoteStore) openDigests() []string {
	var out []string
	for _, id := range s.liveDigests() {
		if !s.closed[id] {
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

// TestSquashMoleculeRemoteDigestCreateRefusedWritesNothing: bd serve refused
// the digest create (step 1) with a coded 4xx, or busy, so nothing was written,
// and the error says so.
func TestSquashMoleculeRemoteDigestCreateRefusedWritesNothing(t *testing.T) {
	refusals := map[string]error{
		"invalid_argument": servedRefusal("createIssue", http.StatusBadRequest, "invalid_argument", issueops.ErrValidation),
		"busy":             servedRefusal("createIssue", http.StatusServiceUnavailable, "busy", wire.ErrBusy),
	}
	for name, refusal := range refusals {
		t.Run(name, func(t *testing.T) {
			s := newSquashRemoteStore()
			s.lifecycle.createErr = refusal
			root, children := squashFixture()
			_, err := squashMolecule(context.Background(), s, root, children, false, "", "worker")
			if !errors.Is(err, refusal) || !strings.Contains(err.Error(), "failed to create digest issue, nothing was written") {
				t.Fatalf("squash error = %v, want the refusal, saying nothing was written", err)
			}
			if want := []string{"create"}; !slices.Equal(s.lifecycle.calls, want) {
				t.Errorf("lifecycle calls = %v, want only the refused create", s.lifecycle.calls)
			}
			if len(s.deleter.requests) != 1 || !s.deleter.requests[0].DryRun {
				t.Errorf("deletion requests = %+v, want only the preview", s.deleter.requests)
			}
			if len(s.digests) != 0 || !s.live["bd-wm.1"] || !s.live["bd-wm.2"] {
				t.Errorf("after a refused create digests=%v live=%v, want no digest and the wisps kept", s.digests, s.live)
			}
		})
	}
}

// TestSquashMoleculeRemoteDigestCreateOutcomeUnknown: the digest create went
// through but its answer was lost (a gateway's 504, a reset, a timeout). The
// error said only that the create failed, though an open "Digest:" task now
// sat under the root as ready work, and a squash run again made a second
// digest beside it. The squash still stops there, with no digest id to go on
// with, but the error says a digest may exist and how to find and delete it
// first; doing that and squashing again leaves exactly one digest, closed.
func TestSquashMoleculeRemoteDigestCreateOutcomeUnknown(t *testing.T) {
	answers := map[string]error{
		"gateway 504":          gatewayAnswer(http.StatusGatewayTimeout),
		"gateway 502":          gatewayAnswer(http.StatusBadGateway),
		"gateway 503, no code": gatewayAnswer(http.StatusServiceUnavailable),
		"server fault":         servedRefusal("createIssue", http.StatusInternalServerError, "internal", wire.ErrServerFault),
		"db unavailable":       servedRefusal("createIssue", http.StatusServiceUnavailable, "db_unavailable", wire.ErrDBUnavailable),
		"connection reset":     errors.New("read tcp: connection reset by peer"),
		"client deadline":      context.DeadlineExceeded,
	}
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := newSquashRemoteStore()
			s.lifecycle.createErrAfter = answer
			root, children := squashFixture()
			_, err := squashMolecule(ctx, s, root, children, false, "", "worker")
			if !errors.Is(err, answer) || !strings.Contains(err.Error(), "creating the digest failed with an unknown outcome") {
				t.Fatalf("squash error = %v, want the answer and an unknown outcome", err)
			}
			for _, want := range []string{
				"a digest may have been created under bd-wm",
				"wait a minute, then run bd children bd-wm,",
				`delete any open "Digest: ..." task it lists (bd delete <digest> --force), and squash again`,
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("squash error = %v, want %q", err, want)
				}
			}
			if want := []string{"create"}; !slices.Equal(s.lifecycle.calls, want) {
				t.Errorf("lifecycle calls = %v, want the squash to stop at the create", s.lifecycle.calls)
			}
			if len(s.deleter.requests) != 1 || !s.deleter.requests[0].DryRun {
				t.Errorf("deletion requests = %+v, want only the preview", s.deleter.requests)
			}
			if !s.live["bd-wm.1"] || !s.live["bd-wm.2"] {
				t.Errorf("wisps deleted after a create with an unknown outcome: live=%v", s.live)
			}

			// The user follows the error: deletes the open digest found under
			// the root and squashes again.
			orphans := s.openDigests()
			if !slices.Equal(orphans, []string{"bd-digest-1"}) {
				t.Fatalf("open digests = %v, want the one the lost create left", orphans)
			}
			delete(s.live, orphans[0])
			s.lifecycle.createErrAfter = nil
			if _, err := squashMolecule(ctx, s, root, children, false, "", "worker"); err != nil {
				t.Fatalf("squash after the remedy: %v", err)
			}
			if got := s.liveDigests(); !slices.Equal(got, []string{"bd-digest-2"}) {
				t.Errorf("digests after the remedy = %v, want exactly one", got)
			}
			if got := s.openDigests(); len(got) != 0 {
				t.Errorf("open digests after the remedy = %v, want none", got)
			}
		})
	}
}

// TestSquashMoleculeRemoteUndoesDigestOnFailure: a failure at step 2 (closing
// the digest), or a wisp delete (step 3) that bd serve refused, deletes the
// digest step 1 created, so the molecule is as it was, and says so.
func TestSquashMoleculeRemoteUndoesDigestOnFailure(t *testing.T) {
	for _, step := range []string{"close digest", "delete wisps"} {
		t.Run(step, func(t *testing.T) {
			s := newSquashRemoteStore()
			stepErr := errors.New("server said no")
			if step == "close digest" {
				s.lifecycle.closeErr["bd-digest-1"] = stepErr
			} else {
				stepErr = servedRefusal("deleteIssues", http.StatusServiceUnavailable, "busy", wire.ErrBusy)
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

// TestSquashMoleculeRemoteRetryAfterFailureMakesOneDigest: a squash whose
// wisp deletion bd serve refused, run again, ends with exactly one digest.
// Before the undo it left the first digest behind and the retry made a
// second.
func TestSquashMoleculeRemoteRetryAfterFailureMakesOneDigest(t *testing.T) {
	s := newSquashRemoteStore()
	failOnce := true
	s.deleter.fail = func(req issueops.DeleteRequest) error {
		if !req.DryRun && slices.Contains(req.IDs, "bd-wm.1") && failOnce {
			failOnce = false
			return servedRefusal("deleteIssues", http.StatusServiceUnavailable, "busy", wire.ErrBusy)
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
// what already happened, not to squash again, and how to finish by hand: the
// root closed AND moved off the wisp plane, since a hand close alone leaves a
// closed wisp that wisp cleanup reclaims.
func TestSquashMoleculeRemoteLateFailureSaysWhatHappened(t *testing.T) {
	for _, step := range []string{"close root", "promote root"} {
		t.Run(step, func(t *testing.T) {
			s := newSquashRemoteStore()
			stepErr := errors.New("server said no")
			remedy := "do not squash again; finish by hand: bd close bd-wm --force, then bd promote bd-wm"
			if step == "close root" {
				s.lifecycle.closeErr["bd-wm"] = stepErr
			} else {
				s.lifecycle.updateErr = stepErr
				remedy = "do not squash again; finish by hand: bd promote bd-wm"
			}
			root, children := squashFixture()
			_, err := squashMolecule(context.Background(), s, root, children, false, "", "worker")
			if !errors.Is(err, stepErr) || !strings.Contains(err.Error(), "digest bd-digest-1 was created and 2 wisp(s) deleted") ||
				!strings.Contains(err.Error(), remedy) {
				t.Fatalf("squash error = %v, want the step's error, what already happened and %q", err, remedy)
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
// is unchanged", and kept the root an open wisp. It reads every wisp back,
// finds them all gone, keeps the digest and completes the root.
func TestSquashMoleculeRemoteDeleteCommittedDespiteError(t *testing.T) {
	s := newSquashRemoteStore()
	s.deleter.failAfter = func(req issueops.DeleteRequest) error {
		if isWispDelete(req) {
			return gatewayAnswer(http.StatusGatewayTimeout)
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
			s.readErr = errors.New("connection reset")
			return gatewayAnswer(http.StatusGatewayTimeout)
		}
		return nil
	}
	root, children := squashFixture()
	_, err := squashMolecule(context.Background(), s, root, children, false, "", "worker")
	if err == nil || !strings.Contains(err.Error(), "unknown outcome") || !strings.Contains(err.Error(), "bd-digest-1") ||
		!strings.Contains(err.Error(), "reading the wisps back failed too: connection reset") {
		t.Fatalf("squash error = %v, want an unknown outcome naming the digest and the failed read", err)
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

// TestSquashMoleculeRemoteWispRemovedByAnotherWriter: another writer (wisp
// gc, a second squash) removes one wisp between the preview and the delete.
// bd serve refuses the whole delete (not_found) and deletes nothing. Reading
// back only that first wisp took the refusal for the squash's own delete
// going through: it reported both wisps deleted and closed and promoted the
// root while bd-wm.2 survived. The refusal proves nothing was applied, so the
// digest is undone without a read-back and the root is untouched, and a
// retry squashes what is left into exactly one digest.
func TestSquashMoleculeRemoteWispRemovedByAnotherWriter(t *testing.T) {
	ctx := context.Background()
	s := newSquashRemoteStore()
	s.deleter.fail = func(req issueops.DeleteRequest) error {
		if isWispDelete(req) {
			delete(s.live, "bd-wm.1") // the other writer, just before this delete
		}
		return nil
	}
	root, children := squashFixture()
	result, err := squashMolecule(ctx, s, root, children, false, "", "worker")
	if !errors.Is(err, issueops.ErrNotFound) || !strings.Contains(err.Error(), "digest bd-digest-1 removed") {
		t.Fatalf("squash = %+v, %v; want the refusal and the digest removed", result, err)
	}
	if !s.live["bd-wm.2"] || len(s.liveDigests()) != 0 {
		t.Errorf("after the refused delete live=%v, want bd-wm.2 kept and no digest", s.live)
	}
	if slices.Contains(s.lifecycle.calls, "close bd-wm") || slices.Contains(s.lifecycle.calls, "update bd-wm") {
		t.Errorf("root completed after a refused delete: calls=%v", s.lifecycle.calls)
	}
	if len(s.reads) != 0 {
		t.Errorf("a refused delete was read back: %v", s.reads)
	}

	// The retry finds the one wisp left.
	s.deleter.fail = nil
	if _, err := squashMolecule(ctx, s, root, children[1:], false, "", "worker"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got := s.liveDigests(); len(got) != 1 || s.live["bd-wm.2"] {
		t.Errorf("after the retry digests=%v live=%v, want one digest and no wisps", got, s.live)
	}
}

// TestSquashMoleculeRemoteUnknownOutcomeReadsEveryWisp: the delete fails with
// no answer from bd serve (a gateway's 504) after another writer removed
// bd-wm.1. One missing wisp is not the delete going through: every wisp is
// read back in one read, bd-wm.2 is still there, so the outcome stays unknown;
// the digest is kept and the root untouched.
func TestSquashMoleculeRemoteUnknownOutcomeReadsEveryWisp(t *testing.T) {
	s := newSquashRemoteStore()
	s.deleter.fail = func(req issueops.DeleteRequest) error {
		if isWispDelete(req) {
			delete(s.live, "bd-wm.1")
			return gatewayAnswer(http.StatusGatewayTimeout)
		}
		return nil
	}
	root, children := squashFixture()
	_, err := squashMolecule(context.Background(), s, root, children, false, "", "worker")
	if err == nil || !strings.Contains(err.Error(), "unknown outcome") || !strings.Contains(err.Error(), "1 of 2 wisp(s) still exist") {
		t.Fatalf("squash error = %v, want an unknown outcome with one wisp left", err)
	}
	if len(s.reads) != 1 || !slices.Equal(s.reads[0], []string{"bd-wm.1", "bd-wm.2"}) {
		t.Errorf("read-backs = %v, want one read of both wisps", s.reads)
	}
	if got := s.liveDigests(); !slices.Equal(got, []string{"bd-digest-1"}) {
		t.Errorf("digests = %v, want the digest kept", got)
	}
	if slices.Contains(s.lifecycle.calls, "close bd-wm") || slices.Contains(s.lifecycle.calls, "update bd-wm") {
		t.Errorf("root completed on an unknown outcome: calls=%v", s.lifecycle.calls)
	}
}

// TestSquashMoleculeRemoteDeleteLandingLateKeepsDigest: the delete's answer is
// lost while bd serve is still working on it, so the read-back finds every
// wisp, and the delete commits afterwards. Undoing the digest on that read
// lost the wisps and their digest both, while the error said the molecule
// was unchanged. No failure that leaves the outcome unknown undoes it: the
// digest outlives the late commit, and the error says how to finish.
func TestSquashMoleculeRemoteDeleteLandingLateKeepsDigest(t *testing.T) {
	answers := map[string]error{
		"gateway 504":          gatewayAnswer(http.StatusGatewayTimeout),
		"gateway 502":          gatewayAnswer(http.StatusBadGateway),
		"gateway 503, no code": gatewayAnswer(http.StatusServiceUnavailable),
		"server fault":         servedRefusal("deleteIssues", http.StatusInternalServerError, "internal", wire.ErrServerFault),
		"db unavailable":       servedRefusal("deleteIssues", http.StatusServiceUnavailable, "db_unavailable", wire.ErrDBUnavailable),
		"connection reset":     errors.New("read tcp: connection reset by peer"),
		"client deadline":      context.DeadlineExceeded,
	}
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			s := newSquashRemoteStore()
			landLate := func() { delete(s.live, "bd-wm.1"); delete(s.live, "bd-wm.2") }
			s.deleter.fail = func(req issueops.DeleteRequest) error {
				if isWispDelete(req) {
					return answer
				}
				if slices.Contains(req.IDs, "bd-digest-1") {
					landLate() // the commit lands just before an undo
				}
				return nil
			}
			root, children := squashFixture()
			_, err := squashMolecule(context.Background(), s, root, children, false, "", "worker")
			if !errors.Is(err, answer) || !strings.Contains(err.Error(), "unknown outcome") || !strings.Contains(err.Error(), "2 of 2 wisp(s) still exist") {
				t.Fatalf("squash error = %v, want an unknown outcome with both wisps there", err)
			}
			for _, want := range []string{
				"bd mol squash bd-wm --dry-run",
				"bd delete bd-digest-1 --force",
				"finish the root by hand (bd close bd-wm --force, then bd promote bd-wm)",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("squash error = %v, want the remedy %q", err, want)
				}
			}
			for _, req := range s.deleter.requests {
				if slices.Contains(req.IDs, "bd-digest-1") {
					t.Errorf("the digest was deleted on an unknown outcome: %+v", req)
				}
			}
			if slices.Contains(s.lifecycle.calls, "close bd-wm") {
				t.Errorf("root closed on an unknown outcome: calls=%v", s.lifecycle.calls)
			}
			landLate()
			if got := s.liveDigests(); !slices.Equal(got, []string{"bd-digest-1"}) {
				t.Errorf("after the delete landed digests=%v, want the digest kept", got)
			}
		})
	}
}

// TestSquashMoleculeRemoteUnknownOutcomeDurableRoot: with a durable root
// there is nothing to finish once the wisps are gone.
func TestSquashMoleculeRemoteUnknownOutcomeDurableRoot(t *testing.T) {
	s := newSquashRemoteStore()
	s.deleter.fail = func(req issueops.DeleteRequest) error {
		if isWispDelete(req) {
			return gatewayAnswer(http.StatusGatewayTimeout)
		}
		return nil
	}
	root, children := squashFixture()
	root.Ephemeral = false
	_, err := squashMolecule(context.Background(), s, root, children, false, "", "worker")
	if err == nil || !strings.HasSuffix(err.Error(), "if it finds none, the squash is complete") || strings.Contains(err.Error(), "bd promote") {
		t.Fatalf("squash error = %v, want the squash complete once no wisps are left", err)
	}
}

// TestSquashMoleculeRemoteKeepChildrenRootCloseFailure: under --keep-children
// a failed root close (step 4) comes before anything irreversible. When bd
// serve refused it, the digest is undone, so a retry makes exactly one
// digest, where before it made a second. When the outcome is unknown, the
// close may have landed: the digest is kept and the error says not to squash
// again and how to finish.
func TestSquashMoleculeRemoteKeepChildrenRootCloseFailure(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		ctx := context.Background()
		s := newSquashRemoteStore()
		s.lifecycle.closeErr["bd-wm"] = servedRefusal("closeIssue", http.StatusServiceUnavailable, "busy", wire.ErrBusy)
		root, children := squashFixture()
		_, err := squashMolecule(ctx, s, root, children, true, "", "worker")
		if !errors.Is(err, wire.ErrBusy) || !strings.Contains(err.Error(), "digest bd-digest-1 removed; the molecule is unchanged") {
			t.Fatalf("squash error = %v, want the refusal and the digest removed", err)
		}
		if got := s.liveDigests(); len(got) != 0 {
			t.Errorf("digest left behind: %v", got)
		}
		delete(s.lifecycle.closeErr, "bd-wm")
		if _, err := squashMolecule(ctx, s, root, children, true, "", "worker"); err != nil {
			t.Fatalf("retry: %v", err)
		}
		if got := s.liveDigests(); len(got) != 1 {
			t.Errorf("digests after a refused root close and a retry = %v, want exactly one", got)
		}
	})
	t.Run("unknown outcome", func(t *testing.T) {
		s := newSquashRemoteStore()
		s.lifecycle.closeErr["bd-wm"] = gatewayAnswer(http.StatusGatewayTimeout)
		root, children := squashFixture()
		_, err := squashMolecule(context.Background(), s, root, children, true, "", "worker")
		if err == nil || !strings.Contains(err.Error(), "digest bd-digest-1 was created, but closing wisp root bd-wm failed (do not squash again; finish by hand: bd close bd-wm --force, then bd promote bd-wm)") {
			t.Fatalf("squash error = %v, want the digest kept and the hand finish", err)
		}
		if got := s.liveDigests(); !slices.Equal(got, []string{"bd-digest-1"}) {
			t.Errorf("digests = %v, want the digest kept", got)
		}
	})
}

// TestRemoteWriteRefused: only a refusal raised before the dial and bd serve's
// own coded refusals (a 4xx, busy) prove a write applied nothing.
func TestRemoteWriteRefused(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"capability refused before the dial", &issueops.ErrUnsupported{Op: "deleteIssues", Backend: "http", Capability: "issues.delete"}, true},
		{"invalid before the dial", fmt.Errorf("a delete names no beads: %w", issueops.ErrValidation), true},
		{"not_found", servedRefusal("deleteIssues", http.StatusNotFound, "not_found", issueops.ErrNotFound), true},
		{"invalid_argument", servedRefusal("deleteIssues", http.StatusBadRequest, "invalid_argument", issueops.ErrValidation), true},
		{"precondition_failed", servedRefusal("deleteIssues", http.StatusPreconditionFailed, "precondition_failed", issueops.ErrVersionMismatch), true},
		{"unauthenticated", servedRefusal("deleteIssues", http.StatusUnauthorized, "unauthenticated", wire.ErrUnauthenticated), true},
		{"busy", servedRefusal("deleteIssues", http.StatusServiceUnavailable, "busy", wire.ErrBusy), true},
		{"busy, wrapped", fmt.Errorf("deleting: %w", servedRefusal("deleteIssues", http.StatusServiceUnavailable, "busy", wire.ErrBusy)), true},
		{"internal", servedRefusal("deleteIssues", http.StatusInternalServerError, "internal", wire.ErrServerFault), false},
		{"db_unavailable", servedRefusal("deleteIssues", http.StatusServiceUnavailable, "db_unavailable", wire.ErrDBUnavailable), false},
		{"unknown 5xx code", servedRefusal("deleteIssues", http.StatusServiceUnavailable, "not_a_code_yet", wire.ErrBusy), false},
		{"gateway 503", gatewayAnswer(http.StatusServiceUnavailable), false},
		{"gateway 503 unavailable, nothing to say it was not sent", &wire.ProblemError{Op: "createIssue", Status: http.StatusServiceUnavailable, Code: wire.CodeGatewayUnavailable, Err: wire.ErrBusy}, false},
		{"gateway 503 not_forwarded", &wire.ProblemError{Op: "createIssue", Status: http.StatusServiceUnavailable, Code: wire.CodeGatewayUnavailable, Reason: wire.ReasonNotForwarded, Err: wire.ErrBusy}, true},
		{"not_forwarded from a BDP service", &wire.ProblemError{Op: "createIssue", Status: http.StatusServiceUnavailable, Code: wire.CodeGatewayUnavailable, Reason: wire.ReasonNotForwarded, Err: wire.ErrBusy, Server: "BDP service"}, false},
		{"gateway 504", gatewayAnswer(http.StatusGatewayTimeout), false},
		// A 501 maps to ErrUnsupported (wire's status default). A server that
		// names the refusal in its own code, as a Beads Cloud cell's
		// "unsupported" does, refused before it wrote anything; a 501 with no
		// code is something in front of the server and proves nothing.
		{"coded 501 (a cell's unsupported)", servedRefusal("deleteIssues", http.StatusNotImplemented, "unsupported", &issueops.ErrUnsupported{Op: "deleteIssues", Backend: "http"}), true},
		{"gateway 501, no code", gatewayAnswer(http.StatusNotImplemented), false},
		{"gateway 401", &wire.ProblemError{Op: "deleteIssues", Status: http.StatusUnauthorized, Err: wire.ErrUnauthenticated}, false},
		{"transport", errors.New("read tcp: connection reset by peer"), false},
		{"deadline", context.DeadlineExceeded, false},
		{"not_found, not from bd serve", fmt.Errorf("%w: bd-wm.1", issueops.ErrNotFound), false},
	}
	for _, tc := range cases {
		if got := remoteWriteRefused(tc.err); got != tc.want {
			t.Errorf("%s: remoteWriteRefused(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}
