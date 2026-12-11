package uow

import (
	"context"
	"fmt"

	"github.com/steveyegge/beads/internal/storage/domain"
	storageissueops "github.com/steveyegge/beads/internal/storage/issueops"
	publicops "github.com/steveyegge/beads/issueops"
)

// BlockingAnnotatorSource is the capability accessor a unit-of-work provider
// offers for the blocking-decoration role, the sibling of EdgeReaderSource.
type BlockingAnnotatorSource interface {
	BlockingAnnotator() (publicops.BlockingAnnotator, error)
}

// DependencyUseCaseUnwrapper is implemented by a DependencyUseCase decorator
// that exposes the use case it wraps, as storage.Unwrapper does for stores,
// so StoredColumnDependencyUseCase can reach the base beneath it.
type DependencyUseCaseUnwrapper interface {
	Unwrap() domain.DependencyUseCase
}

// StoredColumnDependencyUseCase peels DependencyUseCaseUnwrapper layers off d
// until it reaches the base use case (domain.StoredBlockedColumnReader), whose
// IsBlockedBatch is the stored is_blocked column with no policy term. It FAILS
// CLOSED: a layer that is neither the base nor an unwrapper (one that might
// overlay the flag without exposing what it wraps) is an error, never an
// answer that might be that layer's flag spelled as the column.
func StoredColumnDependencyUseCase(d domain.DependencyUseCase) (domain.DependencyUseCase, error) {
	for {
		if _, ok := d.(domain.StoredBlockedColumnReader); ok {
			return d, nil
		}
		u, ok := d.(DependencyUseCaseUnwrapper)
		if !ok {
			return nil, fmt.Errorf("annotate blocking: cannot read the stored is_blocked column beneath %T", d)
		}
		d = u.Unwrap()
	}
}

// blockingAnnotator answers blocking annotations through a unit of work.
type blockingAnnotator struct {
	provider UnitOfWorkProvider
}

// BlockingAnnotator returns the guarded blocking-decoration surface for this
// provider.
func (p *doltSQLProvider) BlockingAnnotator() (publicops.BlockingAnnotator, error) {
	return NewBlockingAnnotator(p)
}

// NewBlockingAnnotator constructs public blocking annotations backed by
// provider.
func NewBlockingAnnotator(provider UnitOfWorkProvider) (publicops.BlockingAnnotator, error) {
	if isNilUnitOfWorkProvider(provider) {
		return nil, fmt.Errorf("new blocking annotator: unit-of-work provider must not be nil")
	}
	return &blockingAnnotator{provider: provider}, nil
}

var _ publicops.BlockingAnnotator = (*blockingAnnotator)(nil)

// AnnotateBlocking answers one blocking read inside ONE unit of work, so the
// two edge reads and the status lookups behind them see one snapshot — the
// property the two store-backed bodies get from a shared read transaction.
//
// This is the genuinely separate body: the store side partitions the ids by
// plane and reads each anchor's outbound edges from the tier it lives on, while
// the use case below reads BOTH tiers for every id and merges. The three maps
// are the same three maps, and FinishBlockingAnnotation is what makes the SHAPE
// of the answer — the entry per id, the pinned order, the collapse of repeats —
// one decision rather than two.
func (a *blockingAnnotator) AnnotateBlocking(ctx context.Context, request publicops.BlockingRequest) (publicops.BlockingResult, error) {
	if err := storageissueops.ValidateBlockingRequest(request); err != nil {
		return publicops.BlockingResult{}, err
	}
	anchors := storageissueops.EdgeReadAnchors(request.IDs)
	if len(anchors) == 0 {
		return publicops.BlockingResult{Items: []publicops.IssueBlocking{}}, nil
	}
	return RunTxRead(ctx, a.provider, func(ctx context.Context, uw UnitOfWork) (publicops.BlockingResult, error) {
		info, err := uw.DependencyUseCase().GetBlockingInfo(ctx, anchors)
		if err != nil {
			return publicops.BlockingResult{}, err
		}
		result := storageissueops.FinishBlockingAnnotation(anchors, info.BlockedBy, info.Blocks, info.Parent)
		if request.IncludeIsBlocked {
			deps := uw.DependencyUseCase()
			if request.IsBlockedColumn {
				// The stored column: read from the base use case, beneath
				// every decorator, so the external-dependency policy's term
				// is not folded in.
				if deps, err = StoredColumnDependencyUseCase(deps); err != nil {
					return publicops.BlockingResult{}, err
				}
			}
			flags, err := deps.IsBlockedBatch(ctx, anchors)
			if err != nil {
				return publicops.BlockingResult{}, err
			}
			storageissueops.ApplyBlockedFlags(&result, flags)
		}
		return result, nil
	})
}
