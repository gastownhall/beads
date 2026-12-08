package main

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/issueops"
)

// burnRemoteStore is a network client of a remote bd serve (`bd connect`): it
// serves the deletion role and, like the HTTP backend, refuses
// RunInTransaction.
type burnRemoteStore struct {
	storage.DoltStorage
	deleter      *burnRecordingDeleter
	transactions int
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
