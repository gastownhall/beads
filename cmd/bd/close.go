package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/audit"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/validation"
	"github.com/steveyegge/beads/issueops"
)

// sessionEnvVars are the environment variables `bd close` and
// `bd update -s closed` read a session ID from when --session is not given,
// in precedence order. CLAUDE_SESSION_ID is bd's own name for it and stays
// first, so an environment that sets it on purpose keeps its value.
// CLAUDE_CODE_SESSION_ID is the name Claude Code itself exports to the
// commands it runs (beads#5450); without it closed_by_session stays empty
// under Claude Code unless a hook copies one variable to the other.
var sessionEnvVars = []string{"CLAUDE_SESSION_ID", "CLAUDE_CODE_SESSION_ID"}

// ambientSession returns the session ID the environment carries and the name
// of the variable it came from. Both are empty when no variable is set; a
// variable set to the empty string counts as unset.
func ambientSession() (session, envVar string) {
	for _, name := range sessionEnvVars {
		if value := os.Getenv(name); value != "" {
			return value, name
		}
	}
	return "", ""
}

var closeCmd = &cobra.Command{
	Use:     "close [id...]",
	Aliases: []string{"done"},
	GroupID: "issues",
	Short:   "Close one or more issues",
	Long: `Close one or more issues.

If no issue ID is provided, closes the last touched issue (from most recent
create, update, show, or close operation). This fallback only applies in
interactive sessions (stdin is a terminal); in scripts and agent sessions a
missing ID is an error, so a command built from an empty variable cannot
silently close an unrelated issue. Set BD_LAST_TOUCHED_FALLBACK=1 to allow
the fallback anywhere, or =0 to disable it entirely.

When closing multiple issues, provide one --reason for all IDs or repeat
--reason once per ID. Reasons map positionally: the first --reason applies
to the first ID, the second --reason to the second ID, regardless of where
the flags appear in the command line.

Closing a molecule's last open step also closes the molecule's root, with
the reason "all steps complete", when the root is a poured molecule, a wisp,
or an epic labeled "template"; any other epic stays open as close-eligible
work. A root that would refuse its own close (an open blocker, a pin, another
actor's claim) stays open with a warning, and the step's close stands. Under
--json, the step's entry names the closed root (auto_closed_molecule) or the
refusal (molecule_auto_close_refusal). --continue claims the next ready step
in the molecule for you; add --no-auto to only show it.

With --cascade, each issue also closes every open descendant beneath it
(children via parent-child edges, recursively). Descendants close first, so
the open-children guard is satisfied by the cascade itself rather than
waived: a descendant that cannot close (blocked, pinned, or a gate not yet
satisfied) stays open — pruned from the cascade — and keeps its ancestors
open with it through the same guard, unless --force is also given.
Already-closed descendants are left untouched, and walking through them is
how stranded open grandchildren under a closed child are recovered.`,
	// Refuse a missing ID in argument validation, before root's
	// PersistentPreRunE can open the store, migrate, or auto-import
	// (bd-m00pb); see updateCmd for the full rationale.
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 && !AllowLastTouchedFallback() {
			return HandleErrorRespectJSON("no issue ID provided (the last-touched fallback only applies in interactive sessions; pass an explicit issue ID or set BD_LAST_TOUCHED_FALLBACK=1)")
		}
		return nil
	},
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		CheckReadonly("close") // also covers the migration freeze check (dc-6jaq)

		evt := metrics.NewCommandEvent("close")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		if usesProxiedServer() {
			return runCloseProxiedServer(cmd, rootCtx, args)
		}

		// If no IDs provided, use last touched issue (interactive only;
		// the non-interactive case was already refused in Args validation)
		if len(args) == 0 {
			lastTouched := GetLastTouchedID()
			if lastTouched == "" {
				return HandleErrorRespectJSON("no issue ID provided and no last touched issue")
			}
			args = []string{lastTouched}
		}
		reasons, updatedArgs, err := resolveCloseReasons(cmd, args)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		args = updatedArgs

		if err := validateCloseReasons(reasons); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}

		force, _ := cmd.Flags().GetBool("force")
		cascade, _ := cmd.Flags().GetBool("cascade")
		continueFlag, _ := cmd.Flags().GetBool("continue")
		noAuto, _ := cmd.Flags().GetBool("no-auto")
		suggestNext, _ := cmd.Flags().GetBool("suggest-next")

		claimNext, _ := cmd.Flags().GetBool("claim-next")

		session, _ := cmd.Flags().GetString("session")
		if session == "" {
			session, _ = ambientSession()
		}

		ctx := rootCtx

		// A8 (beads#4682): a single-id compare-and-swap close bypasses the
		// batch below entirely -- see close_if_revision.go for why
		// BatchCloseItem cannot carry this guard.
		ifRevision, err := parseIfRevisionFlag(cmd)
		if err != nil {
			return err
		}
		if err := requireSingleIfRevisionID(ifRevision, args); err != nil {
			return err
		}
		if ifRevision != nil {
			// The bypass below never looks at these post-close flags, so
			// honoring them would mean silently dropping what the caller asked
			// for. Refuse instead of guessing, the same way --continue and
			// --suggest-next already refuse a multi-id batch below.
			if continueFlag || suggestNext || claimNext || cascade {
				return HandleErrorRespectJSON("--if-revision does not support --continue, --suggest-next, --claim-next, or --cascade")
			}
			return runCloseDirectIfRevision(ctx, args[0], reasonForCloseIndex(reasons, 0), force, session, *ifRevision)
		}

		opsCtx, err := issueOpsContext(ctx)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}

		if continueFlag && len(args) > 1 {
			return HandleErrorRespectJSON("--continue only works when closing a single issue")
		}

		if suggestNext && len(args) > 1 {
			return HandleErrorRespectJSON("--suggest-next only works when closing a single issue")
		}

		results, cleanup, resolveErr := resolveCloseTargets(ctx, store, args)
		defer cleanup()
		if resolveErr != nil {
			return HandleErrorRespectJSON("%v", resolveErr)
		}
		resolvedIDs := make([]string, 0, len(results))
		for _, r := range results {
			resolvedIDs = append(resolvedIDs, r.ResolvedID)
		}

		// Track which stores were mutated so routed closes can commit before
		// cleanup closes the routed handle. Deduped by pointer.
		mutatedStores := map[storage.DoltStorage][]string{}

		// Pick a store for post-close work (--suggest-next, --continue, --claim-next).
		// All three flags are documented as single-issue paths; for the multi-id case
		// we use the first resolved ID's store, which matches the common case where
		// every ID routes to the same place.
		postCloseStore := store
		if len(results) > 0 && results[0].Store != nil {
			postCloseStore = results[0].Store
		}

		// --continue is a second operation after the close commits. Against a
		// server that cannot run it (no issues.advanceMolecule), or whose
		// handshake cannot be read, refuse BEFORE closing: refusing only at the
		// advance would leave the step closed and the next step unclaimed, the
		// half-done state --continue exists to avoid.
		if continueFlag {
			served, err := storage.ServesMoleculeAdvance(ctx, postCloseStore)
			if err != nil {
				return HandleErrorRespectJSON("--continue could not read whether the server serves issues.advanceMolecule: %v; nothing was closed", err)
			}
			if !served {
				return HandleErrorRespectJSON("--continue needs the server's issues.advanceMolecule operation, which this server does not advertise; nothing was closed (close without --continue, then claim the next step with bd update --claim)")
			}
		}

		// THE BATCH. The CLI's own close policy runs first and read-only, then
		// every id it passed goes to the BatchCloser role as one request per
		// store: one transaction, one Dolt commit over N ids, and an id the
		// batch refuses skipped while the survivors commit. --claim-next rides
		// inside that transaction, and the engine's own is_blocked guard runs
		// there too (GH#962), so there is no read-then-write TOCTOU window
		// between the check and the close.
		plan := closeDirectPreflight(results, resolvedIDs, reasons, force)

		// --cascade: discover each surviving argument's open descendants and
		// fold them into the batch, deepest first. The expansion is read-only
		// and the batch stays the only writer, so the engine's open-children
		// guard still decides every close inside its own transaction — the
		// cascade satisfies it by closing children first instead of waiving
		// it, which is why a blocked descendant without --force stops its
		// ancestors rather than orphaning them.
		var cascadeExp *cascadeExpansion
		if cascade {
			cascadeExp, err = expandCloseCascadeForResults(ctx, plan, force)
			if err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			plan.items = orderCloseCascade(plan.items, len(resolvedIDs), cascadeExp)
		}
		outcomeSlots := len(resolvedIDs) + cascadeExp.cascadeCount()
		outcomes, claimedNext := closeDirectRun(opsCtx, closeDirectBatches(plan.items), outcomeSlots,
			session, force, postCloseStore, closeClaimNextRequest(claimNext, continueFlag))

		// Report and follow up on every argument, in the order it was typed.
		closedIssues := []closedIssueJSON{}
		closedCount := 0
		alreadyClosed := 0
		var failures []closeIDFailure
		firstSettledID := ""
		// The roots noticeUnservedMoleculeAutoClose already named, so a batch
		// that closes several steps of one molecule names it once.
		unservedRoots := map[string]bool{}

		for i, id := range resolvedIDs {
			res := outcomes[i]
			if res == nil {
				// The CLI's own close policy refused this argument, so the
				// batch never saw it.
				fmt.Fprintln(os.Stderr, plan.refusals[i])
				failures = append(failures, closeIDFailure{ID: id, Error: plan.refusals[i]})
				continue
			}
			if res.Err != nil {
				if refusal, ok := closeServedNotAssigneeRefusal(results[i].Store, res.Err); ok {
					fmt.Fprintln(os.Stderr, refusal)
					failures = append(failures, closeIDFailure{ID: id, Error: refusal})
					continue
				}
				fmt.Fprintln(os.Stderr, closeDirectRefusal(id, res.Err))
				// The typed error, not the decorated display line: the --force
				// hint closeDirectRefusal appends is advice for a human reader,
				// and the id already has its own field.
				failures = append(failures, closeIDFailure{ID: id, Error: closeDirectTypedRefusal(res.Err)})
				continue
			}

			// Open children only survive to here when --force waived the
			// engine's refusal. Say so, so orphaned children are never silent.
			// The ID is the store's, printed ahead of --continue's hint, so it
			// is named as the lines around that hint name it.
			if res.OpenChildren > 0 {
				fmt.Fprintf(os.Stderr, "warning: closing %s with %d open child issue(s) still active\n", printedIssueID(id), res.OpenChildren)
			}

			activeStore := results[i].Store
			reason := reasonForCloseIndex(reasons, i)
			// Pre-close snapshot, for the audit entry's old status and the
			// success line's title.
			issue := results[i].Issue

			if !res.Changed {
				// Already closed: an idempotent no-op on the step's stored state. The
				// old CloseIssue path also returned nil here and still reported the
				// (already-closed) issue, so keep OUTPUT parity via the shared display
				// block below — the issue stays in --json output and the text report
				// exactly as before. Suppress the step's own real-state-change side
				// effects (the audit entry, so no spurious closed→closed; the
				// closedCount bump; step-level pending-commit tracking, since the step
				// write itself is a no-op), but still count the command as a successful
				// close for its retry-safe post-close contracts (last-touched,
				// --continue, --suggest-next, --claim-next) via alreadyClosed below.
				// Exit stays 0.
				alreadyClosed++

				// The molecule auto-close is state-derived, so the library
				// replays it on an already-closed re-close too (healing a root a
				// crash left open); reportMoleculeAutoClose below covers both arms.
			} else {
				mutatedStores[activeStore] = append(mutatedStores[activeStore], id)

				// Audit log the close (survives Dolt GC flatten)
				oldStatus := "open"
				if issue != nil {
					oldStatus = string(issue.Status)
				}
				audit.LogFieldChange(id, "status", oldStatus, "closed", currentActor(), reason)

				closedCount++
			}

			// The molecule root this close completed, closed by the library in
			// the batch's own transaction. Register its store so the
			// pending-commit sweep persists it even when the step itself was
			// an already-closed no-op.
			if molID := reportMoleculeAutoClose(res.AutoClosedMolecule, res.MoleculeAutoCloseRefusal); molID != "" {
				mutatedStores[activeStore] = append(mutatedStores[activeStore], molID)
			}
			noticeUnservedMoleculeAutoClose(ctx, activeStore, id, unservedRoots)

			// First id this command settled as closed — a real close or an
			// already-closed no-op both "touch" it. Drives the retry-safe last-touched
			// contract below so a re-close still points default-target commands at it.
			if firstSettledID == "" {
				firstSettledID = id
			}

			// The operation's own post-state snapshot is what gets reported. A
			// real close and an idempotent no-op both report the closed issue
			// here, matching the historical output shape. Dependency records are
			// dropped from it because `bd close` has never printed them: the
			// re-read this replaced did not hydrate them either.
			closedIssue := res.Issue
			if closedIssue != nil {
				closedIssue.Dependencies = nil
			}

			if jsonOutput {
				if closedIssue != nil {
					closedIssues = append(closedIssues, newClosedIssueJSON(closedIssue, res.AutoClosedMolecule, res.MoleculeAutoCloseRefusal))
				}
			} else {
				debug.PrintNormal("%s Closed %s: %s\n", ui.RenderPass("✓"), printedFeedbackID(id, issueTitleOrEmpty(issue)), reason)
			}
		}

		// --cascade: report the descendants the expansion refused up front,
		// then the ones the batch settled, in discovery order — the order
		// their outcomes are slotted in. Every contract the typed loop runs
		// — audit, molecule auto-close, store registration for the commit
		// sweep — runs here too, because a cascade-closed step completes a
		// molecule the same way a typed one does. Only last-touched stays
		// with the typed ids: the command's target is what the user named,
		// not what the cascade pulled in.
		if cascadeExp != nil {
			for _, r := range cascadeExp.refusals {
				fmt.Fprintln(os.Stderr, r.refusal)
				failures = append(failures, closeIDFailure{ID: r.id, Error: r.refusal})
			}
			for j, ci := range cascadeExp.items {
				res := outcomes[len(resolvedIDs)+j]
				if res == nil {
					continue // never: every item slot gets an outcome
				}
				if res.Err != nil {
					fmt.Fprintln(os.Stderr, closeDirectRefusal(ci.id, res.Err))
					failures = append(failures, closeIDFailure{ID: ci.id, Error: closeDirectTypedRefusal(res.Err)})
					continue
				}

				if res.OpenChildren > 0 {
					fmt.Fprintf(os.Stderr, "warning: closing %s with %d open child issue(s) still active\n", ci.id, res.OpenChildren)
				}

				activeStore := ci.store
				if activeStore == nil {
					activeStore = postCloseStore
				}

				if !res.Changed {
					// Same already-closed no-op contract as the typed loop:
					// suppress the real-close side effects, keep the
					// retry-safe ones.
					alreadyClosed++
				} else {
					mutatedStores[activeStore] = append(mutatedStores[activeStore], ci.id)

					oldStatus := "open"
					if ci.issue != nil {
						oldStatus = string(ci.issue.Status)
					}
					audit.LogFieldChange(ci.id, "status", oldStatus, "closed", currentActor(), ci.reason)
					closedCount++
				}

				// The molecule root this cascade-closed step completed, closed
				// by the library in the batch's own transaction — same as the
				// typed loop's outcome-carried report.
				if molID := reportMoleculeAutoClose(res.AutoClosedMolecule, res.MoleculeAutoCloseRefusal); molID != "" {
					mutatedStores[activeStore] = append(mutatedStores[activeStore], molID)
				}
				noticeUnservedMoleculeAutoClose(ctx, activeStore, ci.id, unservedRoots)

				closedIssue := res.Issue
				if closedIssue != nil {
					closedIssue.Dependencies = nil
				}
				if jsonOutput {
					if closedIssue != nil {
						closedIssues = append(closedIssues, newClosedIssueJSON(closedIssue, res.AutoClosedMolecule, res.MoleculeAutoCloseRefusal))
					}
				} else {
					debug.PrintNormal("%s Closed %s: %s\n", ui.RenderPass("✓"), formatFeedbackID(ci.id, issueTitleOrEmpty(ci.issue)), ci.reason)
				}
			}
		}

		// A close command "succeeds" for its user-facing, retry-safe contracts when it
		// settled the target as closed — whether it performed the real state change
		// (closedCount) or confirmed an already-closed idempotent no-op
		// (alreadyClosed). last-touched, --continue, --suggest-next, and --claim-next
		// all re-derive their result from current state, so they must replay on an
		// already-closed retry; `bd close --continue` in particular is a workflow-
		// advancement trigger a crash/retry has to be able to re-drive. The real
		// close-mutation side effects (audit, event, molecule auto-close) stay
		// suppressed for an already-closed no-op via the `else` branch above; the
		// pending-commit sweep is gated on mutatedStores, which a post-close claim
		// also populates.
		closedForCommand := closedCount > 0 || alreadyClosed > 0

		// Record the closed issue as last-touched so `bd close` honors its own
		// documented contract (the "last touched issue ... from create, update,
		// show, or close" behavior) and downstream write-marker consumers see the
		// close (GH#3965). Mirrors bd update's firstUpdatedID pattern. A later
		// --claim-next overwrites this with the claimed issue (the newer touch).
		if closedForCommand {
			SetLastTouchedID(firstSettledID)
		}

		if suggestNext && len(resolvedIDs) == 1 && closedForCommand {
			unblocked, err := postCloseStore.GetNewlyUnblockedByClose(ctx, resolvedIDs[0])
			if err == nil && len(unblocked) > 0 {
				if jsonOutput {
					return outputJSON(map[string]interface{}{
						"closed":    closedIssues,
						"unblocked": unblocked,
					})
				}
				printNewlyUnblocked(unblocked)
			}
		}

		if continueFlag && len(resolvedIDs) == 1 && closedForCommand {
			autoClaim := !noAuto
			result, err := advanceMoleculeDirect(ctx, postCloseStore, resolvedIDs[0], autoClaim)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Warning: could not advance to next step: %v\n", err)
			} else if result != nil {
				// Mirror --claim-next: when the molecule advance auto-claims the
				// next step, update .beads/last-touched so subsequent default-
				// target commands (e.g. bare `bd update`, `bd close`) target
				// it. Without this, last-touched stays pointed at the just-
				// closed step. See gastownhall/beads#3769.
				if result.AutoAdvanced && result.NextStep != nil {
					SetLastTouchedID(result.NextStep.ID)
					// The auto-claim mutated postCloseStore's working set. Register it
					// so the pending-commit sweep below persists the advance — parity
					// with --claim-next, and required when the close itself was an
					// already-closed no-op (closedCount==0 wouldn't otherwise commit).
					// Same-pointer key dedupes with the closed store on a real close.
					mutatedStores[postCloseStore] = append(mutatedStores[postCloseStore], result.NextStep.ID)
				}
				if jsonOutput {
					return outputJSON(map[string]interface{}{
						"closed":   closedIssues,
						"continue": result,
					})
				}
				PrintContinueResult(result)
			}
		}

		// Report --claim-next. The claim itself already happened, inside the
		// batch's own transaction and only when something landed, so what is
		// left here is the report and the last-touched hand-off. Register the
		// claimed store anyway: the batch committed the claim, but the sweep
		// below still has to name it if a molecule auto-close made the store
		// dirty again.
		//
		// A batch that also REFUSED an id still reports its claim here, and
		// that is deliberate (#6648). The claim landed inside the batch's
		// transaction alongside the survivors and a sibling's refusal does not
		// roll it back, so suppressing the report would not un-claim anything —
		// it would only leave an issue assigned to this actor with nothing on
		// stdout or stderr saying so. The claim is announced here and named
		// again in reportCloseFailures' summary, so a caller that exits on the
		// nonzero status can still see what it owns. Retrying the same command
		// does not stack claims: the survivor is already closed the second time
		// round, nothing lands, and an empty batch earns no claim.
		var claimedNextIssue *types.Issue
		if claimNext && closedForCommand && !continueFlag {
			if claimedNext != nil {
				claimedNextIssue = claimedNext.Issue
				mutatedStores[postCloseStore] = append(mutatedStores[postCloseStore], claimedNextIssue.ID)
				// After the close rows above; the claim returns no pre-image,
				// so the sidecar records its post-state (GH#6146).
				audit.LogClaimed(claimedNextIssue.ID, currentActor(), string(claimedNextIssue.Status), claimedNextIssue.Assignee)
				if !jsonOutput {
					debug.PrintNormal("%s Auto-claimed next ready issue: %s (P%d)\n", ui.RenderPass("✓"), formatFeedbackID(claimedNextIssue.ID, claimedNextIssue.Title), claimedNextIssue.Priority)
				}
				SetLastTouchedID(claimedNextIssue.ID)
			} else if !jsonOutput {
				debug.PrintNormal("\n%s No ready issues available to claim.\n", ui.RenderWarn("✨"))
			}
		}

		if jsonOutput && len(closedIssues) > 0 {
			if claimedNextIssue != nil {
				if err := outputJSON(map[string]interface{}{
					"closed":  closedIssues,
					"claimed": claimedNextIssue,
				}); err != nil {
					return err
				}
			} else {
				if err := outputJSON(closedIssues); err != nil {
					return err
				}
			}
		}

		// Commit whenever a store was actually mutated — a real close, an auto-claimed
		// --continue advance, or a --claim-next claim. Gating on mutatedStores rather
		// than closedCount matters for an already-closed re-close that still advanced
		// or claimed via a retry-safe post-close flag: the mutation lives in the
		// working set and must be persisted, not left for a later write to sweep. For
		// existing paths this is equivalent to closedCount>0 (only real closes and
		// post-close claims populate mutatedStores). Commit is a no-op if there is
		// genuinely nothing pending.
		if len(mutatedStores) > 0 {
			for s, ids := range mutatedStores {
				if s == nil {
					continue
				}
				if err := commitPendingIfEmbedded(ctx, s, currentActor(), doltAutoCommitParams{
					Command:  "close",
					IssueIDs: ids,
				}); err != nil {
					return HandleErrorRespectJSON("failed to commit: %v", err)
				}
			}
		}

		totalAttempted := len(resolvedIDs) + cascadeExp.cascadeCount()
		if len(failures) > 0 {
			return reportCloseFailures(failures, totalAttempted, closeClaimedID(claimedNextIssue), jsonOutput)
		}
		if totalAttempted > 0 && closedCount == 0 && alreadyClosed == 0 {
			return SilentExit()
		}
		return nil
	},
}

