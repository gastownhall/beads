package conformance

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// This file holds the contract every implementation of publicops.LabelEditor
// must satisfy. Each case asserts what issueops/labeleditor.go PROMISES, cited
// by symbol.
//
// THERE IS ONE BODY BEHIND THE THREE WIRINGS. All three legs run
// internal/storage/issueops/label_editor.go: the two Dolt-backed stores wrap
// RenameLabelRoleInTx / PropagateLabelInTx in their own write transaction, and
// the unit-of-work provider reaches the same functions through the domain
// label repository. So a three-leg run is ONE reading plus two wrapper
// checks, never "three backends agree". The cases are written for that: they
// assert SENTINELS rather than message text, read RAW ROWS (labels, events)
// rather than asking the role what it did, and take history DELTAS around the
// call.
//
// THE ONE-TRANSACTION PROMISE IS PINNED BY FAULT INJECTION, not by a
// single-threaded happy path (which cannot falsify it). The FaultLeavesNothing
// cases install a BEFORE INSERT trigger through the fixture's Exec hook that
// fails the event insert of ONE carrier or child, then assert the failed call
// left no row behind anywhere it writes (labels, events, the journal, version
// rows, history and the working set), and repeat for every carrier so one run
// fails on the last row processed. A backend without an Exec seam SKIPS them,
// loudly. Concurrent interleavings are not pinned here: a race case would be
// flaky at three engines.
//
// EVERY CASE NAMESPACES ITS IDS AND LABELS with the fixture's IssuePrefix and
// its own tag, because the legs share one database across a role's cases and
// a rename is workspace-wide.

// LabelEditorFixture supplies adapter-specific storage access for the label
// editor assertions. Every field but the last is named and typed exactly like
// the per-backend roleFixtureKit hook it is filled from.
type LabelEditorFixture struct {
	// IssuePrefix namespaces the ids and labels each assertion seeds.
	IssuePrefix string
	// LabelEditor is the surface under test.
	LabelEditor publicops.LabelEditor
	// CreateIssue seeds a durable issue (with its Labels) in the issues plane.
	CreateIssue func(context.Context, *types.Issue, string) error
	// CreateWisp seeds an ephemeral issue (with its Labels) in the wisps plane.
	CreateWisp func(context.Context, *types.Issue, string) error
	// AddDependency seeds an edge; the propagate cases seed parent-child.
	AddDependency func(context.Context, *types.Dependency, string) error
	// QueryScalar runs a single-row query and scans it: how these cases read
	// the label and event ROWS.
	QueryScalar func(context.Context, string, []any, ...any) error
	// CountHistory reports how many history entries the fixture's branch has.
	// A nil hook makes the history cases SKIP.
	CountHistory func(context.Context) (int, error)
	// CommitPending puts everything written so far into the version history,
	// so a later CountHistory delta measures the call under test. Out of band,
	// like MetadataCASFixture.CommitPending. A nil hook makes the history
	// cases SKIP.
	CommitPending func(context.Context) error
	// Exec runs one raw statement on the fixture's database, out of band. The
	// fault-injection cases use it to install and drop a trigger that fails
	// one insert; a nil hook makes them SKIP.
	Exec func(context.Context, string) error
	// SetJournalEnabled turns durable journaling on or off for the workspace
	// under test, so the journal half of the propagate promise is observable
	// (a disabled journal records nothing either way). A nil hook makes the
	// journal case SKIP.
	SetJournalEnabled func(enabled bool)
}

// ── seeding and raw reads ───────────────────────────────────────────

func labelEditorSeed(t *testing.T, ctx context.Context, fixture LabelEditorFixture, issue *types.Issue) {
	t.Helper()
	if issue.Title == "" {
		issue.Title = issue.ID
	}
	if issue.Status == "" {
		issue.Status = types.StatusOpen
	}
	if issue.Status == types.StatusClosed && issue.ClosedAt == nil {
		closed := time.Now().UTC()
		issue.ClosedAt = &closed
	}
	issue.Priority, issue.IssueType = 2, types.TypeTask
	create := fixture.CreateIssue
	if issue.Ephemeral {
		create = fixture.CreateWisp
	}
	if err := create(ctx, issue, "seed"); err != nil {
		t.Fatalf("seed %s: %v", issue.ID, err)
	}
}

func labelEditorParentEdge(t *testing.T, ctx context.Context, fixture LabelEditorFixture, child, parent string) {
	t.Helper()
	if err := fixture.AddDependency(ctx, &types.Dependency{IssueID: child, DependsOnID: parent, Type: types.DepParentChild}, "seed"); err != nil {
		t.Fatalf("seed parent-child %s -> %s: %v", child, parent, err)
	}
}

// labelEditorLabelRows counts id's rows for label in its plane's label table.
func labelEditorLabelRows(t *testing.T, ctx context.Context, fixture LabelEditorFixture, id, label string, wisp bool) int {
	t.Helper()
	table := "labels"
	if wisp {
		table = "wisp_labels"
	}
	var n int
	if err := fixture.QueryScalar(ctx, "SELECT COUNT(*) FROM "+table+" WHERE issue_id = ? AND label = ?", []any{id, label}, &n); err != nil {
		t.Fatalf("count %s rows for %s/%s: %v", table, id, label, err)
	}
	return n
}

