package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/memoryapi"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/memoryops"
)

// Each function here is one command of bdp_generic.go's set. handled is
// false outside a workspace connected to a native BDP service, and the
// command then runs as it always has.

// kvItem is the lean payload the standard library's kv family returns.
type kvItem struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

func arg(name string, value any) wire.CallArgument {
	return wire.CallArgument{Name: name, Value: value}
}

// bdpKVGet is bd kv get: stdlib/kv/get, or a get of the entry.
func bdpKVGet(ctx context.Context, key string) (handled bool, err error) {
	ws, err := openBDPWorkspace("kv get")
	if ws == nil {
		return err != nil, err
	}
	c, err := ws.pick(ctx, "stdlib", "kv/get", "get")
	if err != nil {
		return true, err
	}
	if c.Operation != "" {
		var item kvItem
		if _, err := ws.call(ctx, c.Operation, []wire.CallArgument{arg("key", key)}, &item); err != nil {
			return true, err
		}
		return true, ws.print(func() error { return printKVGetResult(key, item.Value) })
	}
	id, err := bdproute.KVID(key)
	if err != nil {
		return true, bdpLocalError("%v", err)
	}
	r, found, err := ws.get(ctx, id)
	if err != nil {
		return true, err
	}
	value := ""
	if found {
		value = r.text("value")
	}
	return true, ws.print(func() error { return printKVGetResult(key, value) })
}

// bdpKVSet is bd kv set: stdlib/kv/set, or a put of the entry.
func bdpKVSet(ctx context.Context, key, value string) (handled bool, err error) {
	ws, err := openBDPWorkspace("kv set")
	if ws == nil {
		return err != nil, err
	}
	c, err := ws.pick(ctx, "stdlib", "kv/set", "put")
	if err != nil {
		return true, err
	}
	if c.Operation != "" {
		if err := ws.callWrite(ctx, c.Operation, []wire.CallArgument{arg("key", key), arg("value", value)}, nil); err != nil {
			return true, err
		}
		return true, ws.print(func() error { return printKVSetResult(key, value) })
	}
	id, err := bdproute.KVID(key)
	if err != nil {
		return true, bdpLocalError("%v", err)
	}
	if err := ws.putKeyed(ctx, id, writeBody(bdproute.TypeKvEntry, map[string]any{"value": value}), "the key "+key); err != nil {
		return true, err
	}
	return true, ws.print(func() error { return printKVSetResult(key, value) })
}

// bdpKVClear is bd kv clear: stdlib/kv/clear, or a put of the empty value.
// An empty value is "not set", as it is natively (bd kv get). It is not a
// delete: a service that keeps revisions never reuses the id of a removed
// resource, so a deleted key could never be set again.
func bdpKVClear(ctx context.Context, key string) (handled bool, err error) {
	ws, err := openBDPWorkspace("kv clear")
	if ws == nil {
		return err != nil, err
	}
	c, err := ws.pick(ctx, "stdlib", "kv/clear", "put")
	if err != nil {
		return true, err
	}
	if c.Operation != "" {
		if _, err := ws.call(ctx, c.Operation, []wire.CallArgument{arg("key", key)}, nil); err != nil {
			return true, err
		}
		return true, ws.print(func() error { return printKVClearResult(key) })
	}
	id, err := bdproute.KVID(key)
	if err != nil {
		return true, bdpLocalError("%v", err)
	}
	if err := ws.putKeyed(ctx, id, writeBody(bdproute.TypeKvEntry, map[string]any{"value": ""}), "the key "+key); err != nil {
		return true, err
	}
	return true, ws.print(func() error { return printKVClearResult(key) })
}

