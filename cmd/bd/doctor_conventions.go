package main

import (
	"cmp"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/validation"
	"github.com/steveyegge/beads/issueops"
)

// runConventionsCheck runs a composite conventions check: lint, stale, orphans, and shadow-blocked descendants.
// All findings are advisory (warning, never error) - conventions are a choice.
func runConventionsCheck(path string) error {
	// doctor opts out of PersistentPreRun DB init via skipStoreAnnotation, so
	// PersistentPreRun doesn't open the store.
	// The lint/stale/orphans primitives all require the global store, so
	// initialize it lazily here; ensureDirectMode routes to embedded or
	// server based on metadata.json (GH#3597).
	if err := ensureDirectMode("conventions check requires direct mode"); err != nil {
		return HandleError("%v", err)
	}

	var checks []doctorCheck

	lintChecks, err := runConventionsLint()
	if err != nil {
		return err
	}
	checks = append(checks, lintChecks...)
	checks = append(checks, runConventionsStale()...)
	checks = append(checks, runConventionsOrphans(path)...)
	checks = append(checks, runConventionsShadowBlocked()...)

	if jsonOutput {
		overallOK := true
		for _, c := range checks {
			if c.Status != statusOK {
				overallOK = false
				break
			}
		}
		return outputJSON(struct {
			Path      string        `json:"path"`
			Checks    []doctorCheck `json:"checks"`
			OverallOK bool          `json:"overall_ok"`
		}{
			Path:      path,
			Checks:    checks,
			OverallOK: overallOK,
		})
	}

	// Human-readable output
	fmt.Println()
	fmt.Println(ui.RenderCategory("Conventions"))

	var passCount, warnCount int
	for _, c := range checks {
		c = c.printed()
		var statusIcon string
		switch c.Status {
		case statusOK:
			statusIcon = ui.RenderPassIcon()
			passCount++
		case statusWarning:
			statusIcon = ui.RenderWarnIcon()
			warnCount++
		}

		fmt.Printf("  %s  %s", statusIcon, c.Name)
		if c.Message != "" {
			fmt.Printf("%s", ui.RenderMuted(" "+c.Message))
		}
		fmt.Println()
		if c.Detail != "" {
			fmt.Printf("     %s%s\n", ui.MutedStyle.Render(ui.TreeLast), ui.RenderMuted(c.Detail))
		}
		if c.Fix != "" {
			fmt.Printf("     %s\n", ui.RenderMuted("Fix: "+c.Fix))
		}
	}

	fmt.Println()
	fmt.Println(ui.RenderSeparator())
	fmt.Printf("%s %d passed  %s %d warnings\n",
		ui.RenderPassIcon(), passCount,
		ui.RenderWarnIcon(), warnCount,
	)

	if warnCount == 0 {
		fmt.Println()
		fmt.Printf("%s\n", ui.RenderPass("✓ All convention checks passed"))
	}
	return nil
}

// runConventionsLint checks open issues for missing template sections.
// runConventionsLint's doctorCheck results are advisory (per the composite
// comment above), but a MaxRows cap violation is a different kind of
// failure — an infrastructure circuit breaker, not a data-quality finding —
// so it returns a non-nil error instead of a doctorCheck in that one case.
// The caller must propagate it rather than folding it into the checks list.
func runConventionsLint() ([]doctorCheck, error) {
	if store == nil {
		return []doctorCheck{{
			Name:     "conventions.lint",
			Status:   statusWarning,
			Message:  "database not available",
			Category: "Conventions",
		}}, nil
	}

	ctx := rootCtx
	openStatus := types.StatusOpen
	// Env-only cap (designer §4): operator opt-in via BEADS_MAX_ROWS.
	maxRows, maxRowsSource := resolveMaxRowsEnvOnly()
	issues, err := store.SearchIssues(ctx, "", types.IssueFilter{
		Status:        &openStatus,
		MaxRows:       maxRows,
		MaxRowsSource: maxRowsSource,
	})
	if err != nil {
		if capErr := handleMaxRowsError(err); capErr != nil {
			return nil, capErr
		}
		return []doctorCheck{{
			Name:     "conventions.lint",
			Status:   statusWarning,
			Message:  fmt.Sprintf("error reading issues: %v", err),
			Category: "Conventions",
		}}, nil
	}

	warningCount := 0
	for _, issue := range issues {
		if err := validation.LintIssue(issue); err != nil {
			warningCount++
		}
	}

	if warningCount == 0 {
		return []doctorCheck{{
			Name:     "conventions.lint",
			Status:   statusOK,
			Message:  fmt.Sprintf("all %d open issues pass template checks", len(issues)),
			Category: "Conventions",
		}}, nil
	}

	return []doctorCheck{{
		Name:     "conventions.lint",
		Status:   statusWarning,
		Message:  fmt.Sprintf("%d of %d open issues missing recommended sections", warningCount, len(issues)),
		Fix:      "bd lint",
		Category: "Conventions",
	}}, nil
}

