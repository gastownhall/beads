package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/issueops"
)

func validateCatalogHeartbeatTTL(cmd *cobra.Command, args []string) error {
	ttl, err := leaseTTLFromFlags(cmd, "", false)
	if err != nil {
		return err
	}
	if ttl > 0 {
		return HandleErrorRespectJSON("heartbeat %s: %v", args[0], unsupportedRemoteLeaseTTL("heartbeat"))
	}
	return nil
}

var heartbeatCmd = &cobra.Command{
	Use:     "heartbeat <id>",
	Aliases: []string{"hb"},
	GroupID: "issues",
	Short:   "Refresh the lease on an issue you hold in_progress",
	Long: `Refresh the lease on an issue you currently hold in_progress.

A claim carries a lease that expires after a TTL. A worker keeps its claim alive
by heartbeating faster than the TTL; once it stops (because it died), the lease
goes stale and 'bd reclaim' reverts the issue to ready so another worker can pick
it up. Heartbeat pushes lease_expires_at forward and stamps heartbeat_at = now.

Only the current owner may heartbeat. If the lease has already been reclaimed or
the issue closed, heartbeat fails so the worker learns to stop.

Leases live in an ephemeral, node-local table: a heartbeat that refreshes your
lease writes no Dolt commit and no history, so any cadence comfortably below
the TTL is fine. Only a re-arm (the first heartbeat of a claim that has no
lease, such as one set by a plain update) is recorded as a change to the issue
and committed, once. Leases are only enforceable on the node that granted them;
cross-machine claim visibility rides the issue's status and assignee, which do
commit.

A heartbeat sets the expiry to now plus the lease length it is given: --ttl, or
the default without it. The length is per call, so a worker that claimed with
--ttl 2h passes --ttl 2h on every heartbeat; a heartbeat without it cuts the
lease back to the default.

Examples:
  bd heartbeat bd-123
  bd hb bd-123
  bd heartbeat --ttl 2h bd-123`,
	Args: cobra.MatchAll(cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		// Reject before the root pre-run opens the connected store.
		if cmd.Flags().Changed(leaseTTLFlagName) {
			if _, ok := asdesiredTarget(); ok {
				return validateCatalogHeartbeatTTL(cmd, args)
			}
		}
		return nil
	}),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		CheckReadonly("heartbeat")

		evt := metrics.NewCommandEvent("heartbeat")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		// --ttl rides the context into the lease code on every route that runs
		// it in this process; the remote bd serve route refuses it below.
		leaseTTL, err := leaseTTLFromFlags(cmd, "", false)
		if err != nil {
			return err
		}
		ctx := withLeaseTTL(rootCtx, leaseTTL)
		id := args[0]
		if t, ok := asdesiredTarget(); ok {
			if leaseTTL > 0 {
				return HandleErrorRespectJSON("heartbeat %s: %v", id, unsupportedRemoteLeaseTTL("heartbeat"))
			}
			return runAsdesiredIssueRef(ctx, t, desiredHeartbeat, id, false)
		}

		// One role on every route: the store's own
		// Heartbeater accessor on the direct routes — dolt, embedded dolt and
		// a registered HTTP backend, where it dials issues.heartbeat and an
		// older server is refused before the dial naming the token — and the
		// proxied-server provider's on the proxied one. On every leg a refresh
		// writes ONLY the lease row (no revision remint, no history, no Dolt
		// commit); a re-arm is recorded as a mutation and committed once.
		if usesProxiedServer() {
			return runHeartbeatProxied(ctx, id)
		}

		result, err := resolveAndGetIssueForMutation(ctx, store, id)
		if err != nil {
			if result != nil {
				result.Close()
			}
			return HandleErrorRespectJSON("resolving %s: %v", id, err)
		}
		if result == nil || result.Issue == nil {
			if result != nil {
				result.Close()
			}
			return HandleErrorRespectJSON("issue %s not found", id)
		}
		defer result.Close()

		issueStore := result.Store
		if err := leaseTTLRemoteRefusal(issueStore, leaseTTL, "heartbeat"); err != nil {
			return HandleErrorRespectJSON("heartbeat %s: %v", result.ResolvedID, err)
		}
		heartbeater, err := issueStore.Heartbeater()
		if err != nil {
			return HandleErrorRespectJSON("heartbeat %s: %v", result.ResolvedID, err)
		}
		if _, err := heartbeater.Heartbeat(ctx, issueops.HeartbeatRequest{
			Actor:   currentActor(),
			IssueID: result.ResolvedID,
		}); err != nil {
			return HandleErrorRespectJSON("heartbeat %s: %v", result.ResolvedID, err)
		}

		if err := commitPendingIfEmbedded(ctx, issueStore, currentActor(), doltAutoCommitParams{
			Command:  "heartbeat",
			IssueIDs: []string{result.ResolvedID},
		}); err != nil {
			return HandleErrorRespectJSON("failed to commit: %v", err)
		}

		SetLastTouchedID(result.ResolvedID)

		return renderHeartbeatSuccess(result.ResolvedID, result.Issue.Title)
	},
}

// renderHeartbeatSuccess prints the success shape every storage route shares —
// the direct path and the proxied-server path (runHeartbeatProxied) call
// exactly this code, so the --json contract workers parse
// ({"id","status":"heartbeat","owner"}) cannot drift between modes.
func renderHeartbeatSuccess(id, title string) error {
	if jsonOutput {
		return outputJSON(map[string]string{
			"id":     id,
			"status": "heartbeat",
			"owner":  currentActor(),
		})
	}
	fmt.Printf("%s Heartbeat %s (lease refreshed)\n", ui.RenderPass("✓"), formatFeedbackID(id, title))
	return nil
}

func init() {
	heartbeatCmd.ValidArgsFunction = issueIDCompletion
	addLeaseTTLFlag(heartbeatCmd, heartbeatLeaseTTLUsage)
	rootCmd.AddCommand(heartbeatCmd)
}
