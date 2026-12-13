package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/steveyegge/beads/issueops"
)

// Core's Filter (core.lumen#Filter, #listCondition) on bd serve's BDP scope
// (OPS-1506, slice 2). [EXPERIMENTAL]
//
// One evaluator serves every place Core takes the grammar: enumerate's and
// export's `where`, and the `?precondition=` state guard of put, patch and
// delete. A Filter is a flat AND of conditions over the representation as it
// is read (bdpRepOf), root-addressed by FieldPath arrays whose first segment
// is an envelope member. Evaluation is in memory, over the representation
// as a generic JSON value; bdpPushdown additionally hands the query layer the
// conditions it can take (issueops.ListRequest), so a filtered enumerate
// reads fewer rows. Pushdown only narrows: every row it returns is still
// evaluated here, so the two can never disagree about a match.

// bdpConditionKinds are the condition kinds this scope evaluates, as
// EnumerateCaps advertises them (core.lumen#ConditionKind).
var bdpConditionKinds = []string{"compare", "matches", "has", "missing", "contains", "contains-any", "excludes", "is-type", "not"}

// bdpMatchModes are the `matches` modes it honours.
var bdpMatchModes = []string{"substring", "glob", "regex"}

// bdpFilterRoots are the filterable roots: the representation's closed
// envelope (core.lumen#rep).
var bdpFilterRoots = map[string]bool{
	"id": true, "authority": true, "type": true, "body": true, "metadata": true,
	"provenance": true, "createdAt": true, "storageClass": true, "retired": true,
}

// bdpCondition is one parsed condition.
type bdpCondition struct {
	kind    string
	field   []string
	op      string
	value   any
	values  []any
	pattern string
	using   string
	re      *regexp.Regexp
	typ     string
	typAuth bool
	exact   bool
	negated *bdpCondition
}

// bdpFilter is a parsed Filter: its conditions, all of which must match.
type bdpFilter []*bdpCondition

// bdpParseFilter reads a Filter's JSON (the `?where=` or `?precondition=`
// value). A malformed filter is invalid-parameter naming param.
func bdpParseFilter(param string, raw []byte) (bdpFilter, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var items []json.RawMessage
	if err := dec.Decode(&items); err != nil {
		return nil, bdpFail("invalid-parameter", "%s: not a Filter, a JSON array of conditions (core.lumen#Filter): %v", param, err)
	}
	if dec.More() {
		return nil, bdpFail("invalid-parameter", "%s: trailing data after the Filter", param)
	}
	out := make(bdpFilter, 0, len(items))
	for i, it := range items {
		c, err := bdpParseCondition(it)
		if err != nil {
			return nil, bdpFail("invalid-parameter", "%s: condition %d: %v", param, i, err)
		}
		out = append(out, c)
	}
	return out, nil
}

func bdpDecodeNumbers(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(v)
}

