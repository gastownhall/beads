package httpapi

import (
	"context"
	"fmt"
	"github.com/steveyegge/beads/internal/types"
	"net/http"
	"sort"

	"github.com/steveyegge/beads/issueops"
	"github.com/steveyegge/beads/memoryops"
)

// The local catalog narrows each operation to the read-only parameters
// implemented here. In particular, ready never accepts claim.
func init() {
	bdpServedOps["issue/claimNext"] = (*Server).bdpDesiredClaimNext
	for _, path := range []string{"issue/mol/active", "issue/mol/show", "issue/mol/current", "stdlib/export", "issue/orphansRead", "issue/show", "stdlib/list", "stdlib/children", "stdlib/search", "stdlib/query", "issue/blocked", "issue/readyRead", "issue/dep/list", "issue/dep/tree", "issue/dep/cycles"} {
		bdpServedOps[path] = (*Server).bdpDesiredRead
	}
}

func (c *bdpPkgCall) desiredReadID(name string) (string, error) {
	var ref bdpRef
	if err := c.decode(name, &ref); err != nil {
		return "", err
	}
	if !ref.local(c.base) || ref.ID == "" || ref.Rev != "" {
		return "", bdpInvalid(name, "expected a local, unversioned issue")
	}
	return ref.ID, nil
}

