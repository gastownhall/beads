package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/steveyegge/beads/internal/httpapi/spec"
	"gopkg.in/yaml.v3"
)

// BDP stdlib `reflect` on bd serve: POST /v-bdp/sys/packages/stdlib/reflect/-/call.
//
// bd serve hosts two packages: `asbuilt`, its v0 operations (bdp_call.go), and
// the one stdlib member that makes them discoverable, `reflect`
// (stdlib.lumen: fn reflect(authority?: Authority, memberType?: "type" |
// "operation" | "channel") -> [ PackageMember ]). It offers no other BDP
// primitive on issues.
//
// The answer follows bdp-rs's reflect for the same package (crates/bdp-protocol
// src/reflect.rs and crates/bdp-v0 operation_decls), so `bd asbuilt` builds the
// same tree from either service:
//
//   - The Reply is `success` with a JSON array of bare core.lumen#Operation
//     bodies followed by whole package members. First reflect itself, then every operation `call` answers on
//     sys/packages/asbuilt/, in the v0 document's order.
//   - An asbuilt member's parameters are its path, query and header
//     parameters, then its request body's top-level properties, by their
//     document names. Each is typed as "any value" (the empty JSON Schema),
//     or an array of it where the document's schema is an array; only a path
//     parameter is `required: true`. A GET is `safe: true`. Every member is
//     `async: "no"`.
//   - The asbuilt authority is the v0 document's URL with no `rev`: bd serve
//     answers the document it was built with, which no commit names here.
//   - `memberType` "type" or "channel" answers an empty list; `authority`, a
//     URL string or a ResourceRef object, keeps the members whose
//     packageAuthority id (and rev, when given) matches.
//   - Any other argument, a repeat, or a value of the wrong kind is a bare
//     invalid-parameter Problem: the call never ran.

const (
	bdpReflectCall = "sys/packages/stdlib/reflect"

	bdpStdlibAuthority = "https://github.com/gastownhall/bdp/blob/main/specs/src/packs/stdlib/stdlib.lumen"
	bdpV0Authority     = "https://github.com/gastownhall/beads/blob/main/internal/httpapi/spec/openapi.v0.yaml"

	bdpAnySchema      = `{"kind":"json-type","jsonSchema":{"kind":"inline","text":"{}"}}`
	bdpAnyArraySchema = `{"kind":"array","element":{"kind":"json-type","jsonSchema":{"kind":"inline","text":"{}"}}}`
	bdpMemberTypeType = `{"kind":"union","options":[{"kind":"literal","value":"type"},{"kind":"literal","value":"operation"},{"kind":"literal","value":"channel"}]}`
)

type bdpAuthorityRef struct {
	Scope string `json:"scope"`
	ID    string `json:"id"`
	Rev   string `json:"rev,omitempty"`
}

// ReflectedCLIAuthority identifies client command declarations. Only declarations
// with a bound operation have a callable route.
const ReflectedCLIAuthority = "urn:beads:cli:reflected"

type ReflectedCommand struct {
	// Operations are declared, mounted package calls with this CLI binding.
	// Local actions and commands composed of other actions can have none.
	Binding     string          `json:"binding,omitempty"`
	Operations  []string        `json:"operations,omitempty"`
	Path        string          `json:"path"`
	Name        string          `json:"name"`
	Mount       string          `json:"mount"`
	Use         string          `json:"use"`
	About       string          `json:"about"`
	Aliases     []string        `json:"aliases,omitempty"`
	Hidden      bool            `json:"hidden,omitempty"`
	Status      string          `json:"status"`
	Runnable    bool            `json:"runnable"`
	Implemented bool            `json:"implemented"`
	Flags       []ReflectedFlag `json:"flags"`
}

type ReflectedFlag struct {
	Name        string              `json:"name"`
	Type        string              `json:"type"`
	Short       string              `json:"short,omitempty"`
	Usage       string              `json:"usage"`
	Default     string              `json:"default,omitempty"`
	Implicit    string              `json:"implicit,omitempty"`
	Annotations map[string][]string `json:"annotations,omitempty"`
}

type commandMetadata struct {
	Extern struct {
		CLI ReflectedCommand `json:"cli"`
	} `json:"extern"`
}

