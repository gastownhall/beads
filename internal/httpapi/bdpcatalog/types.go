package bdpcatalog

import (
	"fmt"
	"strings"
	"unicode"
)

// The source sidecar types each parameter with a Lumen type expression, not
// a schema: `bool`, `[ ref<Issue> ]`, `"all-children" | "any-children"`,
// `QueryExpr`. typeSchema lowers one to a JSON Schema over the catalog's
// bundles, the lowering bdp's schema generator applies to the same types:
//
//   - the primitives `bool`, `string`, `number` and `any` are inline;
//   - `[ T ]` is an array of T;
//   - a string literal is a `const`, and a union of literals an `enum`;
//   - `A | B` is `anyOf`;
//   - a named type is a `$ref` to the first bundle in bundleOrder that
//     declares it; a generic (`ref<T>`, `rep<T>`, `unpinned<T>`) is its
//     erased declaration, since its argument is checker-only.
//
// A name no bundle declares is an error: the catalog would name a type it
// cannot validate.

// bundleOrder is the search order for a named type: the design's own types
// first, then the packages it builds on, then Core.
var bundleOrder = []string{
	"asdesired.schema.json",
	"issue.schema.json",
	"stdlib.schema.json",
	"memory.schema.json",
	"ops.schema.json",
	"core.schema.json",
	"native.schema.json",
}

var primitiveSchemas = map[string]func() map[string]any{
	"bool":   func() map[string]any { return map[string]any{"type": "boolean"} },
	"string": func() map[string]any { return map[string]any{"type": "string"} },
	"number": func() map[string]any { return map[string]any{"type": "number"} },
	"any":    func() map[string]any { return map[string]any{} },
	"null":   func() map[string]any { return map[string]any{"type": "null"} },
}

// typeSchema lowers a Lumen type expression to a schema node.
func (s *Schemas) typeSchema(expr string) (node, error) {
	p := &typeParser{src: expr, schemas: s}
	sch, err := p.union()
	if err != nil {
		return node{}, fmt.Errorf("type %q: %w", expr, err)
	}
	p.skipSpace()
	if p.pos != len(p.src) {
		return node{}, fmt.Errorf("type %q: unexpected %q", expr, p.src[p.pos:])
	}
	return node{schema: sch}, nil
}

type typeParser struct {
	src     string
	pos     int
	schemas *Schemas
}

func (p *typeParser) skipSpace() {
	for p.pos < len(p.src) && unicode.IsSpace(rune(p.src[p.pos])) {
		p.pos++
	}
}

func (p *typeParser) peek() byte {
	p.skipSpace()
	if p.pos >= len(p.src) {
		return 0
	}
	return p.src[p.pos]
}

func (p *typeParser) union() (map[string]any, error) {
	var arms []map[string]any
	for {
		t, err := p.term()
		if err != nil {
			return nil, err
		}
		arms = append(arms, t)
		if p.peek() != '|' {
			break
		}
		p.pos++
	}
	if len(arms) == 1 {
		return arms[0], nil
	}
	// A union of literals is an enum, as the schema generator writes it.
	var lits []any
	for _, a := range arms {
		c, ok := a["const"]
		if !ok || len(a) != 1 {
			lits = nil
			break
		}
		lits = append(lits, c)
	}
	if lits != nil {
		return map[string]any{"enum": lits}, nil
	}
	anyOf := make([]any, len(arms))
	for i, a := range arms {
		anyOf[i] = a
	}
	return map[string]any{"anyOf": anyOf}, nil
}

func (p *typeParser) term() (map[string]any, error) {
	switch c := p.peek(); {
	case c == '[':
		p.pos++
		elem, err := p.union()
		if err != nil {
			return nil, err
		}
		if p.peek() != ']' {
			return nil, fmt.Errorf("unclosed list")
		}
		p.pos++
		return map[string]any{"type": "array", "items": elem}, nil
	case c == '"':
		end := strings.IndexByte(p.src[p.pos+1:], '"')
		if end < 0 {
			return nil, fmt.Errorf("unclosed string literal")
		}
		lit := p.src[p.pos+1 : p.pos+1+end]
		p.pos += end + 2
		return map[string]any{"const": lit}, nil
	case c == '_' || unicode.IsLetter(rune(c)):
		start := p.pos
		for p.pos < len(p.src) && (p.src[p.pos] == '_' || unicode.IsLetter(rune(p.src[p.pos])) || unicode.IsDigit(rune(p.src[p.pos]))) {
			p.pos++
		}
		name := p.src[start:p.pos]
		if p.peek() == '.' {
			p.pos++
			start = p.pos
			for p.pos < len(p.src) && (unicode.IsLetter(rune(p.src[p.pos])) || unicode.IsDigit(rune(p.src[p.pos])) || p.src[p.pos] == '_') {
				p.pos++
			}
			local := p.src[start:p.pos]
			for _, bundle := range []string{"asdesired.schema.json", name + ".schema.json"} {
				if p.schemas.has(bundle, local) {
					return map[string]any{"$ref": bundle + "#/$defs/" + local}, nil
				}
			}
			return nil, fmt.Errorf("no bundle declares %s.%s", name, local)
		}
		if p.peek() == '<' {
			// A generic's arguments are checker-only: parse and drop them.
			p.pos++
			for {
				if _, err := p.union(); err != nil {
					return nil, err
				}
				if p.peek() == ',' {
					p.pos++
					continue
				}
				break
			}
			if p.peek() != '>' {
				return nil, fmt.Errorf("unclosed type arguments of %s", name)
			}
			p.pos++
		}
		if prim, ok := primitiveSchemas[name]; ok {
			return prim(), nil
		}
		for _, b := range bundleOrder {
			if p.schemas.has(b, name) {
				return map[string]any{"$ref": b + "#/$defs/" + name}, nil
			}
		}
		return nil, fmt.Errorf("no bundle declares %s", name)
	case c == 0:
		return nil, fmt.Errorf("a type is missing")
	default:
		return nil, fmt.Errorf("unexpected %q", string(c))
	}
}
