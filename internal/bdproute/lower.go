package bdproute

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/steveyegge/beads/internal/timeparsing"
)

// Input is one command line with its values, ready to lower.
type Input struct {
	Command string
	// IDs are the resource ids the command line names, as typed.
	IDs []string
	// Flags maps each flag the command line sets (long name, aliases
	// resolved, client-only flags left out) to its values in order. A
	// boolean flag's value is "true". Text read from a file or stdin is
	// already the flag's value.
	Flags map[string][]string
	// Title is create's positional argument.
	Title string
	// Query is bd query's expression, as parsed; nil when none was given.
	Query *Expr
	// Now is the time the command ran, for relative times and closedAt.
	Now time.Time
}

// Condition is one list condition in wire form (core.lumen#listCondition).
type Condition map[string]any

// PatchOp is one JSON Patch operation.
type PatchOp map[string]any

// Request is the one primitive request a command line lowers to.
type Request struct {
	// Primitive is get, list, revisions, create, patch or delete.
	Primitive string `json:"primitive"`
	// ID is the resource the request names (get, patch, delete), which
	// may pin a revision for get (ID@REV).
	ID string `json:"id,omitempty"`

	// Create.
	Type        string         `json:"type,omitempty"`
	RequestedID string         `json:"requestedId,omitempty"`
	Body        map[string]any `json:"body,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`

	// Patch, and the guards a write carries.
	Patch        []PatchOp   `json:"patch,omitempty"`
	Precondition []Condition `json:"precondition,omitempty"`
	// Guards says, in words, what each precondition requires, for the
	// message when the service answers that one did not hold.
	Guards     []string `json:"-"`
	IfRevision string   `json:"ifRevision,omitempty"`

	// List, and revisions.
	Where []Condition `json:"where,omitempty"`
	Limit int         `json:"limit,omitempty"`
	// After resumes a list or a history after a cursor an earlier page
	// gave. The cursor is all that is sent: the service keeps the rest.
	// Only a service from before gastownhall/bdp#819 takes it on list or
	// revisions; on a later one a page after the first is a pull of the
	// channel the first answer named (Channel).
	After string `json:"after,omitempty"`
	// OldList says the service predates enumerate (gastownhall/bdp#819):
	// a list goes to GET /-/list, not GET /-/enumerate.
	OldList bool `json:"oldList,omitempty"`
	// Keep is how many revisions a history prints, the newest: 0 is all.
	// Core's revisions lists oldest first, so bd reads the whole history
	// in its one request and keeps the newest itself.
	Keep int `json:"keep,omitempty"`
	// Expand names the references a read asks the service to inline.
	Expand []string `json:"expand,omitempty"`
	// Sort is list's ordering, first key first.
	Sort []SortKey `json:"sort,omitempty"`
	// Omit names the members a list leaves out of each resource, as JSON
	// Pointers. Where OmitHere is set the service takes no selector on
	// list, so bd leaves them out of the answer itself.
	Omit     []string `json:"omit,omitempty"`
	OmitHere bool     `json:"omitHere,omitempty"`
	// Outbound and Inbound ask a get to also return the relationships
	// that start or end at the resource.
	Outbound *EdgeSelect `json:"outbound,omitempty"`
	Inbound  *EdgeSelect `json:"inbound,omitempty"`
	// NotShown says, in words, why bd show left relationships out when
	// nobody asked it to. It is not sent.
	NotShown string `json:"notShown,omitempty"`

	// Delete.
	Cascade bool `json:"cascade,omitempty"`
	DryRun  bool `json:"dryRun,omitempty"`

	// Operation is the operation a call names: a standard library
	// operation by its name (query, batch), or a facade qualified by its
	// package (stdlib/show, stdlib/delete: Facade). Query is a query's
	// predicate (stdlib.lumen#QueryExpr).
	Operation string `json:"operation,omitempty"`
	Query     Node   `json:"query,omitempty"`
	// Channel is the channel a pull reads: the rest of an earlier query.
	Channel string `json:"channel,omitempty"`

	// Revisions asks an export for every revision, not the current state.
	Revisions bool `json:"revisions,omitempty"`

	// Refs is the ids a show reads or a delete removes.
	Refs []string `json:"refs,omitempty"`

	// Items is a batch's invocations, in order, and Atomic says all of
	// them commit or none.
	Items  []BatchItem `json:"items,omitempty"`
	Atomic bool        `json:"atomic,omitempty"`
}

