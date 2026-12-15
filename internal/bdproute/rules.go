package bdproute

import "strings"

// Rules is the routing table: for each command, what each of its flags
// (long name, no dashes) adds to a plan. It is static, as bd's flags are;
// cmd/bd holds the test that every flag of the routed commands has a rule
// and every rule names a real flag.
//
// The classes and reasons are those of gastownhall/bdp#737's appendix.
var Rules = map[string]map[string]Rule{}

func add(command string, r Rule, flags string) {
	if Rules[command] == nil {
		Rules[command] = map[string]Rule{}
	}
	for _, f := range strings.Fields(flags) {
		if _, dup := Rules[command][f]; dup {
			panic("bdproute: two rules for " + command + " --" + f)
		}
		Rules[command][f] = r
	}
}

// Aliases maps a command's hidden alias flags to the flag each stands for.
// An alias has its flag's rule; it is kept apart so the totals count each
// behavior once.
var Aliases = map[string]map[string]string{}

func alias(command, hidden, flag string) {
	r, ok := Rules[command][flag]
	if !ok {
		panic("bdproute: alias of " + command + " --" + flag + ", which has no rule")
	}
	add(command, r, hidden)
	if Aliases[command] == nil {
		Aliases[command] = map[string]string{}
	}
	Aliases[command][hidden] = flag
}

const (
	readOne     = "read one"
	readSet     = "read set"
	writeFields = "write fields"
	guard       = "guard"
	retire      = "retire"
	annotate    = "annotate"
	relate      = "relate"
	act         = "act"
)