func reflectedCommandMember(cmd ReflectedCommand) bdpMember {
	meta := &commandMetadata{}
	meta.Extern.CLI = cmd
	m := bdpMember{
		PackageAuthority: bdpAuthorityRef{Scope: "uri", ID: ReflectedCLIAuthority},
		MemberName:       strings.ReplaceAll(cmd.Path, " ", "/"),
		Signature:        bdpSignature{Async: "no", Parameters: []bdpParamDecl{}},
		Metadata:         meta,
	}
	if cmd.Binding != "" {
		op := bdpCatalog().Op(cmd.Binding)
		m.Safe = &op.Safe
		for _, p := range op.Params {
			required := p.Required && p.Type != "Scope"
			decl, _ := json.Marshal(map[string]any{"kind": "json-type", "jsonSchema": map[string]string{"kind": "inline", "text": op.ParameterSchema(p)}})
			m.Signature.Parameters = append(m.Signature.Parameters, bdpParamDecl{Name: p.Name, Type: decl, Required: &required})
		}
		return m
	}
	for _, flag := range cmd.Flags {
		kind := "string"
		switch flag.Type {
		case "bool":
			kind = "boolean"
		case "int", "int32", "int64", "uint", "uint32", "uint64":
			kind = "integer"
		case "float32", "float64":
			kind = "number"
		case "stringArray", "stringSlice":
			kind = "array"
		}
		schema := `{"type":"` + kind + `"}`
		if kind == "array" {
			schema = `{"type":"array","items":{"type":"string"}}`
		}
		decl, _ := json.Marshal(map[string]any{"kind": "json-type", "jsonSchema": map[string]string{"kind": "inline", "text": schema}})
		_, required := flag.Annotations["cobra_annotation_bash_completion_one_required_flag"]
		m.Signature.Parameters = append(m.Signature.Parameters, bdpParamDecl{Name: flag.Name, Type: decl, Required: &required})
	}
	return m
}

type bdpParamDecl struct {
	Name     string          `json:"name"`
	Type     json.RawMessage `json:"type"`
	Required *bool           `json:"required,omitempty"`
}

type bdpSignature struct {
	Async      string         `json:"async"`
	Parameters []bdpParamDecl `json:"parameters"`
}

// bdpMember is a core.lumen#Operation body, in core's field layout; an absent
// marker is the spec's "unknown".
type bdpMember struct {
	Metadata         *commandMetadata `json:"metadata,omitempty"`
	PackageAuthority bdpAuthorityRef  `json:"packageAuthority"`
	MemberName       string           `json:"memberName"`
	Signature        bdpSignature     `json:"signature"`
	Pure             *bool            `json:"pure,omitempty"`
	Safe             *bool            `json:"safe,omitempty"`
}

func bdpTrue() *bool { t := true; return &t }

// bdpReflectSelf is reflect's own member.
func bdpReflectSelf() bdpMember {
	return bdpMember{
		PackageAuthority: bdpAuthorityRef{Scope: "uri", ID: bdpStdlibAuthority},
		MemberName:       "reflect",
		Signature: bdpSignature{Async: "no", Parameters: []bdpParamDecl{
			{Name: "authority", Type: json.RawMessage(bdpAnySchema), Required: new(bool)},
			{Name: "memberType", Type: json.RawMessage(bdpMemberTypeType), Required: new(bool)},
		}},
		Pure: bdpTrue(),
		Safe: bdpTrue(),
	}
}

// bdpAsbuiltMembers is every member `call` answers on sys/packages/asbuilt/,
// read from the embedded v0 document on first use.
var bdpAsbuiltMembers = sync.OnceValues(func() ([]bdpMember, error) {
	table, err := bdpCallTable()
	if err != nil {
		return nil, err
	}
	return buildBDPAsbuiltMembers(spec.OpenAPIV0(), table)
})

