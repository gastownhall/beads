//go:build cgo

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/dolt"
	"github.com/steveyegge/beads/internal/storage/externaldeps"
	"github.com/steveyegge/beads/internal/types"
)

// TestInheritedBlockNoteOverCloseGates runs the notice over a real store in
// the shapes the unit table models with a fake, where a parent's IsBlocked
// list is no account of what holds its children.
//
// The first is the close gate: a parent that blocks on its own children.
// `bd dep add` refuses that shape in either order, but legacy data, merges and
// imports carry it, and the engine pins it as supported
// (TestParentChildCascade_OwnGateUnderExogenousParent in
// internal/storage/dolt/blocked_consistency_test.go). It is seeded the way that
// file seeds it: the blocks edges first, then the parent-child edge that
// closes the loop, past the cycle check.
//
// The second is a parent's waits-for gate, which `bd dep add --type waits-for`
// writes: the list names the gate's spawner whether or not the gate holds, and
// leaves it out once the spawner closes, although the gate holds while the
// spawner has an open child.
//
// Every flag the notice reads is one the engine computed for these edges.
//
// The store goes through the external-dependency policy, as `bd show`'s does,
// with a locator that counts the projects it is asked for: one parent also
// blocks on another project's capability, which holds that parent alone.
func TestInheritedBlockNoteOverCloseGates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	raw := newTestStore(t, filepath.Join(t.TempDir(), ".beads", "beads.db"))
	located := 0
	decorated := externaldeps.New(raw,
		func(externaldeps.ProjectName) (string, bool) { located++; return "", false },
		func(context.Context, string) (storage.DoltStorage, error) {
			return nil, errors.New("no foreign project in this test")
		})

	const (
		x, q, p, c         = "test-ibg-x", "test-ibg-q", "test-ibg-p", "test-ibg-c"
		x2, p2, c2, c3     = "test-ibg-x2", "test-ibg-p2", "test-ibg-c2", "test-ibg-c3"
		elsewhere          = "external:ibg-elsewhere:ship"
		pa, sa, ca         = "test-ibg-pa", "test-ibg-sa", "test-ibg-ca"
		pd, sd, kd, cd     = "test-ibg-pd", "test-ibg-sd", "test-ibg-kd", "test-ibg-cd"
		ph, h1, h2, h3, h4 = "test-ibg-ph", "test-ibg-h1", "test-ibg-h2", "test-ibg-h3", "test-ibg-h4"
		h5                 = "test-ibg-h5"
		ps, cs, qs         = "test-ibg-ps", "test-ibg-cs", "test-ibg-qs"
		pt, st, ct, qt     = "test-ibg-pt", "test-ibg-st", "test-ibg-ct", "test-ibg-qt"
	)
	seedInheritedBlockIssues(ctx, t, raw, x, q, p, c, x2, p2, c2, c3,
		pa, sa, ca, pd, sd, kd, cd, ph, h1, h2, h3, h4, h5,
		ps, cs, qs, pt, st, ct, qt)
	// Q is blocked from outside, and P, Q's child, gates on its own child C.
	addInheritedBlockDep(ctx, t, raw, q, x, types.DepBlocks, false)
	addInheritedBlockDep(ctx, t, raw, p, q, types.DepParentChild, false)
	addInheritedBlockDep(ctx, t, raw, p, c, types.DepBlocks, false)
	addInheritedBlockDep(ctx, t, raw, c, p, types.DepParentChild, true)
	// P2 gates on its own child C2, and is blocked from outside by X2 and by
	// another project's capability. C3 is C2's sibling.
	addInheritedBlockDep(ctx, t, raw, p2, c2, types.DepBlocks, false)
	addInheritedBlockDep(ctx, t, raw, p2, x2, types.DepBlocks, false)
	addInheritedBlockDep(ctx, t, raw, p2, elsewhere, types.DepBlocks, false)
	addInheritedBlockDep(ctx, t, raw, c3, p2, types.DepParentChild, false)
	addInheritedBlockDep(ctx, t, raw, c2, p2, types.DepParentChild, true)
	// PA, another child of Q, waits for SA, a spawner with no child yet, so
	// the gate holds nothing. CA is PA's child.
	addInheritedBlockDep(ctx, t, raw, pa, q, types.DepParentChild, false)
	addInheritedBlockDep(ctx, t, raw, pa, sa, types.DepWaitsFor, false)
	addInheritedBlockDep(ctx, t, raw, ca, pa, types.DepParentChild, false)
	// PD waits for SD, whose child KD is open, and SD closes: the gate holds
	// PD while KD is open. CD is PD's child.
	addInheritedBlockDep(ctx, t, raw, kd, sd, types.DepParentChild, false)
	addInheritedBlockDep(ctx, t, raw, pd, sd, types.DepWaitsFor, false)
	addInheritedBlockDep(ctx, t, raw, cd, pd, types.DepParentChild, false)
	if err := raw.CloseIssue(ctx, sd, "done", "test", ""); err != nil {
		t.Fatalf("close %s: %v", sd, err)
	}
	// PH gates on H5, five parent-child edges below it: one past the depth to
	// which the engine decides that a blocker lies inside the parent's subtree
	// (subtreeWalkDepth), so H5 holds PH's children, to the engine and so to
	// the notice (inheritedBlockSubtreeDepth). Seeded as horizonChain seeds it.
	addInheritedBlockDep(ctx, t, raw, ph, h5, types.DepBlocks, false)
	addInheritedBlockDep(ctx, t, raw, h1, ph, types.DepParentChild, false)
	addInheritedBlockDep(ctx, t, raw, h2, h1, types.DepParentChild, false)
	addInheritedBlockDep(ctx, t, raw, h3, h2, types.DepParentChild, false)
	addInheritedBlockDep(ctx, t, raw, h4, h3, types.DepParentChild, false)
	addInheritedBlockDep(ctx, t, raw, h5, h4, types.DepParentChild, true)
	// PS gates on its own child CS, and CS has a second parent, QS, which is
	// not blocked and not under PS. One of CS's parent-child paths misses PS,
	// so the engine reads PS's gate as exogenous and PS holds its children
	// (bd-eoxqs0).
	addInheritedBlockDep(ctx, t, raw, cs, qs, types.DepParentChild, false)
	addInheritedBlockDep(ctx, t, raw, ps, cs, types.DepBlocks, false)
	addInheritedBlockDep(ctx, t, raw, cs, ps, types.DepParentChild, true)
	// PT gates on its own child ST, which has a second parent QT the same
	// way. CT is ST's sibling.
	addInheritedBlockDep(ctx, t, raw, st, qt, types.DepParentChild, false)
	addInheritedBlockDep(ctx, t, raw, pt, st, types.DepBlocks, false)
	addInheritedBlockDep(ctx, t, raw, st, pt, types.DepParentChild, true)
	addInheritedBlockDep(ctx, t, raw, ct, pt, types.DepParentChild, false)

	// The state each case rests on, as the engine set it: every child is held
	// with no open blocker of its own, P's one blocker is C, PA's list names
	// the spawner whose gate holds nothing, PD's names none although its gate
	// holds it, and PH's one blocker is H5. Whether H1 is held is the engine's
	// walk depth, which the H1 case below checks. CS and CT are held with no
	// blocker of their own, and the one blocker of each one's parent is that
	// parent's own child.
	for id, want := range map[string][]string{
		c: nil, c2: nil, c3: nil, p: {c},
		ca: nil, pa: {sa + " (waits-for)"},
		cd: nil, pd: nil,
		ph: {h5},
		cs: nil, ps: {cs},
		ct: nil, pt: {st},
	} {
		blocked, blockers, err := raw.IsBlocked(ctx, id)
		if err != nil || !blocked || !slices.Equal(blockers, want) {
			t.Fatalf("IsBlocked(%s) = (%v, %q, %v), want (true, %q, nil)", id, blocked, blockers, err, want)
		}
	}

	// The notice as show.go and show_display.go compute it.
	note := func(id string) string {
		t.Helper()
		issue, err := decorated.GetIssue(ctx, id)
		if err != nil {
			t.Fatalf("GetIssue(%s): %v", id, err)
		}
		counts := readDepCounts(ctx, decorated, id)
		deps, depsErr := decorated.GetDependenciesWithMetadata(ctx, id)
		return inheritedBlockNote(ctx, issue, deps,
			counts.deps.covers(depListing{rows: len(deps), err: depsErr}), directInheritedBlockReads(decorated))
	}

	// What holds C is X, through Q; P's own gate on C holds nothing. The
	// notice names no cause rather than telling C that it holds itself.
	if got := note(c); got != "" {
		t.Errorf("note for %s = %q, want none", c, got)
	}
	// P2 holds its children by X2 alone: not by the child it gates on, so C2
	// is not told that it holds itself and C3 is not sent to a sibling that is
	// held as well, and not by the other project's capability.
	for _, child := range []string{c2, c3} {
		want := "note: " + child + " is not in bd ready and has no open blocker of its own: its parent " +
			p2 + " is blocked by " + x2
		if got := note(child); got != want {
			t.Errorf("note for %s = %q, want %q", child, got, want)
		}
	}
	// What holds CA is X, through Q, and PA's list names only the spawner,
	// whose gate holds nothing. What holds CD is PD's own gate, which PD's
	// list does not name, so PD is not held "the same way" as CD. The notice
	// names no cause for a parent with a waits-for edge rather than a wrong
	// one.
	for _, child := range []string{ca, cd} {
		if got := note(child); got != "" {
			t.Errorf("note for %s = %q, want none", child, got)
		}
	}
	// A deeper engine walk would read H5 as inside PH's subtree and stop
	// holding H1, which fails this: deepen inheritedBlockSubtreeDepth with it.
	if got, want := note(h1), "note: "+h1+" is not in bd ready and has no open blocker of its own: its parent "+
		ph+" is blocked by "+h5; got != want {
		t.Errorf("note for %s = %q, want %q; if the engine's subtreeWalkDepth changed, change inheritedBlockSubtreeDepth with it",
			h1, got, want)
	}
	// A child the parent gates on is inside the parent's subtree only when
	// every parent-child path up from it reaches the parent. CS and ST each
	// have a second parent outside, so each one's parent holds its children by
	// that gate: CS is the cause of its own hold, and ST of its sibling's. The
	// engine holds neither CS nor CT when the second parent edge is absent
	// (the C and C3 shapes above, less the outside blocker).
	for child, blocker := range map[string]string{cs: cs, ct: st} {
		parent := map[string]string{cs: ps, ct: pt}[child]
		want := "note: " + child + " is not in bd ready and has no open blocker of its own: its parent " +
			parent + " is blocked by " + blocker
		if got := note(child); got != want {
			t.Errorf("note for %s = %q, want %q", child, got, want)
		}
	}
	if located != 0 {
		t.Errorf("the notice's reads located %d foreign project(s); they read beneath the external-dependency policy", located)
	}

	// The policy still holds P2 by the capability: the notice leaves out a
	// blocker the store reports, not one it forgot.
	if _, blockers, err := decorated.IsBlocked(ctx, p2); err != nil || !slices.Contains(blockers, elsewhere) {
		t.Errorf("policy IsBlocked(%s) = %q, %v; want %s among the blockers", p2, blockers, err, elsewhere)
	}
}

