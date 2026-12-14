package httpapi

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/depid"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// The catalog-driven call layer (OPS-1506, slice 1). [EXPERIMENTAL]
//
// bd serve serves the stdlib and issue operations of a callables catalog at
// their own member addresses, POST /v-bdp/sys/packages/<package>/<name>/-/call
// (gastownhall/bdp#727's member address), beside the asbuilt tunnel
// (bdp_call.go). Everything that is the same for every operation is driven by
// the catalog (internal/httpapi/bdpcatalog), never by code per operation:
//
//   - Routing. One mount per catalog operation this build implements
//     (bdpServedOps); an operation the catalog declares but bd does not
//     implement is not mounted, so it answers Core's unrouted
//     resource-not-found, as any absent operation does.
//   - Binding. The call's `arguments` are bound to the operation's declared
//     parameters: an argument the operation does not declare, a repeat, a
//     missing required parameter, or a value outside its parameter's type
//     (the catalog's Lumen type, lowered to JSON Schema over the catalog's
//     bundles) is refused invalid-parameter (core.lumen Appendix D.8,
//     d8-400) as a bare Problem: the operation never ran.
//   - Type-owned writes (bdp_dispatch.go): stdlib/create, stdlib/update and
//     stdlib/delete run the type's registered operation, and a registered
//     operation hands each ref to the operation its type registers.
//   - Answers. An implementation returns a value, which is the Reply's
//     `success`, or an error, which is the Reply's `fault`: a Core Problem at
//     the Core code bdpClassify maps it to.
//
// The catalog is asdesired's, vendored experimentally at a pinned commit of
// gastownhall/bdp#871 (bdpcatalog/experimental/asdesired/PIN). The RC5 repin
// (OPS-1491) replaces it with the checkpoint's catalog; nothing here names an
// operation, so a re-pin changes this layer's input, not its code.

// bdpPackagePrefix is the member address prefix of a package operation.
const bdpPackagePrefix = "sys/packages/"

// bdpPackageOp implements one catalog operation. It returns the Reply's
// success value, marshaled to JSON, or an error that faults the call.
type bdpPackageOp func(s *Server, r *http.Request, c *bdpPkgCall) (any, error)

// bdpServedOps are the catalog operations this build implements, by catalog
// path. The slices that implement them register here.
var bdpServedOps = map[string]bdpPackageOp{
	"issue/gate/createHuman":   (*Server).bdpCreateGate,
	"issue/gate/show":          (*Server).bdpGateAction,
	"issue/gate/wait":          (*Server).bdpGateAction,
	"issue/gate/resolve":       (*Server).bdpGateAction,
	"issue/gate/record":        (*Server).bdpGateAction,
	"issue/gate/open":          (*Server).bdpGateRows,
	"issue/gate/inspect":       (*Server).bdpGateRows,
	"issue/gate/pending":       (*Server).bdpGateRows,
	"ops/ping":                 (*Server).bdpPing,
	"ops/config/unset":         (*Server).bdpConfigUnset,
	"ops/config/set":           (*Server).bdpConfigSet,
	"ops/config/get":           (*Server).bdpConfigGet,
	"ops/config/list":          (*Server).bdpConfigList,
	"stdlib/types":             (*Server).bdpTypes,
	"issue/countFiltered":      (*Server).bdpCountFiltered,
	"issue/summary":            (*Server).bdpSummary,
	"issue/label/removePrefix": (*Server).bdpRemovePrefix,
	"stdlib/count":             (*Server).bdpCount,
	"stdlib/comment":           (*Server).bdpComment,
	"stdlib/label/add":         (*Server).bdpLabelEdit,
	"stdlib/label/remove":      (*Server).bdpLabelEdit,
	"stdlib/comments":          (*Server).bdpComments,
	"stdlib/show":              (*Server).bdpShowMany,
	"stdlib/label/list":        (*Server).bdpLabelList,
	"stdlib/label/listAll":     (*Server).bdpLabelListAll,
	"issue/status":             (*Server).bdpStatus,
	"issue/dep/add":            (*Server).bdpDepAdd,
	"stdlib/link":              (*Server).bdpDepAdd,
	"issue/dep/remove":         (*Server).bdpDepRemove,
	"issue/heartbeat":          (*Server).bdpHeartbeat,
	"issue/setState":           (*Server).bdpSetState,
	"issue/state":              (*Server).bdpIssueState,
	"issue/mol/progress":       (*Server).bdpMolProgress,
	"memory/forget":            (*Server).bdpForget,
	"memory/recall":            (*Server).bdpRecall,
	"issue/statuses":           (*Server).bdpStatuses,
	"issue/stateList":          (*Server).bdpLabelList,
	"memory/listValues":        (*Server).bdpMemoryValues,
	"memory/store":             (*Server).bdpStoreMemory,
	"memory/memories":          (*Server).bdpMemories,
}

// Probe the database even when the workspace is empty. Reaching the HTTP
// listener alone says nothing about the availability of the store.
func (s *Server) bdpPing(r *http.Request, _ *bdpPkgCall) (any, error) {
	rd, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	limit := 1
	start := time.Now()
	if _, err := rd.List(r.Context(), issueops.ListRequest{
		AllFlag: true, IncludeAllTypes: true, SkipCounts: true, Limit: &limit,
	}); err != nil {
		return nil, err
	}
	return map[string]any{"status": "ok", "timings": map[string]int64{"query": time.Since(start).Milliseconds()}}, nil
}

// ConfigEntry requires a string value and has no redacted arm. Fail the
// entire request if the HTTP disclosure policy withholds a value.
type bdpConfigEntry struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

func (s *Server) bdpConfigGet(r *http.Request, c *bdpPkgCall) (any, error) {
	var key string
	if err := c.decode("key", &key); err != nil {
		return nil, err
	}
	if strings.TrimSpace(key) == "" || strings.ContainsFunc(key, isControlChar) {
		return nil, bdpInvalid("key", "supply a nonblank key without control characters")
	}
	if wireSetting(key, "").Redacted {
		return nil, bdpFail("capability-not-supported", "ConfigEntry cannot represent a withheld value")
	}
	settings, err := s.workspaceConfig(r)
	if err != nil {
		return nil, err
	}
	result, err := settings.GetSetting(r.Context(), issueops.GetSettingRequest{Key: key})
	if err != nil {
		return nil, err
	}
	entry := wireSetting(result.Key, result.Value)
	if entry.Key != key || entry.Value == nil {
		return nil, bdpFail("capability-not-supported", "ConfigEntry requires an available value")
	}
	return bdpConfigEntry{Key: key, Value: *entry.Value}, nil
}

func (s *Server) bdpConfigSet(r *http.Request, c *bdpPkgCall) (any, error) {
	var key, value string
	if err := c.decode("key", &key); err != nil {
		return nil, err
	}
	if err := c.decode("value", &value); err != nil {
		return nil, err
	}
	if c.has("forceGitTracked") || !config.CatalogSettingWritable(key, value) {
		return nil, bdpFail("capability-not-supported", "config set requires a non-secret database setting with a nonempty value")
	}
	settings, err := s.workspaceConfig(r)
	if err != nil {
		return nil, err
	}
	result, err := settings.SetSetting(r.Context(), issueops.SetSettingRequest{Key: key, Value: value})
	if err != nil {
		return nil, err
	}
	entry := wireSetting(result.Key, result.Value)
	if result.Key != key || entry.Value == nil {
		return nil, bdpFail("internal-error", "cannot represent the stored setting")
	}
	return bdpConfigEntry{Key: result.Key, Value: *entry.Value}, nil
}

