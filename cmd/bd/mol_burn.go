package main

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/utils"
	"github.com/steveyegge/beads/issueops"
)

var molBurnCmd = &cobra.Command{
	Use:   "burn <molecule-id> [molecule-id...]",
	Short: "Delete a molecule without creating a digest",
	Long: `Burn a molecule, deleting it without creating a digest.

Unlike squash (which creates a permanent digest before deletion), burn
completely removes the molecule with no trace. Use this for:
  - Abandoned patrol cycles
  - Crashed or failed workflows
  - Test/debug molecules you don't want to preserve

The burn operation differs based on molecule phase:
  - Wisp (ephemeral): Direct delete
  - Mol (persistent): Cascade delete (syncs to remotes)

CAUTION: This is a destructive operation. The molecule's data will be
permanently lost. If you want to preserve a summary, use 'bd mol squash'.

Example:
  bd mol burn bd-abc123              # Delete molecule with no trace
  bd mol burn bd-abc123 --dry-run    # Preview what would be deleted
  bd mol burn bd-abc123 --force      # Skip confirmation
  bd mol burn bd-a1 bd-b2 bd-c3      # Batch delete multiple wisps`,
	Args:          cobra.MinimumNArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE:          runMolBurn,
}

// BurnResult holds the result of a burn operation
type BurnResult struct {
	MoleculeID   string   `json:"molecule_id"`
	DeletedIDs   []string `json:"deleted_ids"`
	DeletedCount int      `json:"deleted_count"`
}

// BatchBurnResult holds aggregated results when burning multiple molecules
type BatchBurnResult struct {
	Results      []BurnResult `json:"results"`
	TotalDeleted int          `json:"total_deleted"`
	FailedCount  int          `json:"failed_count"`
	// Errors says why each failed burn attempt failed, in the order they
	// failed.
	Errors []string `json:"errors,omitempty"`

	// burnFailed is set by recordFailure: a burn was attempted and failed.
	burnFailed bool
}

func runMolBurn(cmd *cobra.Command, args []string) error {
	CheckReadonly("mol burn")

	evt := metrics.NewCommandEvent("mol-burn")
	defer func() {
		if c := metrics.Global(); c != nil {
			c.CloseEventAndAdd(evt)
		}
	}()

	dryRun, _ := cmd.Flags().GetBool("dry-run")
	force, _ := cmd.Flags().GetBool("force")
	if yes, _ := cmd.Flags().GetBool("yes"); yes {
		force = true
	}

	if usesProxiedServer() {
		return runMolBurnProxiedServer(rootCtx, args, dryRun, force)
	}

	ctx := rootCtx

	if store == nil {
		return HandleErrorWithHint("no database connection", diagHint())
	}

	if len(args) == 1 {
		return burnSingleMolecule(ctx, args[0], dryRun, force)
	}

	return burnMultipleMolecules(ctx, args, dryRun, force)
}

func burnSingleMolecule(ctx context.Context, moleculeID string, dryRun, force bool) error {
	resolvedID, err := utils.ResolvePartialID(ctx, store, moleculeID)
	if err != nil {
		return HandleErrorRespectJSON("resolving molecule ID %s: %v", moleculeID, err)
	}

	rootIssue, err := store.GetIssue(ctx, resolvedID)
	if err != nil {
		return HandleErrorRespectJSON("loading molecule: %v", err)
	}

	if rootIssue.Ephemeral {
		return burnWispMolecule(ctx, resolvedID, dryRun, force)
	}
	return burnPersistentMolecule(ctx, resolvedID, dryRun, force)
}

