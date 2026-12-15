package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

func init() {
	bdpServedOps["issue/pruneSweep"] = (*Server).bdpLifecycleSweep
	bdpServedOps["issue/purgeSweep"] = (*Server).bdpLifecycleSweep
	bdpServedOps["issue/createBatch"] = (*Server).bdpCreateBatch
	bdpServedOps["issue/prunePreview"] = (*Server).bdpLifecycleSweep
	bdpServedOps["issue/purgePreview"] = (*Server).bdpLifecycleSweep
	bdpServedOps["issue/blockedMaintenance"] = (*Server).bdpBlockedMaintenance
	bdpServedOps["issue/createOne"] = (*Server).bdpCreateOne
	bdpServedOps["issue/createGraph"] = (*Server).bdpCreateGraph
	bdpServedOps["issue/deleteOne"] = (*Server).bdpLifecycleDelete
	for _, path := range []string{"issue/todo/done", "issue/human/dismiss", "issue/assign", "issue/promote", "issue/close", "issue/reopen", "issue/reclaim", "issue/updateOne"} {
		bdpServedOps[path] = (*Server).bdpLifecycleWrite
	}
}

// The experimental catalog accepts a single local target for each mutation.
// Refuse the entire call before writing if more than one target was supplied.
func (c *bdpPkgCall) writeID() (string, error) {
	if c.has("ref") {
		return c.localID()
	}
	var refs []bdpRef
	if err := c.decode("refs", &refs); err != nil {
		return "", err
	}
	if len(refs) != 1 || !refs[0].local(c.base) || refs[0].Rev != "" || refs[0].ID == "" {
		return "", bdpInvalid("refs", "supply one local id without a revision")
	}
	return refs[0].ID, nil
}

func (c *bdpPkgCall) lifecycleGuard() (*int64, error) {
	if !c.has("ifRevision") {
		return nil, nil
	}
	var token string
	if err := c.decode("ifRevision", &token); err != nil {
		return nil, err
	}
	rev, err := types.ParseRevisionToken(token)
	if err != nil {
		return nil, bdpInvalid("ifRevision", "expected a decimal revision token")
	}
	return &rev, nil
}