// runConventionsStale checks for issues with no recent activity.
func runConventionsStale() []doctorCheck {
	if store == nil {
		return []doctorCheck{{
			Name:     "conventions.stale",
			Status:   statusWarning,
			Message:  "database not available",
			Category: "Conventions",
		}}
	}

	ctx := rootCtx
	filter := types.StaleFilter{Days: 14, Limit: 100}
	staleIssues, err := store.GetStaleIssues(ctx, filter)
	if err != nil {
		return []doctorCheck{{
			Name:     "conventions.stale",
			Status:   statusWarning,
			Message:  fmt.Sprintf("error checking stale issues: %v", err),
			Category: "Conventions",
		}}
	}

	if len(staleIssues) == 0 {
		return []doctorCheck{{
			Name:     "conventions.stale",
			Status:   statusOK,
			Message:  "no issues inactive for 14+ days",
			Category: "Conventions",
		}}
	}

	return []doctorCheck{{
		Name:     "conventions.stale",
		Status:   statusWarning,
		Message:  fmt.Sprintf("%d issues inactive for 14+ days", len(staleIssues)),
		Fix:      "bd stale",
		Category: "Conventions",
	}}
}

// runConventionsOrphans checks for issues referenced in commits but still open.
func runConventionsOrphans(path string) []doctorCheck {
	orphans, err := findOrphanedIssues(path, nil, nil)
	if err != nil {
		// Not an error - orphan detection may fail in non-git repos
		return []doctorCheck{{
			Name:     "conventions.orphans",
			Status:   statusOK,
			Message:  "orphan check skipped (no git history)",
			Category: "Conventions",
		}}
	}

	if len(orphans) == 0 {
		return []doctorCheck{{
			Name:     "conventions.orphans",
			Status:   statusOK,
			Message:  "no orphaned issues found",
			Category: "Conventions",
		}}
	}

	return []doctorCheck{{
		Name:     "conventions.orphans",
		Status:   statusWarning,
		Message:  fmt.Sprintf("%d issues referenced in commits but still open", len(orphans)),
		Fix:      "bd orphans",
		Category: "Conventions",
	}}
}

type shadowBlockedGroup struct {
	parentID string
	count    int
}