func burnMultipleMolecules(ctx context.Context, moleculeIDs []string, dryRun, force bool) error {
	var wispIDs []string
	var persistentIDs []string
	var failedResolve []string

	// First pass: resolve and categorize all IDs
	for _, moleculeID := range moleculeIDs {
		resolvedID, err := utils.ResolvePartialID(ctx, store, moleculeID)
		if err != nil {
			if !jsonOutput {
				fmt.Fprintf(os.Stderr, "Warning: failed to resolve %s: %v\n", moleculeID, err)
			}
			failedResolve = append(failedResolve, moleculeID)
			continue
		}

		issue, err := store.GetIssue(ctx, resolvedID)
		if err != nil {
			if !jsonOutput {
				fmt.Fprintf(os.Stderr, "Warning: failed to load %s: %v\n", resolvedID, err)
			}
			failedResolve = append(failedResolve, moleculeID)
			continue
		}

		if issue.Ephemeral {
			wispIDs = append(wispIDs, resolvedID)
		} else {
			persistentIDs = append(persistentIDs, resolvedID)
		}
	}

	if len(wispIDs) == 0 && len(persistentIDs) == 0 {
		if jsonOutput {
			return outputJSON(BatchBurnResult{FailedCount: len(failedResolve)})
		}
		fmt.Println("No valid molecules to burn")
		return nil
	}

	if dryRun {
		if !jsonOutput {
			fmt.Printf("\nDry run: would burn %d wisp(s) and %d persistent molecule(s)\n", len(wispIDs), len(persistentIDs))
			if len(wispIDs) > 0 {
				fmt.Printf("\nWisps to delete:\n")
				for _, id := range wispIDs {
					fmt.Printf("  - %s\n", id)
				}
			}
			if len(persistentIDs) > 0 {
				fmt.Printf("\nPersistent molecules to delete:\n")
				for _, id := range persistentIDs {
					fmt.Printf("  - %s\n", id)
				}
			}
			if len(failedResolve) > 0 {
				fmt.Printf("\nFailed to resolve (%d):\n", len(failedResolve))
				for _, id := range failedResolve {
					fmt.Printf("  - %s\n", id)
				}
			}
		}
		return nil
	}

	if !force && !jsonOutput {
		fmt.Printf("About to burn %d wisp(s) and %d persistent molecule(s)\n", len(wispIDs), len(persistentIDs))
		fmt.Printf("This will permanently delete all molecule data with no digest.\n")
		fmt.Printf("\nContinue? [y/N] ")

		var response string
		_, _ = fmt.Scanln(&response)
		if response != "y" && response != "Y" {
			fmt.Println("Canceled.")
			return nil
		}
	}

	batchResult := BatchBurnResult{
		Results:     make([]BurnResult, 0),
		FailedCount: len(failedResolve),
	}

	burned := 0
	// Batch delete all wisps in one call
	if len(wispIDs) > 0 {
		result, err := burnWisps(ctx, store, wispIDs, currentActor())
		if err != nil {
			if !jsonOutput {
				fmt.Fprintf(os.Stderr, "Error burning wisps: %v\n", err)
			}
			batchResult.recordFailure(len(wispIDs), fmt.Errorf("burning wisps %s: %w", strings.Join(wispIDs, ", "), err))
		} else {
			burned += len(wispIDs)
			batchResult.TotalDeleted += result.DeletedCount
			batchResult.Results = append(batchResult.Results, *result)
		}
	}

	// Handle persistent molecules individually (they need subgraph loading)
	for _, id := range persistentIDs {
		subgraph, err := loadTemplateSubgraph(ctx, store, id)
		if err != nil {
			if !jsonOutput {
				fmt.Fprintf(os.Stderr, "Warning: failed to load subgraph for %s: %s\n", id, remedy.PrintedMessage(err))
			}
			batchResult.recordFailure(1, fmt.Errorf("loading subgraph for %s: %w", id, err))
			continue
		}

		var issueIDs []string
		for _, issue := range subgraph.Issues {
			issueIDs = append(issueIDs, issue.ID)
		}

		if err := deleteBatch(nil, issueIDs, true, false, false, false, false, nil, "mol burn"); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		burned++
		batchResult.TotalDeleted += len(issueIDs)
		batchResult.Results = append(batchResult.Results, BurnResult{
			MoleculeID:   id,
			DeletedIDs:   issueIDs,
			DeletedCount: len(issueIDs),
		})
	}

	return finishBatchBurn(batchResult, burned)
}

// recordFailure counts molecules molecules that a burn attempt failed to
// delete and keeps why.
func (r *BatchBurnResult) recordFailure(molecules int, err error) {
	r.FailedCount += molecules
	r.Errors = append(r.Errors, err.Error())
	r.burnFailed = true
}

// finishBatchBurn reports a multi-id burn. burned counts the molecules that
// were deleted. A burn attempt that failed (not an id that failed to resolve,
// which was never attempted) makes the command exit non-zero after the report,
// so a caller never reads a partial burn as success.
func finishBatchBurn(r BatchBurnResult, burned int) error {
	if jsonOutput {
		if err := outputJSON(r); err != nil {
			return err
		}
	} else {
		mark := ui.RenderPass("✓")
		if r.burnFailed {
			mark = ui.RenderFail("✗")
		}
		fmt.Printf("%s Burned %d molecule(s): %d issues deleted\n", mark, burned, r.TotalDeleted)
		if r.FailedCount > 0 {
			fmt.Printf("  %d failed\n", r.FailedCount)
		}
	}
	if r.burnFailed {
		return &exitError{Code: 1}
	}
	return nil
}

