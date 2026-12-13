package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/steveyegge/beads/issueops"
)

// Type-owned writes (asdesired, "Decided, 2026-12-12: Type-owned writes").
// [EXPERIMENTAL]
//
// A type may register its own create, update and delete. stdlib's are
// generic and dispatch to them, inside the service:
//
//   - stdlib/create runs the registered create of its `type`, with the
//     arguments unchanged.
//   - stdlib/update and stdlib/delete group their refs by each ref's
//     effective registration (its type's, else its nearest supertype's, else
//     none), call each registered operation once with `refs` cut to its group
//     in the order given and every other argument unchanged, and give refs
//     with no registration to the generic write. The answer holds one outcome
//     per ref in the request's order.
//   - A registered operation, called by the service or by a client, handles
//     the refs whose effective registration is itself, hands a ref of a
//     subtype that replaced it on to the replacement, and answers `failed`
//     with invalid-parameter for any other ref.
//   - Each ref is atomic on its own; nothing is atomic across refs. A group
//     whose operation faults as a whole settles each of its refs `failed`
//     with that Problem, and the other groups stand.
//
// A type path is Core's (core.lumen.md#§2.1): each segment is the type's
// name kebab-cased, so issue.lumen's `Task` is `issue/task` and its `Issue`
// is `issue/issue`. Paths are compared exactly, never case-folded, and a
// type's supertypes are its `refines` chain, never a path prefix
// (asdesired, "Type membership follows refines, never the path"): the
// effective registration is the type's own, else its nearest supertype's.
// Nothing below names an operation: the registrations are data
// (bdpTypeRegistrations), and the dispatch reads them.

// bdpGenericWrites are stdlib's generic writes, by verb.
var bdpGenericWrites = map[string]string{
	"create": "stdlib/create",
	"update": "stdlib/update",
	"delete": "stdlib/delete",
}

// bdpTypeRegistrations are the types' registered writes: type path, then
// verb, then the operation's catalog path.
//
// OPEN(asdesired): a type declares these as `bdp.create`, `bdp.update` and
// `bdp.delete` metadata, which the generated catalog does not export yet
// (asdesired "Still open" 9: "reflect would carry once the catalog exports
// type metadata"). Until it does, this is the one registration the design
// states, issue/issue's (asdesired "What registers today": `issue/issue`
// registers `issue/create` and `issue/update`; no type registers a delete,
// "Still open" 3), and it moves into the catalog when the catalog carries it.
var bdpTypeRegistrations = map[string]map[string]string{
	bdpIssueRootType: {"create": "issue/create", "update": "issue/update"},
}

// bdpTypedProperties are, per registered operation, its typed parameters
// that set a property, and the property each sets: "A typed parameter sets
// the property of the same name exactly as the same member of `body`
// (create) or `set` (update) would; a parameter whose name differs from its
// property's names the property with `bdp.property`. Giving both the
// parameter and the member is invalid-parameter."
//
// OPEN(asdesired): the catalog carries no `bdp.property` yet, and issue/create
// and issue/update name several parameters unlike their properties
// (`acceptance` sets `acceptanceCriteria`, `estimate` `estimatedMinutes`,
// `due` `dueAt`, `defer` `deferUntil`). These are the pairs issue.lumen's
// Issue body and the two operations' parameters imply; the parameters that
// set no Issue property (`claim`, `force`, `deps`, ...) are not here, so they
// never collide.
var bdpTypedProperties = map[string]map[string]string{
	"issue/create": bdpIssueTypedProperties,
	"issue/update": bdpIssueTypedProperties,
}

var bdpIssueTypedProperties = map[string]string{
	"title":       "title",
	"description": "description",
	"design":      "design",
	"notes":       "notes",
	"acceptance":  "acceptanceCriteria",
	"assignee":    "assignee",
	"priority":    "priority",
	"status":      "status",
	"estimate":    "estimatedMinutes",
	"externalRef": "externalRef",
	"specId":      "specId",
	"due":         "dueAt",
	"defer":       "deferUntil",
}

// bdpGenericMember is the generic write's open record that a typed
// parameter's property collides with: `body` on create, `set` on update.
var bdpGenericMember = map[string]string{"create": "body", "update": "set"}

// bdpRegistry is the registration data a dispatch reads, so a test can
// dispatch over registrations (and a type hierarchy) of its own.
type bdpRegistry struct {
	generic    map[string]string
	types      map[string]map[string]string
	properties map[string]map[string]string
	// supertypes is a type's `refines` chain, nearest first; nil is
	// bdpSupertypes, the hierarchy this scope hosts.
	supertypes func(typ string) []string
}

