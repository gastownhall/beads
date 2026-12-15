package main

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/timeparsing"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/utils"
)

// deferUntilFormatHint restates the vocabulary of
// timeparsing.ParseCompactDuration for every flag that reaches it. The unit set
// and its order track that parser's doc comment, so a unit added there must be
// added here too -- TestDeferUntilFormatHintCoversCompactUnits only catches
// units this constant already names.
const deferUntilFormatHint = "Use a relative offset [+-]?<n><unit> with unit min=minutes, h=hours, d=days, w=weeks, m=months, y=years (+30min, +1h, +3m), natural language (tomorrow, next monday), or a date (2025-01-15)"

var deferCmd = &cobra.Command{
	Use:   "defer [id...]",
	Short: "Defer one or more issues for later",
	Long: `Defer issues to put them on ice for later.

Deferred issues are deliberately set aside - not blocked by anything specific,
just postponed for future consideration. Unlike blocked issues, there's no
dependency keeping them from being worked. Unlike closed issues, they will
be revisited.

Deferred issues don't show in 'bd ready' but remain visible in 'bd list'.

A defer WITH a date is a snooze: once --until passes, the next ready-front
read returns the issue to open automatically (same shape as 'bd undefer').
A defer WITHOUT a date is the indefinite icebox: it stays deferred until
someone runs 'bd undefer'.

A closed issue is refused (exit 1) and left closed: deferring it would wipe
its close reason and closed time. Run 'bd reopen' first if you mean to defer
it. The other issues named in the same call are still deferred.

Examples:
  bd defer bd-abc                  # Icebox indefinitely (until bd undefer)
  bd defer bd-abc --until=tomorrow # Snooze: auto-wakes once the date passes
  bd defer bd-abc --reason="waiting on API access"
  bd defer bd-abc bd-def           # Defer multiple issues`,
	Args:          cobra.MinimumNArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("defer")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		var deferUntil *time.Time
		untilStr, _ := cmd.Flags().GetString("until")
		if untilStr != "" {
			t, err := timeparsing.ParseRelativeTime(untilStr, time.Now())
			if err != nil {
				return HandleError("invalid --until format %q. %s", untilStr, deferUntilFormatHint)
			}
			if t.Before(time.Now()) && !jsonOutput {
				fmt.Fprintf(os.Stderr, "%s Defer date %q is in the past. Issue will appear in bd ready immediately.\n",
					ui.RenderWarn("!"), t.Local().Format("2006-01-02 15:04"))
				fmt.Fprintf(os.Stderr, "  Did you mean a future date? Use --until=+1h or --until=tomorrow\n")
			}
			deferUntil = &t
		}
		reason, _ := cmd.Flags().GetString("reason")
		reason = strings.TrimSpace(reason)
		if cmd.Flags().Changed("reason") && reason == "" {
			return HandleError("reason cannot be empty")
		}

		CheckReadonly("defer")

		if usesProxiedServer() {
			return runDeferProxiedServer(rootCtx, args, deferUntil, reason)
		}

		ctx := rootCtx

		// Resolve every argument before any write so one bad ID aborts the
		// command. The loop reuses these IDs: resolving again would repeat
		// the partial-ID notice (mc-qec7j).
		resolvedIDs, err := utils.ResolvePartialIDs(ctx, store, args)
		if err != nil {
			return HandleError("%v", err)
		}

		deferredIssues := []*types.Issue{}

		if store == nil {
			return HandleErrorWithHint("database not initialized", diagHint())
		}

		// refused records that a closed issue was named: it is left closed and
		// the command exits 1 once the other IDs have run (bd-g416b2).
		refused := false
		var deferredIDs []string
		for _, fullID := range resolvedIDs {
			issue, err := store.GetIssue(ctx, fullID)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error loading %s: %v\n", fullID, err)
				continue
			}
			if issue == nil {
				fmt.Fprintf(os.Stderr, "Issue %s not found\n", fullID)
				continue
			}
			if refusal := deferClosedRefusal(issue); refusal != "" {
				fmt.Fprintln(os.Stderr, refusal)
				refused = true
				continue
			}

			if err := store.UpdateIssue(ctx, fullID, deferUpdates(issue, deferUntil, reason), currentActor()); err != nil {
				fmt.Fprintf(os.Stderr, "Error deferring %s: %v\n", fullID, err)
				continue
			}
			deferredIDs = append(deferredIDs, fullID)

			if jsonOutput {
				issue, _ := store.GetIssue(ctx, fullID)
				if issue != nil {
					deferredIssues = append(deferredIssues, issue)
				}
			} else {
				fmt.Printf("%s Deferred %s\n", ui.RenderAccent("*"), fullID)
			}
		}

		if jsonOutput && len(deferredIssues) > 0 {
			if err := outputJSON(deferredIssues); err != nil {
				return err
			}
		}

		if refused {
			// Returning an error skips PersistentPostRunE, which is where
			// commandDidWrite would commit, so commit the defers that did
			// succeed here, as bd close does for a partial failure. It is a
			// no-op on SQL-server routes and respects dolt.auto-commit.
			if len(deferredIDs) > 0 {
				if err := commitPendingIfEmbedded(ctx, store, currentActor(), doltAutoCommitParams{
					Command:  "defer",
					IssueIDs: deferredIDs,
				}); err != nil {
					return HandleErrorRespectJSON("failed to commit: %v", err)
				}
			}
			return SilentExit()
		}
		if len(args) > 0 {
			commandDidWrite.Store(true)
		}
		return nil
	},
}

// deferClosedRefusal returns the line bd defer prints instead of deferring
// issue when issue is closed, and "" otherwise. Writing status=deferred to a
// closed issue runs storage's reopen path, which clears closed_at,
// close_reason and closed_by_session, so a defer would silently un-close the
// issue and lose its close metadata (bd-g416b2). The ID is read from the
// store, so it is spelled as printedIssueID and remedy.CommandArg spell it.
func deferClosedRefusal(issue *types.Issue) string {
	if issue == nil || issue.Status != types.StatusClosed {
		return ""
	}
	arg, note := remedy.CommandArg(runtime.GOOS, issue.ID, "<id>")
	return fmt.Sprintf("Cannot defer %s: it is closed; reopen it first: bd reopen %s%s", printedIssueID(issue.ID), arg, note)
}

// deferUpdates is the write bd defer makes to issue on every route: status
// deferred, defer_until when a date was given, and reason appended to the
// issue's notes on a new line.
func deferUpdates(issue *types.Issue, deferUntil *time.Time, reason string) map[string]interface{} {
	updates := map[string]interface{}{
		"status": string(types.StatusDeferred),
	}
	if deferUntil != nil {
		updates["defer_until"] = *deferUntil
	}
	if reason != "" {
		notes := issue.Notes
		if notes != "" {
			notes += "\n"
		}
		updates["notes"] = notes + reason
	}
	return updates
}

func init() {
	// Time-based scheduling flag (GH#820)
	deferCmd.Flags().String("until", "", "Defer until specific time (e.g., +1h, tomorrow, next monday)")
	deferCmd.Flags().String("reason", "", "Record why this issue is being deferred (appended to notes)")
	deferCmd.ValidArgsFunction = issueIDCompletion
	rootCmd.AddCommand(deferCmd)
}
