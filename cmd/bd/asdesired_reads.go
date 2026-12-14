package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/audit"
	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/uimd"
	"github.com/steveyegge/beads/internal/workapi"
	"github.com/steveyegge/beads/issueops"
)

var desiredReadPaths = map[string]bool{
	"issue/mol/show": true, "issue/mol/current": true, "stdlib/export": true, "issue/orphansRead": true,
	"issue/show": true, "stdlib/list": true, "stdlib/children": true, "stdlib/search": true, "stdlib/query": true,
	"issue/blocked": true, "issue/readyRead": true, "issue/dep/list": true, "issue/dep/tree": true, "issue/dep/cycles": true,
}

func desiredLimit(path string) int {
	switch path {
	case "issue/readyRead":
		return workapi.DefaultReadyLimit
	case "stdlib/search":
		return 50
	case "stdlib/query":
		return unflaggedLimit(workapi.DefaultQueryLimit)
	default:
		return unflaggedLimit(workapi.DefaultListLimit)
	}
}

// Build the independent parser from the experimental signatures. The native
// commands below have their own positional arguments and flag defaults.
func addDesiredReads(top *cobra.Command, c *bdpcatalog.Catalog, run asbuiltRunner) error {
	for path := range desiredReadPaths {
		op := c.Op(path)
		if op == nil || !op.Safe || op.CLI == "" {
			return fmt.Errorf("missing read operation %s", path)
		}
		leaf := top
		for _, seg := range strings.Fields(op.CLI) {
			leaf = asbuiltChild(leaf, seg, path)
		}
		leaf.Short = op.About
		leaf.Args = cobra.NoArgs
		var positional *bdpcatalog.Parameter
		for _, p := range op.Params {
			switch p.Name {
			case "scope", "includeComments", "includeDependents", "options", "where", "decorate", "hierarchy", "gated", "explain", "ids", "raw", "briefDeps", "thread", "relations", "type", "maxDepth", "status", "maxRows", "maxRowsSource", "includeTracks", "all", "includeInfra", "includeMemories", "labels", "labelsAny":
			case "limit":
				if path == "stdlib/export" {
					continue
				}
				leaf.Flags().IntP("limit", "n", desiredLimit(path), p.About)
			case "direction":
				if path == "issue/dep/tree" {
					continue
				}
				leaf.Flags().String("direction", "down", p.About)
			case "refs":
				positional = p
				leaf.Args = cobra.ExactArgs(1)
			case "mol":
				leaf.Flags().String("mol", "", p.About)
			default:
				if !p.Required || positional != nil {
					return fmt.Errorf("unexpected %s parameter %s", path, p.Name)
				}
				positional = p
				leaf.Args = cobra.ExactArgs(1)
				if p.Type == "text" || p.Type == "string" {
					leaf.Args = cobra.MinimumNArgs(1)
				}
			}
		}
		if path == "issue/mol/current" {
			leaf.Args = cobra.MaximumNArgs(1)
		}
		if path == "issue/dep/list" {
			leaf.Args = cobra.MinimumNArgs(1)
		}
		if path == "issue/show" || path == "stdlib/search" {
			leaf.Args = cobra.ArbitraryArgs
		}
		leaf.RunE = func(cmd *cobra.Command, argv []string) error {
			if t, ok := asdesiredTarget(); ok {
				switch path {
				case "issue/mol/current", "issue/mol/show", "issue/dep/list", "issue/dep/tree", "issue/dep/cycles", "stdlib/export", "issue/orphansRead", "issue/show", "issue/readyRead", "issue/blocked", "stdlib/list", "stdlib/children", "stdlib/search", "stdlib/query":
					return nativeDesiredRead(t, cmd, path, argv)
				}
			}
			// The standalone binder only supports catalog arguments.
			if changed := bdpChangedFlags(cmd, "limit", "direction", "mol"); len(changed) > 0 {
				return fmt.Errorf("%s requires a connected workspace for %v", path, changed)
			}
			var args []wire.CallArgument
			if positional != nil && len(argv) > 0 {
				var value any = strings.Join(argv, " ")
				if strings.HasPrefix(positional.Type, "ref<") || positional.Name == "refs" {
					ref, err := wire.ParseRef(argv[0])
					if err != nil {
						return err
					}
					value = ref
					if positional.Name == "refs" {
						value = []wire.Ref{ref}
					}
				}
				args = append(args, wire.CallArgument{Name: positional.Name, Value: value})
			}
			if op.Param("direction") != nil && cmd.Flags().Changed("direction") {
				direction, _ := cmd.Flags().GetString("direction")
				args = append(args, arg("direction", direction))
			}
			if op.Param("mol") != nil && cmd.Flags().Changed("mol") {
				id, _ := cmd.Flags().GetString("mol")
				ref, err := wire.ParseRef(id)
				if err != nil {
					return err
				}
				args = append(args, wire.CallArgument{Name: "mol", Value: ref})
			}
			if op.Param("limit") != nil && (!cmd.Flags().Changed("mol") || cmd.Flags().Changed("limit")) {
				n, _ := cmd.Flags().GetInt("limit")
				args = append(args, wire.CallArgument{Name: "limit", Value: n})
			}
			return run(path, args)
		}
	}
	return addDesiredMolecules(top, c, run)
}