// SortKey is one ordering term of a list (core.lumen#SortKey). Direction is
// empty for ascending, which is Core's default.
type SortKey struct {
	Field     []string `json:"field"`
	Direction string   `json:"direction,omitempty"`
}

// EdgeSelect is one relationships clause of a get's selector: which edges on
// one side of the resource to return, and how much of the resource at the
// far end of each. It is the sketch on gastownhall/bdp#770, not Core.
type EdgeSelect struct {
	// Limit is the most edges the service returns. It answers with the
	// true total beside them.
	Limit int `json:"limit,omitempty"`
	// Far shapes the resource at the far end. Nil asks for a reference
	// to it and nothing more.
	Far *FarSelect `json:"far,omitempty"`
}

// FarSelect is the selector applied to the far end of each edge.
type FarSelect struct {
	Include []string `json:"include"`
}

// The capability names the #770 sketch uses, under `core.get`. A service
// that advertises the first takes the outbound and inbound clauses; one
// that also advertises the second takes `far` in them. Neither name is
// Core's: Core has no such capability yet.
const (
	CapRelationships    = "get.relationships"
	CapRelationshipsFar = "get.relationshipsFar"
)

// RelationshipLimit is the most relationships bd show asks for in each
// direction. An issue can have thousands of inbound edges; the answer
// carries the true total, so a cut list is never passed off as whole.
const RelationshipLimit = 50

// farSummary is what bd show prints of the resource at the far end of an
// edge: with its id and type, the line native bd show prints.
var farSummary = []string{"/body/title", "/body/status", "/body/priority"}

// IssueType is the issue package's root type path. A subtype is one
// segment under it (issue/bug): a type path is the single-is chain.
const IssueType = "issue"

// DoneStatus is the built-in status in the done category. A service that
// hosts no issue package has no other: custom statuses are scope
// configuration, which only the package carries.
const DoneStatus = "closed"

// DefaultListLimit is bd list's page size when --limit is not given.
const DefaultListLimit = 50

// gateType and infraTypes are the issue types bd list leaves out unless a
// flag asks for them, as native bd does. Each is left out by its exact type
// path. Native bd reads the infrastructure set from the workspace's
// configuration; over BDP it is this fixed set.
var (
	gateType   = IssueType + "/gate"
	infraTypes = []string{IssueType + "/agent", IssueType + "/role", IssueType + "/message"}
)

// briefOmit is the free-form text --brief leaves out of each row.
var briefOmit = []string{"/body/description", "/body/design", "/body/acceptanceCriteria", "/body/notes", "/body/payload", "/body/waiters"}

// resourceID is the path to a resource's own id. The envelope's id member
// is a reference, an object, and the id is the text inside it: a test on
// the member itself matches nothing, since a text is never equal to an
// object.
var resourceID = []string{"id", "id"}

// listSorts maps bd list's --sort names to the field each orders by and
// the direction native bd gives it.
var listSorts = map[string]SortKey{
	"priority": {Field: []string{"body", "priority"}},
	"created":  {Field: []string{"createdAt"}, Direction: "desc"},
	"updated":  {Field: []string{"provenance", "committedAt"}, Direction: "desc"},
	"closed":   {Field: []string{"body", "closedAt"}, Direction: "desc"},
	"status":   {Field: []string{"body", "status"}},
	"id":       {Field: resourceID},
	"title":    {Field: []string{"body", "title"}},
	"type":     {Field: []string{"type"}},
	"assignee": {Field: []string{"body", "assignee"}},
}

// molTypes is the molecule types --mol-type takes (issue.lumen#MolType).
var molTypes = map[string]bool{"swarm": true, "patrol": true, "work": true}

// property is where a flag's value lives in an Issue, and how the text the
// user typed becomes its JSON value.
type property struct {
	name string
	as   string
}

