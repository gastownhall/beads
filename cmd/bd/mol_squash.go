package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/utils"
	"github.com/steveyegge/beads/issueops"
)

var molSquashCmd = &cobra.Command{
	Use:   "squash <molecule-id>",
	Short: "Compress molecule execution into a digest",
	Long: `Squash a molecule's ephemeral children into a single digest issue.

This command collects all ephemeral child issues of a molecule (Ephemeral=true),
generates a summary digest, and promotes the wisps to persistent by
clearing their Wisp flag (or optionally deletes them).

The squash operation:
  1. Loads the molecule and all its children
  2. Filters to only wisps (ephemeral issues with Ephemeral=true)
  3. Generates a digest (summary of work done)
  4. Creates a permanent digest issue (Ephemeral=false)
  5. Clears Wisp flag on children (promotes to persistent)
     OR keeps them with --keep-children (default: delete)

AGENT INTEGRATION:
Use --summary to provide an AI-generated summary. This keeps bd as a pure
tool - the calling agent (orchestrator worker, Claude Code, etc.) is responsible
for generating intelligent summaries. Without --summary, a basic concatenation
of child issue content is used.

This is part of the wisp workflow: spawn creates wisps,
execution happens, squash compresses the trace into an outcome (digest).

Example:
  bd mol squash bd-abc123                    # Squash and promote children
  bd mol squash bd-abc123 --dry-run          # Preview what would be squashed
  bd mol squash bd-abc123 --keep-children    # Keep wisps after digest
  bd mol squash bd-abc123 --summary "Agent-generated summary of work done"`,
	Args:          cobra.ExactArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE:          runMolSquash,
}

// SquashResult holds the result of a squash operation
type SquashResult struct {
	MoleculeID    string   `json:"molecule_id"`
	DigestID      string   `json:"digest_id"`
	SquashedIDs   []string `json:"squashed_ids"`
	SquashedCount int      `json:"squashed_count"`
	DeletedCount  int      `json:"deleted_count"`
	KeptChildren  bool     `json:"kept_children"`
	WispSquash    bool     `json:"wisp_squash,omitempty"` // True if this was a wisp→digest squash
}

type molSquashInput struct {
	moleculeArg  string
	dryRun       bool
	keepChildren bool
	summary      string
}

func gatherMolSquashInput(cmd *cobra.Command, args []string) molSquashInput {
	in := molSquashInput{moleculeArg: args[0]}
	in.dryRun, _ = cmd.Flags().GetBool("dry-run")
	in.keepChildren, _ = cmd.Flags().GetBool("keep-children")
	in.summary, _ = cmd.Flags().GetString("summary")
	return in
}

func wispChildrenOf(subgraph *TemplateSubgraph) []*types.Issue {
	var wispChildren []*types.Issue
	for _, issue := range subgraph.Issues {
		if issue.ID == subgraph.Root.ID {
			continue
		}
		if issue.Ephemeral {
			wispChildren = append(wispChildren, issue)
		}
	}
	return wispChildren
}

func renderSquashDryRun(moleculeID string, subgraph *TemplateSubgraph, wispChildren []*types.Issue, keepChildren bool) {
	fmt.Printf("\nDry run: would squash %d ephemeral children of %s\n\n", len(wispChildren), moleculeID)
	fmt.Printf("Root: %s\n", subgraph.Root.Title)
	fmt.Printf("\nWisp children to squash:\n")
	for _, issue := range wispChildren {
		status := string(issue.Status)
		fmt.Printf("  - [%s] %s (%s)\n", status, issue.Title, issue.ID)
	}
	fmt.Printf("\nDigest preview:\n")
	digest := generateDigest(subgraph.Root, wispChildren)
	if len(digest) > 500 {
		fmt.Printf("%s...\n", digest[:500])
	} else {
		fmt.Printf("%s\n", digest)
	}
	if keepChildren {
		fmt.Printf("\n--keep-children: children would NOT be deleted\n")
	} else {
		fmt.Printf("\nChildren would be deleted after digest creation.\n")
	}
}