func nativeDesiredRead(t httpclient.Target, cmd *cobra.Command, path string, argv []string) error {
	switch path {
	case "issue/mol/current", "issue/mol/show":
		return desiredMolView(t, cmd, path, argv)
	case "stdlib/list", "stdlib/children", "stdlib/search", "stdlib/query":
		return desiredCollection(t, cmd, path, argv)
	case "issue/dep/list", "issue/dep/tree", "issue/dep/cycles":
		return desiredDepRead(t, cmd, path, argv)
	case "stdlib/export":
		return desiredExport(t, cmd)
	case "issue/orphansRead":
		return desiredOrphans(t, cmd)
	case "issue/readyRead":
		return desiredReady(t, cmd)
	case "issue/blocked":
		return desiredBlocked(t, cmd)
	case "issue/show":
		if len(argv) != 1 || len(bdpChangedFlags(cmd)) != 0 {
			return desiredShow(t, cmd, argv)
		}
	}

	if len(argv) != 1 {
		return HandleErrorRespectJSON("%s requires one issue id", path)
	}
	for name := range bdpChangedFlags(cmd) {
		return HandleErrorRespectJSON("%s does not support --%s", path, name)
	}
	return runAsdesiredIssueRef(rootCtx, t, path, argv[0], false)
}
func printDesiredRead(path string, data json.RawMessage) error {
	switch path {
	case "issue/orphansRead":
		var in desiredOrphanCandidates
		if err := json.Unmarshal(data, &in); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		rows, err := findOrphanedIssuesWithProvider(".", &in)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		return reportOrphans(rows, false, false)
	case "stdlib/export":
		var src desiredExportSource
		if err := json.Unmarshal(data, &src); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		return runExportFromSource(rootCtx, &src)
	case "issue/mol/show", "issue/mol/current":
		var graph issueops.MoleculeGraph
		if err := json.Unmarshal(data, &graph); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		graph.IssueMap = make(map[string]*types.Issue, len(graph.Issues))
		for _, issue := range graph.Issues {
			graph.IssueMap[issue.ID] = issue
		}
		if path == "issue/mol/show" {
			return showMolecule(&MoleculeSubgraph{Root: graph.Root, Issues: graph.Issues, Dependencies: graph.Dependencies, IssueMap: graph.IssueMap})
		}
		return outputJSON([]*MoleculeProgress{moleculeProgressOf(issueops.MoleculeViewOf(&graph))})
	}
	if path != "issue/show" {
		return printDesiredJSONValue(data)
	}
	if jsonOutput {
		return outputJSON([]json.RawMessage{data})
	}
	var row types.IssueDetails
	if err := json.Unmarshal(data, &row); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return renderDesiredShow(&row, &showProxiedInput{})
}
func renderDesiredShow(row *types.IssueDetails, in *showProxiedInput) error {
	issue := &row.Issue
	gates := types.GatesHolding(issue, row.Dependencies)
	fmt.Println(formatIssueHeaderWithGates(issue, gates))
	fmt.Println(formatIssueMetadataWithGates(issue, gates))
	if in.head {
		printHeadNotes(issue.Notes)
	} else {
		for _, field := range []struct{ heading, value string }{
			{"DESCRIPTION", issue.Description}, {"DESIGN", issue.Design}, {"NOTES", issue.Notes}, {"ACCEPTANCE CRITERIA", issue.AcceptanceCriteria},
		} {
			if field.value != "" {
				fmt.Printf("\n%s\n%s\n", ui.RenderBold(field.heading), uimd.RenderMarkdown(field.value))
			} else if field.heading == "DESCRIPTION" {
				fmt.Printf("\n%s\n  %s\n", ui.RenderBold(field.heading), ui.RenderMuted("(none)"))
			}
		}
	}
	if len(row.Labels) > 0 {
		fmt.Printf("\n%s %s\n", ui.RenderBold("LABELS:"), strings.Join(row.Labels, ", "))
	}
	if meta := formatIssueCustomMetadata(issue); meta != "" {
		fmt.Printf("\n%s\n", meta)
	}
	seen := make(map[string]*types.IssueWithDependencyMetadata)
	for _, sec := range groupDepSections(row.Dependencies, true, seen) {
		printDepSection(sec)
	}
	for _, sec := range groupDepSections(row.Dependents, false, seen) {
		printDepSection(sec)
		if sec.Type == types.DepParentChild && issue.IssueType == types.TypeEpic {
			printEpicChildProgress(sec.Deps)
		}
	}
	printRelatedSection(seen)
	format := func(t time.Time) string {
		if in.localTime {
			t = t.Local()
		}
		return t.Format("2006-01-02 15:04")
	}
	printComments(row.Comments, in.commentsTail, format, issue.ID)
	if in.head {
		printHeadTrailer(issue, len(row.Comments), in.commentsTail, false)
	}
	if in.longMode {
		fmt.Print(formatIssueLongExtras(issue, format))
	}
	fmt.Println()
	return nil
}

// Orphan detection combines the workspace's open set with local commits.
type desiredOrphanCandidates struct {
	Prefix     string         `json:"prefix"`
	Candidates []*types.Issue `json:"candidates"`
}

func (in *desiredOrphanCandidates) GetOpenIssues(context.Context) ([]*types.Issue, error) {
	return in.Candidates, nil
}
func (in *desiredOrphanCandidates) GetIssuePrefix() string {
	if prefix := config.GetString("issue-prefix"); prefix != "" {
		return prefix
	}
	if in.Prefix == "" {
		return "bd"
	}
	return in.Prefix
}

// Hydrate the normal JSONL renderer entirely from the one package reply.
// Reuse the role source's in-memory relation and plane projections only.
type desiredExportSource struct {
	Memories map[string]string `json:"memories"`
	roleExportSource
	Rows     []issueops.ExportRow `json:"rows"`
	Settings map[string]string    `json:"settings"`
}

func (src *desiredExportSource) ExportIssues(_ context.Context, req issueops.ExportRequest) ([]*types.Issue, error) {
	src.rows = make(map[string]issueops.ExportRow, len(src.Rows))
	issues := make([]*types.Issue, 0, len(src.Rows))
	for _, row := range src.Rows {
		src.rows[row.Issue.ID] = row
		issues = append(issues, row.Issue)
	}
	return issues, nil
}
func (src *desiredExportSource) GetConfig(_ context.Context, key string) (string, error) {
	return src.Settings[key], nil
}
func (src *desiredExportSource) ExportMemories(context.Context) (map[string]string, error) {
	return src.Memories, nil
}
func (*desiredExportSource) GetInfraTypes(context.Context) map[string]bool { return nil }