// labelEditorLabelAdded counts id's label_added events on the durable plane.
func labelEditorLabelAdded(t *testing.T, ctx context.Context, fixture LabelEditorFixture, id string) int {
	t.Helper()
	var n int
	if err := fixture.QueryScalar(ctx, "SELECT COUNT(*) FROM events WHERE issue_id = ? AND event_type = ?", []any{id, string(types.EventLabelAdded)}, &n); err != nil {
		t.Fatalf("count label_added events for %s: %v", id, err)
	}
	return n
}

func labelEditorHistory(t *testing.T, ctx context.Context, fixture LabelEditorFixture) (before func() int) {
	t.Helper()
	if fixture.CountHistory == nil || fixture.CommitPending == nil {
		t.Skip("this backend cannot observe or settle history")
	}
	if err := fixture.CommitPending(ctx); err != nil {
		t.Fatalf("CommitPending: %v", err)
	}
	start, err := fixture.CountHistory(ctx)
	if err != nil {
		t.Fatalf("CountHistory: %v", err)
	}
	return func() int {
		t.Helper()
		now, err := fixture.CountHistory(ctx)
		if err != nil {
			t.Fatalf("CountHistory: %v", err)
		}
		return now - start
	}
}

// ── rename ──────────────────────────────────────────────────────────

// RunLabelEditorRenameMovesTheLabelEverywhereAndCountsMerges pins
// LabelEditor.RenameLabel's sweep: both planes, closed and template carriers
// included, a carrier that already had the new label counted as a MERGE, and
// IDs naming every carrier. It reads the label ROWS, because a body that
// answered the right counts and wrote nothing would satisfy every assertion
// made through the role.
func RunLabelEditorRenameMovesTheLabelEverywhereAndCountsMerges(t *testing.T, ctx context.Context, fixture LabelEditorFixture) {
	t.Helper()
	oldLabel, newLabel := fixture.IssuePrefix+"-rn-old", fixture.IssuePrefix+"-rn-new"
	open := fixture.IssuePrefix + "-rn-open"
	merged := fixture.IssuePrefix + "-rn-merged"
	closed := fixture.IssuePrefix + "-rn-closed"
	template := fixture.IssuePrefix + "-rn-template"
	wisp := fixture.IssuePrefix + "-rn-wisp"
	bystander := fixture.IssuePrefix + "-rn-bystander"
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: open, Labels: []string{oldLabel, "keep"}})
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: merged, Labels: []string{oldLabel, newLabel}})
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: closed, Status: types.StatusClosed, Labels: []string{oldLabel}})
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: template, IsTemplate: true, Labels: []string{oldLabel}})
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: wisp, Ephemeral: true, Labels: []string{oldLabel}})
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: bystander, Labels: []string{"keep"}})

	result, err := fixture.LabelEditor.RenameLabel(ctx, publicops.RenameLabelRequest{OldLabel: oldLabel, NewLabel: newLabel, Actor: "renamer"})
	if err != nil {
		t.Fatalf("RenameLabel: %v", err)
	}
	if result.Renamed != 5 || result.Merged != 1 {
		t.Fatalf("RenameLabel = renamed %d merged %d, want 5 and 1", result.Renamed, result.Merged)
	}
	got := slices.Clone(result.IDs)
	slices.Sort(got)
	want := []string{closed, merged, open, template, wisp}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("RenameLabel IDs = %v, want %v", got, want)
	}
	for _, id := range []string{open, merged, closed, template, wisp} {
		isWisp := id == wisp
		if n := labelEditorLabelRows(t, ctx, fixture, id, oldLabel, isWisp); n != 0 {
			t.Errorf("%s still carries %q (%d rows)", id, oldLabel, n)
		}
		if n := labelEditorLabelRows(t, ctx, fixture, id, newLabel, isWisp); n != 1 {
			t.Errorf("%s carries %q %d times, want once", id, newLabel, n)
		}
	}
	if n := labelEditorLabelRows(t, ctx, fixture, open, "keep", false); n != 1 {
		t.Errorf("rename touched an unrelated label on %s", open)
	}
	if n := labelEditorLabelRows(t, ctx, fixture, bystander, newLabel, false); n != 0 {
		t.Errorf("rename labeled a non-carrier %s", bystander)
	}
}

// RunLabelEditorRenameWritesOneLabelRenamedEventPerCarrier pins the audit
// promise: every carrier, the merged one included, gets exactly one
// label_renamed event naming the old and new labels and the request's actor,
// in its own plane's events table.
func RunLabelEditorRenameWritesOneLabelRenamedEventPerCarrier(t *testing.T, ctx context.Context, fixture LabelEditorFixture) {
	t.Helper()
	oldLabel, newLabel := fixture.IssuePrefix+"-ev-old", fixture.IssuePrefix+"-ev-new"
	plain := fixture.IssuePrefix + "-ev-plain"
	merged := fixture.IssuePrefix + "-ev-merged"
	wisp := fixture.IssuePrefix + "-ev-wisp"
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: plain, Labels: []string{oldLabel}})
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: merged, Labels: []string{oldLabel, newLabel}})
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: wisp, Ephemeral: true, Labels: []string{oldLabel}})

	if _, err := fixture.LabelEditor.RenameLabel(ctx, publicops.RenameLabelRequest{OldLabel: oldLabel, NewLabel: newLabel, Actor: "rename-auditor"}); err != nil {
		t.Fatalf("RenameLabel: %v", err)
	}
	for _, id := range []string{plain, merged, wisp} {
		table := "events"
		if id == wisp {
			table = "wisp_events"
		}
		var n int
		if err := fixture.QueryScalar(ctx,
			"SELECT COUNT(*) FROM "+table+" WHERE issue_id = ? AND event_type = ? AND old_value = ? AND new_value = ? AND actor = ?",
			[]any{id, string(types.EventLabelRenamed), oldLabel, newLabel, "rename-auditor"}, &n); err != nil {
			t.Fatalf("count label_renamed for %s: %v", id, err)
		}
		if n != 1 {
			t.Errorf("%s has %d label_renamed events naming %q -> %q by rename-auditor, want exactly 1", id, n, oldLabel, newLabel)
		}
	}
}