// closeIDFailure records one issue id a batch close refused, and why. It
// mirrors updateIDFailure (update.go) on purpose: `bd close` and `bd update`
// are the two write verbs that take a list of ids, so a caller that learned to
// read one partial-failure report should not have to learn a second shape.
type closeIDFailure struct {
	ID    string `json:"id"`
	Error string `json:"error"`
}

// closeClaimedID names the issue --claim-next claimed on this run, or "" when
// the run claimed nothing.
func closeClaimedID(claimed *types.Issue) string {
	if claimed == nil {
		return ""
	}
	return claimed.ID
}

// reportCloseFailures emits the partial-failure summary both close routes end
// on and returns the nonzero exit that #6648 added. Every refusal has already
// been printed inline, in the order the ids were typed; this is the summary
// that says how much of the batch was left open.
//
// Both routes report through here so the wording and the JSON shape are stated
// once instead of hand-rolled per route. Each route still passes its own
// denominator, because only it knows what it attempted — the direct route
// counts resolved ids, the proxied one counts arguments.
//
// The text summary is suppressed for a single-id batch deliberately: one
// inline refusal is already unambiguous about which id failed, and suppressing
// it keeps single-id stderr byte-identical to what it was before close learned
// to fail a partial batch.
//
// In --json mode the summary is one compact JSON line on stderr — the shape
// reportUpdateFailures established — so a consumer that sees exit 1 can read
// WHICH ids failed instead of scraping English prose, while stdout keeps the
// plain closed-issues array a successful close emits. It is emitted for a
// single id too, as reportUpdateFailures' is: a consumer closing one id at a
// time needs a parseable reason as much as one closing a batch. claimedNextID
// names the issue --claim-next claimed on this run, if any: that claim is
// committed inside the batch's own transaction and a sibling's refusal does
// not roll it back, so the report names it rather than pretending it did not
// happen.
func reportCloseFailures(failures []closeIDFailure, total int, claimedNextID string, jsonOut bool) error {
	msg := fmt.Sprintf("%d of %d issues failed to close", len(failures), total)

	if !jsonOut {
		if total <= 1 {
			return SilentExit()
		}
		fmt.Fprintf(os.Stderr, "Error: %s\n", msg)
		if claimedNextID != "" {
			fmt.Fprintf(os.Stderr, "Note: --claim-next already claimed %s; it stays assigned to you.\n", claimedNextID)
		}
		return SilentExit()
	}

	inner := map[string]interface{}{
		"error":  msg,
		"failed": failures,
	}
	if claimedNextID != "" {
		inner["claimed"] = claimedNextID
	}
	var payload interface{}
	if jsonEnvelopeEnabled() {
		payload = map[string]interface{}{
			"schema_version": JSONSchemaVersion,
			"data":           inner,
		}
	} else {
		inner["schema_version"] = JSONSchemaVersion
		payload = inner
	}
	data, err := json.Marshal(payload)
	if err != nil {
		// Marshaling flat strings cannot realistically fail; fall back to the
		// text summary rather than exiting with nothing said at all.
		fmt.Fprintf(os.Stderr, "Error: %s\n", msg)
	} else {
		fmt.Fprintln(os.Stderr, string(data))
	}
	return SilentExit()
}

