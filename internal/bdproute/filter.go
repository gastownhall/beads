package bdproute

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// This file is the commands that filter as bd list does and are sent as a
// standard-library operation instead (gastownhall/bdp#810): bd list itself
// when its order needs query, and bd count, bd search and bd stale. Each
// reuses bd list's own lowering, so a flag means the same test whichever
// command it is typed on.

// The standard library operations those commands call.
const (
	CountOperation      = "count"
	DuplicatesOperation = "duplicates"
	SimilarOperation    = "similar"
	LintOperation       = "lint"
)

// The standard library's show, by its qualified name (see Facade): it
// reads one resource or several by id in one request. Services offered it
// as showResources (the stdlib draft, gastownhall/bdp#820), as showMany and,
// before that, as getMany; bd calls the newest name a service offers.
const (
	ShowOperation          = PackageStdlib + "/show"
	ShowResourcesOperation = PackageStdlib + "/showResources"
	ShowManyOperation      = PackageStdlib + "/showMany"
	GetManyOperation       = PackageStdlib + "/getMany"
)

// asQuery turns a lowered list into one call of the standard library's
// query: the flat filter is the degenerate "all" of its conditions
// (stdlib.lumen#QueryExpr), and extra are the nodes a flat filter cannot
// say. The leaves stay bound by what the service's list advertises.
func asQuery(req Request, extra []Node, pr Profile) (Request, error) {
	of := make([]Node, 0, len(req.Where)+len(extra))
	for _, c := range req.Where {
		of = append(of, queryCond(c))
	}
	of = append(of, extra...)
	req.Primitive = "call"
	req.Operation = QueryOperation
	req.Query = queryAll(of...)
	req.Where = nil
	// The call's own selector is not sent yet, so bd leaves members out
	// of the answer itself.
	req.OmitHere = len(req.Omit) > 0
	kinds := map[string]bool{}
	queryKinds(req.Query, kinds)
	for _, kind := range sortedBools(kinds) {
		if kind != "is-type" && kind != "isType" && !pr.Advertises("list.conditions."+kind) {
			return Request{}, &NeedsError{"this filter", "list.conditions." + kind}
		}
	}
	return req, nil
}

// queryOnly is the bd list flags that are an OR or a negation of one test:
// no flat filter says them, and a query does.
func queryOnly(flag string) (Node, bool) {
	switch flag {
	case "empty-description":
		return queryAny(
			queryCond(Condition{"kind": "missing", "field": body("description")}),
			queryCond(Condition{"kind": "compare", "field": body("description"), "op": "eq", "value": ""}),
		), true
	case "no-pinned":
		return queryNot(queryCond(queryFlags["pinned"])), true
	}
	return nil, false
}

// LowerListAsQuery lowers a bd list whose route is the standard library's
// query (Choose's "call query"): the same filter, order and page size, as
// one call. It is how a list is ordered on a service whose own list does
// not sort.
func LowerListAsQuery(in Input, pr Profile) (Request, error) {
	flags := map[string][]string{}
	var extra []Node
	for _, f := range flagNames(in) {
		if node, ok := queryOnly(f); ok {
			extra = append(extra, node)
			continue
		}
		flags[f] = in.Flags[f]
	}
	in.Flags = flags
	pr.sortViaQuery = true
	var req Request
	if err := lowerList(in, pr, &req); err != nil {
		return Request{}, err
	}
	return asQuery(req, extra, pr)
}