// RunLabelEditorRenameWithNoCarriersIsANoOp pins the honest no-op: zero
// counts, a nil error (never ErrNotFound), and no history entry.
func RunLabelEditorRenameWithNoCarriersIsANoOp(t *testing.T, ctx context.Context, fixture LabelEditorFixture) {
	t.Helper()
	delta := labelEditorHistory(t, ctx, fixture)
	result, err := fixture.LabelEditor.RenameLabel(ctx, publicops.RenameLabelRequest{
		OldLabel: fixture.IssuePrefix + "-noop-nobody", NewLabel: fixture.IssuePrefix + "-noop-new", Actor: "renamer",
	})
	if err != nil {
		t.Fatalf("RenameLabel(no carriers) = %v, want nil", err)
	}
	if result.Renamed != 0 || result.Merged != 0 || len(result.IDs) != 0 {
		t.Fatalf("RenameLabel(no carriers) = %+v, want zeros", result)
	}
	if d := delta(); d != 0 {
		t.Fatalf("a no-op rename recorded %d history entries, want 0", d)
	}
}

// RunLabelEditorRenameRecordsOneHistoryEntry pins that a durable rename is ONE
// version-control entry, however many carriers it touched.
func RunLabelEditorRenameRecordsOneHistoryEntry(t *testing.T, ctx context.Context, fixture LabelEditorFixture) {
	t.Helper()
	oldLabel := fixture.IssuePrefix + "-hist-old"
	for _, tag := range []string{"a", "b", "c"} {
		labelEditorSeed(t, ctx, fixture, &types.Issue{ID: fixture.IssuePrefix + "-hist-" + tag, Labels: []string{oldLabel}})
	}
	delta := labelEditorHistory(t, ctx, fixture)
	result, err := fixture.LabelEditor.RenameLabel(ctx, publicops.RenameLabelRequest{OldLabel: oldLabel, NewLabel: fixture.IssuePrefix + "-hist-new", Actor: "renamer"})
	if err != nil {
		t.Fatalf("RenameLabel: %v", err)
	}
	if result.Renamed != 3 {
		t.Fatalf("Renamed = %d, want 3", result.Renamed)
	}
	if d := delta(); d != 1 {
		t.Fatalf("a three-carrier rename recorded %d history entries, want 1", d)
	}
}

// RunLabelEditorRenameRefusesAnUnusableRequest pins the request rules
// (LabelEditor's VALIDATION paragraph): every refusal matches ErrValidation,
// the same-name and reserved-prefix refusals match their own sentinels too,
// and a refusal writes nothing.
func RunLabelEditorRenameRefusesAnUnusableRequest(t *testing.T, ctx context.Context, fixture LabelEditorFixture) {
	t.Helper()
	label := fixture.IssuePrefix + "-bad-label"
	carrier := fixture.IssuePrefix + "-bad-carrier"
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: carrier, Labels: []string{label}})

	long := make([]byte, 300)
	for i := range long {
		long[i] = 'x'
	}
	for _, test := range []struct {
		name string
		req  publicops.RenameLabelRequest
		also error
	}{
		{"same name", publicops.RenameLabelRequest{OldLabel: label, NewLabel: label, Actor: "a"}, publicops.ErrRenameLabelSameName},
		{"same name after trimming", publicops.RenameLabelRequest{OldLabel: label, NewLabel: " " + label + " ", Actor: "a"}, publicops.ErrRenameLabelSameName},
		{"reserved new", publicops.RenameLabelRequest{OldLabel: label, NewLabel: "provides:thing", Actor: "a"}, publicops.ErrReservedLabel},
		{"reserved old", publicops.RenameLabelRequest{OldLabel: "provides:thing", NewLabel: label + "-x", Actor: "a"}, publicops.ErrReservedLabel},
		{"empty old", publicops.RenameLabelRequest{OldLabel: "  ", NewLabel: label + "-x", Actor: "a"}, nil},
		{"over-long new", publicops.RenameLabelRequest{OldLabel: label, NewLabel: string(long), Actor: "a"}, nil},
		{"no actor", publicops.RenameLabelRequest{OldLabel: label, NewLabel: label + "-x"}, nil},
	} {
		_, err := fixture.LabelEditor.RenameLabel(ctx, test.req)
		if !errors.Is(err, publicops.ErrValidation) {
			t.Errorf("%s: RenameLabel = %v, want ErrValidation", test.name, err)
		}
		if test.also != nil && !errors.Is(err, test.also) {
			t.Errorf("%s: RenameLabel = %v, want it to match %v too", test.name, err, test.also)
		}
	}
	if n := labelEditorLabelRows(t, ctx, fixture, carrier, label, false); n != 1 {
		t.Fatalf("a refused rename changed %s's labels", carrier)
	}
}

