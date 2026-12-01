package workapi

import (
	"sort"

	"github.com/steveyegge/beads/internal/types"
)

// A STATE EVENT here is any closed row of type event that sits under another
// bead (its SUBJECT), joined to it by the event's own parent-child edge. The
// name is from the writer that matters most: `bd set-state` writes one under
// the bead whose state it changed, and its help calls that row the source of
// truth and the label beside it a cache, so the row is the subject's record
// for as long as the subject is live. A create with --type event and --parent
// writes the same shape, and nothing reliable on an older row tells the two
// apart (a title can be edited), so the helpers below go by the type alone.
//
// The live-dependent protection reads the edges that point AT a candidate. A
// state event points the other way, at its subject, so that read never finds
// it: the three helpers below are the read in the event's own direction, and
// the two store-backed sweeps share them the way they share the rest of this
// file's neighbors.

// SweepStateEventIDs returns the ids of the candidates that are state events,
// in candidate order. Only these have their outgoing edges read, so a sweep
// whose candidates hold no event pays nothing for the protection.
func SweepStateEventIDs(candidates []*types.Issue) []string {
	var ids []string
	for _, issue := range candidates {
		if issue != nil && issue.IssueType == types.TypeEvent {
			ids = append(ids, issue.ID)
		}
	}
	return ids
}

// SweepStateEventSubjects returns the ids of the rows the given events sit
// under, given each event's outgoing edges keyed by the event. Only a
// parent-child edge names a subject; any other edge an event carries is a
// link. The result is sorted and de-duplicated, so the follow-up status read
// is deterministic.
func SweepStateEventSubjects(outgoing map[string][]*types.Dependency) []string {
	seen := make(map[string]bool)
	for _, deps := range outgoing {
		for _, dep := range deps {
			if dep != nil && dep.Type == types.DepParentChild {
				seen[dep.DependsOnID] = true
			}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// SweepLiveSubjectEvents returns the events whose subject is in live: the ones
// a sweep holds back. The caller puts in live the subjects that are not done
// and the closed ones the sweep is holding for a live dependent. An event
// whose subject is neither, or is gone, is not in the result, so it is swept
// like any other closed row.
func SweepLiveSubjectEvents(outgoing map[string][]*types.Dependency, live map[string]bool) map[string]bool {
	held := make(map[string]bool)
	for event, deps := range outgoing {
		for _, dep := range deps {
			if dep != nil && dep.Type == types.DepParentChild && live[dep.DependsOnID] {
				held[event] = true
				break
			}
		}
	}
	return held
}