func (s *Server) bdpDesiredRead(r *http.Request, c *bdpPkgCall) (any, error) {
	ctx := r.Context()
	var limit *int
	if err := c.decode("limit", &limit); err != nil {
		return nil, err
	}
	if limit != nil && *limit < 0 {
		return nil, bdpInvalid("limit", "must be nonnegative")
	}
	var id string
	if c.has("ref") {
		var err error
		id, err = c.localID()
		if err != nil {
			return nil, err
		}
	}
	switch c.op.Path {
	case "issue/mol/active":
		var agent string
		if err := c.decode("agent", &agent); err != nil {
			return nil, err
		}
		reader, err := s.reader(r)
		if err != nil {
			return nil, err
		}
		mol, err := s.desiredGraphReader(r)
		if err != nil {
			return nil, err
		}
		ids, err := issueops.ActiveMoleculeIDs(ctx, reader, *mol, agent)
		if err != nil {
			return nil, err
		}
		graphs := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			graph, err := issueops.LoadMolecule(ctx, *mol, id)
			if err != nil {
				return nil, err
			}
			graphs = append(graphs, map[string]any{"root": graph.Root, "issues": graph.Issues, "dependencies": graph.Dependencies})
		}
		return graphs, nil
	case "issue/mol/show", "issue/mol/current":
		graph, err := s.bdpDesiredGraph(r, id)
		if err != nil {
			return nil, err
		}
		return map[string]any{"root": graph.Root, "issues": graph.Issues, "dependencies": graph.Dependencies}, nil
	case "issue/orphansRead":
		return s.bdpDesiredOrphanCandidates(r, c)
	case "stdlib/export":
		return s.bdpDesiredExport(r, c, limit)
	case "issue/show":
		req := issueops.GetRequest{ID: id}
		if err := c.decode("briefDeps", &req.BriefDeps); err != nil {
			return nil, err
		}
		var thread, refs bool
		if err := c.decode("thread", &thread); err != nil {
			return nil, err
		}
		if err := c.decode("relations", &refs); err != nil {
			return nil, err
		}
		if refs || thread {
			rel, err := s.relations(r)
			if err != nil {
				return nil, err
			}
			if thread {
				return s.desiredThread(r, rel, id)
			}
			rows, err := rel.Related(ctx, issueops.RelatedRequest{ID: id, Direction: issueops.RelationIn})
			if rows == nil {
				rows = []*issueops.RelatedIssue{}
			}
			return rows, err
		}
		if err := c.decode("includeComments", &req.IncludeComments); err != nil {
			return nil, err
		}
		if err := c.decode("includeDependents", &req.IncludeDependents); err != nil {
			return nil, err
		}
		reader, err := s.reader(r)
		if err != nil {
			return nil, err
		}
		return reader.Get(ctx, req)
	case "stdlib/list", "stdlib/children", "stdlib/search":
		req := issueops.ListRequest{}
		if err := c.decode("options", &req); err != nil {
			return nil, err
		}
		if c.has("parent") {
			parent, err := c.desiredReadID("parent")
			if err != nil {
				return nil, err
			}
			req.ParentID, req.Status = parent, "all"
		}
		if c.has("text") {
			var text string
			if err := c.decode("text", &text); err != nil {
				return nil, err
			}
			if !c.has("options") {
				req = issueops.SearchListRequest(text)
			} else {
				req.Query = text
			}
		}
		req.Limit = limit
		reader, err := s.reader(r)
		if err != nil {
			return nil, err
		}
		page, err := desiredFilteredList(r, c, reader, req)
		if err != nil {
			return nil, err
		}
		return s.desiredPage(r, c, page)
	case "stdlib/query":
		req := issueops.QueryRequest{}
		if err := c.decode("options", &req); err != nil {
			return nil, err
		}
		req.Limit = limit
		if err := c.decode("q", &req.Expression); err != nil {
			return nil, err
		}
		q, err := s.querier(r)
		if err != nil {
			return nil, err
		}
		page, err := q.Query(ctx, req)
		if err != nil {
			return nil, err
		}
		return s.desiredPage(r, c, page)
	case "issue/blocked":
		if c.has("ids") {
			var ids []string
			if err := c.decode("ids", &ids); err != nil {
				return nil, err
			}
			var raw bool
			if err := c.decode("raw", &raw); err != nil {
				return nil, err
			}
			ann, err := s.blockingAnnotator(r)
			if err != nil {
				return nil, err
			}
			if raw {
				ann = desiredRawFlags{ann}
			}
			return issueops.BlockedFlags(ctx, ann, ids)
		}
		if c.has("raw") {
			return nil, bdpInvalid("raw", "requires ids")
		}
		var req issueops.BlockedRequest
		if err := c.decode("options", &req); err != nil {
			return nil, err
		}
		lister, err := s.blockedLister(r)
		if err != nil {
			return nil, err
		}
		result, err := lister.ListBlocked(ctx, req)
		return result.Items, err
	case "issue/readyRead":
		if c.has("mol") {
			if limit != nil {
				return nil, bdpInvalid("limit", "molecule steps cannot be paged")
			}
			mol, err := c.desiredReadID("mol")
			if err != nil {
				return nil, err
			}
			return s.bdpDesiredMoleculeReady(r, mol)
		}
		reader, err := s.reader(r)
		if err != nil {
			return nil, err
		}
		req := issueops.ReadyRequest{Sort: "priority"}
		if err := c.decode("options", &req); err != nil {
			return nil, err
		}
		req.Limit = limit
		var gated, explain bool
		if err := c.decode("gated", &gated); err != nil {
			return nil, err
		}
		if err := c.decode("explain", &explain); err != nil {
			return nil, err
		}
		if gated || explain {
			unlimited := 0
			req = issueops.ReadyRequest{Sort: "priority", Limit: &unlimited}
		}
		page, err := reader.Ready(ctx, req)
		if err != nil {
			return nil, err
		}
		if explain {
			return s.desiredExplanation(r, page)
		}
		if gated {
			return s.desiredGated(r, reader, page)
		}
		out, err := s.desiredPage(r, c, page)
		if err != nil {
			return nil, err
		}
		if result, ok := out.(map[string]any); ok && len(page.Items) == 0 && c.has("decorate") {
			reporter, err := s.statsReporter(r)
			if err != nil {
				return nil, err
			}
			stats, err := reporter.Stats(ctx, issueops.StatsRequest{})
			if err != nil {
				return nil, err
			}
			lister, err := s.blockedLister(r)
			if err != nil {
				return nil, err
			}
			blocked, err := lister.ListBlocked(ctx, issueops.BlockedRequest{ParentID: req.ParentID, Labels: req.Labels, LabelsAny: req.LabelsAny, ExcludeLabels: req.ExcludeLabels})
			if err != nil {
				return nil, err
			}
			result["summary"], result["blocked"] = stats.Summary, blocked.Items
		}
		if result, ok := out.(map[string]any); ok && page.HasMore {
			counter, err := s.readyCounter(r)
			if err != nil {
				return nil, err
			}
			req.Limit, req.Offset = nil, 0
			count, err := counter.CountReady(ctx, req)
			if err != nil {
				return nil, err
			}
			result["total"] = count.Total
		}
		return out, nil
	case "issue/dep/list":
		var refs []bdpRef
		if err := c.decode("refs", &refs); err != nil {
			return nil, err
		}
		if len(refs) == 0 {
			return nil, bdpInvalid("refs", "supply local issue IDs")
		}
		ids := make([]string, len(refs))
		for i, ref := range refs {
			if ref.ID == "" || ref.Rev != "" || !ref.local(c.base) {
				return nil, bdpInvalid("refs", "supply local unversioned issues")
			}
			ids[i] = ref.ID
		}
		direction := "down"
		if err := c.decode("direction", &direction); err != nil {
			return nil, err
		}
		req := issueops.RelatedRequest{ID: refs[0].ID, Direction: issueops.RelationOut}
		var kind string
		if err := c.decode("type", &kind); err != nil {
			return nil, err
		}
		if kind != "" {
			req.Types = []types.DependencyType{types.DependencyType(kind)}
		}
		switch direction {
		case "down":
			if len(ids) > 1 {
				edges, err := s.edgeReader(r)
				if err != nil {
					return nil, err
				}
				result, err := edges.ReadEdges(ctx, issueops.EdgeReadRequest{IDs: ids, Types: req.Types})
				if err != nil {
					return nil, err
				}
				return result.Anchors, nil
			}
		case "up":
			req.Direction = issueops.RelationIn
		default:
			return nil, bdpInvalid("direction", "expected up or down")
		}
		relations, err := s.relations(r)
		if err != nil {
			return nil, err
		}
		rows := []*issueops.RelatedIssue{}
		for _, anchor := range ids {
			req.ID = anchor
			part, err := relations.Related(ctx, req)
			if err != nil {
				return nil, err
			}
			rows = append(rows, part...)
		}
		return rows, nil
	case "issue/dep/tree":
		walker, err := s.treeWalker(r)
		if err != nil {
			return nil, err
		}
		req := issueops.WalkTreeRequest{RootID: id, Direction: issueops.TreeDown, MaxDepth: 50}
		for name, dst := range map[string]any{"direction": &req.Direction, "maxDepth": &req.MaxDepth, "status": &req.Status, "maxRows": &req.MaxRows, "maxRowsSource": &req.MaxRowsSource} {
			if err := c.decode(name, dst); err != nil {
				return nil, err
			}
		}
		tree, err := walker.WalkTree(ctx, req)
		return tree.Nodes, err
	case "issue/dep/cycles":
		detector, err := s.cycleDetector(r)
		if err != nil {
			return nil, err
		}
		var req issueops.DetectCyclesRequest
		if err := c.decode("includeTracks", &req.IncludeTracks); err != nil {
			return nil, err
		}
		report, err := detector.DetectCycles(ctx, req)
		return report.Cycles, err
	}
	return nil, bdpInvalid("operation", "unknown read")
}

