package bdpcatalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// A Schemas is a set of JSON Schema bundles, each a document whose types sit
// under `$defs`, as bdp generates them (specs/generated/schema/*.schema.json).
// A `$ref` is either local to its bundle (`#/$defs/Name`) or names another
// bundle by file (`core.schema.json#/$defs/Name`).
//
// The validator implements the keywords those bundles use, and no others:
// type, enum, const, properties, required, additionalProperties, items,
// uniqueItems, minLength, maxLength, minimum, maximum, pattern, oneOf, anyOf,
// allOf, not and $ref, and `format` for the three formats they name (uri,
// date-time, duration). It must assert `uri`: Core's Scope is a oneOf whose
// BdpScope arm (a URI) and `"uri"` arm would both match the literal
// otherwise. `discriminator`, `propertyName`, `default` and the annotations
// are not assertions here. A keyword outside both lists
// fails the bundle's load (checkKeywords), so a regenerated bundle that starts
// using one is noticed rather than silently not enforced.
type Schemas struct {
	bundles map[string]map[string]any // bundle file name -> its $defs
	// patterns caches compiled `pattern` regexps.
	patterns map[string]*regexp.Regexp
}

// node is one schema, with the bundle its local $refs resolve in.
type node struct {
	bundle string
	schema any
}

var assertionKeywords = map[string]bool{
	"type": true, "enum": true, "const": true, "properties": true, "required": true,
	"additionalProperties": true, "items": true, "uniqueItems": true, "minLength": true,
	"maxLength": true, "minimum": true, "maximum": true, "pattern": true, "oneOf": true,
	"anyOf": true, "allOf": true, "not": true, "$ref": true, "format": true,
}

var annotationKeywords = map[string]bool{
	"description": true, "discriminator": true, "propertyName": true,
	"default": true, "$schema": true, "$id": true, "$defs": true, "$comment": true,
	"title": true, "examples": true,
}

func newSchemas() *Schemas {
	return &Schemas{bundles: map[string]map[string]any{}, patterns: map[string]*regexp.Regexp{}}
}

// addBundle reads one bundle document.
func (s *Schemas) addBundle(name string, doc []byte) error {
	var d struct {
		Defs map[string]any `json:"$defs"`
	}
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	if err := dec.Decode(&d); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if d.Defs == nil {
		return fmt.Errorf("%s: no $defs", name)
	}
	for def, sch := range d.Defs {
		if err := s.checkKeywords(sch); err != nil {
			return fmt.Errorf("%s#/$defs/%s: %w", name, def, err)
		}
	}
	s.bundles[name] = d.Defs
	return nil
}

func (s *Schemas) checkKeywords(sch any) error {
	m, ok := sch.(map[string]any)
	if !ok {
		if _, isBool := sch.(bool); isBool {
			return nil
		}
		return fmt.Errorf("a schema is an object or a boolean, not %T", sch)
	}
	for k, v := range m {
		switch {
		case annotationKeywords[k]:
		case k == "properties":
			props, ok := v.(map[string]any)
			if !ok {
				return fmt.Errorf("properties is not an object")
			}
			for name, p := range props {
				if err := s.checkKeywords(p); err != nil {
					return fmt.Errorf("properties.%s: %w", name, err)
				}
			}
		case k == "items" || k == "additionalProperties" || k == "not":
			if err := s.checkKeywords(v); err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
		case k == "oneOf" || k == "anyOf" || k == "allOf":
			arms, ok := v.([]any)
			if !ok {
				return fmt.Errorf("%s is not an array", k)
			}
			for i, a := range arms {
				if err := s.checkKeywords(a); err != nil {
					return fmt.Errorf("%s[%d]: %w", k, i, err)
				}
			}
		case k == "pattern":
			p, _ := v.(string)
			re, err := regexp.Compile(p)
			if err != nil {
				return fmt.Errorf("pattern %q: %w", p, err)
			}
			s.patterns[p] = re
		case assertionKeywords[k]:
		default:
			return fmt.Errorf("keyword %q is not implemented by bd's validator", k)
		}
	}
	return nil
}

// def resolves bundle#/$defs/name.
func (s *Schemas) def(bundle, name string) (node, bool) {
	defs, ok := s.bundles[bundle]
	if !ok {
		return node{}, false
	}
	sch, ok := defs[name]
	return node{bundle: bundle, schema: sch}, ok
}