func (s *Server) bdpConfigUnset(r *http.Request, c *bdpPkgCall) (any, error) {
	var key string
	if err := c.decode("key", &key); err != nil {
		return nil, err
	}
	if !config.CatalogSettingRemovable(key) || strings.ContainsFunc(key, isControlChar) {
		return nil, bdpFail("capability-not-supported", "config unset requires a non-secret database setting")
	}
	settings, err := s.workspaceConfig(r)
	if err != nil {
		return nil, err
	}
	if !issueops.ReportsSettingRemoval(settings) {
		return nil, bdpFail("capability-not-supported", "config unset requires a storage removal count")
	}
	result, err := settings.UnsetSetting(r.Context(), issueops.UnsetSettingRequest{Key: key})
	if err != nil {
		return nil, err
	}
	if result.Key != key || result.Removed == nil {
		return nil, bdpFail("internal-error", "invalid setting removal result")
	}
	return map[string]any{"key": key, "removed": *result.Removed}, nil
}

func (s *Server) bdpConfigList(r *http.Request, _ *bdpPkgCall) (any, error) {
	settings, err := s.workspaceConfig(r)
	if err != nil {
		return nil, err
	}
	result, err := settings.ListSettings(r.Context(), issueops.ListSettingsRequest{})
	if err != nil {
		return nil, err
	}
	entries := make([]bdpConfigEntry, 0, len(result.Settings))
	for key, value := range result.Settings {
		entry := wireSetting(key, value)
		if entry.Value == nil {
			return nil, bdpFail("capability-not-supported", "ConfigEntry requires an available value for every setting")
		}
		entries = append(entries, bdpConfigEntry{Key: key, Value: *entry.Value})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Key < entries[j].Key })
	return entries, nil
}

// Without a predicate stdlib/count includes both planes. Push the native
// CLI's durable-only predicate down to Counter. Never widen an unsupported
// predicate into an unfiltered count.
func (s *Server) bdpCount(r *http.Request, c *bdpPkgCall) (any, error) {
	if c.has("groupBy") {
		return nil, bdpInvalid("groupBy", "grouped counts are not supported")
	}
	req := issueops.CountRequest{IncludeEphemeral: true}
	if c.has("where") {
		var expr struct {
			Kind      string
			Condition struct {
				Kind  string
				Field []string
				Op    string
				Value string
			}
		}
		dec := json.NewDecoder(bytes.NewReader(c.args["where"]))
		dec.DisallowUnknownFields()
		err := dec.Decode(&expr)
		test := expr.Condition
		if err != nil || expr.Kind != "cond" || test.Kind != "compare" || len(test.Field) != 1 ||
			test.Field[0] != "storageClass" || test.Op != "eq" || test.Value != "durable" {
			return nil, bdpInvalid("where", "only storageClass = durable is supported")
		}
		req.IncludeEphemeral = false
	}
	counter, err := s.counter(r)
	if err != nil {
		return nil, err
	}
	result, err := counter.Count(r.Context(), req)
	if err != nil {
		return nil, err
	}
	return map[string]int64{"total": result.Total}, nil
}

func (c *bdpPkgCall) localID() (string, error) {
	var ref bdpRef
	if err := c.decode("ref", &ref); err != nil {
		return "", err
	}
	if !ref.local(c.base) || ref.ID == "" || ref.Rev != "" {
		return "", bdpInvalid("ref", "supply a local id without a revision")
	}
	return ref.ID, nil
}

func (s *Server) bdpMolProgress(r *http.Request, c *bdpPkgCall) (any, error) {
	id, err := c.localID()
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
	reader := issueops.MoleculeReader{BatchGetter: getter, Relations: relations, EdgeReader: edges}
	stats, err := issueops.ReadMoleculeProgress(r.Context(), reader, id)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"molecule": bdpRepID{ID: stats.MoleculeID}, "title": stats.MoleculeTitle,
		"total": stats.Total, "completed": stats.Completed, "inProgress": stats.InProgress,
	}
	if stats.CurrentStepID != "" {
		out["current"] = bdpRepID{ID: stats.CurrentStepID}
	}
	if stats.FirstClosed != nil {
		out["firstClosedAt"] = stats.FirstClosed.UTC()
	}
	if stats.LastClosed != nil {
		out["lastClosedAt"] = stats.LastClosed.UTC()
	}
	return out, nil
}

// A detail read finds both durable issues and wisps, including their sorted
// labels and, when requested, full comments. A batch read omits these.
func (s *Server) bdpReadDetails(r *http.Request, c *bdpPkgCall, includeComments bool) (*issueops.IssueDetails, error) {
	id, err := c.localID()
	if err != nil {
		return nil, err
	}
	rd, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	return rd.Get(r.Context(), issueops.GetRequest{ID: id, IncludeComments: includeComments})
}

type bdpCommentBody struct {
	Target bdpRepID `json:"target"`
	Body   string   `json:"body"`
	Author string   `json:"author"`
}
type bdpCommentRep struct {
	ID        bdpRepID       `json:"id"`
	Type      string         `json:"type"`
	Body      bdpCommentBody `json:"body"`
	CreatedAt time.Time      `json:"createdAt"`
}

func (s *Server) bdpComment(r *http.Request, c *bdpPkgCall) (any, error) {
	var target bdpRef
	var body string
	if err := c.decode("target", &target); err != nil {
		return nil, err
	}
	if err := c.decode("body", &body); err != nil {
		return nil, err
	}
	if !target.local(c.base) || target.Rev != "" || target.ID == "" {
		return nil, bdpInvalid("target", "supply a local id without a revision")
	}
	if strings.TrimSpace(body) == "" {
		return nil, bdpInvalid("body", "comment text cannot be blank")
	}
	author, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	if c.has("author") {
		if err := c.decode("author", &author); err != nil {
			return nil, err
		}
		if strings.TrimSpace(author) == "" {
			return nil, bdpInvalid("author", "empty author")
		}
	}
	commenter, err := s.commenter(r)
	if err != nil {
		return nil, err
	}
	result, err := commenter.AddComment(r.Context(), issueops.AddCommentRequest{IssueID: target.ID, Author: author, Text: body})
	if err != nil {
		return nil, err
	}
	comment := result.Comment
	return bdpCommentRep{
		ID:        bdpRepID{ID: comment.ID},
		Type:      "stdlib/comment",
		Body:      bdpCommentBody{Target: bdpRepID{ID: comment.IssueID}, Body: comment.Text, Author: comment.Author},
		CreatedAt: comment.CreatedAt.UTC(),
	}, nil
}

// bdpComments preserves the issue reader's order and the identity, author
// and original timestamp of each comment.
func (s *Server) bdpComments(r *http.Request, c *bdpPkgCall) (any, error) {
	details, err := s.bdpReadDetails(r, c, true)
	if err != nil {
		return nil, err
	}
	result := make([]bdpCommentRep, 0, len(details.Comments))
	for _, comment := range details.Comments {
		result = append(result, bdpCommentRep{
			ID:        bdpRepID{ID: comment.ID},
			Type:      "stdlib/comment",
			Body:      bdpCommentBody{Target: bdpRepID{ID: details.ID}, Body: comment.Text, Author: comment.Author},
			CreatedAt: comment.CreatedAt.UTC(),
		})
	}
	return result, nil
}