func (s *Server) bdpDesiredGraph(r *http.Request, id string) (*issueops.MoleculeGraph, error) {
	mol, err := s.desiredGraphReader(r)
	if err != nil {
		return nil, err
	}
	return issueops.LoadMolecule(r.Context(), *mol, id)
}
func (s *Server) desiredGraphReader(r *http.Request) (*issueops.MoleculeReader, error) {
	getter, err := s.batchGetter(r)
	if err != nil {
		return nil, err
	}
	relations, err := s.relations(r)
	if err != nil {
		return nil, err
	}
	edges, err := s.edgeReader(r)
	if err != nil {
		return nil, err
	}
	return &issueops.MoleculeReader{BatchGetter: getter, Relations: relations, EdgeReader: edges}, nil
}
func (s *Server) bdpDesiredMoleculeReady(r *http.Request, id string) (any, error) {
	graph, err := s.bdpDesiredGraph(r, id)
	if err != nil {
		return nil, err
	}
	view := issueops.MoleculeViewOf(graph)
	type step struct {
		Issue *issueops.Issue            `json:"issue"`
		Info  *issueops.MoleculeStepInfo `json:"parallel_info"`
		Group string                     `json:"parallel_group,omitempty"`
	}
	var steps []step
	for _, row := range view.Ready {
		info := view.Analysis.Steps[row.ID]
		steps = append(steps, step{Issue: row, Info: info, Group: info.ParallelGroup})
	}
	return map[string]any{"molecule_id": id, "molecule_title": view.Graph.Root.Title, "total_steps": view.Analysis.TotalSteps, "ready_steps": len(steps), "steps": steps, "parallel_groups": view.Analysis.ParallelGroups}, nil
}