func bdpParseCondition(raw json.RawMessage) (*bdpCondition, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, fmt.Errorf("a condition is a JSON object with a `kind`")
	}
	var kind string
	if err := json.Unmarshal(m["kind"], &kind); err != nil || kind == "" {
		return nil, fmt.Errorf("a condition names its `kind`")
	}
	allowed := map[string][]string{
		"compare":      {"field", "op", "value"},
		"matches":      {"field", "pattern", "using"},
		"has":          {"field"},
		"missing":      {"field"},
		"contains":     {"field", "value"},
		"contains-any": {"field", "values"},
		"excludes":     {"field", "value"},
		"is-type":      {"type", "match"},
		"not":          {"condition"},
	}
	members, ok := allowed[kind]
	if !ok {
		return nil, fmt.Errorf("kind %q is not a condition kind (%s)", kind, strings.Join(bdpConditionKinds, ", "))
	}
	for name := range m {
		if name != "kind" && !contains(members, name) {
			return nil, fmt.Errorf("%s takes no member %q", kind, name)
		}
	}
	c := &bdpCondition{kind: kind}
	if contains(members, "field") {
		if err := json.Unmarshal(m["field"], &c.field); err != nil || c.field == nil {
			return nil, fmt.Errorf("field: a FieldPath, a JSON array of strings")
		}
		if len(c.field) == 0 || !bdpFilterRoots[c.field[0]] {
			return nil, fmt.Errorf("field %v: the first segment names an envelope member (id, authority, type, body, metadata, provenance, createdAt, storageClass, retired)", c.field)
		}
	}
	need := func(name string) error {
		if _, ok := m[name]; !ok {
			return fmt.Errorf("%s needs %q", kind, name)
		}
		return nil
	}
	switch kind {
	case "compare":
		for _, n := range []string{"op", "value"} {
			if err := need(n); err != nil {
				return nil, err
			}
		}
		if err := json.Unmarshal(m["op"], &c.op); err != nil {
			return nil, fmt.Errorf("op: a string")
		}
		if !contains([]string{"eq", "ne", "lt", "le", "gt", "ge", "in"}, c.op) {
			return nil, fmt.Errorf("op %q: want eq, ne, lt, le, gt, ge or in", c.op)
		}
		if err := bdpDecodeNumbers(m["value"], &c.value); err != nil {
			return nil, fmt.Errorf("value: %v", err)
		}
		if c.op == "in" {
			arr, ok := c.value.([]any)
			if !ok {
				return nil, fmt.Errorf("op in: value is an array")
			}
			c.values = arr
		}
	case "matches":
		for _, n := range []string{"pattern", "using"} {
			if err := need(n); err != nil {
				return nil, err
			}
		}
		if json.Unmarshal(m["pattern"], &c.pattern) != nil || json.Unmarshal(m["using"], &c.using) != nil {
			return nil, fmt.Errorf("pattern and using are strings")
		}
		switch c.using {
		case "substring":
		case "glob":
			if _, err := path.Match(c.pattern, ""); err != nil {
				return nil, fmt.Errorf("pattern %q is not a glob: %v", c.pattern, err)
			}
		case "regex":
			re, err := regexp.Compile(c.pattern)
			if err != nil {
				return nil, fmt.Errorf("pattern %q is not a regex: %v", c.pattern, err)
			}
			c.re = re
		default:
			return nil, fmt.Errorf("using %q: want substring, glob or regex", c.using)
		}
	case "contains", "excludes":
		if err := need("value"); err != nil {
			return nil, err
		}
		if err := bdpDecodeNumbers(m["value"], &c.value); err != nil {
			return nil, fmt.Errorf("value: %v", err)
		}
	case "contains-any":
		if err := need("values"); err != nil {
			return nil, err
		}
		if err := bdpDecodeNumbers(m["values"], &c.values); err != nil || c.values == nil {
			return nil, fmt.Errorf("values: a JSON array")
		}
	case "is-type":
		if err := need("type"); err != nil {
			return nil, err
		}
		var tr map[string]json.RawMessage
		if err := json.Unmarshal(m["type"], &tr); err != nil || tr == nil {
			return nil, fmt.Errorf("type: a TypeRef, {authority?, type}")
		}
		for name := range tr {
			if name != "type" && name != "authority" {
				return nil, fmt.Errorf("type: a TypeRef takes no member %q", name)
			}
		}
		if err := json.Unmarshal(tr["type"], &c.typ); err != nil || c.typ == "" {
			return nil, fmt.Errorf("type.type: a type path")
		}
		if a, ok := tr["authority"]; ok && string(bytes.TrimSpace(a)) != "null" {
			c.typAuth = true
		}
		match := "is-a"
		if raw, ok := m["match"]; ok {
			if err := json.Unmarshal(raw, &match); err != nil || (match != "is-a" && match != "exact") {
				return nil, fmt.Errorf("match: want is-a or exact")
			}
		}
		c.exact = match == "exact"
	case "not":
		if err := need("condition"); err != nil {
			return nil, err
		}
		inner, err := bdpParseCondition(m["condition"])
		if err != nil {
			return nil, fmt.Errorf("not: %v", err)
		}
		c.negated = inner
	}
	return c, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// match reports whether rep, a representation as a generic JSON value,
// satisfies every condition. A nil rep is an absent resource: every member
// is absent, so only `missing` (and a `not` over a no-match) matches.
func (f bdpFilter) match(rep map[string]any, supertypes func(string) []string) bool {
	for _, c := range f {
		if !c.match(rep, supertypes) {
			return false
		}
	}
	return true
}

// bdpLookup resolves a field path; ok is false when any segment is absent.
func bdpLookup(rep map[string]any, field []string) (any, bool) {
	var cur any = rep
	for _, seg := range field {
		switch node := cur.(type) {
		case map[string]any:
			v, ok := node[seg]
			if !ok {
				return nil, false
			}
			cur = v
		case []any:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(node) {
				return nil, false
			}
			cur = node[i]
		default:
			return nil, false
		}
	}
	return cur, true
}