func addDesiredMolecules(top *cobra.Command, c *bdpcatalog.Catalog, run asbuiltRunner) error {
	for _, path := range []string{"issue/mol/burn", "issue/mol/squash", "issue/mol/distillGraph"} {
		op := c.Op(path)
		if op == nil || op.Safe == asdesiredWrite(path) || op.Param("ref") == nil {
			return fmt.Errorf("unexpected molecule signature for %s", path)
		}
		leaf := top
		for _, seg := range strings.Fields(op.CLI) {
			leaf = asbuiltChild(leaf, seg, path)
		}
		leaf.Short = op.About
		leaf.Args = cobra.ExactArgs(1)
		if p := op.Param("force"); p != nil {
			leaf.Flags().Bool("force", false, p.About)
		}
		if op.Param("name") != nil {
			leaf.Args = cobra.RangeArgs(1, 2)
		}
		leaf.RunE = func(cmd *cobra.Command, argv []string) error {
			if t, ok := asdesiredTarget(); ok {
				return nativeDesiredMolecule(t, cmd, path, argv)
			}
			ref, err := wire.ParseRef(argv[0])
			if err != nil {
				return err
			}
			args := []wire.CallArgument{arg("ref", ref)}
			if op.Param("name") != nil {
				if len(argv) < 2 {
					return fmt.Errorf("distilling with a default name requires a connected workspace")
				}
				args = append(args, arg("name", argv[1]))
			}
			if op.Param("force") != nil {
				force, _ := cmd.Flags().GetBool("force")
				if !force {
					return fmt.Errorf("mol burn requires --force")
				}
				args = append(args, arg("force", force))
			}
			return run(path, args)
		}
	}
	return nil
}

func nativeDesiredMolecule(t httpclient.Target, cmd *cobra.Command, path string, argv []string) error {
	if len(argv) != 1 && !(path == "issue/mol/distillGraph" && len(argv) == 2) {
		return HandleErrorRespectJSON("expected one molecule id")
	}
	ref, err := wire.ParseRef(argv[0])
	if err != nil || ref.Pinned() || ref.ID == "" {
		return HandleErrorRespectJSON("expected an unversioned molecule id")
	}
	args := []wire.CallArgument{arg("ref", ref)}
	dry, _ := cmd.Flags().GetBool("dry-run")
	if dry || path == "issue/mol/distillGraph" {
		if path == "issue/mol/distillGraph" && len(argv) == 2 && jsonOutput && len(bdpChangedFlags(cmd)) == 0 {
			return runAsdesired(rootCtx, t, path, append(args, arg("name", argv[1])), false)
		}
		graph, err := desiredMolGraph(t, "issue/mol/show", ref)
		if err != nil {
			return err
		}
		sub := desiredMolTemplate(graph)
		switch path {
		case "issue/mol/distillGraph":
			in := gatherMolDistillInput(cmd, argv)
			if strings.ContainsAny(in.formulaNameArg, "/\\") {
				return HandleErrorRespectJSON("invalid formula name")
			}
			return distillSubgraph(ref.ID, sub, in)
		case "issue/mol/burn":
			if graph.Root.Ephemeral {
				count := 0
				for _, row := range graph.Issues {
					if row.Ephemeral {
						count++
					}
				}
				return previewDesiredWispBurn(ref.ID, sub, count)
			}
			return previewDesiredPersistentBurn(ref.ID, sub, len(graph.Issues))
		case "issue/mol/squash":
			in := gatherMolSquashInput(cmd, argv)
			children := wispChildrenOf(sub)
			if len(children) == 0 {
				if jsonOutput {
					return outputJSON(SquashResult{MoleculeID: ref.ID})
				}
				fmt.Printf("No ephemeral children found for molecule %s\n", ref.ID)
				return nil
			}
			renderSquashDryRun(ref.ID, sub, children, in.keepChildren)
			return nil
		}
	}
	if path == "issue/mol/burn" {
		force, _ := cmd.Flags().GetBool("force")
		yes, _ := cmd.Flags().GetBool("yes")
		if !force && !yes {
			return HandleErrorRespectJSON("mol burn requires --force")
		}
		args = append(args, arg("force", true))
	}
	if path == "issue/mol/squash" {
		in := gatherMolSquashInput(cmd, argv)
		if in.keepChildren {
			args = append(args, arg("keepChildren", true))
			if in.summary == "" {
				graph, err := desiredMolGraph(t, "issue/mol/show", ref)
				if err != nil {
					return err
				}
				children := wispChildrenOf(desiredMolTemplate(graph))
				if len(children) > 0 {
					in.summary = generateDigest(graph.Root, children)
				}
			}
		}
		if in.summary != "" {
			args = append(args, arg("summary", in.summary))
		}
	}
	return runAsdesired(rootCtx, t, path, args, false)
}

func printDesiredMolecule(path, id string, args []wire.CallArgument, value json.RawMessage) error {
	switch path {
	case "issue/mol/burn":
		var result BurnResult
		if err := json.Unmarshal(value, &result); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if result.DeletedCount == 0 || len(result.DeletedIDs) != result.DeletedCount {
			return HandleErrorRespectJSON("invalid molecule deletion count")
		}
		found := false
		for _, deleted := range result.DeletedIDs {
			if deleted == id {
				found = true
			}
		}
		if !found {
			return HandleErrorRespectJSON("burn did not delete the requested root")
		}
		commandDidWrite.Store(true)
		commandDeletedIssueIDs.add(result.DeletedIDs...)
		return printDesiredJSONValue(value)
	case "issue/mol/squash":
		var result SquashResult
		if err := json.Unmarshal(value, &result); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if result.MoleculeID != id {
			return HandleErrorRespectJSON("unexpected squash root")
		}
		if result.SquashedCount != 0 {
			if result.DigestID == "" || !result.KeptChildren || result.DeletedCount != 0 || len(result.SquashedIDs) != result.SquashedCount {
				return HandleErrorRespectJSON("invalid squash result")
			}
			commandDidWrite.Store(true)
		}
		return renderSquashResult(&result)
	default:
		var result struct {
			Name  string
			Graph issueops.MoleculeGraph
		}
		if err := json.Unmarshal(value, &result); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		// Only the explicitly requested local name can select the destination.
		var name string
		for _, a := range args {
			if a.Name == "name" {
				name, _ = a.Value.(string)
			}
		}
		if name == "" || strings.ContainsAny(name, "/\\") || name != result.Name || result.Graph.Root == nil || result.Graph.Root.ID != id {
			return HandleErrorRespectJSON("invalid distillation result")
		}
		graph := result.Graph
		sub := &TemplateSubgraph{Root: graph.Root, Issues: graph.Issues, Dependencies: graph.Dependencies, IssueMap: make(map[string]*types.Issue)}
		for _, issue := range graph.Issues {
			sub.IssueMap[issue.ID] = issue
		}
		return distillSubgraph(id, sub, molDistillInput{epicID: id, formulaNameArg: name})
	}
}

