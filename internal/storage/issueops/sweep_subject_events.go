package issueops

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
)

// sweepLiveSubjectEventsInTx returns which of the candidates are event beads
// under a subject this sweep keeps (workapi.SweepLiveSubjectEvents), on the
// SAME transaction the candidates came off. It is the half of
// issueops.SweepRequest.ProtectLiveDependents that sweepLiveDependentsInTx
// cannot see: that one reads the edges pointing at a candidate, and an event
// points at its subject.
//
// A subject is kept when it is live, or when it is one of heldSubjects: the
// closed candidates sweepLiveDependentsInTx just held for a live dependent.
// Without the second half a closed epic with an open child would stay while
// its events went.
//
// Only the event candidates' edges are read, each from the dependency table
// of the event's own plane, and the subjects' statuses from both planes. The
// custom statuses are required for the reason sweepReferencedInTx gives: a
// missed custom active status would under-protect.
func sweepLiveSubjectEventsInTx(ctx context.Context, tx *sql.Tx, candidates []*types.Issue, heldSubjects map[string]bool) (map[string]bool, error) {
	events := workapi.SweepStateEventIDs(candidates)
	if len(events) == 0 {
		return nil, nil
	}
	outgoing, err := GetDependencyRecordsForIssuesInTx(ctx, tx, events)
	if err != nil {
		return nil, fmt.Errorf("reading event subjects for live-dependent protection: %w", err)
	}
	subjects := workapi.SweepStateEventSubjects(outgoing)
	if len(subjects) == 0 {
		return nil, nil
	}
	custom, err := ResolveCustomStatusesDetailedInTx(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("reading custom statuses for live-dependent protection: %w", err)
	}
	liveRows, err := SearchIssuesInTx(ctx, tx, "", workapi.BuildSweepLiveDependentScanFilter(subjects, custom))
	if err != nil {
		return nil, fmt.Errorf("reading event subject statuses for live-dependent protection: %w", err)
	}
	live := make(map[string]bool, len(liveRows)+len(heldSubjects))
	for _, issue := range liveRows {
		if issue != nil {
			live[issue.ID] = true
		}
	}
	for id := range heldSubjects {
		live[id] = true
	}
	return workapi.SweepLiveSubjectEvents(outgoing, live), nil
}
