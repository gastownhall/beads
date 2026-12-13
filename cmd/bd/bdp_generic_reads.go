package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/types"
)

// The reads that are not about one issue, in a workspace connected to a
// native BDP service (gastownhall/bdp#810): bd count, bd search, bd stale,
// bd status and bd events. Each filters as bd list does, by the same
// lowering, and is one request. A read that natively prints a whole set
// follows the cursor to its end.

// bdpCountGroupByKey is the setting that lets bd count --by-* and bd
// status send a grouped count. The standard library's count has no
// groupBy yet (gastownhall/bdp#810, gap 1), so the argument is a trial:
// off unless this is "on". It is read as BD_BDP_COUNT_GROUPBY too.
const bdpCountGroupByKey = "bdp.count-groupby"

// bdpCountGroupByOn is a variable so a test can turn the trial on.
var bdpCountGroupByOn = func() bool {
	return strings.TrimSpace(config.GetString(bdpCountGroupByKey)) == "on"
}

// bdpChangedFlags is the flags the command line set, by name, with their
// values, as the router reads them. skip names flags the caller reads
// itself.
func bdpChangedFlags(cmd *cobra.Command, skip ...string) map[string][]string {
	skipped := map[string]bool{"help": true}
	for _, name := range skip {
		skipped[name] = true
	}
	local := map[string]bool{}
	cmd.LocalFlags().VisitAll(func(f *pflag.Flag) { local[f.Name] = true })
	flags := map[string][]string{}
	cmd.Flags().Visit(func(f *pflag.Flag) {
		if !local[f.Name] || skipped[f.Name] {
			return
		}
		var values []string
		switch f.Value.Type() {
		case "stringSlice":
			values, _ = cmd.Flags().GetStringSlice(f.Name)
		case "stringArray":
			values, _ = cmd.Flags().GetStringArray(f.Name)
		default:
			values = []string{f.Value.String()}
		}
		flags[f.Name] = values
	})
	return flags
}

// filter lowers flags to one query predicate, reading an old record again
// before it refuses. A flag with no single-request form is a refusal.
func (ws *bdpWorkspace) filter(ctx context.Context, flags map[string][]string, extra []bdproute.Node) (bdproute.Request, error) {
	lower := func() (bdproute.Request, error) {
		return bdproute.LowerFilter(flags, extra, ws.profile, time.Now())
	}
	req, err := lower()
	var needs *bdproute.NeedsError
	if errors.As(err, &needs) && ws.refresh(ctx) {
		req, err = lower()
	}
	var refusal *bdproute.RefusalError
	switch {
	case errors.As(err, &needs):
		return req, ws.refuse(needs.Error())
	case errors.As(err, &refusal):
		return req, ws.refuse(refusal.Reason)
	case err != nil:
		return req, bdpLocalError("%v", err)
	}
	return req, nil
}

// needOperation is the standard library operation's call path when the
// service reflects it. When the record says it does not, an old record is
// read again before bd refuses.
func (ws *bdpWorkspace) needOperation(ctx context.Context, op, why string) (string, error) {
	if !ws.profile.ReflectsStdlib(op) {
		ws.refresh(ctx)
	}
	if !ws.profile.ReflectsStdlib(op) {
		return "", ws.refuse(fmt.Sprintf("it needs the standard library's operation %s, which this service does not offer%s", op, why))
	}
	return "stdlib/" + op, nil
}

// sortArgument spells a list's sort keys as the standard library's, which
// takes Core's SortKey (gastownhall/bdp#865): a field path and a direction.
func sortArgument(keys []bdproute.SortKey) []map[string]any {
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		direction := k.Direction
		if direction == "" {
			direction = "asc"
		}
		out = append(out, map[string]any{"field": k.Field, "direction": direction})
	}
	return out
}