func burnWispMolecule(ctx context.Context, resolvedID string, dryRun, force bool) error {
	subgraph, err := loadTemplateSubgraph(ctx, store, resolvedID)
	if err != nil {
		return HandleErrorRespectJSON("loading wisp molecule: %v", err)
	}
	if err := hydrateRemoteSubgraphEphemeral(ctx, store, subgraph); err != nil {
		return HandleErrorRespectJSON("loading wisp molecule: %v", err)
	}

	var wispIDs []string
	for _, issue := range subgraph.Issues {
		if issue.Ephemeral {
			wispIDs = append(wispIDs, issue.ID)
		}
	}

	if len(wispIDs) == 0 {
		if jsonOutput {
			return outputJSON(BurnResult{
				MoleculeID:   resolvedID,
				DeletedCount: 0,
			})
		}
		fmt.Printf("No wisp issues found for molecule %s\n", resolvedID)
		return nil
	}

	if dryRun {
		fmt.Printf("\nDry run: would burn wisp %s\n\n", resolvedID)
		fmt.Printf("Root: %s\n", subgraph.Root.Title)
		fmt.Printf("\nWisp issues to delete (%d total):\n", len(wispIDs))
		for _, issue := range subgraph.Issues {
			if !issue.Ephemeral {
				continue
			}
			status := string(issue.Status)
			if issue.ID == subgraph.Root.ID {
				fmt.Printf("  - [%s] %s (%s) [ROOT]\n", status, issue.Title, issue.ID)
			} else {
				fmt.Printf("  - [%s] %s (%s)\n", status, issue.Title, issue.ID)
			}
		}
		fmt.Printf("\nNo digest will be created (use 'bd mol squash' to create one).\n")
		return nil
	}

	if !force && !jsonOutput {
		fmt.Printf("About to burn wisp %s (%d issues)\n", resolvedID, len(wispIDs))
		fmt.Printf("This will permanently delete all wisp data with no digest.\n")
		fmt.Printf("Use 'bd mol squash' instead if you want to preserve a summary.\n")
		fmt.Printf("\nContinue? [y/N] ")

		var response string
		_, _ = fmt.Scanln(&response)
		if response != "y" && response != "Y" {
			fmt.Println("Canceled.")
			return nil
		}
	}

	result, err := burnWisps(ctx, store, wispIDs, currentActor())
	if err != nil {
		return HandleErrorRespectJSON("burning wisp: %v", err)
	}
	result.MoleculeID = resolvedID

	if jsonOutput {
		return outputJSON(result)
	}

	fmt.Printf("%s Burned wisp: %d issues deleted\n", ui.RenderPass("✓"), result.DeletedCount)
	fmt.Printf("  Ephemeral: %s\n", resolvedID)
	fmt.Printf("  No digest created.\n")
	return nil
}

func burnPersistentMolecule(ctx context.Context, resolvedID string, dryRun, force bool) error {
	subgraph, err := loadTemplateSubgraph(ctx, store, resolvedID)
	if err != nil {
		return HandleErrorRespectJSON("loading molecule: %v", err)
	}

	var issueIDs []string
	for _, issue := range subgraph.Issues {
		issueIDs = append(issueIDs, issue.ID)
	}

	if len(issueIDs) == 0 {
		if jsonOutput {
			return outputJSON(BurnResult{
				MoleculeID:   resolvedID,
				DeletedCount: 0,
			})
		}
		fmt.Printf("No issues found for molecule %s\n", resolvedID)
		return nil
	}

	if dryRun {
		fmt.Printf("\nDry run: would burn mol %s\n\n", resolvedID)
		fmt.Printf("Root: %s\n", subgraph.Root.Title)
		fmt.Printf("\nIssues to delete (%d total):\n", len(issueIDs))
		for _, issue := range subgraph.Issues {
			status := string(issue.Status)
			if issue.ID == subgraph.Root.ID {
				fmt.Printf("  - [%s] %s (%s) [ROOT]\n", status, issue.Title, issue.ID)
			} else {
				fmt.Printf("  - [%s] %s (%s)\n", status, issue.Title, issue.ID)
			}
		}
		fmt.Printf("\nNote: Persistent mol - deletions sync to remotes.\n")
		fmt.Printf("No digest will be created (use 'bd mol squash' to create one).\n")
		return nil
	}

	if !force && !jsonOutput {
		fmt.Printf("About to burn mol %s (%d issues)\n", resolvedID, len(issueIDs))
		fmt.Printf("This will permanently delete all molecule data with no digest.\n")
		fmt.Printf("Note: Persistent mol - deletions sync to remotes.\n")
		fmt.Printf("Use 'bd mol squash' instead if you want to preserve a summary.\n")
		fmt.Printf("\nContinue? [y/N] ")

		var response string
		_, _ = fmt.Scanln(&response)
		if response != "y" && response != "Y" {
			fmt.Println("Canceled.")
			return nil
		}
	}

	if err := deleteBatch(nil, issueIDs, true, false, false, jsonOutput, false, nil, "mol burn"); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return nil
}