// buildBDPAsbuiltMembers walks the document as written, so members and their
// parameters keep its order, and keeps the operations in callable.
func buildBDPAsbuiltMembers(doc []byte, callable map[string]*bdpCallOp) ([]bdpMember, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(doc, &root); err != nil {
		return nil, fmt.Errorf("parsing the v0 document: %w", err)
	}
	if len(root.Content) != 1 {
		return nil, errors.New("the v0 document is empty")
	}
	top := root.Content[0]
	deref := func(n *yaml.Node) (*yaml.Node, error) {
		for depth := 0; n != nil && depth < 8; depth++ {
			ref := bdpYAMLGet(n, "$ref")
			if ref == nil {
				return n, nil
			}
			ptr, ok := strings.CutPrefix(ref.Value, "#/")
			if !ok {
				return nil, fmt.Errorf("non-local $ref %q", ref.Value)
			}
			n = top
			for _, seg := range strings.Split(ptr, "/") {
				if n = bdpYAMLGet(n, seg); n == nil {
					return nil, fmt.Errorf("dangling $ref %q", ref.Value)
				}
			}
		}
		return n, nil
	}
	typeOf := func(schema *yaml.Node) json.RawMessage {
		if s, err := deref(schema); err == nil && s != nil {
			if t := bdpYAMLGet(s, "type"); t != nil && t.Value == "array" {
				return json.RawMessage(bdpAnyArraySchema)
			}
		}
		return json.RawMessage(bdpAnySchema)
	}

	var out []bdpMember
	paths := bdpYAMLGet(top, "paths")
	if paths == nil {
		return nil, errors.New("the v0 document has no paths")
	}
	for i := 0; i+1 < len(paths.Content); i += 2 {
		item := paths.Content[i+1]
		shared := bdpYAMLGet(item, "parameters")
		for j := 0; j+1 < len(item.Content); j += 2 {
			method := item.Content[j].Value
			if !bdpSpecMethods[method] {
				continue
			}
			op := item.Content[j+1]
			id := bdpYAMLGet(op, "operationId")
			if id == nil || callable[id.Value] == nil {
				continue
			}
			m := bdpMember{
				PackageAuthority: bdpAuthorityRef{Scope: "uri", ID: bdpV0Authority},
				MemberName:       id.Value,
				Signature:        bdpSignature{Async: "no", Parameters: []bdpParamDecl{}},
			}
			if method == "get" {
				m.Safe = bdpTrue()
			}
			var params []*yaml.Node
			if shared != nil {
				params = append(params, shared.Content...)
			}
			if own := bdpYAMLGet(op, "parameters"); own != nil {
				params = append(params, own.Content...)
			}
			for _, raw := range params {
				p, err := deref(raw)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", id.Value, err)
				}
				name, in := bdpYAMLGet(p, "name"), bdpYAMLGet(p, "in")
				if name == nil || in == nil {
					return nil, fmt.Errorf("%s: a parameter with no name or location", id.Value)
				}
				decl := bdpParamDecl{Name: name.Value, Type: typeOf(bdpYAMLGet(p, "schema"))}
				if in.Value == "path" {
					decl.Required = bdpTrue()
				}
				m.Signature.Parameters = append(m.Signature.Parameters, decl)
			}
			if rb := bdpYAMLGet(op, "requestBody"); rb != nil {
				body, err := deref(rb)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", id.Value, err)
				}
				schema, err := deref(bdpYAMLGet(bdpYAMLGet(bdpYAMLGet(body, "content"), "application/json"), "schema"))
				if err != nil {
					return nil, fmt.Errorf("%s: %w", id.Value, err)
				}
				if props := bdpYAMLGet(schema, "properties"); props != nil {
					for k := 0; k+1 < len(props.Content); k += 2 {
						m.Signature.Parameters = append(m.Signature.Parameters,
							bdpParamDecl{Name: props.Content[k].Value, Type: typeOf(props.Content[k+1])})
					}
				}
			}
			out = append(out, m)
		}
	}
	if len(out) != len(callable) {
		return nil, fmt.Errorf("the document's walk found %d callable operations, the call table %d", len(out), len(callable))
	}
	return out, nil
}