// issueProperties maps the flags that write one Issue property, on create
// and on update, to that property (issue.lumen#Issue).
var issueProperties = map[string]property{
	"title":        {"title", "text"},
	"description":  {"description", "text"},
	"design":       {"design", "text"},
	"acceptance":   {"acceptanceCriteria", "text"},
	"notes":        {"notes", "text"},
	"assignee":     {"assignee", "text"},
	"priority":     {"priority", "priority"},
	"estimate":     {"estimatedMinutes", "int"},
	"external-ref": {"externalRef", "text"},
	"spec-id":      {"specId", "text"},
	"due":          {"dueAt", "time"},
	"defer":        {"deferUntil", "time"},
	"status":       {"status", "text"},
}

// NotLoweredError says a flag has a rule but bd cannot build its part of
// the request yet. It is a gap in bd, not a refusal by the design.
type NotLoweredError struct {
	Flag string
	Why  string
}

func (e *NotLoweredError) Error() string {
	return fmt.Sprintf("bd cannot send --%s over BDP yet: %s", e.Flag, e.Why)
}

// RefusalError says bd will not send the command, for a reason that is
// not one capability: the command line asks for something no single
// request can say yet.
type RefusalError struct {
	Reason string
}

func (e *RefusalError) Error() string { return e.Reason }

// NeedsError says the request needs a capability the service does not
// advertise. bd refuses it as capability-not-supported.
type NeedsError struct {
	What string
	Need string
}

func (e *NeedsError) Error() string {
	return fmt.Sprintf("%s needs %s, which this service does not advertise", e.What, e.Need)
}

// Lower builds the one primitive request for a command line whose route is
// the command's own primitive (Choose's carrier). pr decides the spellings
// a service takes and whether bd or the issue package keeps an issue's
// close fields in step.
func Lower(in Input, pr Profile) (Request, error) {
	c, ok := Commands[in.Command]
	if !ok {
		return Request{}, fmt.Errorf("no routing for %q", in.Command)
	}
	req := Request{Primitive: c.Primitive}
	if c.TakesIDs {
		if len(in.IDs) != 1 {
			return Request{}, fmt.Errorf("bd %s over BDP takes one id, not %d", in.Command, len(in.IDs))
		}
		req.ID = in.IDs[0]
	}
	var err error
	switch in.Command {
	case "show":
		err = lowerShow(in, pr, &req)
	case "list":
		err = lowerList(in, pr, &req)
		if err == nil && req.Primitive == "list" {
			req.OldList = !pr.Enumerates()
			if req.After != "" && !req.OldList {
				return Request{}, fmt.Errorf("--cursor %q is not a cursor bd printed for this service: it continues a list with a pull of the channel the first page named", req.After)
			}
			// Native --limit 0, and --all on a service that states no
			// maxLimit, is every row; on the primitive a limit of 0 asks
			// for none, so bd sends the largest page instead.
			if req.Limit == 0 {
				req.Limit = pr.AllLimit("list")
			}
		}
	case "history":
		err = lowerHistory(in, pr, &req)
	case "query":
		err = lowerQuery(in, pr, &req)
	case "export":
		err = lowerExport(in, pr, &req)
	case "create":
		err = lowerCreate(in, &req)
	case "update":
		err = lowerUpdate(in, pr, &req)
	case "delete":
		err = lowerDelete(in, pr, &req)
	}
	if err != nil {
		return Request{}, err
	}
	return req, nil
}

// flagNames is the flags of in, sorted, so a request is built the same
// way whatever order the flags were typed in.
func flagNames(in Input) []string {
	names := make([]string, 0, len(in.Flags))
	for f := range in.Flags {
		names = append(names, f)
	}
	sort.Strings(names)
	return names
}

func last(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[len(values)-1]
}