func init() {
	registerCloseReasonFlag(closeCmd)
	closeCmd.Flags().String("resolution", "", "Alias for --reason (Jira CLI convention)")
	_ = closeCmd.Flags().MarkHidden("resolution") // Hidden alias for agent/CLI ergonomics
	closeCmd.Flags().StringP("message", "m", "", "Alias for --reason (git commit convention)")
	_ = closeCmd.Flags().MarkHidden("message") // Hidden alias for agent/CLI ergonomics
	closeCmd.Flags().String("comment", "", "Alias for --reason")
	_ = closeCmd.Flags().MarkHidden("comment") // Hidden alias for agent/CLI ergonomics
	closeCmd.Flags().String("reason-file", "", "Read close reason from file (use - for stdin)")
	closeCmd.Flags().BoolP("force", "f", false, "Force close pinned issues or unsatisfied gates")
	closeCmd.Flags().Bool("cascade", false, "Also close all open descendants, recursively (children close first; a blocked, pinned, or gate-held descendant prunes its subtree unless --force)")
	closeCmd.Flags().Bool("continue", false, "Auto-advance to next step in molecule")
	closeCmd.Flags().Bool("no-auto", false, "With --continue, show next step but don't claim it")
	closeCmd.Flags().Bool("suggest-next", false, "Show newly unblocked issues after closing")
	closeCmd.Flags().Bool("claim-next", false, "Automatically claim the next highest priority available issue")
	closeCmd.Flags().String("session", "", "Claude Code session ID (or set CLAUDE_SESSION_ID or CLAUDE_CODE_SESSION_ID env var)")
	// A8 (beads#4682): bypasses the N-id batch above for a single guarded close.
	closeCmd.Flags().String("if-revision", "", ifRevisionFlagHelp)
	closeCmd.ValidArgsFunction = issueIDCompletion
	rootCmd.AddCommand(closeCmd)
}