// bdpYAMLGet is the value under key in a mapping node, or nil.
func bdpYAMLGet(n *yaml.Node, key string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

// bdpReflectArgs reads reflect's arguments. A non-empty problem is a bare
// invalid-parameter refusal.
func bdpReflectArgs(req bdpCallRequest) (memberType string, authority *bdpAuthorityRef, problem string) {
	seen := map[string]bool{}
	for _, a := range req.Arguments {
		if seen[a.Name] {
			return "", nil, a.Name + ": given more than once"
		}
		seen[a.Name] = true
		switch a.Name {
		case "memberType":
			var t string
			if json.Unmarshal(a.Value, &t) != nil || (t != "type" && t != "operation" && t != "channel") {
				return "", nil, fmt.Sprintf("memberType: is \"type\", \"operation\" or \"channel\", not %s", a.Value)
			}
			memberType = t
		case "authority":
			var url string
			if json.Unmarshal(a.Value, &url) == nil {
				authority = &bdpAuthorityRef{ID: url}
				continue
			}
			var ref struct {
				ID  *string         `json:"id"`
				Rev json.RawMessage `json:"rev"`
			}
			if json.Unmarshal(a.Value, &ref) != nil || ref.ID == nil {
				return "", nil, "authority: an Authority is a URL string or a ResourceRef object with a string id"
			}
			authority = &bdpAuthorityRef{ID: *ref.ID}
			if len(ref.Rev) > 0 && string(ref.Rev) != "null" {
				if json.Unmarshal(ref.Rev, &authority.Rev) != nil {
					return "", nil, "authority: rev must be a string"
				}
			}
		default:
			return "", nil, a.Name + ": " + bdpReflectCall + " declares authority? and memberType? only"
		}
	}
	return memberType, authority, ""
}

// bdpReflect answers POST /v-bdp/sys/packages/stdlib/reflect/-/call.
func (s *Server) bdpReflect(w http.ResponseWriter, r *http.Request) {
	members, err := bdpAsbuiltMembers()
	if err != nil {
		panic("httpapi: the embedded v0 document does not reflect: " + err.Error())
	}
	if r.URL.Query().Get("mode") == "async" {
		s.failBDP(w, r, "invalid-parameter", "mode: this scope is sync-only (core.call.async is false)")
		return
	}
	var req bdpCallRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		s.failBDP(w, r, "malformed-request", "the call body is not a Request: "+err.Error())
		return
	}
	if req.Arguments == nil {
		s.failBDP(w, r, "malformed-request", "the call body names no arguments")
		return
	}
	if req.Async {
		s.failBDP(w, r, "invalid-parameter", "async: this scope is sync-only (core.call.async is false)")
		return
	}
	memberType, authority, problem := bdpReflectArgs(req)
	if problem != "" {
		s.failBDP(w, r, "invalid-parameter", problem)
		return
	}

	items := []any{}
	if memberType == "" || memberType == "operation" {
		for _, m := range append([]bdpMember{bdpReflectSelf()}, members...) {
			if authority != nil && (m.PackageAuthority.ID != authority.ID ||
				(authority.Rev != "" && m.PackageAuthority.Rev != authority.Rev)) {
				continue
			}
			items = append(items, m)
		}
		if authority == nil || (authority.ID == ReflectedCLIAuthority && authority.Rev == "") {
			for _, cmd := range s.reflectedBindings() {
				items = append(items, reflectedCommandMember(cmd))
			}
		}
		// The command server publishes whole package members alongside the
		// asbuilt binding. Keep compiler metadata separate from installation
		// state: even an unavailable operation retains its exact declaration.
		ops := s.bdpPackageOps()
		for _, op := range bdpCatalog().Ops() {
			if authority != nil && (authority.ID != op.Authority || (authority.Rev != "" && authority.Rev != op.Revision)) {
				continue
			}
			var entry map[string]json.RawMessage
			if err := json.Unmarshal(op.Member, &entry); err != nil {
				panic(err)
			}
			id, _ := json.Marshal(map[string]string{"id": bdpPackagePrefix + op.Path})
			entry["id"] = id
			entry["storageClass"] = json.RawMessage(`"intrinsic"`)
			if ops[op.Path] == nil {
				entry["implemented"] = json.RawMessage("false")
			}
			items = append(items, entry)
		}
	}
	value, err := json.Marshal(items)
	if err != nil {
		panic("httpapi: reflect members do not marshal: " + err.Error())
	}
	callID := bdpNewCallID()
	reply := bdpReply{Outcome: bdpSuccess{Kind: "success", Value: value}, Cause: req.CausedBy, CallID: callID}
	if reply.Cause == "" {
		reply.Cause = callID
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(reply)
}