// convert makes the text of a flag into its property's JSON value.
func convert(flag, text, as string, now time.Time) (any, error) {
	switch as {
	case "text":
		return text, nil
	case "int":
		n, err := strconv.Atoi(strings.TrimSpace(text))
		if err != nil || n < 0 {
			return nil, fmt.Errorf("--%s %q: want a whole number of 0 or more", flag, text)
		}
		return n, nil
	case "priority":
		n, err := strconv.Atoi(strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(text)), "P"))
		if err != nil || n < 0 || n > 4 {
			return nil, fmt.Errorf("--%s %q: want a priority from 0 to 4 (or P0 to P4)", flag, text)
		}
		return n, nil
	case "time":
		t, err := timeparsing.ParseRelativeTime(strings.TrimSpace(text), now)
		if err != nil {
			return nil, fmt.Errorf("--%s %q: %v", flag, text, err)
		}
		return t.UTC().Format(time.RFC3339), nil
	}
	return nil, fmt.Errorf("--%s: no conversion %q", flag, as)
}

// IssueTypePath is the type path of one of bd's issue types (bug, task,
// epic), as bd create sends it. bd import and bd export convert bd's own
// records with it, so a converted issue has the type a created one has.
func IssueTypePath(name string) (string, error) { return subtype(name) }

// subtype is the type path of one of bd's issue types (bug, task, epic).
func subtype(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" || strings.ContainsAny(name, "/ \t") {
		return "", fmt.Errorf("--type %q: want one issue type, such as task or bug", name)
	}
	if name == IssueType {
		return IssueType, nil
	}
	return IssueType + "/" + name, nil
}

// lowerShow builds bd show's one get. By default it asks for every
// relationship of the resource, in both directions, with a short summary of
// the resource at the far end of each. Flags leave a direction out. Where
// the service cannot return relationships with the resource, bd show still
// sends the get and says what it left out (req.NotShown).
func lowerShow(in Input, pr Profile, req *Request) error {
	outbound, inbound := true, true
	for _, f := range flagNames(in) {
		switch f {
		case "include-comments":
			req.Expand = append(req.Expand, "comments")
		case "no-relationships":
			outbound, inbound = false, false
		case "no-outbound":
			outbound = false
		case "no-inbound":
			inbound = false
		case "include-dependents":
			// The default already asks for them. Typed, it is a demand:
			// the plan refuses it where the service cannot answer.
		default:
			return &NotLoweredError{f, "show sends only the get, its comments expansion and its relationships so far"}
		}
	}
	if !outbound && !inbound {
		return nil
	}
	if !pr.Advertises(CapRelationships) {
		req.NotShown = "this service has no way to return a resource's relationships with it in one request"
		return nil
	}
	// An edge is its own resource and never touches its ends' revisions,
	// so an old revision of the resource has no edges of its own to show.
	if _, rev, pinned := strings.Cut(req.ID, "@"); pinned && rev != "current" {
		req.NotShown = "relationships are read at the current revision only, and this names an older one"
		return nil
	}
	clause := func() *EdgeSelect {
		c := &EdgeSelect{Limit: RelationshipLimit}
		if pr.Advertises(CapRelationshipsFar) {
			c.Far = &FarSelect{Include: farSummary}
		}
		return c
	}
	if outbound {
		req.Outbound = clause()
	}
	if inbound {
		req.Inbound = clause()
	}
	return nil
}

// typeCondition is "the resource is an issue of this type", in the
// spelling the service advertises. Core spells the kind is-type and the
// type a TypeRef. Some services advertise and take isType with a bare type
// path instead (gastownhall/bdp#747); bd sends each what it says it takes.
func typeCondition(pr Profile, typ string) (Condition, error) {
	switch {
	case pr.Advertises("list.conditions.is-type"):
		return Condition{"kind": "is-type", "type": map[string]any{"type": typ}, "match": "is-a"}, nil
	case pr.Advertises("list.conditions.isType"):
		return Condition{"kind": "isType", "type": typ, "exact": false}, nil
	}
	return nil, &NeedsError{"listing issues", "list.conditions.is-type"}
}

func body(name string) []string { return []string{"body", name} }

