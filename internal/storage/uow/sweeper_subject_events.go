package uow

import (
	"context"
	"fmt"

	"github.com/steveyegge/beads/internal/storage/dberrors"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
)

// sweepLiveSubjectEventsInUOW returns which of the candidates are event beads
// under a subject this sweep keeps (workapi.SweepLiveSubjectEvents), on the
// same unit of work the candidates came off. It is the twin of issueops's
// sweepLiveSubjectEventsInTx and gives the same answer by a different read:
// it asks both dependency tables for the event candidates' parent-child
// edges, where the twin asks each event's own table for all of its edges. An
// edge is stored in the table of its source's plane, so the two see the same
// parent-child edges. heldSubjects is the twin's: the closed candidates the
// first read held, which count as kept subjects beside the live ones.
func sweepLiveSubjectEventsInUOW(ctx context.Context, uw UnitOfWork, candidates []*types.Issue, heldSubjects map[string]bool) (map[string]bool, error) {
	events := workapi.SweepStateEventIDs(candidates)
	if len(events) == 0 {
		return nil, nil
	}
	edges := domain.DepListFilter{Types: []types.DependencyType{types.DepParentChild}, Direction: domain.DepDirectionOut}
	durable, err := uw.DependencyUseCase().ListByIssueIDs(ctx, events, edges)
	if err != nil {
		return nil, fmt.Errorf("reading event subjects for live-dependent protection: %w", err)
	}
	wisp, err := uw.DependencyUseCase().ListByWispIDs(ctx, events, edges)
	if err != nil && !dberrors.IsTableNotExist(err) {
		return nil, fmt.Errorf("reading wisp event subjects for live-dependent protection: %w", err)
	}
	outgoing := make(map[string][]*types.Dependency, len(durable.Outgoing)+len(wisp.Outgoing))
	for event, deps := range durable.Outgoing {
		outgoing[event] = append(outgoing[event], deps...)
	}
	for event, deps := range wisp.Outgoing {
		outgoing[event] = append(outgoing[event], deps...)
	}

	subjects := workapi.SweepStateEventSubjects(outgoing)
	if len(subjects) == 0 {
		return nil, nil
	}
	custom, err := uw.ConfigUseCase().GetCustomStatuses(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading custom statuses for live-dependent protection: %w", err)
	}
	page, err := uw.IssueUseCase().SearchIssues(ctx, "", workapi.BuildSweepLiveDependentScanFilter(subjects, custom))
	if err != nil {
		return nil, fmt.Errorf("reading event subject statuses for live-dependent protection: %w", err)
	}
	live := make(map[string]bool, len(page.Items)+len(heldSubjects))
	for _, issue := range page.Items {
		if issue != nil {
			live[issue.ID] = true
		}
	}
	for id := range heldSubjects {
		live[id] = true
	}
	return workapi.SweepLiveSubjectEvents(outgoing, live), nil
}