// RawMessage is a byte slice, so outputJSON would mistake every object for
// an array and skip the native schema_version field.
func printDesiredJSONValue(raw json.RawMessage) error {
	if len(raw) > 0 && raw[0] == '{' {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(raw, &object); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		return outputJSON(object)
	}
	return outputJSON(raw)
}

type desiredCollectionPage struct {
	Total    int                            `json:"total"`
	Summary  *types.Statistics              `json:"summary"`
	Blocked  []*types.BlockedIssue          `json:"blocked"`
	Items    []*types.IssueWithCounts       `json:"items"`
	HasMore  bool                           `json:"hasMore"`
	Edges    map[string][]*types.Dependency `json:"edges"`
	Targets  []*types.Issue                 `json:"targets"`
	Blocking issueops.BlockingResult        `json:"blocking"`
}

func desiredFetchPage(t httpclient.Target, path string, args []wire.CallArgument) (desiredCollectionPage, error) {
	var page desiredCollectionPage
	raw, err := desiredViewRead(rootCtx, t, path, args)
	if err != nil {
		return page, err
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		return page, HandleErrorRespectJSON("%v", err)
	}
	return page, nil
}

func desiredModeOutput(cmd *cobra.Command, v any) error {
	mode, _ := cmd.Flags().GetString("output-mode")
	switch mode {
	case "raw", "json", "text", "markdown":
	default:
		return HandleErrorRespectJSON("unknown output mode %q", mode)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return bdpPrint(cmd.OutOrStdout(), mode, raw, false)
}

func desiredCollection(t httpclient.Target, cmd *cobra.Command, path string, argv []string) error {
	if cmd.Flags().Changed("cursor") {
		return HandleErrorRespectJSON("this listing supports offsets, not continuation channels")
	}
	if cmd.Flags().Changed("repo") {
		return HandleErrorRespectJSON("--repo is unavailable on a connected workspace")
	}
	switch path {
	case "stdlib/query":
		in, err := gatherQueryInput(cmd, argv)
		if err != nil {
			return err
		}
		if in.parseOnly {
			return printParsedQuery(in.expression)
		}
		req := in.request
		req.Expression, req.Limit = "", nil
		page, err := desiredFetchPage(t, path, []wire.CallArgument{arg("q", in.expression), arg("limit", in.limit), arg("options", req)})
		if err != nil {
			return err
		}
		if cmd.Flags().Changed("output-mode") {
			return desiredModeOutput(cmd, page.Items)
		}
		if jsonOutput {
			if err := outputJSON(page.Items); err != nil {
				return err
			}
		} else {
			outputQueryResults(queryPageIssues(page.Items), in.expression, in.longFormat)
		}
		printTruncationHint(page.HasMore, in.limit)
		return nil
	case "stdlib/search":
		text, _ := cmd.Flags().GetString("query")
		if len(argv) > 0 {
			text = strings.Join(argv, " ")
		}
		if text == "" {
			return HandleErrorRespectJSON("search query is required")
		}
		req, err := searchListRequest(cmd, text)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		limit := *req.Limit
		req.Query, req.Limit = "", nil
		page, err := desiredFetchPage(t, path, []wire.CallArgument{arg("text", text), arg("limit", limit), arg("options", req)})
		if err != nil {
			return err
		}
		sortBy, _ := cmd.Flags().GetString("sort")
		reverse, _ := cmd.Flags().GetBool("reverse")
		workapi.SortIssuesWithCounts(page.Items, sortBy, reverse)
		if cmd.Flags().Changed("output-mode") {
			return desiredModeOutput(cmd, page.Items)
		}
		if jsonOutput {
			return outputJSON(page.Items)
		}
		long, _ := cmd.Flags().GetBool("long")
		outputSearchResults(queryPageIssues(page.Items), text, long)
		return nil
	}
	var in listInput
	var args []wire.CallArgument
	if path == "stdlib/children" {
		if len(argv) != 1 {
			return HandleErrorRespectJSON("children requires one parent")
		}
		parent, err := wire.ParseRef(argv[0])
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		args = append(args, arg("parent", parent))
		in.ParentID, in.Status = parent.ID, "all"
		in.effectiveLimit = desiredLimit(path)
		in.prettyFormat, _ = cmd.Flags().GetBool("pretty")
		in.prettyFormat = in.prettyFormat && !jsonOutput
	} else {
		var err error
		in, err = gatherListInput(cmd)
		if err != nil {
			return err
		}
		tests, _ := cmd.Flags().GetStringArray("where")
		if len(tests) > 0 {
			conditions := make([]bdproute.Condition, 0, len(tests))
			for _, test := range tests {
				cond, err := bdproute.ParseWhere(test)
				if err != nil {
					return HandleErrorRespectJSON("%v", err)
				}
				if field, ok := cond["field"].([]string); ok && len(field) > 0 && (field[len(field)-1] == "status" || field[len(field)-1] == "closedAt") {
					in.AllFlag = true
				}
				conditions = append(conditions, cond)
			}
			args = append(args, arg("where", conditions))
		}
	}
	req := in.ListRequest
	req.Limit = nil
	if !jsonOutput && !cmd.Flags().Changed("output-mode") {
		req.SkipCounts = true
		req.IncludeComments = false
		args = append(args, arg("decorate", true))
		if in.prettyFormat && in.ParentID != "" && !in.ReadyFlag {
			args = append(args, arg("hierarchy", true))
		}
	}
	args = append(args, arg("options", req), arg("limit", in.effectiveLimit))
	last := ""
	for {
		page, err := desiredFetchPage(t, path, args)
		if err != nil {
			return err
		}
		if cmd.Flags().Changed("output-mode") {
			return desiredModeOutput(cmd, page.Items)
		}
		if jsonOutput {
			var rows any = page.Items
			if in.SkipLabels {
				rows = newSkipLabelsListJSONResponse(page.Items)
			}
			if err := outputJSON(rows); err != nil {
				return err
			}
			printTruncationHint(page.HasMore, in.effectiveLimit)
			return nil
		}
		issues := queryPageIssues(page.Items)
		snapshot := issueSnapshot(issues)
		if !in.watchMode || snapshot != last || last == "" {
			if err := renderDesiredList(cmd, page, issues, in); err != nil {
				return err
			}
			last = snapshot
		}
		if !in.watchMode {
			return nil
		}
		select {
		case <-rootCtx.Done():
			return nil
		case <-time.After(listWatchPollInterval):
		}
	}
}

func renderDesiredList(cmd *cobra.Command, page desiredCollectionPage, issues []*types.Issue, in listInput) error {
	out := cmd.OutOrStdout()
	defer printTruncationHint(page.HasMore, in.effectiveLimit)
	if in.formatStr != "" {
		return outputFormattedList(out, issues, page.Edges, in.formatStr)
	}
	gated := gatesByIssueID(rootCtx, issues, page.Edges, nil, func(context.Context, []string) ([]*types.Issue, error) { return page.Targets, nil })
	if in.prettyFormat {
		if len(issues) == 0 && in.ParentID != "" {
			_, err := fmt.Fprintf(out, "Issue '%s' has no children\n", in.ParentID)
			return err
		}
		displayPrettyListWithDepsMode(issues, false, page.Edges, in.depsMode, page.HasMore, in.ReadyFlag, in.Status, in.SortBy, in.Reverse, gated)
		printSkipLabelsFooter(in.SkipLabels)
		return nil
	}
	blocking := newListBlocking(page.Blocking)
	var buf strings.Builder
	if in.longFormat && !ui.IsAgentMode() {
		fmt.Fprintf(&buf, "\nFound %d issues:\n\n", len(issues))
	}
	for _, issue := range issues {
		id := issue.ID
		switch {
		case ui.IsAgentMode():
			formatAgentIssue(&buf, issue, blocking.blockedBy[id], blocking.blocks[id], blocking.parent[id], gated[id])
		case in.longFormat:
			formatIssueLong(&buf, issue, issue.Labels, in.SkipLabels)
		default:
			formatIssueCompact(&buf, issue, issue.Labels, blocking.blockedBy[id], blocking.blocks[id], blocking.parent[id], gated[id])
		}
	}
	if in.SkipLabels && !isQuiet() {
		buf.WriteString(skipLabelsFooterText())
	}
	return ui.ToPager(buf.String(), ui.PagerOptions{NoPager: in.noPager})
}

func desiredBlocked(t httpclient.Target, cmd *cobra.Command) error {
	flags, _ := cmd.Flags().GetBool("flags")
	if flags {
		for _, name := range blockedFlagFilterFlags {
			if cmd.Flags().Changed(name) {
				return HandleErrorRespectJSON("--flags takes no --%s", name)
			}
		}
		ids, err := readBlockedFlagIDs(cmd.InOrStdin())
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if ids == nil {
			ids = []string{}
		}
		raw, _ := cmd.Flags().GetBool("raw")
		data, err := desiredViewRead(rootCtx, t, "issue/blocked", []wire.CallArgument{arg("ids", ids), arg("raw", raw)})
		if err != nil {
			return err
		}
		var states map[string]bool
		if err := json.Unmarshal(data, &states); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		rows := []blockedFlagRow{}
		for _, id := range ids {
			if blocked, ok := states[id]; ok {
				delete(states, id)
				rows = append(rows, blockedFlagRow{ID: id, IsBlocked: blocked})
				if !jsonOutput {
					state := "not blocked"
					if blocked {
						state = "blocked"
					}
					fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\n", id, state)
				}
			}
		}
		if jsonOutput {
			return outputJSON(rows)
		}
		return nil
	}
	if cmd.Flags().Changed("raw") {
		return HandleErrorRespectJSON("--raw requires --flags")
	}
	data, err := desiredViewRead(rootCtx, t, "issue/blocked", []wire.CallArgument{arg("options", blockedRequestFromFlags(cmd))})
	if err != nil {
		return err
	}
	var rows []*types.BlockedIssue
	if err := json.Unmarshal(data, &rows); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return renderDesiredBlocked(rows)
}

func (p desiredCollectionPage) GetStatistics(context.Context) (*types.Statistics, error) {
	if p.Summary == nil {
		return nil, fmt.Errorf("missing ready summary")
	}
	return p.Summary, nil
}

func desiredReady(t httpclient.Target, cmd *cobra.Command) error {
	claim, _ := cmd.Flags().GetBool("claim")
	ttl, err := leaseTTLFromFlags(cmd, "--claim", claim)
	if err != nil {
		return err
	}
	if ttl > 0 {
		return HandleErrorRespectJSON("--ttl is not supported by the remote claim-next operation")
	}
	in, err := gatherReadyInput(cmd, resolveMaxRows)
	if err != nil {
		return err
	}
	if in.claim {
		return desiredClaimNext(t, cmd, in)
	}
	if in.molID != "" {
		ref, err := wire.ParseRef(in.molID)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		raw, err := desiredViewRead(rootCtx, t, "issue/readyRead", []wire.CallArgument{arg("mol", ref)})
		if err != nil {
			return err
		}
		if jsonOutput {
			return printDesiredJSONValue(raw)
		}
		var result MoleculeReadyOutput
		if err := json.Unmarshal(raw, &result); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		return renderDesiredMoleculeSteps(result)
	}
	if in.gated || in.explain {
		mode := "explain"
		if in.gated {
			mode = "gated"
		}
		raw, err := desiredViewRead(rootCtx, t, "issue/readyRead", []wire.CallArgument{arg(mode, true)})
		if err != nil {
			return err
		}
		if in.gated {
			var rows []*GatedMolecule
			if err := json.Unmarshal(raw, &rows); err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			return renderGatedReadyMolecules(rows)
		}
		var explanation types.ReadyExplanation
		if err := json.Unmarshal(raw, &explanation); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		return renderDesiredExplanation(explanation)
	}
	req := readyRoleRequest(in)
	req.Offset = in.Offset
	args := []wire.CallArgument{arg("options", req), arg("limit", *in.Limit)}
	if !jsonOutput {
		args = append(args, arg("decorate", true))
	}
	page, err := desiredFetchPage(t, "issue/readyRead", args)
	if err != nil {
		return err
	}
	if cap := in.filter.MaxRows; cap > 0 && len(page.Items) > cap {
		return HandleErrorRespectJSON("ready exceeds --max-rows %d", cap)
	}
	if jsonOutput {
		var pagination *PaginationMeta
		if page.HasMore {
			pagination = &PaginationMeta{Returned: len(page.Items), Truncated: true, Total: page.Total}
		}
		return outputJSONWithPagination(page.Items, pagination)
	}
	issues := queryPageIssues(page.Items)
	if len(issues) == 0 {
		printReadyEmptyState(rootCtx, in, page)
		return nil
	}
	parents := map[string]string{}
	for _, p := range page.Targets {
		if p != nil && p.IssueType == types.TypeEpic {
			parents[p.ID] = p.Title
		}
	}
	titles := map[string]string{}
	for id, deps := range page.Edges {
		for _, dep := range deps {
			if dep != nil && dep.Type == types.DepParentChild {
				titles[id] = parents[dep.DependsOnID]
			}
		}
	}
	renderDesiredReadyText(in, issues, titles, page.HasMore, page.Total)
	return nil
}

func desiredClaimNext(t httpclient.Target, cmd *cobra.Command, in readyInput) error {
	CheckReadonly("ready --claim")
	req := claimNextRequest(in)
	if req.Actor == "" || t.ExpectProjectID == "" {
		return HandleErrorRespectJSON("claim requires a verified project and actor")
	}
	cat, err := bdpcatalog.Reflected()
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	op := cat.Op("issue/claimNext")
	if op == nil || op.Safe {
		return HandleErrorRespectJSON("claim operation unavailable")
	}
	conn, err := httpclient.Dial(t, httpclient.DialOptions{UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix})
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	if _, err := conn.Handshake(rootCtx); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	ws := bdpWorkspace{command: op.Path, caller: req.Actor, conn: conn, serverURL: t.String()}
	var raw json.RawMessage
	if _, err := ws.callOp(rootCtx, op.Path, []wire.CallArgument{arg("options", req.Filter)}, &raw, rejectMissing); err != nil {
		return err
	}
	if err := cat.ValidateType(op.Returns, raw); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	var rows []*types.IssueWithCounts
	if err := json.Unmarshal(raw, &rows); err != nil || len(rows) > 1 {
		return HandleErrorRespectJSON("invalid ready claim result")
	}
	if len(rows) > 0 {
		row := rows[0]
		commandDidWrite.Store(true)
		audit.LogClaimed(row.ID, req.Actor, string(row.Status), row.Assignee)
		SetLastTouchedID(row.ID)
	}
	if jsonOutput {
		return outputJSON(rows)
	}
	if len(rows) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No ready work to claim")
		return nil
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s Claimed issue: %s\n", ui.RenderPass("✓"), formatFeedbackID(rows[0].ID, rows[0].Title))
	return nil
}

type desiredCurrentQuerier struct{ target httpclient.Target }

func (q desiredCurrentQuerier) Query(_ context.Context, req issueops.QueryRequest) (issueops.IssuePage, error) {
	args := []wire.CallArgument{arg("q", req.Expression)}
	if req.Limit != nil {
		args = append(args, arg("limit", *req.Limit))
	}
	req.Limit, req.Expression = nil, ""
	page, err := desiredFetchPage(q.target, "stdlib/query", append(args, arg("options", req)))
	return issueops.IssuePage{Items: page.Items, HasMore: page.HasMore}, err
}

func desiredShow(t httpclient.Target, cmd *cobra.Command, argv []string) error {
	in := gatherShowProxiedInput(cmd, argv)
	if err := validateCommentsTail(in.commentsTail); err != nil {
		return err
	}
	if in.head {
		if err := validateShowHead(cmd); err != nil {
			return err
		}
		in.commentsTail = resolveHeadCommentsTail(cmd, in.commentsTail)
	}
	if in.asOfRef != "" {
		return HandleErrorRespectJSON("--as-of requires a versioned scope")
	}
	if in.currentMode {
		if len(in.ids) > 0 {
			return HandleErrorRespectJSON("--current cannot be combined with explicit issue IDs")
		}
		id, err := resolveCurrentIssueIDFrom(rootCtx, desiredCurrentQuerier{t}, getActorWithGit, GetLastTouchedID)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if id == "" {
			return HandleErrorRespectJSON("no current issue found")
		}
		in.ids = []string{id}
	}
	if len(in.ids) == 0 {
		return HandleErrorRespectJSON("at least one issue ID is required")
	}
	if len(in.ids) > 1 && (in.watchMode || in.thread) {
		return HandleErrorRespectJSON("this view requires one issue ID")
	}
	omit, _ := cmd.Flags().GetBool("no-relationships")
	omitIn, _ := cmd.Flags().GetBool("no-inbound")
	omitOut, _ := cmd.Flags().GetBool("no-outbound")
	var results []any
	relations := map[string][]*types.IssueWithDependencyMetadata{}
	for index, id := range in.ids {
		ref, err := wire.ParseRef(id)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		args := []wire.CallArgument{arg("ref", ref)}
		if in.thread {
			raw, err := desiredViewRead(rootCtx, t, "issue/show", append(args, arg("thread", true)))
			if err != nil {
				return err
			}
			var thread struct {
				Root      *types.Issue
				Messages  []*types.Issue
				RepliesTo map[string]string
			}
			if err := json.Unmarshal(raw, &thread); err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			return renderDesiredThread(thread.Root, thread.Messages, thread.RepliesTo, jsonOutput)
		}
		if in.refs || in.children {
			raw, err := desiredViewRead(rootCtx, t, "issue/show", append(args, arg("relations", true)))
			if err != nil {
				return err
			}
			var refs []*types.IssueWithDependencyMetadata
			if err := json.Unmarshal(raw, &refs); err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			relations[id] = []*types.IssueWithDependencyMetadata{}
			for _, row := range refs {
				if in.refs || row.DependencyType == types.DepParentChild {
					relations[id] = append(relations[id], row)
				}
			}
			continue
		}
		req := in.getRequest(id)
		if !jsonOutput {
			req.IncludeComments = true
			req.IncludeDependents = true
			req.BriefDeps = false
		}
		args = append(args, arg("includeComments", req.IncludeComments), arg("includeDependents", req.IncludeDependents && !omitIn && !omit), arg("briefDeps", req.BriefDeps))
		fetch := func() (*types.IssueDetails, error) {
			raw, err := desiredViewRead(rootCtx, t, "issue/show", args)
			if err != nil {
				return nil, err
			}
			var row types.IssueDetails
			if err := json.Unmarshal(raw, &row); err != nil {
				return nil, HandleErrorRespectJSON("%v", err)
			}
			if row.ID != ref.ID {
				return nil, HandleErrorRespectJSON("unexpected issue id")
			}
			if omit || omitIn {
				row.Dependents = nil
				row.DependentCount = nil
				row.UnresolvableDependents = nil
			}
			if omit || omitOut {
				row.Dependencies = nil
				row.DependencyCount = nil
				row.Parent = nil
				row.GatedBy = nil
				row.UnresolvableDependencies = nil
			}
			return &row, nil
		}
		if in.watchMode {
			return runIssueWatch(rootCtx, issueWatchSource{
				render: func(context.Context) *types.Issue {
					row, err := fetch()
					if err != nil {
						return nil
					}
					if err := renderDesiredShow(row, in); err != nil {
						return nil
					}
					return &row.Issue
				},
				fetch: func(context.Context) (*types.Issue, error) {
					row, err := fetch()
					if err != nil {
						return nil, err
					}
					return &row.Issue, nil
				},
			})
		}
		row, err := fetch()
		if err != nil {
			return err
		}
		if in.shortMode {
			fmt.Fprintln(cmd.OutOrStdout(), formatShortIssue(&row.Issue))
			continue
		}
		if jsonOutput || cmd.Flags().Changed("output-mode") {
			if in.head {
				results = append(results, newHeadDetails(row, in.commentsTail))
			} else {
				results = append(results, row)
			}
			continue
		}
		if index > 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "\n"+ui.RenderMuted(strings.Repeat("─", 60))+"\n")
		}
		if err := renderDesiredShow(row, in); err != nil {
			return err
		}
	}
	if in.refs {
		return renderDesiredRefs(relations, jsonOutput)
	}
	if in.children {
		return renderDesiredChildren(relations, jsonOutput, in.shortMode)
	}
	if cmd.Flags().Changed("output-mode") {
		return desiredModeOutput(cmd, results)
	}
	if jsonOutput && !in.shortMode {
		return outputJSON(results)
	}
	return nil
}