func lowerList(in Input, pr Profile, req *Request) error {
	if _, resumes := in.Flags["cursor"]; resumes {
		return resumeList(in, req)
	}
	typ := IssueType
	showClosed := false
	req.Limit = DefaultListLimit
	// all lifts the limit unless --limit is typed. overdue keeps closed
	// issues out whatever else is said. The three hide flags say which of
	// bd list's default type exclusions to lift.
	all, limited, overdue := false, false, false
	showGates, showInfra := false, false
	var excluded []string
	sortBy, reverse, sorted := "", false, false
	var where []Condition
	compare := func(field []string, op string, value any) {
		where = append(where, Condition{"kind": "compare", "field": field, "op": op, "value": value})
	}
	for _, f := range flagNames(in) {
		values := in.Flags[f]
		v := last(values)
		switch f {
		case "all":
			showClosed = true
			all = true
		case "limit":
			limited = true
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return fmt.Errorf("--limit %q: want a count of 0 or more", v)
			}
			// 0 asks for everything: the service's own page size then applies.
			req.Limit = n
		case "status":
			statuses := splitList(values)
			if len(statuses) == 1 {
				compare(body("status"), "eq", statuses[0])
			} else {
				compare(body("status"), "in", statuses)
			}
		case "type":
			t, err := subtype(v)
			if err != nil {
				return err
			}
			typ = t
		case "id":
			// One id is an equality, which every service takes; a set
			// needs "in".
			if wanted := splitList(values); len(wanted) == 1 {
				compare(resourceID, "eq", wanted[0])
			} else {
				compare(resourceID, "in", wanted)
			}
		case "has-metadata-key":
			where = append(where, Condition{"kind": "has", "field": []string{"metadata", v}})
		case "metadata-field":
			for _, kv := range values {
				k, val, ok := strings.Cut(kv, "=")
				if !ok || k == "" {
					return fmt.Errorf("--metadata-field %q: want key=value", kv)
				}
				if vals := metadataValues(val); len(vals) == 1 {
					compare([]string{"metadata", k}, "eq", val)
				} else {
					compare([]string{"metadata", k}, "in", vals)
				}
			}
		case "exclude-type":
			for _, name := range splitList(values) {
				t, err := subtype(name)
				if err != nil {
					return err
				}
				excluded = append(excluded, t)
			}
		case "overdue":
			overdue = true
			compare(body("dueAt"), "lt", in.Now.UTC().Format(time.RFC3339))
		case "spec":
			// A prefix, as a range. Core orders strings by code point, so
			// the strings that start with v are those from v up to, but
			// not including, v with its last character stepped up by
			// one. Two compares say it, with no pattern dialect.
			if v == "" {
				return fmt.Errorf("--spec: want a spec id prefix")
			}
			compare(body("specId"), "ge", v)
			if end := prefixEnd(v); end != "" {
				compare(body("specId"), "lt", end)
			}
		case "include-all-types":
			showGates, showInfra = true, true
		case "include-gates":
			showGates = true
		case "include-infra":
			showInfra = true
		case "include-templates", "include-ephemeral":
			// Nothing to lift: over BDP bd hides neither. A template is
			// one whose isTemplate is true, and "false or not there"
			// is an OR, which one flat filter cannot say. The storage
			// class is optional on the wire, so a condition on it would
			// drop every resource that does not state one.
		case "sort":
			if _, ok := listSorts[v]; !ok {
				return fmt.Errorf("--sort %q: want priority, created, updated, closed, status, id, title, type or assignee", v)
			}
			sortBy, sorted = v, true
		case "reverse":
			reverse, sorted = true, true
		case "brief":
			req.Omit = append(req.Omit, briefOmit...)
		case "skip-labels":
			req.Omit = append(req.Omit, "/body/labels")
		case "deps":
			if v != "" && v != "scheduling" && v != "all" {
				return fmt.Errorf("--deps %q: want scheduling or all", v)
			}
			req.Expand = append(req.Expand, "dependencies")
		case "include-comments":
			req.Expand = append(req.Expand, "comments")
		case "format":
			return &NotLoweredError{f, "bd does not draw the dependency graph from a BDP answer yet"}
		case "where":
			for _, text := range values {
				c, err := ParseWhere(text)
				if err != nil {
					return err
				}
				where = append(where, c)
			}
		default:
			// Every other filter flag is shorthand for one test on one
			// property (listTests).
			t, ok := listTests[f]
			if !ok {
				return &NotLoweredError{f, "list sends only the conditions bd has mapped so far"}
			}
			c, err := t.lower(f, v, in.Now)
			if err != nil {
				return err
			}
			where = append(where, c)
		}
	}
	// A test on status or on when an issue closed is about closed issues
	// too, however it was typed.
	for _, c := range where {
		showClosed = showClosed || showsClosed(c)
	}
	// An open issue is one with no closedAt: that is the issue package's
	// own test, and the one signal bd keeps true on every service.
	if !showClosed || overdue {
		where = append(where, Condition{"kind": "missing", "field": body("closedAt")})
	}
	if all && !limited {
		// Native --all is every row. One request is one page, so bd asks
		// for the largest page the service says it gives.
		req.Limit = pr.MaxLimit("list")
	}
	tc, err := typeCondition(pr, typ)
	if err != nil {
		return err
	}
	// The default type exclusions apply to a list of every issue type. A
	// --type has already narrowed the list to one type and its subtypes.
	if typ == IssueType {
		if !showGates {
			excluded = append(excluded, gateType)
		}
		if !showInfra {
			excluded = append(excluded, infraTypes...)
		}
	}
	hidden := make([]Condition, 0, len(excluded))
	seen := map[string]bool{}
	for _, t := range excluded {
		if !seen[t] {
			seen[t] = true
			hidden = append(hidden, Condition{"kind": "compare", "field": []string{"type"}, "op": "ne", "value": t})
		}
	}
	req.Where = append(append([]Condition{tc}, hidden...), where...)

	// Order. Native bd list orders by priority, then id. bd asks for the
	// same wherever the service sorts; elsewhere the order is the
	// service's own, and a typed --sort or --reverse is refused.
	if pr.Advertises("list.sort") || pr.sortViaQuery {
		key := listSorts["priority"]
		if sortBy != "" {
			key = listSorts[sortBy]
		}
		if reverse {
			key.Direction = map[string]string{"": "desc", "desc": ""}[key.Direction]
		}
		req.Sort = []SortKey{key}
		if sortBy != "id" {
			req.Sort = append(req.Sort, listSorts["id"])
		}
	} else if sorted {
		return &NeedsError{"ordering this bd list", "list.sort"}
	}

	// The selector. Expanding needs the service; leaving members out bd
	// can do itself on the answer.
	if len(req.Expand) > 0 && !pr.Advertises("list.selector") {
		return &NeedsError{"this bd list", "list.selector"}
	}
	req.OmitHere = len(req.Omit) > 0 && !pr.Advertises("list.selector")
	for _, c := range req.Where {
		kind, _ := c["kind"].(string)
		if kind != "is-type" && kind != "isType" && !pr.Advertises("list.conditions."+kind) {
			return &NeedsError{"this bd list", "list.conditions." + kind}
		}
	}
	return nil
}