// Update reports one changed bit for the entire patch. It can attribute
// that change to exactly one label without a racy pre-read.
func (s *Server) bdpLabelEdit(r *http.Request, c *bdpPkgCall) (any, error) {
	var refs []bdpRef
	var labels []string
	if err := c.decode("refs", &refs); err != nil {
		return nil, err
	}
	if err := c.decode("labels", &labels); err != nil {
		return nil, err
	}
	if len(refs) != 1 || len(labels) != 1 {
		return nil, bdpFail("capability-not-supported", "supply exactly one issue and one label")
	}
	ref, label := refs[0], labels[0]
	if !ref.local(c.base) || ref.Rev != "" || ref.ID == "" {
		return nil, bdpInvalid("refs", "supply a local id without a revision")
	}
	if label == "" || strings.TrimSpace(label) != label || strings.Contains(label, ",") {
		return nil, bdpInvalid("labels", "supply one nonempty label")
	}
	actor, err := bdpActor(r)
	if err != nil {
		return nil, err
	}
	var patch issueops.IssuePatch
	change := "removed"
	if c.op.Path == "stdlib/label/add" {
		if strings.HasPrefix(label, "provides:") {
			return nil, bdpInvalid("labels", "provides: labels are reserved")
		}
		patch.Labels.Add = labels
		change = "added"
	} else {
		patch.Labels.Remove = labels
	}
	lifecycle, err := s.lifecycle(r)
	if err != nil {
		return nil, err
	}
	result, err := lifecycle.Update(r.Context(), issueops.UpdateRequest{Actor: actor, IssueID: ref.ID, Patch: patch})
	if err != nil {
		return nil, err
	}
	if !result.Changed {
		change = "unchanged"
	}
	return []map[string]any{{"target": bdpRepID{ID: result.Issue.ID}, "label": label, "change": change}}, nil
}

func (s *Server) bdpReadLabels(r *http.Request, c *bdpPkgCall) ([]string, error) {
	details, err := s.bdpReadDetails(r, c, false)
	if err != nil {
		return nil, err
	}
	if details.Labels == nil {
		return []string{}, nil
	}
	return details.Labels, nil
}

func (s *Server) bdpLabelList(r *http.Request, c *bdpPkgCall) (any, error) {
	return s.bdpReadLabels(r, c)
}

// Count labels over the same live resources as enumerate, in bounded pages
// with bulk label hydration instead of a separate Get per issue.
func (s *Server) bdpLabelListAll(r *http.Request, _ *bdpPkgCall) (any, error) {
	rd, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	limit := bdpMaxLimit
	req := issueops.ListRequest{
		AllFlag: true, IncludeAllTypes: true, SkipCounts: true,
		SortBy: string(orderCreated), Limit: &limit,
	}
	counts := make(map[string]int)
	for {
		page, err := rd.List(r.Context(), req)
		if err != nil {
			return nil, err
		}
		for _, item := range page.Items {
			for _, label := range item.Labels {
				counts[label]++
			}
		}
		if !page.HasMore {
			break
		}
		if len(page.Items) == 0 {
			return nil, fmt.Errorf("label list: empty nonterminal page")
		}
		last := page.Items[len(page.Items)-1]
		req.AfterCreatedAt, req.AfterID = &last.CreatedAt, last.ID
	}
	type labelCount struct {
		Label string `json:"label"`
		Count int    `json:"count"`
	}
	result := make([]labelCount, 0, len(counts))
	for label, count := range counts {
		result = append(result, labelCount{Label: label, Count: count})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Label < result[j].Label })
	return result, nil
}

func (s *Server) bdpStatus(r *http.Request, c *bdpPkgCall) (any, error) {
	if len(c.args) != 0 {
		return nil, bdpFail("capability-not-supported", "only unfiltered workspace statistics are supported")
	}
	reporter, err := s.statsReporter(r)
	if err != nil {
		return nil, err
	}
	result, err := reporter.Stats(r.Context(), issueops.StatsRequest{})
	if err != nil {
		return nil, err
	}
	stats := result.Summary
	// Stats counts exact status labels on the durable plane. The pinned
	// flag and the graph's blocked count overlap those labels. Neither
	// can fill gaps left by custom or other unreported statuses.
	if stats.OpenIssues+stats.InProgressIssues+stats.ClosedIssues+stats.DeferredIssues != stats.TotalIssues {
		return nil, bdpFail("capability-not-supported", "status breakdown is incomplete for this workspace")
	}
	if stats.ReadyIssues == nil || stats.BlockedIssues == nil {
		return nil, bdpFail("internal-error", "workspace statistics omitted the blocking counts")
	}
	return map[string]any{
		"total":    stats.TotalIssues,
		"byStatus": map[string]int{"open": stats.OpenIssues, "in_progress": stats.InProgressIssues, "closed": stats.ClosedIssues, "deferred": stats.DeferredIssues},
		"ready":    *stats.ReadyIssues, "blocked": *stats.BlockedIssues, "pinned": stats.PinnedIssues,
		"epicsCloseable": stats.EpicsEligibleForClosure, "gates": stats.GateIssues, "templates": stats.TemplateIssues,
		"averageLeadTimeHours": stats.AverageLeadTime,
	}, nil
}

func bdpDependencyRequest(r *http.Request, c *bdpPkgCall) (issueops.DependencyEdge, string, error) {
	var req issueops.DependencyEdge
	for _, name := range []string{"source", "target"} {
		var ref bdpRef
		if err := c.decode(name, &ref); err != nil {
			return req, "", err
		}
		if !ref.local(c.base) || ref.ID == "" || ref.Rev != "" || strings.HasPrefix(ref.ID, "external:") {
			return req, "", bdpInvalid(name, "supply a local issue id without a revision")
		}
		if name == "source" {
			req.IssueID = ref.ID
		} else {
			req.DependsOnID = ref.ID
		}
	}
	actor, err := bdpActorOr(r, "")
	return req, actor, err
}

func (s *Server) bdpDepAdd(r *http.Request, c *bdpPkgCall) (any, error) {
	if c.has("file") || c.has("noCycleCheck") {
		return nil, bdpFail("capability-not-supported", "only single edges with cycle checks are supported")
	}
	if c.has("type") {
		var kind string
		if err := c.decode("type", &kind); err != nil {
			return nil, err
		}
		if kind != string(issueops.DepBlocks) {
			return nil, bdpFail("capability-not-supported", "only blocks dependencies are supported")
		}
	}
	edge, actor, err := bdpDependencyRequest(r, c)
	if err != nil {
		return nil, err
	}
	edge.Type = issueops.DepBlocks
	editor, err := s.dependencyEditor(r)
	if err != nil {
		return nil, err
	}
	result, err := editor.AddDependencies(r.Context(), issueops.AddDependenciesRequest{Actor: actor, Edges: []issueops.DependencyEdge{edge}})
	if err != nil {
		return nil, err
	}
	if len(result.Added) != 1 || result.Added[0] != edge {
		return nil, fmt.Errorf("dependency editor returned a mismatched edge")
	}
	// Use the same natural key as the dependencies table, including on
	// idempotent adds. The actor of this call need not be the creator.
	id := bdpRepID{ID: depid.New(edge.IssueID, edge.DependsOnID)}
	endpoints := map[string]any{"source": bdpRepID{ID: edge.IssueID}, "target": bdpRepID{ID: edge.DependsOnID}}
	if c.op.Path == "stdlib/link" {
		endpoints["edge"], endpoints["type"] = id, "issue/Blocks"
		return endpoints, nil
	}
	return map[string]any{"id": id, "type": "issue/Blocks", "body": endpoints}, nil
}