// queryRows sends req as one call of the standard library's query and
// returns its rows. With a limit that is the reply's own rows. With none
// (0) it is the whole result: the rest is read from the channel the reply
// names, to its end. The reply is a Page {items, channel?, cursor?}, whose
// channel holds the result from its first row, so the rest starts after
// the cursor; a service from before gastownhall/bdp#819 answered
// {initial, channel?}, whose channel held only the rest.
func (ws *bdpWorkspace) queryRows(ctx context.Context, op string, req bdproute.Request) ([]bdpResource, error) {
	args := []wire.CallArgument{arg("where", req.Query)}
	if len(req.Sort) > 0 {
		args = append(args, arg("sort", sortArgument(req.Sort)))
	}
	if req.Limit > 0 {
		args = append(args, arg("limit", req.Limit))
	}
	var value struct {
		Items   []bdpResource `json:"items"`
		Initial []bdpResource `json:"initial"`
		Cursor  string        `json:"cursor"`
		Channel *struct {
			ID string `json:"id"`
		} `json:"channel"`
	}
	if err := ws.callWrite(ctx, op, args, &value); err != nil {
		return nil, err
	}
	rows, from := value.Items, value.Cursor
	if value.Items == nil && value.Initial != nil {
		rows, from = value.Initial, ""
	}
	if ws.out != "" {
		// The rows are printed as one page: the reply's own, and then the
		// channel's, as bd query prints them.
		var raw struct {
			Items   []json.RawMessage `json:"items"`
			Initial []json.RawMessage `json:"initial"`
		}
		_ = json.Unmarshal(ws.answer, &raw)
		if raw.Items == nil {
			raw.Items = raw.Initial
		}
		ws.tookItems(raw.Items)
	}
	if req.Limit > 0 || value.Channel == nil || value.Channel.ID == "" {
		return rows, nil
	}
	channel := value.Channel.ID
	rest, err := ws.readPages(ctx, "pull",
		func() (*wire.ListResult, error) { return ws.conn.PullPage(ctx, channel, from, 0) },
		func(cursor string) (*wire.ListResult, error) { return ws.conn.PullPage(ctx, channel, cursor, 0) })
	if err != nil {
		return nil, err
	}
	return append(rows, rest...), nil
}

// typeName is the resource's type path. A type is a path, or an object
// that holds one.
func (r bdpResource) typeName() string {
	var path string
	if json.Unmarshal(r.Type, &path) == nil {
		return path
	}
	var ref struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(r.Type, &ref)
	return ref.Type
}

// bdpIssueOf is the native issue a resource prints as in the commands
// whose native shape is a list of issues. It reads the members an issue
// has by their names in the issue package, from the one table bd import
// and bd export convert with (bdpIssueMembers); one the resource lacks is
// left empty.
func bdpIssueOf(r bdpResource) *types.Issue {
	field := func(native string) string { return r.text(bdpMemberOf(native)) }
	issue := &types.Issue{
		ID:                 r.ID.ID,
		Title:              field("title"),
		Description:        field("description"),
		Design:             field("design"),
		AcceptanceCriteria: field("acceptance_criteria"),
		Notes:              field("notes"),
		SpecID:             field("spec_id"),
		Status:             types.Status(field("status")),
		Assignee:           field("assignee"),
		Owner:              field("owner"),
		IssueType:          types.IssueType(lastSegment(r.typeName())),
		CreatedBy:          r.actor(),
	}
	_ = json.Unmarshal(r.Body[bdpMemberOf("priority")], &issue.Priority)
	_ = json.Unmarshal(r.Body["labels"], &issue.Labels)
	issue.CreatedAt, _ = time.Parse(time.RFC3339, r.CreatedAt)
	issue.UpdatedAt, _ = time.Parse(time.RFC3339, r.Provenance.CommittedAt)
	if closed, err := time.Parse(time.RFC3339, field("closed_at")); err == nil {
		issue.ClosedAt = &closed
	}
	return issue
}