type closeReasonFlagValue struct {
	values []string
}

func registerCloseReasonFlag(cmd *cobra.Command) {
	cmd.Flags().VarP(&closeReasonFlagValue{}, "reason", "r", "Reason for closing")
}

func (v *closeReasonFlagValue) Set(s string) error {
	v.values = append(v.values, s)
	return nil
}

func (v *closeReasonFlagValue) String() string {
	if len(v.values) == 0 {
		return ""
	}
	return v.values[len(v.values)-1]
}

func (v *closeReasonFlagValue) Type() string {
	return "string"
}

func (v *closeReasonFlagValue) Values() []string {
	out := make([]string, len(v.values))
	copy(out, v.values)
	return out
}

func resolveCloseReasons(cmd *cobra.Command, args []string) ([]string, []string, error) {
	reasons, err := collectCloseReasonFlags(cmd)
	if err != nil {
		return nil, args, err
	}

	if fileReason, ok, err := resolveReasonFile(cmd, len(reasons) > 0); err != nil {
		return nil, args, err
	} else if ok {
		reasons = []string{fileReason}
	}

	// Desire-path: "bd done <id> <message>" treats last positional arg as reason
	// when no reason flag was explicitly provided (hq-pe8ce)
	if len(reasons) == 0 && cmd.CalledAs() == "done" && len(args) >= 2 {
		reasons = []string{args[len(args)-1]}
		args = args[:len(args)-1]
	}

	if len(reasons) == 0 {
		reasons = []string{"Closed"}
	}
	if len(reasons) > 1 && len(reasons) != len(args) {
		return nil, args, fmt.Errorf("got %d close reasons for %d issue IDs; provide exactly one shared reason or one reason per issue", len(reasons), len(args))
	}
	return reasons, args, nil
}