func (s *Server) bdpRegistry() bdpRegistry {
	if s.cfg.bdpRegistry != nil {
		return *s.cfg.bdpRegistry
	}
	return bdpRegistry{generic: bdpGenericWrites, types: bdpTypeRegistrations, properties: bdpTypedProperties}
}

// chain is typ and then its supertypes, nearest first.
func (g bdpRegistry) chain(typ string) []string {
	if typ == "" {
		return nil
	}
	super := g.supertypes
	if super == nil {
		super = bdpSupertypes
	}
	return append([]string{typ}, super(typ)...)
}

// effective is a type's effective registration for verb: its own, else its
// nearest supertype's; "" when none registers one. Paths match exactly.
func (g bdpRegistry) effective(typ, verb string) string {
	for _, t := range g.chain(typ) {
		if op := g.types[t][verb]; op != "" {
			return op
		}
	}
	return ""
}

// registeredVerb is the verb op is registered for, if any type registers it.
func (g bdpRegistry) registeredVerb(op string) (string, bool) {
	for _, regs := range g.types {
		for verb, o := range regs {
			if o == op {
				return verb, true
			}
		}
	}
	return "", false
}

// registeringTypes are the type paths that register op for verb.
func (g bdpRegistry) registeringTypes(op, verb string) []string {
	var out []string
	for typ, regs := range g.types {
		if regs[verb] == op {
			out = append(out, typ)
		}
	}
	sort.Strings(out)
	return out
}

func bdpGenericVerb(g bdpRegistry, op string) (string, bool) {
	for verb, o := range g.generic {
		if o == op {
			return verb, true
		}
	}
	return "", false
}

// isSubtypeOf reports whether typ is super or refines it.
func (g bdpRegistry) isSubtypeOf(typ, super string) bool {
	return slices.Contains(g.chain(typ), super)
}

// bdpInvoke runs a bound call, dispatching type-owned writes.
func (s *Server) bdpInvoke(r *http.Request, call *bdpPkgCall) (any, error) {
	g := s.bdpRegistry()
	if verb, ok := bdpGenericVerb(g, call.op.Path); ok {
		if verb == "create" {
			return s.bdpDispatchCreate(r, g, call)
		}
		return s.bdpDispatchRefs(r, g, call, verb, nil)
	}
	if verb, ok := g.registeredVerb(call.op.Path); ok {
		if verb == "create" {
			return s.bdpRegisteredCreate(r, g, call)
		}
		return s.bdpRegisteredRefs(r, g, call, verb, nil)
	}
	return s.bdpRun(r, call)
}

// bdpRun runs op's implementation.
func (s *Server) bdpRun(r *http.Request, call *bdpPkgCall) (any, error) {
	impl := s.bdpPackageOps()[call.op.Path]
	if impl == nil {
		return nil, bdpFail("resource-not-found", "%s%s is not served by this scope", bdpPackagePrefix, call.op.Path)
	}
	return impl(s, r, call)
}

// bdpRebind moves a call's arguments, unchanged, onto another operation. A
// registered operation "accepts every parameter of the generic operation,
// with the same meaning", so an argument the target does not declare, or a
// value it refuses, is a catalog defect, answered invalid-parameter naming
// both operations rather than dropped.
func bdpRebind(call *bdpPkgCall, path string) (*bdpPkgCall, error) {
	target := bdpCatalog().Op(path)
	if target == nil {
		return nil, bdpFail("resource-not-found", "the registered operation %s is not in the catalog", path)
	}
	for _, name := range call.order {
		p := target.Param(name)
		if p == nil {
			return nil, bdpInvalid(name, "%s dispatches to %s, which declares no such parameter", call.op.Path, path)
		}
		if err := target.Validate(p, call.args[name]); err != nil {
			return nil, bdpInvalid(name, "%s dispatches to %s, which does not accept it: %v", call.op.Path, path, err)
		}
	}
	return call.with(target, call.args, call.order), nil
}

