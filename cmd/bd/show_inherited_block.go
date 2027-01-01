package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// inheritedBlockReads is what the notice reads from the store.
//
// IsBlocked is the stored is_blocked flag of one id, and the open blockers the
// id names through its own edges. An issue held only through its parent reads
// (true, nil): the flag is inherited, and no edge of its own explains it.
//
// GetDependencyRecordsForIssues is the outbound edges of a set of ids, issues
// and wisps alike. The notice reads a blocked parent's edges for a waits-for
// edge, and the edges of the parent's blockers for their parent-child edges.
type inheritedBlockReads interface {
	IsBlocked(ctx context.Context, id string) (blocked bool, blockers []string, err error)
	GetDependencyRecordsForIssues(ctx context.Context, ids []string) (map[string][]*types.Dependency, error)
}

// inheritedBlockSubtreeDepth is how many parent-child edges the notice climbs
// from one of a parent's blockers looking for that parent. It is the depth to
// which the engine decides that a blocker lies inside the parent's own subtree
// (subtreeWalkDepth in internal/storage/issueops/blocked_consistency.go): a
// blocker further below the parent reads as outside it, to the engine and so to
// the notice. TestInheritedBlockNoteOverCloseGates seeds a close gate one edge
// past that depth on a real store, so deepening the engine's walk alone fails
// it.
const inheritedBlockSubtreeDepth = 4

// inheritedBlockNote returns the notice `bd show` prints for an open issue
// that bd ready does not offer although nothing it depends on is open, because
// its parent is blocked. It returns "" when that is not so, when a read fails,
// and when the issue has an edge the notice cannot judge: the notice is a
// claim about the data, so it prints nothing it has not read.
//
// Without it the text view shows such an issue as open under an ordinary
// PARENT row. `bd dep add <parent> <blocker>` answers "Added dependency" and
// `bd create --parent <blocked-parent>` prints its usual receipt, so the first
// place a reader learns the issue is held is its absence from bd ready, and
// only bd blocked and bd ready --explain say why.
//
// Every clause of the notice is one of the reads below and nothing is inferred
// between them: the issue's stored flag, the absence of an open blocker of its
// own, and the parent's flag with those of the parent's blockers that hold its
// children (exogenousBlockers). A parent that carries the flag with no blocker
// of its own is held through its own parent, and the notice points at it
// rather than walking the chain.
//
// The parent's blockers are named as the engine propagates them. A
// parent-child edge carries only a parent's EXOGENOUS blockedness
// (gastownhall/beads#6506): a parent that blocks on its own children, the
// close-gate idiom, does not hold them for it. So a blocker inside the
// parent's subtree is no reason this issue is held, and the notice leaves it
// out. Inside is the engine's test and not a reading of the tree: every
// parent-child path up from the blocker reaches the parent (everyPathReaches).
// A blocker with a second parent outside the subtree is exogenous to the
// engine, this issue itself included, and the notice names it. A parent all of
// whose blockers are inside its subtree holds its children, if at all, through
// an ancestor of its own; the notice does not climb to that ancestor, and
// names no cause for such a parent rather than a wrong one.
//
// "No open blocker of its own" is IsBlocked's empty list, which two kinds of
// edge make no proof of. A waits-for gate holds while its spawner has an open
// child, whatever the spawner's own status, and the list names the gate only
// while the spawner is open. An edge whose far end has no row in this database
// (an `external:` reference, a cross-repo id) is in neither the rendered
// listing nor the list. The notice says nothing for an issue with a waits-for
// edge, or for one whose listing the caller cannot vouch shows every outbound
// edge (allShown, from the counts the renderer reads for
// warnUnresolvableDepEdges); it reads nothing for either. A parent's list is no
// account of its hold when the parent has a waits-for edge either, so the
// notice names no cause for such a parent (parentHoldClause).
func inheritedBlockNote(ctx context.Context, issue *types.Issue, deps []*types.IssueWithDependencyMetadata, allShown bool, reads inheritedBlockReads) string {
	if issue == nil || reads == nil || issue.Status != types.StatusOpen || !allShown {
		return ""
	}
	parents, judged := inheritedBlockParents(deps)
	if !judged || len(parents) == 0 {
		return ""
	}
	blocked, own, err := reads.IsBlocked(ctx, issue.ID)
	if err != nil || !blocked || len(own) > 0 {
		return ""
	}
	for _, parentID := range parents {
		if clause := parentHoldClause(ctx, reads, parentID); clause != "" {
			return fmt.Sprintf("note: %s is not in bd ready and has no open blocker of its own: its parent %s %s",
				printedIssueID(issue.ID), printedIssueID(parentID), clause)
		}
	}
	return ""
}