// ── propagate ───────────────────────────────────────────────────────

// RunLabelEditorPropagateLabelsEveryChildAndNothingElse pins
// LabelEditor.PropagateLabel's child set: an edge child, a dotted child with
// no edge at any depth, a closed child, a template child and a wisp child are
// labeled; the parent, a grandchild reached only through an edge, and an
// unrelated issue are not. It reads the label ROWS.
func RunLabelEditorPropagateLabelsEveryChildAndNothingElse(t *testing.T, ctx context.Context, fixture LabelEditorFixture) {
	t.Helper()
	label := fixture.IssuePrefix + "-pp-label"
	parent := fixture.IssuePrefix + "-pp"
	edgeChild := fixture.IssuePrefix + "-ppedge"
	dotted := parent + ".1"
	dottedDeep := parent + ".1.1"
	closed := fixture.IssuePrefix + "-ppclosed"
	template := fixture.IssuePrefix + "-pptemplate"
	wisp := fixture.IssuePrefix + "-ppwisp"
	grandchild := fixture.IssuePrefix + "-ppgrand"
	unrelated := fixture.IssuePrefix + "-ppother"
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: parent})
	for _, issue := range []*types.Issue{
		{ID: edgeChild}, {ID: dotted}, {ID: dottedDeep}, {ID: grandchild}, {ID: unrelated},
		{ID: closed, Status: types.StatusClosed},
		{ID: template, IsTemplate: true},
		{ID: wisp, Ephemeral: true},
	} {
		labelEditorSeed(t, ctx, fixture, issue)
	}
	for _, child := range []string{edgeChild, closed, template, wisp} {
		labelEditorParentEdge(t, ctx, fixture, child, parent)
	}
	labelEditorParentEdge(t, ctx, fixture, grandchild, edgeChild)

	result, err := fixture.LabelEditor.PropagateLabel(ctx, publicops.PropagateLabelRequest{ParentID: parent, Label: " " + label + " ", Actor: "propagator"})
	if err != nil {
		t.Fatalf("PropagateLabel: %v", err)
	}
	if result.ParentID != parent || result.Label != label {
		t.Fatalf("PropagateLabel echoed parent %q label %q, want %q and the trimmed %q", result.ParentID, result.Label, parent, label)
	}
	var got []string
	for _, child := range result.Children {
		if !child.Added {
			t.Errorf("child %s reported Added=false on a first propagate", child.ID)
		}
		got = append(got, child.ID)
	}
	slices.Sort(got)
	want := []string{edgeChild, dotted, dottedDeep, closed, template, wisp}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("PropagateLabel children = %v, want %v", got, want)
	}
	for _, id := range want {
		if n := labelEditorLabelRows(t, ctx, fixture, id, label, id == wisp); n != 1 {
			t.Errorf("child %s carries %q %d times, want once", id, label, n)
		}
	}
	for _, id := range []string{parent, grandchild, unrelated} {
		if n := labelEditorLabelRows(t, ctx, fixture, id, label, false); n != 0 {
			t.Errorf("%s is not a child but was labeled", id)
		}
	}
}

// RunLabelEditorPropagateWritesNothingForALabeledChild pins the event change
// (owner decision Q12): a child that already carries the label is reported
// Added=false and gets no label_added event; a child that gained it gets
// exactly one, by the request's actor; and a re-run writes nothing at all —
// no event, no history entry.
func RunLabelEditorPropagateWritesNothingForALabeledChild(t *testing.T, ctx context.Context, fixture LabelEditorFixture) {
	t.Helper()
	label := fixture.IssuePrefix + "-pa-label"
	parent := fixture.IssuePrefix + "-pa"
	fresh := parent + ".1"
	already := parent + ".2"
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: parent})
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: fresh})
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: already, Labels: []string{label}})
	alreadyBefore := labelEditorLabelAdded(t, ctx, fixture, already)
	freshBefore := labelEditorLabelAdded(t, ctx, fixture, fresh)

	result, err := fixture.LabelEditor.PropagateLabel(ctx, publicops.PropagateLabelRequest{ParentID: parent, Label: label, Actor: "propagator"})
	if err != nil {
		t.Fatalf("PropagateLabel: %v", err)
	}
	added := map[string]bool{}
	for _, child := range result.Children {
		added[child.ID] = child.Added
	}
	if len(added) != 2 || !added[fresh] || added[already] {
		t.Fatalf("PropagateLabel children = %+v, want %s added and %s not", result.Children, fresh, already)
	}
	if d := labelEditorLabelAdded(t, ctx, fixture, already) - alreadyBefore; d != 0 {
		t.Errorf("an already-labeled child got %d label_added events, want 0", d)
	}
	if d := labelEditorLabelAdded(t, ctx, fixture, fresh) - freshBefore; d != 1 {
		t.Errorf("a newly labeled child got %d label_added events, want 1", d)
	}
	var actor string
	if err := fixture.QueryScalar(ctx, "SELECT COALESCE(actor, '') FROM events WHERE issue_id = ? AND event_type = ?",
		[]any{fresh, string(types.EventLabelAdded)}, &actor); err != nil {
		t.Fatalf("read label_added actor: %v", err)
	}
	if actor != "propagator" {
		t.Errorf("label_added actor = %q, want the request's propagator", actor)
	}

	delta := labelEditorHistory(t, ctx, fixture)
	eventsBefore := labelEditorLabelAdded(t, ctx, fixture, fresh)
	rerun, err := fixture.LabelEditor.PropagateLabel(ctx, publicops.PropagateLabelRequest{ParentID: parent, Label: label, Actor: "propagator"})
	if err != nil {
		t.Fatalf("PropagateLabel re-run: %v", err)
	}
	for _, child := range rerun.Children {
		if child.Added {
			t.Errorf("re-run reported %s Added=true", child.ID)
		}
	}
	if len(rerun.Children) != 2 {
		t.Errorf("re-run children = %d, want both still reported", len(rerun.Children))
	}
	if d := labelEditorLabelAdded(t, ctx, fixture, fresh) - eventsBefore; d != 0 {
		t.Errorf("re-run wrote %d label_added events, want 0", d)
	}
	if d := delta(); d != 0 {
		t.Errorf("re-run recorded %d history entries, want 0", d)
	}
}