func (s *Server) bdpDesiredExport(r *http.Request, c *bdpPkgCall, limit *int) (any, error) {
	reader, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	edges, err := s.edgeReader(r)
	if err != nil {
		return nil, err
	}
	var req issueops.ExportRequest
	var includeMemories bool
	if err := c.decode("all", &req.All); err != nil {
		return nil, err
	}
	if err := c.decode("includeInfra", &req.IncludeInfra); err != nil {
		return nil, err
	}
	if err := c.decode("includeMemories", &includeMemories); err != nil {
		return nil, err
	}
	rows, err := issueops.ReadExport(r.Context(), reader, edges, req)
	if err != nil {
		return nil, err
	}
	settings, err := s.workspaceConfig(r)
	if err != nil {
		return nil, err
	}
	owners := map[string]string{}
	for _, key := range []string{"export.exclude_owners", "export.exclude_owner"} {
		entry, err := settings.GetSetting(r.Context(), issueops.GetSettingRequest{Key: key})
		if err != nil {
			return nil, err
		}
		owners[key] = entry.Value
	}
	if c.has("where") {
		filter, err := bdpParseFilter("where", c.raw("where"))
		if err != nil {
			return nil, err
		}
		selected := rows[:0]
		for _, row := range rows {
			rep, err := bdpGeneric(bdpRepOf(row.Issue))
			if err != nil {
				return nil, err
			}
			if filter.match(rep, bdpSupertypes) {
				selected = append(selected, row)
			}
		}
		rows = selected
	}
	if limit != nil && *limit > 0 && len(rows) > *limit {
		rows = rows[:*limit]
	}
	out := map[string]any{"rows": rows, "settings": owners}
	if includeMemories {
		mem, err := s.memories(r)
		if err != nil {
			return nil, err
		}
		result, err := mem.List(r.Context(), memoryops.ListRequest{})
		if err != nil {
			return nil, err
		}
		out["memories"] = result.Memories
	}
	return out, nil
}

func (s *Server) bdpDesiredOrphanCandidates(r *http.Request, c *bdpPkgCall) (any, error) {
	settings, err := s.workspaceConfig(r)
	if err != nil {
		return nil, err
	}
	prefix, err := settings.GetSetting(r.Context(), issueops.GetSettingRequest{Key: "issue_prefix"})
	if err != nil {
		return nil, err
	}
	reader, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	unlimited := 0
	var labels, anyLabels []string
	if err := c.decode("labels", &labels); err != nil {
		return nil, err
	}
	if err := c.decode("labelsAny", &anyLabels); err != nil {
		return nil, err
	}
	candidates := []*issueops.Issue{}
	for _, status := range []string{"open", "in_progress"} {
		req := issueops.ListRequest{Status: status, Limit: &unlimited, IncludeAllTypes: true, SkipCounts: true, Labels: labels, LabelsAny: anyLabels}
		page, err := reader.List(r.Context(), req)
		if err != nil {
			return nil, err
		}
		if page.HasMore {
			return nil, bdpFail("limit-exceeded", "incomplete orphan candidate set")
		}
		for _, row := range page.Items {
			candidates = append(candidates, row.Issue)
		}
	}
	return map[string]any{"prefix": prefix.Value, "candidates": candidates}, nil
}

