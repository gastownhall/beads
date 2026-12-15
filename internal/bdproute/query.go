package bdproute

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/timeparsing"
)

// This file is bd query on a BDP service: the standard library's query
// operation (stdlib section 2.1, gastownhall/bdp#806). The expression, the
// order and the page size travel once, in the call. The reply holds the
// first resources, and names a channel only when more remain; a later page
// is one pull of that channel, by the channel and a cursor alone.

// QueryOperation is the standard library operation bd query calls.
const QueryOperation = "query"

// StdlibQueryOperation is query qualified by its package: the carrier a
// list takes when its own list cannot say what it asks.
const StdlibQueryOperation = PackageStdlib + "/" + QueryOperation

// Expr is an expression of bd query's language, as its parser read it. It
// is a copy of that tree with nothing of the parser in it, so this package
// stays free of the store.
type Expr struct {
	// Kind is and, or, not or test.
	Kind string
	// Of is the operands of and, or and not.
	Of []Expr
	// A test: FIELD OP VALUE, with OP one of = != < <= > >=.
	Field, Op, Value string
	// Duration says the value was written as a span (7d, 24h), which
	// means that long ago.
	Duration bool
}

// Node is one node of a QueryExpr in wire form (stdlib.lumen#QueryExpr).
type Node map[string]any

func queryCond(c Condition) Node { return Node{"kind": "cond", "condition": c} }
func queryNot(n Node) Node       { return Node{"kind": "not", "expr": n} }
func queryAll(of ...Node) Node   { return Node{"kind": "all", "of": of} }
func queryAny(of ...Node) Node   { return Node{"kind": "any", "of": of} }

// queryTimes maps the date fields of bd query to where each lives in a
// resource.
var queryTimes = map[string][]string{
	"created": {"createdAt"}, "created_at": {"createdAt"},
	"updated": {"provenance", "committedAt"}, "updated_at": {"provenance", "committedAt"},
	"closed": body("closedAt"), "closed_at": body("closedAt"),
	"started": body("startedAt"), "started_at": body("startedAt"),
}

// queryTexts maps the fields bd query searches as text to their property.
var queryTexts = map[string]string{"title": "title", "description": "description", "desc": "description", "notes": "notes"}

// queryFlags maps the yes-or-no fields to the test that says yes.
var queryFlags = map[string]Condition{
	"pinned":    {"kind": "compare", "field": body("pinned"), "op": "eq", "value": true},
	"template":  {"kind": "compare", "field": body("isTemplate"), "op": "eq", "value": true},
	"ephemeral": {"kind": "compare", "field": []string{"storageClass"}, "op": "eq", "value": "ephemeral"},
}

// queryNotLowered is the fields bd query has natively that no test on one
// resource can answer: each is a relationship to another resource.
var queryNotLowered = map[string]string{
	"label":  "a label is a resource beside the issue, not a property of it; the query needs a traversal the issue package has yet to name",
	"labels": "a label is a resource beside the issue, not a property of it; the query needs a traversal the issue package has yet to name",
	"parent": "a parent is a relationship to another issue; the query needs a traversal the issue package has yet to name",
}

// lowerExpr is the QueryExpr for e. closed reports whether e tests an
// issue's status or when it closed, anywhere in it: bd query leaves closed
// issues out unless the expression speaks of them.
func lowerExpr(e Expr, pr Profile, now time.Time) (node Node, closed bool, err error) {
	switch e.Kind {
	case "and", "or":
		of := make([]Node, 0, len(e.Of))
		for _, sub := range e.Of {
			n, c, err := lowerExpr(sub, pr, now)
			if err != nil {
				return nil, false, err
			}
			of = append(of, n)
			closed = closed || c
		}
		if e.Kind == "and" {
			return queryAll(of...), closed, nil
		}
		return queryAny(of...), closed, nil
	case "not":
		if len(e.Of) != 1 {
			return nil, false, fmt.Errorf("NOT takes one expression")
		}
		n, c, err := lowerExpr(e.Of[0], pr, now)
		if err != nil {
			return nil, false, err
		}
		return queryNot(n), c, nil
	case "test":
		n, err := lowerTest(e, pr, now)
		if err != nil {
			return nil, false, err
		}
		field := strings.ToLower(e.Field)
		return n, field == "status" || field == "closed" || field == "closed_at", nil
	}
	return nil, false, fmt.Errorf("no expression kind %q", e.Kind)
}

// equality is the node for a field that takes only = and !=. A != is the
// negation of the =, so it also holds for a resource that lacks the member,
// as it does natively; Core's own "ne" never matches an absent member.
func equality(e Expr, yes Node) (Node, error) {
	switch e.Op {
	case "=":
		return yes, nil
	case "!=":
		return queryNot(yes), nil
	}
	return nil, fmt.Errorf("%s takes = and !=, not %s", e.Field, e.Op)
}