// RunLabelEditorPropagateRecordsOneHistoryEntry pins that a propagate that
// labeled several durable children is ONE version-control entry.
func RunLabelEditorPropagateRecordsOneHistoryEntry(t *testing.T, ctx context.Context, fixture LabelEditorFixture) {
	t.Helper()
	parent := fixture.IssuePrefix + "-ph"
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: parent})
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: parent + ".1"})
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: parent + ".2"})
	delta := labelEditorHistory(t, ctx, fixture)
	if _, err := fixture.LabelEditor.PropagateLabel(ctx, publicops.PropagateLabelRequest{ParentID: parent, Label: fixture.IssuePrefix + "-ph-label", Actor: "propagator"}); err != nil {
		t.Fatalf("PropagateLabel: %v", err)
	}
	if d := delta(); d != 1 {
		t.Fatalf("a two-child propagate recorded %d history entries, want 1", d)
	}
}

// RunLabelEditorPropagateRefusesAMissingParent pins ErrNotFound for a parent
// on neither plane, and that a parent with no children is a nil error with an
// empty (non-nil) Children.
func RunLabelEditorPropagateRefusesAMissingParent(t *testing.T, ctx context.Context, fixture LabelEditorFixture) {
	t.Helper()
	_, err := fixture.LabelEditor.PropagateLabel(ctx, publicops.PropagateLabelRequest{ParentID: fixture.IssuePrefix + "-nobody", Label: "x", Actor: "a"})
	if !errors.Is(err, publicops.ErrNotFound) {
		t.Fatalf("PropagateLabel(missing parent) = %v, want ErrNotFound", err)
	}
	lonely := fixture.IssuePrefix + "-lonely"
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: lonely})
	result, err := fixture.LabelEditor.PropagateLabel(ctx, publicops.PropagateLabelRequest{ParentID: lonely, Label: "x", Actor: "a"})
	if err != nil {
		t.Fatalf("PropagateLabel(childless parent) = %v, want nil", err)
	}
	if result.Children == nil || len(result.Children) != 0 {
		t.Fatalf("PropagateLabel(childless parent) children = %#v, want empty and non-nil", result.Children)
	}
}

// RunLabelEditorPropagateRefusesAnUnusableRequest pins the propagate request
// rules: an empty parent, an empty or reserved label and a missing actor are
// ErrValidation (the reserved one ErrReservedLabel too), and write nothing.
func RunLabelEditorPropagateRefusesAnUnusableRequest(t *testing.T, ctx context.Context, fixture LabelEditorFixture) {
	t.Helper()
	parent := fixture.IssuePrefix + "-pr"
	child := parent + ".1"
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: parent})
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: child})
	for _, test := range []struct {
		name string
		req  publicops.PropagateLabelRequest
		also error
	}{
		{"empty parent", publicops.PropagateLabelRequest{Label: "x", Actor: "a"}, nil},
		{"empty label", publicops.PropagateLabelRequest{ParentID: parent, Label: " ", Actor: "a"}, nil},
		{"reserved label", publicops.PropagateLabelRequest{ParentID: parent, Label: "provides:thing", Actor: "a"}, publicops.ErrReservedLabel},
		{"no actor", publicops.PropagateLabelRequest{ParentID: parent, Label: "x"}, nil},
	} {
		_, err := fixture.LabelEditor.PropagateLabel(ctx, test.req)
		if !errors.Is(err, publicops.ErrValidation) {
			t.Errorf("%s: PropagateLabel = %v, want ErrValidation", test.name, err)
		}
		if test.also != nil && !errors.Is(err, test.also) {
			t.Errorf("%s: PropagateLabel = %v, want it to match %v too", test.name, err, test.also)
		}
	}
	if n := labelEditorLabelRows(t, ctx, fixture, child, "provides:thing", false); n != 0 {
		t.Fatalf("a refused propagate labeled %s", child)
	}
}