// prefixEnd is the least string, in code point order, that is greater than
// every string starting with prefix: prefix with its last character stepped
// up by one. A last character with nothing above it is dropped and the one
// before it stepped instead. It is empty when no string is greater.
// lowerHistory is bd history: the resource's revisions, newest first, as
// native bd prints them. Core's revisions lists them oldest first
// (core.lumen#revisions), and --limit keeps the newest, so bd asks for the
// largest page in its one request, and reverses and cuts the answer itself
// (Keep). A history longer than that page cannot be shown in one request;
// the standard library's showHistory answers newest first.
func lowerHistory(in Input, pr Profile, req *Request) error {
	for _, f := range flagNames(in) {
		v := last(in.Flags[f])
		switch f {
		case "limit":
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return fmt.Errorf("--limit %q: want a count of 0 or more", v)
			}
			// 0 is every entry, natively and here.
			req.Keep = n
		default:
			return &NotLoweredError{Flag: f, Why: Rules["history"][f].Why}
		}
	}
	req.Limit = pr.AllLimit("revisions")
	return nil
}

// resumeList is bd list --cursor: the next page of an earlier list. The
// filter, the order and the selector were sent with the first request and
// the service keeps them with the cursor, so none is sent again, and a
// flag that would send one is refused: it could only disagree.
func resumeList(in Input, req *Request) error {
	req.Limit = DefaultListLimit
	for _, f := range flagNames(in) {
		v := last(in.Flags[f])
		switch f {
		case "cursor":
			// A list that went as a query printed a query's cursor: its
			// next page is a pull of the query's channel.
			if strings.HasPrefix(strings.TrimSpace(v), resumePrefix) {
				channel, after, err := DecodeResume(v)
				if err != nil {
					return err
				}
				req.Primitive, req.Channel, req.After = "pull", channel, after
				continue
			}
			req.After = v
		case "limit":
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return fmt.Errorf("--limit %q: want a count of 0 or more", v)
			}
			req.Limit = n
		default:
			return fmt.Errorf("--cursor continues an earlier list, whose filter, order and selector the service already has: --%s cannot be given with it", f)
		}
	}
	return nil
}

