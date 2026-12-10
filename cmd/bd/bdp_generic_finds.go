package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
)

// The commands that look across the whole set for something wrong, in a
// workspace connected to a native BDP service (gastownhall/bdp#810): bd
// duplicates, bd find-duplicates and bd lint. Each is one call of the
// standard library operation that does the looking on the service. None
// has a primitive under it: doing the work in bd would be a read of every
// issue, so a service that does not reflect the operation is refused.
//
// Each operation answers with references to the resources it found, not
// the resources. What native bd prints beside an id (a title, a status, a
// priority) therefore has no source in one request and is left empty.

// bdpRefID is the id a reference names. A reference is an object that
// holds the id, or the id alone.
func bdpRefID(ref json.RawMessage) string {
	var id string
	if json.Unmarshal(ref, &id) == nil {
		return id
	}
	var held struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(ref, &held)
	return held.ID
}

// bdpDuplicates is bd duplicates: one call of the standard library's
// duplicates over the issues that are not closed, grouped by the members
// native bd calls an issue's content. Merging closes and links issues,
// which is the issue package's to do, so --auto-merge is refused unless
// --dry-run makes it a listing.
func bdpDuplicates(ctx context.Context, autoMerge, dryRun bool) (handled bool, err error) {
	ws, err := openBDPWorkspace("duplicates")
	if ws == nil {
		return err != nil, err
	}
	if autoMerge && !dryRun {
		return true, ws.refuse("--auto-merge closes each duplicate and links it to the one kept: those are writes to issues, which the issue package carries and the standard library does not. With --dry-run it lists the merges and makes none")
	}
	req, err := ws.filter(ctx, map[string][]string{"all": {"true"}}, []bdproute.Node{bdproute.NotClosedNode()})
	if err != nil {
		return true, err
	}
	op, err := ws.needOperation(ctx, bdproute.DuplicatesOperation, ": grouping the set in bd would be a read of every issue")
	if err != nil {
		return true, err
	}
	var value []struct {
		Members []json.RawMessage `json:"members"`
	}
	args := []wire.CallArgument{
		arg("type", bdproute.IssueType),
		arg("fields", bdproute.DuplicateFields()),
		arg("where", req.Query),
	}
	if err := ws.callWrite(ctx, op, args, &value); err != nil {
		return true, err
	}
	var groups [][]*types.Issue
	for _, g := range value {
		var group []*types.Issue
		for _, m := range g.Members {
			if id := bdpRefID(m); id != "" {
				group = append(group, &types.Issue{ID: id})
			}
		}
		if len(group) > 1 {
			groups = append(groups, group)
		}
	}
	if len(groups) == 0 {
		return true, ws.print(outputNoDuplicates)
	}
	return true, ws.print(func() error { return bdpPrintDuplicates(groups, autoMerge, dryRun) })
}

// bdpPrintDuplicates prints the groups in bd duplicates' shape. A group
// names its members by id only, so the title, status and priority native
// bd prints are null in JSON and left out of the text, and with no counts
// of references the one to keep is the smallest id, which is native bd's
// own tie-break.
func bdpPrintDuplicates(groups [][]*types.Issue, autoMerge, dryRun bool) error {
	none := map[string]int{}
	scores := map[string]*issueScore{}
	var mergeCommands []string
	for _, group := range groups {
		target := chooseMergeTarget(group, none, scores)
		sources := bdpDuplicateSources(group, target.ID)
		mergeCommands = append(mergeCommands, fmt.Sprintf("# Duplicate: %s (same content as %s)\n# Suggested action: %s",
			printedIssueIDs(sources), printedIssueID(target.ID), duplicateMergeCommand(sources, target.ID)))
	}
	if jsonOutput {
		formatted := formatDuplicateGroupsJSON(groups, none, scores)
		for _, g := range formatted {
			g["title"] = nil
			issues, _ := g["issues"].([]map[string]interface{})
			for _, issue := range issues {
				issue["title"], issue["status"], issue["priority"] = nil, nil, nil
			}
		}
		output := map[string]interface{}{
			"duplicate_groups": len(groups),
			"groups":           formatted,
		}
		if autoMerge || dryRun {
			output["merge_commands"] = mergeCommands
		}
		return outputJSON(output)
	}
	fmt.Printf("%s Found %d duplicate group(s):\n\n", ui.RenderWarn("🔍"), len(groups))
	for i, group := range groups {
		target := chooseMergeTarget(group, none, scores)
		fmt.Printf("%s Group %d:\n", ui.RenderAccent("━━"), i+1)
		for _, issue := range group {
			marker := "  "
			if issue.ID == target.ID {
				marker = ui.RenderPass("→ ")
			}
			fmt.Printf("%s%s\n", marker, printedIssueID(issue.ID))
		}
		sources := bdpDuplicateSources(group, target.ID)
		fmt.Printf("  %s Duplicate: %s (same content as %s)\n", ui.RenderAccent("Note:"), printedIssueIDs(sources), printedIssueID(target.ID))
		fmt.Printf("  %s %s\n\n", ui.RenderAccent("Suggested:"), duplicateMergeCommand(sources, target.ID))
	}
	if autoMerge {
		fmt.Printf("%s Dry run - would execute %d merge(s)\n", ui.RenderWarn("⚠"), len(mergeCommands))
	}
	return nil
}

