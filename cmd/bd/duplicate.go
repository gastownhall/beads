package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/utils"
	publicops "github.com/steveyegge/beads/issueops"
)

var duplicateCmd = &cobra.Command{
	Use:     "duplicate <id> --of <canonical>",
	GroupID: "deps",
	Short:   "Mark an issue as a duplicate of another",
	Long: `Mark an issue as a duplicate of a canonical issue.

The duplicate issue is automatically closed with a reference to the canonical.
This is essential for large issue databases with many similar reports.

Examples:
  bd duplicate bd-abc --of bd-xyz    # Mark bd-abc as duplicate of bd-xyz`,
	Args: cobra.ExactArgs(1),
	RunE: runDuplicate,
}

var supersedeCmd = &cobra.Command{
	Use:     "supersede <id> --with <new>",
	GroupID: "deps",
	Short:   "Mark an issue as superseded by a replacement issue",
	Long: `Mark an issue as superseded by a different (replacement) issue.

The superseded issue is automatically closed with a reference to the replacement.
Useful for design docs, specs, and evolving artifacts.

Examples:
  bd supersede bd-old --with bd-new    # Mark bd-old as superseded by bd-new`,
	Args: cobra.ExactArgs(1),
	RunE: runSupersede,
}

var (
	duplicateOf    string
	supersededWith string
)

func init() {
	duplicateCmd.Flags().StringVar(&duplicateOf, "of", "", "Canonical issue ID (required)")
	_ = duplicateCmd.MarkFlagRequired("of") // Only fails if flag missing (caught in tests)
	duplicateCmd.ValidArgsFunction = issueIDCompletion
	rootCmd.AddCommand(duplicateCmd)

	supersedeCmd.Flags().StringVar(&supersededWith, "with", "", "Replacement issue ID (required)")
	_ = supersedeCmd.MarkFlagRequired("with") // Only fails if flag missing (caught in tests)
	supersedeCmd.ValidArgsFunction = issueIDCompletion
	rootCmd.AddCommand(supersedeCmd)
}

func runDuplicate(cmd *cobra.Command, args []string) error {
	if usesProxiedServer() {
		return HandleErrorRespectJSON("duplicate is not supported in proxied-server mode")
	}
	CheckReadonly("duplicate")

	evt := metrics.NewCommandEvent("duplicate")
	defer func() {
		if c := metrics.Global(); c != nil {
			c.CloseEventAndAdd(evt)
		}
	}()

	ctx := getRootContext()
	store := getStore()
	actor := getActor()

	// Resolve partial IDs
	var duplicateID, canonicalID string
	var err error
	duplicateID, err = utils.ResolvePartialID(ctx, store, args[0])
	if err != nil {
		return fmt.Errorf("failed to resolve %s: %w", args[0], err)
	}
	canonicalID, err = utils.ResolvePartialID(ctx, store, duplicateOf)
	if err != nil {
		return fmt.Errorf("failed to resolve %s: %w", duplicateOf, err)
	}

	if duplicateID == canonicalID {
		return fmt.Errorf("cannot mark an issue as duplicate of itself")
	}

	// Verify canonical issue exists
	var canonical *types.Issue
	canonical, err = store.GetIssue(ctx, canonicalID)
	if err != nil || canonical == nil {
		return fmt.Errorf("canonical issue not found: %s", canonicalID)
	}

	if storeIsRemoteBackend(store) {
		if err := markClosedWithEdgeRemote(ctx, store, actor, duplicateID, canonicalID, types.DepDuplicates); err != nil {
			if remoteMarkCloseRefused(err) {
				return fmt.Errorf("failed to close duplicate: %w", err)
			}
			return fmt.Errorf("failed to add duplicate link: %w", err)
		}
	} else {
		// Add a "duplicates" dependency edge (duplicate → canonical)
		dep := &types.Dependency{
			IssueID:     duplicateID,
			DependsOnID: canonicalID,
			Type:        types.DepDuplicates,
		}
		if err := store.AddDependency(ctx, dep, actor); err != nil {
			return fmt.Errorf("failed to add duplicate link: %w", err)
		}

		// Close the duplicate issue through the lifecycle operation so it records
		// the complete closure state.
		if err := store.CloseIssue(ctx, duplicateID, "", actor, ""); err != nil {
			return fmt.Errorf("failed to close duplicate: %w", err)
		}
	}

	commandDidWrite.Store(true)

	if isJSONOutput() {
		return outputJSON(map[string]interface{}{
			"duplicate": duplicateID,
			"canonical": canonicalID,
			"status":    "closed",
		})
	}

	fmt.Printf("%s Marked %s as duplicate of %s (closed)\n", ui.RenderPass("✓"), duplicateID, canonicalID)
	return nil
}