func init() {
	for _, path := range []string{"issue/mol/burn", "issue/mol/squash", "issue/mol/distillGraph"} {
		bdpServedOps[path] = (*Server).bdpDesiredMolecule
	}
}

func (s *Server) bdpDesiredMolecule(r *http.Request, c *bdpPkgCall) (any, error) {
	id, err := c.localID()
	if err != nil {
		return nil, err
	}
	if c.op.Path == "issue/mol/distillGraph" {
		var name string
		if err := c.decode("name", &name); err != nil {
			return nil, err
		}
		if name == "" {
			return nil, bdpInvalid("name", "expected formula name")
		}
		graph, err := s.bdpDesiredGraph(r, id)
		if err != nil {
			return nil, err
		}
		return map[string]any{"name": name, "graph": map[string]any{"root": graph.Root, "issues": graph.Issues, "dependencies": graph.Dependencies}}, nil
	}
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	graph, err := s.bdpDesiredGraph(r, id)
	if err != nil {
		return nil, err
	}
	switch c.op.Path {
	case "issue/mol/squash":
		var keep bool
		var summary string
		if err := c.decode("keepChildren", &keep); err != nil {
			return nil, err
		}
		if err := c.decode("summary", &summary); err != nil {
			return nil, err
		}
		var ids []string
		for _, row := range graph.Issues {
			if row.ID != id && row.Ephemeral {
				ids = append(ids, row.ID)
			}
		}
		if len(ids) == 0 {
			return map[string]any{"molecule_id": id, "digest_id": "", "squashed_ids": nil, "squashed_count": 0, "deleted_count": 0, "kept_children": false}, nil
		}
		// BatchApplier can atomically create, parent and close the digest. It
		// cannot delete children or promote the root in that same transaction.
		if !keep || graph.Root.Ephemeral {
			return nil, bdpFail("capability-not-supported", "connected squash requires a persistent root and --keep-children")
		}
		if summary == "" {
			return nil, bdpInvalid("summary", "missing generated or supplied digest")
		}
		digest := &types.Issue{Title: "Digest: " + graph.Root.Title, Description: summary, Priority: graph.Root.Priority, IssueType: types.TypeTask}
		key := issueops.Ref{Key: "digest"}
		plan := issueops.ApplyBatchRequest{Actor: actor, Items: []issueops.ApplyItem{
			{Kind: issueops.ItemCreate, Create: &issueops.CreateItem{Key: key.Key, Issue: digest}},
			{Kind: issueops.ItemDepAdd, DepAdd: &issueops.DepAddItem{Source: key, Target: issueops.Ref{ID: id}, Type: types.DepParentChild}},
			{Kind: issueops.ItemClose, Close: &issueops.CloseItem{Target: key, Force: true, Reason: fmt.Sprintf("Squashed from %d wisps", len(ids))}},
		}}
		applier, err := s.batchApplier(r)
		if err != nil {
			return nil, err
		}
		result, err := applier.ApplyBatch(r.Context(), plan)
		if err != nil {
			return nil, err
		}
		return map[string]any{"molecule_id": id, "digest_id": result.Keys[key.Key], "squashed_ids": ids, "squashed_count": len(ids), "deleted_count": 0, "kept_children": true}, nil
	case "issue/mol/burn":
		var force bool
		if err := c.decode("force", &force); err != nil {
			return nil, err
		}
		if !force {
			return nil, bdpInvalid("force", "explicit confirmation required")
		}
		ids := make([]string, 0, len(graph.Issues))
		for _, row := range graph.Issues {
			if !graph.Root.Ephemeral || row.Ephemeral {
				ids = append(ids, row.ID)
			}
		}
		deleter, err := s.deleter(r)
		if err != nil {
			return nil, err
		}
		result, err := deleter.Delete(r.Context(), issueops.DeleteRequest{IDs: ids, Actor: actor, Force: true})
		if err != nil {
			return nil, err
		}
		if graph.Root.Ephemeral {
			return map[string]any{"molecule_id": id, "deleted_ids": ids, "deleted_count": result.Deleted}, nil
		}
		return map[string]any{"deleted": ids, "deleted_count": result.Deleted, "dependencies_removed": result.Dependencies, "labels_removed": result.Labels, "events_removed": result.Events, "references_updated": result.ReferencesUpdated, "orphaned_issues": result.Orphaned, "deleted_ids": result.DeletedIDs}, nil
	}
	return nil, bdpInvalid("operation", "unknown molecule operation")
}

