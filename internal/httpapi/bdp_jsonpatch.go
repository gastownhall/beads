package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// JSON Patch (RFC 6902) over a representation as a generic JSON value, for
// Core's `patch` (bdp_core.go). [EXPERIMENTAL]
//
// The patch applies to a copy; the caller then reads the result back as a
// representation and checks it against the access-mode contract, which is
// what Core asks (core.lumen#patch: "validate against the representation the
// patch would produce, never only the paths it mentions").

// bdpPatchOp is one operation of a JSON Patch document.
type bdpPatchOp struct {
	Op    string          `json:"op"`
	Path  *string         `json:"path"`
	From  *string         `json:"from,omitempty"`
	Value json.RawMessage `json:"value,omitempty"`
	// hasValue records whether `value` was present at all: `null` is a value.
	hasValue bool
}

// bdpTestFailed is a JSON Patch `test` that did not hold: Core's
// precondition-failed (core.lumen#patch).
type bdpTestFailed struct{ path string }

func (e *bdpTestFailed) Error() string { return "test at " + e.path + " did not hold" }

// bdpParsePatch reads a JSON Patch document. A malformed one is
// malformed-request.
func bdpParsePatch(raw []byte) ([]bdpPatchOp, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return nil, bdpFail("malformed-request", "the body is not a JSON Patch document, an array of operations (RFC 6902)")
	}
	ops := make([]bdpPatchOp, 0, len(items))
	for i, it := range items {
		var members map[string]json.RawMessage
		if err := json.Unmarshal(it, &members); err != nil || members == nil {
			return nil, bdpFail("malformed-request", "patch operation %d is not an object", i)
		}
		var op bdpPatchOp
		if err := json.Unmarshal(it, &op); err != nil {
			return nil, bdpFail("malformed-request", "patch operation %d: %v", i, err)
		}
		_, op.hasValue = members["value"]
		if op.Path == nil {
			return nil, bdpFail("malformed-request", "patch operation %d has no path", i)
		}
		switch op.Op {
		case "add", "replace", "test":
			if !op.hasValue {
				return nil, bdpFail("malformed-request", "patch operation %d (%s) has no value", i, op.Op)
			}
		case "remove":
		case "move", "copy":
			if op.From == nil {
				return nil, bdpFail("malformed-request", "patch operation %d (%s) has no from", i, op.Op)
			}
		default:
			return nil, bdpFail("malformed-request", "patch operation %d: op %q is not a JSON Patch operation", i, op.Op)
		}
		ops = append(ops, op)
	}
	return ops, nil
}

// bdpPointer splits a JSON Pointer (RFC 6901) into its unescaped tokens.
func bdpPointer(p string) ([]string, error) {
	if p == "" {
		return nil, nil
	}
	if !strings.HasPrefix(p, "/") {
		return nil, fmt.Errorf("%q is not a JSON Pointer", p)
	}
	parts := strings.Split(p[1:], "/")
	for i, part := range parts {
		parts[i] = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
	}
	return parts, nil
}

// bdpApplyPatch applies ops to doc in order and returns the result. doc is
// not modified. A failed `test` is *bdpTestFailed; any other failure is
// invalid-parameter.
func bdpApplyPatch(doc map[string]any, ops []bdpPatchOp) (map[string]any, error) {
	var cur any = bdpDeepCopy(doc)
	for i, op := range ops {
		path, err := bdpPointer(*op.Path)
		if err != nil {
			return nil, bdpFail("invalid-parameter", "patch operation %d: %v", i, err)
		}
		var value any
		if op.hasValue {
			if value, err = bdpDecodeAny(op.Value); err != nil {
				return nil, bdpFail("invalid-parameter", "patch operation %d: value: %v", i, err)
			}
		}
		switch op.Op {
		case "add":
			cur, err = bdpPatchAdd(cur, path, value)
		case "remove":
			cur, _, err = bdpPatchRemove(cur, path)
		case "replace":
			if cur, _, err = bdpPatchRemove(cur, path); err == nil {
				cur, err = bdpPatchAdd(cur, path, value)
			}
		case "move", "copy":
			var from []string
			if from, err = bdpPointer(*op.From); err != nil {
				break
			}
			var moved any
			if op.Op == "move" {
				if len(path) > len(from) && bdpTokensHavePrefix(path, from) {
					err = fmt.Errorf("move from %q into its own child %q", *op.From, *op.Path)
					break
				}
				cur, moved, err = bdpPatchRemove(cur, from)
			} else {
				var ok bool
				if moved, ok = bdpLookupTokens(cur, from); !ok {
					err = fmt.Errorf("from %q names no value", *op.From)
				}
				moved = bdpDeepCopy(moved)
			}
			if err == nil {
				cur, err = bdpPatchAdd(cur, path, moved)
			}
		case "test":
			got, ok := bdpLookupTokens(cur, path)
			if !ok || !bdpValueEqual(got, value) {
				return nil, &bdpTestFailed{path: *op.Path}
			}
		}
		if err != nil {
			return nil, bdpFail("invalid-parameter", "patch operation %d (%s %s): %v", i, op.Op, *op.Path, err)
		}
	}
	out, ok := cur.(map[string]any)
	if !ok {
		return nil, bdpFail("invalid-parameter", "the patch leaves a representation that is not an object")
	}
	return out, nil
}

