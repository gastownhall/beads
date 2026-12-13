package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/issueops"
)

var unclaimCmd = &cobra.Command{
	Use:           "unclaim [id...]",
	GroupID:       "issues",
	Short:         "Release a claimed issue",
	SilenceUsage:  true,
	SilenceErrors: true,
	Long: `Release a claimed issue by clearing the assignee and resetting status to 'open'.

Use this when an agent crashes mid-work or you need to abandon a claimed task.
The issue becomes available for re-claiming by other agents.

Only the current assignee can release its own claim. Releasing another
actor's claim requires --force and should be coordinated with the holder
first — their claim may be live even if the issue looks idle. Prefer
letting lease expiry reclaim genuinely abandoned work.

With --if-assignee, the release is an atomic compare-and-swap (the inverse of
claim): the issue is released only while it is still assigned to the given
assignee. If the holder differs — e.g. the claim was already reclaimed and
re-taken by another worker — nothing is changed and bd exits nonzero with an
error naming the current holder. Use this from supervisors that must return a
specific worker's issue without ever clobbering someone else's live claim.
--if-assignee requires a non-empty assignee and cannot be combined with --force
(they encode contradictory intent).

Exit status: 0 when every issue was released; 1 when any release failed
(including an --if-assignee mismatch).

Examples:
  bd unclaim bd-123
  bd unclaim bd-123 --reason "Agent crashed"
  bd unclaim bd-123 bd-456
  bd unclaim bd-123 --if-assignee worker-7   # only if still held by worker-7`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		reason, _ := cmd.Flags().GetString("reason")
		force, _ := cmd.Flags().GetBool("force")
		ifAssignee, _ := cmd.Flags().GetString("if-assignee")
		// A conditional release is selected by the presence of --if-assignee, not
		// by a non-empty value. An explicitly empty --if-assignee "" is almost
		// always an unset variable that expanded into the flag; treating it as an
		// omitted flag would silently downgrade the compare-and-swap to an
		// unconditional release, so reject it before touching any issue. (--force
		// and --if-assignee are mutually exclusive at the flag-group level; this
		// guards the remaining empty-value case.)
		conditional := cmd.Flags().Changed("if-assignee")
		if conditional && ifAssignee == "" {
			return HandleErrorRespectJSON("--if-assignee requires a non-empty assignee; it releases the issue only while that assignee still holds it")
		}

		CheckReadonly("unclaim")

		if usesProxiedServer() {
			expected := ""
			if conditional {
				expected = ifAssignee
			}
			return runUnclaimProxiedServer(rootCtx, args, reason, force, expected)
		}

		ctx := rootCtx

		unclaimedIssues := []*types.Issue{}
		hasError := false
		if store == nil {
			return HandleErrorWithHint("database not initialized",
				diagHint())
		}
		// The release runs through the Releaser role on EVERY backend
		// (GH#8796): the raw unclaim verbs are among those the http backend
		// refuses by design, while the role is served on every shape, and
		// ReleaseIssueInTx wraps the same raw bodies — so local refusals keep
		// their exit codes and row states, and only three wordings change.
		// Resolving the ops context here, before any id is touched, applies
		// dolt.auto-commit deferral to the role's commit and refuses an
		// invalid policy before anything is written (the addCommentDirect
		// precedent).
		opsCtx, err := issueOpsContext(ctx)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		for _, id := range args {
			// Resolve with routing, opening a routed target writable so the
			// unclaim commits where the issue lives (as bd update --claim does).
			result, err := resolveAndGetIssueForMutation(ctx, store, id)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error resolving %s: %s\n", id, remedy.PrintedMessage(err))
				hasError = true
				continue
			}
			fullID := result.ResolvedID
			issueStore := result.Store

			req := issueops.ReleaseRequest{IssueID: fullID, Actor: currentActor()}
			if conditional {
				// Copied, not aliased: the role's contract promises an
				// implementation never writes through a caller's request.
				expected := ifAssignee
				req.ExpectedAssignee = &expected
			} else {
				req.Force = force
			}
			releaser, releaserErr := issueStore.Releaser()
			var unclaimErr error
			if releaserErr != nil {
				unclaimErr = releaserErr
			} else {
				_, unclaimErr = releaser.Release(opsCtx, req)
			}
			if unclaimErr != nil {
				fmt.Fprintf(os.Stderr, "Error unclaiming %s: %s\n", fullID, remedy.PrintedMessage(unclaimErr))
				hasError = true
				// An unclaim whose routed commit failed left its release in
				// the target's working set, where this run finds the issue
				// unassigned. Nothing else commits a routed target, so
				// commit the release here.
				if result.Issue != nil && result.Issue.Assignee == "" {
					if err := commitRoutedWrite(ctx, result, "unclaim"); err != nil {
						fmt.Fprintf(os.Stderr, "Error committing unclaim of %s: %v\n", fullID, err)
					}
				}
				result.Close()
				continue
			}

			if reason != "" {
				// The reason comment rides the Commenter role — the raw
				// AddIssueComment is another http refusal — and stays a
				// warning: a release that landed is not undone by a comment
				// that did not.
				if _, err := addCommentDirect(ctx, issueStore, fullID, currentActor(), reason); err != nil {
					fmt.Fprintf(os.Stderr, "Warning: failed to add reason comment: %v\n", err)
				}
			}

			// A release whose commit failed is not reported as unclaimed.
			if err := commitRoutedWrite(ctx, result, "unclaim"); err != nil {
				fmt.Fprintf(os.Stderr, "Error committing unclaim of %s: %v\n", fullID, err)
				hasError = true
				result.Close()
				continue
			}

			if jsonOutput {
				updated, _ := issueStore.GetIssue(ctx, fullID)
				if updated != nil {
					unclaimedIssues = append(unclaimedIssues, updated)
				}
			} else {
				reasonMsg := ""
				if reason != "" {
					reasonMsg = ": " + reason
				}
				fmt.Printf("%s Unclaimed %s%s\n", ui.RenderPass("✓"), fullID, reasonMsg)
			}
			result.Close()
		}

		commandDidWrite.Store(true)

		if jsonOutput && len(unclaimedIssues) > 0 {
			if err := outputJSON(unclaimedIssues); err != nil {
				return HandleError("%v", err)
			}
		}

		if hasError {
			return SilentExit()
		}
		return nil
	},
}

func init() {
	unclaimCmd.Flags().StringP("reason", "r", "", "Reason for unclaiming")
	unclaimCmd.Flags().Bool("force", false, "Release the claim even if held by a different actor (admin/reaper use)")
	unclaimCmd.Flags().String("if-assignee", "", "Only release if still assigned to this assignee (atomic compare-and-swap; exits nonzero without changing the issue when the holder differs)")
	// --force (unconditional bypass of the ownership check) and --if-assignee
	// (release only while a specific assignee still holds it) encode
	// contradictory intent. Rejecting the combination stops a reaper script that
	// habitually passes --force from silently dropping it when it also passes
	// --if-assignee for one case.
	unclaimCmd.MarkFlagsMutuallyExclusive("force", "if-assignee")
	unclaimCmd.ValidArgsFunction = issueIDCompletion
	rootCmd.AddCommand(unclaimCmd)
}