// Evaluate Core predicates before the offset and limit. The reader owns all
// native filters and ordering, including the ready predicate.
func desiredFilteredList(r *http.Request, c *bdpPkgCall, reader issueops.Reader, req issueops.ListRequest) (issueops.IssuePage, error) {
	var page issueops.IssuePage
	var hierarchy bool
	if err := c.decode("hierarchy", &hierarchy); err != nil {
		return page, err
	}
	if !hierarchy && !c.has("where") {
		return reader.List(r.Context(), req)
	}
	var where bdpFilter
	if c.has("where") {
		var err error
		where, err = bdpParseFilter("where", c.raw("where"))
		if err != nil {
			return page, err
		}
	}
	offset, limit := req.Offset, req.Limit
	if offset < 0 {
		return page, bdpInvalid("offset", "must be nonnegative")
	}
	unlimited := 0
	req.Limit = &unlimited
	req.Offset = 0
	page.Items = []*issueops.IssueWithCounts{}
	rootID := req.ParentID
	pending := []string{rootID}
	seen := map[string]bool{req.ParentID: true}
	if hierarchy && req.ParentID == "" {
		return page, bdpInvalid("hierarchy", "expected parent")
	}
	for len(pending) > 0 {
		req.ParentID, pending = pending[0], pending[1:]
		rows, err := reader.List(r.Context(), req)
		if err != nil {
			return page, err
		}
		if rows.HasMore {
			return page, bdpFail("limit-exceeded", "incomplete listing")
		}
		for _, row := range rows.Items {
			if row == nil || row.Issue == nil || seen[row.ID] {
				continue
			}
			seen[row.ID] = true
			if hierarchy {
				pending = append(pending, row.ID)
			}
			if where != nil {
				g, err := bdpGeneric(bdpRepOf(row.Issue))
				if err != nil {
					return page, err
				}
				if !where.match(g, bdpSupertypes) {
					continue
				}
			}
			if !hierarchy && offset > 0 {
				offset--
				continue
			}
			if !hierarchy && limit != nil && *limit > 0 && len(page.Items) == *limit {
				page.HasMore = true
				return page, nil
			}
			page.Items = append(page.Items, row)
		}
	}
	if hierarchy {
		parent, err := reader.Get(r.Context(), issueops.GetRequest{ID: rootID})
		if err != nil {
			return page, err
		}
		if len(page.Items) > 0 {
			parent.Issue.Labels = parent.Labels
			page.Items = append(page.Items, &issueops.IssueWithCounts{Issue: &parent.Issue})
		}
	}
	return page, nil
}