// bdpDuplicateSources is the group's ids other than the one to keep.
func bdpDuplicateSources(group []*types.Issue, target string) []string {
	sources := make([]string, 0, len(group)-1)
	for _, issue := range group {
		if issue.ID != target {
			sources = append(sources, issue.ID)
		}
	}
	return sources
}

// bdpFindDuplicates is bd find-duplicates: one call of the standard
// library's similar over the titles and descriptions. The mechanical
// method is the mode every service has, lexical; the ai method is the
// mode semantic, where the service's own model does the comparing, so bd
// reads no key and --model has nothing to choose.
func bdpFindDuplicates(ctx context.Context, cmd *cobra.Command, method string, threshold float64, status string, limit int) (handled bool, err error) {
	ws, err := openBDPWorkspace("find-duplicates")
	if ws == nil {
		return err != nil, err
	}
	switch {
	case cmd.Flags().Changed("model"):
		return true, ws.refuse("--model picks the model bd itself calls. Here the service compares (the operation similar, mode semantic) with a model of its own choosing")
	case cmd.Flags().Changed(maxRowsFlagName):
		return true, ws.refuse("--max-rows caps the rows bd reads from a local store. Here the service does the comparing and bd reads only the pairs; --limit caps those")
	}
	flags := map[string][]string{"all": {"true"}}
	var extra []bdproute.Node
	switch status {
	case "":
		extra = append(extra, bdproute.NotClosedNode())
	case "all":
	default:
		flags["status"] = []string{status}
	}
	req, err := ws.filter(ctx, flags, extra)
	if err != nil {
		return true, err
	}
	op, err := ws.needOperation(ctx, bdproute.SimilarOperation, ": comparing every pair in bd would be a read of every issue")
	if err != nil {
		return true, err
	}
	mode := "lexical"
	if method == "ai" {
		mode = "semantic"
	}
	args := []wire.CallArgument{
		arg("type", bdproute.IssueType),
		arg("mode", mode),
		arg("threshold", threshold),
		arg("fields", bdproute.SimilarFields()),
		arg("where", req.Query),
	}
	if limit > 0 {
		args = append(args, arg("limit", limit))
	}
	var value []struct {
		A      json.RawMessage `json:"a"`
		B      json.RawMessage `json:"b"`
		Score  float64         `json:"score"`
		Reason string          `json:"reason"`
	}
	if err := ws.callWrite(ctx, op, args, &value); err != nil {
		return true, err
	}
	// The answer is best first already: a score ranks within one answer
	// and bd does not order by it again.
	pairs := make([]duplicatePair, 0, len(value))
	for _, p := range value {
		a, b := bdpRefID(p.A), bdpRefID(p.B)
		if a == "" || b == "" {
			continue
		}
		pairs = append(pairs, duplicatePair{
			IssueA:     &types.Issue{ID: a},
			IssueB:     &types.Issue{ID: b},
			Similarity: p.Score,
			Method:     method,
			Reason:     p.Reason,
		})
	}
	if limit > 0 && len(pairs) > limit {
		pairs = pairs[:limit]
	}
	return true, ws.print(func() error { return printDuplicatePairs(pairs, method, threshold) })
}

// bdpLint is bd lint: one call of the standard library's lint. With ids
// it checks those, whatever their type or status; with none it checks the
// open issues, or what --type and --status say, as natively. The rules
// are the ones the service's types declare, not the template sections bd
// holds itself.
func bdpLint(ctx context.Context, ids []string, typeFilter, statusFilter string) (handled bool, err error) {
	ws, err := openBDPWorkspace("lint")
	if ws == nil {
		return err != nil, err
	}
	flags := map[string][]string{"all": {"true"}}
	if len(ids) > 0 {
		for _, id := range ids {
			if strings.Contains(id, ",") {
				return true, bdpLocalError("%q is not an issue id: an id has no comma", id)
			}
		}
		flags["id"] = ids
		flags["include-all-types"] = []string{"true"}
	} else {
		switch statusFilter {
		case "", "open":
			flags["status"] = []string{"open"}
		case "all":
		default:
			flags["status"] = []string{statusFilter}
		}
		if typeFilter != "" {
			flags["type"] = []string{typeFilter}
		}
	}
	req, err := ws.filter(ctx, flags, nil)
	if err != nil {
		return true, err
	}
	op, err := ws.needOperation(ctx, bdproute.LintOperation, ": checking the set in bd would be a read of every issue")
	if err != nil {
		return true, err
	}
	var value []struct {
		Resource json.RawMessage `json:"resource"`
		Findings []string        `json:"findings"`
	}
	if err := ws.callWrite(ctx, op, []wire.CallArgument{arg("where", req.Query)}, &value); err != nil {
		return true, err
	}
	var results []LintResult
	total := 0
	for _, r := range value {
		id := bdpRefID(r.Resource)
		if id == "" || len(r.Findings) == 0 {
			continue
		}
		// The answer names the resource and not its title; its type is
		// known only when --type asked for one.
		result := LintResult{ID: id, Missing: r.Findings, Warnings: len(r.Findings)}
		if len(ids) == 0 {
			result.Type = typeFilter
		}
		results = append(results, result)
		total += len(r.Findings)
	}
	// How many issues were checked is not in the answer: it holds only
	// the ones with findings.
	return true, ws.print(func() error { return printLintResults(results, total, -1) })
}
