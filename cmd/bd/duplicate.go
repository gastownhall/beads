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
	"github.com/steveyegge/beads/issueops"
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

	// Add a "duplicates" dependency edge (duplicate → canonical), then close
	// the duplicate. On a remote-backend store (a `bd connect` workspace) both
	// land as ONE all-or-nothing batch through the served BatchApplier — the
	// raw AddDependency/CloseIssue seam is refused by the http backend, and
	// two separate writes would leave the link behind a refused close.
	if storeIsRemoteBackend(store) {
		if err := markClosedWithEdgeRemote(ctx, store, actor, duplicateID, canonicalID, types.DepDuplicates); err != nil {
			if itemCloseRefused(err) {
				return fmt.Errorf("failed to close duplicate: %w", err)
			}
			return fmt.Errorf("failed to add duplicate link: %w", err)
		}
	} else {
		dep := &types.Dependency{
			IssueID:     duplicateID,
			DependsOnID: canonicalID,
			Type:        types.DepDuplicates,
		}
		if err := store.AddDependency(ctx, dep, actor); err != nil {
			return fmt.Errorf("failed to add duplicate link: %w", err)
		}

		// Close the duplicate issue through the lifecycle operation so it
		// records the complete closure state.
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

	// Add a "supersedes" dependency edge (old → new), then close the
	// superseded issue. On a remote-backend store both land as ONE
	// all-or-nothing batch through the served BatchApplier — see runDuplicate.
	if storeIsRemoteBackend(store) {
		if err := markClosedWithEdgeRemote(ctx, store, actor, oldID, newID, types.DepSupersedes); err != nil {
			if itemCloseRefused(err) {
				return fmt.Errorf("failed to close superseded issue: %w", err)
			}
			return fmt.Errorf("failed to add supersede link: %w", err)
		}
	} else {
		dep := &types.Dependency{
			IssueID:     oldID,
			DependsOnID: newID,
			Type:        types.DepSupersedes,
		}
		if err := store.AddDependency(ctx, dep, actor); err != nil {
			return fmt.Errorf("failed to add supersede link: %w", err)
		}

		// Close the superseded issue through the lifecycle operation so it
		// records the complete closure state.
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

// markClosedWithEdgeRemote lands a duplicate/supersede — the depType edge
// src→dst, then src's close — as ONE all-or-nothing batch on a remote-backend
// store (a `bd connect` workspace). The items keep the local route's order,
// and the close carries Force so the direct route's unguarded close keeps its
// meaning; the template guard is never bypassed, by any force (AC-7 pins it).
// The server commits the batch; there is no routed commit to make here.
func markClosedWithEdgeRemote(ctx context.Context, store storage.DoltStorage, actor, src, dst string, depType types.DependencyType) error {
	applier, err := store.BatchApplier()
	if err != nil {
		return err
	}
	_, err = applier.ApplyBatch(ctx, issueops.ApplyBatchRequest{
		Actor: actor,
		Items: []issueops.ApplyItem{
			{
				Kind: issueops.ItemDepAdd,
				DepAdd: &issueops.DepAddItem{
					Source: issueops.Ref{ID: src},
					Target: issueops.Ref{ID: dst},
					Type:   depType,
				},
			},
			{
				Kind: issueops.ItemClose,
				Close: &issueops.CloseItem{
					Target: issueops.Ref{ID: src},
					Force:  true,
				},
			},
		},
	})
	return err
}

// itemCloseRefused reports whether err is the batch's close item refusing —
// the item wrapper names the kind, so the prefix a caller prints stays correct
// even if the item order changes.
func itemCloseRefused(err error) bool {
	var item *issueops.ItemError
	return errors.As(err, &item) && item.Kind == issueops.ItemClose
}