func (s *Server) bdpDepRemove(r *http.Request, c *bdpPkgCall) (any, error) {
	edge, actor, err := bdpDependencyRequest(r, c)
	if err != nil {
		return nil, err
	}
	req := issueops.RemoveDependencyRequest{Actor: actor, IssueID: edge.IssueID, DependsOnID: edge.DependsOnID}
	editor, err := s.dependencyEditor(r)
	if err != nil {
		return nil, err
	}
	result, err := editor.RemoveDependency(r.Context(), req)
	if err != nil {
		return nil, err
	}
	// Like memory/forget, distinguish an absent resource from an
	// actual deletion. DeleteResult has no "removed" field.
	if !result.Removed {
		return nil, bdpFail("resource-not-found", "dependency not found")
	}
	return map[string]any{"cascaded": []bdpRepID{}, "dryRun": false}, nil
}

func (s *Server) bdpHeartbeat(r *http.Request, c *bdpPkgCall) (any, error) {
	if c.has("ttl") {
		return nil, bdpFail("capability-not-supported", "heartbeat does not accept a custom lease length on this route")
	}
	id, err := c.localID()
	if err != nil {
		return nil, err
	}
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	// Resolve both roles before changing the lease. The catalog returns
	// the issue, not just the lease timestamps in HeartbeatResult.
	reader, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	h, err := s.heartbeater(r)
	if err != nil {
		return nil, err
	}
	result, err := h.Heartbeat(r.Context(), issueops.HeartbeatRequest{Actor: actor, IssueID: id})
	if err != nil {
		return nil, err
	}
	d, err := reader.Get(r.Context(), issueops.GetRequest{ID: id})
	if err != nil {
		return nil, err
	}
	if d.ID != result.IssueID || d.HeartbeatAt == nil || !d.HeartbeatAt.Equal(result.HeartbeatAt) ||
		d.LeaseExpiresAt == nil || !d.LeaseExpiresAt.Equal(result.LeaseExpiresAt) {
		return nil, errors.New("heartbeat succeeded but the lease changed before it could be read")
	}
	return bdpRepOf(&d.Issue), nil
}

func (s *Server) bdpSetState(r *http.Request, c *bdpPkgCall) (any, error) {
	var assignment, reason string
	if err := c.decode("assignment", &assignment); err != nil {
		return nil, err
	}
	dimension, value, ok := strings.Cut(assignment, "=")
	if !ok || dimension == "" || value == "" {
		return nil, bdpInvalid("assignment", "expected <dimension>=<value>")
	}
	if c.has("reason") {
		if err := c.decode("reason", &reason); err != nil {
			return nil, err
		}
	}
	actor, err := bdpActor(r)
	if err != nil {
		return nil, err
	}
	details, err := s.bdpReadDetails(r, c, false)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"issue": bdpRepID{ID: details.ID}, "dimension": dimension, "after": value}
	old, event := details.StateEvent(dimension, value, reason)
	if old != "" {
		result["before"] = old
	}
	if event == nil {
		return result, nil
	}
	lifecycle, err := s.lifecycle(r)
	if err != nil {
		return nil, err
	}
	// Match bd set-state's ordering and transaction boundaries. A failed
	// event must never change labels. The swap removes all competing values.
	created, err := lifecycle.Create(r.Context(), issueops.CreateRequest{
		Actor: actor, Issue: event, ParentID: details.ID,
	})
	if err != nil {
		return nil, err
	}
	_, err = lifecycle.Update(r.Context(), issueops.UpdateRequest{
		Actor: actor, IssueID: details.ID, AllowTemplate: true,
		Patch: issueops.IssuePatch{Labels: issueops.LabelPatch{
			RemovePrefixes: []string{dimension + ":"}, Add: []string{dimension + ":" + value},
		}},
	})
	if err != nil {
		return nil, err
	}
	result["event"] = bdpRepID{ID: created.Issue.ID}
	return result, nil
}

func (s *Server) bdpIssueState(r *http.Request, c *bdpPkgCall) (any, error) {
	var dimension string
	if err := c.decode("dimension", &dimension); err != nil {
		return nil, err
	}
	labels, err := s.bdpReadLabels(r, c)
	if err != nil {
		return nil, err
	}
	for _, label := range labels {
		if value, ok := strings.CutPrefix(label, dimension+":"); ok {
			return value, nil
		}
	}
	// The catalog returns non-null text. Match bd's empty lookup value.
	return "", nil
}

// bdpPackageOps is the operation table this server serves: Config's
// override when a test sets one, else bdpServedOps.
func (s *Server) bdpPackageOps() map[string]bdpPackageOp {
	if s.cfg.bdpOps != nil {
		return s.cfg.bdpOps
	}
	return bdpServedOps
}

// bdpCatalog is the catalog the call layer serves. A vendored catalog that
// does not load is a build defect, caught by bdpcatalog's own tests.
func bdpCatalog() *bdpcatalog.Catalog {
	c, err := bdpcatalog.Reflected()
	if err != nil {
		panic("httpapi: the vendored asdesired catalog does not load: " + err.Error())
	}
	return c
}

// reflectedBindings is shared by the router and discovery. Use only mounted
// Go implementations. Multiple forms retain their own typed package paths.
// Never infer a write operation from an ambiguous binding or catalog order.
func (s *Server) reflectedBindings() []ReflectedCommand {
	if len(s.cfg.ReflectedCommands) == 0 {
		return nil
	}
	bindings := map[string][]string{}
	ops := s.bdpPackageOps()
	for _, op := range bdpCatalog().Ops() {
		if ops[op.Path] != nil && op.CLI != "" {
			bindings["bd "+op.CLI] = append(bindings["bd "+op.CLI], op.Path)
		}
	}
	primary := map[string]string{"bd create": "issue/createOne", "bd dep add": "issue/dep/add", "bd show": "issue/show", "bd memories": "memory/listValues", "bd prune": "issue/prunePreview", "bd purge": "issue/purgePreview"}
	rows := append([]ReflectedCommand(nil), s.cfg.ReflectedCommands...)
	for i := range rows {
		c := &rows[i]
		c.Binding = ""
		c.Operations = nil
		if !c.Implemented || c.Status != "projected" || !c.Runnable {
			continue
		}
		c.Operations = bindings[c.Path]
		for _, op := range c.Operations {
			if want := primary[c.Path]; op == want || (want == "" && len(c.Operations) == 1) {
				c.Binding = op
				break
			}
		}
	}
	return rows
}

// bdpPackageMounts are one mount per served catalog operation, in the
// catalog's order. An implementation the catalog does not declare is a
// build defect.
func (s *Server) bdpPackageMounts() []mount {
	cat := bdpCatalog()
	ops := s.bdpPackageOps()
	var out []mount
	for _, op := range cat.Ops() {
		if ops[op.Path] == nil {
			continue
		}
		name := "bdpCall:" + bdpPackagePrefix + op.Path
		out = append(out, mount{
			pattern: "POST " + BDPMountPath + "/" + bdpPackagePrefix + op.Path + "/-/call",
			handler: s.bdpRoute(name, s.bdpPackageCall(op)),
			bdpOp:   name,
		})
	}
	// Reflected member names are first-class BDP call addresses. Bind the
	// original operation so validation, dispatch, attribution and write policy
	// are identical to the canonical route. No command-line execution.
	for _, cmd := range s.reflectedBindings() {
		if cmd.Binding == "" {
			continue
		}
		path := bdpPackagePrefix + strings.ReplaceAll(cmd.Path, " ", "/")
		name := "bdpCall:" + path
		out = append(out, mount{pattern: "POST " + BDPMountPath + "/" + path + "/-/call", handler: s.bdpRoute(name, s.bdpPackageCall(cat.Op(cmd.Binding))), bdpOp: name})
	}
	var stray []string
	for path := range ops {
		if cat.Op(path) == nil {
			stray = append(stray, path)
		}
	}
	if len(stray) > 0 {
		sort.Strings(stray)
		panic("httpapi: BDP operations the catalog does not declare: " + strings.Join(stray, ", "))
	}
	return out
}

