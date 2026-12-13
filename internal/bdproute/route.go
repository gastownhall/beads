// Package bdproute decides what bd sends for one command line of its
// routed commands (show, list, create, update, delete, history, query,
// export) when it is connected to a BDP service: a Core primitive, a generic
// standard-library operation, or an issue operation (gastownhall/bdp#737,
// command-routing.md).
//
// It is pure: a command line becomes a Plan from the flag table alone, and
// a Plan plus a service Profile becomes a Route. One command is one
// request, so a Route names exactly one carrier or a refusal.
package bdproute

import (
	"fmt"
	"sort"
	"strings"
)

// Class is the least a flag needs from a service.
type Class string

const (
	// ClientOnly needs nothing from the service: display, where input text
	// comes from, a confirmation gate.
	ClientOnly Class = "R"
	// Primitive is one request of the command's own primitive.
	Primitive Class = "P"
	// Projection is one request of the primitive once the issue package
	// projects one more thing (label names, a parent, children, dependents).
	Projection Class = "Q"
	// Generic needs a generic standard-library operation.
	Generic Class = "G"
	// Issue is issue behavior: an issue operation, or the issue rules run
	// by the command's standard-library operation.
	Issue Class = "D"
	// NotPortable has no BDP form as it stands.
	NotPortable Class = "X"
)

// Label is the class in words, for people.
func (c Class) Label() string {
	switch c {
	case ClientOnly:
		return "client only"
	case Primitive:
		return "primitive"
	case Projection:
		return "issue projection"
	case Generic:
		return "stdlib"
	case Issue:
		return "issue"
	case NotPortable:
		return "not portable"
	}
	return string(c)
}

// Carrier names for a Rule. The empty carrier is the command's primitive.
const (
	// CarrierRoutine is the command's own standard-library operation
	// (stdlib/show, query, stdlib/create, stdlib/update, stdlib/delete).
	CarrierRoutine = "routine"
	// CarrierUndeclared marks issue behavior no package operation
	// declares yet.
	CarrierUndeclared = "undeclared"
)

// Rule says what one flag adds to a plan.
type Rule struct {
	Class Class
	// Step is the plan step the flag makes; empty for ClientOnly.
	Step string
	// Carrier is what must carry the step when the primitive cannot: empty
	// (the primitive), CarrierRoutine, CarrierUndeclared, or an operation
	// qualified by its package (stdlib/query, stdlib/graph,
	// issue/claimIssue, issue/listReadyWork): Profile.HasOperation finds
	// it only in that package.
	Carrier string
	// Needs are capability members the primitive must advertise to carry
	// the flag, as "<primitive>.<member>" (list.sort, get.selector) or
	// "<primitive>.<member>.<item>" for a listed one (list.conditions.matches).
	Needs []string
	// Else is the carrier to use when a Need is not advertised; empty
	// means the command is refused.
	Else string
	// Managed marks an Issue-class flag that writes a property the issue
	// package manages (status, assignee, deferUntil). Where the service
	// hosts no issue package nothing manages it, and it is a plain field.
	Managed bool
	// Why is the one-line reason, for the explanation.
	Why string
}

// Command is one routed command's fixed shape.
type Command struct {
	// Primitive is the Core primitive the command lowers to.
	Primitive string
	// Routine is the standard-library operation that carries what the
	// primitive cannot: a facade, by its qualified name (Facade), or query.
	Routine string
	// Operation is the standard-library operation the whole command is,
	// for a command that has no primitive of its own (query). It is
	// reached with call, which is then the command's Primitive.
	Operation string
	// Step is what the command does with no flags.
	Step string
	// TakesIDs says the positional arguments are resource ids.
	TakesIDs bool
}

// The standard library's update and create, by their qualified names (see
// Facade): the routines of bd update and bd create. The issue package's
// own update and create are issue/update and issue/create.
const (
	UpdateOperation = PackageStdlib + "/update"
	CreateOperation = PackageStdlib + "/create"
)

// Commands is the routed commands, by name: create, read (show, list),
// update and delete; history, a resource's revisions; query, the standard
// library's richer read; and export, the store as a stream.
var Commands = map[string]Command{
	"query":   {Primitive: "call", Operation: QueryOperation, Step: "read set"},
	"export":  {Primitive: "export", Step: "read set"},
	"history": {Primitive: "revisions", Step: "read one", TakesIDs: true},
	"show":    {Primitive: "get", Routine: ShowOperation, Step: "read one", TakesIDs: true},
	"list":    {Primitive: "list", Routine: StdlibQueryOperation, Step: "read set"},
	"create":  {Primitive: "create", Routine: CreateOperation, Step: "write fields"},
	"update":  {Primitive: "patch", Routine: UpdateOperation, Step: "write fields", TakesIDs: true},
	"delete":  {Primitive: "delete", Routine: DeleteOperation, Step: "retire", TakesIDs: true},
}