func (c *bdpCondition) match(rep map[string]any, supertypes func(string) []string) bool {
	switch c.kind {
	case "not":
		return !c.negated.match(rep, supertypes)
	case "is-type":
		if rep == nil || c.typAuth {
			// This scope's types carry no authority, so a TypeRef that names
			// one names a type no resource here has.
			return false
		}
		typ, _ := rep["type"].(string)
		if typ == "" {
			return false
		}
		if c.exact {
			return typ == c.typ
		}
		// is-a follows the type's `refines` chain, never a path prefix.
		if typ == c.typ {
			return true
		}
		return contains(supertypes(typ), c.typ)
	}
	v, present := bdpLookup(rep, c.field)
	if c.kind == "missing" {
		return !present
	}
	if !present {
		return false
	}
	switch c.kind {
	case "has":
		return true
	case "compare":
		switch c.op {
		case "eq":
			return bdpValueEqual(v, c.value)
		case "ne":
			return !bdpValueEqual(v, c.value)
		case "in":
			for _, x := range c.values {
				if bdpValueEqual(v, x) {
					return true
				}
			}
			return false
		}
		cmp, ok := bdpOrder(v, c.value)
		if !ok {
			return false
		}
		switch c.op {
		case "lt":
			return cmp < 0
		case "le":
			return cmp <= 0
		case "gt":
			return cmp > 0
		case "ge":
			return cmp >= 0
		}
	case "matches":
		s, ok := v.(string)
		if !ok {
			return false
		}
		switch c.using {
		case "substring":
			return strings.Contains(s, c.pattern)
		case "glob":
			ok, _ := path.Match(c.pattern, s)
			return ok
		case "regex":
			return c.re.MatchString(s)
		}
	case "contains", "excludes":
		arr, ok := v.([]any)
		if !ok {
			return false
		}
		found := false
		for _, x := range arr {
			if bdpValueEqual(x, c.value) {
				found = true
				break
			}
		}
		return found == (c.kind == "contains")
	case "contains-any":
		arr, ok := v.([]any)
		if !ok {
			return false
		}
		for _, x := range arr {
			for _, want := range c.values {
				if bdpValueEqual(x, want) {
					return true
				}
			}
		}
		return false
	}
	return false
}

// bdpOrder compares two values of the SAME JSON type under Core's order
// (core.lumen#listCondition): numbers numerically, strings by code point,
// false before true. ok is false across types, and for structured values.
func bdpOrder(a, b any) (int, bool) {
	switch x := a.(type) {
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return 0, false
		}
		fx, e1 := strconv.ParseFloat(string(x), 64)
		fy, e2 := strconv.ParseFloat(string(y), 64)
		if e1 != nil || e2 != nil {
			return 0, false
		}
		switch {
		case fx < fy:
			return -1, true
		case fx > fy:
			return 1, true
		}
		return 0, true
	case string:
		y, ok := b.(string)
		if !ok {
			return 0, false
		}
		return strings.Compare(x, y), true
	case bool:
		y, ok := b.(bool)
		if !ok {
			return 0, false
		}
		switch {
		case x == y:
			return 0, true
		case !x:
			return -1, true
		}
		return 1, true
	}
	return 0, false
}

// bdpPushdown narrows req by the conditions the query layer can evaluate:
// an `eq` on the body's assignee or priority, on the resource's id, and an
// exact `is-type` of one of bd's built-in issue types. It never widens, and
// the caller still evaluates the whole filter over what comes back. all
// reports whether every condition was pushed down.
//
// The status is never pushed down: a ListRequest.Status also re-applies the
// pinned-flag predicate AllFlag lifts (issueops.ListRequest), so it would
// narrow past the conditions it stands for.
func bdpPushdown(f bdpFilter, req *issueops.ListRequest) (all bool) {
	all = true
	for _, c := range f {
		pushed := false
		switch {
		case c.kind == "compare" && c.op == "eq" && len(c.field) == 2 && c.field[0] == "body":
			switch c.field[1] {
			case "assignee":
				if s, ok := c.value.(string); ok && s != "" && req.Assignee == "" {
					req.Assignee, pushed = s, true
				}
			case "priority":
				if n, ok := c.value.(json.Number); ok && req.Priority == nil {
					if p, err := strconv.Atoi(string(n)); err == nil {
						req.Priority, pushed = &p, true
					}
				}
			}
		case c.kind == "compare" && c.op == "eq" && len(c.field) == 2 && c.field[0] == "id" && c.field[1] == "id":
			if s, ok := c.value.(string); ok && s != "" && !strings.Contains(s, ",") && req.IDFilter == "" {
				req.IDFilter, pushed = s, true
			}
		case c.kind == "is-type" && c.exact && !c.typAuth:
			if it, err := bdpIssueTypeFromPath(c.typ); err == nil && it.IsBuiltIn() && req.IssueType == "" {
				req.IssueType, pushed = string(it), true
			}
		}
		all = all && pushed
	}
	return all
}
