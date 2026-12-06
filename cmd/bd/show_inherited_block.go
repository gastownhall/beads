package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// blockedProbe is IsBlocked for one id: the stored is_blocked flag, and the
// open blockers the issue names through its own edges. An issue held only
// through its parent reads (true, nil): the flag is inherited, and no edge of
// its own explains it.
type blockedProbe func(ctx context.Context, id string) (blocked bool, blockers []string, err error)

// inheritedBlockNote returns the notice `bd show` prints for an open issue
// that bd ready does not offer although nothing it depends on is open, because
// its parent is blocked. It returns "" when that is not so, and when a read
// fails: the notice is a claim about the data, so a failed read prints nothing.
//
// Without it the text view shows such an issue as open under an ordinary
// PARENT row. `bd dep add <parent> <blocker>` answers "Added dependency" and
// `bd create --parent <blocked-parent>` prints its usual receipt, so the first
// place a reader learns the issue is held is its absence from bd ready, and
// only bd blocked and bd ready --explain say why.
//
// Every clause of the notice is one of the reads below and nothing is inferred
// between them: the issue's stored flag, the absence of an open blocker of its
// own, and the parent's flag with the blockers the parent names. A parent that
// carries the flag with no blocker of its own is held through its own parent,
// and the notice points at it rather than walking the chain.
func inheritedBlockNote(ctx context.Context, issue *types.Issue, deps []*types.IssueWithDependencyMetadata, probe blockedProbe) string {
	if issue == nil || probe == nil || issue.Status != types.StatusOpen {
		return ""
	}
	var parents []string
	for _, dep := range deps {
		if dep != nil && dep.DependencyType == types.DepParentChild {
			parents = append(parents, dep.ID)
		}
	}
	if len(parents) == 0 {
		return ""
	}
	blocked, own, err := probe(ctx, issue.ID)
	if err != nil || !blocked || len(own) > 0 {
		return ""
	}
	for _, parentID := range parents {
		parentBlocked, parentBlockers, err := probe(ctx, parentID)
		if err != nil || !parentBlocked {
			continue
		}
		head := fmt.Sprintf("note: %s is not in bd ready and has no open blocker of its own: its parent %s",
			printedIssueID(issue.ID), printedIssueID(parentID))
		if len(parentBlockers) == 0 {
			return fmt.Sprintf("%s is held the same way (see: bd show %s)", head, printedIssueID(parentID))
		}
		return fmt.Sprintf("%s is blocked by %s", head, printedBlockers(parentBlockers))
	}
	return ""
}

// printedBlockers spells IsBlocked's blocker strings for a line of output:
// each id by printedIssueID, so a stored id cannot redraw the line, with its
// edge type kept where Blocker.String gave one.
func printedBlockers(blockers []string) string {
	printed := make([]string, len(blockers))
	for i, s := range blockers {
		b := issueops.ParseBlocker(s)
		b.ID = printedIssueID(b.ID)
		printed[i] = b.String()
	}
	return strings.Join(printed, ", ")
}

// noteInheritedBlock prints inheritedBlockNote on stderr, as the unresolvable
// dependency notice is printed, so stdout stays as it was for a script that
// reads it.
func noteInheritedBlock(ctx context.Context, issue *types.Issue, deps []*types.IssueWithDependencyMetadata, probe blockedProbe) {
	if note := inheritedBlockNote(ctx, issue, deps, probe); note != "" {
		fmt.Fprintln(os.Stderr, note)
	}
}

// proxiedBlockedProbe is the blockedProbe of the proxied text view, read from
// the unit of work the renderer already holds. A parent's id does not say
// which table holds it, so the issues table is read first and the wisps table
// when it reports nothing, which is the order IsBlockedBatchInTx resolves an
// id in.
func proxiedBlockedProbe(uw uow.UnitOfWork) blockedProbe {
	return func(ctx context.Context, id string) (bool, []string, error) {
		blocked, blockers, err := uw.DependencyUseCase().IsBlocked(ctx, id)
		if err != nil || blocked {
			return blocked, blockers, err
		}
		return uw.DependencyUseCase().IsWispBlocked(ctx, id)
	}
}
