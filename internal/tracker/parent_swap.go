package tracker

import (
	"context"
	"strings"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
)

// ParentSwapper is an optional Store capability.
type ParentSwapper interface {
	// SwapParents removes childID's parent-child edges to the ids in remove
	// and, when add != "", gives childID a parent-child edge to add, all in one
	// transaction. An id in remove whose edge is gone, or is not parent-child,
	// is left alone. An existing parent-child edge to add is kept. If any
	// write fails, nothing changes and the error is returned.
	SwapParents(ctx context.Context, childID string, remove []string, add, actor string) error
}

var _ ParentSwapper = (*directStore)(nil)
var _ ParentSwapper = (*uowStore)(nil)

// parentSwapOps plans the writes SwapParents performs from the child's current
// dependency records. drop lists the remove ids that are parent-child edges of
// the child today (an id equal to add is never dropped); addEdge reports
// whether a parent-child edge to add must be written. An existing non
// parent-child edge to add still asks for the write, so the store's own
// type-conflict refusal fails the swap instead of it silently succeeding.
func parentSwapOps(recs []*types.Dependency, remove []string, add string) (drop []string, addEdge bool) {
	add = strings.TrimSpace(add)
	parents := make(map[string]bool, len(recs))
	for _, rec := range recs {
		if rec == nil || rec.Type != types.DepParentChild {
			continue
		}
		parents[rec.DependsOnID] = true
	}
	seen := make(map[string]bool, len(remove))
	for _, id := range remove {
		id = strings.TrimSpace(id)
		if id == "" || id == add || seen[id] || !parents[id] {
			continue
		}
		seen[id] = true
		drop = append(drop, id)
	}
	addEdge = add != "" && !parents[add]
	return drop, addEdge
}

func parentChildDependency(childID, parentID string) *types.Dependency {
	return &types.Dependency{IssueID: childID, DependsOnID: parentID, Type: types.DepParentChild}
}

// SwapParents implements ParentSwapper on a direct store. Transaction writes
// are quiet (no dependency events), matching the proxied leg's options.
func (s *directStore) SwapParents(ctx context.Context, childID string, remove []string, add, actor string) error {
	return s.Storage.RunInTransaction(ctx, "bd: tracker reparent "+childID, func(tx storage.Transaction) error {
		recs, err := tx.GetDependencyRecords(ctx, childID)
		if err != nil {
			return err
		}
		drop, addEdge := parentSwapOps(recs, remove, add)
		for _, id := range drop {
			if err := tx.RemoveDependency(ctx, childID, id, actor); err != nil {
				return err
			}
		}
		if addEdge {
			return tx.AddDependency(ctx, parentChildDependency(childID, strings.TrimSpace(add)), actor)
		}
		return nil
	})
}

// SwapParents implements ParentSwapper on the proxied unit-of-work store: the
// read, removals and add share one unit of work and commit together.
func (s *uowStore) SwapParents(ctx context.Context, childID string, remove []string, add, actor string) error {
	return uow.RunTx(ctx, s.provider, func(ctx context.Context, uw uow.UnitOfWork) (string, error) {
		deps := uw.DependencyUseCase()
		byIssue, err := deps.GetIssueDependencyRecords(ctx, []string{childID})
		if err != nil {
			return "", err
		}
		drop, addEdge := parentSwapOps(byIssue[childID], remove, add)
		for _, id := range drop {
			if _, err := deps.RemoveDependencyBySourceWithOptions(ctx, childID, id, actor, domain.RemoveDepBySourceOpts{SuppressEvent: true}); err != nil {
				return "", err
			}
		}
		if addEdge {
			if _, err := deps.AddDependencies(ctx, []*types.Dependency{parentChildDependency(childID, strings.TrimSpace(add))}, actor, domain.BulkAddDepsOpts{SuppressEvents: true}); err != nil {
				return "", err
			}
		}
		return "bd: tracker reparent " + childID, nil
	})
}