func prefixEnd(prefix string) string {
	runes := []rune(prefix)
	for i := len(runes) - 1; i >= 0; i-- {
		next := runes[i] + 1
		// The surrogate range holds no characters.
		if next >= 0xD800 && next <= 0xDFFF {
			next = 0xE000
		}
		if next <= unicode.MaxRune {
			return string(runes[:i]) + string(next)
		}
	}
	return ""
}

// splitList flattens repeated and comma-separated values.
func splitList(values []string) []string {
	var out []string
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

func lowerCreate(in Input, req *Request) error {
	req.Type = IssueType + "/task"
	// Issue requires status and priority; these are bd's defaults.
	req.Body = map[string]any{"status": "open", "priority": 2}
	if in.Title != "" {
		req.Body["title"] = in.Title
	}
	for _, f := range flagNames(in) {
		v := last(in.Flags[f])
		if p, ok := issueProperties[f]; ok {
			val, err := convert(f, v, p.as, in.Now)
			if err != nil {
				return err
			}
			req.Body[p.name] = val
			continue
		}
		switch f {
		case "append-notes":
			req.Body["notes"] = v
		case "type":
			t, err := subtype(v)
			if err != nil {
				return err
			}
			req.Type = t
		case "id":
			req.RequestedID = v
		case "metadata":
			if err := json.Unmarshal([]byte(v), &req.Metadata); err != nil || req.Metadata == nil {
				return fmt.Errorf("--metadata: want a JSON object")
			}
		default:
			return &NotLoweredError{f, "create sends only the Issue properties bd has mapped so far"}
		}
	}
	if title, _ := req.Body["title"].(string); strings.TrimSpace(title) == "" {
		return fmt.Errorf("bd create needs a title")
	}
	// An issue created in the done status is created closed, whole.
	if req.Body["status"] == DoneStatus {
		req.Body["closedAt"] = in.Now.UTC().Format(time.RFC3339)
	}
	return nil
}

func lowerUpdate(in Input, pr Profile, req *Request) error {
	add := func(path string, value any) {
		req.Patch = append(req.Patch, PatchOp{"op": "add", "path": path, "value": value})
	}
	// A guard on a property's current value rides the write as a
	// precondition, which a service answers 412 when it does not hold.
	// Without that capability it is a JSON Patch test step, whose failure
	// is a 400 (gastownhall/bdp#730).
	guard := func(property string, value any) {
		if pr.Advertises("patch.precondition") {
			req.Precondition = append(req.Precondition, Condition{"kind": "compare", "field": body(property), "op": "eq", "value": value})
			req.Guards = append(req.Guards, fmt.Sprintf("its %s is %v (--if-%s)", property, value, property))
			return
		}
		req.Patch = append(req.Patch, PatchOp{"op": "test", "path": "/body/" + property, "value": value})
	}
	var writes []func()
	for _, f := range flagNames(in) {
		v := last(in.Flags[f])
		switch f {
		case "if-status":
			guard("status", v)
			continue
		case "if-assignee":
			if v == "" {
				req.Precondition = append(req.Precondition, Condition{"kind": "missing", "field": body("assignee")})
				req.Guards = append(req.Guards, "it has no assignee (--if-assignee \"\")")
			} else {
				guard("assignee", v)
			}
			continue
		case "if-revision":
			req.IfRevision = v
			continue
		}
		if p, ok := issueProperties[f]; ok {
			if (f == "due" || f == "defer") && strings.TrimSpace(v) == "" {
				return &NotLoweredError{f, "clearing a time is a remove, which fails when there is nothing to remove"}
			}
			val, err := convert(f, v, p.as, in.Now)
			if err != nil {
				return err
			}
			path := "/body/" + p.name
			writes = append(writes, func() { add(path, val) })
			continue
		}
		switch f {
		case "clear-notes":
			writes = append(writes, func() { add("/body/notes", "") })
		case "type":
			t, err := subtype(v)
			if err != nil {
				return err
			}
			writes = append(writes, func() { add("/type", t) })
		case "set-metadata":
			for _, kv := range in.Flags[f] {
				k, val, ok := strings.Cut(kv, "=")
				if !ok || k == "" {
					return fmt.Errorf("--set-metadata %q: want key=value", kv)
				}
				path := "/metadata/" + pointerEscape(k)
				writes = append(writes, func() { add(path, val) })
			}
		default:
			return &NotLoweredError{f, "update sends only the Issue properties bd has mapped so far"}
		}
	}
	// Tests go first, so a failed guard stops the patch before any write.
	for _, w := range writes {
		w()
	}
	if len(writes) == 0 {
		return fmt.Errorf("bd update needs something to change")
	}

	// Where no issue package is hosted, nothing but bd keeps an issue's
	// close fields in step with its status. bd does it in the one patch:
	// a move to the done status also writes closedAt, and any status
	// change is refused on an issue that is already closed, where it
	// would be a reopen. The guard rides the request as a precondition.
	if status, ok := in.Flags["status"]; ok && pr.Model != ModelIssue {
		if !pr.Advertises("patch.precondition") {
			return &NeedsError{"--status", "patch.precondition"}
		}
		req.Precondition = append(req.Precondition, Condition{"kind": "missing", "field": body("closedAt")})
		req.Guards = append(req.Guards, "it is not closed (bd adds this to every status change here)")
		if last(status) == DoneStatus {
			add("/body/closedAt", in.Now.UTC().Format(time.RFC3339))
		}
	}
	return nil
}

// pointerEscape escapes one JSON Pointer reference token (RFC 6901).
func pointerEscape(token string) string {
	return strings.NewReplacer("~", "~0", "/", "~1").Replace(token)
}

func lowerDelete(in Input, pr Profile, req *Request) error {
	force := false
	for _, f := range flagNames(in) {
		switch f {
		case "force":
			force = true
		case "dry-run":
			req.DryRun = true
		case "if-revision":
			req.IfRevision = last(in.Flags[f])
		default:
			return &NotLoweredError{f, "delete sends only the delete and its guards so far"}
		}
	}
	switch {
	case req.DryRun:
	case force:
		// Reap the edges that would otherwise block the delete, as bd's
		// own --force does. A service that does not advertise cascade
		// tracks no such edges, and refuses the parameter.
		req.Cascade = pr.Advertises("delete.cascade")
	default:
		// Without --force bd previews, and a preview is the service's dry run.
		if !pr.Advertises("delete.dryRun") {
			return &NeedsError{"bd delete without --force (a preview)", "delete.dryRun"}
		}
		req.DryRun = true
	}
	return nil
}

// metadataValues is what --metadata-field key=v matches. Native bd compares
// the stored value's text, so key=1 finds the number 1 as well as the string
// "1". A service compares JSON values, so where v reads as a JSON number,
// boolean or null, bd asks for that value too.
func metadataValues(v string) []any {
	if v == "" || strings.TrimSpace(v) != v || strings.ContainsAny(v[:1], `"{[`) || !json.Valid([]byte(v)) {
		return []any{v}
	}
	d := json.NewDecoder(strings.NewReader(v))
	d.UseNumber()
	var x any
	if d.Decode(&x) != nil {
		return []any{v}
	}
	return []any{v, x}
}
