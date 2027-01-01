package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/timeparsing"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/utils"
	"github.com/steveyegge/beads/issueops"
)

// relativeTimeFormats restates the vocabulary of
// timeparsing.ParseCompactDuration for every flag that reaches it, in both the
// --help usage and the rejection hint. The unit set and its order track that
// parser's doc comment, so a unit added there must be added here too --
// TestDeferUntilFormatHintCoversCompactUnits only catches units this constant
// already names.
const relativeTimeFormats = "a relative offset [+-]?<n><unit> with unit min=minutes, h=hours, d=days, w=weeks, m=months, y=years (+30min, +1h, +3m), natural language (tomorrow, next monday), or a date (2025-01-15)"

const deferUntilFormatHint = "Use " + relativeTimeFormats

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

		// One id's failure does not stop the others, and it does make the
		// command fail: printing it and exiting 0 told a script the issue was
		// deferred when nothing was written.
		hasError := false
		var written []string
		// A bd connect workspace does not serve the store's UpdateIssue: the
		// write goes to the server's updateIssue instead (#8919).
		remote := storeIsRemoteBackend(store)
		for _, fullID := range resolvedIDs {
			if remote {
				if err := updateOnRemoteBackend(ctx, store, issueops.UpdateRequest{IssueID: fullID, Patch: deferPatch(deferUntil, reason)}); err != nil {
					printRemoteUpdateFailure("deferring", fullID, err)
					hasError = true
					continue
				}
			} else {
				updates := map[string]interface{}{
					"status": string(types.StatusDeferred),
				}
				if deferUntil != nil {
					updates["defer_until"] = *deferUntil
				}
				if reason != "" {
					issue, err := store.GetIssue(ctx, fullID)
					if err != nil {
						fmt.Fprintf(os.Stderr, "Error loading %s: %v\n", fullID, err)
						hasError = true
						continue
					}
					if issue == nil {
						fmt.Fprintf(os.Stderr, "Issue %s not found\n", fullID)
						hasError = true
						continue
					}
					notes := issue.Notes
					if notes != "" {
						notes += "\n"
					}
					updates["notes"] = notes + reason
				}

				if err := store.UpdateIssue(ctx, fullID, updates, currentActor()); err != nil {
					fmt.Fprintf(os.Stderr, "Error deferring %s: %v\n", fullID, err)
					hasError = true
					continue
				}
			}

			written = append(written, fullID)
			if jsonOutput {
				issue, _ := store.GetIssue(ctx, fullID)
				if issue != nil {
					deferredIssues = append(deferredIssues, issue)
				}
			} else {
				fmt.Printf("%s Deferred %s\n", ui.RenderAccent("*"), fullID)
			}
		}

		// A failure's nonzero exit skips the post-run hook that commits a
		// successful write, so commit what was written here, as bd close does
		// for a partial failure. It is a no-op off the embedded route and
		// honors dolt.auto-commit. It comes before the --json report, so a
		// commit failure is the only document on stdout.
		if hasError && len(written) > 0 {
			if err := commitPendingIfEmbedded(ctx, store, currentActor(), doltAutoCommitParams{
				Command:  "defer",
				IssueIDs: written,
			}); err != nil {
				return HandleErrorRespectJSON("failed to commit: %v", err)
			}
		}

		if jsonOutput && len(deferredIssues) > 0 {
			if err := outputJSON(deferredIssues); err != nil {
				return err
			}
		}

		if len(args) > 0 {
			commandDidWrite.Store(true)
		}
		if hasError {
			return SilentExit()
		}
		return nil
	},
}

// deferPatch is bd defer's write as one patch, for a remote backend: the
// status, the date when --until gave one, and the reason as an append the
// server makes inside the write (bd update --append-notes's operation), which
// joins it to existing notes with a newline as the local route does.
func deferPatch(until *time.Time, reason string) issueops.IssuePatch {
	patch := issueops.IssuePatch{Status: setField(types.StatusDeferred)}
	if until != nil {
		patch.DeferUntil = setField(until)
	}
	if reason != "" {
		patch.AppendNotes = setField(reason)
	}
	return patch
}

func init() {
	// Time-based scheduling flag (GH#820)
	deferCmd.Flags().String("until", "", "Defer until specific time. Accepts "+relativeTimeFormats)
	deferCmd.Flags().String("reason", "", "Record why this issue is being deferred (appended to notes)")
	deferCmd.ValidArgsFunction = issueIDCompletion
	rootCmd.AddCommand(deferCmd)
}
