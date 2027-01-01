package main

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/issueops"
)

func runLinkProxiedServer(cmd *cobra.Command, ctx context.Context, args []string) error {
	id1 := args[0]
	id2 := args[1]
	depType, _ := cmd.Flags().GetString("type")

	dt := types.DependencyType(depType)
	if err := issueops.CheckDottedChildDependency(id1, id2, dt); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}

	if !dt.IsValid() {
		return HandleErrorRespectJSON("invalid dependency type %q: must be non-empty and at most %d characters", depType, types.MaxDependencyTypeLen)
	}

	// Through the editor, like `bd dep add` and the direct twin: the editor takes
	// the dependency graph lock before its transaction begins, and it routes a
	// wisp source to its own pair of tables.
	edge := issueops.DependencyEdge{IssueID: id1, DependsOnID: id2, Type: dt}
	if err := addDependencyEdgesProxied(ctx, []issueops.DependencyEdge{edge}, false); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}

	// The sweep and the titles come AFTER the write commits, for the reason
	// depEdgeFeedback gives: a cycle warning computed inside a transaction that
	// has not committed describes a graph nobody else can see. This route used
	// to run both inside the write.
	res := depEdgeFeedback(ctx, id1, id2, true)

	printCycleDetectionError(res.cycleErr)
	printCycleWarnings(res.cycles)

	if jsonOutput {
		return outputJSON(map[string]interface{}{
			"status":        "added",
			"issue_id":      id1,
			"depends_on_id": id2,
			"type":          depType,
		})
	}
	fmt.Printf("%s Linked: %s depends on %s (%s)\n",
		ui.RenderPass("✓"),
		formatFeedbackIDParen(id1, res.fromTitle),
		formatFeedbackIDParen(id2, res.toTitle),
		depType)
	return nil
}