func collectCloseReasonFlags(cmd *cobra.Command) ([]string, error) {
	if flag := cmd.Flags().Lookup("reason"); flag != nil {
		if v, ok := flag.Value.(interface{ Values() []string }); ok {
			if reasons := nonEmptyCloseReasons(v.Values()); len(reasons) > 0 {
				return reasons, nil
			}
		}
	}

	for _, name := range []string{"resolution", "message", "comment"} {
		reason, err := cmd.Flags().GetString(name)
		if err != nil {
			return nil, err
		}
		if reason != "" {
			return []string{reason}, nil
		}
	}
	return nil, nil
}

func nonEmptyCloseReasons(reasons []string) []string {
	out := make([]string, 0, len(reasons))
	for _, reason := range reasons {
		if reason != "" {
			out = append(out, reason)
		}
	}
	return out
}

func reasonForCloseIndex(reasons []string, i int) string {
	if len(reasons) == 1 {
		return reasons[0]
	}
	return reasons[i]
}

// closeClaimNextRequest is --claim-next as the batch expresses it. BOTH of
// `bd close`'s routes build it here, so the claim asks one question no matter
// which door it came through.
//
// The role runs it inside the closes' transaction and only when at least one
// item landed, which is the rule each route used to enforce by hand; --continue
// still wins, because the two flags have always been mutually exclusive here.
//
// It asks for priority order and no limit. The old two-step read the single top
// ready row and warned if that one row happened to be taken; the role's claim
// walks the ready order and takes the first row it can win, so a race with
// another agent now claims the next candidate instead of claiming nothing.
func closeClaimNextRequest(claimNext, continueOn bool) *issueops.ReadyRequest {
	if !claimNext || continueOn {
		return nil
	}
	return &issueops.ReadyRequest{Sort: string(types.SortPolicyPriority)}
}

