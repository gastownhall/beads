package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// The read selector (core.lumen#selector; bdp-cli.md §5): include and omit
// keep or drop subtrees of a representation, named by JSON Pointer, and
// expand inlines a named reference. `id` and `type` are never dropped.

// bdpSelection is a selector as bd sends it, the complete `select` form.
type bdpSelection struct {
	Include []string `json:"include,omitempty"`
	Omit    []string `json:"omit,omitempty"`
	Expand  []string `json:"expand,omitempty"`
}

// bdpSelector builds the selector from --select and the --include, --omit
// and --expand flags, the flags adding to whatever --select names. It is nil
// when none is given.
func bdpSelector(selectJSON string, include, omit, expand []string) (*bdpSelection, error) {
	var sel bdpSelection
	if strings.TrimSpace(selectJSON) != "" {
		dec := json.NewDecoder(strings.NewReader(selectJSON))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&sel); err != nil {
			return nil, fmt.Errorf("--select: want a selector, {\"include\":[...],\"omit\":[...],\"expand\":[...]}: %v", err)
		}
	}
	sel.Include = append(sel.Include, include...)
	sel.Omit = append(sel.Omit, omit...)
	sel.Expand = append(sel.Expand, expand...)
	for _, p := range append(append([]string{}, sel.Include...), sel.Omit...) {
		if _, err := bdpPointer(p); err != nil {
			return nil, err
		}
	}
	for _, e := range sel.Expand {
		if e == "" {
			return nil, fmt.Errorf("--expand: want a reference name")
		}
	}
	if len(sel.Include)+len(sel.Omit)+len(sel.Expand) == 0 {
		return nil, nil
	}
	return &sel, nil
}

// bdpPointer splits a JSON Pointer (RFC 6901) into its unescaped tokens. The
// pointer must name a subtree: "" (the whole document) is refused, as it
// would keep or drop everything.
func bdpPointer(p string) ([]string, error) {
	if !strings.HasPrefix(p, "/") {
		return nil, fmt.Errorf("JSON Pointer %q: want one that starts with \"/\", such as /body/title", p)
	}
	toks := strings.Split(p[1:], "/")
	for i, t := range toks {
		toks[i] = strings.ReplaceAll(strings.ReplaceAll(t, "~1", "/"), "~0", "~")
	}
	return toks, nil
}

// projectPage applies the selector's include and omit to each item of a
// page, for a service that advertises no selector of its own (bdp-cli.md §5:
// the same view, projected by the client). The page's other members are
// kept as they are.
func (s *bdpSelection) projectPage(raw json.RawMessage) (json.RawMessage, error) {
	var page map[string]json.RawMessage
	if err := json.Unmarshal(raw, &page); err != nil {
		return nil, err
	}
	var items []map[string]any
	if err := json.Unmarshal(page["items"], &items); err != nil {
		return nil, fmt.Errorf("items: %v", err)
	}
	for i, it := range items {
		items[i] = s.project(it)
	}
	b, err := json.Marshal(items)
	if err != nil {
		return nil, err
	}
	page["items"] = b
	return json.Marshal(page)
}

// projectOne applies the selector's include and omit to one representation,
// for a service that advertises no selector on get. Numbers keep their
// spelling.
func (s *bdpSelection) projectOne(raw json.RawMessage) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var rep map[string]any
	if err := dec.Decode(&rep); err != nil {
		return nil, err
	}
	return json.Marshal(s.project(rep))
}

// project is one representation with the selector's include and omit
// applied, in that order. A pointer that names nothing is skipped. A
// pointer that runs through an array keeps or drops the whole array.
func (s *bdpSelection) project(rep map[string]any) map[string]any {
	out := rep
	if len(s.Include) > 0 {
		out = map[string]any{}
		for _, k := range []string{"id", "type"} {
			if v, ok := rep[k]; ok {
				out[k] = v
			}
		}
		for _, p := range s.Include {
			toks, _ := bdpPointer(p)
			bdpCopyPath(rep, out, toks)
		}
	}
	for _, p := range s.Omit {
		toks, _ := bdpPointer(p)
		if len(toks) == 1 && (toks[0] == "id" || toks[0] == "type") {
			continue
		}
		bdpDeletePath(out, toks)
	}
	return out
}

// bdpCopyPath copies the value at toks in src into dst, creating the objects
// on the way. Reaching an array copies the whole array.
func bdpCopyPath(src, dst map[string]any, toks []string) {
	v, ok := src[toks[0]]
	if !ok {
		return
	}
	if len(toks) == 1 {
		dst[toks[0]] = v
		return
	}
	child, isObj := v.(map[string]any)
	if !isObj {
		dst[toks[0]] = v
		return
	}
	next, ok := dst[toks[0]].(map[string]any)
	if !ok {
		next = map[string]any{}
		dst[toks[0]] = next
	}
	bdpCopyPath(child, next, toks[1:])
}

// bdpDeletePath removes the value at toks. An array index removes that
// element.
func bdpDeletePath(v any, toks []string) {
	switch node := v.(type) {
	case map[string]any:
		if len(toks) == 1 {
			delete(node, toks[0])
			return
		}
		if child, ok := node[toks[0]]; ok {
			if arr, isArr := child.([]any); isArr && len(toks) == 2 {
				if i, err := strconv.Atoi(toks[1]); err == nil && i >= 0 && i < len(arr) {
					node[toks[0]] = append(arr[:i:i], arr[i+1:]...)
				}
				return
			}
			bdpDeletePath(child, toks[1:])
		}
	case []any:
		// An element of an array nested in an array stays: removing it
		// would need the enclosing array, which the object case handles.
		if len(toks) < 2 {
			return
		}
		if i, err := strconv.Atoi(toks[0]); err == nil && i >= 0 && i < len(node) {
			bdpDeletePath(node[i], toks[1:])
		}
	}
}