// Step is one line of a plan.
type Step struct {
	Kind  string   `json:"step"`
	Flags []string `json:"flags,omitempty"`
	Class Class    `json:"needs"`
	Why   string   `json:"why"`
}

// Plan is a command line read as steps. It is built before the service is
// consulted, so it never depends on the carrier.
type Plan struct {
	Command string   `json:"command"`
	IDs     int      `json:"ids"`
	Steps   []Step   `json:"steps"`
	Unknown []string `json:"unknownFlags,omitempty"`

	flags []string
}

// BuildPlan reads command with the given flags (long names, no dashes) and
// ids positional resource ids as a plan. A flag with no rule is reported in
// Plan.Unknown and makes the plan unroutable.
func BuildPlan(command string, flags []string, ids int) (Plan, error) {
	c, ok := Commands[command]
	if !ok {
		return Plan{}, fmt.Errorf("no routing for %q: the routed commands are %s", command, strings.Join(CommandNames(), ", "))
	}
	p := Plan{Command: command, IDs: ids, flags: append([]string(nil), flags...)}
	base := Step{Kind: c.Step, Class: Primitive, Why: "the command itself: one " + c.Primitive}
	if c.Operation != "" {
		base.Class = Generic
		base.Why = "the command itself: one call of the standard library's " + c.Operation
	}
	if c.TakesIDs && ids > 1 {
		base.Kind = fmt.Sprintf("%s ×%d", c.Step, ids)
		base.Class = Generic
		base.Why = fmt.Sprintf("several ids are one request only through %s", c.Routine)
	}
	p.Steps = append(p.Steps, base)

	// Flags that share a rule share a line, in table order.
	type group struct {
		rule  Rule
		flags []string
	}
	var groups []*group
	byWhy := map[string]*group{}
	sorted := append([]string(nil), flags...)
	sort.Strings(sorted)
	for _, f := range sorted {
		r, ok := Rules[command][f]
		if !ok {
			p.Unknown = append(p.Unknown, f)
			continue
		}
		key := string(r.Class) + "|" + r.Step + "|" + r.Why
		g := byWhy[key]
		if g == nil {
			g = &group{rule: r}
			byWhy[key] = g
			groups = append(groups, g)
		}
		g.flags = append(g.flags, "--"+f)
	}
	for _, g := range groups {
		kind := g.rule.Step
		if kind == "" {
			kind = "client only"
		}
		p.Steps = append(p.Steps, Step{Kind: kind, Flags: g.flags, Class: g.rule.Class, Why: g.rule.Why})
	}
	return p, nil
}