// LowerFilter lowers the filter flags a command shares with bd list (bd
// count, bd search, bd stale) to one query predicate, with its order and
// page size. flags maps each flag set, by bd list's name for it, to its
// values. extra are nodes of the command's own, ANDed in. A flag with no
// single-request form is a *RefusalError saying why.
func LowerFilter(flags map[string][]string, extra []Node, pr Profile, now time.Time) (Request, error) {
	in := Input{Command: "list", Flags: map[string][]string{}, Now: now}
	names := make([]string, 0, len(flags))
	for name := range flags {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, typed := range names {
		name, values := typed, flags[typed]
		if of, isAlias := Aliases["list"][name]; isAlias {
			name = of
		}
		if node, ok := queryOnly(name); ok {
			extra = append(extra, node)
			continue
		}
		if name == "exclude-status" {
			for _, status := range splitList(values) {
				extra = append(extra, queryNot(queryCond(Condition{"kind": "compare", "field": body("status"), "op": "eq", "value": status})))
			}
			continue
		}
		r, ok := Rules["list"][name]
		switch {
		case !ok:
			return Request{}, &RefusalError{fmt.Sprintf("--%s has no form bd can send to a BDP service yet", typed)}
		case r.Class == ClientOnly:
			continue
		case r.Class == Projection && !pr.IssueProjections:
			return Request{}, &RefusalError{fmt.Sprintf("--%s needs something the issue package does not project yet: %s", typed, r.Why)}
		case r.Class == NotPortable:
			return Request{}, &RefusalError{fmt.Sprintf("--%s has no BDP form: %s", typed, r.Why)}
		case r.Class == Generic || r.Class == Issue:
			return Request{}, &RefusalError{fmt.Sprintf("--%s has no single request that carries it yet: %s", typed, r.Why)}
		}
		in.Flags[name] = values
	}
	pr.sortViaQuery = true
	var req Request
	if err := lowerList(in, pr, &req); err != nil {
		var gap *NotLoweredError
		if errors.As(err, &gap) {
			return Request{}, &RefusalError{fmt.Sprintf("--%s has no form bd can send to a BDP service yet: %s", gap.Flag, gap.Why)}
		}
		return Request{}, err
	}
	return asQuery(req, extra, pr)
}

// SearchNode is bd search's own test: the text is in the title, or the id
// starts with it. The prefix is a range, as bd list --spec is, so it needs
// no pattern dialect.
func SearchNode(text string) Node {
	title := queryCond(Condition{"kind": "matches", "field": body("title"), "pattern": text, "using": "substring"})
	from := queryCond(Condition{"kind": "compare", "field": resourceID, "op": "ge", "value": text})
	end := prefixEnd(text)
	if end == "" || strings.ContainsAny(text, " \t") {
		// Text with a space in it is no id.
		return title
	}
	to := queryCond(Condition{"kind": "compare", "field": resourceID, "op": "lt", "value": end})
	return queryAny(title, queryAll(from, to))
}

// GroupPath is where bd count's --by-NAME reads its group from in a
// resource, or nil for a group no property holds.
func GroupPath(by string) []string {
	switch by {
	case "status", "priority", "assignee":
		return body(by)
	case "type":
		return []string{"type"}
	}
	return nil
}

// LowerShowMany is bd show with several ids: one call of the standard
// library's show (Choose's "call stdlib/show", or an earlier name the
// caller puts in Operation). The relationships of each are not asked for:
// show takes a selector for all of its hits, and the relationships clause
// is a get's.
func LowerShowMany(in Input) (Request, error) {
	req := Request{Primitive: "call", Operation: ShowOperation, Refs: append([]string(nil), in.IDs...)}
	for _, f := range flagNames(in) {
		switch f {
		case "no-relationships", "no-outbound", "no-inbound":
		default:
			return Request{}, &RefusalError{fmt.Sprintf("--%s is not sent with several ids yet: the standard library's show reads the resources and nothing beside them", f)}
		}
	}
	for _, id := range req.Refs {
		if strings.Contains(id, "@") {
			return Request{}, &RefusalError{fmt.Sprintf("%s names a revision, and bd show reads one revision at a time: give it alone", id)}
		}
	}
	req.NotShown = "several resources are read in one request, and their relationships are not part of it"
	return req, nil
}

// NotClosedNode is "not closed": the set bd duplicates and bd
// find-duplicates look at unless a status is asked for. It is a negation
// of an equality, so an issue that states no status is kept, as natively.
func NotClosedNode() Node {
	return queryNot(queryCond(Condition{"kind": "compare", "field": body("status"), "op": "eq", "value": "closed"}))
}

// DuplicateFields is what bd duplicates calls an issue's content: two
// issues are duplicates when these members are identical. The status is
// one of them, so an open issue is never grouped with one in progress.
func DuplicateFields() [][]string {
	return [][]string{body("title"), body("description"), body("design"), body("acceptanceCriteria"), body("status")}
}

// SimilarFields is the text bd find-duplicates compares: the title and
// the description.
func SimilarFields() [][]string {
	return [][]string{body("title"), body("description")}
}