// bdpPkgCall is one bound call: the operation and its arguments by name, each
// valid for its parameter's type.
type bdpPkgCall struct {
	op   *bdpcatalog.Operation
	args map[string]json.RawMessage
	// order is the argument names as the caller gave them.
	order []string
	// base is the scope's base URL as this request reached it.
	base string
}

// has reports whether the caller gave the argument.
func (c *bdpPkgCall) has(name string) bool {
	_, ok := c.args[name]
	return ok
}

// raw is the argument's JSON, or nil.
func (c *bdpPkgCall) raw(name string) json.RawMessage { return c.args[name] }

// decode unmarshals the argument into v; an absent argument leaves v alone.
func (c *bdpPkgCall) decode(name string, v any) error {
	raw, ok := c.args[name]
	if !ok {
		return nil
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return bdpInvalid(name, "%v", err)
	}
	return nil
}

// with is a copy of the call on op, with the arguments replaced.
func (c *bdpPkgCall) with(op *bdpcatalog.Operation, args map[string]json.RawMessage, order []string) *bdpPkgCall {
	return &bdpPkgCall{op: op, args: args, order: order, base: c.base}
}

// bdpPackageCall answers POST /v-bdp/sys/packages/<path>/-/call for op.
func (s *Server) bdpPackageCall(op *bdpcatalog.Operation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		req, ok := s.bdpReadCallRequest(w, r)
		if !ok {
			return
		}
		call, problem := bdpBind(op, req, bdpBase(r))
		if problem != "" {
			s.failBDP(w, r, "invalid-parameter", problem)
			return
		}
		value, err := s.bdpInvoke(r, call)
		s.bdpAnswer(w, r, req, value, err)
	}
}

// bdpReadCallRequest decodes a call's body as core.lumen#Request, refusing
// what the sync-only call layer cannot run. It answers the refusal itself.
func (s *Server) bdpReadCallRequest(w http.ResponseWriter, r *http.Request) (bdpCallRequest, bool) {
	var req bdpCallRequest
	if r.URL.Query().Get("mode") == "async" {
		s.failBDP(w, r, "invalid-parameter", "mode: this scope is sync-only (core.call.async is false)")
		return req, false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBDPCallBodyBytes))
	if err := dec.Decode(&req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.failBDP(w, r, "request-too-large", fmt.Sprintf("the call body is larger than %d bytes", int64(maxBDPCallBodyBytes)))
			return req, false
		}
		s.failBDP(w, r, "malformed-request", "the call body is not a Request: "+err.Error())
		return req, false
	}
	if req.Arguments == nil {
		s.failBDP(w, r, "malformed-request", "the call body names no arguments")
		return req, false
	}
	if req.Async {
		s.failBDP(w, r, "invalid-parameter", "async: this scope is sync-only (core.call.async is false)")
		return req, false
	}
	return req, true
}

// bdpBind binds a Request's arguments to op's parameters. A non-empty problem
// is why the call cannot run.
func bdpBind(op *bdpcatalog.Operation, req bdpCallRequest, base string) (*bdpPkgCall, string) {
	call := &bdpPkgCall{op: op, args: map[string]json.RawMessage{}, base: base}
	for _, a := range req.Arguments {
		p := op.Param(a.Name)
		if p == nil {
			return nil, fmt.Sprintf("%s declares no parameter %q", op.Path, a.Name)
		}
		if call.has(a.Name) {
			return nil, fmt.Sprintf("argument %q is given more than once", a.Name)
		}
		value := bytes.TrimSpace(a.Value)
		if len(value) == 0 {
			return nil, fmt.Sprintf("argument %q has no value", a.Name)
		}
		if err := op.Validate(p, value); err != nil {
			return nil, fmt.Sprintf("argument %q is not a %s: %v", a.Name, p.Type, err)
		}
		if p.Type == "Scope" {
			if problem := bdpLocalScope(a.Name, value, base); problem != "" {
				return nil, problem
			}
		}
		call.args[a.Name] = value
		call.order = append(call.order, a.Name)
	}
	for _, p := range op.Params {
		if !p.Required || call.has(p.Name) {
			continue
		}
		// OPEN(asdesired): every stdlib operation declares a required `scope:
		// Scope`, and the CLI fills it from --scope. A call that omits it is
		// read as Scope's `null` arm, this scope: refusing it would refuse
		// every client that, like bd's asbuilt calls, sends only what the
		// operation needs. Neither Core nor asdesired says whether a required
		// Scope may be omitted.
		if p.Type == "Scope" {
			continue
		}
		return nil, fmt.Sprintf("%s requires argument %q", op.Path, p.Name)
	}
	return call, ""
}

// bdpLocalScope accepts a Scope that names this scope: Scope's `null` arm,
// or this scope's own base URL. bd serve hosts one scope and forwards to
// none, so any other scope is a value it cannot honor (invalid-parameter).
func bdpLocalScope(name string, value json.RawMessage, base string) string {
	if string(value) == "null" {
		return ""
	}
	var url string
	if json.Unmarshal(value, &url) == nil && strings.TrimSuffix(url, "/") == base {
		return ""
	}
	return fmt.Sprintf("argument %q: this scope answers only for itself (null, or %s), not %s", name, base, value)
}

// bdpRef is a ref<T> on the wire: core.lumen#ResourceId.
type bdpRef struct {
	Scope json.RawMessage `json:"scope,omitempty"`
	ID    string          `json:"id"`
	Rev   string          `json:"rev,omitempty"`
}

// local reports whether the ref names a resource in this scope.
func (ref bdpRef) local(base string) bool {
	return len(ref.Scope) == 0 || bdpLocalScope("ref", ref.Scope, base) == ""
}

// bdpFaultError is an error an implementation raises with its Core code.
type bdpFaultError struct {
	code   string
	detail string
	// v0 is the v0 problem the fault stands for, when there is one.
	v0 json.RawMessage
}

func (e *bdpFaultError) Error() string { return e.code + ": " + e.detail }

// bdpFail is an implementation's fault at a Core code.
func bdpFail(code, format string, args ...any) error {
	if _, ok := bdpCodes[code]; !ok {
		panic("httpapi: undeclared BDP problem code " + code)
	}
	return &bdpFaultError{code: code, detail: fmt.Sprintf(format, args...)}
}

// bdpInvalid is invalid-parameter naming the argument.
func bdpInvalid(name, format string, args ...any) error {
	return bdpFail("invalid-parameter", "argument %q: %s", name, fmt.Sprintf(format, args...))
}

