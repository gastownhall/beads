package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/steveyegge/beads/internal/types"
)

// LiveDependentsReader is an optional DoltStorage capability: of the given
// candidates, the ids a live (not-done) row depends on through a
// parent-child, tracks or blocks edge, directly or through another candidate.
// It is the walk the Sweeper role runs under
// issueops.SweepRequest.ProtectLiveDependents, by the same body
// (issueops.LiveDependentsInTx), over the caller's candidates, so the answer
// follows from the candidates a door gives it and is not promised to match
// what a sweep of the same workspace holds back. The retention doors outside
// the role (`bd gc`'s decay, `bd admin cleanup` and the stale-closed `bd
// doctor --fix`) hold those candidates back through it, so none of them
// selects the closed parent of an open child for deletion. It is not a
// DoltStorage method so the http
// client store and the decorators need not implement it; ReadLiveDependents
// finds it behind them.
type LiveDependentsReader interface {
	ReadLiveDependents(ctx context.Context, candidates []*types.Issue) (map[string]bool, error)
}

// ReadLiveDependents reads the live-dependent protection of candidates
// through the outermost layer of s that is a LiveDependentsReader, checking
// each layer before unwrapping it. None of the decorators changes what the
// read returns, so one that does not offer the capability is bypassed.
//
// When no layer offers it, ReadLiveDependents returns an error rather than an
// empty set: a door that deleted on a guess would orphan live work. With no
// candidates there is nothing to protect, so it returns nil without asking.
//
// The read is its own transaction, separate from the door's selection and
// from its deletes, as the selection and the deletes already are: a candidate
// that gains a live dependent after this read can still be deleted.
func ReadLiveDependents(ctx context.Context, s DoltStorage, candidates []*types.Issue) (map[string]bool, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	layer := s
	for {
		if reader, ok := layer.(LiveDependentsReader); ok {
			return reader.ReadLiveDependents(ctx, candidates)
		}
		u, ok := layer.(Unwrapper)
		if !ok {
			break
		}
		layer = u.Unwrap()
	}
	return nil, fmt.Errorf("%w (store %T)", ErrLiveDependentsUnsupported, s)
}

// ErrLiveDependentsUnsupported is ReadLiveDependents' error for a store with
// no LiveDependentsReader at any layer.
var ErrLiveDependentsUnsupported = errors.New("this store cannot read which closed issues a live issue depends on, so it cannot hold them back")
