package bdproute

import (
	"encoding/json"
	"maps"
	"sort"
	"strings"
)

// Model is which issue model a service hosts. It is settled first, from
// reflect, because it decides whether the ladder applies at all.
type Model string

const (
	// ModelIssue: the service hosts the issue package.
	ModelIssue Model = "issue package"
	// ModelAsBuilt: the service hosts only bd's as-built package (bd serve).
	ModelAsBuilt Model = "as-built only"
	// ModelNone: neither, or the service has no reflect to say.
	ModelNone Model = "none"
)

// Package authorities, as reflect reports them in packageAuthority.id.
const (
	AuthorityAsBuilt = "https://github.com/gastownhall/beads/blob/main/internal/httpapi/spec/openapi.v0.yaml"
	AuthorityStdlib  = "https://github.com/gastownhall/bdp/blob/main/specs/src/packs/stdlib/stdlib.lumen"
	AuthorityIssue   = "https://github.com/gastownhall/bdp/blob/main/specs/src/packs/issue/issue.lumen"
)

// Packages, as a qualified operation name spells them: the segment after
// sys/packages/ in the path the operation is called at.
const (
	PackageStdlib = "stdlib"
	PackageIssue  = "issue"
	PackageMemory = "memory"
)

// Facade is the standard library's multi-resource operations, by their
// qualified names (bdp-cli §6.2: the last path segment is an operation's
// name, and the package prefix qualifies it; gastownhall/bdp#739). The issue
// package declares an update and a create of its own, so bd names these by
// package wherever it looks one up, never by the bare name.
var Facade = []string{ShowOperation, DeleteOperation, UpdateOperation, CreateOperation}

// Member is one reflected operation: its package authority's id and its
// member name.
type Member struct {
	Authority string
	Name      string
}

// Profile is what bd knows about one service: its Core capabilities and
// the operations it reflects. It is the only thing a Route depends on
// besides the Plan.
type Profile struct {
	// Service is the service's URL, as messages name it.
	Service string `json:"service"`
	// Primitives is the Core primitives the service offers, sorted.
	Primitives []string `json:"primitives"`
	// Reflect says the service answered stdlib reflect.
	Reflect bool `json:"reflect"`
	// Model is the issue model the service hosts.
	Model Model `json:"issueModel"`
	// Stdlib and Issue are the operations each package offers, sorted.
	Stdlib []string `json:"stdlib"`
	Issue  []string `json:"issue"`
	// Memory is the operations of the memory package the service
	// reflects, sorted.
	Memory []string `json:"memory,omitempty"`
	// IssueProjections says the hosted Issue type projects what the
	// Projection-class flags need (label names, parent, children,
	// dependents). No published issue package does yet
	// (gastownhall/bdp#737, section 6), so NewProfile leaves it false.
	IssueProjections bool `json:"issueProjections"`
	// ListAsOperation is the client's choice, not the service's: send bd
	// list as the standard library's list operation, where the service
	// reflects it. It is a trial, off unless the user's
	// bdp.list-carrier setting turns it on.
	ListAsOperation bool `json:"listAsOperation,omitempty"`

	// sortViaQuery says the request being lowered goes as the standard
	// library's query, which orders whatever the service's list does.
	sortViaQuery bool

	core map[string]map[string]any
}

// NewProfile builds a profile from a service's Core capabilities (the
// `core` member of sys/capabilities, by primitive) and its reflected
// operations. reflect is false when the service has no reflect; members is
// then ignored.
func NewProfile(service string, core map[string]json.RawMessage, reflect bool, members []Member) Profile {
	pr := Profile{Service: service, Reflect: reflect, Model: ModelNone, core: map[string]map[string]any{}}
	// Core replaced list with enumerate (gastownhall/bdp#819). bd asks
	// for "list" either way, so enumerate's entry is filed under list too
	// and keeps its own name, which Enumerates reads.
	if raw, ok := core["enumerate"]; ok {
		if _, both := core["list"]; !both {
			core = maps.Clone(core)
			core["list"] = raw
		}
	}
	for name, raw := range core {
		caps := map[string]any{}
		_ = json.Unmarshal(raw, &caps)
		pr.core[name] = caps
		pr.Primitives = append(pr.Primitives, name)
	}
	sort.Strings(pr.Primitives)
	if !reflect {
		return pr
	}
	asbuilt := false
	for _, m := range members {
		if strings.HasSuffix(strings.TrimSuffix(m.Authority, ".md"), authorityMemorySuffix) {
			pr.Memory = append(pr.Memory, m.Name)
			continue
		}
		switch strings.TrimSuffix(m.Authority, ".md") {
		case AuthorityStdlib:
			pr.Stdlib = append(pr.Stdlib, m.Name)
		case AuthorityIssue:
			pr.Issue = append(pr.Issue, m.Name)
		case AuthorityAsBuilt:
			asbuilt = true
		}
	}
	sort.Strings(pr.Stdlib)
	sort.Strings(pr.Issue)
	sort.Strings(pr.Memory)
	switch {
	case len(pr.Issue) > 0:
		pr.Model = ModelIssue
	case asbuilt:
		pr.Model = ModelAsBuilt
	}
	return pr
}