// For text output, hydrate the exact page's relationship annotations in
// the same call. JSON consumers do not pay for the extra role reads.
func (s *Server) desiredPage(r *http.Request, c *bdpPkgCall, page issueops.IssuePage) (any, error) {
	if !c.has("options") {
		return page.Items, nil
	}
	result := map[string]any{"items": page.Items, "hasMore": page.HasMore}
	var decorate bool
	if err := c.decode("decorate", &decorate); err != nil {
		return nil, err
	}
	if !decorate || len(page.Items) == 0 {
		return result, nil
	}
	ids := make([]string, 0, len(page.Items))
	for _, row := range page.Items {
		ids = append(ids, row.ID)
	}
	annotator, err := s.blockingAnnotator(r)
	if err != nil {
		return nil, err
	}
	blocking, err := annotator.AnnotateBlocking(r.Context(), issueops.BlockingRequest{IDs: ids})
	if err != nil {
		return nil, err
	}
	result["blocking"] = blocking
	edges, err := s.edgeReader(r)
	if err != nil {
		return nil, err
	}
	records, err := edges.ReadEdges(r.Context(), issueops.EdgeReadRequest{IDs: ids})
	if err != nil {
		return nil, err
	}
	byIssue := map[string][]*types.Dependency{}
	var targets []string
	seen := map[string]bool{}
	for _, a := range records.Anchors {
		byIssue[a.ID] = a.Edges
		for _, edge := range a.Edges {
			if edge != nil && (types.IsGateEdge(edge.Type) || edge.Type == types.DepParentChild) && !seen[edge.DependsOnID] {
				targets = append(targets, edge.DependsOnID)
				seen[edge.DependsOnID] = true
			}
		}
	}
	result["edges"] = byIssue
	if len(targets) > 0 {
		getter, err := s.batchGetter(r)
		if err != nil {
			return nil, err
		}
		rows, err := getter.GetMany(r.Context(), issueops.GetManyRequest{IDs: targets})
		if err != nil {
			return nil, err
		}
		if len(rows.Issues) > 0 {
			result["targets"] = rows.Issues
		}
	}
	return result, nil
}

type desiredRawFlags struct{ issueops.BlockingAnnotator }

func (a desiredRawFlags) AnnotateBlocking(ctx context.Context, req issueops.BlockingRequest) (issueops.BlockingResult, error) {
	req.IsBlockedColumn = true
	return a.BlockingAnnotator.AnnotateBlocking(ctx, req)
}

func (s *Server) bdpDesiredClaimNext(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	var req issueops.ReadyRequest
	if err := c.decode("options", &req); err != nil {
		return nil, err
	}
	claimer, err := s.readyClaimer(r)
	if err != nil {
		return nil, err
	}
	result, err := claimer.ClaimNext(r.Context(), issueops.ClaimNextRequest{Actor: actor, Filter: req})
	if err != nil {
		return nil, err
	}
	if result.Claimed == nil {
		return []*types.IssueWithCounts{}, nil
	}
	return []*types.IssueWithCounts{result.Claimed}, nil
}

func (s *Server) desiredExplanation(r *http.Request, page issueops.IssuePage) (any, error) {
	ctx := r.Context()
	lister, err := s.blockedLister(r)
	if err != nil {
		return nil, err
	}
	blocked, err := lister.ListBlocked(ctx, issueops.BlockedRequest{})
	if err != nil {
		return nil, err
	}
	detector, err := s.cycleDetector(r)
	if err != nil {
		return nil, err
	}
	report, err := detector.DetectCycles(ctx, issueops.DetectCyclesRequest{})
	if err != nil {
		return nil, err
	}
	var cycles [][]*types.Issue
	for _, cycle := range report.Cycles {
		var members []*types.Issue
		for _, m := range cycle.Members {
			if m.Issue == nil {
				m.Issue = &types.Issue{ID: m.ID}
			}
			members = append(members, m.Issue)
		}
		cycles = append(cycles, members)
	}
	counts := map[string]*types.DependencyCounts{}
	var ids []string
	var issues []*types.Issue
	for _, row := range page.Items {
		ids = append(ids, row.ID)
		issues = append(issues, row.Issue)
		counts[row.ID] = &types.DependencyCounts{DependencyCount: row.DependencyCount, DependentCount: row.DependentCount}
	}
	deps := map[string][]*types.Dependency{}
	var targets []string
	for _, b := range blocked.Items {
		targets = append(targets, b.BlockedBy...)
	}
	if len(ids) > 0 {
		edges, err := s.edgeReader(r)
		if err != nil {
			return nil, err
		}
		records, err := edges.ReadEdges(ctx, issueops.EdgeReadRequest{IDs: ids})
		if err != nil {
			return nil, err
		}
		for _, a := range records.Anchors {
			deps[a.ID] = a.Edges
			for _, edge := range a.Edges {
				if edge != nil {
					targets = append(targets, edge.DependsOnID)
				}
			}
		}
	}
	blockers := map[string]*types.Issue{}
	if len(targets) > 0 {
		getter, err := s.batchGetter(r)
		if err != nil {
			return nil, err
		}
		rows, err := getter.GetMany(ctx, issueops.GetManyRequest{IDs: targets})
		if err != nil {
			return nil, err
		}
		for _, row := range rows.Issues {
			blockers[row.ID] = row
		}
	}
	return types.BuildReadyExplanation(issues, blocked.Items, counts, deps, blockers, cycles), nil
}