func validateCloseReasons(reasons []string) error {
	closeValidation := config.GetString("validation.on-close")
	if closeValidation != "error" && closeValidation != "warn" {
		return nil
	}

	for _, reason := range reasons {
		if err := validation.ValidateCloseReason(reason); err != nil {
			if closeValidation == "error" {
				return err
			}
			// warn mode: print warning but proceed
			fmt.Fprintf(os.Stderr, "%s %v\n", ui.RenderWarn("⚠"), err)
		}
	}
	return nil
}

// isMachineCheckableGate returns true if the issue is a gate with a machine-checkable await type.
func isMachineCheckableGate(issue *types.Issue) bool {
	if issue == nil || issue.IssueType != "gate" {
		return false
	}
	switch {
	case strings.HasPrefix(issue.AwaitType, "gh:pr"):
		return true
	case strings.HasPrefix(issue.AwaitType, "gh:run"):
		return true
	case issue.AwaitType == "timer":
		return true
	case issue.AwaitType == "bead":
		return true
	default:
		return false
	}
}

// checkGateSatisfaction checks whether a gate issue's condition is satisfied.
// gateStore is the store that owns the gate (nil on the proxied-server route);
// see closeBeadGateGetter.
// Returns nil if the gate is satisfied (or not a machine-checkable gate), or an error describing why it cannot be closed.
func checkGateSatisfaction(issue *types.Issue, gateStore storage.DoltStorage) error {
	if !isMachineCheckableGate(issue) {
		return nil
	}

	var resolved bool
	var escalated bool
	var reason string
	var err error

	switch {
	case strings.HasPrefix(issue.AwaitType, "gh:run"):
		resolved, escalated, reason, err = checkGHRun(issue, func(gateID, runID string) error { return updateGateAwaitIDFunc(nil, gateID, runID) })
	case strings.HasPrefix(issue.AwaitType, "gh:pr"):
		resolved, escalated, reason, err = checkGHPR(issue)
	case issue.AwaitType == "timer":
		resolved, escalated, reason, err = checkTimer(issue, time.Now())
	case issue.AwaitType == "bead":
		// bd gate check's rule, without recording a sighting: a missing
		// bead no check ever saw does not satisfy the gate.
		resolved, reason, err = evaluateBeadGate(rootCtx, issue, closeBeadGateGetter(gateStore), nil)
		if err != nil {
			// Unlike the gh:* and timer arms above, a bead gate whose store
			// cannot be read stays closed: the close would need that same
			// store, and "could not read" must not pass as "satisfied".
			return fmt.Errorf("gate condition not satisfied: could not check bead gate: %v (use --force to override)", err)
		}
		if resolved {
			return nil
		}
		return fmt.Errorf("gate condition not satisfied: %s (use --force to override)", remedy.PrintedText(reason))
	}

	if err != nil {
		// If we can't check the condition, allow close with a warning
		fmt.Fprintf(os.Stderr, "Warning: could not evaluate gate condition: %s\n", remedy.PrintedMessage(err))
		return nil
	}

	if resolved {
		return nil
	}

	if escalated {
		return fmt.Errorf("gate condition not satisfied: %s (use --force to override)", remedy.PrintedText(reason))
	}

	return fmt.Errorf("gate condition not satisfied: %s (use --force to override)", remedy.PrintedText(reason))
}

// closeBeadGateGetter picks the bead-gate lookup the current route can serve.
// The direct and embedded routes look the awaited bead up from gateStore, the
// store that owns the gate, as bd gate check in that rig would: for a gate
// reached through a route, the launcher's store can report an open bead as
// missing. The proxied-server route never opens a local store, so it reads
// through the same fresh-read getter bd gate check uses there (#5861).
func closeBeadGateGetter(gateStore storage.DoltStorage) issueGetter {
	if usesProxiedServer() {
		return proxiedFreshReadGetter{}
	}
	return routedBeadGateGetter{localStore: gateStore}
}