// RunLabelEditorPropagateJournalsOnlyTheLabeledChild pins the journal half of
// the propagate promise (owner decision Q12): with journaling on, a child that
// already carried the label gets no journal record, and a child that gained
// it gets at least one.
func RunLabelEditorPropagateJournalsOnlyTheLabeledChild(t *testing.T, ctx context.Context, fixture LabelEditorFixture) {
	t.Helper()
	if fixture.SetJournalEnabled == nil {
		t.Skip("this backend cannot turn the durable journal on")
	}
	fixture.SetJournalEnabled(true)
	defer fixture.SetJournalEnabled(false)
	label := fixture.IssuePrefix + "-pj-label"
	parent := fixture.IssuePrefix + "-pj"
	fresh := parent + ".1"
	already := parent + ".2"
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: parent})
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: fresh})
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: already, Labels: []string{label}})
	journal := func(id string) int {
		t.Helper()
		var n int
		if err := fixture.QueryScalar(ctx, "SELECT COUNT(*) FROM bd_events_journal WHERE issue_id = ?", []any{id}, &n); err != nil {
			t.Fatalf("count journal rows for %s: %v", id, err)
		}
		return n
	}
	freshBefore, alreadyBefore := journal(fresh), journal(already)
	if _, err := fixture.LabelEditor.PropagateLabel(ctx, publicops.PropagateLabelRequest{ParentID: parent, Label: label, Actor: "propagator"}); err != nil {
		t.Fatalf("PropagateLabel: %v", err)
	}
	if d := journal(already) - alreadyBefore; d != 0 {
		t.Errorf("an already-labeled child got %d journal records, want 0", d)
	}
	if d := journal(fresh) - freshBefore; d < 1 {
		t.Errorf("a newly labeled child got %d journal records, want at least 1", d)
	}
}

// RunLabelEditorPropagateFromAWispParent pins that the parent may live on the
// wisp plane (PropagateLabel: "a ParentID that names no issue on EITHER
// plane is ErrNotFound"), so a wisp parent's children are labeled.
func RunLabelEditorPropagateFromAWispParent(t *testing.T, ctx context.Context, fixture LabelEditorFixture) {
	t.Helper()
	label := fixture.IssuePrefix + "-pw-label"
	parent := fixture.IssuePrefix + "-pwparent"
	child := parent + ".1"
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: parent, Ephemeral: true})
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: child, Ephemeral: true})
	result, err := fixture.LabelEditor.PropagateLabel(ctx, publicops.PropagateLabelRequest{ParentID: parent, Label: label, Actor: "propagator"})
	if err != nil {
		t.Fatalf("PropagateLabel(wisp parent) = %v, want the wisp parent found", err)
	}
	if len(result.Children) != 1 || result.Children[0].ID != child || !result.Children[0].Added {
		t.Fatalf("PropagateLabel(wisp parent) children = %+v, want %s added", result.Children, child)
	}
	if n := labelEditorLabelRows(t, ctx, fixture, child, label, true); n != 1 {
		t.Fatalf("wisp child carries %q %d times, want once", label, n)
	}
}

// RunLabelEditorLabelIdentityIsCaseSensitive pins that label identity is the
// exact string, as everywhere else in the store: a rename that only changes
// case is a rename, not ErrRenameLabelSameName, and a child carrying a label
// that differs only in case does not already carry the propagated one.
func RunLabelEditorLabelIdentityIsCaseSensitive(t *testing.T, ctx context.Context, fixture LabelEditorFixture) {
	t.Helper()
	upper, lower := fixture.IssuePrefix+"-CASE-label", fixture.IssuePrefix+"-case-label"
	carrier := fixture.IssuePrefix + "-case-carrier"
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: carrier, Labels: []string{upper}})
	result, err := fixture.LabelEditor.RenameLabel(ctx, publicops.RenameLabelRequest{OldLabel: upper, NewLabel: lower, Actor: "renamer"})
	if err != nil {
		t.Fatalf("RenameLabel(%q -> %q) = %v, want a case-only rename to proceed", upper, lower, err)
	}
	if result.Renamed != 1 || labelEditorLabelRows(t, ctx, fixture, carrier, lower, false) != 1 ||
		labelEditorLabelRows(t, ctx, fixture, carrier, upper, false) != 0 {
		t.Fatalf("case-only rename = %+v, want %s moved from %q to %q", result, carrier, upper, lower)
	}

	parent := fixture.IssuePrefix + "-casep"
	child := parent + ".1"
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: parent})
	labelEditorSeed(t, ctx, fixture, &types.Issue{ID: child, Labels: []string{lower}})
	propagated, err := fixture.LabelEditor.PropagateLabel(ctx, publicops.PropagateLabelRequest{ParentID: parent, Label: upper, Actor: "propagator"})
	if err != nil {
		t.Fatalf("PropagateLabel: %v", err)
	}
	if len(propagated.Children) != 1 || !propagated.Children[0].Added {
		t.Fatalf("PropagateLabel(%q) over a child carrying %q = %+v, want it Added", upper, lower, propagated.Children)
	}
	if n := labelEditorLabelRows(t, ctx, fixture, child, upper, false); n != 1 {
		t.Fatalf("child carries %q %d times, want once", upper, n)
	}
}