func bdpTokensHavePrefix(path, prefix []string) bool {
	for i := range prefix {
		if path[i] != prefix[i] {
			return false
		}
	}
	return true
}

func bdpLookupTokens(doc any, path []string) (any, bool) {
	cur := doc
	for _, tok := range path {
		switch node := cur.(type) {
		case map[string]any:
			v, ok := node[tok]
			if !ok {
				return nil, false
			}
			cur = v
		case []any:
			i, err := strconv.Atoi(tok)
			if err != nil || i < 0 || i >= len(node) || (len(tok) > 1 && tok[0] == '0') {
				return nil, false
			}
			cur = node[i]
		default:
			return nil, false
		}
	}
	return cur, true
}

// bdpPatchAdd is RFC 6902's `add`: the parent must exist; an object member is
// set, an array index inserts (`-` appends).
func bdpPatchAdd(doc any, path []string, value any) (any, error) {
	if len(path) == 0 {
		return value, nil
	}
	parent, ok := bdpLookupTokens(doc, path[:len(path)-1])
	if !ok {
		return nil, fmt.Errorf("the parent of the target does not exist")
	}
	last := path[len(path)-1]
	switch node := parent.(type) {
	case map[string]any:
		node[last] = value
		return doc, nil
	case []any:
		i := len(node)
		if last != "-" {
			n, err := strconv.Atoi(last)
			if err != nil || n < 0 || n > len(node) {
				return nil, fmt.Errorf("index %q is out of range", last)
			}
			i = n
		}
		grown := append(node[:i:i], append([]any{value}, node[i:]...)...)
		return bdpSetAt(doc, path[:len(path)-1], grown), nil
	}
	return nil, fmt.Errorf("the parent of the target is not a container")
}

// bdpPatchRemove is RFC 6902's `remove`: the target must exist. It returns
// the removed value.
func bdpPatchRemove(doc any, path []string) (any, any, error) {
	if len(path) == 0 {
		return nil, nil, fmt.Errorf("the whole document cannot be removed")
	}
	parent, ok := bdpLookupTokens(doc, path[:len(path)-1])
	if !ok {
		return nil, nil, fmt.Errorf("the target does not exist")
	}
	last := path[len(path)-1]
	switch node := parent.(type) {
	case map[string]any:
		v, ok := node[last]
		if !ok {
			return nil, nil, fmt.Errorf("the target does not exist")
		}
		delete(node, last)
		return doc, v, nil
	case []any:
		n, err := strconv.Atoi(last)
		if err != nil || n < 0 || n >= len(node) {
			return nil, nil, fmt.Errorf("index %q is out of range", last)
		}
		v := node[n]
		shrunk := append(append([]any{}, node[:n]...), node[n+1:]...)
		return bdpSetAt(doc, path[:len(path)-1], shrunk), v, nil
	}
	return nil, nil, fmt.Errorf("the target does not exist")
}

// bdpSetAt replaces the value at path (which exists) with value.
func bdpSetAt(doc any, path []string, value any) any {
	if len(path) == 0 {
		return value
	}
	parent, _ := bdpLookupTokens(doc, path[:len(path)-1])
	last := path[len(path)-1]
	switch node := parent.(type) {
	case map[string]any:
		node[last] = value
	case []any:
		n, _ := strconv.Atoi(last)
		node[n] = value
	}
	return doc
}

// bdpDeepCopy copies a generic JSON value.
func bdpDeepCopy(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, w := range x {
			out[k] = bdpDeepCopy(w)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, w := range x {
			out[i] = bdpDeepCopy(w)
		}
		return out
	default:
		return v
	}
}

// bdpRawMembers re-reads a generic JSON object as raw members.
func bdpRawMembers(v any) (map[string]json.RawMessage, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(raw))
	err = dec.Decode(&out)
	return out, err
}
