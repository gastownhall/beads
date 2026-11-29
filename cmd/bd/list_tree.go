package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/utils"
	"github.com/steveyegge/beads/internal/workapi"
)

// buildIssueTree builds parent-child tree structure from issues
// Uses actual parent-child dependencies from the database when store is provided
func buildIssueTree(issues []*types.Issue) (roots []*types.Issue, childrenMap map[string][]*types.Issue) {
	return buildIssueTreeWithDeps(issues, nil)
}

// buildIssueTreeWithDeps builds parent-child tree using dependency records
// If allDeps is nil, falls back to dotted ID hierarchy (e.g., "parent.1")
// Only parent-child dependency edges establish nesting; other edge types
// (blocks, waits-for, discovered-from, relates-to, ...) are workflow/graph
// links and are not rendered as hierarchy.
func buildIssueTreeWithDeps(issues []*types.Issue, allDeps map[string][]*types.Dependency) (roots []*types.Issue, childrenMap map[string][]*types.Issue) {
	return buildIssueTreeWithDepsOrdered(issues, allDeps, compareIssuesByPriority)
}

// buildIssueTreeWithDepsOrdered builds the same hierarchy while preserving the
// caller's requested order within each root and sibling group.
func buildIssueTreeWithDepsOrdered(issues []*types.Issue, allDeps map[string][]*types.Dependency, compare func(a, b *types.Issue) int) (roots []*types.Issue, childrenMap map[string][]*types.Issue) {
	issueMap := make(map[string]*types.Issue)
	childrenMap = make(map[string][]*types.Issue)
	isChild := make(map[string]bool)

	for _, issue := range issues {
		issueMap[issue.ID] = issue
	}

	// If we have dependency records, use them to find parent-child relationships.
	// Nesting is driven strictly by the parent-child edge type. Earlier versions
	// also nested any dependency whose target was an epic, but that conflated
	// workflow edges (a task that merely blocks an epic) with membership, so a
	// genuinely 2-layer parent tree could render as a 6+ level tangle and trigger
	// false "the hierarchy is broken" conclusions. This now matches the storage
	// layer, which scopes an epic's children to parent-child edges only
	// (see epic_closure.go); non-hierarchical edges stay off the tree.
	if allDeps != nil {
		addedChild := make(map[string]bool) // tracks "parentID:childID" to prevent duplicates
		for issueID, deps := range allDeps {
			for _, dep := range deps {
				if dep.Type != types.DepParentChild {
					continue
				}
				parentID := dep.DependsOnID
				// Only include if both parent and child are in the issue set
				child, childOk := issueMap[issueID]
				_, parentOk := issueMap[parentID]
				if !childOk || !parentOk {
					continue
				}

				key := parentID + ":" + issueID
				if !addedChild[key] {
					childrenMap[parentID] = append(childrenMap[parentID], child)
					addedChild[key] = true
				}
				isChild[issueID] = true
			}
		}
	}

	// Fallback: check for hierarchical subtask IDs (e.g., "parent.1")
	for _, issue := range issues {
		if isChild[issue.ID] {
			continue // Already a child via dependency
		}
		if strings.Contains(issue.ID, ".") {
			parts := strings.Split(issue.ID, ".")
			parentID := strings.Join(parts[:len(parts)-1], ".")
			if _, exists := issueMap[parentID]; exists {
				childrenMap[parentID] = append(childrenMap[parentID], issue)
				isChild[issue.ID] = true
				continue
			}
		}
	}

	// Roots are issues that aren't children of any other issue
	for _, issue := range issues {
		if !isChild[issue.ID] {
			roots = append(roots, issue)
		}
	}

	// Sort roots for stable tree ordering (fixes unstable --tree output)
	// Use same sorting logic as children for consistency
	slices.SortFunc(roots, compare)

	// Sort children within each parent for stable ordering in data structure
	for parentID := range childrenMap {
		slices.SortFunc(childrenMap[parentID], compare)
	}

	return roots, childrenMap
}

