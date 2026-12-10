package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/formula"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/utils"
)

func runWispCreateProxiedServer(ctx context.Context, in wispCreateInput) error {
	if uowProvider == nil {
		return HandleError("proxied-server UOW provider not initialized")
	}
	// Explicit commit point, like the `transact` in cloneSubgraph the direct
	// route reaches through spawnMoleculeWithOptions (GH#4995). The wisp tables
	// are dolt_ignored, so the commit this preserves is whatever tracked rows
	// the spawn touches — the class membership is what matters here, not the
	// size of the commit.
	ctx = explicitCommitPointContext(ctx)

	vars, err := parseVarFlags(in.varFlags)
	if err != nil {
		return HandleError("%v", err)
	}

	var formulaSubgraph *TemplateSubgraph
	var formulaProtoID string
	if sg, err := resolveAndCookFormulaWithVars(in.protoArg, nil, vars); err == nil {
		formulaSubgraph = sg
		formulaProtoID = sg.Root.ID
	} else if errors.Is(err, formula.ErrVarValidation) || errors.Is(err, formula.ErrValidation) {
		// in.protoArg IS a formula; either the formula itself does not
		// validate, or the --var values it was given fail enum/pattern/
		// required-empty constraints. Report that directly
		// instead of falling through to the proto-ID lookup below, which
		// would otherwise mask this as "not found as formula or proto".
		return HandleError("%v", err)
	}

	if formulaSubgraph == nil {
		uw, err := proxiedOpenReadUOW(ctx)
		if err != nil {
			return err
		}
		r := uowMolReader{uw: uw}
		protoID, err := utils.ResolvePartialID(ctx, r, in.protoArg)
		if err != nil {
			uw.Close(ctx)
			return HandleErrorWithHint(fmt.Sprintf("'%s' not found as formula or proto", in.protoArg), "run 'bd formula list' to see available formulas")
		}
		protoIssue, err := r.GetIssue(ctx, protoID)
		if err != nil {
			uw.Close(ctx)
			return HandleError("loading proto %s: %v", protoID, err)
		}
		if !isProtoIssue(protoIssue) {
			uw.Close(ctx)
			return HandleError("%s is not a proto (missing '%s' label)", protoID, MoleculeLabel)
		}
		sg, err := loadTemplateSubgraph(ctx, r, protoID)
		uw.Close(ctx)
		if err != nil {
			return HandleError("loading proto: %v", err)
		}
		formulaSubgraph = sg
		formulaProtoID = protoID
	}

	subgraph := formulaSubgraph
	protoID := formulaProtoID
	vars = applyVariableDefaults(vars, subgraph)

	if err := checkRequiredVars(subgraph, vars); err != nil {
		return handleVarErrorWithHint(err, firstMissingVar(subgraph, vars))
	}

	if in.dryRun {
		renderWispCreateDryRun(protoID, subgraph, vars, in.rootOnly)
		return nil
	}

	result, err := uow.RunTxResult(ctx, uowProvider, func(ctx context.Context, uw uow.UnitOfWork) (*InstantiateResult, string, error) {
		w := newUOWMolWriter(uw)
		spawnResult, err := cloneSubgraphInto(ctx, w, subgraph, CloneOptions{
			Vars:      vars,
			Actor:     currentActor(),
			Ephemeral: true,
			Prefix:    types.IDPrefixWisp,
			RootOnly:  in.rootOnly,
		})
		if err != nil {
			return nil, "", fmt.Errorf("creating wisp: %w", err)
		}
		return spawnResult, fmt.Sprintf("bd: wisp create %s", protoID), nil
	})
	if err != nil {
		return HandleError("%v", err)
	}

	return renderWispCreateResult(result)
}

func runWispListProxiedServer(ctx context.Context, showAll bool, typeFilter string) error {
	uw, err := proxiedOpenReadUOW(ctx)
	if err != nil {
		return err
	}
	defer uw.Close(ctx)

	r := uowMolReader{uw: uw}
	issues, err := r.SearchIssues(ctx, "", wispListFilter(typeFilter))
	if err != nil {
		return HandleError("listing wisps: %v", err)
	}

	return renderWispListResult(buildWispListResult(issues, showAll))
}