// ── fault injection ─────────────────────────────────────────────────

// labelEditorWriteState is everything a failed call must leave unchanged.
type labelEditorWriteState struct {
	labels, wispLabels, events, wispEvents int
	journal, versions                      int
	journalOK, versionsOK                  bool
	history, statusRows                    int
	perID                                  map[string][2]int
}

func labelEditorSnapshot(t *testing.T, ctx context.Context, f LabelEditorFixture, like string, ids []string, wisps map[string]bool, a, b string) labelEditorWriteState {
	t.Helper()
	count := func(q string, args ...any) (int, error) {
		var n int
		err := f.QueryScalar(ctx, q, args, &n)
		return n, err
	}
	must := func(q string, args ...any) int {
		n, err := count(q, args...)
		if err != nil {
			t.Fatalf("snapshot query %q: %v", q, err)
		}
		return n
	}
	s := labelEditorWriteState{perID: map[string][2]int{}}
	s.labels = must("SELECT COUNT(*) FROM labels WHERE issue_id LIKE ?", like)
	s.wispLabels = must("SELECT COUNT(*) FROM wisp_labels WHERE issue_id LIKE ?", like)
	s.events = must("SELECT COUNT(*) FROM events WHERE issue_id LIKE ?", like)
	s.wispEvents = must("SELECT COUNT(*) FROM wisp_events WHERE issue_id LIKE ?", like)
	if n, err := count("SELECT COUNT(*) FROM bd_events_journal"); err == nil {
		s.journal, s.journalOK = n, true
	}
	if n, err := count("SELECT COUNT(*) FROM issue_versions"); err == nil {
		s.versions, s.versionsOK = n, true
	}
	if f.CountHistory != nil {
		h, err := f.CountHistory(ctx)
		if err != nil {
			t.Fatalf("CountHistory: %v", err)
		}
		s.history = h
	}
	if n, err := count("SELECT COUNT(*) FROM dolt_status"); err == nil {
		s.statusRows = n
	} else {
		s.statusRows = -1
	}
	for _, id := range ids {
		table := "labels"
		if wisps[id] {
			table = "wisp_labels"
		}
		s.perID[id] = [2]int{
			must("SELECT COUNT(*) FROM "+table+" WHERE issue_id = ? AND label = ?", id, a),
			must("SELECT COUNT(*) FROM "+table+" WHERE issue_id = ? AND label = ?", id, b),
		}
	}
	return s
}

func labelEditorAssertUnchanged(t *testing.T, what string, before, after labelEditorWriteState) {
	t.Helper()
	diff := func(name string, x, y int) {
		if x != y {
			t.Errorf("%s: PARTIAL STATE: %s changed %d -> %d after a failed call", what, name, x, y)
		}
	}
	diff("labels rows", before.labels, after.labels)
	diff("wisp_labels rows", before.wispLabels, after.wispLabels)
	diff("events rows", before.events, after.events)
	diff("wisp_events rows", before.wispEvents, after.wispEvents)
	if before.journalOK && after.journalOK {
		diff("bd_events_journal rows", before.journal, after.journal)
	}
	if before.versionsOK && after.versionsOK {
		diff("issue_versions rows", before.versions, after.versions)
	}
	diff("history entries", before.history, after.history)
	diff("dolt_status rows", before.statusRows, after.statusRows)
	for id, b := range before.perID {
		if a := after.perID[id]; a != b {
			t.Errorf("%s: PARTIAL STATE: %s label rows %v -> %v", what, id, b, a)
		}
	}
}

// labelEditorFailInsert installs a trigger that fails the eventType insert
// for failID into table, and returns its removal.
func labelEditorFailInsert(t *testing.T, ctx context.Context, f LabelEditorFixture, table string, eventType types.EventType, failID string) func() {
	t.Helper()
	name := "label_editor_fault_" + table
	_ = f.Exec(ctx, "DROP TRIGGER IF EXISTS "+name)
	stmt := "CREATE TRIGGER " + name + " BEFORE INSERT ON " + table + " FOR EACH ROW BEGIN " +
		"IF NEW.event_type = '" + string(eventType) + "' AND NEW.issue_id = '" + failID + "' THEN " +
		"SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'label editor injected failure'; END IF; END"
	if err := f.Exec(ctx, stmt); err != nil {
		t.Fatalf("create trigger on %s: %v", table, err)
	}
	if f.CommitPending != nil {
		if err := f.CommitPending(ctx); err != nil {
			t.Fatalf("CommitPending after trigger: %v", err)
		}
	}
	return func() {
		if err := f.Exec(ctx, "DROP TRIGGER IF EXISTS "+name); err != nil {
			t.Errorf("drop trigger %s: %v", name, err)
		}
		if f.CommitPending != nil {
			if err := f.CommitPending(ctx); err != nil {
				t.Errorf("CommitPending after drop: %v", err)
			}
		}
	}
}