// reportMoleculeAutoClose presents what the library's molecule auto-close did
// for one close (issueops.CloseRequest.AutoCloseMolecule): the root it closed,
// or why a completed root stayed open. It returns the closed root's id, or "".
func reportMoleculeAutoClose(root *types.Issue, refusal string) string {
	if refusal != "" {
		warnMoleculeAutoCloseRefusal(refusal)
	}
	if root == nil {
		return ""
	}
	if !jsonOutput {
		debug.PrintNormal("%s Auto-closed completed molecule %s\n", ui.RenderPass("✓"), printedFeedbackID(root.ID, root.Title))
	}
	return root.ID
}

// warnMoleculeAutoCloseRefusal warns, on both routes, that a completed
// molecule's root refused its auto-close. The refusal is the sentence the
// refusing guard wrote (issueops.RefusedMoleculeAutoClose). It names the
// root, and for a blocked root its blockers, as the store holds them, and
// bd close --continue prints its hint after it. So the sentence is spelled
// by remedy.PrintedValue: a carriage return, terminal escape or line feed in
// an ID cannot redraw or split the hint, and an ordinary refusal prints as
// before. A $(...) in an ID is still printed as it is, because the close
// result carries only the sentence, not the IDs it names, so they cannot be
// spelled one by one as printedIssueID spells an ID.
func warnMoleculeAutoCloseRefusal(refusal string) {
	fmt.Fprintf(os.Stderr, "Warning: could not auto-close completed molecule: %s\n", remedy.PrintedValue(refusal)) //nolint:gosec // G705: stderr, not a browser context
}

// printNewlyUnblocked prints bd close --suggest-next's list of the issues the
// close unblocked, on both routes. The --continue hint follows it, so each
// issue is named by printedFeedbackID.
func printNewlyUnblocked(unblocked []*types.Issue) {
	fmt.Printf("\nNewly unblocked:\n")
	for _, issue := range unblocked {
		fmt.Printf("  • %s (P%d)\n", printedFeedbackID(issue.ID, issue.Title), issue.Priority)
	}
}

// closedIssueJSON is one entry of `bd close --json`'s list of closed issues:
// the closed issue's own members, and beside them what its close did to the
// molecule it completed (issueops.CloseResult.AutoClosedMolecule and
// MoleculeAutoCloseRefusal, under the HTTP API's BatchCloseOutcome names).
// Beside, not around: every entry still decodes as the issue it always was,
// and both members are absent unless the close completed a molecule. A batch
// reports each root once, on the first entry under it.
type closedIssueJSON struct {
	*types.Issue
	AutoClosedMolecule       *types.Issue `json:"auto_closed_molecule,omitempty"`
	MoleculeAutoCloseRefusal string       `json:"molecule_auto_close_refusal,omitempty"`
}

// newClosedIssueJSON is closed's entry. The auto-closed root drops its
// dependency records, as the closed issue does: `bd close` never prints them.
func newClosedIssueJSON(closed, autoClosedMolecule *types.Issue, refusal string) closedIssueJSON {
	if autoClosedMolecule != nil {
		autoClosedMolecule.Dependencies = nil
	}
	return closedIssueJSON{Issue: closed, AutoClosedMolecule: autoClosedMolecule, MoleculeAutoCloseRefusal: refusal}
}

// noticeUnservedMoleculeAutoClose names, on stderr, the molecule a close left
// complete but could not ask to auto-close. Against a server that does not
// advertise issues.close.autoCloseMolecule (an older bd serve, or one whose
// orchestrator owns the molecule lifecycle) the close goes out without the
// request (storage.ServesMoleculeAutoClose), so a close after which
// issueops.CompletedMolecule answers a root must say so: the root's auto-close
// is that server's to run, never silently skipped. A step under an ordinary
// epic, under a molecule with a step still open, or under a root already
// closed prints nothing. An already-closed step whose molecule is complete
// with its root open names the root again, as the served route replays its
// auto-close. noted, when not nil, holds the roots this command already
// named, so a batch names each once. A store that serves the auto-close prints
// nothing.
func noticeUnservedMoleculeAutoClose(ctx context.Context, s storage.DoltStorage, stepID string, noted map[string]bool) {
	if s == nil || storage.ServesMoleculeAutoClose(ctx, s) {
		return
	}
	const token = "issues.close.autoCloseMolecule"
	reader, err := issueops.NewMoleculeReader(s)
	var root *types.Issue
	if err == nil {
		root, err = issueops.CompletedMolecule(ctx, reader, stepID)
	}
	if err != nil {
		// The read error can name the store's root ID (issueops wraps it into
		// "reading the steps of <root>"), so it is spelled by
		// remedy.PrintedError like any error that repeats a value.
		fmt.Fprintf(os.Stderr, "note: %s was closed without its molecule auto-close (the server does not advertise %s), and its molecule could not be read: %v\n", printedIssueID(stepID), token, remedy.PrintedError(err))
		return
	}
	if root == nil || noted[root.ID] {
		return
	}
	if noted != nil {
		noted[root.ID] = true
	}
	// The step and root IDs are the store's: the root goes into the bd close
	// command as one shell word, or as a placeholder named escaped after it
	// (remedy.CommandArg), and both are named as printedIssueID spells them.
	rootArg, note := remedy.CommandArg(runtime.GOOS, root.ID, "<molecule-id>")
	fmt.Fprintf(os.Stderr, "note: closing %s completed molecule %s, which this close did not auto-close: the server does not advertise %s, so the molecule's auto-close is the server's to run (bd close %s closes it)%s\n", printedIssueID(stepID), printedIssueID(root.ID), token, rootArg, note)
}