func runWispGCProxiedServer(ctx context.Context, dryRun bool, ageThreshold time.Duration, cleanAll, closedMode, force bool, excludeTypes []types.IssueType) error {
	CheckReadonly("wisp gc")

	if uowProvider == nil {
		return HandleError("proxied-server UOW provider not initialized")
	}

	if closedMode {
		return runWispPurgeClosedProxiedServer(ctx, dryRun, force, excludeTypes)
	}

	uw, err := proxiedOpenReadUOW(ctx)
	if err != nil {
		return err
	}
	r := uowMolReader{uw: uw}
	// The hold-back setting is read inside the same read unit of work the scan
	// uses, and a read error aborts the run before anything is selected or
	// deleted — the direct route's mirror (PR #8747).
	protected, err := resolveWispGCProtectedLabels(ctx, r)
	if err != nil {
		uw.Close(ctx)
		return HandleError("%v", err)
	}
	abandoned, protectedSkipped, err := findAbandonedWisps(ctx, r, cleanAll, ageThreshold, excludeTypes, protected)
	uw.Close(ctx)
	if err != nil && abandoned == nil {
		return HandleError("%v", err)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: cascade expansion incomplete: %v\n", err)
	}

	if len(abandoned) == 0 {
		reportWispGCProtectedSkipped(protectedSkipped, false)
		if jsonOutput {
			return outputJSON(WispGCResult{CleanedIDs: []string{}, CleanedCount: 0, DryRun: dryRun, ProtectedLabelSkipped: protectedSkipped})
		}
		fmt.Println("No abandoned wisps found")
		return nil
	}

	if dryRun {
		reportWispGCProtectedSkipped(protectedSkipped, false)
		if jsonOutput {
			ids := make([]string, len(abandoned))
			for i, o := range abandoned {
				ids[i] = o.ID
			}
			return outputJSON(WispGCResult{CleanedIDs: ids, Candidates: len(abandoned), CleanedCount: 0, DryRun: true, ProtectedLabelSkipped: protectedSkipped})
		}
		fmt.Printf("Dry run: would clean %d abandoned wisp(s):\n\n", len(abandoned))
		for _, issue := range abandoned {
			age := formatTimeAgo(issue.UpdatedAt)
			fmt.Printf("  %s: %s (last updated: %s)\n", issue.ID, issue.Title, age)
		}
		fmt.Printf("\nRun without --dry-run to delete these wisps.\n")
		return nil
	}

	ids := make([]string, len(abandoned))
	for i, issue := range abandoned {
		ids[i] = issue.ID
	}

	res, err := uow.RunTxResult(ctx, uowProvider, func(ctx context.Context, uw uow.UnitOfWork) (domain.DeleteIssuesResult, string, error) {
		// Cascade must stay OFF: findAbandonedWisps already expanded dependents
		// and kept only unprotected ones that meet --age; a cascade here
		// re-expands to ALL transitive dependents, bypassing that protection
		// (GH#4394) and sweeping fresh children past the --age filter.
		// Mirrors runWispGC in wisp.go.
		res, err := uw.IssueUseCase().DeleteIssues(ctx, domain.DeleteIssuesParams{
			IDs:                  ids,
			Cascade:              false,
			UpdateTextReferences: true,
		}, currentActor())
		if err != nil {
			return domain.DeleteIssuesResult{}, "", err
		}
		return res, fmt.Sprintf("bd: wisp gc %d", res.DeletedCount), nil
	})
	if err != nil {
		return HandleError("%v", err)
	}

	// The held-back count goes to the stderr line only on this path: the JSON
	// shape below mirrors `bd delete`'s, and this change does not alter it
	// (PR #8747). Mirrors runWispGC's direct route.
	reportWispGCProtectedSkipped(protectedSkipped, true)
	return renderWispGCDeleteResult(ids, res)
}

func renderWispGCDeleteResult(ids []string, res domain.DeleteIssuesResult) error {
	if jsonOutput {
		return outputJSON(map[string]interface{}{
			"deleted":              ids,
			"deleted_count":        res.DeletedCount,
			"dependencies_removed": res.DependenciesCount,
			"labels_removed":       res.LabelsCount,
			"events_removed":       res.EventsCount,
			"references_updated":   res.ReferencesUpdated,
			"orphaned_issues":      res.OrphanedIssues,
		})
	}
	fmt.Printf("%s Deleted %d issue(s)\n", ui.RenderPass("✓"), res.DeletedCount)
	fmt.Printf("  Removed %d dependency link(s)\n", res.DependenciesCount)
	fmt.Printf("  Removed %d label(s)\n", res.LabelsCount)
	fmt.Printf("  Removed %d event(s)\n", res.EventsCount)
	fmt.Printf("  Updated text references in %d issue(s)\n", res.ReferencesUpdated)
	if len(res.OrphanedIssues) > 0 {
		fmt.Printf("  %s Orphaned %d issue(s): %s\n",
			ui.RenderWarn("⚠"), len(res.OrphanedIssues), strings.Join(res.OrphanedIssues, ", "))
	}
	return nil
}