// bdpCount is bd count: one call of the standard library's count, whose
// predicate is bd list's filter for the same flags. Like the native
// command it counts closed issues too. No primitive counts in one request,
// so a service that does not reflect count is refused.
func bdpCount(ctx context.Context, cmd *cobra.Command) (handled bool, err error) {
	ws, err := openBDPWorkspace("count")
	if ws == nil {
		return err != nil, err
	}
	by := ""
	set := 0
	for _, name := range []string{"status", "priority", "type", "assignee", "label"} {
		if on, _ := cmd.Flags().GetBool("by-" + name); on {
			by = name
			set++
		}
	}
	if set > 1 {
		return true, HandleErrorRespectJSON("only one --by-* flag can be specified")
	}
	var groupBy []string
	if by != "" {
		groupBy = bdproute.GroupPath(by)
		switch {
		case groupBy == nil:
			return true, ws.refuse(fmt.Sprintf("--by-%s groups by something the issue package does not project yet: a label is a resource beside the issue, not a property of it", by))
		case !bdpCountGroupByOn():
			return true, ws.refuse(fmt.Sprintf("--by-%s needs a grouped count, and the standard library's count takes no groupBy yet (gastownhall/bdp#810, gap 1). The setting %s=on sends one as a trial, to a service that takes it", by, bdpCountGroupByKey))
		}
	}
	flags := bdpChangedFlags(cmd, "by-status", "by-priority", "by-type", "by-assignee", "by-label", "include-ephemeral")
	flags["all"] = []string{"true"}
	req, err := ws.filter(ctx, flags, nil)
	if err != nil {
		return true, err
	}
	op, err := ws.needOperation(ctx, bdproute.CountOperation, ": no primitive counts in one request")
	if err != nil {
		return true, err
	}
	args := []wire.CallArgument{arg("where", req.Query)}
	if groupBy == nil {
		var total int64
		if err := ws.callWrite(ctx, op, args, &total); err != nil {
			return true, err
		}
		return true, ws.print(func() error {
			if jsonOutput {
				return outputJSON(struct {
					Count int64 `json:"count"`
				}{Count: total})
			}
			fmt.Println(total)
			return nil
		})
	}
	total, groups, err := ws.groupedCount(ctx, op, append(args, arg("groupBy", groupBy)), by)
	if err != nil {
		return true, err
	}
	return true, ws.print(func() error { return printCountGroups(total, groups) })
}

// groupedCount sends the trial's grouped count and reads its answer:
// {total, groups: [{key, count}]}. Each key is named as bd count names it.
func (ws *bdpWorkspace) groupedCount(ctx context.Context, op string, args []wire.CallArgument, by string) (int64, map[string]int, error) {
	var value struct {
		Total  int64 `json:"total"`
		Groups []struct {
			Key   json.RawMessage `json:"key"`
			Count int             `json:"count"`
		} `json:"groups"`
	}
	if err := ws.callWrite(ctx, op, args, &value); err != nil {
		return 0, nil, err
	}
	groups := make(map[string]int, len(value.Groups))
	for _, g := range value.Groups {
		groups[bdpGroupName(by, g.Key)] += g.Count
	}
	return value.Total, groups, nil
}

// bdpGroupName names one group of a count as the native command does: a
// priority is P and its number, a type is its last segment, and issues
// with no assignee are "(unassigned)".
func bdpGroupName(by string, key json.RawMessage) string {
	var text string
	if json.Unmarshal(key, &text) != nil {
		text = strings.TrimSpace(string(key))
		if text == "null" {
			text = ""
		}
	}
	switch by {
	case "priority":
		return "P" + text
	case "type":
		return lastSegment(text)
	case "assignee":
		if text == "" {
			return "(unassigned)"
		}
	}
	return text
}