func desiredDepRead(t httpclient.Target, cmd *cobra.Command, path string, argv []string) error {
	flags := cmd.Flags()
	if path == "issue/dep/cycles" {
		tracks, _ := flags.GetBool("include-tracks")
		limit, _ := flags.GetInt("limit")
		raw, err := desiredViewRead(rootCtx, t, path, []wire.CallArgument{arg("includeTracks", tracks)})
		if err != nil {
			return err
		}
		var report issueops.CycleReport
		if err := json.Unmarshal(raw, &report.Cycles); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		return renderDesiredCycles(report, limit)
	}
	refs := make([]wire.Ref, len(argv))
	for i, v := range argv {
		ref, err := wire.ParseRef(v)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		refs[i] = ref
	}
	if len(refs) == 0 {
		return HandleErrorRespectJSON("expected at least one issue")
	}
	direction, _ := flags.GetString("direction")
	if path == "issue/dep/list" {
		if direction == "" {
			direction = "down"
		}
		kind, _ := flags.GetString("type")
		raw, err := desiredViewRead(rootCtx, t, path, []wire.CallArgument{arg("refs", refs), arg("direction", direction), arg("type", kind)})
		if err != nil {
			return err
		}
		if direction == "down" && len(refs) > 1 {
			var anchors []issueops.AnchorEdges
			if err := json.Unmarshal(raw, &anchors); err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			return printDepListEdges(anchors)
		}
		var rows []*issueops.RelatedIssue
		if err := json.Unmarshal(raw, &rows); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		return renderDesiredDepRows(rows, argv, direction)
	}
	depth, _ := flags.GetInt("max-depth")
	if depth < 1 {
		return HandleErrorRespectJSON("--max-depth must be >= 1")
	}
	if direction == "" {
		direction = "down"
		if reverse, _ := flags.GetBool("reverse"); reverse {
			direction = "up"
		}
	}
	status, _ := flags.GetString("status")
	format, _ := flags.GetString("format")
	if strings.EqualFold(format, "json") {
		jsonOutput = true
		format = ""
	}
	cap, source, err := resolveMaxRows(cmd)
	if err != nil {
		return err
	}
	args := []wire.CallArgument{arg("ref", refs[0]), arg("direction", direction), arg("maxDepth", depth), arg("status", status), arg("maxRows", cap), arg("maxRowsSource", source)}
	raw, err := desiredViewRead(rootCtx, t, path, args)
	if err != nil {
		return err
	}
	var nodes []*types.TreeNode
	if err := json.Unmarshal(raw, &nodes); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return renderDesiredTree(nodes, argv[0], refs[0].ID, format, issueops.TreeDirection(direction), depth)
}