func lowerTest(e Expr, pr Profile, now time.Time) (Node, error) {
	field := strings.ToLower(e.Field)
	compare := func(path []string, op string, value any) Node {
		return queryCond(Condition{"kind": "compare", "field": path, "op": op, "value": value})
	}
	if why, no := queryNotLowered[field]; no {
		return nil, &RefusalError{fmt.Sprintf("the field %s has no test bd can send yet: %s", field, why)}
	}
	if path, isTime := queryTimes[field]; isTime {
		return lowerTimeTest(e, path, now)
	}
	if name, isText := queryTexts[field]; isText {
		if field != "title" && strings.EqualFold(e.Value, "none") {
			return equality(e, queryCond(Condition{"kind": "missing", "field": body(name)}))
		}
		return equality(e, queryCond(Condition{"kind": "matches", "field": body(name), "pattern": e.Value, "using": "substring"}))
	}
	if yes, isFlag := queryFlags[field]; isFlag {
		want, err := queryBool(e.Value)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", field, err)
		}
		if e.Op != "=" && e.Op != "!=" {
			return nil, fmt.Errorf("%s takes = and !=, not %s", e.Field, e.Op)
		}
		// "pinned=false" and "pinned!=true" are the same: not pinned. A
		// resource that lacks the member is not pinned either.
		if (e.Op == "!=") == want {
			return queryNot(queryCond(yes)), nil
		}
		return queryCond(yes), nil
	}
	switch field {
	case "status":
		return equality(e, compare(body("status"), "eq", strings.ToLower(e.Value)))
	case "priority":
		n, err := convert("priority", e.Value, "priority", now)
		if err != nil {
			return nil, fmt.Errorf("priority %q: want a priority from 0 to 4 (or P0 to P4)", e.Value)
		}
		if e.Op == "=" || e.Op == "!=" {
			return equality(e, compare(body("priority"), "eq", n))
		}
		return compare(body("priority"), whereCompare[e.Op], n), nil
	case "type":
		t, err := subtype(e.Value)
		if err != nil {
			return nil, fmt.Errorf("type %q: want one issue type, such as task or bug", e.Value)
		}
		tc, err := typeCondition(pr, t)
		if err != nil {
			return nil, err
		}
		return equality(e, queryCond(tc))
	case "assignee", "owner":
		if strings.EqualFold(e.Value, "none") {
			return equality(e, queryCond(Condition{"kind": "missing", "field": body(field)}))
		}
		return equality(e, compare(body(field), "eq", e.Value))
	case "id", "spec", "spec_id":
		path := resourceID
		if field != "id" {
			path = body("specId")
		}
		if strings.ContainsAny(e.Value, "*?") {
			return equality(e, queryCond(Condition{"kind": "matches", "field": path, "pattern": e.Value, "using": "glob"}))
		}
		return equality(e, compare(path, "eq", e.Value))
	case "mol_type":
		if !molTypes[e.Value] {
			return nil, fmt.Errorf("mol_type %q: want swarm, patrol or work", e.Value)
		}
		return equality(e, compare(body("molType"), "eq", e.Value))
	case "has_metadata_key":
		return equality(e, queryCond(Condition{"kind": "has", "field": []string{"metadata", e.Value}}))
	}
	if key, isMetadata := strings.CutPrefix(e.Field, "metadata."); isMetadata && key != "" {
		return equality(e, compare([]string{"metadata", key}, "eq", e.Value))
	}
	return nil, fmt.Errorf("unknown field: %s", e.Field)
}

// lowerTimeTest is a test on a date. A span (7d) is that long ago. A date
// stands for its whole day, so = is the day, and <= runs to the day's end,
// as natively.
func lowerTimeTest(e Expr, path []string, now time.Time) (Node, error) {
	var t time.Time
	var err error
	if e.Duration {
		t, err = timeparsing.ParseCompactDuration("-"+strings.TrimPrefix(e.Value, "+"), now)
	} else {
		t, err = timeparsing.ParseRelativeTime(strings.TrimSpace(e.Value), now)
	}
	if err != nil {
		return nil, fmt.Errorf("%s %q: %v", e.Field, e.Value, err)
	}
	at := func(op string, when time.Time) Node {
		return queryCond(Condition{"kind": "compare", "field": path, "op": op, "value": when.UTC().Format(time.RFC3339)})
	}
	dayStart := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	dayEnd := dayStart.Add(24 * time.Hour)
	switch e.Op {
	case "=":
		return queryAll(at("ge", dayStart), at("lt", dayEnd)), nil
	case ">":
		return at("gt", t), nil
	case ">=":
		return at("ge", t), nil
	case "<":
		return at("lt", t), nil
	case "<=":
		return at("lt", dayEnd), nil
	}
	return nil, fmt.Errorf("%s does not take %s", e.Field, e.Op)
}

func queryBool(text string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "true", "yes", "1":
		return true, nil
	case "false", "no", "0":
		return false, nil
	}
	return false, fmt.Errorf("want true or false, not %q", text)
}

// queryKinds collects the leaf condition kinds of a QueryExpr.
func queryKinds(n Node, into map[string]bool) {
	switch n["kind"] {
	case "cond":
		if c, ok := n["condition"].(Condition); ok {
			kind, _ := c["kind"].(string)
			into[kind] = true
		}
	case "not":
		if sub, ok := n["expr"].(Node); ok {
			queryKinds(sub, into)
		}
	default:
		subs, _ := n["of"].([]Node)
		for _, sub := range subs {
			queryKinds(sub, into)
		}
	}
}