// bdpKVList is bd kv list: one list of the entries that are set, or
// stdlib/kv/list. The list answers it by itself where the service can
// leave out the cleared entries (the empty value, which is "not set") and,
// with --prefix, can match the entries' ids against a glob. The prefix is
// applied here as well, as natively, on the operation's answer.
func bdpKVList(ctx context.Context, prefix string) (handled bool, err error) {
	ws, err := openBDPWorkspace("kv list")
	if ws == nil {
		return err != nil, err
	}
	c, err := ws.pick(ctx, "stdlib", "kv/list", "list", bdpListsType(bdproute.TypeKvEntry), func(pr bdproute.Profile) string {
		_, globbable := bdproute.KVPrefixCondition(prefix)
		switch {
		case prefix != "" && !globbable:
			return "--prefix holds a glob metacharacter (* ? [ ] \\), and Core gives a glob no escape"
		case prefix != "" && !pr.Advertises("list.conditions.matches"):
			return "--prefix narrows the entries by key, which needs list.conditions.matches, which this service does not advertise"
		case !pr.Advertises("list.conditions.compare"):
			return "leaving out the cleared entries needs list.conditions.compare, which this service does not advertise"
		}
		return ""
	})
	if err != nil {
		return true, err
	}
	pairs := map[string]string{}
	if c.Operation != "" {
		var args []wire.CallArgument
		if prefix != "" {
			args = append(args, arg("prefix", prefix))
		}
		var items []kvItem
		if _, err := ws.call(ctx, c.Operation, args, &items); err != nil {
			return true, err
		}
		for _, it := range items {
			pairs[it.Key] = it.Value
		}
	} else {
		where, err := ws.annotationFilter(ctx, bdproute.TypeKvEntry, "")
		if err != nil {
			return true, err
		}
		if prefix != "" {
			// The fit check above made sure the prefix has a glob.
			byKey, _ := bdproute.KVPrefixCondition(prefix)
			where = append(where, byKey)
		}
		where = append(where, bdproute.Condition{"kind": "compare", "field": []string{"body", "value"}, "op": "ne", "value": ""})
		entries, err := ws.listAll(ctx, where)
		if err != nil {
			return true, err
		}
		for _, r := range entries {
			if key, ok := bdproute.KVKey(r.ID.ID); ok {
				pairs[key] = r.text("value")
			}
		}
	}
	// A cleared key holds the empty value, which is "not set".
	for key, value := range pairs {
		if value == "" || !strings.HasPrefix(key, prefix) {
			delete(pairs, key)
		}
	}
	return true, ws.print(func() error { return printKVListResult(pairs) })
}

// get reads one resource. found is false when the service has none at id;
// a command that prints the service's own answer reports that miss instead.
func (ws *bdpWorkspace) get(ctx context.Context, id string) (r bdpResource, found bool, err error) {
	res, gerr := ws.conn.Get(ctx, id)
	if gerr != nil {
		return r, false, bdpLocalError("%v", gerr)
	}
	if res.Representation == nil {
		if ws.out == "" && (res.Status == 404 || res.Status == 410) {
			return r, false, nil
		}
		return r, false, ws.problem("get", res.Status, res.Problem)
	}
	ws.took(res.Representation)
	if err := json.Unmarshal(res.Representation, &r); err != nil {
		return r, false, bdpLocalError("get at %s did not answer with a resource: %v", ws.serverURL, err)
	}
	return r, true, nil
}

// putKeyed puts body at id, an id made from the key of what is written.
// On a service that never reuses a deleted id (Core's id model
// "permanent"), a key that was removed cannot be written again: the put
// answers 410, and bd says why. what names the thing for that message.
func (ws *bdpWorkspace) putKeyed(ctx context.Context, id string, body json.RawMessage, what string) error {
	res, err := ws.conn.Put(ctx, id, body, wire.WriteGuards{})
	if err == nil && res.Status == 410 {
		fmt.Fprintf(os.Stderr, "Hint: %s was removed earlier, and this service never reuses the id of a removed resource (%s), so it cannot be written again here.\n", what, id)
	}
	return ws.wrote("put", res, err)
}

// liveGuard is a delete's guard that only a live resource meets: it has
// the body member. A deleted resource has no body, so a delete under the
// guard is refused there instead of succeeding a second time. It is nil
// where the service takes no such condition.
func (ws *bdpWorkspace) liveGuard(member string) []bdproute.Condition {
	if !ws.profile.Advertises("list.conditions.has") {
		return nil
	}
	return []bdproute.Condition{{"kind": "has", "field": []string{"body", member}}}
}

// wrote is written for a write that has no "not there" answer.
func (ws *bdpWorkspace) wrote(what string, res *wire.WriteResult, err error) error {
	if err != nil {
		return bdpLocalError("%v", err)
	}
	if res.Problem != nil {
		return ws.problem(what, res.Status, res.Problem)
	}
	ws.took(res.Answer)
	return nil
}

// memoryView is the lean content the memory package's operations return.
type memoryView struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// memoryTitle is the title bd gives a memory: its first line, shortened.
func memoryTitle(content string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(content), "\n")
	return truncate(line, 80)
}