// bdpClassify maps an implementation's error to a Core Problem.
//
// A *bdpFaultError carries its own code. A domain error is mapped by what it
// means in Core's register (core.lumen#ProblemCode, Appendix D.8):
//
//   - a miss is resource-not-found (404);
//   - an occupied or retired id on create is identity-taken (409);
//   - a request the domain finds invalid is invalid-parameter (400);
//   - a stale revision guard is revision-mismatch (412), a stale status or
//     assignee guard precondition-failed (412);
//   - a dependency that would close a cycle, or depend on itself, breaks the
//     type's `acyclic` constraint: validation-failed (400);
//   - a second edge between one pair is identity-taken: a Dependency is
//     unique per (source, target) (issue.lumen §1.2).
//
// A refusal because of the issue's state, not a guard the caller sent (a
// blocked or open-child close, a claim of a claimed issue, a template, a
// pinned issue, another actor's claim), is not a Problem at all: it is the
// operation's own failure (bdpStateRefusal), answered by the caller of this
// function in its own shape.
//
// Anything else is the off-surface 5xx band, as bdpFaultCode maps it.
func bdpClassify(err error) (status int, problem bdpV0Upstream) {
	var fe *bdpFaultError
	if errors.As(err, &fe) {
		return bdpProblemFor(fe.code, fe.detail, fe.v0)
	}
	v0 := ClassifyError(err)
	var v0raw json.RawMessage
	if v0.Problem.Code != string(CodeInternal) {
		v0raw, _ = json.Marshal(v0.Problem)
	}
	code := ""
	switch {
	case errors.Is(err, storage.ErrNotFound), errors.Is(err, sql.ErrNoRows),
		errors.Is(err, issueops.ErrDependencySourceNotFound), errors.Is(err, issueops.ErrDependencyTargetNotFound):
		code = "resource-not-found"
	case errors.Is(err, issueops.ErrAlreadyExists), errors.Is(err, issueops.ErrIdempotencyExpired):
		code = "identity-taken"
	case errors.Is(err, issueops.ErrVersionMismatch):
		code = "revision-mismatch"
	case errors.Is(err, issueops.ErrStatusMismatch), errors.Is(err, issueops.ErrAssigneeMismatch):
		code = "precondition-failed"
	case errors.Is(err, issueops.ErrDependencyCycle), errors.Is(err, issueops.ErrSelfDependency):
		code = "validation-failed"
	case errors.Is(err, issueops.ErrDependentsOutsideRequest):
		// OPEN(core): bd refuses to delete an issue other issues depend on,
		// unless forced. Core's nearest is a delete restricted by a
		// dependent, referential-integrity (409); bd's dependencies are not
		// Core relationships yet (asdesired, the dependency pass).
		return bdpProblemFor("referential-integrity", err.Error(), nil)
	case errors.Is(err, issueops.ErrValidation), errors.Is(err, issueops.ErrPrefixMismatch):
		// A validation error's text is the domain's account of the caller's
		// own input, the detail v0 also surfaces for it.
		return bdpProblemFor("invalid-parameter", err.Error(), v0raw)
	}
	detail := ""
	if v0.Problem.Detail != nil {
		detail = *v0.Problem.Detail
	}
	if code != "" {
		return bdpProblemFor(code, detail, v0raw)
	}
	st, c := bdpFaultCode(v0.Problem.Status)
	return st, bdpV0Upstream{
		bdpProblem: bdpProblem{
			Type: bdpProblemTypePrefix + c, Title: bdpCodes[c].title, Status: st,
			Code: c, Retry: bdpRetry(st), Detail: detail,
		},
		V0: v0raw,
	}
}

// bdpFailureError is an operation's own failure: bd refused the write
// because of the issue's state, not because a guard the caller sent failed
// (asdesired, "A refusal because of the issue's state is the operation's own
// failure, not 412"). Code is the failure code; V0 is bd's own problem.
//
// OPEN(core): failure codes pending #638. Where each operation declares its
// failure codes is gastownhall/bdp#638's ruling (with #672). Until then the
// code is bd's v0 code kebab-cased (`not_closable` is `not-closable`,
// `template_read_only` is `template-read-only`).
type bdpFailureError struct {
	Code   string          `json:"code"`
	Detail string          `json:"detail,omitempty"`
	V0     json.RawMessage `json:"v0,omitempty"`
}

// bdpStateRefusal reads err as a state refusal: a domain error bd answers
// on /v0 with a 409 that no Core code above claims (bdpClassify). It is nil
// for any other error.
func bdpStateRefusal(err error) *bdpFailureError {
	var fe *bdpFaultError
	if err == nil || errors.As(err, &fe) {
		return nil
	}
	switch {
	case errors.Is(err, issueops.ErrAlreadyExists), errors.Is(err, issueops.ErrIdempotencyExpired),
		errors.Is(err, issueops.ErrVersionMismatch), errors.Is(err, issueops.ErrStatusMismatch),
		errors.Is(err, issueops.ErrAssigneeMismatch), errors.Is(err, issueops.ErrDependentsOutsideRequest):
		return nil
	}
	v0 := ClassifyError(err)
	if v0.Problem.Status != http.StatusConflict || v0.Problem.Code == "" {
		return nil
	}
	raw, _ := json.Marshal(v0.Problem)
	out := &bdpFailureError{Code: strings.ReplaceAll(v0.Problem.Code, "_", "-"), V0: raw}
	if v0.Problem.Detail != nil {
		out.Detail = *v0.Problem.Detail
	}
	return out
}

// bdpProblemFor is the Problem at a declared Core code.
func bdpProblemFor(code, detail string, v0 json.RawMessage) (int, bdpV0Upstream) {
	c, ok := bdpCodes[code]
	if !ok {
		panic("httpapi: undeclared BDP problem code " + code)
	}
	return c.status, bdpV0Upstream{
		bdpProblem: bdpProblem{
			Type: bdpProblemTypePrefix + code, Title: c.title, Status: c.status,
			Code: code, Retry: bdpRetry(c.status), Detail: detail,
		},
		V0: v0,
	}
}