func renderSquashResult(result *SquashResult) error {
	if jsonOutput {
		return outputJSON(result)
	}
	fmt.Printf("%s Squashed molecule: %d children → 1 digest\n", ui.RenderPass("✓"), result.SquashedCount)
	fmt.Printf("  Digest ID: %s\n", result.DigestID)
	if result.DeletedCount > 0 {
		fmt.Printf("  Deleted: %d wisps\n", result.DeletedCount)
	} else if result.KeptChildren {
		fmt.Printf("  Children preserved (--keep-children)\n")
	}
	if result.WispSquash {
		fmt.Printf("  Root auto-closed: %s\n", result.MoleculeID)
	}
	return nil
}

func runMolSquash(cmd *cobra.Command, args []string) error {
	CheckReadonly("mol squash")

	evt := metrics.NewCommandEvent("mol-squash")
	defer func() {
		if c := metrics.Global(); c != nil {
			c.CloseEventAndAdd(evt)
		}
	}()

	in := gatherMolSquashInput(cmd, args)

	if usesProxiedServer() {
		return runMolSquashProxiedServer(rootCtx, in)
	}

	ctx := rootCtx

	if store == nil {
		return HandleErrorWithHint("no database connection", diagHint())
	}

	moleculeID, err := utils.ResolvePartialID(ctx, store, in.moleculeArg)
	if err != nil {
		return HandleErrorRespectJSON("resolving molecule ID %s: %v", in.moleculeArg, err)
	}

	subgraph, err := loadTemplateSubgraph(ctx, store, moleculeID)
	if err != nil {
		return HandleErrorRespectJSON("loading molecule: %v", err)
	}

	wispChildren := wispChildrenOf(subgraph)
	if len(wispChildren) == 0 {
		if jsonOutput {
			return outputJSON(SquashResult{
				MoleculeID:    moleculeID,
				SquashedCount: 0,
			})
		}
		fmt.Printf("No ephemeral children found for molecule %s\n", moleculeID)
		return nil
	}

	if in.dryRun {
		renderSquashDryRun(moleculeID, subgraph, wispChildren, in.keepChildren)
		return nil
	}

	result, err := squashMolecule(ctx, store, subgraph.Root, wispChildren, in.keepChildren, in.summary, currentActor())
	if err != nil {
		return HandleErrorRespectJSON("squashing molecule: %v", err)
	}
	return renderSquashResult(result)
}

// generateDigest creates a summary from the molecule execution
// Tier 2: Simple concatenation of titles and descriptions
// Tier 3 (future): AI-powered summarization using Haiku
func generateDigest(root *types.Issue, children []*types.Issue) string {
	var sb strings.Builder

	sb.WriteString("## Molecule Execution Summary\n\n")
	sb.WriteString(fmt.Sprintf("**Molecule**: %s\n", root.Title))
	sb.WriteString(fmt.Sprintf("**Steps**: %d\n\n", len(children)))

	// Count completed vs other statuses
	completed := 0
	inProgress := 0
	for _, c := range children {
		switch c.Status {
		case types.StatusClosed:
			completed++
		case types.StatusInProgress:
			inProgress++
		}
	}
	sb.WriteString(fmt.Sprintf("**Completed**: %d/%d\n", completed, len(children)))
	if inProgress > 0 {
		sb.WriteString(fmt.Sprintf("**In Progress**: %d\n", inProgress))
	}
	sb.WriteString("\n---\n\n")

	// List each step with its outcome
	sb.WriteString("### Steps\n\n")
	for i, child := range children {
		status := string(child.Status)
		sb.WriteString(fmt.Sprintf("%d. **[%s]** %s\n", i+1, status, child.Title))
		if child.Description != "" {
			// Include first 200 chars of description
			desc := child.Description
			if len(desc) > 200 {
				desc = desc[:200] + "..."
			}
			sb.WriteString(fmt.Sprintf("   %s\n", desc))
		}
		if child.CloseReason != "" {
			sb.WriteString(fmt.Sprintf("   *Outcome: %s*\n", child.CloseReason))
		}
		sb.WriteString("\n")
	}

	return sb.String()
}