// has reports whether bundle declares name.
func (s *Schemas) has(bundle, name string) bool {
	_, ok := s.def(bundle, name)
	return ok
}

func (s *Schemas) resolve(from string, ref string) (node, error) {
	bundle, frag, _ := strings.Cut(ref, "#")
	if bundle == "" {
		bundle = from
	}
	name, ok := strings.CutPrefix(frag, "/$defs/")
	if !ok {
		return node{}, fmt.Errorf("unsupported $ref %q", ref)
	}
	n, ok := s.def(bundle, name)
	if !ok {
		return node{}, fmt.Errorf("unresolved $ref %q", ref)
	}
	return n, nil
}

// A ValidationError names where a value breaks its schema: a JSON Pointer into
// the value, and what is wrong there.
type ValidationError struct {
	Pointer string
	Reason  string
}

func (e *ValidationError) Error() string {
	if e.Pointer == "" {
		return e.Reason
	}
	return e.Pointer + ": " + e.Reason
}

// decodeValue decodes JSON keeping numbers exact.
func decodeValue(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("trailing data after the JSON value")
	}
	return v, nil
}

const maxRefDepth = 64

func (s *Schemas) validate(n node, v any, ptr string, depth int) *ValidationError {
	if depth > maxRefDepth {
		return &ValidationError{ptr, "the schema nests too deeply"}
	}
	switch sch := n.schema.(type) {
	case bool:
		if !sch {
			return &ValidationError{ptr, "no value is allowed here"}
		}
		return nil
	case map[string]any:
		return s.validateObject(n.bundle, sch, v, ptr, depth)
	}
	return &ValidationError{ptr, "malformed schema"}
}

func (s *Schemas) validateObject(bundle string, sch map[string]any, v any, ptr string, depth int) *ValidationError {
	if ref, ok := sch["$ref"].(string); ok {
		target, err := s.resolve(bundle, ref)
		if err != nil {
			return &ValidationError{ptr, err.Error()}
		}
		if e := s.validate(target, v, ptr, depth+1); e != nil {
			return e
		}
	}
	if t, ok := sch["type"]; ok {
		if e := checkType(t, v, ptr); e != nil {
			return e
		}
	}
	if c, ok := sch["const"]; ok && !jsonEqual(c, v) {
		return &ValidationError{ptr, "must be " + compactJSON(c)}
	}
	if enum, ok := sch["enum"].([]any); ok {
		found := false
		for _, e := range enum {
			if jsonEqual(e, v) {
				found = true
				break
			}
		}
		if !found {
			var opts []string
			for _, e := range enum {
				opts = append(opts, compactJSON(e))
			}
			return &ValidationError{ptr, "must be one of " + strings.Join(opts, ", ")}
		}
	}
	switch val := v.(type) {
	case string:
		if e := s.checkString(sch, val, ptr); e != nil {
			return e
		}
	case json.Number:
		if e := checkNumber(sch, val, ptr); e != nil {
			return e
		}
	case []any:
		if e := s.checkArray(bundle, sch, val, ptr, depth); e != nil {
			return e
		}
	case map[string]any:
		if e := s.checkMembers(bundle, sch, val, ptr, depth); e != nil {
			return e
		}
	}
	if arms, ok := sch["allOf"].([]any); ok {
		for _, a := range arms {
			if e := s.validate(node{bundle, a}, v, ptr, depth+1); e != nil {
				return e
			}
		}
	}
	if arms, ok := sch["anyOf"].([]any); ok {
		var first *ValidationError
		matched := false
		for _, a := range arms {
			e := s.validate(node{bundle, a}, v, ptr, depth+1)
			if e == nil {
				matched = true
				break
			}
			if first == nil {
				first = e
			}
		}
		if !matched {
			return armsError(ptr, first, len(arms))
		}
	}
	if arms, ok := sch["oneOf"].([]any); ok {
		var first *ValidationError
		matches := 0
		for _, a := range arms {
			e := s.validate(node{bundle, a}, v, ptr, depth+1)
			if e == nil {
				matches++
			} else if first == nil {
				first = e
			}
		}
		switch {
		case matches == 0:
			return armsError(ptr, first, len(arms))
		case matches > 1:
			return &ValidationError{ptr, "matches more than one of its alternatives"}
		}
	}
	if not, ok := sch["not"]; ok {
		if s.validate(node{bundle, not}, v, ptr, depth+1) == nil {
			return &ValidationError{ptr, "matches a shape that is excluded here"}
		}
	}
	return nil
}