// bdpAnswer writes the Reply for an implementation's result.
func (s *Server) bdpAnswer(w http.ResponseWriter, r *http.Request, req bdpCallRequest, value any, err error) {
	rec := requestInfo(r.Context())
	callID := bdpNewCallID()
	reply := bdpReply{Cause: req.CausedBy, CallID: callID}
	if reply.Cause == "" {
		reply.Cause = callID
	}
	status := http.StatusOK
	if err == nil {
		raw, merr := json.Marshal(value)
		if merr != nil {
			err = fmt.Errorf("marshaling the answer: %w", merr)
		} else {
			reply.Outcome = bdpSuccess{Kind: "success", Value: raw}
		}
	}
	if failure := bdpStateRefusal(err); failure != nil {
		// The operation's own "no": call's 409, its Reply a failure.
		status = http.StatusConflict
		rec.code = Code(failure.Code)
		reply.Outcome = bdpPkgFailure{Kind: "failure", Error: *failure}
	} else if err != nil {
		var problem bdpV0Upstream
		status, problem = bdpClassify(err)
		rec.code = Code(problem.Code)
		reply.Outcome = bdpPkgFault{Kind: "fault", Problem: problem}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(reply)
}

// bdpPkgFault is a fault outcome whose Problem carries a v0 problem only when
// there is one.
type bdpPkgFault struct {
	Kind    string        `json:"kind"`
	Problem bdpV0Upstream `json:"problem"`
}

// bdpPkgFailure is a failure outcome: the operation's own declared "no".
type bdpPkgFailure struct {
	Kind  string          `json:"kind"`
	Error bdpFailureError `json:"error"`
}

// bdpRefProblem is the Problem a per-ref outcome carries (UpdateOutcome's,
// DeleteOutcome's `problem`) for an error.
func bdpRefProblem(err error) bdpV0Upstream {
	_, p := bdpClassify(err)
	return p
}

// stdlib/types lists the resource types this scope hosts. Keep the custom
// refinements in configuration order, as bd types displays them.
func (s *Server) bdpTypes(r *http.Request, c *bdpPkgCall) (any, error) {
	var sections bool
	if err := c.decode("sections", &sections); err != nil {
		return nil, err
	}
	if sections {
		return nil, bdpInvalid("sections", "TypeSummary cannot represent required sections")
	}
	custom, err := s.bdpCustomTypes(r)
	if err != nil {
		return nil, err
	}
	type summary struct {
		Type       string   `json:"type"`
		Supertypes []string `json:"supertypes,omitempty"`
	}
	rows := []summary{{Type: bdpIssueRootType}}
	var names []string
	for name := range bdpIssueSubtypes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range custom {
		path := bdpIssueTypePath(name)
		word, err := bdpIssueTypeFromPath(path)
		if err != nil || name == "" || string(word) != name || word.IsBuiltIn() || strings.ContainsAny(name, "\t\r\n") {
			return nil, bdpFail("capability-not-supported", "custom type %q has no distinct lossless issue path", name)
		}
		names = append(names, name)
	}
	for _, name := range names {
		path := bdpIssueTypePath(name)
		rows = append(rows, summary{Type: path, Supertypes: bdpSupertypes(path)})
	}
	return rows, nil
}

func (s *Server) bdpCustomTypes(r *http.Request) ([]string, error) {
	ctx := r.Context()
	if s.provider == nil {
		if s.cfg.CustomTypes == nil {
			return nil, bdpFail("capability-not-supported", "custom type lookup unavailable")
		}
		return s.cfg.CustomTypes(ctx)
	}
	var names []string
	err := s.WithUOW(ctx, requestInfo(ctx), func(uw uow.UnitOfWork) error {
		cfg := uw.ConfigUseCase()
		if cfg == nil {
			return bdpFail("capability-not-supported", "custom type lookup unavailable")
		}
		var err error
		names, err = cfg.GetCustomTypes(ctx)
		return err
	})
	return names, err
}

func (s *Server) bdpStatuses(r *http.Request, _ *bdpPkgCall) (any, error) {
	ctx := r.Context()
	var statuses []types.CustomStatus
	var err error
	if s.provider == nil {
		if s.cfg.CustomStatuses == nil {
			return nil, bdpFail("capability-not-supported", "custom status lookup unavailable")
		}
		statuses, err = s.cfg.CustomStatuses(ctx)
	} else {
		err = s.WithUOW(ctx, requestInfo(ctx), func(uw uow.UnitOfWork) error {
			cfg := uw.ConfigUseCase()
			if cfg == nil {
				return bdpFail("capability-not-supported", "custom status lookup unavailable")
			}
			var e error
			statuses, e = cfg.GetCustomStatuses(ctx)
			return e
		})
	}
	if statuses == nil {
		statuses = []types.CustomStatus{}
	}
	return statuses, err
}

func (s *Server) bdpGateRows(r *http.Request, c *bdpPkgCall) (any, error) {
	q, err := s.querier(r)
	if err != nil {
		return nil, err
	}
	req := issueops.GateListRequest{}
	switch c.op.Path {
	case "issue/gate/open":
		req.Limit = 50
	case "issue/gate/inspect":
		req.Limit = 100
		req.ExcludeTemplates = true
	}
	if err := c.decode("limit", &req.Limit); err != nil {
		return nil, err
	}
	if err := c.decode("all", &req.All); err != nil {
		return nil, err
	}
	rows, err := issueops.ListGates(r.Context(), q, req)
	if rows == nil {
		rows = []*types.Issue{}
	}
	return rows, err
}

func (s *Server) bdpGateAction(r *http.Request, c *bdpPkgCall) (any, error) {
	d, err := s.bdpReadDetails(r, c, false)
	if err != nil {
		return nil, err
	}
	if d.IssueType != "gate" {
		return nil, bdpInvalid("ref", "expected a gate")
	}
	if c.op.Path == "issue/gate/show" {
		return &d.Issue, nil
	}
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	lc, err := s.lifecycle(r)
	if err != nil {
		return nil, err
	}
	if c.op.Path == "issue/gate/resolve" {
		var reason string
		if err := c.decode("reason", &reason); err != nil {
			return nil, err
		}
		res, err := lc.Close(r.Context(), issueops.CloseRequest{IssueID: d.ID, Actor: actor, Reason: reason})
		return res.Changed, err
	}
	if c.op.Path == "issue/gate/record" {
		var patch issueops.IssuePatch
		var runID, seen string
		if err := c.decode("awaitID", &runID); err != nil {
			return nil, err
		}
		if err := c.decode("seen", &seen); err != nil {
			return nil, err
		}
		switch {
		case runID != "" && seen == "" && strings.HasPrefix(d.AwaitType, "gh:run"):
			patch.AwaitID = issueops.Field[string]{Set: true, Value: runID}
		case seen != "" && seen == d.AwaitID && d.AwaitType == "bead" && runID == "":
			value, err := json.Marshal(seen)
			if err != nil {
				return nil, err
			}
			patch.Metadata.Set = map[string]json.RawMessage{"await_seen": value}
		default:
			return nil, bdpInvalid("ref", "gate observation does not match the gate condition")
		}
		version := d.RowVersion
		_, err = lc.Update(r.Context(), issueops.UpdateRequest{Actor: actor, IssueID: d.ID, ExpectedVersion: &version, Patch: patch})
		return err == nil, err
	}
	var waiter string
	if err := c.decode("waiter", &waiter); err != nil {
		return nil, err
	}
	if strings.TrimSpace(waiter) == "" {
		return nil, bdpInvalid("waiter", "empty waiter")
	}
	for _, w := range d.Waiters {
		if w == waiter {
			return false, nil
		}
	}
	version := d.RowVersion
	_, err = lc.Update(r.Context(), issueops.UpdateRequest{Actor: actor, IssueID: d.ID, ExpectedVersion: &version, Patch: issueops.IssuePatch{Waiters: issueops.Field[[]string]{Set: true, Value: append(d.Waiters, waiter)}}})
	return err == nil, err
}

func (s *Server) bdpCreateGate(r *http.Request, c *bdpPkgCall) (any, error) {
	target, err := s.bdpReadDetails(r, c, false)
	if err != nil {
		return nil, err
	}
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	gate := &types.Issue{IssueType: "gate", AwaitType: "human", Status: types.StatusOpen, Priority: 2}
	var reason, repo string
	for k, v := range map[string]*string{"title": &gate.Title, "creator": &gate.CreatedBy, "owner": &gate.Owner, "reason": &reason, "gateType": &gate.AwaitType, "repo": &repo, "awaitID": &gate.AwaitID} {
		if err := c.decode(k, v); err != nil {
			return nil, err
		}
	}
	gate.Description = types.GateDescription(target.ID, reason)
	if err := c.decode("timeout", &gate.Timeout); err != nil {
		return nil, err
	}
	if repo != "" {
		if !strings.HasPrefix(gate.AwaitType, "gh:") {
			return nil, bdpInvalid("repo", "expected a GitHub gate")
		}
		gate.Metadata, err = json.Marshal(map[string]string{"repo": repo})
		if err != nil {
			return nil, err
		}
	}
	lc, err := s.lifecycle(r)
	if err != nil {
		return nil, err
	}
	res, err := lc.Create(r.Context(), issueops.CreateRequest{Actor: actor, Issue: gate, Dependencies: []issueops.CreateDependency{{TargetID: target.ID, Type: types.DepBlocks, Reverse: true}}})
	if err != nil {
		return nil, err
	}
	created := res.Issue
	created.Dependencies = nil
	created.Comments = nil
	return created, nil
}

func (s *Server) bdpCountFiltered(r *http.Request, c *bdpPkgCall) (any, error) {
	var req issueops.CountRequest
	dec := json.NewDecoder(bytes.NewReader(c.args["filter"]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return nil, bdpInvalid("filter", "%v", err)
	}
	counter, err := s.counter(r)
	if err != nil {
		return nil, err
	}
	if c.has("bucket") {
		var group issueops.CountGroup
		if err := c.decode("bucket", &group); err != nil {
			return nil, err
		}
		res, err := counter.CountByGroup(r.Context(), issueops.CountByGroupRequest{Filter: req, GroupBy: group})
		if err != nil {
			return nil, err
		}
		return map[string]any{"groups": res.Groups, "total": res.Total}, nil
	}
	res, err := counter.Count(r.Context(), req)
	if err != nil {
		return nil, err
	}
	return map[string]int64{"total": res.Total}, nil
}
func (s *Server) bdpSummary(r *http.Request, c *bdpPkgCall) (any, error) {
	reporter, err := s.statsReporter(r)
	if err != nil {
		return nil, err
	}
	var result issueops.StatsResult
	if c.has("assignee") {
		var who string
		if err := c.decode("assignee", &who); err != nil {
			return nil, err
		}
		result, err = reporter.AssigneeStats(r.Context(), issueops.AssigneeStatsRequest{Assignee: who})
	} else {
		var skip bool
		if err := c.decode("skipBlocked", &skip); err != nil {
			return nil, err
		}
		result, err = reporter.Stats(r.Context(), issueops.StatsRequest{SkipBlocked: skip})
	}
	if err != nil {
		return nil, err
	}
	return result.Summary, nil
}

func init() { bdpServedOps["issue/mol/storeTemplate"] = (*Server).bdpStoreTemplate }

// Store the already resolved template in one typed batch. No edges can
// refer outside the submitted graph, and every explicit ID is create-only.
func (s *Server) bdpStoreTemplate(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	var templates []*types.Issue
	var edges []*types.Dependency
	if err := c.decode("templates", &templates); err != nil {
		return nil, err
	}
	if err := c.decode("edges", &edges); err != nil {
		return nil, err
	}
	if len(templates) == 0 || templates[0] == nil || templates[0].IssueType != types.TypeMolecule {
		return nil, bdpInvalid("templates", "expected a molecule root")
	}
	root := templates[0].ID
	req := issueops.ApplyBatchRequest{Actor: actor, Provenance: fmt.Sprintf("bd: cook formula %s", root)}
	ids := make([]string, len(templates))
	keys := make(map[string]string, len(ids))
	for i, row := range templates {
		if row == nil || row.ID == "" || keys[row.ID] != "" || !row.IsTemplate || row.Status != types.StatusOpen || (i > 0 && !strings.HasPrefix(row.ID, root+".")) {
			return nil, bdpInvalid("templates", "expected unique open template rows under the same root")
		}
		ids[i] = row.ID
		keys[row.ID] = fmt.Sprintf("t%d", i)
		req.Items = append(req.Items, issueops.ApplyItem{Kind: issueops.ItemCreate, Create: &issueops.CreateItem{Key: keys[row.ID], Issue: row}})
	}
	for _, edge := range edges {
		if edge == nil || keys[edge.IssueID] == "" || keys[edge.DependsOnID] == "" {
			return nil, bdpInvalid("edges", "edge outside template")
		}
		item := &issueops.DepAddItem{Source: issueops.Ref{Key: keys[edge.IssueID]}, Target: issueops.Ref{Key: keys[edge.DependsOnID]}, Type: edge.Type, Metadata: edge.Metadata}
		req.Items = append(req.Items, issueops.ApplyItem{Kind: issueops.ItemDepAdd, DepAdd: item})
	}
	applier, err := s.batchApplier(r)
	if err != nil {
		return nil, err
	}
	result, err := applier.ApplyBatch(r.Context(), req)
	if err != nil {
		return nil, err
	}
	for i, id := range ids {
		ids[i] = result.Keys[keys[id]]
	}
	return ids, nil
}

func init() { bdpServedOps["issue/dep/assertEdges"] = (*Server).bdpAssertEdges }

// bdpAssertEdges sends the complete request to the editor. The editor always
// runs its whole-graph check. The post-write advisory report is optional.
func (s *Server) bdpAssertEdges(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	var in []struct {
		Source, Target bdpRef
		Type           types.DependencyType
	}
	var skip, report bool
	if err := c.decode("edges", &in); err != nil {
		return nil, err
	}
	if err := c.decode("skipPerEdgeCheck", &skip); err != nil {
		return nil, err
	}
	if err := c.decode("reportCycles", &report); err != nil {
		return nil, err
	}
	if len(in) == 0 {
		return nil, bdpInvalid("edges", "empty edge list")
	}
	req := issueops.AddDependenciesRequest{Actor: actor, SkipPerEdgeCycleCheck: skip}
	for _, e := range in {
		for _, ref := range []bdpRef{e.Source, e.Target} {
			if !ref.local(c.base) || ref.ID == "" || ref.Rev != "" || strings.Contains(ref.ID, ":") {
				return nil, bdpInvalid("edges", "expected local unversioned IDs")
			}
		}
		if !e.Type.IsValid() {
			return nil, bdpInvalid("edges", "invalid dependency type")
		}
		req.Edges = append(req.Edges, issueops.DependencyEdge{IssueID: e.Source.ID, DependsOnID: e.Target.ID, Type: e.Type})
	}
	editor, err := s.dependencyEditor(r)
	if err != nil {
		return nil, err
	}
	result, err := editor.AddDependencies(r.Context(), req)
	if err != nil {
		return nil, err
	}
	if len(result.Added) != len(req.Edges) {
		return nil, fmt.Errorf("dependency editor returned wrong count")
	}
	added := make([]map[string]any, len(in))
	for i, e := range result.Added {
		if req.Edges[i] != e {
			return nil, fmt.Errorf("dependency editor returned a mismatched edge")
		}
		added[i] = map[string]any{"source": bdpRepID{ID: e.IssueID}, "target": bdpRepID{ID: e.DependsOnID}, "type": string(e.Type), "edge": bdpRepID{ID: depid.New(e.IssueID, e.DependsOnID)}}
	}
	out := map[string]any{"added": added}
	if report {
		detector, err := s.cycleDetector(r)
		if err == nil {
			var cycles issueops.CycleReport
			cycles, err = detector.DetectCycles(r.Context(), issueops.DetectCyclesRequest{})
			if err == nil && len(cycles.Cycles) > 0 {
				out["cycles"] = cycles.Cycles
			}
		}
		if err != nil {
			out["warning"] = "cycle report unavailable"
		}
	}
	return out, nil
}

func (s *Server) bdpRemovePrefix(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActor(r)
	if err != nil {
		return nil, err
	}
	var prefix string
	if err := c.decode("prefix", &prefix); err != nil {
		return nil, err
	}
	if prefix == "" {
		return nil, bdpInvalid("prefix", "empty prefix")
	}
	details, err := s.bdpReadDetails(r, c, false)
	if err != nil {
		return nil, err
	}
	labels := []string{}
	for _, label := range details.Labels {
		if strings.HasPrefix(label, prefix) {
			labels = append(labels, label)
		}
	}
	changed := false
	if len(labels) > 0 {
		lifecycle, err := s.lifecycle(r)
		if err != nil {
			return nil, err
		}
		res, err := lifecycle.Update(r.Context(), issueops.UpdateRequest{IssueID: details.ID, Actor: actor, AllowTemplate: true, Patch: issueops.IssuePatch{Labels: issueops.LabelPatch{Remove: labels}}})
		if err != nil {
			return nil, err
		}
		changed = res.Changed
	}
	return map[string]any{"id": details.ID, "labels": labels, "changed": changed}, nil
}