// TestInheritedBlockNoteOnTheDirectWatchRender pins the third text render of
// `bd show`: displayShowIssueReturn, which draws the direct route's --watch,
// prints the notice as show.go and proxiedRenderIssue do. It sets the
// package's store, so it does not run in parallel.
func TestInheritedBlockNoteOnTheDirectWatchRender(t *testing.T) {
	ctx := context.Background()
	raw := newTestStore(t, filepath.Join(t.TempDir(), ".beads", "beads.db"))
	saveAndRestoreGlobals(t)
	store = wireExternalDependencyPolicy(raw)

	const x, p, c = "test-ibw-x", "test-ibw-p", "test-ibw-c"
	seedInheritedBlockIssues(ctx, t, raw, x, p, c)
	addInheritedBlockDep(ctx, t, raw, c, p, types.DepParentChild, false)
	addInheritedBlockDep(ctx, t, raw, p, x, types.DepBlocks, false)

	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer devNull.Close()
	stderr := captureStderr(t, func() {
		// The render's stdout is not under test here.
		stdout := os.Stdout
		os.Stdout = devNull
		defer func() { os.Stdout = stdout }()
		if displayShowIssueReturn(ctx, c, 0) == nil {
			t.Errorf("displayShowIssueReturn(%s) rendered no issue", c)
		}
	})
	want := "note: " + c + " is not in bd ready and has no open blocker of its own: its parent " +
		p + " is blocked by " + x + "\n"
	if !strings.Contains(stderr, want) {
		t.Errorf("the --watch render's stderr lacks the notice %q:\n%s", want, stderr)
	}
}

func seedInheritedBlockIssues(ctx context.Context, t *testing.T, s *dolt.DoltStore, ids ...string) {
	t.Helper()
	for _, id := range ids {
		issue := &types.Issue{
			ID: id, Title: id, Status: types.StatusOpen,
			Priority: 1, IssueType: types.TypeTask, CreatedAt: time.Now(),
		}
		if err := s.CreateIssue(ctx, issue, "test"); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
}

// addInheritedBlockDep writes one edge from inside a transaction, the surface
// that forwards SkipCycleCheck (the store-level AddDependencyWithOptions does
// not).
func addInheritedBlockDep(ctx context.Context, t *testing.T, s *dolt.DoltStore, from, to string, depType types.DependencyType, skipCycleCheck bool) {
	t.Helper()
	err := s.RunInTransaction(ctx, "test: seed inherited-block edge", func(tx storage.Transaction) error {
		return tx.AddDependencyWithOptions(ctx,
			&types.Dependency{IssueID: from, DependsOnID: to, Type: depType},
			"test", storage.DependencyAddOptions{SkipCycleCheck: skipCycleCheck})
	})
	if err != nil {
		t.Fatalf("add %s -> %s (%s): %v", from, to, depType, err)
	}
}