func (s *Server) desiredGated(r *http.Request, reader issueops.Reader, page issueops.IssuePage) (any, error) {
	ctx := r.Context()
	unlimited := 0
	gates, err := reader.List(ctx, issueops.ListRequest{Status: "closed", IssueType: "gate", IncludeGates: true, Limit: &unlimited})
	if err != nil {
		return nil, err
	}
	hooked, err := reader.List(ctx, issueops.ListRequest{Status: "hooked", IncludeAllTypes: true, Limit: &unlimited})
	if err != nil {
		return nil, err
	}
	getter, err := s.batchGetter(r)
	if err != nil {
		return nil, err
	}
	relations, err := s.relations(r)
	if err != nil {
		return nil, err
	}
	edges, err := s.edgeReader(r)
	if err != nil {
		return nil, err
	}
	mol := issueops.MoleculeReader{BatchGetter: getter, Relations: relations, EdgeReader: edges}
	ids := []string{}
	ready := map[string]*types.Issue{}
	for _, row := range page.Items {
		ready[row.ID] = row.Issue
		ids = append(ids, row.ID)
	}
	for _, row := range hooked.Items {
		ids = append(ids, row.ID)
	}
	roots, err := issueops.MoleculeRoots(ctx, mol, ids)
	if err != nil {
		return nil, err
	}
	taken := map[string]bool{"": true}
	for _, row := range hooked.Items {
		taken[row.ID] = true
		taken[roots[row.ID]] = true
	}
	out := []map[string]any{}
	for _, gate := range gates.Items {
		steps, err := relations.Related(ctx, issueops.RelatedRequest{ID: gate.ID, Direction: issueops.RelationIn})
		if err != nil {
			return nil, err
		}
		for _, step := range steps {
			root := roots[step.ID]
			if ready[step.ID] == nil || taken[root] {
				continue
			}
			detail, err := reader.Get(ctx, issueops.GetRequest{ID: root})
			if err != nil {
				return nil, err
			}
			taken[root] = true
			out = append(out, map[string]any{"molecule_id": root, "molecule_title": detail.Title, "closed_gate": gate.Issue, "ready_step": ready[step.ID]})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["molecule_id"].(string) < out[j]["molecule_id"].(string) })
	return out, nil
}

func (s *Server) desiredThread(r *http.Request, rel issueops.Relations, id string) (any, error) {
	ctx := r.Context()
	seen := map[string]bool{id: true}
	for {
		up, err := rel.Related(ctx, issueops.RelatedRequest{ID: id, Direction: issueops.RelationOut, Types: []types.DependencyType{types.DepRepliesTo}})
		if err != nil {
			return nil, err
		}
		if len(up) == 0 || seen[up[0].ID] {
			break
		}
		id = up[0].ID
		seen[id] = true
	}
	getter, err := s.batchGetter(r)
	if err != nil {
		return nil, err
	}
	roots, err := getter.GetMany(ctx, issueops.GetManyRequest{IDs: []string{id}})
	if err != nil {
		return nil, err
	}
	if len(roots.Issues) != 1 {
		return nil, issueops.ErrNotFound
	}
	messages := roots.Issues
	replies := map[string]string{}
	seen = map[string]bool{id: true}
	for i := 0; i < len(messages); i++ {
		rows, err := rel.Related(ctx, issueops.RelatedRequest{ID: messages[i].ID, Direction: issueops.RelationIn, Types: []types.DependencyType{types.DepRepliesTo}})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if seen[row.ID] {
				continue
			}
			seen[row.ID] = true
			replies[row.ID] = messages[i].ID
			messages = append(messages, &row.Issue)
		}
	}
	return map[string]any{"root": messages[0], "messages": messages, "repliesTo": replies}, nil
}