// inheritedBlockParents returns the parents an issue's listing names, in
// order, and false when the listing holds a waits-for edge, which leaves
// IsBlocked's empty list no proof that the issue has no blocker of its own.
func inheritedBlockParents(deps []*types.IssueWithDependencyMetadata) ([]string, bool) {
	var parents []string
	for _, dep := range deps {
		if dep == nil {
			continue
		}
		switch dep.DependencyType {
		case types.DepParentChild:
			parents = append(parents, dep.ID)
		case types.DepWaitsFor:
			return nil, false
		}
	}
	return parents, true
}

// parentHoldClause is how parentID holds its children, as the notice's
// last clause, or "" when the reads do not show that it does: the parent is
// not blocked, a read failed, the parent has a waits-for edge, or no blocker
// it names holds its children.
//
// A parent's waits-for edge leaves its IsBlocked list no account of its hold,
// in either direction. The list names the gate's spawner whenever the spawner
// is open, although the gate holds only while the spawner has an open child
// (an open spawner with no child holds nothing yet, and an any-children gate
// one of whose children closed holds nothing any more). And it leaves the
// spawner out once it closes, although the gate holds as long as the spawner
// has an open child, which would make the parent read as held through its own
// parent. The notice tells neither apart from the list, so it names no cause
// for such a parent, as it names none for an issue with a waits-for edge of
// its own.
func parentHoldClause(ctx context.Context, reads inheritedBlockReads, parentID string) string {
	blocked, blockers, err := reads.IsBlocked(ctx, parentID)
	if err != nil || !blocked {
		return ""
	}
	if gated, err := hasWaitsForEdge(ctx, reads, parentID); err != nil || gated {
		return ""
	}
	if len(blockers) == 0 {
		return fmt.Sprintf("is held the same way (see: bd show %s)", printedIssueID(parentID))
	}
	exogenous, err := exogenousBlockers(ctx, reads, parentID, blockers)
	if err != nil || len(exogenous) == 0 {
		return ""
	}
	return "is blocked by " + printedBlockers(exogenous)
}

// hasWaitsForEdge reports whether id has an outbound waits-for edge.
func hasWaitsForEdge(ctx context.Context, reads inheritedBlockReads, id string) (bool, error) {
	edges, err := reads.GetDependencyRecordsForIssues(ctx, []string{id})
	if err != nil {
		return false, err
	}
	for _, dep := range edges[id] {
		if dep != nil && dep.Type == types.DepWaitsFor {
			return true, nil
		}
	}
	return false, nil
}

// exogenousBlockers keeps those of parentID's blockers, as IsBlocked spells
// them, that hold parentID's children, in their order: the ones the engine
// reads as outside the parent's own subtree. One kind is left out without a
// read. An `external:` reference holds no child: the stored flag never counts
// one (the engine's legs join issue and wisp rows), and the
// external-dependency policy holds back only the issue that names it. Any
// other blocker is inside when every parent-child path up from it reaches
// parentID (everyPathReaches). The shown issue is walked like any other
// blocker: it is the parent's child, and it is still exogenous when it has a
// second parent outside the parent's subtree.
func exogenousBlockers(ctx context.Context, reads inheritedBlockReads, parentID string, blockers []string) ([]string, error) {
	var exogenous []string
	for _, s := range blockers {
		b := issueops.ParseBlocker(s)
		if b.External() {
			continue
		}
		inside, err := everyPathReaches(ctx, reads, b.ID, parentID)
		if err != nil {
			return nil, err
		}
		if !inside {
			exogenous = append(exogenous, s)
		}
	}
	return exogenous, nil
}