// bdpSearch is bd search TEXT: one call of the standard library's query.
// The text is in the title, or the id starts with it, in every status and
// every issue type, as natively; the filter flags are bd list's. An OR is
// not a flat filter, so no primitive carries it.
func bdpSearch(ctx context.Context, cmd *cobra.Command, text string) (handled bool, err error) {
	ws, err := openBDPWorkspace("search")
	if ws == nil {
		return err != nil, err
	}
	flags := bdpChangedFlags(cmd, "query", "long")
	if status := flags["status"]; len(status) == 1 && status[0] == "all" {
		delete(flags, "status")
	}
	limit, _ := cmd.Flags().GetInt("limit")
	flags["limit"] = []string{strconv.Itoa(limit)}
	flags["all"] = []string{"true"}
	flags["include-all-types"] = []string{"true"}
	req, err := ws.filter(ctx, flags, []bdproute.Node{bdproute.SearchNode(text)})
	if err != nil {
		return true, err
	}
	op, err := ws.needOperation(ctx, bdproute.QueryOperation, ": a title or an id is an OR, which no flat list filter says")
	if err != nil {
		return true, err
	}
	rows, err := ws.queryRows(ctx, op, req)
	if err != nil {
		return true, err
	}
	issues := make([]*types.Issue, 0, len(rows))
	for _, r := range rows {
		issues = append(issues, bdpIssueOf(r))
	}
	return true, ws.print(func() error {
		if jsonOutput {
			items := make([]*types.IssueWithCounts, 0, len(issues))
			for _, issue := range issues {
				items = append(items, &types.IssueWithCounts{Issue: issue})
			}
			return outputJSON(items)
		}
		longFormat, _ := cmd.Flags().GetBool("long")
		outputSearchResults(issues, text, longFormat)
		return nil
	})
}

// bdpStale is bd stale: the issues not closed and not written for days
// days, oldest first. That is bd list --updated-before with an order, so
// it goes as the service's own list where that sorts, and as the standard
// library's query where it does not.
func bdpStale(ctx context.Context, cmd *cobra.Command, days int, status string, limit int) (handled bool, err error) {
	ws, err := openBDPWorkspace("stale")
	if ws == nil {
		return err != nil, err
	}
	flags := bdpChangedFlags(cmd, "days", "status", "limit")
	flags["updated-before"] = []string{time.Now().Add(-time.Duration(days) * 24 * time.Hour).UTC().Format(time.RFC3339)}
	flags["sort"], flags["reverse"] = []string{"updated"}, []string{"true"}
	flags["limit"] = []string{strconv.Itoa(limit)}
	if status != "" {
		flags["status"] = []string{status}
	}
	req, err := ws.filter(ctx, flags, nil)
	if err != nil {
		return true, err
	}
	var rows []bdpResource
	switch {
	case ws.profile.ReflectsStdlib(bdproute.QueryOperation):
		rows, err = ws.queryRows(ctx, "stdlib/"+bdproute.QueryOperation, req)
	case ws.profile.Offers("list") && ws.profile.Advertises("list.sort"):
		rows, err = ws.listRows(ctx, flags, limit)
	default:
		return true, ws.refuse("it needs the oldest first: the standard library's operation query, or a list that sorts (list.sort), and this service offers neither")
	}
	if err != nil {
		return true, err
	}
	issues := make([]*types.Issue, 0, len(rows))
	for _, r := range rows {
		issues = append(issues, bdpIssueOf(r))
	}
	return true, ws.print(func() error { return renderStale(issues, days) })
}

// listRows sends flags as the one list they are on bd list, and returns
// its page's rows.
func (ws *bdpWorkspace) listRows(ctx context.Context, flags map[string][]string, limit int) ([]bdpResource, error) {
	req, err := bdproute.Lower(bdproute.Input{Command: "list", Flags: flags, Now: time.Now()}, ws.profile)
	var needs *bdproute.NeedsError
	switch {
	case errors.As(err, &needs):
		return nil, ws.refuse(needs.Error())
	case err != nil:
		return nil, bdpLocalError("%v", err)
	}
	res, err := ws.conn.List(ctx, routedListParams(req))
	if err != nil {
		return nil, bdpLocalError("%v", err)
	}
	if res.Page == nil {
		return nil, ws.problem("list", res.Status, res.Problem)
	}
	// The page is the answer, as the service wrote it.
	ws.took(res.Page)
	var page struct {
		Items []bdpResource `json:"items"`
	}
	if err := json.Unmarshal(res.Page, &page); err != nil {
		return nil, bdpLocalError("list at %s did not answer with a page: %v", ws.serverURL, err)
	}
	if limit > 0 && len(page.Items) > limit {
		page.Items = page.Items[:limit]
	}
	return page.Items, nil
}