func (s *Server) bdpLifecycleWrite(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	if c.op.Path == "issue/reclaim" {
		var grace time.Duration
		if err := c.decode("graceNanos", &grace); err != nil {
			return nil, err
		}
		sweeper, err := s.leaseReclaimer(r)
		if err != nil {
			return nil, err
		}
		req := issueops.ReclaimRequest{Actor: actor, OlderThan: grace}
		for name, values := range map[string]*[]string{"ids": &req.Filter.IDs, "labels": &req.Filter.Labels, "assignees": &req.Filter.Assignees, "labelsAny": &req.Filter.LabelsAny, "excludeLabels": &req.Filter.ExcludeLabels} {
			if err := c.decode(name, values); err != nil {
				return nil, err
			}
			if c.has(name) && len(*values) == 0 {
				return nil, bdpInvalid(name, "empty scope would widen the sweep")
			}
			for _, v := range *values {
				if strings.TrimSpace(v) == "" {
					return nil, bdpInvalid(name, "blank scope value")
				}
			}
		}
		if err := c.decode("anyReplica", &req.Filter.AnyReplica); err != nil {
			return nil, err
		}
		if err := c.decode("dryRun", &req.DryRun); err != nil {
			return nil, err
		}
		result, err := sweeper.Reclaim(ctx, req)
		return result.Reclaimed, err
	}
	id, err := c.writeID()
	if err != nil {
		return nil, err
	}
	expected, err := c.lifecycleGuard()
	if err != nil {
		return nil, err
	}
	var force bool
	if err := c.decode("force", &force); err != nil {
		return nil, err
	}
	var reason, session, assignee string
	var priority int
	var claim bool
	for name, dest := range map[string]any{"reason": &reason, "session": &session, "assignee": &assignee, "priority": &priority, "claim": &claim} {
		if err := c.decode(name, dest); err != nil {
			return nil, err
		}
	}
	if claim && (expected != nil || c.has("ifStatus") || c.has("ifAssignee")) {
		return nil, bdpInvalid("claim", "guards are not supported on a claim")
	}
	if claim && !force && !c.has("priority") && !c.has("changes") {
		claimer, err := s.claimer(r)
		if err != nil {
			return nil, err
		}
		result, err := claimer.Claim(ctx, issueops.ClaimRequest{Actor: actor, IssueID: id})
		return []*issueops.Issue{result.Issue}, err
	}
	ops, err := s.lifecycle(r)
	if err != nil {
		return nil, err
	}
	switch c.op.Path {
	case "issue/todo/done", "issue/human/dismiss":
		// Match the legacy CloseIssue used by both shorthand commands.
		if c.op.Path == "issue/human/dismiss" {
			if reason != "" {
				reason = ": " + reason
			}
			reason = "Dismissed" + reason
		} else if reason == "" {
			reason = "Completed"
		}
		result, err := ops.Close(ctx, issueops.CloseRequest{Actor: actor, IssueID: id, Reason: reason, Force: true})
		if err != nil {
			return nil, err
		}
		if c.op.Path == "issue/human/dismiss" && !result.Changed {
			return nil, bdpInvalid("ref", "issue %s is already closed", id)
		}
		return result.Issue, nil
	case "issue/assign":
		patch := issueops.IssuePatch{Assignee: issueops.Field[string]{Set: true, Value: assignee}}
		result, err := ops.Update(ctx, issueops.UpdateRequest{Actor: actor, IssueID: id, Patch: patch, ExpectedVersion: expected, ForceAssigneeTransfer: force})
		return result.Issue, err
	case "issue/updateOne":
		req := issueops.UpdateRequest{Actor: actor, IssueID: id, Claim: claim, ExpectedVersion: expected}
		if c.has("priority") {
			req.Patch.Priority = issueops.Field[int]{Set: true, Value: priority}
		}
		if err := s.bdpUpdateChanges(r, c, &req); err != nil {
			return nil, err
		}
		req.ForceAssigneeTransfer = force && req.Patch.Assignee.Set && req.ExpectedAssignee == nil
		req.ForceNotesOverwrite = force && req.Patch.Notes.Set
		req.ForceClosePolicy = force
		req.ForceClaimBlocked = force && claim
		result, err := ops.Update(ctx, req)
		if err != nil {
			return nil, err
		}
		result.Issue.Dependencies = nil
		if claim {
			result.Issue.Comments = nil
			result.Issue.Labels = nil
		}
		return []*issueops.Issue{result.Issue}, nil
	case "issue/close":
		return s.bdpCloseFollowup(r, c, ops, issueops.CloseRequest{Actor: actor, IssueID: id, Reason: reason, Session: session, Force: force, ExpectedVersion: expected, AutoCloseMolecule: true})
	case "issue/reopen":
		result, err := ops.Reopen(ctx, issueops.ReopenRequest{Actor: actor, IssueID: id, Reason: reason, ExpectedVersion: expected})
		if err != nil {
			return nil, err
		}
		if !result.Changed {
			return []any{}, nil
		}
		result.Issue.Dependencies = nil
		return []*issueops.Issue{result.Issue}, nil
	case "issue/promote":
		reader, err := s.reader(r)
		if err != nil {
			return nil, err
		}
		commenter, err := s.commenter(r)
		if err != nil {
			return nil, err
		}
		result, err := issueops.Promote(ctx, issueops.PromoteRoles{Reader: reader, Lifecycle: ops, Commenter: commenter}, issueops.PromoteRequest{Actor: actor, IssueID: id, Reason: reason})
		if err != nil {
			return nil, err
		}
		if result.CommentErr != nil {
			return nil, bdpFail("internal-error", "promoted %s but its audit comment failed", id)
		}
		return result.Issue, nil
	}
	return nil, bdpFail("capability-not-supported", "unsupported lifecycle operation")
}