func compareIssuesForTree(sortBy string, reverse bool) func(a, b *types.Issue) int {
	if sortBy == "" {
		if reverse {
			return func(a, b *types.Issue) int {
				if result := cmp.Compare(a.Priority, b.Priority); result != 0 {
					return -result
				}
				return utils.NaturalCompareIDs(a.ID, b.ID)
			}
		}
		return compareIssuesByPriority
	}
	return func(a, b *types.Issue) int {
		result := workapi.CompareIssuesBy(a, b, sortBy)
		if reverse {
			result = -result
		}
		if result != 0 {
			return result
		}
		return utils.NaturalCompareIDs(a.ID, b.ID)
	}
}

// compareIssuesByPriority provides stable sorting for tree display
// Primary sort: priority (P0 before P1 before P2...)
// Secondary sort: ID for deterministic ordering when priorities match
func compareIssuesByPriority(a, b *types.Issue) int {
	// Primary: priority (ascending: P0 before P1 before P2...)
	if result := cmp.Compare(a.Priority, b.Priority); result != 0 {
		return result
	}
	// Secondary: ID for deterministic order when priorities match
	return utils.NaturalCompareIDs(a.ID, b.ID)
}

// treeCycleMarker is appended to a tree line whose issue is already an
// ancestor on the current path. It mirrors the "(shown above)" arm of
// bd dep tree but means something narrower: an ancestor of this very line,
// not any node the walk happened to print earlier.
//
// It names the edge class rather than a command to run. childrenMap is built
// from parent-child edges alone, so every cycle this marker can fire on is a
// parent-child cycle — and no command reports that class today: bd dep cycles
// and bd doctor both walk the blocking graph (DetectCycles uses
// AppendBlockingGraphInTx deliberately; see issueops/cycles.go), which admits
// blocks and conditional-blocks only. Sent there, the reader gets an
// affirmative "No dependency cycles detected" for the very store that just
// produced this line. Cite a command here only once one can see these edges.
const treeCycleMarker = "(cycle: shown above; parent-child cycle in stored edges)"

// treeShownAboveMarker is appended to a tree line whose issue has children
// that were already printed under an earlier line of the same listing. It
// mirrors the "(shown above)" arm of bd dep tree: a node reached by a second
// path is expanded once, under its first appearance, and later paths list it
// without its subtree.
const treeShownAboveMarker = "(shown above)"

// treeWalk is the state of one bd list tree rendering, shared by every root of
// the listing.
//
// childrenMap comes from stored edges, and nothing at write time stops those
// edges from forming a cycle (parent-child rows imported without validation,
// or a build that nested every dependency on an epic, as v1.2.2 did). Three
// sets keep the walk bounded by the stored graph rather than by the number of
// paths through it (GH#5887, GH#8570):
//
//   - onPath holds the ancestors of the line being printed. A child already
//     on the path is printed once with treeCycleMarker and not descended.
//   - expanded holds every node whose children were printed. A child that has
//     children and is already expanded is printed once more with
//     treeShownAboveMarker and not descended, so a subtree reachable through
//     several parents is rendered once instead of once per path. A leaf has
//     nothing to elide and still renders under every parent.
//   - printed holds every issue printed on any line. After the roots, an
//     unprinted issue can only belong to, or hang below, a parent-child cycle
//     with no outside parent; renderRootlessCycles gives such a cycle an
//     entry so none of its members drops out of the listing.
//
// Each node is expanded at most once, so a listing prints at most one line
// per root or entry plus one line per parent-child edge.
//
// Like the "(shown above)" arm of bd dep tree, a marked line carries no --deps
// annotations: they were printed with the node's first appearance.
type treeWalk struct {
	childrenMap map[string][]*types.Issue
	dr          *depRender
	compare     func(a, b *types.Issue) int
	gated       map[string][]string
	onPath      map[string]bool
	expanded    map[string]bool
	printed     map[string]bool
}

func newTreeWalk(childrenMap map[string][]*types.Issue, dr *depRender, compare func(a, b *types.Issue) int, gated map[string][]string) *treeWalk {
	return &treeWalk{
		childrenMap: childrenMap,
		dr:          dr,
		compare:     compare,
		gated:       gated,
		onPath:      make(map[string]bool),
		expanded:    make(map[string]bool),
		printed:     make(map[string]bool),
	}
}