// memoryID checks that a memory's key can be a resource id.
func memoryID(key string) error {
	if _, err := wire.ParsePathID(key); err != nil {
		return fmt.Errorf("the key %q cannot name a resource on a BDP service: %v", key, err)
	}
	return nil
}

// recallMemory reads the memory at key: memory/recall, or a get.
func (ws *bdpWorkspace) recallMemory(ctx context.Context, key string) (value string, found bool, err error) {
	if err := memoryID(key); err != nil {
		return "", false, bdpLocalError("%v", err)
	}
	c, err := ws.pick(ctx, "memory", "recall", "get")
	if err != nil {
		return "", false, err
	}
	if c.Operation != "" {
		var view memoryView
		gone, err := ws.call(ctx, c.Operation, []wire.CallArgument{arg("key", key)}, &view)
		return view.Body, err == nil && !gone, err
	}
	r, found, err := ws.get(ctx, key)
	if err != nil || !found || !r.isType(bdproute.TypeMemory) {
		return "", false, err
	}
	return r.text("body"), true, nil
}

// bdpRemember is bd remember: memory/remember, or a put at the key. A
// bare key with no --key is read, as natively: that is one get.
func bdpRemember(ctx context.Context, insight string) (handled bool, err error) {
	ws, err := openBDPWorkspace("remember")
	if ws == nil {
		return err != nil, err
	}
	if memoryKeyFlag == "" && isBareMemoryKey(insight) {
		value, found, err := ws.recallMemory(ctx, insight)
		if err != nil {
			return true, err
		}
		return true, ws.print(func() error { return rememberBareKeyPath(insight, insight, value, found, "") })
	}
	key, err := memoryapi.ResolveKey(memoryKeyFlag, insight)
	if err != nil {
		return true, HandleErrorRespectJSON("%s", strings.TrimPrefix(err.Error(), memoryops.ErrValidation.Error()+": "))
	}
	if err := memoryID(key); err != nil {
		return true, bdpLocalError("%v", err)
	}
	if memoryForceFlag {
		fmt.Fprintln(os.Stderr, "Note: --force has no effect on a BDP service: bd does not check the memories.budget-chars budget there.")
	}
	c, err := ws.pick(ctx, "memory", "remember", "put")
	if err != nil {
		return true, err
	}
	const verb = "Remembered"
	if c.Operation != "" {
		args := []wire.CallArgument{arg("title", memoryTitle(insight)), arg("key", key), arg("body", insight)}
		if err := ws.callWrite(ctx, c.Operation, args, nil); err != nil {
			return true, err
		}
		return true, ws.print(func() error { return printRememberResult(verb, key, insight, nil) })
	}
	// A put answers the same whether it made the memory or replaced it,
	// so on this path bd cannot say "Updated".
	body := map[string]any{"title": memoryTitle(insight), "body": insight}
	if err := ws.putKeyed(ctx, key, writeBody(bdproute.TypeMemory, body), "the memory key "+key); err != nil {
		return true, err
	}
	return true, ws.print(func() error { return printRememberResult(verb, key, insight, nil) })
}

// bdpRecall is bd recall.
func bdpRecall(ctx context.Context, key string) (handled bool, err error) {
	ws, err := openBDPWorkspace("recall")
	if ws == nil {
		return err != nil, err
	}
	value, found, err := ws.recallMemory(ctx, key)
	if err != nil {
		return true, err
	}
	return true, ws.print(func() error { return printRecallResult(key, value, found) })
}

// bdpMemories is bd memories: a list of every memory, or memory/memories.
// The list answers it by itself only with no search: the native search
// matches the key or the text, case-folded, which a flat conjunction of
// list conditions cannot say. With one it is the operation, which takes
// the search as its searchText and does the narrowing.
func bdpMemories(ctx context.Context, search string) (handled bool, err error) {
	ws, err := openBDPWorkspace("memories")
	if ws == nil {
		return err != nil, err
	}
	c, err := ws.pick(ctx, "memory", "memories", "list", bdpListsType(bdproute.TypeMemory), func(bdproute.Profile) string {
		if search != "" {
			return "the search narrows the memories by the native rule, which bd would apply on its side"
		}
		return ""
	})
	if err != nil {
		return true, err
	}
	all := map[string]string{}
	if c.Operation != "" {
		// The operation returns lean rows: a reference and a title.
		var rows []struct {
			Ref struct {
				ID string `json:"id"`
			} `json:"ref"`
			Title string `json:"title"`
		}
		var args []wire.CallArgument
		if search != "" {
			args = append(args, arg("searchText", search))
		}
		if _, err := ws.call(ctx, c.Operation, args, &rows); err != nil {
			return true, err
		}
		for _, row := range rows {
			all[row.Ref.ID] = row.Title
		}
	} else {
		where, err := ws.annotationFilter(ctx, bdproute.TypeMemory, "")
		if err != nil {
			return true, err
		}
		entries, err := ws.listAll(ctx, where)
		if err != nil {
			return true, err
		}
		for _, r := range entries {
			all[r.ID.ID] = r.text("body")
		}
	}
	return true, ws.print(func() error { return printMemoriesResult(all, strings.ToLower(search)) })
}

