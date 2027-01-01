package main

import (
	"context"
	"fmt"
	"time"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
	"github.com/steveyegge/beads/issueops"
)

// `bd gc`'s decay selects closed beads outside issueops.Sweeper, so what is
// here is a thin call into the SAME pure function
// (workapi.FilterSweepCandidates) the role applies below both front doors,
// plus gc's own warning line. One definition, two callers: gc and the role
// cannot come to disagree about what "a closed bead safe to delete" means.
//
// The other retention doors outside the role — `bd admin cleanup` and the
// stale-closed-issues doctor fix — select by their own rules and delete with
// no tombstone (cleanup through the Deleter role, the doctor fix row by row),
// so each holds back the beads of a retained type: cleanup through
// holdBackRetainedTypes, the doctor fix, in its own package, through the
// workapi partition itself. Each reads types.retained with its selection, on
// one snapshot (storage.SearchIssuesWithConfig). `bd mol wisp gc` does not
// consult the setting; SweepRequest.RetainIDs says why.
//
// All three doors (gc's decay, cleanup and the doctor fix) then hold back the
// closed beads a live bead still depends on through a parent-child, tracks or
// blocks edge, by the walk `bd prune` and `bd purge` run under the role's
// SweepRequest.ProtectLiveDependents. gc and cleanup do it through
// holdBackLiveDependents, the doctor fix through the same store read
// (storage.LiveDependentsReader) and workapi partition. Without it each door
// deleted the closed parent of an open child and left the child with no edge.
// The walk is one body, but each door runs it over its own candidates, so
// what a door keeps follows from those candidates and is not promised to
// match what `bd prune` keeps: gc and cleanup select closed wisps as well as
// durable beads, where `bd prune` selects the durable tier alone. The
// proxied-server route of gc's decay (readProxiedDecayCandidates) does not
// hold them back yet.

type closedDeletionCandidateStats = issueops.SweepSkips

// filterClosedDeletionCandidates keeps the closed, unpinned, old-enough
// candidates and reports what it held back. `bd gc` matches no glob, so it
// passes the empty pattern, which admits everything.
func filterClosedDeletionCandidates(issues []*types.Issue, cutoff *time.Time) ([]*types.Issue, closedDeletionCandidateStats) {
	return workapi.FilterSweepCandidates(issues, "", cutoff)
}

func warnClosedDeletionSafetySkips(stats closedDeletionCandidateStats) {
	if workapi.SweepDefenseSkips(stats) == 0 {
		return
	}
	WarnError("skipped %d deletion candidate(s) after closed_at safety recheck (nil=%d, non_closed=%d, missing_closed_at=%d, too_recent=%d)",
		workapi.SweepDefenseSkips(stats),
		stats.Unreadable,
		stats.NotClosed,
		stats.UnknownClosedAt,
		stats.ClosedAtOrAfterCutoff,
	)
}

// holdBackRetainedTypes keeps a retention door that cannot retire an id off
// the beads whose type the workspace retains (issueops.SettingKeyTypesRetained):
// `bd gc`'s decay and `bd admin cleanup`. It is the same
// partition the Sweeper role applies to a sweep without RetainIDs: those
// commands delete by id and write no tombstone, so a retained bead is never
// theirs to take. setting is the stored value of types.retained, read from the
// workspace database with the selection; a caller that cannot read it must
// fail rather than pass "".
func holdBackRetainedTypes(issues []*types.Issue, setting string) ([]*types.Issue, int) {
	return workapi.PartitionSweepRetainedTypes(issues, workapi.RetainedTypesFromSetting(setting))
}

// retainedTypesKeptLine is the text line for a bulk delete's kept count; noun
// names what was kept ("closed issue(s)").
func retainedTypesKeptLine(kept int, noun string) string {
	return fmt.Sprintf("  Kept %d %s of a retained type (types.retained) — only bd prune/purge --retain-ids deletes them", kept, noun)
}

// holdBackLiveDependents keeps a retention door outside the Sweeper role (`bd
// gc`'s decay and `bd admin cleanup`) off the closed beads a live bead still
// depends on through a parent-child, tracks or blocks edge, directly or
// through another of the issues. It is the read and the partition the role
// applies under SweepRequest.ProtectLiveDependents, run over the door's own
// candidates, so a change to the role's walk reaches the door too; what it
// keeps follows from those candidates and is not promised to match what `bd
// prune` keeps. It runs after holdBackRetainedTypes, as the role's protection
// runs after the retained-type hold-back.
//
// A failed read is returned, never taken as "nothing is protected": the
// caller fails before it deletes anything. The read is a transaction of its
// own, separate from the selection and from the deletes, as those two
// already are.
func holdBackLiveDependents(ctx context.Context, s storage.DoltStorage, issues []*types.Issue) ([]*types.Issue, int, error) {
	protected, err := storage.ReadLiveDependents(ctx, s, issues)
	if err != nil {
		return nil, 0, fmt.Errorf("reading which closed issues a live issue depends on: %w", err)
	}
	kept, held := workapi.PartitionSweepLiveDependents(issues, protected)
	return kept, held, nil
}

// liveDependentsKeptLine is the text line for a bulk delete's count of beads
// kept for a live dependent; noun names what was kept ("closed issue(s)").
func liveDependentsKeptLine(kept int, noun string) string {
	return fmt.Sprintf("  Kept %d %s a live issue depends on (parent-child, tracks or blocks) — bd delete removes one on purpose", kept, noun)
}

// warnIgnoredYAMLRetainedTypes prints config.RetainedTypesYAMLWarning to
// stderr, if there is one. That layer is never read for the setting — every
// sweep and bulk delete reads the workspace database, so a shared workspace
// has one rule — so every bulk delete that honors types.retained calls it
// before it selects (the doctor fix through its own copy of this call).
func warnIgnoredYAMLRetainedTypes() {
	if msg := config.RetainedTypesYAMLWarning(); msg != "" {
		WarnError("%s", msg)
	}
}

// retentionReport is the --json members a bulk delete outside the Sweeper
// role adds for what it held back, under the names the sweeps use:
// retention_required for the beads of a retained type and
// live_dependent_skipped for the beads a live bead depends on. A member is
// absent when its count is zero, and the report is nil when both are, so a
// door that held nothing back keeps its old shape.
func retentionReport(retained, liveDependent int) map[string]interface{} {
	if retained == 0 && liveDependent == 0 {
		return nil
	}
	report := make(map[string]interface{}, 2)
	if retained > 0 {
		report["retention_required"] = retained
	}
	if liveDependent > 0 {
		report["live_dependent_skipped"] = liveDependent
	}
	return report
}