// advanceMoleculeDirect runs `bd close --continue` on the direct route through
// the store's MoleculeStepper role.
func advanceMoleculeDirect(ctx context.Context, s storage.DoltStorage, closedStepID string, autoClaim bool) (*ContinueResult, error) {
	roles, err := directMoleculeRoles(s)
	if err != nil {
		return nil, err
	}
	return advanceMolecule(ctx, roles, closedStepID, autoClaim)
}

// resolveReasonFile resolves the --reason-file flag for `bd close`.
// Returns (content, true, nil) when --reason-file was set and read successfully.
// Returns (_, false, nil) when --reason-file was not set.
// Returns an error on conflict with an existing reason, file read failure, or empty content.
// Mirrors the --body-file pattern from `bd create` so agents can pass structured close
// templates without shell-escaping hell.
func resolveReasonFile(cmd *cobra.Command, hasExistingReason bool) (string, bool, error) {
	if !cmd.Flags().Changed("reason-file") {
		return "", false, nil
	}
	if hasExistingReason {
		return "", false, fmt.Errorf("cannot specify both --reason-file and --reason/--resolution/--message/--comment")
	}
	path, _ := cmd.Flags().GetString("reason-file")
	content, err := readBodyFile(path)
	if err != nil {
		return "", false, fmt.Errorf("reading reason file %q: %w", path, err)
	}
	if strings.TrimSpace(content) == "" {
		return "", false, fmt.Errorf("--reason-file %q is empty; close reason is required", path)
	}
	return content, true, nil
}

// resolveCloseTargets resolves a batch of partial issue IDs for `bd close`,
// preserving input order. For each ID it tries the local store first, then
// explicit prefix routing via routes.jsonl, then a shared auto-routed store.
// This matches resolveAndGetIssueForMutation's routing precedence and write
// intent, and like it returns a routing failure (an unreadable routes.jsonl, a
// routed store that fails to open) as itself rather than as a not-found.
//
// The auto-routed handle is shared across the batch so bulk close does
// not repeatedly open the same planning store and every result has a clear store
// owner for subsequent close-time checks and writes.
//
// Each returned RoutedResult.Store points to whichever store actually owns the
// issue. The caller invokes cleanup() once when done; per-result Close() is a
// no-op for routed-via-shared-handle entries because they don't own the handle.
func resolveCloseTargets(ctx context.Context, localStore storage.DoltStorage, ids []string) ([]*RoutedResult, func(), error) {
	results := make([]*RoutedResult, 0, len(ids))
	shared := &closeAutoRoute{localStore: localStore}
	cleanup := func() {
		for _, r := range results {
			r.Close()
		}
		shared.Close()
	}
	for _, id := range ids {
		r, err := resolveCloseTarget(ctx, localStore, shared, id)
		if err != nil {
			cleanup()
			return nil, func() {}, err
		}
		results = append(results, r)
	}
	return results, cleanup, nil
}

// resolveCloseTarget resolves one ID of a bd close batch: the local store,
// then a prefix route, then the batch's shared auto-routed store.
func resolveCloseTarget(ctx context.Context, localStore storage.DoltStorage, shared *closeAutoRoute, id string) (*RoutedResult, error) {
	// Local first.
	r, err := resolveAndGetFromStore(ctx, localStore, id, false)
	if err == nil {
		return r, nil
	}
	if !isNotFoundErr(err) {
		return nil, fmt.Errorf("resolving ID %s: %w", id, err)
	}
	// The first routed tier that refuses the id answers instead of the
	// not-found below (isRoutedResolutionRefusal). The refusal is checked
	// before isRoutingFailure, which it would also satisfy, so the shared
	// auto-routed store still gets its chance.
	var refusal error
	// Write-intent: a prefix-routed target opens writable so the close
	// commits on the target head (#4141).
	r, err = resolveViaPrefixRoutingWithAccess(ctx, id, true, false)
	if err == nil {
		return r, nil
	}
	if isRoutedResolutionRefusal(err) {
		refusal = err
	} else if isRoutingFailure(err) {
		return nil, fmt.Errorf("resolving ID %s: %w", id, err)
	}
	r, err = shared.resolve(ctx, id)
	if err == nil {
		return r, nil
	}
	if refusal != nil {
		return nil, fmt.Errorf("resolving ID %s: %w", id, refusal)
	}
	if isRoutingFailure(err) {
		return nil, fmt.Errorf("resolving ID %s: %w", id, err)
	}
	return nil, fmt.Errorf("resolving ID %s: no issue found matching %q", id, id)
}

// closeAutoRoute is the auto-routed store a bd close batch shares. It opens on
// first use and is closed once, by the batch's cleanup.
type closeAutoRoute struct {
	localStore storage.DoltStorage
	store      storage.DoltStorage
	err        error
	tried      bool
}

// resolve looks id up in the shared auto-routed store, opening it on the first
// call with write intent, as resolveAndGetIssueForMutation does: the target
// opens writable, whichever rule selected it, so the close commits where the
// issue lives. The outcome of that open, failure included, holds for the rest
// of the batch.
func (a *closeAutoRoute) resolve(ctx context.Context, id string) (*RoutedResult, error) {
	if !a.tried {
		a.tried = true
		rs, routed, _, err := openAutoRoutedStore(ctx, a.localStore, true)
		switch {
		case err != nil:
			a.err = err
		case !routed:
			a.err = fmt.Errorf("%w: no auto-routed store available", errRoutingUnavailable)
		default:
			a.store = rs
		}
	}
	if a.err != nil {
		return nil, a.err
	}
	// Per-id RoutedResult does not own the shared handle; Close does.
	return resolveAndGetFromStore(ctx, a.store, id, true)
}

// Close closes the shared auto-routed store, if one was opened.
func (a *closeAutoRoute) Close() {
	if a.store != nil {
		_ = a.store.Close()
		a.store = nil
	}
}