func runWispPurgeClosedProxiedServer(ctx context.Context, dryRun, force bool, excludeTypes []types.IssueType) error {
	uw, err := proxiedOpenReadUOW(ctx)
	if err != nil {
		return err
	}
	r := uowMolReader{uw: uw}
	// The hold-back setting is read inside the same read unit of work the
	// scan uses, and a read error aborts the run before anything is selected
	// or deleted — the direct route's mirror (PR #8747).
	protected, err := resolveWispGCProtectedLabels(ctx, r)
	if err != nil {
		uw.Close(ctx)
		return HandleError("%v", err)
	}

	statusClosed := types.StatusClosed
	ephemeralTrue := true
	filter := types.IssueFilter{
		Status:       &statusClosed,
		Ephemeral:    &ephemeralTrue,
		ExcludeTypes: excludeTypes,
		Limit:        wispPurgeScanLimit,
	}
	closedIssues, err := r.SearchIssues(ctx, "", filter)
	if err != nil {
		uw.Close(ctx)
		return HandleError("listing closed wisps: %v", err)
	}
	scanCapped := len(closedIssues) >= wispPurgeScanLimit

	// The same hold-backs the direct route applies, through the one filter
	// both routes share.
	closedIssues, pinnedCount, infraCount, protectedLabelled := filterClosedWispCandidates(ctx, r, closedIssues, protected)
	uw.Close(ctx)

	if pinnedCount > 0 && !jsonOutput {
		fmt.Printf("Skipping %d pinned issue(s) (protected from cleanup)\n", pinnedCount)
	}
	if infraCount > 0 && !jsonOutput {
		fmt.Printf("Skipping %d configured infra issue(s) protected from GC\n", infraCount)
	}
	reportWispGCProtectedSkipped(protectedLabelled, false)

	if len(closedIssues) == 0 {
		return renderNoClosedWisps(force && !dryRun && scanCapped, protectedLabelled)
	}

	ids := make([]string, len(closedIssues))
	for i, issue := range closedIssues {
		ids[i] = issue.ID
	}

	if !force && !dryRun {
		if jsonOutput {
			answer := map[string]interface{}{
				"candidates": len(ids),
				"dry_run":    true,
			}
			if protectedLabelled > 0 {
				answer["protected_label_skipped"] = protectedLabelled
			}
			return outputJSON(answer)
		}
		fmt.Printf("Found %d closed wisp(s) to delete\n", len(ids))
		fmt.Printf("\nUse --force to proceed, or --dry-run for detailed preview.\n")
		return nil
	}

	if dryRun {
		if jsonOutput {
			answer := map[string]interface{}{
				"candidates": len(ids),
				"dry_run":    true,
			}
			if protectedLabelled > 0 {
				answer["protected_label_skipped"] = protectedLabelled
			}
			return outputJSON(answer)
		}
		fmt.Printf("Found %d closed wisp(s)\n", len(ids))
		fmt.Println("DRY RUN - no changes will be made")
		return nil
	}

	// One unit of work per chunk of the selection (bd-d2zqqc), each its own
	// transaction with its own retry, as the direct route sends one deletion
	// request per chunk. A chunk's counts join the outcome only once its unit
	// of work committed.
	outcome := runWispPurgeChunks(ctx, ids, func(ctx context.Context, chunk []string) (wispPurgeChunk, error) {
		res, err := uow.RunTxResult(ctx, uowProvider, func(ctx context.Context, uw uow.UnitOfWork) (domain.DeleteIssuesResult, string, error) {
			// Cascade must stay OFF: the closed set above is already the complete
			// purge candidate list, so cascade can only add NON-closed dependents
			// (live molecule steps) to the batch — the patrol self-destruct bug.
			// Mirrors runWispPurgeClosed in wisp.go.
			res, err := uw.IssueUseCase().DeleteIssues(ctx, domain.DeleteIssuesParams{
				IDs:                  chunk,
				Cascade:              false,
				UpdateTextReferences: true,
			}, currentActor())
			if err != nil {
				return domain.DeleteIssuesResult{}, "", err
			}
			return res, fmt.Sprintf("bd: wisp gc --closed %d", res.DeletedCount), nil
		})
		if err != nil {
			return wispPurgeChunk{}, err
		}
		return wispPurgeChunk{
			deletedIDs:        res.DeletedIDs,
			deleted:           res.DeletedCount,
			dependencies:      res.DependenciesCount,
			labels:            res.LabelsCount,
			events:            res.EventsCount,
			referencesUpdated: res.ReferencesUpdated,
			orphaned:          res.OrphanedIssues,
		}, nil
	})
	return renderWispPurgeOutcome(outcome, scanCapped, false, protectedLabelled)
}