// hydrateRemoteSubgraphEphemeral restores the Ephemeral flag on a remote
// backend's subgraph members. The served dependents listing that
// loadTemplateSubgraph walks carries a shallow projection of each child
// (workapi.shallowDep: id, status, type, priority, title and close_reason,
// beside the dependency type), so every child arrives with Ephemeral=false and a wisp molecule would burn its root alone. A member
// read as non-ephemeral is re-read in full; the root already was. Off a
// remote backend the listing carries the full row and this does nothing.
func hydrateRemoteSubgraphEphemeral(ctx context.Context, s storage.DoltStorage, subgraph *TemplateSubgraph) error {
	if !storeIsRemoteBackend(s) {
		return nil
	}
	for _, issue := range subgraph.Issues {
		if issue.Ephemeral || issue.ID == subgraph.Root.ID {
			continue
		}
		full, err := s.GetIssue(ctx, issue.ID)
		if err != nil {
			return fmt.Errorf("failed to read %s: %w", issue.ID, err)
		}
		if full != nil {
			issue.Ephemeral = full.Ephemeral
		}
	}
	return nil
}

// burnWisps deletes all wisp issues atomically within a single transaction.
// If any delete fails, the entire operation is rolled back to prevent partial deletion.
//
// A remote backend (`bd connect`) has no client-side transaction to open, so
// there the wisps go through the deletion role instead: one request naming
// every wisp, which the server applies all-or-nothing (OSS-2).
func burnWisps(ctx context.Context, s storage.DoltStorage, ids []string, actorName string) (*BurnResult, error) {
	if storeIsRemoteBackend(s) {
		return burnWispsRemote(ctx, s, ids, actorName)
	}
	var result *BurnResult
	err := transact(ctx, s, "bd: burn wisps", func(tx storage.Transaction) error {
		r, err := burnWispsInto(ctx, storeMolWriter{DoltStorage: s, tx: tx}, ids, actorName)
		if err != nil {
			return err
		}
		result = r
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// burnWispsRemote is burnWisps on a remote backend. The request is forced and
// not cascaded, which is what the transactional path does: it deletes exactly
// the wisps the molecule resolved, whatever still points at them.
func burnWispsRemote(ctx context.Context, s storage.DoltStorage, ids []string, actorName string) (*BurnResult, error) {
	result := &BurnResult{DeletedIDs: make([]string, 0, len(ids))}
	if len(ids) == 0 {
		return result, nil
	}
	deleter, err := s.Deleter()
	if err != nil {
		return nil, err
	}
	opsCtx, err := issueOpsContext(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := deleter.Delete(opsCtx, issueops.DeleteRequest{
		Actor: actorName,
		IDs:   ids,
		Force: true,
	}); err != nil {
		return nil, fmt.Errorf("failed to delete wisps: %w", err)
	}
	commandDidWrite.Store(true)
	result.DeletedIDs = append(result.DeletedIDs, ids...)
	result.DeletedCount = len(ids)
	return result, nil
}

func burnWispsInto(ctx context.Context, w molWriter, ids []string, actorName string) (*BurnResult, error) {
	result := &BurnResult{
		DeletedIDs: make([]string, 0, len(ids)),
	}
	for _, id := range ids {
		if err := w.DeleteIssue(ctx, id, actorName); err != nil {
			return nil, fmt.Errorf("failed to delete wisp %s: %w", id, err)
		}
		result.DeletedIDs = append(result.DeletedIDs, id)
		result.DeletedCount++
	}
	return result, nil
}

func init() {
	molBurnCmd.Flags().Bool("dry-run", false, "Preview what would be deleted")
	molBurnCmd.Flags().Bool("force", false, "Skip confirmation prompt")
	molBurnCmd.Flags().BoolP("yes", "y", false, "Alias for --force (skip confirmation)")
	_ = molBurnCmd.Flags().MarkHidden("yes")

	molCmd.AddCommand(molBurnCmd)
}