// printPrettyTree prints the tree below parentID, whose own line the caller
// has already printed.
// Children use the requested list order. With --deps, dependency order takes
// precedence and the requested order breaks ties. When dr is set, each node's
// dependency edges are annotated just beneath it.
func printPrettyTree(childrenMap map[string][]*types.Issue, parentID string, prefix string, dr *depRender, compare func(a, b *types.Issue) int, gated map[string][]string) {
	w := newTreeWalk(childrenMap, dr, compare, gated)
	w.printed[parentID] = true
	w.expanded[parentID] = true
	w.onPath[parentID] = true
	w.printChildren(parentID, prefix)
}

// printTop prints issue as a top-level line (a root, or the entry of a
// rootless cycle) followed by its subtree.
func (w *treeWalk) printTop(issue *types.Issue) {
	fmt.Println(formatPrettyIssueGated(issue, w.gated[issue.ID])) //nolint:forbidigo // Pretty-tree output is outside the --format contract.
	w.printed[issue.ID] = true
	w.dr.annotationsFor(issue.ID, "")
	if w.expanded[issue.ID] {
		return
	}
	w.expanded[issue.ID] = true
	w.onPath[issue.ID] = true
	w.printChildren(issue.ID, "")
	delete(w.onPath, issue.ID)
}

// printChildren prints the children of parentID under prefix, applying the
// cycle and shown-above rules described on treeWalk.
func (w *treeWalk) printChildren(parentID string, prefix string) {
	children := w.childrenMap[parentID]

	if w.dr != nil {
		children = orderSiblingsByDeps(children, w.dr.allDeps, w.compare)
	} else {
		slices.SortFunc(children, w.compare)
	}

	for i, child := range children {
		isLast := i == len(children)-1
		connector := "├── "
		if isLast {
			connector = "└── "
		}
		w.printed[child.ID] = true
		if w.onPath[child.ID] {
			fmt.Printf("%s%s%s %s\n", prefix, connector, formatPrettyIssueGated(child, w.gated[child.ID]), ui.RenderMuted(treeCycleMarker)) //nolint:forbidigo // Pretty-tree output is outside the --format contract.
			continue
		}
		hasChildren := len(w.childrenMap[child.ID]) > 0
		if hasChildren && w.expanded[child.ID] {
			fmt.Printf("%s%s%s %s\n", prefix, connector, formatPrettyIssueGated(child, w.gated[child.ID]), ui.RenderMuted(treeShownAboveMarker)) //nolint:forbidigo // Pretty-tree output is outside the --format contract.
			continue
		}
		fmt.Printf("%s%s%s\n", prefix, connector, formatPrettyIssueGated(child, w.gated[child.ID])) //nolint:forbidigo // Pretty-tree output is outside the --format contract.

		extension := "│   "
		if isLast {
			extension = "    "
		}
		w.dr.annotationsFor(child.ID, prefix+extension)
		if !hasChildren {
			continue
		}
		w.expanded[child.ID] = true
		w.onPath[child.ID] = true
		w.printChildren(child.ID, prefix+extension)
		delete(w.onPath, child.ID)
	}
}

// renderRootlessCycles prints every issue the roots did not reach. Such an
// issue is a member of a parent-child cycle with no outside parent (for
// example an epic recorded as a child of its own child), or hangs below one:
// every issue of the listing that has no parent is a root, so climbing
// parents from an unreached issue can only end by coming back to an issue it
// already climbed. That issue is on the cycle and becomes the entry: it is
// printed as a top-level line, its subtree follows, and the edge that closes
// the cycle back into it is the cycle-marked line, so no stored edge drops
// out. Issues are taken in list order and the first parent in list order is
// climbed, so the entry is deterministic. Every issue a climb visits is
// printed by the walk from the entry it finds, so each issue is climbed at
// most once.
func (w *treeWalk) renderRootlessCycles(issues []*types.Issue) {
	ordered := slices.Clone(issues)
	slices.SortFunc(ordered, w.compare)

	byID := make(map[string]*types.Issue, len(ordered))
	for _, issue := range ordered {
		byID[issue.ID] = issue
	}
	parents := make(map[string][]*types.Issue)
	for parentID, children := range w.childrenMap {
		parent, ok := byID[parentID]
		if !ok {
			continue
		}
		for _, child := range children {
			parents[child.ID] = append(parents[child.ID], parent)
		}
	}
	for childID := range parents {
		slices.SortFunc(parents[childID], w.compare)
	}

	for _, issue := range ordered {
		if w.printed[issue.ID] {
			continue
		}
		entry := issue
		climbed := map[string]bool{issue.ID: true}
		for {
			var next *types.Issue
			for _, parent := range parents[entry.ID] {
				if !w.printed[parent.ID] {
					next = parent
					break
				}
			}
			if next == nil || climbed[next.ID] {
				if next != nil {
					entry = next
				}
				break
			}
			climbed[next.ID] = true
			entry = next
		}
		w.printTop(entry)
	}
}