// bdpForget is bd forget: a delete at the key that the service applies
// only if the resource there is a memory, or memory/forget. A key is a
// resource id, so without that guard a mistyped key would delete whatever
// else has the id: the delete fits only where the service takes the guard,
// and a service that offers neither is refused.
func bdpForget(ctx context.Context, key string) (handled bool, err error) {
	ws, err := openBDPWorkspace("forget")
	if ws == nil {
		return err != nil, err
	}
	if err := memoryID(key); err != nil {
		return true, bdpLocalError("%v", err)
	}
	c, err := ws.pick(ctx, "memory", "forget", "delete", bdpListsType(bdproute.TypeMemory), func(pr bdproute.Profile) string {
		if !pr.Advertises("delete.precondition") {
			return "it needs delete.precondition so the delete applies only to a memory, which this service does not advertise"
		}
		return ""
	})
	if err != nil {
		return true, err
	}
	if c.Operation != "" {
		gone, err := ws.call(ctx, c.Operation, []wire.CallArgument{arg("key", key)}, nil)
		if err != nil {
			return true, err
		}
		if gone {
			return true, ws.print(func() error { return printForgetNotFound(key) })
		}
		return true, ws.print(func() error { return printForgetResult(key, "", nil) })
	}
	where, err := ws.annotationFilter(ctx, bdproute.TypeMemory, "")
	if err != nil {
		return true, err
	}
	guard, _ := json.Marshal(append(where, ws.liveGuard("body")...))
	res, derr := ws.conn.Delete(ctx, key, wire.WriteGuards{Precondition: guard}, wire.DeleteOptions{})
	if derr == nil && res.Status == 412 && ws.out == "" {
		// Nothing live has that id, or what has it is not a memory.
		return true, ws.print(func() error { return printForgetNotFound(key) })
	}
	status, err := ws.written("delete", res, derr)
	if err != nil {
		return true, err
	}
	if status == 404 || status == 410 {
		return true, ws.print(func() error { return printForgetNotFound(key) })
	}
	return true, ws.print(func() error { return printForgetResult(key, "", nil) })
}

// isType reports whether the resource's type is typ. A type is a path, or
// an object that holds one.
func (r bdpResource) isType(typ string) bool {
	var path string
	if json.Unmarshal(r.Type, &path) == nil {
		return path == typ
	}
	var ref struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(r.Type, &ref) == nil && ref.Type == typ
}

// commentOf is the native comment a stdlib/Comment resource prints as.
func commentOf(r bdpResource) *types.Comment {
	c := &types.Comment{ID: r.ID.ID, Text: r.text("body"), Author: r.text("author")}
	if c.Author == "" {
		c.Author = r.actor()
	}
	var target struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(r.Body["target"], &target)
	c.IssueID = target.ID
	c.CreatedAt, _ = time.Parse(time.RFC3339, r.CreatedAt)
	return c
}

// bdpComments is bd comments ID: a list of the comments on ID, in the
// standard library's order, birth time and then id.
func bdpComments(ctx context.Context, issueID string, localTime bool) (handled bool, err error) {
	ws, err := openBDPWorkspace("comments")
	if ws == nil {
		return err != nil, err
	}
	where, err := ws.annotationFilter(ctx, bdproute.TypeComment, issueID)
	if err != nil {
		return true, err
	}
	entries, err := ws.listAll(ctx, where)
	if err != nil {
		return true, err
	}
	comments := make([]*types.Comment, 0, len(entries))
	for _, r := range entries {
		comments = append(comments, commentOf(r))
	}
	sort.SliceStable(comments, func(i, j int) bool {
		if !comments[i].CreatedAt.Equal(comments[j].CreatedAt) {
			return comments[i].CreatedAt.Before(comments[j].CreatedAt)
		}
		return comments[i].ID < comments[j].ID
	})
	return true, ws.print(func() error { return printCommentsList(issueID, comments, localTime) })
}