// everyPathReaches reports whether every parent-child path up from id reaches
// ancestor within inheritedBlockSubtreeDepth edges, reading one level of
// parents at a time. It is false when any path ends, or is cut at that depth,
// before it reaches ancestor, and so for an id with no parent at all.
//
// That is the engine's membership test, MAX over the walk's rows in
// parentsExplainedBySubtreeCoreSQL: one row for each path, and a reason is
// exogenous when any row misses the parent. A blocker with one parent inside
// the subtree and another outside it is exogenous, and holds the parent's
// children (bd-eoxqs0, the lock doctor's validation names). An any-path test
// reads that blocker as inside and leaves the notice silent where the
// parent's blocker is the whole cause.
//
// A level is a set of ids, because two paths that meet at one id at one depth
// have the same edges left to climb. No id is skipped for having been seen at
// an earlier depth: the engine's joins keep no such record, and the depth
// bounds the walk.
func everyPathReaches(ctx context.Context, reads inheritedBlockReads, id, ancestor string) (bool, error) {
	level := []string{id}
	for depth := 0; depth < inheritedBlockSubtreeDepth && len(level) > 0; depth++ {
		edges, err := reads.GetDependencyRecordsForIssues(ctx, level)
		if err != nil {
			return false, err
		}
		var next []string
		queued := map[string]bool{}
		for _, child := range level {
			parents := 0
			for _, dep := range edges[child] {
				if dep == nil || dep.Type != types.DepParentChild {
					continue
				}
				parents++
				if dep.DependsOnID != ancestor && !queued[dep.DependsOnID] {
					queued[dep.DependsOnID] = true
					next = append(next, dep.DependsOnID)
				}
			}
			if parents == 0 {
				return false, nil
			}
		}
		level = next
	}
	return len(level) == 0, nil
}

// printedBlockers spells IsBlocked's blocker strings for a line of output.
// ParseBlocker reads an id and, where Blocker.String gave one, an edge type
// back out of each; both go through printedIssueID, because a stored id that
// ends in a parenthesized suffix parses into both halves, so neither half may
// end the line or redraw it.
func printedBlockers(blockers []string) string {
	printed := make([]string, len(blockers))
	for i, s := range blockers {
		b := issueops.ParseBlocker(s)
		b.ID = printedIssueID(b.ID)
		if b.Type != "" {
			b.Type = types.DependencyType(printedIssueID(string(b.Type)))
		}
		printed[i] = b.String()
	}
	return strings.Join(printed, ", ")
}

// noteInheritedBlock prints inheritedBlockNote on stderr, as the unresolvable
// dependency notice is printed, so stdout stays as it was for a script that
// reads it. All three text renders of `bd show` call it: show.go, the direct
// --watch render in show_display.go, and proxiedRenderIssue.
func noteInheritedBlock(ctx context.Context, issue *types.Issue, deps []*types.IssueWithDependencyMetadata, allShown bool, reads inheritedBlockReads) {
	if note := inheritedBlockNote(ctx, issue, deps, allShown, reads); note != "" {
		fmt.Fprintln(os.Stderr, note)
	}
}

// covers reports whether listing shows every edge this count says the issue
// has in its direction: both reads succeeded and no edge is missing from the
// listing. It is false after a failed read, which leaves nothing to vouch for
// the listing.
func (c depCount) covers(listing depListing) bool {
	return c.err == nil && listing.err == nil && c.n <= int64(listing.rows)
}

// directInheritedBlockReads is the notice's reads on the direct routes: the
// store beneath every decorator (storage.UnwrapStore), which is where
// `bd blocked --flags --raw` reads the stored column too. The external
// dependency policy's IsBlocked would add a parent's unsatisfied `external:`
// references to its list, none of which holds a child (exogenousBlockers),
// and would open every foreign project they name to find out which. Beneath
// it, the direct routes read what the proxied route reads from its unit of
// work, and `bd show` opens no other project.
func directInheritedBlockReads(s storage.DoltStorage) inheritedBlockReads {
	if s == nil {
		return nil
	}
	return storage.UnwrapStore(s)
}

// proxiedInheritedBlockReads is the notice's reads on the proxied text view,
// from the unit of work the renderer already holds. Both read the issues and
// the wisps tables for any id, as the direct route's store does:
// issueops.IsBlockedInTx looks an id up in issues and then in wisps, and
// GetIssueDependencyRecords reads each id's edges from the table that holds it.
type proxiedInheritedBlockReads struct {
	uw uow.UnitOfWork
}

func (r proxiedInheritedBlockReads) IsBlocked(ctx context.Context, id string) (bool, []string, error) {
	return r.uw.DependencyUseCase().IsBlocked(ctx, id)
}

func (r proxiedInheritedBlockReads) GetDependencyRecordsForIssues(ctx context.Context, ids []string) (map[string][]*types.Dependency, error) {
	return r.uw.DependencyUseCase().GetIssueDependencyRecords(ctx, ids)
}