// RunLabelEditorRenameFaultLeavesNothing pins RenameLabel's all-or-nothing
// promise: the label_renamed insert of EACH carrier in turn (durable, merged
// and wisp) is made to fail, and the failed rename must leave no partial
// state. A control run without the trigger then renames everything.
func RunLabelEditorRenameFaultLeavesNothing(t *testing.T, ctx context.Context, f LabelEditorFixture) {
	t.Helper()
	if f.Exec == nil {
		t.Skip("this backend publishes no raw-statement seam to inject a failure through")
	}
	p := f.IssuePrefix + "-firn"
	oldLabel, newLabel := p+"-old", p+"-new"
	durable := []string{p + "-a", p + "-b", p + "-c"}
	merged := p + "-m"
	wisp := p + "-w"
	for _, id := range durable {
		labelEditorSeed(t, ctx, f, &types.Issue{ID: id, Labels: []string{oldLabel}})
	}
	labelEditorSeed(t, ctx, f, &types.Issue{ID: merged, Labels: []string{oldLabel, newLabel}})
	labelEditorSeed(t, ctx, f, &types.Issue{ID: wisp, Ephemeral: true, Labels: []string{oldLabel}})
	all := append(append([]string{}, durable...), merged, wisp)
	wisps := map[string]bool{wisp: true}
	if f.CommitPending != nil {
		if err := f.CommitPending(ctx); err != nil {
			t.Fatalf("CommitPending: %v", err)
		}
	}
	for _, failID := range all {
		table := "events"
		if wisps[failID] {
			table = "wisp_events"
		}
		drop := labelEditorFailInsert(t, ctx, f, table, types.EventLabelRenamed, failID)
		before := labelEditorSnapshot(t, ctx, f, p+"-%", all, wisps, oldLabel, newLabel)
		res, err := f.LabelEditor.RenameLabel(ctx, publicops.RenameLabelRequest{OldLabel: oldLabel, NewLabel: newLabel, Actor: "fi-renamer"})
		if err == nil {
			t.Errorf("rename failing on %s: nil error, result %+v", failID, res)
		}
		after := labelEditorSnapshot(t, ctx, f, p+"-%", all, wisps, oldLabel, newLabel)
		labelEditorAssertUnchanged(t, "rename failing on "+failID, before, after)
		drop()
	}
	res, err := f.LabelEditor.RenameLabel(ctx, publicops.RenameLabelRequest{OldLabel: oldLabel, NewLabel: newLabel, Actor: "fi-renamer"})
	if err != nil || res.Renamed != len(all) || res.Merged != 1 {
		t.Fatalf("control rename = %+v, %v; want renamed %d merged 1", res, err, len(all))
	}
}

// RunLabelEditorPropagateFaultLeavesNothing pins PropagateLabel's
// all-or-nothing promise the same way: the label_added insert of EACH child
// that lacks the label (durable and wisp) is made to fail in turn.
func RunLabelEditorPropagateFaultLeavesNothing(t *testing.T, ctx context.Context, f LabelEditorFixture) {
	t.Helper()
	if f.Exec == nil {
		t.Skip("this backend publishes no raw-statement seam to inject a failure through")
	}
	parent := f.IssuePrefix + "-fipp"
	label := parent + "-label"
	children := []string{parent + ".1", parent + ".2", parent + ".3"}
	already := parent + ".4"
	wisp := f.IssuePrefix + "-fippw"
	labelEditorSeed(t, ctx, f, &types.Issue{ID: parent})
	for _, id := range children {
		labelEditorSeed(t, ctx, f, &types.Issue{ID: id})
	}
	labelEditorSeed(t, ctx, f, &types.Issue{ID: already, Labels: []string{label}})
	labelEditorSeed(t, ctx, f, &types.Issue{ID: wisp, Ephemeral: true})
	labelEditorParentEdge(t, ctx, f, wisp, parent)
	targets := append(append([]string{}, children...), wisp)
	all := append(append([]string{}, targets...), already, parent)
	wisps := map[string]bool{wisp: true}
	if f.CommitPending != nil {
		if err := f.CommitPending(ctx); err != nil {
			t.Fatalf("CommitPending: %v", err)
		}
	}
	for _, failID := range targets {
		table := "events"
		if wisps[failID] {
			table = "wisp_events"
		}
		drop := labelEditorFailInsert(t, ctx, f, table, types.EventLabelAdded, failID)
		before := labelEditorSnapshot(t, ctx, f, f.IssuePrefix+"-fipp%", all, wisps, label, label)
		res, err := f.LabelEditor.PropagateLabel(ctx, publicops.PropagateLabelRequest{ParentID: parent, Label: label, Actor: "fi-propagator"})
		if err == nil {
			t.Errorf("propagate failing on %s: nil error, result %+v", failID, res)
		}
		after := labelEditorSnapshot(t, ctx, f, f.IssuePrefix+"-fipp%", all, wisps, label, label)
		labelEditorAssertUnchanged(t, "propagate failing on "+failID, before, after)
		drop()
	}
	res, err := f.LabelEditor.PropagateLabel(ctx, publicops.PropagateLabelRequest{ParentID: parent, Label: label, Actor: "fi-propagator"})
	if err != nil {
		t.Fatalf("control propagate: %v", err)
	}
	added := 0
	for _, c := range res.Children {
		if c.Added {
			added++
		}
	}
	if len(res.Children) != len(targets)+1 || added != len(targets) {
		t.Fatalf("control propagate = %+v; want %d children, %d added", res, len(targets)+1, len(targets))
	}
}
