package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/issueops"
)

// `bd dep cycles`, and the post-add warning every route that wires an edge
// prints, on ONE role and ONE renderer.

// openCycleDetector hands back the cycle role for whichever route this
// invocation is on.
func openCycleDetector() (issueops.CycleDetector, error) {
	if usesProxiedServer() {
		return proxiedCycleDetector()
	}
	return store.CycleDetector()
}

// proxiedCycleDetector hands back the guarded cycle-report surface for the
// proxied-server provider, through the provider's own capability accessor.
func proxiedCycleDetector() (issueops.CycleDetector, error) {
	if uowProvider == nil {
		return nil, errors.New("proxied-server UOW provider not initialized")
	}
	src, ok := uowProvider.(uow.CycleDetectorSource)
	if !ok {
		return nil, fmt.Errorf("proxied-server provider %T does not offer the cycle-report surface", uowProvider)
	}
	return src.CycleDetector()
}

// runDepCycles is the whole of `bd dep cycles` on both routes. includeTracks
// widens the walk per issueops.DetectCyclesRequest.IncludeTracks; the default
// invocation leaves it false and the walk unchanged.
//
// limit caps how many cycles are PRINTED, and nothing else: 0 prints them all.
// THE CAP IS UNCONDITIONAL — it does not consult includeTracks, so it bounds
// the default walk's rendering too, and plain `bd dep cycles` now prints at most
// 50 cycles where before this change it printed every one. The widened walk is
// what makes the cap necessary rather than what scopes it: that walk is bounded
// by the scheduling-edge count and not by the number of deadlocks (see that
// field's BOUND), so a tracks-dense workspace can hold a correct report longer
// than anyone can read. Capping both walks by one rule is the deliberate
// choice — an operator can predict one rendering rule, and a --limit that
// silently did nothing without a second flag would be the worse surprise. It
// also matches --limit in list/search/stale/find_duplicates, which cap
// unconditionally.
//
// It stays a rendering cap rather than a narrower request on EITHER walk:
// CycleReport.Cycles promises to omit no cycle, and a --json consumer diffing
// two snapshots needs the whole of it. So the count this prints is always the
// whole report's, the truncation says how much it held back, and the --json
// branch below is never capped.
func runDepCycles(includeTracks bool, limit int) error {
	detector, err := openCycleDetector()
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	report, err := detector.DetectCycles(rootCtx, issueops.DetectCyclesRequest{IncludeTracks: includeTracks})
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}

	return renderDesiredCycles(report, limit)
}
func renderDesiredCycles(report issueops.CycleReport, limit int) error {
	if jsonOutput {
		// The role's slice is empty rather than nil for an acyclic workspace, so
		// this is `[]` and never `null` without a guard here.
		return outputJSON(report.Cycles)
	}

	if len(report.Cycles) == 0 {
		fmt.Printf("\n%s No dependency cycles detected\n\n", ui.RenderPass("✓"))
		return nil
	}

	fmt.Printf("\n%s Found %d dependency cycles:\n\n", ui.RenderFail("⚠"), len(report.Cycles))
	shown := report.Cycles
	if limit > 0 && len(shown) > limit {
		shown = shown[:limit]
	}
	for i, cycle := range shown {
		if missing := unknownCycleMembers(cycle); missing > 0 {
			fmt.Printf("%d. Cycle involving (%d of %d members have no record in this database):\n",
				i+1, missing, len(cycle.Members))
		} else {
			fmt.Printf("%d. Cycle involving:\n", i+1)
		}
		for _, member := range cycle.Members {
			fmt.Printf("   - %s: %s\n", member.ID, cycleMemberTitle(member))
		}
		fmt.Println()
	}
	if len(shown) < len(report.Cycles) {
		fmt.Printf("... and %d more not shown. The count above is the whole report; use --limit 0 to print all of it.\n\n",
			len(report.Cycles)-len(shown))
	}
	return nil
}

// cycleMemberTitle renders a member's description, naming the absence rather
// than printing a blank line after the id.
func cycleMemberTitle(member issueops.CycleMember) string {
	if member.Issue == nil {
		return ui.RenderMuted("(no record in this database)")
	}
	return member.Issue.Title
}

func unknownCycleMembers(cycle issueops.Cycle) int {
	missing := 0
	for _, member := range cycle.Members {
		if member.Issue == nil {
			missing++
		}
	}
	return missing
}

// warnIfCyclesExist sweeps for cycles after an edge lands and prints a warning
// on stderr if it finds any.
//
// It takes a STORE rather than using the global one because the direct dep and
// link routes resolve their endpoints with routing: the edge may have landed in
// another project's database, and sweeping this one would answer about a graph
// the write did not touch.
func warnIfCyclesExist(s storage.DoltStorage) {
	if s == nil {
		return // Skip the sweep if the store is not available.
	}
	detector, err := s.CycleDetector()
	if err != nil {
		printCycleDetectionError(err)
		return
	}
	report, err := detector.DetectCycles(rootCtx, issueops.DetectCyclesRequest{})
	if err != nil {
		printCycleDetectionError(err)
		return
	}
	printCycleWarnings(report.Cycles)
}

func printCycleDetectionError(err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: Failed to check for cycles: %v\n", err)
	}
}

// printCycleWarnings renders the post-add warning: one arrow path per cycle,
// closed by repeating the first member.
//
// The path is spelled from the role's MEMBER IDS, which are complete whether or
// not each member has a row behind it: a cycle whose middle node has no record
// used to print as a shorter path, or not at all.
func printCycleWarnings(cycles []issueops.Cycle) {
	if len(cycles) == 0 {
		return
	}
	fmt.Fprintf(os.Stderr, "\n%s Warning: Dependency cycle detected!\n", ui.RenderWarn("⚠"))
	fmt.Fprintf(os.Stderr, "This can hide issues from the ready work list and cause confusion.\n\n")
	fmt.Fprintf(os.Stderr, "Cycle path:\n")
	for _, cycle := range cycles {
		for j, member := range cycle.Members {
			if j == 0 {
				fmt.Fprintf(os.Stderr, "  %s", member.ID)
			} else {
				fmt.Fprintf(os.Stderr, " → %s", member.ID)
			}
		}
		if len(cycle.Members) > 0 {
			fmt.Fprintf(os.Stderr, " → %s", cycle.Members[0].ID)
		}
		fmt.Fprintf(os.Stderr, "\n")
	}
	fmt.Fprintf(os.Stderr, "\nRun 'bd dep cycles' for detailed analysis.\n\n")
}
