package bdproute

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// This file is bd list's general filter: one test on one property, written
// FIELD OP VALUE. bd list --where takes it as typed. Most of bd list's
// other filter flags are shorthand for one such test with the field and
// the operator fixed (listTests), so a property needs no flag of its own
// to be filtered on.
//
// The spelling is bd's, read by bd. What goes to the service is always
// Core's JSON Filter, which every service takes.

// whereCompare maps the comparison operators --where takes to Core's.
var whereCompare = map[string]string{"=": "eq", "!=": "ne", "<": "lt", "<=": "le", ">": "gt", ">=": "ge", "in": "in"}

// whereSymbols is the operators written as symbols, longest first, so that
// "<=" is not read as "<".
var whereSymbols = []string{"<=", ">=", "!=", "=", "<", ">"}

// whereWords is the operators written as words between the field and the
// value, and whereLeading the ones written before the field.
var (
	whereWords   = map[string]bool{"in": true, "matches": true, "contains": true, "excludes": true}
	whereLeading = map[string]bool{"has": true, "missing": true}
)

// WhereUsage says how a test is written, for a message.
const WhereUsage = "want FIELD OP VALUE with OP one of = != < <= > >= in matches contains excludes, or \"has FIELD\", or \"missing FIELD\""

// fieldPath is the field a test names, as Core's path from the root of a
// resource. A bare name is a member of the body (priority, or a/b for a
// member of a member). A leading "/" starts at the root instead (/id,
// /type, /createdAt, /metadata/team). A segment that itself holds "/" or
// "~" is written as a JSON Pointer writes it, ~1 and ~0.
func fieldPath(name string) ([]string, error) {
	path := []string{"body"}
	if rest, rooted := strings.CutPrefix(name, "/"); rooted {
		path, name = nil, rest
	}
	if name == "" {
		return nil, fmt.Errorf("a test needs a field")
	}
	for _, segment := range strings.Split(name, "/") {
		if segment == "" {
			return nil, fmt.Errorf("field %q has an empty segment", name)
		}
		path = append(path, strings.NewReplacer("~1", "/", "~0", "~").Replace(segment))
	}
	return path, nil
}

// condition is one test as a Core condition.
func condition(field []string, op string, value any) (Condition, error) {
	switch {
	case whereLeading[op]:
		return Condition{"kind": op, "field": field}, nil
	case whereCompare[op] != "":
		if _, many := value.([]any); many != (op == "in") {
			return nil, fmt.Errorf("%s takes %s", op, map[bool]string{true: "a list of values", false: "one value"}[op == "in"])
		}
		return Condition{"kind": "compare", "field": field, "op": whereCompare[op], "value": value}, nil
	case op == "matches":
		pattern, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("matches takes text to look for")
		}
		return Condition{"kind": "matches", "field": field, "pattern": pattern, "using": "substring"}, nil
	case op == "contains" || op == "excludes":
		return Condition{"kind": op, "field": field, "value": value}, nil
	}
	return nil, fmt.Errorf("no operator %q", op)
}

// whereValue is the JSON value the text stands for. Core compares by a
// value's JSON type, so 1 and "1" differ. Text that reads as a number,
// true, false, null or a quoted string is that value; any other text is
// the string itself.
func whereValue(text string) any {
	text = strings.TrimSpace(text)
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return text
	}
	switch v.(type) {
	case json.Number, bool, nil, string:
		return v
	}
	return text
}

// whereList is the values of an "in": a JSON array, or values with commas
// between them.
func whereList(text string) ([]any, error) {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "[") {
		dec := json.NewDecoder(strings.NewReader(text))
		dec.UseNumber()
		var list []any
		if err := dec.Decode(&list); err != nil || dec.More() {
			return nil, fmt.Errorf("the list %q is not a JSON array", text)
		}
		return list, nil
	}
	var list []any
	for _, part := range strings.Split(text, ",") {
		if strings.TrimSpace(part) != "" {
			list = append(list, whereValue(part))
		}
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("in needs at least one value")
	}
	return list, nil
}

// ParseWhere reads one test, as bd list --where takes it.
func ParseWhere(text string) (Condition, error) {
	c, err := parseWhere(text)
	if err != nil {
		return nil, fmt.Errorf("--where %q: %v", text, err)
	}
	return c, nil
}

func parseWhere(text string) (Condition, error) {
	text = strings.TrimSpace(text)
	if word, rest, ok := strings.Cut(text, " "); ok && whereLeading[word] {
		field, err := fieldPath(strings.TrimSpace(rest))
		if err != nil {
			return nil, err
		}
		return condition(field, word, nil)
	}
	// The field runs to the first space or operator character.
	end := strings.IndexAny(text, " =<>!")
	if end <= 0 {
		return nil, fmt.Errorf("%s", WhereUsage)
	}
	field, err := fieldPath(text[:end])
	if err != nil {
		return nil, err
	}
	rest := strings.TrimSpace(text[end:])
	op, value := "", ""
	for _, symbol := range whereSymbols {
		if after, ok := strings.CutPrefix(rest, symbol); ok {
			op, value = symbol, after
			break
		}
	}
	if op == "" {
		word, after, _ := strings.Cut(rest, " ")
		if !whereWords[word] {
			return nil, fmt.Errorf("%s", WhereUsage)
		}
		op, value = word, after
	}
	if strings.TrimSpace(value) == "" {
		return nil, fmt.Errorf("%s needs a value", op)
	}
	if op == "in" {
		list, err := whereList(value)
		if err != nil {
			return nil, err
		}
		return condition(field, op, list)
	}
	return condition(field, op, whereValue(value))
}