// runConventionsShadowBlocked checks for ready-eligible issues hidden from bd ready solely by an inherited parent/ancestor block.
func runConventionsShadowBlocked() []doctorCheck {
	const checkName = "conventions.shadow_blocked"
	if store == nil {
		return []doctorCheck{{
			Name:     checkName,
			Status:   statusWarning,
			Message:  "database not available",
			Category: "Conventions",
		}}
	}

	ctx := getRootContext()
	lister, err := store.BlockedLister()
	if err != nil {
		return []doctorCheck{{
			Name:     checkName,
			Status:   statusWarning,
			Message:  fmt.Sprintf("error checking blocked issues: %v", err),
			Category: "Conventions",
		}}
	}
	blocked, err := lister.ListBlocked(ctx, issueops.BlockedRequest{})
	if err != nil {
		return []doctorCheck{{
			Name:     checkName,
			Status:   statusWarning,
			Message:  fmt.Sprintf("error checking blocked issues: %v", err),
			Category: "Conventions",
		}}
	}

	ids := make([]string, 0, len(blocked.Items))
	blockedSet := make(map[string]bool, len(blocked.Items))
	for _, item := range blocked.Items {
		if item == nil || item.ID == "" {
			continue
		}
		if !blockedSet[item.ID] {
			blockedSet[item.ID] = true
			ids = append(ids, item.ID)
		}
	}
	if len(ids) == 0 {
		return []doctorCheck{{
			Name:     checkName,
			Status:   statusOK,
			Message:  "no descendants hidden from bd ready by blocked parents",
			Category: "Conventions",
		}}
	}

	customStatuses, err := store.GetCustomStatusesDetailed(ctx)
	if err != nil {
		return []doctorCheck{{
			Name:     checkName,
			Status:   statusWarning,
			Message:  fmt.Sprintf("error reading custom statuses: %v", err),
			Category: "Conventions",
		}}
	}
	activeCustom := make(map[types.Status]bool)
	for _, cs := range types.CustomStatusesByCategory(customStatuses, types.CategoryActive) {
		activeCustom[types.Status(cs.Name)] = true
	}

	edgeReader, err := store.EdgeReader()
	if err != nil {
		return []doctorCheck{{
			Name:     checkName,
			Status:   statusWarning,
			Message:  fmt.Sprintf("error reading dependency edges: %v", err),
			Category: "Conventions",
		}}
	}
	edgeRes, err := edgeReader.ReadEdges(ctx, issueops.EdgeReadRequest{IDs: ids})
	if err != nil {
		return []doctorCheck{{
			Name:     checkName,
			Status:   statusWarning,
			Message:  fmt.Sprintf("error reading dependency edges: %v", err),
			Category: "Conventions",
		}}
	}

	blockingTargets := make(map[string]map[string]bool, len(edgeRes.Anchors))
	parentTargets := make(map[string][]string, len(edgeRes.Anchors))
	for _, anchor := range edgeRes.Anchors {
		for _, edge := range anchor.Edges {
			if edge == nil || edge.DependsOnID == "" {
				continue
			}
			if edge.Type.IsBlockingEdge() {
				targets := blockingTargets[anchor.ID]
				if targets == nil {
					targets = make(map[string]bool)
					blockingTargets[anchor.ID] = targets
				}
				targets[edge.DependsOnID] = true
			} else if edge.Type == types.DepParentChild {
				if !slices.Contains(parentTargets[anchor.ID], edge.DependsOnID) {
					parentTargets[anchor.ID] = append(parentTargets[anchor.ID], edge.DependsOnID)
				}
			}
		}
	}

	now := time.Now()
	shadowParents := make(map[string][]string)
	var shadowReadyIDs []string
	seenShadowReady := make(map[string]bool)

	for _, item := range blocked.Items {
		if item == nil || item.ID == "" {
			continue
		}
		directTargets := blockingTargets[item.ID]
		hasActiveDirectBlocker := false
		for _, blockerID := range item.BlockedBy {
			if directTargets[blockerID] {
				hasActiveDirectBlocker = true
				break
			}
		}
		if hasActiveDirectBlocker {
			continue
		}

		parents := parentTargets[item.ID]
		if len(parents) == 0 {
			continue
		}
		var activeParents []string
		for _, p := range parents {
			if blockedSet[p] {
				activeParents = append(activeParents, p)
			}
		}
		if len(activeParents) == 0 {
			continue
		}

		shadowParents[item.ID] = activeParents
		if !readyDefaultListingDrops(&item.Issue, activeCustom, now) && !seenShadowReady[item.ID] {
			seenShadowReady[item.ID] = true
			shadowReadyIDs = append(shadowReadyIDs, item.ID)
		}
	}

	hiddenByAncestor := make(map[string]map[string]bool)
	hiddenCount := 0
	for _, id := range shadowReadyIDs {
		roots := resolveBlockingAncestors(id, shadowParents)
		if len(roots) > 0 {
			hiddenCount++
		}
		for _, rootID := range roots {
			desc := hiddenByAncestor[rootID]
			if desc == nil {
				desc = make(map[string]bool)
				hiddenByAncestor[rootID] = desc
			}
			desc[id] = true
		}
	}

	if hiddenCount == 0 {
		return []doctorCheck{{
			Name:     checkName,
			Status:   statusOK,
			Message:  "no descendants hidden from bd ready by blocked parents",
			Category: "Conventions",
		}}
	}

	groups := make([]shadowBlockedGroup, 0, len(hiddenByAncestor))
	for parentID, desc := range hiddenByAncestor {
		groups = append(groups, shadowBlockedGroup{
			parentID: parentID,
			count:    len(desc),
		})
	}
	slices.SortFunc(groups, func(a, b shadowBlockedGroup) int {
		if a.count != b.count {
			return cmp.Compare(b.count, a.count)
		}
		return cmp.Compare(a.parentID, b.parentID)
	})

	const maxSummaryParents = 5
	limit := min(len(groups), maxSummaryParents)
	parts := make([]string, 0, limit+1)
	for _, g := range groups[:limit] {
		parts = append(parts, fmt.Sprintf("%s: %d", printedIssueID(g.parentID), g.count))
	}
	if len(groups) > maxSummaryParents {
		parts = append(parts, fmt.Sprintf("+%d more", len(groups)-maxSummaryParents))
	}

	parentArg, note := remedy.CommandArg(runtime.GOOS, groups[0].parentID, "<parent-id>")
	return []doctorCheck{{
		Name:     checkName,
		Status:   statusWarning,
		Message:  fmt.Sprintf("%d blocked parent(s) hide %d descendant(s) from bd ready (%s)", len(groups), hiddenCount, strings.Join(parts, ", ")),
		Detail:   "Hidden descendants carry no direct active blockers of their own; unblocking the parent restores them to bd ready",
		Fix:      fmt.Sprintf("bd blocked --parent %s%s", parentArg, note),
		Category: "Conventions",
	}}
}

// resolveBlockingAncestors walks up shadowParents from id and returns the
// ancestors where the inherited block starts: those with no shadow parent of
// their own. A parent cycle with no such ancestor yields none.
func resolveBlockingAncestors(id string, shadowParents map[string][]string) []string {
	visited := map[string]bool{id: true}
	queue := slices.Clone(shadowParents[id])
	var roots []string
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		if visited[curr] {
			continue
		}
		visited[curr] = true
		next := shadowParents[curr]
		if len(next) == 0 {
			roots = append(roots, curr)
			continue
		}
		queue = append(queue, next...)
	}
	return roots
}
