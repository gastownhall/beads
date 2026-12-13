package tracker

import (
	"context"
	"fmt"
	"strings"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
)

// parentSwapOps plans a SwapParents write set from the child's dependency
// records, which the caller re-reads inside the transaction:
//
//   - drop lists every id in remove that still carries a parent-child edge;
//     an id whose edge is gone, or is not parent-child, is left alone.
//   - addEdge reports whether the add edge must be written; an existing
//     parent-child edge to add keeps it as-is. A non-parent-child edge to add
//     does not clear addEdge: writing it then fails (a pair may carry only one
//     edge type) and rolls the whole swap back, which is the caller's conflict
//     signal.
func parentSwapOps(recs []*types.Dependency, remove []string, add string) (drop []string, addEdge bool) {
	removals := make(map[string]struct{}, len(remove))
	for _, id := range remove {
		if id = strings.TrimSpace(id); id != "" {
			removals[id] = struct{}{}
		}
	}
	add = strings.TrimSpace(add)
	addEdge = add != ""
	for _, rec := range recs {
		if rec == nil {
			continue
		}
		target := strings.TrimSpace(rec.DependsOnID)
		if target == "" || rec.Type != types.DepParentChild {
			continue
		}
		if _, ok := removals[target]; ok {
			drop = append(drop, target)
		}
		if target == add {
			addEdge = false
		}
	}
	return drop, addEdge
}

// SwapParents implements ParentSwapper for the direct store: one
// storage.Storage transaction around the re-read, the removals and the add.
// The transaction writes are the plain, event-less variants, matching the
// implicit milestone-parent edges the pull path creates.
func (s *directStore) SwapParents(ctx context.Context, childID string, remove []string, add, actor string) error {
	childID = strings.TrimSpace(childID)
	if childID == "" {
		return fmt.Errorf("SwapParents: child id must not be empty")
	}
	return s.Storage.RunInTransaction(ctx, "bd: tracker reparent "+childID, func(tx storage.Transaction) error {
		recs, err := tx.GetDependencyRecords(ctx, childID)
		if err != nil {
			return fmt.Errorf("SwapParents: reading dependencies of %s: %w", childID, err)
		}
		drop, addEdge := parentSwapOps(recs, remove, add)
		for _, target := range drop {
			if err := tx.RemoveDependency(ctx, childID, target, actor); err != nil {
				return fmt.Errorf("SwapParents: removing parent %s of %s: %w", target, childID, err)
			}
		}
		if addEdge {
			if err := tx.AddDependency(ctx, &types.Dependency{
				IssueID:     childID,
				DependsOnID: strings.TrimSpace(add),
				Type:        types.DepParentChild,
			}, actor); err != nil {
				return fmt.Errorf("SwapParents: adding parent %s to %s: %w", add, childID, err)
			}
		}
		return nil
	})
}

// SwapParents implements ParentSwapper for the proxied store: one unit of
// work around the re-read, the removals and the add. The suppressed-event
// options match the direct leg's quiet transaction writes.
func (s *uowStore) SwapParents(ctx context.Context, childID string, remove []string, add, actor string) error {
	childID = strings.TrimSpace(childID)
	if childID == "" {
		return fmt.Errorf("SwapParents: child id must not be empty")
	}
	return uow.RunTx(ctx, s.provider, func(ctx context.Context, uw uow.UnitOfWork) (string, error) {
		byChild, err := uw.DependencyUseCase().GetIssueDependencyRecords(ctx, []string{childID})
		if err != nil {
			return "", fmt.Errorf("SwapParents: reading dependencies of %s: %w", childID, err)
		}
		drop, addEdge := parentSwapOps(byChild[childID], remove, add)
		for _, target := range drop {
			if _, err := uw.DependencyUseCase().RemoveDependencyBySourceWithOptions(ctx, childID, target, actor, domain.RemoveDepBySourceOpts{SuppressEvent: true}); err != nil {
				return "", fmt.Errorf("SwapParents: removing parent %s of %s: %w", target, childID, err)
			}
		}
		if addEdge {
			if _, err := uw.DependencyUseCase().AddDependencies(ctx, []*types.Dependency{{
				IssueID:     childID,
				DependsOnID: strings.TrimSpace(add),
				Type:        types.DepParentChild,
			}}, actor, domain.BulkAddDepsOpts{SuppressEvents: true}); err != nil {
				return "", fmt.Errorf("SwapParents: adding parent %s to %s: %w", add, childID, err)
			}
		}
		return "bd: tracker reparent " + childID, nil
	})
}