// squashMolecule performs the squash operation
// If summary is provided (non-empty), it's used as the digest content.
// Otherwise, generateDigest() creates a basic concatenation.
// This enables agents to provide AI-generated summaries while keeping bd as a pure tool.
func squashMolecule(ctx context.Context, s storage.DoltStorage, root *types.Issue, children []*types.Issue, keepChildren bool, summary string, actorName string) (*SquashResult, error) {
	if s == nil {
		return nil, fmt.Errorf("no database connection")
	}
	if storeIsRemoteBackend(s) {
		return squashMoleculeRemote(ctx, s, root, children, keepChildren, summary, actorName)
	}

	var result *SquashResult
	err := transact(ctx, s, fmt.Sprintf("bd: squash molecule %s", root.ID), func(tx storage.Transaction) error {
		r, err := squashMoleculeInto(ctx, storeMolWriter{DoltStorage: s, tx: tx}, root, children, keepChildren, summary, actorName)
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

func squashMoleculeInto(ctx context.Context, w molWriter, root *types.Issue, children []*types.Issue, keepChildren bool, summary string, actorName string) (*SquashResult, error) {
	// Collect child IDs
	childIDs := make([]string, len(children))
	for i, c := range children {
		childIDs[i] = c.ID
	}

	// Create digest issue (permanent, not a wisp)
	now := time.Now()
	digestIssue := squashDigest(root, children, summary)
	digestIssue.Status = types.StatusClosed
	digestIssue.CloseReason = squashDigestCloseReason(children)
	digestIssue.ClosedAt = &now

	result := &SquashResult{
		MoleculeID:    root.ID,
		SquashedIDs:   childIDs,
		SquashedCount: len(children),
		KeptChildren:  keepChildren,
	}

	// Create digest issue
	if err := w.CreateIssue(ctx, digestIssue, actorName); err != nil {
		return nil, fmt.Errorf("failed to create digest issue: %w", err)
	}
	result.DigestID = digestIssue.ID

	// Link digest to root as parent-child
	dep := &types.Dependency{
		IssueID:     digestIssue.ID,
		DependsOnID: root.ID,
		Type:        types.DepParentChild,
	}
	if err := w.AddDependency(ctx, dep, actorName); err != nil {
		return nil, fmt.Errorf("failed to link digest to root: %w", err)
	}

	// Delete ephemeral children within the same transaction
	if !keepChildren {
		for _, id := range childIDs {
			if err := w.DeleteIssue(ctx, id, actorName); err != nil {
				return nil, fmt.Errorf("failed to delete child %s: %w", id, err)
			}
			result.DeletedCount++
		}
	}

	// Auto-close the root if it's a wisp — squash completes the molecule lifecycle
	if root.Ephemeral {
		reason := squashRootCloseReason(children, result.DigestID)
		if err := w.CloseIssue(ctx, root.ID, reason, actorName); err != nil {
			return nil, fmt.Errorf("failed to close wisp root %s: %w", root.ID, err)
		}
		// Clear ephemeral so the closed root stops being re-emitted by every wisp-table export cycle.
		if err := w.UpdateIssue(ctx, root.ID, map[string]interface{}{"wisp": false}, actorName); err != nil {
			return nil, fmt.Errorf("failed to clear ephemeral flag on root %s: %w", root.ID, err)
		}
		result.WispSquash = true
	}

	return result, nil
}

// squashDigest is the open digest issue for a squash: permanent, not a wisp,
// holding the agent-provided summary if there is one and a generated digest
// otherwise.
func squashDigest(root *types.Issue, children []*types.Issue, summary string) *types.Issue {
	content := summary
	if content == "" {
		content = generateDigest(root, children)
	}
	return &types.Issue{
		Title:       fmt.Sprintf("Digest: %s", root.Title),
		Description: content,
		Priority:    root.Priority,
		IssueType:   types.TypeTask,
		Ephemeral:   false, // Digest is permanent, not a wisp
	}
}

func squashDigestCloseReason(children []*types.Issue) string {
	return fmt.Sprintf("Squashed from %d wisps", len(children))
}

func squashRootCloseReason(children []*types.Issue, digestID string) string {
	return fmt.Sprintf("Squashed: %d steps → digest %s", len(children), digestID)
}

// squashMoleculeRemote is squashMolecule on a remote backend (`bd connect`),
// which has no client-side transaction to open. It runs the same steps through
// the roles, in the transactional path's order:
//
//  0. preview the wisp deletion (a dry-run deleteIssues): the request cap, the
//     server's issues.delete capability and every refusal the real delete
//     would meet are found before anything is written;
//  1. create the digest as a child of the root (one request, the edge with it);
//  2. close the digest with the reason a local squash stores on it (the create
//     wire carries no close reason);
//  3. delete the wisps in ONE forced, non-cascaded request, which the server
//     applies all-or-nothing, as burnWispsRemote does; when that request
//     fails, one wisp is read back to learn whether it went through anyway;
//  4. for a wisp root, close it, then
//  5. promote it off the wisp plane, where the transactional path clears its
//     ephemeral flag.
//
// The steps are separate requests, so this is not atomic. It is RETRY-SAFE:
// a failure at step 2, or at step 3 with the wisps still there, deletes the
// digest step 1 created (and reports both errors if that fails too), so the
// molecule is as it was and the squash can simply run again. A failure at step 4 or 5 comes after the wisps are
// gone; the error says what has already happened, and running the squash
// again would find no wisps to squash.
//
// A server without issues.update.persistence (1.3.0) cannot do step 5; the
// squash is then complete except that the closed root stays a wisp, which a
// notice on stderr says. A closed wisp is what wisp cleanup reclaims, so such
// a root can later be swept.
func squashMoleculeRemote(ctx context.Context, s storage.DoltStorage, root *types.Issue, children []*types.Issue, keepChildren bool, summary string, actorName string) (*SquashResult, error) {
	childIDs := make([]string, len(children))
	for i, c := range children {
		childIDs[i] = c.ID
	}
	lifecycle, err := writeOps(s)
	if err != nil {
		return nil, err
	}
	deleter, err := s.Deleter()
	if err != nil {
		return nil, err
	}
	opsCtx, err := issueOpsContext(ctx)
	if err != nil {
		return nil, err
	}
	deleteWisps := !keepChildren && len(childIDs) > 0
	wispDelete := issueops.DeleteRequest{Actor: actorName, IDs: childIDs, Force: true}

	if deleteWisps {
		preview := wispDelete
		preview.DryRun = true
		if _, err := deleter.Delete(opsCtx, preview); err != nil {
			var unsupported *issueops.ErrUnsupported
			if errors.As(err, &unsupported) {
				// A server can leave deletion off (Beads Cloud does by
				// default); the digest alone needs no delete.
				return nil, fmt.Errorf("cannot delete the wisps, nothing was written (use --keep-children to squash without deleting them): %w", err)
			}
			return nil, fmt.Errorf("cannot delete the wisps, nothing was written: %w", err)
		}
	}

	result := &SquashResult{
		MoleculeID:    root.ID,
		SquashedIDs:   childIDs,
		SquashedCount: len(children),
		KeptChildren:  keepChildren,
	}

	created, err := lifecycle.Create(opsCtx, issueops.CreateRequest{
		Actor:    actorName,
		Issue:    squashDigest(root, children, summary),
		ParentID: root.ID,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create digest issue: %w", err)
	}
	commandDidWrite.Store(true)
	digestID := created.Issue.ID
	result.DigestID = digestID

	// undo removes the digest after a failure at step 2 or 3, so nothing the
	// squash wrote survives it and a retry does not make a second digest.
	undo := func(stepErr error) error {
		_, err := deleter.Delete(opsCtx, issueops.DeleteRequest{Actor: actorName, IDs: []string{digestID}, Force: true})
		if err != nil {
			return fmt.Errorf("%w; removing digest %s also failed, delete it by hand: %v", stepErr, digestID, err)
		}
		return fmt.Errorf("%w (digest %s removed; the molecule is unchanged)", stepErr, digestID)
	}

	if _, err := lifecycle.Close(opsCtx, issueops.CloseRequest{
		Actor:   actorName,
		IssueID: digestID,
		Reason:  squashDigestCloseReason(children),
		Force:   true,
	}); err != nil {
		return nil, undo(fmt.Errorf("failed to close digest issue %s: %w", digestID, err))
	}

	if deleteWisps {
		if _, err := deleter.Delete(opsCtx, wispDelete); err != nil {
			// The failure may say nothing about the outcome (a timeout or a
			// reset after the server committed). The delete is all-or-nothing,
			// so one wisp tells which: still there, the delete did not happen
			// and the digest is undone; gone, it did, and the squash goes on.
			// Undoing on a delete that went through would lose the digest
			// with the wisps.
			_, getErr := s.GetIssue(ctx, childIDs[0])
			switch {
			case getErr == nil:
				return nil, undo(fmt.Errorf("failed to delete wisps: %w", err))
			case errors.Is(getErr, issueops.ErrNotFound):
				// Deleted after all; carry on.
			default:
				return nil, fmt.Errorf("deleting the wisps failed with an unknown outcome (%w), and checking %s failed too (%v); digest %s was kept: if the wisps still exist, delete it before squashing again", err, childIDs[0], getErr, digestID)
			}
		}
		result.DeletedCount = len(childIDs)
	}

	if root.Ephemeral {
		done := fmt.Sprintf("digest %s was created", digestID)
		if deleteWisps {
			done = fmt.Sprintf("digest %s was created and %d wisp(s) deleted", digestID, len(childIDs))
		}
		// Forced as the transactional CloseIssue is unguarded: no pin, assignee
		// or open-child policy stops a squash from completing its molecule.
		if _, err := lifecycle.Close(opsCtx, issueops.CloseRequest{
			Actor:   actorName,
			IssueID: root.ID,
			Reason:  squashRootCloseReason(children, digestID),
			Force:   true,
		}); err != nil {
			return nil, fmt.Errorf("%s, but closing wisp root %s failed (close it by hand): %w", done, root.ID, err)
		}
		result.WispSquash = true
		_, err := lifecycle.Update(opsCtx, issueops.UpdateRequest{
			Actor:   actorName,
			IssueID: root.ID,
			Patch: issueops.IssuePatch{
				Persistence: issueops.Field[issueops.PersistenceMode]{Set: true, Value: issueops.PersistenceModePersistent},
			},
		})
		var unsupported *issueops.ErrUnsupported
		switch {
		case errors.As(err, &unsupported):
			fmt.Fprintf(os.Stderr, "Note: %s is closed but stays a wisp: this server cannot move it off the wisp plane, so wisp cleanup may reclaim it\n", root.ID)
		case err != nil:
			arg, note := remedy.CommandArg(runtime.GOOS, root.ID, "<id>")
			return nil, fmt.Errorf("%s and root %s closed, but moving the root off the wisp plane failed (bd promote %s%s): %w", done, root.ID, arg, note, err)
		}
	}
	return result, nil
}

func init() {
	molSquashCmd.Flags().Bool("dry-run", false, "Preview what would be squashed")
	molSquashCmd.Flags().Bool("keep-children", false, "Don't delete ephemeral children after squash")
	molSquashCmd.Flags().String("summary", "", "Agent-provided summary (bypasses auto-generation)")

	molCmd.AddCommand(molSquashCmd)
}