// displayPrettyList displays issues in pretty tree format (GH#654)
// Uses buildIssueTree which only supports dotted ID hierarchy
// There is no --ready arm behind this one: it is the plain tree, so the
// summary keeps its status breakdown.
func displayPrettyList(issues []*types.Issue, showHeader bool) {
	displayPrettyListWithDeps(issues, showHeader, nil, false, false, "")
}

// displayPrettyListWithDeps displays issues in tree format using dependency data.
// readyFiltered and statusSelector must be threaded from the caller's --ready
// / --status state rather than defaulted here: the watch paths reach the
// summary through this wrapper, and a hardcoded false silently restores the
// vacuous "(N open, 0 in progress)" that listFooterLine exists to suppress.
func displayPrettyListWithDeps(issues []*types.Issue, showHeader bool, allDeps map[string][]*types.Dependency, truncated, readyFiltered bool, statusSelector string) {
	displayPrettyListWithDepsMode(issues, showHeader, allDeps, "", truncated, readyFiltered, statusSelector, "", false, nil)
}

// listFooterLine renders the one-line summary under a text listing.
//
// The status breakdown is only meaningful when the query could have returned
// more than one status. Under --ready the query is status-pinned: the default
// (no --status, or --status all) is still open, so "(N open, 0 in progress)"
// is a tautology for ANY database, including one with a thousand in-progress
// issues matching the same label. An explicit --status is the intersection
// (GH#5832), and the same tautology applies to whatever selector was asked
// for — the footer must name that selector rather than reuse the default-open
// sentence.
//
// Printed next to a real count that number reads as a finding rather than an
// artifact of the flag: "0 in progress" answers the question "is anything in
// progress here?" with a confident no, while the rows that would have said
// otherwise were removed before counting. So when a status filter is in force by
// construction, say what was excluded instead of asserting a count for it. This
// is the same principle as the truncation arm below, which refuses to label a
// cut-off page "Total" (GH#5362): a count is only honest alongside its scope.
func listFooterLine(total, open, inProgress int, truncated, readyFiltered bool, statusSelector string) string {
	if readyFiltered {
		// No status breakdown: --ready makes it vacuous. Name the scope instead.
		scope := readyFooterScope(statusSelector)
		if truncated {
			return fmt.Sprintf("Showing %d ready issues (%s); more match (truncated by --limit). Use --limit 0 for all.", total, scope)
		}
		return fmt.Sprintf("Ready: %d issues with no active blockers (%s)", total, scope)
	}
	if truncated {
		return fmt.Sprintf("Showing %d issues (%d open, %d in progress); more match (truncated by --limit). Use --limit 0 for all.",
			total, open, inProgress)
	}
	return fmt.Sprintf("Total: %d issues (%d open, %d in progress)", total, open, inProgress)
}

