package bdproute

import (
	"fmt"
	"sort"
	"strings"
)

// The commands that are not about issues (gastownhall/bdp#810): key-value
// data, memories, comments, labels. Each stands for one operation. bd sends
// the operation where the service reflects it, and otherwise the one
// primitive the operation is a thin face of.

// The resource types those commands store.
const (
	TypeKvEntry = "stdlib/KvEntry"
	TypeComment = "stdlib/Comment"
	TypeLabel   = "stdlib/Label"
	TypeMemory  = "memory/Memory"
)

// kvRoot and labelRoot are the id roots the key-value entries and the
// labels live under, so neither can collide with another resource.
const (
	kvRoot    = "kv/"
	labelRoot = "labels/"
)

// authorityMemorySuffix ends the memory package's authority id, as reflect
// reports it.
const authorityMemorySuffix = "/memory/memory.lumen"

// checkPathID refuses an id the wire cannot carry as path segments.
func checkPathID(what, id string) error {
	if id == "" {
		return fmt.Errorf("%s is empty", what)
	}
	if strings.HasPrefix(id, "/") || strings.HasSuffix(id, "/") {
		return fmt.Errorf("%s %q has a leading or trailing \"/\"", what, id)
	}
	if strings.ContainsAny(id, "?#") {
		return fmt.Errorf("%s %q has a \"?\" or a \"#\", which a resource id cannot hold", what, id)
	}
	for _, seg := range strings.Split(id, "/") {
		switch seg {
		case "":
			return fmt.Errorf("%s %q has an empty segment", what, id)
		case ".", "..":
			return fmt.Errorf("%s %q has a %q segment", what, id, seg)
		case "-":
			return fmt.Errorf("%s %q has a bare \"-\" segment, which BDP reserves", what, id)
		}
	}
	return nil
}

// KVID is the id of the key-value entry for key.
func KVID(key string) (string, error) {
	if err := checkPathID("the key", key); err != nil {
		return "", err
	}
	return kvRoot + key, nil
}

// KVKey is the key of the key-value entry at id, and whether id is one.
func KVKey(id string) (string, bool) {
	if !strings.HasPrefix(id, kvRoot) || len(id) == len(kvRoot) {
		return "", false
	}
	return id[len(kvRoot):], true
}

// labelSegment spells a label's target id or its name as ONE id segment:
// "%" and "/" are percent-encoded, with the characters an id cannot hold,
// and so is a value that is a segment BDP or a path reserves. A target id
// may itself hold "/", so both halves are spelled this way: the target a/b
// with the name c, and the target a with the name b/c, are two ids.
func labelSegment(value string) string {
	switch value {
	case "-":
		return "%2D"
	case ".":
		return "%2E"
	case "..":
		return "%2E%2E"
	}
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		switch c := value[i]; c {
		case '%', '/', '?', '#':
			fmt.Fprintf(&b, "%%%02X", c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// LabelID is the id of the label name on target: exactly three segments,
// "labels", the target and the name. It is made from the label's key, so
// the same label is the same id everywhere: adding it twice is one
// resource, and removing it needs no lookup.
func LabelID(target, name string) (string, error) {
	if err := checkPathID("the id", target); err != nil {
		return "", err
	}
	if name == "" {
		return "", fmt.Errorf("the label is empty")
	}
	return labelRoot + labelSegment(target) + "/" + labelSegment(name), nil
}

// AnnotationFilter is "the annotations of type typ", on target when target
// is not empty: the type test, spelled as the service advertises it, and
// an equality test on the annotation's target.
func AnnotationFilter(pr Profile, typ, target string) ([]Condition, error) {
	tc, err := typeCondition(pr, typ)
	if err != nil {
		return nil, &NeedsError{"listing " + typ + " resources", "list.conditions.is-type"}
	}
	where := []Condition{tc}
	if target == "" {
		return where, nil
	}
	if !pr.Advertises("list.conditions.compare") {
		return nil, &NeedsError{"listing the " + typ + " resources of one target", "list.conditions.compare"}
	}
	return append(where, Condition{"kind": "compare", "field": []string{"body", "target", "id"}, "op": "eq", "value": target}), nil
}

// AnnotationQuery is AnnotationFilter for every resource of type typ,
// spelled as the where of a standard library operation that takes a query
// (count): the same conditions, each a node of one conjunction.
func AnnotationQuery(pr Profile, typ string) (Node, error) {
	where, err := AnnotationFilter(pr, typ, "")
	if err != nil {
		return nil, err
	}
	of := make([]Node, 0, len(where))
	for _, c := range where {
		of = append(of, queryCond(c))
	}
	return Node{"kind": "all", "of": of}, nil
}

// KVPrefixCondition is the list condition for the key-value entries whose
// key starts with prefix: a glob on the resource's id, which is the key
// under kv/. Core gives a glob no escape, so a prefix holding one of its
// metacharacters has no such condition, and ok is false.
func KVPrefixCondition(prefix string) (c Condition, ok bool) {
	if strings.ContainsAny(prefix, `*?[]\`) {
		return nil, false
	}
	return Condition{"kind": "matches", "field": []string{"id", "id"}, "pattern": kvRoot + prefix + "*", "using": "glob"}, true
}

// Carrier is how one of these commands is sent: Operation is the
// reflected operation to call, or "" when the command goes as Primitive.
type Carrier struct {
	Operation string
	Primitive string
}

// operationSpellings are the names an operation of a family may be
// reflected under: its path ("kv/get") and its declared name ("kvGet").
func operationSpellings(op string) []string {
	i := strings.Index(op, "/")
	if i < 0 || i == len(op)-1 {
		return []string{op}
	}
	return []string{op, op[:i] + strings.ToUpper(op[i+1:i+2]) + op[i+2:]}
}

// reflected returns the name the service reflects the operation of pkg
// under, or "".
func (pr Profile) reflected(pkg, op string) string {
	set := pr.Stdlib
	if pkg == "memory" {
		set = pr.Memory
	}
	for _, name := range operationSpellings(op) {
		i := sort.SearchStrings(set, name)
		if i < len(set) && set[i] == name {
			return name
		}
	}
	return ""
}

// PickCarrier picks how a command that stands for the operation op of the
// package pkg ("stdlib" or "memory") is sent: primitive when the service
// offers it, else the operation when the service reflects it (Donna,
// 2026-12-10, gastownhall/bdp#810 decision 1: "primitive if flags allow,
// operation if not"). A caller passes primitive only when that one
// request answers the command line by itself, and "" when it does not.
// The refusal is the sentence bd prints when it can send neither.
func PickCarrier(pr Profile, pkg, op, primitive string) (Carrier, string) {
	if primitive != "" && pr.Offers(primitive) {
		return Carrier{Primitive: primitive}, ""
	}
	if name := pr.reflected(pkg, op); name != "" && pr.Offers("call") {
		return Carrier{Operation: pkg + "/" + name}, ""
	}
	if primitive == "" {
		return Carrier{}, fmt.Sprintf("it needs the operation %s/%s, which this service does not offer", pkg, op)
	}
	return Carrier{}, fmt.Sprintf("it needs the operation %s/%s or the primitive %s, and this service offers neither", pkg, op, primitive)
}