// listTest is a bd list flag that is one test on one property: the field
// and operator are fixed, and the flag's text is the value.
type listTest struct {
	// field and op are as --where writes them.
	field string
	op    string
	// as says how the flag's text becomes the value: text, priority,
	// time, or molType. It is empty for a flag that takes no value, where
	// value, if set, is the value tested against.
	as    string
	value any
}

// listTests is bd list's shorthand flags. Each line reads as the --where
// it stands for: --priority-max 1 is --where 'priority<=1'.
var listTests = map[string]listTest{
	"assignee":     {field: "assignee", op: "=", as: "text"},
	"no-assignee":  {field: "assignee", op: "missing"},
	"priority":     {field: "priority", op: "=", as: "priority"},
	"priority-min": {field: "priority", op: ">=", as: "priority"},
	"priority-max": {field: "priority", op: "<=", as: "priority"},
	"external-ref": {field: "externalRef", op: "=", as: "text"},
	"mol-type":     {field: "molType", op: "=", as: "molType"},
	"pinned":       {field: "pinned", op: "=", value: true},
	"deferred":     {field: "deferUntil", op: "has"},

	"title":             {field: "title", op: "matches", as: "text"},
	"title-contains":    {field: "title", op: "matches", as: "text"},
	"desc-contains":     {field: "description", op: "matches", as: "text"},
	"notes-contains":    {field: "notes", op: "matches", as: "text"},
	"external-contains": {field: "externalRef", op: "matches", as: "text"},

	"created-after":  {field: "/createdAt", op: ">", as: "time"},
	"created-before": {field: "/createdAt", op: "<", as: "time"},
	"updated-after":  {field: "/provenance/committedAt", op: ">", as: "time"},
	"updated-before": {field: "/provenance/committedAt", op: "<", as: "time"},
	"closed-after":   {field: "closedAt", op: ">", as: "time"},
	"closed-before":  {field: "closedAt", op: "<", as: "time"},
	"due-after":      {field: "dueAt", op: ">", as: "time"},
	"due-before":     {field: "dueAt", op: "<", as: "time"},
	"defer-after":    {field: "deferUntil", op: ">", as: "time"},
	"defer-before":   {field: "deferUntil", op: "<", as: "time"},
}

// kind is the Core condition the test becomes, which is what a service
// has to advertise to take it.
func (t listTest) kind() string {
	if whereCompare[t.op] != "" {
		return "compare"
	}
	return t.op
}

// Spelling is the --where a shorthand flag stands for, with VALUE where
// the flag's text goes. It is empty for a flag that is not shorthand.
func Spelling(flag string) string {
	t, ok := listTests[flag]
	switch {
	case !ok:
		return ""
	case whereLeading[t.op]:
		return t.op + " " + t.field
	case t.as == "":
		raw, _ := json.Marshal(t.value)
		return t.field + t.op + string(raw)
	case whereWords[t.op]:
		return t.field + " " + t.op + " VALUE"
	}
	return t.field + t.op + "VALUE"
}

// shorthandFlags is the shorthand flags whose test is the given Core
// condition, sorted and space-separated, as the rule table takes them.
func shorthandFlags(kind string) string {
	var flags []string
	for flag, t := range listTests {
		if t.kind() == kind {
			flags = append(flags, flag)
		}
	}
	sort.Strings(flags)
	return strings.Join(flags, " ")
}

// lower is the condition for the flag's text.
func (t listTest) lower(flag, text string, now time.Time) (Condition, error) {
	field, err := fieldPath(t.field)
	if err != nil {
		return nil, err
	}
	value := t.value
	switch t.as {
	case "":
	case "molType":
		if !molTypes[text] {
			return nil, fmt.Errorf("--%s %q: want swarm, patrol or work", flag, text)
		}
		value = text
	default:
		if value, err = convert(flag, text, t.as, now); err != nil {
			return nil, err
		}
	}
	return condition(field, t.op, value)
}

// showsClosed reports whether a condition is a test on an issue's status
// or on when it closed. bd list shows open issues unless a test says
// otherwise, and a test on either of these says otherwise.
func showsClosed(c Condition) bool {
	field, _ := json.Marshal(c["field"])
	return bytes.Equal(field, []byte(`["body","status"]`)) || bytes.Equal(field, []byte(`["body","closedAt"]`))
}