// readyFooterScope names the status pin a --ready listing actually used.
// Empty / "all" still take the open default; an explicit selector is the
// intersection and must not reuse "excludes in_progress" (GH#5832).
func readyFooterScope(statusSelector string) string {
	var parts []string
	for _, part := range strings.Split(statusSelector, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 || (len(parts) == 1 && parts[0] == "all") {
		return "open only — --ready excludes in_progress"
	}
	return strings.Join(parts, ",") + " only"
}

// displayPrettyListWithDepsMode displays issues in tree format. When depsMode is
// "scheduling" or "all", the tree also annotates each node's dependency edges and
// orders siblings by their scheduling dependencies (see orderSiblingsByDeps). An
// empty depsMode is the plain parent-child tree. truncated means the page was cut
// by --limit; the summary then says "Showing N" instead of "Total: N" (GH#5362).
// readyFiltered means --ready was in force; statusSelector is the --status value
// so the summary names the pin that actually applied — see listFooterLine.
// sortBy and reverse preserve the requested list order within the hierarchy.
// gated maps each listed id to the OPEN gates holding it (gatesByIssueID);
// nil means the caller computed no gate decoration, and every row renders as
// it always did.
func displayPrettyListWithDepsMode(issues []*types.Issue, showHeader bool, allDeps map[string][]*types.Dependency, depsMode string, truncated, readyFiltered bool, statusSelector, sortBy string, reverse bool, gated map[string][]string) {
	if showHeader {
		// Clear screen and show header
		fmt.Print("\033[2J\033[H")                                                     //nolint:forbidigo // Pretty-tree output is outside the --format contract.
		fmt.Println(strings.Repeat("=", 80))                                           //nolint:forbidigo // Pretty-tree output is outside the --format contract.
		fmt.Printf("Beads - Open & In Progress (%s)\n", time.Now().Format("15:04:05")) //nolint:forbidigo // Pretty-tree output is outside the --format contract.
		fmt.Println(strings.Repeat("=", 80))                                           //nolint:forbidigo // Pretty-tree output is outside the --format contract.
		fmt.Println()                                                                  //nolint:forbidigo // Pretty-tree output is outside the --format contract.
	}

	if len(issues) == 0 {
		fmt.Println("No issues found.") //nolint:forbidigo // Pretty-tree output is outside the --format contract.
		return
	}

	compare := compareIssuesForTree(sortBy, reverse)
	roots, childrenMap := buildIssueTreeWithDepsOrdered(issues, allDeps, compare)

	var dr *depRender
	if depsMode != "" {
		inView := make(map[string]*types.Issue, len(issues))
		for _, issue := range issues {
			inView[issue.ID] = issue
		}
		dr = &depRender{mode: depsMode, allDeps: allDeps, inView: inView}
		roots = orderSiblingsByDeps(roots, allDeps, compare)
	}

	walk := newTreeWalk(childrenMap, dr, compare, gated)
	for _, issue := range roots {
		walk.printTop(issue)
	}
	walk.renderRootlessCycles(issues)

	// Summary — counts describe the shown page; never label a truncated page "Total".
	fmt.Println()                        //nolint:forbidigo // Pretty-tree output is outside the --format contract.
	fmt.Println(strings.Repeat("-", 80)) //nolint:forbidigo // Pretty-tree output is outside the --format contract.
	openCount := 0
	inProgressCount := 0
	for _, issue := range issues {
		switch issue.Status {
		case "open":
			openCount++
		case "in_progress":
			inProgressCount++
		}
	}
	fmt.Println(listFooterLine(len(issues), openCount, inProgressCount, truncated, readyFiltered, statusSelector)) //nolint:forbidigo // Pretty-tree output is outside the --format contract.
	fmt.Println()                                                                                                  //nolint:forbidigo // Pretty-tree output is outside the --format contract.
	// The gated glyph joins the legend only when the page actually carries one:
	// it is a derived decoration, not a status, and a permanent entry would
	// promise a row shape most listings never show.
	statusLegend := "Status: ○ open  ◐ in_progress  ● blocked  ✓ closed  ❄ deferred"
	if len(gated) > 0 {
		statusLegend += "  " + ui.StatusIconGated + " gated (open gate; not in bd ready)"
	}
	fmt.Println(statusLegend)                                      //nolint:forbidigo // Pretty-tree output is outside the --format contract.
	fmt.Println("Priority: P0–P4 (label only; not a status icon)") //nolint:forbidigo // Pretty-tree output is outside the --format contract.
	if dr != nil {
		fmt.Printf("Deps:   %s = depends-on / relationship (points to target); siblings ordered so dependencies come first; ↗ = target outside current view\n", depGlyph) //nolint:forbidigo // Pretty-tree output is outside the --format contract.
	}
}