// CommandNames is the routed commands, sorted.
func CommandNames() []string {
	names := make([]string, 0, len(Commands))
	for n := range Commands {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Route is what bd would send for a plan against one service: exactly one
// carrier, or a refusal.
type Route struct {
	// Carrier is the single request: a primitive name, "call <operation>",
	// or "as-built" for a service that hosts only bd's as-built package.
	Carrier string `json:"carrier,omitempty"`
	// With lists what the request carries beyond the bare primitive, and
	// what the choice rests on.
	With []string `json:"with,omitempty"`
	// Refused holds the reasons bd would not send the command; when it is
	// not empty, Carrier is empty and bd would exit 3.
	Refused []string `json:"refused,omitempty"`
}

// foldsIntoRoutine says the command's routine is a facade that carries
// everything the command can say (stdlib/create, stdlib/update), so two
// carriers, or an operation beside plain field writes, become the routine.
// The read and delete commands have no such facade: two carriers there have
// no single request.
func foldsIntoRoutine(command string) bool {
	return command == "create" || command == "update"
}

// Choose picks the carrier for p on a service with profile pr.
func Choose(p Plan, pr Profile) Route {
	c := Commands[p.Command]
	if len(p.Unknown) > 0 {
		return Route{Refused: []string{"no routing rule for " + dashed(p.Unknown) + " (a flag the table does not know)"}}
	}
	if pr.Model == ModelAsBuilt {
		return Route{Carrier: "as-built", With: []string{"the whole command through sys/packages/asbuilt, as today"}}
	}

	var refused, with, issue []string
	// carriers maps a carrier to the flags that need it.
	carriers := map[string][]string{}
	fieldWrites := 0
	for _, f := range p.flags {
		r := Rules[p.Command][f]
		flag := "--" + f
		carrier := r.Carrier
		switch r.Class {
		case ClientOnly:
			continue
		case NotPortable:
			refused = append(refused, fmt.Sprintf("%s has no BDP form: %s", flag, r.Why))
			continue
		case Projection:
			if !pr.IssueProjections {
				refused = append(refused, fmt.Sprintf("%s needs something the issue package does not project yet: %s", flag, r.Why))
				continue
			}
		case Issue:
			if r.Managed && pr.Model != ModelIssue {
				with = append(with, flag+" as a plain field (this service hosts no issue package, so nothing manages it)")
				carrier = ""
				fieldWrites++
			} else {
				issue = append(issue, flag)
			}
		case Primitive:
			if r.Step == "write fields" {
				fieldWrites++
			}
		}
		missing := ""
		for _, need := range r.Needs {
			if pr.Advertises(need) {
				if spelled := Spelling(f); p.Command == "list" && spelled != "" {
					// A shorthand flag: say the test it stands for.
					with = append(with, fmt.Sprintf("%s is --where '%s', as %s", flag, spelled, need))
				} else {
					with = append(with, flag+" as "+need)
				}
				continue
			}
			if r.Else == "" {
				missing = need
				break
			}
			carrier = r.Else
		}
		switch {
		case missing != "":
			refused = append(refused, fmt.Sprintf("%s needs %s, which this service does not advertise", flag, missing))
		case carrier == CarrierUndeclared:
			refused = append(refused, fmt.Sprintf("%s has no operation that can carry it yet: %s", flag, r.Why))
		case carrier != "":
			carriers[carrier] = append(carriers[carrier], flag)
		}
	}
	if c.TakesIDs && p.IDs > 1 {
		carriers[CarrierRoutine] = append(carriers[CarrierRoutine], fmt.Sprintf("%d ids", p.IDs))
	}
	// bd show reads the resource's relationships with it unless told not
	// to. That is part of the route, so the route says which way it went.
	if p.Command == "show" && p.IDs == 1 {
		set := map[string]bool{}
		for _, f := range p.flags {
			set[f] = true
		}
		switch {
		case set["no-relationships"] || (set["no-inbound"] && set["no-outbound"]):
		case !pr.Advertises(CapRelationships):
			with = append(with, "relationships not shown, and bd show says so: this service does not advertise "+CapRelationships)
		default:
			which := "inbound and outbound"
			if set["no-inbound"] {
				which = "outbound"
			} else if set["no-outbound"] {
				which = "inbound"
			}
			detail := "a reference to the far end of each"
			if pr.Advertises(CapRelationshipsFar) {
				detail = "the title, status and priority of the far end of each"
			}
			with = append(with, fmt.Sprintf("its %s relationships as %s, at most %d each way, with %s", which, CapRelationships, RelationshipLimit, detail))
		}
	}
	if len(refused) > 0 {
		return Route{Refused: refused}
	}

	names := sortedKeys(carriers)
	if c.Operation != "" {
		// The command is an operation. Its first request is the call; a
		// later page is a pull of the channel the call named.
		for _, f := range p.flags {
			if f == "cursor" {
				if !pr.Offers("pull") {
					return Route{Refused: []string{"a later page of a " + c.Operation + " is read with pull, which this service does not offer"}}
				}
				return Route{Carrier: "pull", With: append(with, "the channel and the cursor alone: the service keeps the expression and the order")}
			}
		}
		switch {
		case !pr.Offers("call"):
			return Route{Refused: []string{fmt.Sprintf("bd %s is the standard library's operation %s, reached with call, which this service does not offer", p.Command, c.Operation)}}
		case !pr.Reflect:
			return Route{Refused: []string{fmt.Sprintf("bd %s needs the standard library's operation %s, and this service has no reflect to say it offers one", p.Command, c.Operation)}}
		case !pr.reflectsStdlib(c.Operation):
			return Route{Refused: []string{fmt.Sprintf("bd %s needs the standard library's operation %s, which this service does not offer", p.Command, c.Operation)}}
		}
		with = append(with, "the reply holds the first rows, and a cursor for the rest only when more remain")
		return Route{Carrier: "call " + c.Operation, With: with}
	}
	if len(names) == 0 && p.Command == "list" && pr.ListAsOperation {
		// The trial: the same list, as an operation. It is one request,
		// as the primitive is.
		switch {
		case !pr.reflectsStdlib(ListOperation):
			return Route{Refused: []string{"the bdp.list-carrier setting asks for the standard library's list operation, which this service does not reflect"}}
		case !pr.Offers("call"):
			return Route{Refused: []string{"the standard library's list operation is reached with call, which this service does not offer"}}
		}
		with = append(with, "the reply holds the first rows, and names a channel only when more remain (a trial, gastownhall/bdp#804)")
		return Route{Carrier: CarrierListOperation, With: with}
	}
	if len(names) == 0 {
		if !pr.Offers(c.Primitive) {
			return Route{Refused: []string{fmt.Sprintf("this service does not offer %s", c.Primitive)}}
		}
		return Route{Carrier: c.Primitive, With: with}
	}
	if len(names) > 1 || (names[0] != CarrierRoutine && fieldWrites > 0) {
		if !foldsIntoRoutine(p.Command) {
			if len(names) > 1 {
				return Route{Refused: []string{fmt.Sprintf("no single request carries %s together", strings.Join(flagsOf(carriers, names), " and "))}}
			}
		} else {
			names = []string{CarrierRoutine}
		}
	}
	op := names[0]
	if op == CarrierRoutine {
		op = routineName(pr, c.Routine)
	}
	needing := flagsOf(carriers, sortedKeys(carriers))
	if p.Command == "update" && p.IDs > 1 && len(carriers) == 1 && len(carriers[CarrierRoutine]) == 1 && len(issue) == 0 {
		// Several ids and nothing else the primitive cannot carry: the same
		// patch for each, as one atomic batch (gastownhall/bdp#810). The
		// batch is in the standard library today; stdlib/update is not.
		switch {
		case pr.Reflect && pr.ReflectsStdlib(BatchOperation):
			return Route{Carrier: "call " + BatchOperation, With: append(with, "one patch for each id, in one atomic batch: all change or none")}
		case pr.Reflect && !pr.HasOperation(op):
			return Route{Refused: []string{fmt.Sprintf("for %s bd needs the operation %s, one patch for each id, or %s, and this service offers neither", strings.Join(needing, ", "), BatchOperation, op)}}
		}
	}
	if !pr.Reflect {
		refused := []string{fmt.Sprintf("for %s bd needs the operation %s, and this service has no reflect to say it offers one", strings.Join(needing, ", "), op)}
		for _, earlier := range earlierRoutineNames[op] {
			refused = append(refused, fmt.Sprintf("under an earlier name, bd needs the operation %s, and no reflect says it is offered either", earlier))
		}
		return Route{Refused: refused}
	}
	if !pr.HasOperation(op) {
		refused := []string{fmt.Sprintf("for %s bd needs the operation %s, which this service does not offer", strings.Join(needing, ", "), op)}
		for _, earlier := range earlierRoutineNames[op] {
			refused = append(refused, fmt.Sprintf("under an earlier name, bd needs the operation %s, which this service does not offer either", earlier))
		}
		return Route{Refused: refused}
	}
	if len(issue) > 0 && pr.Model != ModelIssue {
		return Route{Refused: []string{fmt.Sprintf("for %s bd needs the issue package, which this service does not host", strings.Join(issue, ", "))}}
	}
	with = append(with, "parameters not yet checked against "+op+"'s reflected signature")
	return Route{Carrier: "call " + op, With: with}
}

// earlierRoutineNames maps a routine to the names services offered it
// under before, newest first, each qualified by its package. getMany
// became showMany when Core renamed get to show (gastownhall/bdp#806); the
// stdlib draft named showMany and deleteMany showResources and
// deleteResources (gastownhall/bdp#820); and the facade became stdlib/show,
// /delete, /update and /create under bdp-cli §6.2's naming rule
// (gastownhall/bdp#739). updateResource and createResource were promised
// before stdlib took update and create, by the issue package's text.
var earlierRoutineNames = map[string][]string{
	ShowOperation:   {ShowResourcesOperation, ShowManyOperation, GetManyOperation},
	DeleteOperation: {DeleteResourcesOperation, DeleteManyOperation},
	UpdateOperation: {PackageStdlib + "/updateResource", PackageIssue + "/updateResource"},
	CreateOperation: {PackageStdlib + "/createResource", PackageIssue + "/createResource"},
}

// routineName is the qualified name bd calls routine under on pr: the
// newest name the service offers, or routine itself when it offers none of
// them, for the refusal to name. routine and its earlier names are each
// looked up in their own package, so a stdlib routine never resolves to an
// issue operation of the same bare name.
func routineName(pr Profile, routine string) string {
	for _, name := range append([]string{routine}, earlierRoutineNames[routine]...) {
		if pr.HasOperation(name) {
			return name
		}
	}
	return routine
}

func flagsOf(carriers map[string][]string, names []string) []string {
	var out []string
	for _, n := range names {
		out = append(out, carriers[n]...)
	}
	return out
}

func sortedKeys(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func dashed(flags []string) string {
	out := make([]string, len(flags))
	for i, f := range flags {
		out[i] = "--" + f
	}
	return strings.Join(out, ", ")
}