// bdpStatus is bd status: one grouped count of the issues by status. The
// blocked and ready counts are the issue package's to compute, and print
// as skipped. It needs the grouped count (gap 1), behind the same setting
// as bd count --by-status.
func bdpStatus(ctx context.Context, assigned bool) (handled bool, err error) {
	ws, err := openBDPWorkspace("status")
	if ws == nil {
		return err != nil, err
	}
	if !bdpCountGroupByOn() {
		return true, ws.refuse(fmt.Sprintf("it needs the issues counted by status in one request, and the standard library's count takes no groupBy yet (gastownhall/bdp#810, gap 1). The setting %s=on sends one as a trial, to a service that takes it", bdpCountGroupByKey))
	}
	flags := map[string][]string{"all": {"true"}, "include-all-types": {"true"}}
	if assigned {
		flags["assignee"] = []string{currentActor()}
	}
	req, err := ws.filter(ctx, flags, nil)
	if err != nil {
		return true, err
	}
	op, err := ws.needOperation(ctx, bdproute.CountOperation, ": no primitive counts in one request")
	if err != nil {
		return true, err
	}
	args := []wire.CallArgument{arg("where", req.Query), arg("groupBy", bdproute.GroupPath("status"))}
	total, groups, err := ws.groupedCount(ctx, op, args, "status")
	if err != nil {
		return true, err
	}
	stats := &types.Statistics{
		TotalIssues:      int(total),
		OpenIssues:       groups[string(types.StatusOpen)],
		InProgressIssues: groups[string(types.StatusInProgress)],
		ClosedIssues:     groups[string(types.StatusClosed)],
		DeferredIssues:   groups[string(types.StatusDeferred)],
	}
	return true, ws.print(func() error { return renderStatus(stats, nil) })
}

// bdpChangesChannel is the channel a BDP scope's changes are read from.
const bdpChangesChannel = "sys/changes"