func desiredOrphans(t httpclient.Target, cmd *cobra.Command) error {
	var args []wire.CallArgument
	for flag, param := range map[string]string{"label": "labels", "label-any": "labelsAny"} {
		labels, _ := cmd.Flags().GetStringSlice(flag)
		if len(labels) > 0 {
			args = append(args, arg(param, labels))
		}
	}
	details, _ := cmd.Flags().GetBool("details")
	fix, _ := cmd.Flags().GetBool("fix")
	raw, err := desiredViewRead(rootCtx, t, "issue/orphansRead", args)
	if err != nil {
		return err
	}
	var in desiredOrphanCandidates
	if err := json.Unmarshal(raw, &in); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	rows, err := findOrphanedIssuesWithProvider(".", &in)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return reportOrphans(rows, fix, details)
}

func desiredExport(t httpclient.Target, cmd *cobra.Command) error {
	flags := cmd.Flags()
	if flags.Changed("output-mode") {
		if _, err := bdpOutputMode(cmd); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
	}
	if flags.Changed("cursor") || flags.Changed("revisions") {
		return HandleErrorRespectJSON("export has no continuation or revision history in this scope")
	}
	var err error
	exportFormat, err = readExportFormat(cmd)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	exportOutput, _ = flags.GetString("output")
	exportAll, _ = flags.GetBool("all")
	exportIncludeInfra, _ = flags.GetBool("include-infra")
	exportNoMemories, _ = flags.GetBool("no-memories")
	exportIncludeMemories, _ = flags.GetBool("include-memories")
	exportScrub, _ = flags.GetBool("scrub")
	exportExcludeOwners, _ = flags.GetStringArray("exclude-owner")
	exportVerbose, _ = flags.GetBool("verbose")
	limit, _ := flags.GetInt("limit")
	if exportFormat == recordFormatNative && (flags.Changed("limit") || flags.Changed("where")) {
		return HandleErrorRespectJSON("native export requires the complete set")
	}
	args := []wire.CallArgument{arg("all", exportAll), arg("includeInfra", exportIncludeInfra), arg("includeMemories", (exportAll || exportIncludeMemories) && !exportNoMemories), arg("limit", limit)}
	tests, _ := flags.GetStringArray("where")
	if len(tests) > 0 {
		var conditions []bdproute.Condition
		for _, test := range tests {
			c, err := bdproute.ParseWhere(test)
			if err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			conditions = append(conditions, c)
		}
		args = append(args, arg("where", conditions))
	}
	data, err := desiredViewRead(rootCtx, t, "stdlib/export", args)
	if err != nil {
		return err
	}
	var src desiredExportSource
	if err := json.Unmarshal(data, &src); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return runExportFromSource(rootCtx, &src)
}