// Offers reports whether the service offers the Core primitive.
func (pr Profile) Offers(primitive string) bool {
	_, ok := pr.core[primitive]
	return ok
}

// Advertises reports whether the service advertises a capability member:
// "<primitive>.<member>" is a true boolean member, and
// "<primitive>.<member>.<item>" is an item of a list member.
func (pr Profile) Advertises(need string) bool {
	parts := strings.SplitN(need, ".", 3)
	if len(parts) < 2 {
		return false
	}
	v, ok := pr.core[parts[0]][parts[1]]
	if !ok {
		return false
	}
	if len(parts) == 2 {
		b, _ := v.(bool)
		return b
	}
	items, _ := v.([]any)
	for _, it := range items {
		if s, _ := it.(string); s == parts[2] {
			return true
		}
	}
	return false
}

// ListOperation is the standard library's experimental list operation
// (stdlib section 2.7, gastownhall/bdp#804): its reply holds the first
// resources, and names a channel, read with pull, only when more remain.
const ListOperation = "list"

// CarrierListOperation is the route of a bd list sent that way.
const CarrierListOperation = "call " + ListOperation

// reflectsStdlib reports whether the service reflects the standard library
// operation.
func (pr Profile) reflectsStdlib(name string) bool {
	i := sort.SearchStrings(pr.Stdlib, name)
	return i < len(pr.Stdlib) && pr.Stdlib[i] == name
}

// ReflectsStdlib reports whether the service reflects the standard library
// operation and offers call, which reaches it.
func (pr Profile) ReflectsStdlib(name string) bool {
	return pr.Offers("call") && pr.reflectsStdlib(name)
}

// MaxLimit is the largest page the service says the primitive gives, or 0
// when it states none.
func (pr Profile) MaxLimit(primitive string) int {
	n, _ := pr.core[primitive]["maxLimit"].(float64)
	if n < 0 {
		return 0
	}
	return int(n)
}

// AllLimit is the page size bd sends for "every one" (native --all, or
// --limit 0) on the primitive: the service's maxLimit when it states one.
// A service that states none has no ceiling, so bd sends a limit larger
// than any page it expects to print. It never sends 0: since
// gastownhall/bdp#819 a limit of 0 asks for no items at all.
func (pr Profile) AllLimit(primitive string) int {
	if n := pr.MaxLimit(primitive); n > 0 {
		return n
	}
	return NoCeilingLimit
}

// NoCeilingLimit is the limit bd sends for "every one" to a service that
// states no maxLimit.
const NoCeilingLimit = 100000

// Enumerates reports whether the service is on the text that replaced
// Core's list with enumerate (gastownhall/bdp#819): it advertises
// core.enumerate. bd files that entry under "list" too, so the rest of
// bd asks for list either way; this is how the wire tells the two apart.
func (pr Profile) Enumerates() bool {
	return pr.Offers("enumerate")
}

// HasOperation reports whether the service reflects op, an operation
// qualified by its package: "stdlib/show", "issue/update". The package
// picks the authority the member must be reflected under, and the rest is
// its member name ("stdlib/kv/get" is the stdlib member kv/get). A bare
// name names no package and is never found: show, update and create may
// exist in the standard library and the issue package both.
func (pr Profile) HasOperation(op string) bool {
	pkg, name, ok := strings.Cut(op, "/")
	if !ok || name == "" {
		return false
	}
	var set []string
	switch pkg {
	case PackageStdlib:
		set = pr.Stdlib
	case PackageIssue:
		set = pr.Issue
	case PackageMemory:
		set = pr.Memory
	default:
		return false
	}
	i := sort.SearchStrings(set, name)
	return i < len(set) && set[i] == name
}