func init() {
	// show
	add("show", Rule{Class: ClientOnly, Why: "display, or how the id is spelled"},
		"id brief-deps comments-tail head local-time long short watch")
	add("show", Rule{Class: Primitive, Step: readOne, Needs: []string{"get.selector"}, Why: "expand=comments on the one get"},
		"include-comments")
	add("show", Rule{Class: Primitive, Step: readOne, Why: "leaves relationships, or one direction of them, off the one get"},
		"no-relationships no-inbound no-outbound")
	add("show", Rule{Class: Primitive, Step: readOne, Needs: []string{CapRelationships}, Why: "the inbound relationships clause on the one get, which bd show asks for by default"},
		"include-dependents")
	add("show", Rule{Class: Projection, Step: readOne, Needs: []string{"get.selector"}, Why: "expand of a computed children projection, which Issue does not declare yet"},
		"children")
	add("show", Rule{Class: Generic, Step: readSet, Carrier: PackageStdlib + "/graph", Why: "a reverse lookup or thread walk: the standard library's graph"},
		"refs thread")
	add("show", Rule{Class: Issue, Step: act, Carrier: CarrierUndeclared, Why: "the actor's active issue: claim state plus what this client last touched"},
		"current")
	add("show", Rule{Class: NotPortable, Why: "a Dolt commit; the portable form is ID@REV"},
		"as-of")

	// history
	add("history", Rule{Class: Primitive, Step: readOne, Why: "how many of the newest revisions to print: bd reads the whole history in its one revisions read and keeps the newest"},
		"limit")
	add("history", Rule{Class: NotPortable, Why: "the database's own audit events; a BDP service's history is the resource's revisions"},
		"events")

	// Output. Every routed command prints the service's answer in the
	// mode --output-mode names, as bd bdp does.
	for _, command := range []string{"show", "list", "create", "update", "delete", "history"} {
		add(command, Rule{Class: ClientOnly, Why: "how the answer is printed: text, markdown, json or raw"}, "output-mode")
	}

	// list
	add("list", Rule{Class: Primitive, Step: readSet, Why: "the next page of an earlier list: the cursor alone, since the filter, the order and the selector travel only on the first request"},
		"cursor")
	// Most of list's filter flags are shorthand for one test on one
	// property (listTests in where.go). Each needs the condition its test
	// becomes. --where is the general form: any test on any property.
	for _, kind := range []string{"compare", "matches", "has", "missing"} {
		add("list", Rule{Class: Primitive, Step: readSet, Needs: []string{"list.conditions." + kind}, Why: "one test on one property, a " + kind + " condition, which --where also says"},
			shorthandFlags(kind))
	}
	add("list", Rule{Class: Primitive, Step: readSet, Why: "any test on any property; each needs the condition it becomes"},
		"where")
	add("list", Rule{Class: Primitive, Step: readSet, Needs: []string{"list.conditions.compare"}, Why: "compare conditions that take more than the one value: a set, a type, a range, or a key with its value"},
		"status type exclude-type overdue spec id metadata-field")
	add("list", Rule{Class: Primitive, Step: readSet, Needs: []string{"list.conditions.has"}, Why: "a has condition on the metadata key named"},
		"has-metadata-key")
	add("list", Rule{Class: Projection, Step: readSet, Why: "compare on a wisp type, which no type in the issue package declares"},
		"wisp-type")
	add("list", Rule{Class: Projection, Step: readSet, Why: "contains, containsAny, excludes or missing, once labels projects values instead of references"},
		"label label-any exclude-label no-labels")
	add("list", Rule{Class: Projection, Step: readSet, Why: "compare or missing on a computed parent projection, which Issue does not declare yet"},
		"parent no-parent")
	add("list", Rule{Class: Primitive, Step: readSet, Why: "the limit, or lifting a default condition"},
		"limit all include-all-types include-ephemeral include-gates include-infra include-templates")
	add("list", Rule{Class: Primitive, Step: readSet, Needs: []string{"list.sort"}, Else: StdlibQueryOperation, Why: "list's sort where the service advertises it, else the standard library's query"},
		"sort reverse")
	add("list", Rule{Class: Primitive, Step: readSet, Why: "a selector omit, which bd applies to the answer itself when the service has no selector"},
		"brief skip-labels")
	add("list", Rule{Class: Primitive, Step: readSet, Needs: []string{"list.selector"}, Why: "expand=dependencies or expand=comments on the one list"},
		"deps format include-comments")
	add("list", Rule{Class: ClientOnly, Why: "display, and client-side guards"},
		"flat tree pretty long no-pager watch max-rows")
	add("list", Rule{Class: Generic, Step: readSet, Carrier: StdlibQueryOperation, Why: "an OR, or a pattern over each label: the standard library's query"},
		"empty-description label-pattern label-regex no-pinned")
	add("list", Rule{Class: Issue, Step: act, Carrier: PackageIssue + "/listReadyWork", Why: "readiness is the issue package's definition"},
		"ready")
	add("list", Rule{Class: NotPortable, Why: "Core pages by cursor only"},
		"offset")

	// create
	add("create", Rule{Class: Primitive, Step: writeFields, Why: "a member of create's body"},
		"title description design acceptance notes append-notes assignee priority estimate external-ref spec-id due defer context skills "+
			"metadata type mol-type wisp-type event-actor event-category event-payload event-target id")
	add("create", Rule{Class: Issue, Step: writeFields, Carrier: CarrierRoutine, Managed: true, Why: "a plain member for an open status; creating in a done status needs the close fields too"},
		"status")
	add("create", Rule{Class: ClientOnly, Why: "where the text comes from, what is printed, or a client-side preview"},
		"body-file design-file stdin allow-empty-description silent dry-run")
	add("create", Rule{Class: Generic, Step: writeFields, Carrier: CarrierUndeclared, Why: "one issue per heading is many creates in one request, and no operation takes them yet"},
		"file")
	add("create", Rule{Class: Generic, Step: annotate, Carrier: CarrierRoutine, Why: "label resources that need the new issue's id, in the same commit"},
		"labels")
	add("create", Rule{Class: Generic, Step: relate, Carrier: CarrierRoutine, Why: "edge resources that need the new issue's id, in the same commit"},
		"deps")
	add("create", Rule{Class: Generic, Step: relate, Carrier: CarrierUndeclared, Why: "many issues with edges among them: a batch whose items refer to each other (gastownhall/bdp#738)"},
		"graph")
	add("create", Rule{Class: Issue, Step: act, Carrier: CarrierUndeclared, Why: "child id derivation, label inheritance, a fan-out gate or template lint: the issue package names these create operations and declares none"},
		"parent no-inherit-labels waits-for waits-for-gate validate")
	add("create", Rule{Class: Issue, Step: act, Carrier: CarrierUndeclared, Why: "the storage class is set by the service in Core"},
		"ephemeral no-history storage-class")
	add("create", Rule{Class: NotPortable, Why: "repository routing, or a database-prefix override"},
		"repo force")

	// update
	add("update", Rule{Class: Primitive, Step: writeFields, Why: "one JSON Patch operation on the body or the metadata"},
		"title description design acceptance notes clear-notes priority estimate external-ref spec-id due type metadata set-metadata unset-metadata await-id")
	add("update", Rule{Class: Primitive, Step: guard, Why: "a JSON Patch test in the same patch"},
		"if-assignee if-status")
	add("update", Rule{Class: Primitive, Step: guard, Needs: []string{"patch.ifRevision"}, Why: "If-Match on the one patch"},
		"if-revision")
	add("update", Rule{Class: ClientOnly, Why: "where the text comes from"},
		"body-file design-file stdin allow-empty-description")
	add("update", Rule{Class: Generic, Step: writeFields, Carrier: CarrierRoutine, Why: "appending to a text field: JSON Patch cannot, and read-then-write is two requests"},
		"append-notes")
	add("update", Rule{Class: Generic, Step: annotate, Carrier: CarrierRoutine, Why: "label resources beside the issue, in the same commit"},
		"add-label remove-label set-labels")
	add("update", Rule{Class: Generic, Step: relate, Carrier: CarrierRoutine, Why: "an edge resource beside the issue, in the same commit"},
		"parent")
	add("update", Rule{Class: Issue, Step: writeFields, Carrier: CarrierRoutine, Managed: true, Why: "entering or leaving a done status is a close or a reopen"},
		"status")
	add("update", Rule{Class: Issue, Step: writeFields, Carrier: CarrierRoutine, Managed: true, Why: "a live claim makes the assignee lease behavior"},
		"assignee")
	add("update", Rule{Class: Issue, Step: writeFields, Carrier: CarrierRoutine, Managed: true, Why: "clearing a deferral restores readiness"},
		"defer")
	add("update", Rule{Class: Issue, Step: act, Carrier: PackageIssue + "/claimIssue", Why: "a claim lease"},
		"claim ttl")
	add("update", Rule{Class: Issue, Step: act, Carrier: CarrierRoutine, Why: "who closed the issue, or overriding a close guard"},
		"session force")
	add("update", Rule{Class: Issue, Step: act, Carrier: CarrierUndeclared, Why: "a storage class change; the storage class is set by the service in Core"},
		"ephemeral persistent no-history history")

	// delete
	add("delete", Rule{Class: Primitive, Step: retire, Needs: []string{"delete.dryRun"}, Why: "delete's own dryRun"},
		"dry-run")
	add("delete", Rule{Class: Primitive, Step: retire, Needs: []string{"delete.ifRevision"}, Why: "If-Match on the one delete"},
		"if-revision")
	add("delete", Rule{Class: Primitive, Step: retire, Why: "the confirmation gate, plus Core cascade=true: reap the edges that would otherwise block the delete"},
		"force")
	add("delete", Rule{Class: Issue, Step: act, Carrier: CarrierUndeclared, Why: "also delete the parent-child descendants; Core cascade reaps edges, never the issues at their far end"},
		"cascade")
	add("delete", Rule{Class: ClientOnly, Why: "where the ids come from"},
		"from-file")

	// query
	add("query", Rule{Class: Generic, Step: readSet, Why: "closed issues too: one test fewer in the call's predicate"},
		"all")
	add("query", Rule{Class: Generic, Step: readSet, Why: "the call's own limit: how many rows the reply holds"},
		"limit")
	add("query", Rule{Class: Generic, Step: readSet, Why: "the call's own sort"},
		"sort reverse")
	add("query", Rule{Class: Primitive, Step: readSet, Why: "the next page of an earlier query: one pull of its channel, by the channel and the cursor alone"},
		"cursor")
	add("query", Rule{Class: NotPortable, Why: "a position in a result is its cursor's; a count of rows to skip is not sent"},
		"offset")
	add("query", Rule{Class: ClientOnly, Why: "display, or a check of the expression that sends nothing"},
		"long parse-only output-mode")

	// export
	add("export", Rule{Class: Primitive, Step: readSet, Why: "leaves bd's default type tests off the one export's where: every resource, a true backup"},
		"all")
	add("export", Rule{Class: Primitive, Step: readSet, Why: "leaves the infrastructure types in: fewer tests in the one export's where"},
		"include-infra")
	add("export", Rule{Class: Primitive, Step: readSet, Why: "one test in the one export's where, written FIELD OP VALUE"},
		"where")
	add("export", Rule{Class: Primitive, Step: readSet, Needs: []string{"export.revisions"}, Why: "export's own revisions: every revision, not the current state"},
		"revisions")
	add("export", Rule{Class: Primitive, Step: readSet, Why: "export's own limit: how many records one answer holds"},
		"limit")
	add("export", Rule{Class: Primitive, Step: readSet, Why: "the next part of an earlier export: the cursor alone, since the filter travels only on the first request"},
		"cursor")
	add("export", Rule{Class: NotPortable, Why: "bd's own heuristic for test records, run over the local store"},
		"scrub")
	add("export", Rule{Class: NotPortable, Why: "who created an issue is in its provenance, which has no portable test yet"},
		"exclude-owner")
	add("export", Rule{Class: NotPortable, Why: "bd remember's records are the local store's own; on a service, --all exports whatever it holds"},
		"include-memories")
	add("export", Rule{Class: ClientOnly, Why: "accepted as the other routed commands take it, and changes nothing: an export is the service's own stream in every mode"},
		"output-mode")
	add("export", Rule{Class: ClientOnly, Why: "where the stream is written, or a note about a flag that is not sent"},
		"output verbose no-memories")

	// Hidden aliases.
	alias("list", "state", "status")
	alias("list", "filter-parent", "parent")
	alias("create", "label", "labels")
	for _, command := range []string{"create", "update"} {
		alias(command, "body", "description")
		alias(command, "message", "description")
		alias(command, "description-file", "body-file")
	}
	alias("update", "acceptance-criteria", "acceptance")
}