// bdpCommentAdd is bd comment and bd comments add: a create of one
// stdlib/Comment that points at the issue. The service decides who the
// author is, so naming one is refused. command is the command's name and
// printed is how it reports success.
func bdpCommentAdd(ctx context.Context, command, issueID, author, text string, printed func(*types.Comment) error) (handled bool, err error) {
	ws, err := openBDPWorkspace(command)
	if ws == nil {
		return err != nil, err
	}
	if author != "" {
		return true, ws.refuse("--author names who wrote the comment, and a BDP service decides who the caller is")
	}
	if _, err := wire.ParsePathID(issueID); err != nil {
		return true, bdpLocalError("%v", err)
	}
	if !ws.profile.Offers("create") {
		ws.refresh(ctx)
	}
	if !ws.profile.Offers("create") {
		return true, ws.refuse("it needs the primitive create, which this service does not offer")
	}
	body := map[string]any{"target": map[string]any{"id": issueID}, "body": text}
	res, cerr := ws.conn.Create(ctx, writeBody(bdproute.TypeComment, body), "")
	if err := ws.wrote("create", res, cerr); err != nil {
		return true, err
	}
	// The answer names the new comment. Its author and birth time are the
	// service's; bd reports the time it was sent.
	comment := &types.Comment{ID: writtenID(res.Answer), IssueID: issueID, Text: text, CreatedAt: time.Now().UTC().Truncate(time.Second)}
	return true, ws.print(func() error { return printed(comment) })
}

// writtenID is the id a write's answer names: a bare id, or a reference.
func writtenID(answer json.RawMessage) string {
	var bare struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(answer, &bare) != nil {
		return ""
	}
	var id string
	if json.Unmarshal(bare.ID, &id) == nil {
		return id
	}
	var ref struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(bare.ID, &ref)
	return ref.ID
}

// bdpLabelEdit is bd label add and bd label remove for one issue and one
// label: a put, or a delete, of the stdlib/Label whose id is made from its
// key. An add of a label that is there, and a remove of one that is not,
// are reported as unchanged, as natively.
func bdpLabelEdit(ctx context.Context, command string, issueIDs, labels []string, operation string) (handled bool, err error) {
	ws, err := openBDPWorkspace(command)
	if ws == nil {
		return err != nil, err
	}
	if len(issueIDs) != 1 || len(labels) != 1 {
		return true, ws.labelEditMany(ctx, issueIDs, labels, operation)
	}
	id, err := bdproute.LabelID(issueIDs[0], labels[0])
	if err != nil {
		return true, bdpLocalError("%v", err)
	}
	primitive := "put"
	if operation == labelOperationRemoved {
		primitive = "delete"
	}
	if !ws.profile.Offers(primitive) {
		ws.refresh(ctx)
	}
	if !ws.profile.Offers(primitive) {
		return true, ws.refuse(fmt.Sprintf("it needs the primitive %s, which this service does not offer", primitive))
	}
	// A put answers the same whether the label was there or not, so an
	// add is reported as added.
	changed := true
	if operation == labelOperationRemoved {
		// A delete of a label removed earlier succeeds again. Where the
		// service takes a guard, the delete applies only to a live label,
		// so a second remove is reported as unchanged.
		var guards wire.WriteGuards
		if live := ws.liveGuard("name"); live != nil && ws.profile.Advertises("delete.precondition") {
			guards.Precondition, _ = json.Marshal(live)
		}
		res, derr := ws.conn.Delete(ctx, id, guards, wire.DeleteOptions{})
		if derr == nil && res.Status == 412 && ws.out == "" {
			changed = false
		} else {
			status, err := ws.written("delete", res, derr)
			if err != nil {
				return true, err
			}
			changed = status != 404 && status != 410
		}
	} else {
		body := map[string]any{"target": map[string]any{"id": issueIDs[0]}, "name": labels[0]}
		if err := ws.putKeyed(ctx, id, writeBody(bdproute.TypeLabel, body), fmt.Sprintf("the label %q on %s", labels[0], issueIDs[0])); err != nil {
			return true, err
		}
	}
	outcome := labelEditOutcome{issueID: issueIDs[0], labels: labels, changed: []bool{changed}}
	return true, ws.print(func() error { return reportLabelEdit([]labelEditOutcome{outcome}, operation, jsonOutput) })
}