// bdpEvents is bd events tail and bd events export: the scope's change
// feed, read with pull. Each change prints as the service wrote it, one a
// line: it is Core's change record, not the native journal's. With no
// limit the feed is read to its end, each page continuing the last. Under
// --output-mode json the changes print as one {"items": [...]}.
//
// since is the native --since, a sequence number. A position in a BDP
// feed is a cursor, which a number cannot hold, so only 0 (the start) is
// taken.
//
// follow is the native --follow. The feed is read to its end as above, and
// then read live from where that read stopped, with pull's sse transport
// (gastownhall/bdp#813): each change prints as it arrives, until the
// service ends the stream or bd is stopped. A service whose pull does not
// offer sse is refused before anything is read.
func bdpEvents(ctx context.Context, command string, since int64, limit int, follow bool) (handled bool, err error) {
	ws, err := openBDPWorkspace(command)
	if ws == nil {
		return err != nil, err
	}
	switch {
	case since != 0:
		return true, ws.refuse("--since takes a sequence number, and a position in a BDP service's change feed is a cursor, which a number cannot hold; without it the feed is read from its start")
	case follow && ws.out != "":
		return true, ws.refuse(fmt.Sprintf("--output-mode %s prints the changes as one object once the feed is read, and a followed feed is never read to its end; use --output-mode text, or drop --follow", ws.out))
	}
	if !ws.profile.Offers("pull") || (follow && !ws.profile.Advertises("pull.sse")) {
		ws.refresh(ctx)
	}
	if !ws.profile.Offers("pull") {
		return true, ws.refuse("it needs the primitive pull, which this service does not offer")
	}
	if follow && !ws.profile.Advertises("pull.sse") {
		offers := "page only"
		if ws.profile.Advertises("pull.jsonl") {
			offers = "page and jsonl"
		}
		return true, ws.refuse("--follow reads the feed live with pull's sse transport, and this service's pull offers " + offers + "; without --follow the feed is read once, to its end")
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	// emit prints one change, or keeps it for the one object printed at
	// the end.
	emit := func(item json.RawMessage) error {
		if ws.out != "" {
			ws.tookItems([]json.RawMessage{item})
			return nil
		}
		return enc.Encode(item)
	}
	// done prints what was kept, when the changes print as one object.
	done := func() error {
		if ws.out == "" {
			return nil
		}
		ws.paged = true
		return ws.printAnswer()
	}
	printed, cursor := 0, ""
	for page := 0; ; page++ {
		if page == bdpListAllPages {
			return true, bdpLocalError("pull at %s did not end within %d pages", ws.serverURL, bdpListAllPages)
		}
		// What is still wanted, or 0 for no limit.
		want := 0
		if limit > 0 {
			want = limit - printed
		}
		res, err := ws.conn.PullPage(ctx, bdpChangesChannel, cursor, want)
		if err != nil {
			if follow && ctx.Err() != nil {
				// Stopped while catching up: a clean stop, as natively.
				return true, nil
			}
			return true, bdpLocalError("%v", err)
		}
		if res.Page == nil {
			return true, ws.problem("pull", res.Status, res.Problem)
		}
		var p struct {
			Items  []json.RawMessage `json:"items"`
			Cursor string            `json:"cursor"`
			Head   bool              `json:"head"`
		}
		if err := json.Unmarshal(res.Page, &p); err != nil {
			return true, bdpLocalError("pull at %s did not answer with a page: %v", ws.serverURL, err)
		}
		for _, item := range p.Items {
			// Following prints the whole page: the stream goes on from
			// the page's cursor, after its last item.
			if limit > 0 && printed == limit && !follow {
				return true, done()
			}
			if err := emit(item); err != nil {
				return true, err
			}
			printed++
		}
		if p.Cursor == "" || p.Head || len(p.Items) == 0 || (limit > 0 && printed >= limit) {
			if follow {
				// A live source's page always carries its cursor, the
				// place the stream goes on from. Without one, the stream
				// would start the feed again.
				if p.Cursor == "" && printed > 0 {
					return true, bdpLocalError("pull at %s ended its page without a cursor, so bd cannot follow the feed from where the read stopped", ws.serverURL)
				}
				return true, ws.followChanges(ctx, p.Cursor, enc)
			}
			return true, done()
		}
		cursor = p.Cursor
	}
}

// followChanges is bd events tail --follow after the feed was read to its
// end: one pull of the change feed with the sse transport, resuming after
// cursor, printing each change as it arrives. The stream ending, or bd
// being stopped, ends the command cleanly, as natively.
func (ws *bdpWorkspace) followChanges(ctx context.Context, cursor string, enc *json.Encoder) error {
	stream, err := ws.conn.Pull(ctx, bdpChangesChannel, cursor)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		var prob *wire.ProblemError
		if errors.As(err, &prob) {
			code := bdpExitClientError
			if prob.Status == 404 || prob.Status == 405 || prob.Status == 501 {
				code = bdpExitNotSupported
			}
			fmt.Fprintf(os.Stderr, "Error: the BDP service at %s refused to stream %s: %v\n", ws.serverURL, bdpChangesChannel, err) //nolint:gosec // G705: a terminal, not a browser context
			return &exitError{Code: code}
		}
		return bdpLocalError("%v", err)
	}
	defer stream.Close()
	for {
		ev, err := stream.Next()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, io.EOF) {
				return nil
			}
			return bdpLocalError("following %s at %s: %v", bdpChangesChannel, ws.serverURL, err)
		}
		if err := enc.Encode(json.RawMessage(ev.Data)); err != nil {
			return bdpLocalError("the BDP service at %s streamed a change that is not JSON: %v", ws.serverURL, err)
		}
	}
}

// printCountGroups prints a grouped count as bd count does.
func printCountGroups(total int64, counts map[string]int) error {
	type groupCount struct {
		Group string `json:"group"`
		Count int    `json:"count"`
	}
	groups := make([]groupCount, 0, len(counts))
	for group, count := range counts {
		groups = append(groups, groupCount{Group: group, Count: count})
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Group < groups[j].Group })
	if jsonOutput {
		return outputJSON(struct {
			Total  int64        `json:"total"`
			Groups []groupCount `json:"groups"`
		}{Total: total, Groups: groups})
	}
	fmt.Printf("Total: %d\n\n", total)
	for _, g := range groups {
		fmt.Printf("%s: %d\n", g.Group, g.Count)
	}
	return nil
}
