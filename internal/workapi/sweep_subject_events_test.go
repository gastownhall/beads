package workapi

import (
	"reflect"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

func TestSweepStateEventIDsKeepsOnlyEventsInCandidateOrder(t *testing.T) {
	candidates := []*types.Issue{
		{ID: "bd-2", IssueType: types.TypeEvent},
		{ID: "bd-task", IssueType: types.TypeTask},
		nil,
		{ID: "bd-1", IssueType: types.TypeEvent},
		{ID: "bd-epic", IssueType: types.TypeEpic},
	}
	if got, want := SweepStateEventIDs(candidates), []string{"bd-2", "bd-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("SweepStateEventIDs = %v, want %v", got, want)
	}
	if got := SweepStateEventIDs([]*types.Issue{{ID: "bd-task", IssueType: types.TypeTask}}); len(got) != 0 {
		t.Errorf("SweepStateEventIDs with no event = %v, want none: a sweep with no event reads no edge", got)
	}
}

// subjectEventEdges is three events under two subjects, plus the edges that
// must name no subject: a related edge and a blocks edge an event carries.
func subjectEventEdges() map[string][]*types.Dependency {
	edge := func(event, target string, t types.DependencyType) *types.Dependency {
		return &types.Dependency{IssueID: event, DependsOnID: target, Type: t}
	}
	return map[string][]*types.Dependency{
		"ev-live-1": {edge("ev-live-1", "subj-live", types.DepParentChild)},
		"ev-live-2": {nil, edge("ev-live-2", "subj-other", types.DepRelated), edge("ev-live-2", "subj-live", types.DepParentChild)},
		"ev-done":   {edge("ev-done", "subj-done", types.DepParentChild)},
		"ev-cites":  {edge("ev-cites", "subj-cited", types.DepRelated), edge("ev-cites", "subj-gate", types.DepBlocks)},
	}
}

func TestSweepStateEventSubjectsAreTheParentChildTargetsSortedOnce(t *testing.T) {
	got := SweepStateEventSubjects(subjectEventEdges())
	if want := []string{"subj-done", "subj-live"}; !reflect.DeepEqual(got, want) {
		t.Errorf("SweepStateEventSubjects = %v, want %v (parent-child targets only, sorted, each once)", got, want)
	}
	if got := SweepStateEventSubjects(nil); len(got) != 0 {
		t.Errorf("SweepStateEventSubjects(nil) = %v, want none", got)
	}
}

func TestSweepLiveSubjectEventsHoldsOnlyEventsUnderALiveSubject(t *testing.T) {
	// Every target is live except the closed subject, so an edge type that
	// wrongly counted would hold ev-cites, and a status that was not asked
	// would hold ev-done.
	live := map[string]bool{"subj-live": true, "subj-other": true, "subj-cited": true, "subj-gate": true}
	got := SweepLiveSubjectEvents(subjectEventEdges(), live)
	if want := map[string]bool{"ev-live-1": true, "ev-live-2": true}; !reflect.DeepEqual(got, want) {
		t.Errorf("SweepLiveSubjectEvents = %v, want %v", got, want)
	}
	if got := SweepLiveSubjectEvents(subjectEventEdges(), nil); len(got) != 0 {
		t.Errorf("SweepLiveSubjectEvents with no live subject = %v, want none", got)
	}
}