func desiredMolGraph(t httpclient.Target, path string, ref wire.Ref) (*issueops.MoleculeGraph, error) {
	raw, err := desiredViewRead(rootCtx, t, path, []wire.CallArgument{arg("ref", ref)})
	if err != nil {
		return nil, err
	}
	var graph issueops.MoleculeGraph
	if json.Unmarshal(raw, &graph) != nil || graph.Root == nil || graph.Root.ID != ref.ID {
		return nil, HandleErrorRespectJSON("unexpected molecule graph")
	}
	return &graph, nil
}

func desiredMolTemplate(graph *issueops.MoleculeGraph) *TemplateSubgraph {
	graph.IssueMap = make(map[string]*types.Issue, len(graph.Issues))
	for _, row := range graph.Issues {
		graph.IssueMap[row.ID] = row
	}
	return &TemplateSubgraph{Root: graph.Root, Issues: graph.Issues, Dependencies: graph.Dependencies, IssueMap: graph.IssueMap}
}

func desiredMolView(t httpclient.Target, cmd *cobra.Command, path string, argv []string) error {
	if len(argv) > 1 || len(argv) == 0 && path == "issue/mol/show" {
		return HandleErrorRespectJSON("expected one molecule id")
	}
	agent, _ := cmd.Flags().GetString("for")
	limit, _ := cmd.Flags().GetInt("limit")
	span, _ := cmd.Flags().GetString("range")
	var start, end int
	if span != "" {
		var err error
		start, end, err = parseRange(span)
		if err != nil {
			return HandleErrorRespectJSON("invalid range '%s': %v", span, err)
		}
	}
	if len(argv) == 0 {
		if agent == "" {
			agent = currentActor()
		}
		raw, err := desiredViewRead(rootCtx, t, "issue/mol/active", []wire.CallArgument{arg("agent", agent)})
		if err != nil {
			return err
		}
		var graphs []issueops.MoleculeGraph
		if err := json.Unmarshal(raw, &graphs); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		progress := make([]*MoleculeProgress, 0, len(graphs))
		for i := range graphs {
			graph := &graphs[i]
			desiredMolTemplate(graph)
			progress = append(progress, moleculeProgressOf(issueops.MoleculeViewOf(graph)))
		}
		return renderCurrentMolecules(progress, agent)
	}
	ref, err := wire.ParseRef(argv[0])
	if err != nil || ref.Pinned() || ref.ID == "" {
		return HandleErrorRespectJSON("expected an unversioned molecule id")
	}
	graph, err := desiredMolGraph(t, path, ref)
	if err != nil {
		return err
	}
	sub := desiredMolTemplate(graph)
	if path == "issue/mol/show" {
		if parallel, _ := cmd.Flags().GetBool("parallel"); parallel {
			return showMoleculeWithParallel(sub)
		}
		return showMolecule(sub)
	}
	progress := moleculeProgressOf(issueops.MoleculeViewOf(graph))
	if span != "" {
		progress.Steps = filterStepsByRange(progress.Steps, start, end)
	} else if limit > 0 && len(progress.Steps) > limit {
		progress.Steps = progress.Steps[:limit]
	}
	return renderCurrentMolecules([]*MoleculeProgress{progress}, agent)
}