// A create's owner comes from the client's git identity. The actor always
// comes from the BDP provenance, including inside a graph.
func (s *Server) bdpCreateOne(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	row := &types.Issue{Status: types.StatusOpen, IssueType: types.TypeTask}
	var parent bdpRef
	var requested struct{ Kind, Value string }
	for name, dest := range map[string]any{"title": &row.Title, "type": &row.IssueType, "priority": &row.Priority, "owner": &row.Owner, "requestedId": &requested, "parent": &parent} {
		if err := c.decode(name, dest); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(row.Title) == "" {
		return nil, bdpInvalid("title", "supply a title")
	}
	if c.has("requestedId") {
		if requested.Kind != "exact" || requested.Value == "" || c.has("parent") {
			return nil, bdpInvalid("requestedId", "supply an exact id or a parent")
		}
		row.ID = requested.Value
	}
	if c.has("parent") && (parent.ID == "" || parent.Rev != "" || !parent.local(c.base)) {
		return nil, bdpInvalid("parent", "supply a local parent without a revision")
	}
	req := issueops.CreateRequest{Actor: actor, Issue: row, ParentID: parent.ID, DefaultPriority: !c.has("priority")}
	var noInherit, dry bool
	for name, dest := range map[string]any{"initial": row, "dependencies": &req.Dependencies, "waitsFor": &req.WaitsFor, "force": &req.ForceIDPrefix, "noInheritLabels": &noInherit, "dryRun": &dry} {
		if err := c.decode(name, dest); err != nil {
			return nil, err
		}
	}
	req.InheritLabelsFromParent = parent.ID != "" && !noInherit
	if dry {
		if req.DefaultPriority {
			row.Priority = issueops.DefaultCreatePriority
		}
		row.CreatedBy = actor
		if parent.ID != "" {
			reader, err := s.reader(r)
			if err != nil {
				return nil, err
			}
			parentRow, err := reader.Get(r.Context(), issueops.GetRequest{ID: parent.ID})
			if err != nil {
				return nil, err
			}
			if req.InheritLabelsFromParent {
				seen := make(map[string]bool)
				for _, label := range row.Labels {
					seen[label] = true
				}
				for _, label := range parentRow.Labels {
					if !seen[label] {
						row.Labels = append(row.Labels, label)
						seen[label] = true
					}
				}
			}
		}
		return row, nil
	}
	ops, err := s.lifecycle(r)
	if err != nil {
		return nil, err
	}
	result, err := ops.Create(r.Context(), req)
	if err != nil {
		return nil, err
	}
	return result.Issue, nil
}

// Graph plans are a closed subset of the CLI's JSON grammar. Create all
// nodes before resolving links so parents can appear after children. One
// batch applies the entire plan or rolls it back.
func (s *Server) bdpCreateGraph(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	var owner string
	if err := c.decode("owner", &owner); err != nil {
		return nil, err
	}
	var plan struct {
		Nodes []struct {
			Key, ID, Title, Description, Type, Owner, Assignee string
			Labels                                             []string
			Priority                                           *int
			ParentKey                                          string `json:"parent_key"`
			ParentID                                           string `json:"parent_id"`
		}
	}
	if err := c.decode("plan", &plan); err != nil {
		return nil, err
	}
	if len(plan.Nodes) == 0 {
		return nil, bdpInvalid("plan", "supply at least one node")
	}
	var force, ephemeral, noHistory bool
	if err := c.decode("force", &force); err != nil {
		return nil, err
	}
	if err := c.decode("ephemeral", &ephemeral); err != nil {
		return nil, err
	}
	if err := c.decode("noHistory", &noHistory); err != nil {
		return nil, err
	}
	if ephemeral && noHistory {
		return nil, bdpInvalid("noHistory", "ephemeral and noHistory are mutually exclusive")
	}
	req := issueops.ApplyBatchRequest{Actor: actor, ForceIDPrefix: force, Provenance: fmt.Sprintf("bd: graph-apply %d nodes", len(plan.Nodes))}
	for _, node := range plan.Nodes {
		if node.Key == "" || node.Title == "" {
			return nil, bdpInvalid("plan", "every node needs a key and title")
		}
		row := &types.Issue{ID: node.ID, Ephemeral: ephemeral, NoHistory: noHistory, Title: node.Title, Description: node.Description, Status: types.StatusOpen, IssueType: types.IssueType(node.Type).Normalize(), Assignee: node.Assignee, Owner: owner, CreatedBy: actor, Labels: node.Labels}
		if node.Type == "" {
			row.IssueType = types.TypeTask
		}
		if node.Owner != "" {
			row.Owner = node.Owner
		}
		if node.Priority != nil {
			row.Priority = *node.Priority
		}
		req.Items = append(req.Items, issueops.ApplyItem{Kind: issueops.ItemCreate, Create: &issueops.CreateItem{Key: node.Key, Issue: row, DefaultPriority: node.Priority == nil}})
	}
	for _, node := range plan.Nodes {
		if node.ParentKey == "" && node.ParentID == "" {
			continue
		}
		if node.ParentKey != "" && node.ParentID != "" {
			return nil, bdpInvalid("plan", "supply one parent per node")
		}
		edge := &issueops.DepAddItem{Source: issueops.Ref{Key: node.Key}, Target: issueops.Ref{Key: node.ParentKey, ID: node.ParentID}, Type: types.DepParentChild}
		req.Items = append(req.Items, issueops.ApplyItem{Kind: issueops.ItemDepAdd, DepAdd: edge})
	}
	applier, err := s.batchApplier(r)
	if err != nil {
		return nil, err
	}
	result, err := applier.ApplyBatch(r.Context(), req)
	if err != nil {
		return nil, err
	}
	return map[string]any{"ids": result.Keys}, nil
}

func (s *Server) bdpLifecycleDelete(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	var refs []bdpRef
	if err := c.decode("refs", &refs); err != nil {
		return nil, err
	}
	if len(refs) == 0 {
		return nil, bdpInvalid("refs", "supply local issue IDs")
	}
	ids := make([]string, 0, len(refs))
	for _, ref := range refs {
		if !ref.local(c.base) || ref.ID == "" || ref.Rev != "" {
			return nil, bdpInvalid("refs", "supply local unversioned IDs")
		}
		ids = append(ids, ref.ID)
	}
	expected, err := c.lifecycleGuard()
	if err != nil {
		return nil, err
	}
	var cascade bool
	if err := c.decode("cascade", &cascade); err != nil {
		return nil, err
	}
	var force, dryRun bool
	if err := c.decode("force", &force); err != nil {
		return nil, err
	}
	if err := c.decode("dryRun", &dryRun); err != nil {
		return nil, err
	}
	deleter, err := s.deleter(r)
	if err != nil {
		return nil, err
	}
	result, err := deleter.Delete(r.Context(), issueops.DeleteRequest{Actor: actor, IDs: ids, Cascade: cascade, ExpectedVersion: expected, Force: force, DryRun: dryRun || !force})
	if err != nil {
		return nil, err
	}
	report := map[string]any{
		"deleted": result.Deleted, "dependencies": result.Dependencies, "events": result.Events, "labels": result.Labels, "referencesUpdated": result.ReferencesUpdated, "dryRun": result.DryRun, "deletedIDs": result.DeletedIDs, "orphaned": result.Orphaned,
	}
	var details bool
	if err := c.decode("previewDetails", &details); err != nil {
		return nil, err
	}
	if details && result.DryRun {
		titles := map[string]string{}
		report["titles"] = titles
		if len(ids) == 1 && !cascade {
			reader, err := s.reader(r)
			if err != nil {
				return nil, err
			}
			row, err := reader.Get(r.Context(), issueops.GetRequest{ID: ids[0], IncludeDependents: true})
			if err != nil {
				return nil, err
			}
			titles[ids[0]] = row.Title
			connected := map[string]*types.Issue{}
			incoming := []*types.Issue{}
			for _, neighbor := range row.Dependencies {
				if neighbor != nil {
					connected[neighbor.ID] = &neighbor.Issue
				}
			}
			for _, neighbor := range row.Dependents {
				if neighbor != nil {
					connected[neighbor.ID] = &neighbor.Issue
					incoming = append(incoming, &neighbor.Issue)
				}
			}
			report["connected"] = connected
			report["incoming"] = incoming
			edges, err := s.edgeReader(r)
			if err != nil {
				return nil, err
			}
			records, err := edges.ReadEdges(r.Context(), issueops.EdgeReadRequest{IDs: ids})
			if err != nil {
				return nil, err
			}
			if len(records.Anchors) > 0 && len(records.Anchors[0].Edges) > 0 {
				report["edges"] = records.Anchors[0].Edges
			}
		} else {
			batch, err := s.batchGetter(r)
			if err != nil {
				return nil, err
			}
			all := append(append([]string{}, result.DeletedIDs...), result.Orphaned...)
			for len(all) > 0 {
				n := min(len(all), issueops.MaxGetManyIDs)
				rows, err := batch.GetMany(r.Context(), issueops.GetManyRequest{IDs: all[:n]})
				if err != nil {
					return nil, err
				}
				for _, row := range rows.Issues {
					if row != nil {
						titles[row.ID] = row.Title
					}
				}
				all = all[n:]
			}
		}
	}
	return report, nil
}

// Server-maintained blocked state has no remote repair operation. Advertise
// ownership explicitly so no client mistakes this answer for a repair.
func (s *Server) bdpBlockedMaintenance(_ *http.Request, _ *bdpPkgCall) (any, error) {
	return map[string]string{"maintainedBy": storage.BlockedMaintainedByServer}, nil
}

// Preview endpoints cannot delete, including when the caller did not
// explicitly request --dry-run. A live sweep requires both the unsafe
// operation and an affirmative force flag, with dryRun explicitly false.
func (s *Server) bdpLifecycleSweep(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	var force, dry, plane, ignore bool
	var age time.Duration
	req := issueops.SweepRequest{Actor: actor, Tier: issueops.SweepEphemeral, ProtectLiveDependents: true, DryRun: true}
	for name, dest := range map[string]any{"force": &force, "dryRun": &dry, "wispsPlane": &plane, "ignoreReferences": &ignore, "ageNanos": &age, "limit": &req.Limit, "pattern": &req.IDPattern, "retainIds": &req.RetainIDs} {
		if err := c.decode(name, dest); err != nil {
			return nil, err
		}
	}
	if c.op.Path == "issue/pruneSweep" || c.op.Path == "issue/purgeSweep" {
		if !force || dry || !c.has("dryRun") {
			return nil, bdpInvalid("force", "explicit confirmation required")
		}
		req.DryRun = false
	}
	if c.has("ageNanos") {
		if age <= 0 {
			return nil, bdpInvalid("ageNanos", "supply a positive age")
		}
		cutoff := time.Now().UTC().Add(-age)
		req.ClosedBefore = &cutoff
	}
	if strings.HasPrefix(c.op.Path, "issue/prune") {
		req.Tier = issueops.SweepDurable
		req.ProtectReferenced = !ignore
	} else if plane {
		req.Tier = issueops.SweepWispsPlane
	}
	if req.Tier != issueops.SweepEphemeral && req.IDPattern == "" && req.ClosedBefore == nil {
		return nil, bdpInvalid("pattern", "supply a pattern or cutoff")
	}
	role, err := s.sweeper(r)
	if err != nil {
		return nil, err
	}
	return role.Sweep(r.Context(), req)
}

// Mark only members actually present on the wire. Null clears the optional
// timestamps and external reference, and an empty replacement clears labels.
func bdpChange[T any](target *issueops.Field[T]) any {
	target.Set = true
	return &target.Value
}
func (s *Server) bdpUpdateChanges(r *http.Request, c *bdpPkgCall, req *issueops.UpdateRequest) error {
	for name, dest := range map[string]any{"ifAssignee": &req.ExpectedAssignee, "ifStatus": &req.ExpectedStatus} {
		if err := c.decode(name, dest); err != nil {
			return err
		}
	}
	var changes map[string]json.RawMessage
	if err := c.decode("changes", &changes); err != nil {
		return err
	}
	if len(changes) == 0 && !req.Patch.Priority.Set && !req.Claim {
		return bdpInvalid("changes", "no updates supplied")
	}
	p := &req.Patch
	for name, raw := range changes {
		var dest any
		switch name {
		case "title":
			dest = bdpChange(&p.Title)
		case "description":
			dest = bdpChange(&p.Description)
		case "design":
			dest = bdpChange(&p.Design)
		case "acceptance":
			dest = bdpChange(&p.AcceptanceCriteria)
		case "notes":
			dest = bdpChange(&p.Notes)
		case "appendNotes":
			dest = bdpChange(&p.AppendNotes)
		case "specId":
			dest = bdpChange(&p.SpecID)
		case "awaitId":
			dest = bdpChange(&p.AwaitID)
		case "closedBySession":
			dest = bdpChange(&p.ClosedBySession)
		case "assignee":
			dest = bdpChange(&p.Assignee)
		case "parentId":
			dest = bdpChange(&p.ParentID)
		case "status":
			dest = bdpChange(&p.Status)
		case "type":
			dest = bdpChange(&p.IssueType)
		case "estimate":
			dest = bdpChange(&p.EstimatedMinutes)
		case "externalRef":
			dest = bdpChange(&p.ExternalRef)
		case "dueAt":
			dest = bdpChange(&p.DueAt)
		case "deferUntil":
			dest = bdpChange(&p.DeferUntil)
		case "persistence":
			dest = bdpChange(&p.Persistence)
		case "setLabels":
			dest = bdpChange(&p.Labels.Replace)
		case "mergeMetadata":
			dest = bdpChange(&p.Metadata.Merge)

		case "addLabels":
			dest = &p.Labels.Add
		case "removeLabels":
			dest = &p.Labels.Remove
		case "setMetadata":
			dest = &p.Metadata.Set
		case "unsetMetadata":
			dest = &p.Metadata.Unset
		default:
			return bdpInvalid("changes", "unknown field %s", name)
		}
		if err := json.Unmarshal(raw, dest); err != nil {
			return bdpInvalid("changes", "invalid %s: %v", name, err)
		}
	}
	if p.Status.Set && !p.Status.Value.IsValid() || req.ExpectedStatus != nil && !req.ExpectedStatus.IsValid() {
		value, err := s.bdpStatuses(r, c)
		if err != nil {
			return err
		}
		statuses, ok := value.([]types.CustomStatus)
		if !ok || p.Status.Set && !p.Status.Value.IsValidWithCustomStatuses(statuses) || req.ExpectedStatus != nil && !req.ExpectedStatus.IsValidWithCustomStatuses(statuses) {
			return bdpInvalid("status", "unknown status")
		}
	}
	if p.DeferUntil.Set && p.DeferUntil.Value == nil && !p.Status.Set {
		reader, err := s.reader(r)
		if err != nil {
			return err
		}
		row, err := reader.Get(r.Context(), issueops.GetRequest{ID: req.IssueID})
		if err != nil {
			return err
		}
		if row.Status == types.StatusDeferred {
			p.Status = issueops.Field[types.Status]{Set: true, Value: types.StatusOpen}
			if req.ExpectedStatus == nil {
				deferred := types.StatusDeferred
				req.ExpectedStatus = &deferred
			}
		}
	}
	return nil
}

// The client parses the markdown. Only the normalized issue data and the
// version history message cross the wire, and the role owns atomicity.
func (s *Server) bdpCreateBatch(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	req := issueops.CreateBatchRequest{Actor: actor}
	var owner string
	var items []struct {
		Title        string
		Type         types.IssueType
		Priority     *int
		Initial      types.Issue
		Dependencies []issueops.CreateDependency
	}
	for name, dest := range map[string]any{"owner": &owner, "items": &items, "force": &req.ForceIDPrefix, "provenance": &req.Provenance} {
		if err := c.decode(name, dest); err != nil {
			return nil, err
		}
	}
	if len(items) == 0 {
		return nil, bdpInvalid("items", "empty create batch")
	}
	for _, item := range items {
		row := item.Initial
		row.Title = item.Title
		row.IssueType = item.Type
		row.CreatedBy = actor
		row.Owner = owner
		if item.Priority != nil {
			row.Priority = *item.Priority
		}
		req.Items = append(req.Items, issueops.BatchCreateItem{Issue: &row, Dependencies: item.Dependencies, DefaultPriority: item.Priority == nil})
	}
	creator, err := s.batchCreator(r)
	if err != nil {
		return nil, err
	}
	result, err := creator.CreateBatch(r.Context(), req)
	if err != nil {
		return nil, err
	}
	return result.Issues, nil
}

// Resolve every required role before closing. A failed follow-up reports the
// successful close and a warning so retrying never hides a committed write.
func (s *Server) bdpCloseFollowup(r *http.Request, c *bdpPkgCall, ops issueops.Lifecycle, req issueops.CloseRequest) (any, error) {
	var suggest, advance, noAuto bool
	for name, dest := range map[string]*bool{"suggestNext": &suggest, "continue": &advance, "noAuto": &noAuto} {
		if err := c.decode(name, dest); err != nil {
			return nil, err
		}
	}
	if req.ExpectedVersion != nil && (suggest || advance) {
		return nil, bdpInvalid("ifRevision", "cannot combine revision guards with follow-ups")
	}
	if noAuto && !advance {
		return nil, bdpInvalid("noAuto", "requires continue")
	}
	var stepper issueops.MoleculeStepper
	var relations issueops.Relations
	var err error
	if advance {
		stepper, err = s.moleculeStepper(r)
		if err != nil {
			return nil, err
		}
	}
	if suggest {
		relations, err = s.relations(r)
		if err != nil {
			return nil, err
		}
	}
	ctx := r.Context()
	result, err := ops.Close(ctx, req)
	if err != nil {
		return nil, err
	}
	result.Issue.Dependencies = nil
	if result.AutoClosedMolecule != nil {
		result.AutoClosedMolecule.Dependencies = nil
	}
	closed := []any{struct {
		*issueops.Issue
		AutoClosed *issueops.Issue `json:"auto_closed_molecule,omitempty"`
		Refusal    string          `json:"molecule_auto_close_refusal,omitempty"`
	}{result.Issue, result.AutoClosedMolecule, result.MoleculeAutoCloseRefusal}}
	if !suggest && !advance {
		return closed, nil
	}
	reply := map[string]any{"closed": closed}
	if suggest {
		rows, err := bdpUnblockedAfterClose(r, relations, req.IssueID)
		if err != nil {
			reply["warning"] = "could not compute newly unblocked issues"
		} else if len(rows) > 0 {
			reply["unblocked"] = rows
			return reply, nil
		}
	}
	if advance {
		next, err := stepper.Advance(ctx, issueops.AdvanceRequest{Actor: req.Actor, ClosedStepID: req.IssueID, AutoClaim: !noAuto})
		if err != nil {
			reply["warning"] = "could not advance to the next molecule step"
		} else if next.MoleculeID != "" {
			reply["advance"] = next
		}
	}
	return reply, nil
}

// Match the close suggestion rule across both planes. A live dependent is
// suggested only when no other blocks edge leads to an open blocker.
func bdpUnblockedAfterClose(r *http.Request, relations issueops.Relations, id string) ([]*types.Issue, error) {
	related := func(anchor string, direction issueops.RelationDirection) ([]*issueops.RelatedIssue, error) {
		return relations.Related(r.Context(), issueops.RelatedRequest{ID: anchor, Direction: direction, Types: []issueops.DependencyType{types.DepBlocks}})
	}
	active := func(row *issueops.RelatedIssue) bool {
		return row != nil && row.Status != types.StatusClosed && row.Status != types.StatusPinned
	}
	candidates, err := related(id, issueops.RelationIn)
	if err != nil {
		return nil, err
	}
	var out []*types.Issue
	for _, candidate := range candidates {
		if !active(candidate) {
			continue
		}
		blockers, err := related(candidate.ID, issueops.RelationOut)
		if err != nil {
			return nil, err
		}
		blocked := false
		for _, blocker := range blockers {
			if active(blocker) && blocker.ID != id {
				blocked = true
				break
			}
		}
		if !blocked {
			out = append(out, &candidate.Issue)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