// labelNames lists the labels on target ("" for every label), by name.
func (ws *bdpWorkspace) labelNames(ctx context.Context, target string) ([]string, error) {
	where, err := ws.annotationFilter(ctx, bdproute.TypeLabel, target)
	if err != nil {
		return nil, err
	}
	entries, err := ws.listAll(ctx, where)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, r := range entries {
		if name := r.text("name"); name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// bdpLabelList is bd label list ID: a list of the labels on ID.
func bdpLabelList(ctx context.Context, issueID string) (handled bool, err error) {
	ws, err := openBDPWorkspace("label list")
	if ws == nil {
		return err != nil, err
	}
	names, err := ws.labelNames(ctx, issueID)
	if err != nil {
		return true, err
	}
	sort.Strings(names)
	return true, ws.print(func() error { return printLabelList(issueID, names) })
}

// bdpLabelListAll is bd label list-all: every label, counted by name. That
// is a count grouped by name, which no primitive answers by itself (a list
// would leave the counting to bd; gastownhall/bdp#810 decision 1). Under
// the grouped count's trial it is one call of the standard library's
// count, as bd count --by-* is; otherwise it is refused. Labels are under
// design in gastownhall/bdp#817.
func bdpLabelListAll(ctx context.Context) (handled bool, err error) {
	ws, err := openBDPWorkspace("label list-all")
	if ws == nil {
		return err != nil, err
	}
	if !bdpCountGroupByOn() {
		return true, ws.refuse(fmt.Sprintf("it counts every label by name: a list would leave the counting to bd, and the standard library's count takes no groupBy yet (gastownhall/bdp#810, gap 1). The setting %s=on sends one as a trial, to a service that takes it", bdpCountGroupByKey))
	}
	where, err := bdproute.AnnotationQuery(ws.profile, bdproute.TypeLabel)
	var needs *bdproute.NeedsError
	if errors.As(err, &needs) && ws.refresh(ctx) {
		where, err = bdproute.AnnotationQuery(ws.profile, bdproute.TypeLabel)
	}
	switch {
	case errors.As(err, &needs):
		return true, ws.refuse(needs.Error())
	case err != nil:
		return true, bdpLocalError("%v", err)
	}
	op, err := ws.needOperation(ctx, bdproute.CountOperation, ": a list would leave the counting to bd")
	if err != nil {
		return true, err
	}
	args := []wire.CallArgument{arg("where", where), arg("groupBy", []string{"body", "name"})}
	_, counts, err := ws.groupedCount(ctx, op, args, "label")
	if err != nil {
		return true, err
	}
	return true, ws.print(func() error { return printLabelListAll(counts) })
}

// bdpLabelRefused refuses a label command that has no single request on a
// BDP service, with the reason.
func bdpLabelRefused(command, reason string) (handled bool, err error) {
	ws, err := openBDPWorkspace(command)
	if ws == nil {
		return err != nil, err
	}
	return true, ws.refuse(reason)
}

// bdpTag is bd tag ID LABEL: the same put as bd label add, reported the
// way bd tag reports it. The native JSON is the whole issue, which would
// be a second request; under --json bd prints nothing, as natively when
// the issue cannot be read back.
func bdpTag(ctx context.Context, issueID, label string) (handled bool, err error) {
	ws, err := openBDPWorkspace("tag")
	if ws == nil {
		return err != nil, err
	}
	id, err := bdproute.LabelID(issueID, label)
	if err != nil {
		return true, bdpLocalError("%v", err)
	}
	if !ws.profile.Offers("put") {
		ws.refresh(ctx)
	}
	if !ws.profile.Offers("put") {
		return true, ws.refuse("it needs the primitive put, which this service does not offer")
	}
	body := map[string]any{"target": map[string]any{"id": issueID}, "name": label}
	if err := ws.putKeyed(ctx, id, writeBody(bdproute.TypeLabel, body), fmt.Sprintf("the label %q on %s", label, issueID)); err != nil {
		return true, err
	}
	return true, ws.print(func() error {
		if jsonOutput {
			// Natively this is the whole issue, which is another read. The
			// label command's own answer says the same thing in one request.
			return outputJSON([]map[string]interface{}{{"status": "added", "issue_id": issueID, "label": label}})
		}
		fmt.Printf("%s Added label %q to %s\n", ui.RenderPass("✓"), label, formatFeedbackID(issueID, ""))
		return nil
	})
}

// bdpVersions is bd versions ID: the resource's revisions, read to the
// end, in the native shape: newest first, numbered from the oldest. A
// BDP revision has no local number, so the number is its place in the
// history.
func bdpVersions(ctx context.Context, issueID string) (handled bool, err error) {
	ws, err := openBDPWorkspace("versions")
	if ws == nil {
		return err != nil, err
	}
	if _, err := wire.ParsePathID(issueID); err != nil {
		return true, bdpLocalError("%v", err)
	}
	if !ws.profile.Offers("revisions") {
		ws.refresh(ctx)
	}
	if !ws.profile.Offers("revisions") {
		return true, HandleErrorRespectJSON("the BDP service at %s keeps no revisions, so it has no versions to list.", ws.serverURL)
	}
	missing := false
	revisions, err := ws.readPages("revisions",
		func() (*wire.ListResult, error) {
			res, err := ws.conn.Revisions(ctx, issueID, wire.RevisionsParams{})
			if err == nil && res.Page == nil && res.Status == 404 && ws.out == "" {
				// An empty page ends the read; the miss is reported below.
				missing = true
				res = &wire.ListResult{Status: 200, Page: json.RawMessage(`{"items":[]}`)}
			}
			return res, err
		},
		func(cursor string) (*wire.ListResult, error) {
			return ws.conn.Revisions(ctx, issueID, wire.RevisionsParams{After: cursor})
		})
	if err != nil {
		return true, err
	}
	if missing {
		return true, HandleErrorRespectJSON("no bead %s in this store, and no versions recorded under that id.", issueID)
	}
	versions := make([]storage.IssueVersion, 0, len(revisions))
	for _, r := range revisions {
		v := storage.IssueVersion{IssueID: issueID, ChangeActor: r.actor(), ChangeMessage: r.Provenance.Message}
		v.ChangeAt, _ = time.Parse(time.RFC3339, r.Provenance.CommittedAt)
		versions = append(versions, v)
	}
	sort.SliceStable(versions, func(i, j int) bool { return versions[i].ChangeAt.After(versions[j].ChangeAt) })
	for i := range versions {
		versions[i].Revision = int64(len(versions) - i)
	}
	outcome := versionsOutcome{Versions: versions, Recording: true}
	return true, ws.print(func() error {
		if jsonOutput {
			return outputJSON(outcome)
		}
		printVersions(issueID, outcome)
		return nil
	})
}

// bdpPing is bd ping: one read of the service's signpost, GET /, which
// every BDP scope answers. It reads nothing about what the service offers.
// Under --output-mode json it prints the signpost.
func bdpPing(ctx context.Context) (handled bool, err error) {
	start := time.Now()
	target, ok := bdpNativeTarget()
	if !ok {
		err = bdpOutputModeElsewhere()
		return err != nil, err
	}
	out, err := bdpGenericOutputMode()
	if err != nil {
		return true, bdpLocalError("%v", err)
	}
	resolveMs := time.Since(start).Milliseconds()
	target.ExpectProjectID = ""
	target.V0NotOffered = false
	conn, err := httpclient.Dial(target, httpclient.DialOptions{
		UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix,
	})
	if err != nil {
		return true, pingFail(start, fmt.Sprintf("store not initialized: %v", err))
	}
	storeMs := time.Since(start).Milliseconds()
	signpost, err := conn.Descriptor(ctx)
	if err != nil {
		return true, pingFail(start, fmt.Sprintf("query failed: %v", err))
	}
	if out != "" {
		// The signpost is the answer: what the scope says of itself.
		if err := bdpPrint(os.Stdout, out, signpost, false); err != nil {
			return true, bdpLocalError("printing the answer: %v", err)
		}
		return true, nil
	}
	totalMs := time.Since(start).Milliseconds()
	if jsonOutput {
		return true, outputJSON(map[string]interface{}{
			"status":     "ok",
			"resolve_ms": resolveMs,
			"store_ms":   storeMs - resolveMs,
			"query_ms":   totalMs - storeMs,
			"total_ms":   totalMs,
		})
	}
	fmt.Fprintf(os.Stdout, "%s bd ping: ok (%dms)\n", ui.RenderPass("✓"), totalMs)
	return true, nil
}