// armsError reports a value that matches none of a union's arms. With one arm
// the arm's own error says more; with several it is the first arm's.
func armsError(ptr string, first *ValidationError, arms int) *ValidationError {
	if arms == 1 && first != nil {
		return first
	}
	if first != nil {
		return &ValidationError{ptr, "matches none of its " + strconv.Itoa(arms) + " alternatives (the first: " + first.Error() + ")"}
	}
	return &ValidationError{ptr, "matches none of its alternatives"}
}

func checkType(t any, v any, ptr string) *ValidationError {
	var names []string
	switch tt := t.(type) {
	case string:
		names = []string{tt}
	case []any:
		for _, x := range tt {
			if s, ok := x.(string); ok {
				names = append(names, s)
			}
		}
	}
	for _, name := range names {
		if typeMatches(name, v) {
			return nil
		}
	}
	return &ValidationError{ptr, "must be " + strings.Join(names, " or ") + ", not " + jsonKind(v)}
}

func typeMatches(name string, v any) bool {
	switch name {
	case "null":
		return v == nil
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "number":
		_, ok := v.(json.Number)
		return ok
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		if _, err := n.Int64(); err == nil {
			return true
		}
		f, err := n.Float64()
		return err == nil && f == math.Trunc(f) && !math.IsInf(f, 0)
	case "array":
		_, ok := v.([]any)
		return ok
	case "object":
		_, ok := v.(map[string]any)
		return ok
	}
	return false
}

func jsonKind(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "a boolean"
	case string:
		return "a string"
	case json.Number:
		return "a number"
	case []any:
		return "an array"
	case map[string]any:
		return "an object"
	}
	return fmt.Sprintf("%T", v)
}

func (s *Schemas) checkString(sch map[string]any, v string, ptr string) *ValidationError {
	n := len([]rune(v))
	if min, ok := intKeyword(sch, "minLength"); ok && n < min {
		return &ValidationError{ptr, fmt.Sprintf("must be at least %d characters", min)}
	}
	if max, ok := intKeyword(sch, "maxLength"); ok && n > max {
		return &ValidationError{ptr, fmt.Sprintf("must be at most %d characters", max)}
	}
	if f, ok := sch["format"].(string); ok && !formatMatches(f, v) {
		return &ValidationError{ptr, "is not a valid " + f}
	}
	if p, ok := sch["pattern"].(string); ok {
		re := s.patterns[p]
		if re == nil {
			var err error
			if re, err = regexp.Compile(p); err != nil {
				return &ValidationError{ptr, "malformed pattern in the schema"}
			}
		}
		if !re.MatchString(v) {
			return &ValidationError{ptr, "must match " + p}
		}
	}
	return nil
}

// isoDuration is ISO 8601's duration (PnYnMnDTnHnMnS, or PnW).
var isoDuration = regexp.MustCompile(`^P(?:\d+W|(?:\d+Y)?(?:\d+M)?(?:\d+D)?(?:T(?:\d+H)?(?:\d+M)?(?:\d+(?:\.\d+)?S)?)?)$`)

// formatMatches asserts the formats the bundles name; any other is an
// annotation.
func formatMatches(format, v string) bool {
	switch format {
	case "uri":
		u, err := url.Parse(v)
		return err == nil && u.IsAbs()
	case "date-time":
		_, err := time.Parse(time.RFC3339Nano, v)
		return err == nil
	case "duration":
		return isoDuration.MatchString(v) && v != "P" && !strings.HasSuffix(v, "T")
	}
	return true
}

func checkNumber(sch map[string]any, v json.Number, ptr string) *ValidationError {
	f, err := v.Float64()
	if err != nil {
		return &ValidationError{ptr, "is not a representable number"}
	}
	if min, ok := sch["minimum"].(json.Number); ok {
		if m, err := min.Float64(); err == nil && f < m {
			return &ValidationError{ptr, "must be at least " + min.String()}
		}
	}
	if max, ok := sch["maximum"].(json.Number); ok {
		if m, err := max.Float64(); err == nil && f > m {
			return &ValidationError{ptr, "must be at most " + max.String()}
		}
	}
	return nil
}