func runSupersede(cmd *cobra.Command, args []string) error {
	if usesProxiedServer() {
		return HandleErrorRespectJSON("supersede is not supported in proxied-server mode")
	}
	CheckReadonly("supersede")

	evt := metrics.NewCommandEvent("supersede")
	defer func() {
		if c := metrics.Global(); c != nil {
			c.CloseEventAndAdd(evt)
		}
	}()

	ctx := getRootContext()
	store := getStore()
	actor := getActor()

	// Resolve partial IDs
	var oldID, newID string
	var err error
	oldID, err = utils.ResolvePartialID(ctx, store, args[0])
	if err != nil {
		return fmt.Errorf("failed to resolve %s: %w", args[0], err)
	}
	newID, err = utils.ResolvePartialID(ctx, store, supersededWith)
	if err != nil {
		return fmt.Errorf("failed to resolve %s: %w", supersededWith, err)
	}

	if oldID == newID {
		return fmt.Errorf("cannot mark an issue as superseded by itself")
	}

	// Verify new issue exists
	var newIssue *types.Issue
	newIssue, err = store.GetIssue(ctx, newID)
	if err != nil || newIssue == nil {
		return fmt.Errorf("replacement issue not found: %s", newID)
	}

	if storeIsRemoteBackend(store) {
		if err := markClosedWithEdgeRemote(ctx, store, actor, oldID, newID, types.DepSupersedes); err != nil {
			if remoteMarkCloseRefused(err) {
				return fmt.Errorf("failed to close superseded issue: %w", err)
			}
			return fmt.Errorf("failed to add supersede link: %w", err)
		}
	} else {
		// Add a "supersedes" dependency edge (old → new)
		dep := &types.Dependency{
			IssueID:     oldID,
			DependsOnID: newID,
			Type:        types.DepSupersedes,
		}
		if err := store.AddDependency(ctx, dep, actor); err != nil {
			return fmt.Errorf("failed to add supersede link: %w", err)
		}

		// Close the superseded issue through the lifecycle operation so it records
		// the complete closure state.
		if err := store.CloseIssue(ctx, oldID, "", actor, ""); err != nil {
			return fmt.Errorf("failed to close superseded issue: %w", err)
		}
	}

	commandDidWrite.Store(true)

	if isJSONOutput() {
		return outputJSON(map[string]interface{}{
			"superseded":  oldID,
			"replacement": newID,
			"status":      "closed",
		})
	}

	fmt.Printf("%s Marked %s as superseded by %s (closed)\n", ui.RenderPass("✓"), oldID, newID)
	return nil
}

// markClosedWithEdgeRemote is bd duplicate and bd supersede on a remote
// backend (a `bd connect` workspace): the depType edge src→dst and src's close
// travel as ONE served batch (issues:batchApply), so they land together or not
// at all. The http store does not serve the raw AddDependency the local route
// calls, and two separate requests could leave the edge behind a refused
// close.
//
// The close is forced, as the local route's direct CloseIssue is unguarded: it
// bypasses blocker and open-child policy, the pin and the assignee fence, but
// never the template guard. A server that does not advertise issues.batchApply
// is refused by the client's capability preflight before the batch is sent:
// the handshake and the id resolution have read from it, but nothing is
// written.
func markClosedWithEdgeRemote(ctx context.Context, st storage.DoltStorage, actor, src, dst string, depType types.DependencyType) error {
	applier, err := st.BatchApplier()
	if err != nil {
		return err
	}
	_, err = applier.ApplyBatch(ctx, publicops.ApplyBatchRequest{
		Actor: actor,
		Items: []publicops.ApplyItem{
			{Kind: publicops.ItemDepAdd, DepAdd: &publicops.DepAddItem{
				Source: publicops.Ref{ID: src},
				Target: publicops.Ref{ID: dst},
				Type:   depType,
			}},
			{Kind: publicops.ItemClose, Close: &publicops.CloseItem{
				Target: publicops.Ref{ID: src},
				Force:  true,
			}},
		},
	})
	return err
}

// remoteMarkCloseRefused reports whether markClosedWithEdgeRemote's error is
// the batch's refusal of the close item, which the commands report with their
// close prefix; every other refusal is reported as the link's.
func remoteMarkCloseRefused(err error) bool {
	var itemErr *publicops.ItemError
	return errors.As(err, &itemErr) && itemErr.Kind == publicops.ItemClose
}