// lowerQuery is bd query: one call of the standard library's query, or,
// with --cursor, one pull of the channel an earlier call named.
func lowerQuery(in Input, pr Profile, req *Request) error {
	if _, resumes := in.Flags["cursor"]; resumes {
		return resumeQuery(in, req)
	}
	if in.Query == nil {
		return fmt.Errorf("bd query needs an expression")
	}
	req.Primitive = "call"
	req.Operation = QueryOperation
	req.Limit = DefaultListLimit
	all, reverse, sortBy := false, false, ""
	for _, f := range flagNames(in) {
		v := last(in.Flags[f])
		switch f {
		case "all":
			all = true
		case "limit":
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return fmt.Errorf("--limit %q: want a count of 0 or more", v)
			}
			// 0 asks for everything. The call takes a limit of 1 or
			// more, so none is sent and the service's own page applies.
			req.Limit = n
		case "sort":
			if _, ok := listSorts[v]; !ok {
				return fmt.Errorf("--sort %q: want one of priority, created, updated, closed, status, id, title, type, assignee", v)
			}
			sortBy = v
		case "reverse":
			reverse = true
		default:
			return &NotLoweredError{Flag: f, Why: Rules["query"][f].Why}
		}
	}
	expr, closed, err := lowerExpr(*in.Query, pr, in.Now)
	if err != nil {
		return err
	}
	// The same frame bd list puts round its filter: issues, without the
	// gate and infrastructure types, and open ones unless the expression
	// or --all says otherwise.
	tc, err := typeCondition(pr, IssueType)
	if err != nil {
		return err
	}
	frame := []Node{queryCond(tc)}
	for _, t := range append([]string{gateType}, infraTypes...) {
		frame = append(frame, queryCond(Condition{"kind": "compare", "field": []string{"type"}, "op": "ne", "value": t}))
	}
	if !all && !closed {
		frame = append(frame, queryCond(Condition{"kind": "missing", "field": body("closedAt")}))
	}
	req.Query = queryAll(append(frame, expr)...)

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

	kinds := map[string]bool{}
	queryKinds(req.Query, kinds)
	for _, kind := range sortedBools(kinds) {
		if kind != "is-type" && kind != "isType" && !pr.Advertises("list.conditions."+kind) {
			return &NeedsError{"this bd query", "list.conditions." + kind}
		}
	}
	return nil
}

// resumeQuery is a later page of an earlier bd query: one pull of its
// channel. The expression and the order are the service's to remember.
func resumeQuery(in Input, req *Request) error {
	if in.Query != nil {
		return fmt.Errorf("--cursor continues an earlier query, whose expression and order the service already has: give no expression with it")
	}
	req.Primitive = "pull"
	req.Limit = DefaultListLimit
	for _, f := range flagNames(in) {
		v := last(in.Flags[f])
		switch f {
		case "cursor":
			channel, after, err := DecodeResume(v)
			if err != nil {
				return err
			}
			req.Channel, req.After = channel, after
		case "limit":
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return fmt.Errorf("--limit %q: want a count of 0 or more", v)
			}
			req.Limit = n
		default:
			return fmt.Errorf("--cursor continues an earlier query, whose expression and order the service already has: --%s cannot be given with it", f)
		}
	}
	return nil
}

// resumePrefix marks a cursor bd made from a channel and a position in it
// (bd query, and since gastownhall/bdp#819 bd list and bd history), so that
// a service's bare cursor is told apart.
const resumePrefix = "q1."

// EncodeResume is the cursor bd hands its user for the rest of a result
// read from a channel. A cursor of a channel means nothing without the channel's id, so
// the one value holds both. after is empty before the channel's first read.
func EncodeResume(channel, after string) string {
	raw, _ := json.Marshal(map[string]string{"channel": channel, "after": after})
	return resumePrefix + base64.RawURLEncoding.EncodeToString(raw)
}

// IsResume reports whether token is a cursor EncodeResume made, rather
// than a service's own.
func IsResume(token string) bool {
	return strings.HasPrefix(strings.TrimSpace(token), resumePrefix)
}

// DecodeResume reads a cursor EncodeResume made.
func DecodeResume(token string) (channel, after string, err error) {
	bad := fmt.Errorf("--cursor %q is not a cursor bd printed", token)
	rest, ok := strings.CutPrefix(strings.TrimSpace(token), resumePrefix)
	if !ok {
		return "", "", bad
	}
	raw, derr := base64.RawURLEncoding.DecodeString(rest)
	var v struct{ Channel, After string }
	if derr != nil || json.Unmarshal(raw, &v) != nil || v.Channel == "" {
		return "", "", bad
	}
	return v.Channel, v.After, nil
}

func sortedBools(m map[string]bool) []string {
	set := map[string][]string{}
	for k := range m {
		set[k] = nil
	}
	return sortedKeys(set)
}