// bdpCheckTypedCollisions refuses a call that gives a typed parameter and the
// generic record's member for the same property.
func bdpCheckTypedCollisions(g bdpRegistry, call *bdpPkgCall, verb string) error {
	member := bdpGenericMember[verb]
	props := g.properties[call.op.Path]
	if member == "" || len(props) == 0 || !call.has(member) {
		return nil
	}
	var record map[string]json.RawMessage
	if json.Unmarshal(call.raw(member), &record) != nil {
		return nil
	}
	params := make([]string, 0, len(props))
	for p := range props {
		params = append(params, p)
	}
	sort.Strings(params)
	for _, param := range params {
		prop := props[param]
		if _, inRecord := record[prop]; inRecord && call.has(param) {
			return bdpInvalid(param, "sets property %q, which %s.%s also sets; give one", prop, member, prop)
		}
	}
	return nil
}

// bdpDispatchCreate is stdlib/create: the registered create of `type`, or
// the generic one.
func (s *Server) bdpDispatchCreate(r *http.Request, g bdpRegistry, call *bdpPkgCall) (any, error) {
	var typ string
	if err := call.decode("type", &typ); err != nil {
		return nil, err
	}
	reg := g.effective(typ, "create")
	if reg == "" || reg == call.op.Path {
		return s.bdpRun(r, call)
	}
	sub, err := bdpRebind(call, reg)
	if err != nil {
		return nil, err
	}
	if err := bdpCheckTypedCollisions(g, sub, "create"); err != nil {
		return nil, err
	}
	return s.bdpRun(r, sub)
}

// bdpRegisteredCreate is a direct call of a registered create: its `type`,
// when given, must be one it handles, or a subtype's replacement it hands on
// to.
func (s *Server) bdpRegisteredCreate(r *http.Request, g bdpRegistry, call *bdpPkgCall) (any, error) {
	var typ string
	if err := call.decode("type", &typ); err != nil {
		return nil, err
	}
	if typ != "" {
		reg := g.effective(typ, "create")
		switch {
		case reg == call.op.Path:
		case reg != "" && bdpWithin(g, typ, call.op.Path, "create"):
			sub, err := bdpRebind(call, reg)
			if err != nil {
				return nil, err
			}
			call = sub
		default:
			return nil, bdpInvalid("type", "%s creates %s, and %q is not one", call.op.Path, strings.Join(g.registeringTypes(call.op.Path, "create"), ", "), typ)
		}
	}
	if err := bdpCheckTypedCollisions(g, call, "create"); err != nil {
		return nil, err
	}
	return s.bdpRun(r, call)
}

// bdpWithin reports whether typ sits under a type that registers op for verb.
func bdpWithin(g bdpRegistry, typ, op, verb string) bool {
	for _, t := range g.registeringTypes(op, verb) {
		if g.isSubtypeOf(typ, t) {
			return true
		}
	}
	return false
}

// bdpResolvedRefs are a call's refs with what dispatch needs to know of each.
type bdpResolvedRefs struct {
	raw   []json.RawMessage // each ref as the caller gave it
	refs  []bdpRef
	types []string // the ref's type path; "" when it resolves to nothing
	local []bool
}

// bdpResolveRefs reads a call's `refs` and resolves each local ref's type.
func (s *Server) bdpResolveRefs(r *http.Request, call *bdpPkgCall) (*bdpResolvedRefs, error) {
	out := &bdpResolvedRefs{}
	if err := call.decode("refs", &out.raw); err != nil {
		return nil, err
	}
	out.refs = make([]bdpRef, len(out.raw))
	out.local = make([]bool, len(out.raw))
	var lookup []bdpRef
	var at []int
	for i, raw := range out.raw {
		if err := json.Unmarshal(raw, &out.refs[i]); err != nil {
			return nil, bdpInvalid("refs", "item %d is not a ref: %v", i, err)
		}
		out.local[i] = out.refs[i].local(call.base)
		if out.local[i] {
			lookup = append(lookup, out.refs[i])
			at = append(at, i)
		}
	}
	out.types = make([]string, len(out.raw))
	if len(lookup) > 0 {
		types, err := s.bdpRefTypes(r, lookup)
		if err != nil {
			return nil, err
		}
		for j, i := range at {
			out.types[i] = types[j]
		}
	}
	return out, nil
}

// bdpRefTypes resolves each ref to its type path, "" for one that names no
// resource: the configured resolver, or the issue store's.
func (s *Server) bdpRefTypes(r *http.Request, refs []bdpRef) ([]string, error) {
	if s.cfg.bdpTyper != nil {
		return s.cfg.bdpTyper(r, refs)
	}
	return s.bdpStoreRefTypes(r, refs)
}