func (s *Schemas) checkArray(bundle string, sch map[string]any, v []any, ptr string, depth int) *ValidationError {
	if items, ok := sch["items"]; ok {
		for i, it := range v {
			if e := s.validate(node{bundle, items}, it, ptr+"/"+strconv.Itoa(i), depth+1); e != nil {
				return e
			}
		}
	}
	if u, _ := sch["uniqueItems"].(bool); u {
		for i := range v {
			for j := i + 1; j < len(v); j++ {
				if jsonEqual(v[i], v[j]) {
					return &ValidationError{ptr, fmt.Sprintf("items %d and %d are equal; they must be unique", i, j)}
				}
			}
		}
	}
	return nil
}

func (s *Schemas) checkMembers(bundle string, sch map[string]any, v map[string]any, ptr string, depth int) *ValidationError {
	props, _ := sch["properties"].(map[string]any)
	if req, ok := sch["required"].([]any); ok {
		for _, r := range req {
			name, _ := r.(string)
			if _, present := v[name]; !present {
				return &ValidationError{ptr, "member " + strconv.Quote(name) + " is required"}
			}
		}
	}
	names := make([]string, 0, len(v))
	for k := range v {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		child := escapePointer(ptr, k)
		if p, ok := props[k]; ok {
			if e := s.validate(node{bundle, p}, v[k], child, depth+1); e != nil {
				return e
			}
			continue
		}
		if ap, ok := sch["additionalProperties"]; ok {
			if b, isBool := ap.(bool); isBool && !b {
				return &ValidationError{ptr, "member " + strconv.Quote(k) + " is not allowed here"}
			}
			if e := s.validate(node{bundle, ap}, v[k], child, depth+1); e != nil {
				return e
			}
		}
	}
	return nil
}

func escapePointer(ptr, key string) string {
	key = strings.ReplaceAll(key, "~", "~0")
	key = strings.ReplaceAll(key, "/", "~1")
	return ptr + "/" + key
}

func intKeyword(sch map[string]any, k string) (int, bool) {
	n, ok := sch[k].(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	return int(i), err == nil
}

// jsonEqual compares two decoded JSON values, numbers by value.
func jsonEqual(a, b any) bool {
	switch av := a.(type) {
	case json.Number:
		bv, ok := b.(json.Number)
		if !ok {
			return false
		}
		af, e1 := av.Float64()
		bf, e2 := bv.Float64()
		return e1 == nil && e2 == nil && af == bf
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !jsonEqual(av[i], bv[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, x := range av {
			y, ok := bv[k]
			if !ok || !jsonEqual(x, y) {
				return false
			}
		}
		return true
	default:
		return a == b
	}
}

func compactJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// ParameterSchema returns a standalone schema for a bound argument. Collect
// just the reachable definitions, qualifying local references by bundle.
func (o *Operation) ParameterSchema(p *Parameter) string {
	defs := map[string]any{}
	var copySchema func(string, any) any
	copySchema = func(bundle string, v any) any {
		switch x := v.(type) {
		case []any:
			out := make([]any, len(x))
			for i, a := range x {
				out[i] = copySchema(bundle, a)
			}
			return out
		case map[string]any:
			out := map[string]any{}
			for k, a := range x {
				if ref, ok := a.(string); k == "$ref" && ok {
					target, err := o.schemas.resolve(bundle, ref)
					if err != nil {
						panic(err)
					}
					_, name, _ := strings.Cut(ref, "#/$defs/")
					key := target.bundle + "." + name
					if _, ok := defs[key]; !ok {
						defs[key] = nil
						defs[key] = copySchema(target.bundle, target.schema)
					}
					out[k] = "#/$defs/" + key
				} else {
					out[k] = copySchema(bundle, a)
				}
			}
			return out
		default:
			return v
		}
	}
	schema := copySchema(p.schema.bundle, p.schema.schema)
	if len(defs) > 0 {
		schema.(map[string]any)["$defs"] = defs
	}
	b, err := json.Marshal(schema)
	if err != nil {
		panic(err)
	}
	return string(b)
}
