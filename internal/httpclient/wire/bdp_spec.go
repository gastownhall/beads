package wire

import (
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/steveyegge/beads/internal/httpapi/spec"
	"gopkg.in/yaml.v3"
)

// The BDP bridge's spec index (v0 bridge piece C1). The bdp protocol sends
// every v0 operation as a BDP `call` on `sys/packages/asbuilt/<operationId>`,
// and the call's arguments are recovered mechanically from the v0 request:
// which of a request's parts is which parameter is read from the embedded OpenAPI
// document, never from a hand-written table. See bdp_call.go.

// specOp is one operation of the embedded v0 spec, as the call encoder needs
// it.
type specOp struct {
	// ID is the operationId, which is also the wire.Op* constant.
	ID string
	// Method is the HTTP method, upper case.
	Method string
	// Template is the path template, e.g. /v0/beads/issues/{id}:claim.
	Template string
	// PathParams are the template's parameter names, in template order.
	PathParams []string
	// Query maps each query parameter's name to whether its schema is an
	// array.
	Query map[string]bool
	// HasBody reports whether the operation declares a JSON request body.
	HasBody bool

	// pathRe matches an escaped request path against Template, capturing
	// each path parameter in order. A path argument is one escaped segment:
	// escapeSegment leaves no literal '/' or ':' in it, which is what keeps
	// `{id}:claim` apart.
	pathRe *regexp.Regexp
}

var (
	specIndexOnce sync.Once
	specIndex     map[string]*specOp
	specIndexErr  error
)

// specOps returns the index of the embedded v0 spec by operationId, parsing
// it on first use.
func specOps() (map[string]*specOp, error) {
	specIndexOnce.Do(func() {
		specIndex, specIndexErr = buildSpecIndex(spec.OpenAPIV0())
	})
	return specIndex, specIndexErr
}

// lookupSpecOp returns the spec entry for op.
func lookupSpecOp(op string) (*specOp, error) {
	ops, err := specOps()
	if err != nil {
		return nil, err
	}
	so, ok := ops[op]
	if !ok {
		return nil, fmt.Errorf("operation %q is not in the embedded v0 spec", op)
	}
	return so, nil
}

type specSchema struct {
	Ref  string `yaml:"$ref"`
	Type string `yaml:"type"`
}

type specParam struct {
	Ref    string     `yaml:"$ref"`
	Name   string     `yaml:"name"`
	In     string     `yaml:"in"`
	Schema specSchema `yaml:"schema"`
}

type specOperation struct {
	OperationID string      `yaml:"operationId"`
	Parameters  []specParam `yaml:"parameters"`
	RequestBody *struct {
		Ref     string               `yaml:"$ref"`
		Content map[string]yaml.Node `yaml:"content"`
	} `yaml:"requestBody"`
}

type specDoc struct {
	Paths      map[string]map[string]yaml.Node `yaml:"paths"`
	Components struct {
		Parameters map[string]specParam  `yaml:"parameters"`
		Schemas    map[string]specSchema `yaml:"schemas"`
	} `yaml:"components"`
}

var specTemplateParamRe = regexp.MustCompile(`\{([^}]+)\}`)

var specMethods = map[string]bool{
	"get": true, "put": true, "post": true, "delete": true, "patch": true, "head": true, "options": true,
}

// buildSpecIndex reads an OpenAPI 3 document into the index. Path-item-level
// parameters apply to every operation under the item; a $ref to
// components/parameters and a schema $ref to components/schemas are each
// resolved one level, which is every indirection the v0 document uses.
func buildSpecIndex(doc []byte) (map[string]*specOp, error) {
	var d specDoc
	if err := yaml.Unmarshal(doc, &d); err != nil {
		return nil, fmt.Errorf("parsing the embedded v0 spec: %w", err)
	}
	resolveParam := func(p specParam) (specParam, error) {
		if p.Ref == "" {
			return p, nil
		}
		name, ok := strings.CutPrefix(p.Ref, "#/components/parameters/")
		if !ok {
			return p, fmt.Errorf("unsupported parameter $ref %q", p.Ref)
		}
		rp, ok := d.Components.Parameters[name]
		if !ok {
			return p, fmt.Errorf("unresolved parameter $ref %q", p.Ref)
		}
		return rp, nil
	}
	isArray := func(s specSchema) bool {
		if s.Ref != "" {
			name := strings.TrimPrefix(s.Ref, "#/components/schemas/")
			s = d.Components.Schemas[name]
		}
		return s.Type == "array"
	}

	out := map[string]*specOp{}
	for template, item := range d.Paths {
		var shared []specParam
		if n, ok := item["parameters"]; ok {
			if err := n.Decode(&shared); err != nil {
				return nil, fmt.Errorf("%s: parameters: %w", template, err)
			}
		}
		for method, node := range item {
			if !specMethods[method] {
				continue
			}
			var o specOperation
			if err := node.Decode(&o); err != nil {
				return nil, fmt.Errorf("%s %s: %w", method, template, err)
			}
			if o.OperationID == "" {
				return nil, fmt.Errorf("%s %s: no operationId", method, template)
			}
			if _, dup := out[o.OperationID]; dup {
				return nil, fmt.Errorf("operationId %q appears twice", o.OperationID)
			}
			so := &specOp{
				ID:       o.OperationID,
				Method:   strings.ToUpper(method),
				Template: template,
				Query:    map[string]bool{},
				HasBody:  o.RequestBody != nil,
			}
			for _, m := range specTemplateParamRe.FindAllStringSubmatch(template, -1) {
				so.PathParams = append(so.PathParams, m[1])
			}
			for _, raw := range append(append([]specParam(nil), shared...), o.Parameters...) {
				p, err := resolveParam(raw)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", o.OperationID, err)
				}
				if p.In == "query" {
					so.Query[p.Name] = isArray(p.Schema)
				}
			}
			parts := specTemplateParamRe.Split(template, -1)
			for i := range parts {
				parts[i] = regexp.QuoteMeta(parts[i])
			}
			so.pathRe = regexp.MustCompile("^" + strings.Join(parts, `([^/:?#]+)`) + "$")
			out[o.OperationID] = so
		}
	}
	return out, nil
}