// bdpStoreRefTypes reads the issues the refs name, in one snapshot. An
// issue's type path is bdpIssueTypePath's.
func (s *Server) bdpStoreRefTypes(r *http.Request, refs []bdpRef) ([]string, error) {
	out := make([]string, len(refs))
	ids := make([]string, 0, len(refs))
	seen := map[string]bool{}
	for _, ref := range refs {
		if ref.ID != "" && !seen[ref.ID] {
			seen[ref.ID] = true
			ids = append(ids, ref.ID)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	getter, err := s.batchGetter(r)
	if err != nil {
		return nil, err
	}
	res, err := getter.GetMany(r.Context(), issueops.GetManyRequest{IDs: ids})
	if err != nil {
		return nil, err
	}
	byID := map[string]string{}
	for _, is := range res.Issues {
		if is != nil {
			byID[is.ID] = bdpIssueTypePath(string(is.IssueType))
		}
	}
	for i, ref := range refs {
		out[i] = byID[ref.ID]
	}
	return out, nil
}

// bdpRefGroup is the refs one operation is handed, by their positions.
type bdpRefGroup struct {
	op  string
	at  []int
	own bool // the operation the caller called, run without re-dispatch
}

// bdpDispatchRefs is stdlib/update or stdlib/delete: each ref to its
// effective registration, the rest to the generic write.
func (s *Server) bdpDispatchRefs(r *http.Request, g bdpRegistry, call *bdpPkgCall, verb string, resolved *bdpResolvedRefs) (any, error) {
	if resolved == nil {
		var err error
		if resolved, err = s.bdpResolveRefs(r, call); err != nil {
			return nil, err
		}
	}
	outcomes := make([]any, len(resolved.raw))
	var groups []*bdpRefGroup
	byOp := map[string]*bdpRefGroup{}
	for i := range resolved.raw {
		if !resolved.local[i] {
			outcomes[i] = bdpFailedOutcome(resolved.raw[i], bdpInvalid("refs", "item %d names another scope; this scope writes only its own resources", i))
			continue
		}
		op := g.effective(resolved.types[i], verb)
		if op == "" {
			op = call.op.Path
		}
		grp := byOp[op]
		if grp == nil {
			grp = &bdpRefGroup{op: op, own: op == call.op.Path}
			byOp[op] = grp
			groups = append(groups, grp)
		}
		grp.at = append(grp.at, i)
	}
	for _, grp := range groups {
		sub := bdpCutRefs(call, resolved, grp.at)
		var result any
		var err error
		if grp.own {
			result, err = s.bdpRun(r, sub)
		} else if sub, err = bdpRebind(sub, grp.op); err == nil {
			if err = bdpCheckTypedCollisions(g, sub, verb); err == nil {
				result, err = s.bdpRegisteredRefs(r, g, sub, verb, bdpCutResolved(resolved, grp.at))
			}
		}
		bdpSettleGroup(outcomes, resolved, grp, result, err)
	}
	return outcomes, nil
}

// bdpRegisteredRefs is a call of a registered update or delete: it handles
// its own refs, hands a replacing subtype's on, and fails any other.
func (s *Server) bdpRegisteredRefs(r *http.Request, g bdpRegistry, call *bdpPkgCall, verb string, resolved *bdpResolvedRefs) (any, error) {
	if resolved == nil {
		var err error
		if resolved, err = s.bdpResolveRefs(r, call); err != nil {
			return nil, err
		}
		if err := bdpCheckTypedCollisions(g, call, verb); err != nil {
			return nil, err
		}
	}
	outcomes := make([]any, len(resolved.raw))
	var groups []*bdpRefGroup
	byOp := map[string]*bdpRefGroup{}
	for i := range resolved.raw {
		typ := resolved.types[i]
		op := call.op.Path
		switch {
		case !resolved.local[i]:
			outcomes[i] = bdpFailedOutcome(resolved.raw[i], bdpInvalid("refs", "item %d names another scope; this scope writes only its own resources", i))
			continue
		case typ == "":
			// A ref that names nothing is the operation's to answer
			// (`not-found`), whichever type it was meant to be.
			// OPEN(asdesired): the design says what a registered operation
			// does with a ref of another type, not with one of no type.
		default:
			reg := g.effective(typ, verb)
			switch {
			case reg == call.op.Path:
			case reg != "" && bdpWithin(g, typ, call.op.Path, verb):
				op = reg
			default:
				outcomes[i] = bdpFailedOutcome(resolved.raw[i], bdpInvalid("refs",
					"item %d is a %s; %s writes %s", i, typ, call.op.Path, strings.Join(g.registeringTypes(call.op.Path, verb), ", ")))
				continue
			}
		}
		grp := byOp[op]
		if grp == nil {
			grp = &bdpRefGroup{op: op, own: op == call.op.Path}
			byOp[op] = grp
			groups = append(groups, grp)
		}
		grp.at = append(grp.at, i)
	}
	for _, grp := range groups {
		sub := bdpCutRefs(call, resolved, grp.at)
		var result any
		var err error
		if grp.own {
			result, err = s.bdpRun(r, sub)
		} else if sub, err = bdpRebind(sub, grp.op); err == nil {
			result, err = s.bdpRegisteredRefs(r, g, sub, verb, bdpCutResolved(resolved, grp.at))
		}
		bdpSettleGroup(outcomes, resolved, grp, result, err)
	}
	return outcomes, nil
}

// bdpCutRefs is the call with `refs` cut to the refs at positions, in order,
// and every other argument unchanged.
func bdpCutRefs(call *bdpPkgCall, resolved *bdpResolvedRefs, at []int) *bdpPkgCall {
	cut := make([]json.RawMessage, len(at))
	for j, i := range at {
		cut[j] = resolved.raw[i]
	}
	raw, _ := json.Marshal(cut)
	args := make(map[string]json.RawMessage, len(call.args))
	for k, v := range call.args {
		args[k] = v
	}
	args["refs"] = raw
	order := call.order
	if !call.has("refs") {
		order = append(append([]string(nil), order...), "refs")
	}
	return call.with(call.op, args, order)
}

func bdpCutResolved(resolved *bdpResolvedRefs, at []int) *bdpResolvedRefs {
	out := &bdpResolvedRefs{}
	for _, i := range at {
		out.raw = append(out.raw, resolved.raw[i])
		out.refs = append(out.refs, resolved.refs[i])
		out.types = append(out.types, resolved.types[i])
		out.local = append(out.local, resolved.local[i])
	}
	return out
}

// bdpSettleGroup places a group's outcomes at its refs' positions. A group
// that faulted, or answered other than one outcome per ref, settles each of
// its refs `failed`.
func bdpSettleGroup(outcomes []any, resolved *bdpResolvedRefs, grp *bdpRefGroup, result any, err error) {
	if err == nil {
		items, ok := bdpOutcomeList(result)
		if ok && len(items) == len(grp.at) {
			for j, i := range grp.at {
				outcomes[i] = items[j]
			}
			return
		}
		err = fmt.Errorf("%s answered %d outcomes for %d refs", grp.op, len(items), len(grp.at))
	}
	for _, i := range grp.at {
		outcomes[i] = bdpFailedOutcome(resolved.raw[i], err)
	}
}

// bdpOutcomeList reads an implementation's answer as a list of outcomes.
func bdpOutcomeList(result any) ([]any, bool) {
	if items, ok := result.([]any); ok {
		return items, true
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, false
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil, false
	}
	out := make([]any, len(items))
	for i, it := range items {
		out[i] = it
	}
	return out, true
}

// bdpFailedOutcome is a ref's outcome for an error: `blocked`, with the
// failure code in `reason`, when bd refused the write for the issue's state
// (asdesired, "A refusal because of the issue's state is the operation's own
// failure"), and otherwise `failed` (UpdateOutcome, and DeleteOutcome as
// asdesired extends it), carrying the Problem.
//
// OPEN(asdesired): the vendored stdlib.DeleteOutcome has no `failed` status
// or `problem` member yet; asdesired's "Changes to existing types" adds both
// "as UpdateOutcome has", and this answers in that shape.
// OPEN(core): failure codes pending #638 (bdpFailureError).
func bdpFailedOutcome(ref json.RawMessage, err error) any {
	if failure := bdpStateRefusal(err); failure != nil {
		return struct {
			Ref    json.RawMessage `json:"ref"`
			Status string          `json:"status"`
			Reason string          `json:"reason"`
			V0     json.RawMessage `json:"v0,omitempty"`
		}{Ref: ref, Status: "blocked", Reason: failure.Code, V0: failure.V0}
	}
	return struct {
		Ref     json.RawMessage `json:"ref"`
		Status  string          `json:"status"`
		Problem bdpV0Upstream   `json:"problem"`
	}{Ref: ref, Status: "failed", Problem: bdpRefProblem(err)}
}
