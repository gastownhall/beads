// Contributed by gascity from bd-enterprise (internal/enterprise/httpstore/wire/handshake.go@49d1df2f6)
// to OSS beads under the MIT license.
package wire

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/issueops"
)

// APIVersion is the path major this client speaks. ContextResponse.api_version
// must equal it exactly: the wire is versioned by path, so a server answering
// anything else is a server this client cannot address at all.
const APIVersion = "v0"

// baselineOps are the five operations that dispatch WITHOUT a pre-flight.
//
// They exist in every v0 release — they are the first slice — so consulting
// capabilities before them buys nothing and costs a round trip on the hot
// work-distribution path. Their errors classify by problem code like everything
// else.
//
// claimIssue is first-slice too, but it is deliberately NOT here (ga-b8ddd.11).
// A claim is a WRITE, and the handshake carries the project-identity gate;
// exempting the claim let it land against a server whose identity no longer
// matched the workspace — a silent cross-project write. Forcing its handshake
// runs the gate before the claim, at the price of one round trip every other
// write already pays. issues.claim is first-slice on every v0 server, so the
// forced handshake never turns a working claim into a capability refusal.
var baselineOps = map[string]bool{
	OpHealth:        true,
	OpGetContext:    true,
	OpListReadyWork: true,
	OpListIssues:    true,
	OpGetIssue:      true,
}

// opCapability is the token each operation contributes to
// ContextResponse.capabilities. The two identity operations contribute none:
// liveness and the handshake itself are not gated by the list they publish.
//
// TestCapabilityTableMatchesTheServerRouteTable proves this table set-equal
// with the server's own, so an operation added upstream cannot arrive here
// unclassified.
var opCapability = map[string]string{
	OpHealth:            "",
	OpGetContext:        "",
	OpListReadyWork:     "ready.list",
	OpCountReadyWork:    "ready.count",
	OpGetStats:          "stats.get",
	OpListIssues:        "issues.list",
	OpQueryIssues:       "issues.query",
	OpGetIssue:          "issues.get",
	OpClaimIssue:        "issues.claim",
	OpCloseIssue:        "issues.close",
	OpReopenIssue:       "issues.reopen",
	OpUpdateIssue:       "issues.update",
	OpSweepIssues:       "issues.sweep",
	OpDeleteIssues:      "issues.delete",
	OpBatchCreateIssues: "issues.batchCreate",
	OpBatchCloseIssues:  "issues.batchClose",
	// The three operations the wire wave published while this client was being
	// built. They are CLASSIFIED, not wired: the client has no accessor behind
	// any of them yet, so its refusals stand — but an operation the server
	// advertises and this table does not know is one the pre-flight would dial
	// blind, which is the failure the set-equality gate exists to stop. The
	// tokens land here in the sync that absorbs the wave; the accessors land in
	// the client waves that follow.
	OpClaimNextIssue:          "issues.claimNext",
	OpReleaseIssue:            "issues.release",
	OpCountIssues:             "issues.count",
	OpCreateIssue:             "issues.create",
	OpApplyBatch:              "issues.batchApply",
	OpCompareAndSetMetadata:   "issues.casMetadata",
	OpListEvents:              "events.list",
	OpWatchEvents:             "events.watch",
	OpListSettings:            "config.list",
	OpGetSetting:              "config.get",
	OpSetSetting:              "config.set",
	OpUnsetSetting:            "config.unset",
	OpListDependencies:        "dependencies.list",
	OpListBlockingAnnotations: "dependencies.blocking",
	OpGetDependencyTree:       "dependencies.tree",
	OpCountDependencyEdges:    "dependencies.count",
	OpListRelatedIssues:       "issues.related",
	OpAddComment:              "issues.addComment",
	OpListDependencyCycles:    "dependencies.cycles",
	OpAddDependencies:         "dependencies.add",
	OpRemoveDependency:        "dependencies.remove",
	OpListMemories:            "memories.list",
	OpRememberMemory:          "memories.remember",
	OpGetMemory:               "memories.get",
	OpForgetMemory:            "memories.forget",
	// The batch read (upstream #7248) is CLASSIFIED, not wired, for the reason
	// the block above states: the server publishes it ahead of the accessor
	// that dials it, and the set-equality gate needs its token here first.
	OpBatchGetIssues: "issues.batchGet",
	// The stale-lease sweep, dialed by httpLeaseReclaimer. A server that
	// predates it does not advertise the token, so Preflight refuses locally
	// with a typed capability error instead of dialing a path the older server
	// would answer as a claim of an issue called ":reclaim".
	OpReclaimIssues: "issues.reclaim",
	// The lease refresh, dialed by httpHeartbeater. A server that predates it
	// does not advertise the token, so Preflight refuses locally with a typed
	// capability error rather than dialing a route the older server lacks.
	OpHeartbeatIssue: "issues.heartbeat",
	// The blocked listing, dialed by httpBlockedLister. A server that
	// predates it does not advertise the token, so Preflight refuses locally
	// with a typed capability error naming blocked.list rather than dialing a
	// route the older server lacks.
	OpListBlockedIssues: "blocked.list",
	// The advance-a-molecule role (molecule.go) dials it when served and
	// refuses before dialing when not; it never composes a client-side copy.
	OpAdvanceMolecule: "issues.advanceMolecule",
}

// CapProjectEnforce is the behavior capability the server advertises to announce
// per-request Bd-Project-Id enforcement, spelled exactly as httpapi's constant of
// the same name (held to it by TestProjectEnforceCapabilityMatchesTheServer).
// Unlike the per-operation tokens in opCapability it gates no route: it names a
// server-wide behavior, not an operation. The client does not consult it before
// stamping — the stamp is always sent and an older server simply ignores an
// unknown header — but it rides in the same ContextResponse.capabilities list, so
// the capability-union parity gate must account for it.
const CapProjectEnforce = "project.enforce"

// CapListSort is the behavior capability announcing that listIssues honors
// `sort` and `reverse`, spelled exactly as httpapi's constant of the same name
// (held to it by TestTheProjectIdentityVocabularyMatchesTheServer). Like
// CapProjectEnforce it gates no route — listIssues has its own operation token
// — it names a property of that operation, so it rides here rather than on
// opCapability.
//
// Nothing in this package reads it yet: the server surface ships first and the
// client that pushes a sort down follows. It is declared now because the
// capability-union parity gate compares this client's whole vocabulary with the
// server's, so the mirror is what makes the two land together.
const CapListSort = "issues.list.sort"

// CapCountScope is the behavior capability announcing that countIssues honors
// the four scope parameters `parent`, `no_parent`, `exclude_type` and
// `exclude_status` (upstream #7199), spelled exactly as httpapi's
// CapIssuesCountScope (held to it by TestTheProjectIdentityVocabularyMatchesTheServer).
// Like CapListSort it names parameters on an existing operation —
// issues.count is already countIssues' per-operation token — so it rides here
// rather than on opCapability.
//
// Nothing in this package reads it yet: the encoder table maps the four
// members (encode.countTable), and the count role client that dials
// countIssues is what must consult it — refusing LOCALLY with a typed
// capability error naming this token, before any network call, when a request
// populates ParentID, NoParent, ExcludeTypes or ExcludeStatus and the
// handshake snapshot does not advertise it (httpapi.CapIssuesCountScope's doc
// states that obligation and the downstream fallback it protects). It is
// declared now for the same reason CapListSort was: the capability-union
// parity gate compares this client's whole vocabulary with the server's.
const CapCountScope = "issues.count.scope"

// CapListSearch is the behavior capability announcing that listIssues honors
// `q`, `bd search`'s free text (issueops.ListRequest.Query), spelled exactly
// as httpapi's CapIssuesListSearch. The Reader's List reads it off the
// handshake snapshot and refuses a request that carries Query LOCALLY, with a
// typed capability error naming this token, when the server does not
// advertise it — so a search never dials a server that would answer
// `unknown_parameter`, and is never widened into the unsearched listing.
const CapListSearch = "issues.list.search"

// CapListNoAssignee, CapListTitle and CapListIDs are the behavior
// capabilities announcing that listIssues honors `no_assignee`, `title` and the
// repeatable `id` (`bd list --no-assignee`, `--title`, `--id`;
// issueops.ListRequest's NoAssignee, TitleSearch and IDFilter), spelled exactly
// as httpapi's CapIssuesListNoAssignee, CapIssuesListTitle and CapListIDs. The
// Reader's List reads them off the handshake snapshot and refuses a request
// carrying a member LOCALLY, with a typed capability error naming that
// member's token, when the server does not advertise it — never a round trip
// an older server answers `unknown_parameter`, never a wider listing than
// asked for.
const (
	CapListNoAssignee = "issues.list.noAssignee"
	CapListTitle      = "issues.list.title"
	CapListIDs        = "issues.list.ids"
)

// CapListFilters is the behavior capability announcing that listIssues honors
// the rest of `bd list`'s filter vocabulary — the updated/closed/defer/due
// bounds, the priority range, the text and external-ref matches, the label
// pattern/regex, the spec prefix, the type and status exclusions, the mol/wisp
// types and the empty-description, no-labels, no-parent, pinned, no-pinned,
// deferred and overdue predicates — spelled exactly as httpapi's
// CapIssuesListFilters. One token for the set: the members land in one server
// build. The Reader's List refuses a request carrying any of them LOCALLY,
// naming this token, when the server does not advertise it.
const CapListFilters = "issues.list.filters"

// CapBlockingIsBlocked is the behavior capability announcing that
// listBlockingAnnotations honors `is_blocked` (issueops.BlockingRequest.
// IncludeIsBlocked), spelled exactly as httpapi's
// CapDependenciesBlockingIsBlocked. The annotator refuses a request asking
// for the flag LOCALLY, with a typed capability error naming this token, when
// the server does not advertise it, so the IsBlockedBatch read never dials a
// server that would answer `unknown_parameter`.
const CapBlockingIsBlocked = "dependencies.blocking.isBlocked"

// CapBlockingIsBlockedColumn is the behavior capability announcing that
// listBlockingAnnotations honors `is_blocked_column`
// (issueops.BlockingRequest.IsBlockedColumn: each is_blocked is the stored
// column, not the external-dependency policy's flag), spelled exactly as
// httpapi's CapDependenciesBlockingIsBlockedColumn. The annotator refuses a
// request asking for the column LOCALLY, naming this token, when the server
// does not advertise it: an older server answers `unknown_parameter`, and
// dropping the member would pass the policy flag off as the column.
const CapBlockingIsBlockedColumn = "dependencies.blocking.isBlockedColumn"

// CapArrivalSeq is the behavior capability announcing `arrival_seq` on every
// Issue-shaped response (types.Issue.ArrivalSeq), spelled exactly as httpapi's
// CapIssuesArrivalSeq. It is build-level: whether rows are actually being
// stamped follows the workspace's journal activation, which events.list's 409
// events_journal_disabled reports.
const CapArrivalSeq = "issues.arrivalSeq"

// CapDeleteContainmentCascade is the behavior capability announcing that
// deleteIssues' `cascade` follows parent-child edges only (GH#6301), spelled
// exactly as httpapi's CapIssuesDeleteContainmentCascade. An older server
// answers the same `cascade` by deleting every transitive dependent, so
// deleter.go refuses a cascade — a preview included — locally with a typed
// capability error against a server that does not advertise it.
const CapDeleteContainmentCascade = "issues.delete.containmentCascade"

// CapBatchApplyLarge is the behavior capability announcing that issues.batchApply
// accepts a batch larger than the compiled-in floor (100 items), up to the
// raised ceiling (1000), spelled exactly as httpapi's constant of the same name
// (held to it by TestTheBatchCapVocabularyMatchesTheServer). Like CapListSort it
// names a property of an existing operation — issues.batchApply already has its
// own per-operation token in opCapability — rather than a route of its own, so
// it rides here.
//
// Preflight reads this one: a batch over 100 items refuses locally with a typed
// capability error BEFORE any network call unless the handshake snapshot
// advertises it, in which case the ceiling is 1000. The cap is never a bare
// compiled constant for that reason — it is always read off the snapshot this
// token gates.
const CapBatchApplyLarge = "issues.batchApplyLarge"

// CapSweepWispsPlane is the behavior capability announcing that sweepIssues
// accepts `tier: "wisps-plane"` — a third tier, wider than ephemeral or
// durable, that clears the whole wisps table plus any durable bead with no
// history row — spelled exactly as httpapi's constant of the same name (held
// to it by TestTheProjectIdentityVocabularyMatchesTheServer). sweeper.go's
// tier mapping checks this token before mapping issueops.SweepWispsPlane onto
// the wire, refusing locally with a typed capability error rather than
// dialing a server that would answer the value with invalid_value. See
// W-SweepRequest.ProtectLiveDependents and W-SweepRequest.Limit (encode/
// ledger.go) for the sibling S4 members retired the same way; the tier value
// itself carries no ledger row because it widens an existing enum rather
// than adding a request member.
const CapSweepWispsPlane = "issues.sweep.wispsPlane"

// CapSweepLiveDependents is the behavior capability announcing that
// sweepIssues honors SweepRequest.protect_live_dependents and answers
// SweepSkips.live_dependent, spelled exactly as httpapi's constant of the
// same name (held to it by TestTheProjectIdentityVocabularyMatchesTheServer).
// sweeper.go reads this token before sending the field, refusing locally with
// a typed capability error rather than silently dropping the protection
// against an older server. encode/ledger.go's W-SweepRequest.ProtectLiveDependents
// row records the S4 closure of what used to be a permanent refusal.
const CapSweepLiveDependents = "issues.sweep.liveDependents"

// CapSweepLimit is the behavior capability announcing that sweepIssues honors
// SweepRequest.limit and answers SweepResult.remaining, spelled exactly as
// httpapi's constant of the same name (held to it by
// TestTheProjectIdentityVocabularyMatchesTheServer). sweeper.go reads this
// token before sending the field, refusing locally with a typed capability
// error rather than silently running an unbounded sweep against an older
// server. encode/ledger.go's W-SweepRequest.Limit row records the S4 closure
// of what used to be a permanent refusal.
const CapSweepLimit = "issues.sweep.limit"

// CapSweepRetainIDs is the behavior capability announcing that sweepIssues
// honors SweepRequest.retain_ids (a sweep that retires every id it deletes
// with a permanent tombstone) and echoes SweepResult.retain_ids — and that
// every create on the server refuses a retired id with 410
// idempotency_expired. Spelled exactly as httpapi's CapIssuesSweepRetainIDs
// (held to it by TestCapabilityTableMatchesTheServerRouteTable). sweeper.go
// reads it before sending the member and refuses LOCALLY without it: a sweep
// that left the ids reusable is the one outcome a caller asking for retention
// must never get.
const CapSweepRetainIDs = "issues.sweep.retainIds"

// CapSweepRetainedTypes is the behavior capability announcing that
// sweepIssues holds back every candidate whose issue type the workspace's
// types.retained setting names unless the request sets retain_ids, and answers
// SweepSkips.retention_required. Spelled exactly as httpapi's
// CapIssuesSweepRetainedTypes (held to it by
// TestCapabilityTableMatchesTheServerRouteTable). It gates no request member,
// but it is the only guard against an older server: sweeper.go reads it before
// a plain sweep (no retain_ids), and against a server without it reads the
// workspace's types.retained first and refuses the sweep before the dial when
// the setting names a type (httpSweeper.refuseAnUnguardedPlainSweep). A
// retaining sweep does not consult it. A caller that relies on the protection
// (an orchestrator's doctor) also reads it to learn whether a plain sweep
// through this server can delete a retained bead without retiring its id.
const CapSweepRetainedTypes = "issues.sweep.retainedTypes"

// CapBatchApplyDepAddLineage is the behavior capability announcing that
// issues.batchApply's dep_add items accept `has_spawner` and `thread_id`,
// spelled exactly as httpapi's constant of the same name (held to it by
// TestCapabilityTableMatchesTheServerRouteTable). batchapplier.go reads this
// token before sending either field, refusing locally with a typed
// capability error rather than silently dropping graph lineage a caller
// asked to carry against an older server.
const CapBatchApplyDepAddLineage = "issues.batchApply.depAddLineage"

// CapIssuesUpdateAllowTemplate is the behavior capability announcing that
// updateIssue enforces the template read-only guard and accepts
// `allow_template` to stand it down, spelled exactly as httpapi's constant of
// the same name. Lifecycle.Update reads it from the cached handshake before
// the dial (applyTemplateGuardForServer): against a server without it, which
// predates the guard, the client refuses a template update itself on a
// pre-read and never sends `allow_template`. BatchApplier does not read it:
// an applyBatch `update` item gets no client-side check (its target resolves
// on the server), so through an older server it still edits a template
// (bd-jkp9v3).
const CapIssuesUpdateAllowTemplate = "issues.update.allowTemplate"

// CapIssuesUpdatePersistence is the behavior capability announcing that
// updateIssue accepts `patch.persistence` (issueops.IssuePatch.Persistence,
// the plane move behind `bd promote`). lifecycle.go sends the member only to
// a server advertising it, and refuses the move before the dial otherwise:
// there is no client-side fallback, because the move is one transaction on
// the server.
const CapIssuesUpdatePersistence = "issues.update.persistence"

// CapIssuesUpdateClaim is the behavior capability announcing that updateIssue
// accepts `claim` and resolves the claimed id on both planes (a wisp included),
// spelled exactly as httpapi's constant of the same name. Lifecycle.Update
// reads it from the cached handshake before the dial: with it, a claim rides
// updateIssue; without it, a claim alone goes to claimIssue (a wisp then
// refuses by name, W-ClaimRequest.Wisp) and a claim beside a patch, a guard, a
// force override or `allow_template` is refused before the dial with
// ErrUnsupported naming it.
const CapIssuesUpdateClaim = "issues.update.claim"

// CapIssuesUpdateForceClaimBlocked is the behavior capability announcing that
// updateIssue refuses a claim of an issue with a live local blocker (409
// `not_claimable` naming `claim` with a `blockers` member) and accepts
// `force_claim_blocked` as that refusal's bypass, spelled exactly as httpapi's
// constant of the same name. Lifecycle.Update reads it from the cached
// handshake before the dial: without it, the client cannot know the refusal's
// vocabulary, so it refuses a `force_claim_blocked` request before the dial
// with ErrUnsupported naming the member rather than send it to a server that
// would reject it as unknown — or worse, silently claim a blocked issue.
const CapIssuesUpdateForceClaimBlocked = "issues.update.forceClaimBlocked"

// CapIssuesCreateGates and CapIssuesUpdateGates are the behavior capabilities
// announcing the gate members, spelled exactly as
// httpapi's constants of the same names: await_type, await_id, timeout and
// waiters on createIssue and batchApply create items, and await_id and
// waiters on updateIssue's and batchApply update items' patch. The encoders
// send the members only to a server advertising the matching token, and
// refuse the request before the dial naming it otherwise
// (W-CreateRequest.Gates; the retired W-IssuePatch.AwaitID).
const (
	CapIssuesCreateGates = "issues.create.gates"
	CapIssuesUpdateGates = "issues.update.gates"
)

// CapIssuesUpdateLabelPrefixes is the behavior capability announcing that
// updateIssue's patch accepts `remove_label_prefixes` and an issues.batchApply
// update item's label patch accepts `remove_prefixes`
// (issueops.LabelPatch.RemovePrefixes, GH#5657), spelled exactly as httpapi's
// constant of the same name. lifecycle.go and batchapplier.go send a prefix
// removal only to a server advertising it, and refuse it before the dial
// otherwise; `bd set-state` reads it first (Store.ServesLabelPrefixPatch) and
// against an older server sends the exact labels it read instead.
const CapIssuesUpdateLabelPrefixes = "issues.update.labelPrefixes"

// CapIssuesUpdateClosedBySession is the behavior capability announcing that
// updateIssue's patch accepts `closed_by_session` (issueops.IssuePatch.
// ClosedBySession, OSS-4), spelled exactly as httpapi's constant of the same
// name. lifecycle.go sends it only to a server advertising it and refuses it
// before the dial otherwise; `bd update` reads it first
// (Store.ServesClosedBySessionPatch) and against an older server omits the
// session with a stderr notice instead. issues:batchApply's patch does not
// carry it under this token.
const CapIssuesUpdateClosedBySession = "issues.update.closedBySession"

// CapIssuesCreateDefaultPriority is the behavior capability announcing that
// the server stores the create default priority for an ABSENT `priority`
// member on issues.create, issues.batchCreate and issues.batchApply create
// items, spelled exactly as httpapi's constant of the same name. The create
// roles read it from the cached handshake before the dial: a server without it
// reads an absent priority as P0, so against it the client sends
// issueops.DefaultCreatePriority explicitly (pinCreateDefaultPriority).
const CapIssuesCreateDefaultPriority = "issues.create.defaultPriority"

// CapCloseAutoCloseMolecule is the behavior capability announcing that
// closeIssue and batchCloseIssues accept `auto_close_molecule` and answer
// the auto-closed root, spelled exactly as httpapi's
// CapIssuesCloseAutoCloseMolecule. lifecycle.go and batchcloser.go send the
// member only when this is advertised; against an older server a close that
// asks for it is refused before it is dialed with the typed capability
// error — never a silent drop, and never a second, client-side copy of the
// rule.
const CapCloseAutoCloseMolecule = "issues.close.autoCloseMolecule"

// CapBatchCloseClaimNext is the behavior capability announcing that
// batchCloseIssues accepts `claim_next` and answers `claimed_next`: the next
// claim made inside the batch close's own transaction. Spelled exactly as
// httpapi's CapBatchCloseClaimNext, and as the hosted and bd-enterprise servers
// advertise it, with the same members. It names the members, not the claim's
// order: bd serve claims in `priority` order, and a server that advertises it
// but predates its claim-order fix claims in `hybrid` order. batchcloser.go
// sends the member only when this is advertised; against an older server a
// ClaimNext is refused before it is dialed with the typed capability error,
// never dropped.
const CapBatchCloseClaimNext = "issues.batchClose.claimNext"

// CapExternalDependencies is the CONDITIONAL behavior capability announcing
// that the ready, claim and close operations of this server apply bd's
// external-dependency policy themselves, spelled exactly as httpapi's constant
// of the same name.
//
// It is not in behaviorCapabilities because it is not a property of the build:
// httpapi advertises it only when the serving process composed its roles
// through the policy layer (httpapi.Config.ExternalDependencyPolicy, which
// `bd serve` sets from its actual composition), so httpapi.Capabilities() —
// the build-level list the parity gate compares against — never contains it.
//
// The externaldeps decorator (internal/storage/externaldeps) wraps the http
// store the same as any local backend (cmd/bd/storage_chain.go), and consults
// storage.ExternalDependencyPolicyProber — which httpclient.Store implements
// by checking for this token in the handshake. Against a server that
// advertises it, every policy-bearing role is the http store's own, passed
// through untouched (claim-next stays the server's atomic operation). Only a
// server that does NOT advertise it — an older bd serve, or another server —
// gets client-side enforcement: the policy is never silently skipped merely
// because the store is remote.
const CapExternalDependencies = "policy.external_dependencies"

// ClientWireRevision is the wire shape this client was built to speak and
// decode, mirroring internal/httpapi/wire_revision.go's CurrentWireRevision.
// It is sent as the Bd-Wire-Revision request header on every request
// (Client.stampRequest), so a server whose own min_client_wire_revision has
// moved past it refuses with the typed wire_revision_unsupported problem
// (problem.go's WireRevisionUnsupportedError) instead of answering with a
// shape this build was never compiled to read. It doubles as the upper bound
// of the handshake gate below: nothing compiled against revision 2 can
// promise to decode a FUTURE, non-additive revision 3.
//
// S4 added SweepRequest.protect_live_dependents, SweepRequest.limit and a
// wisps-plane SweepRequest.tier value, none of which bumped
// CurrentWireRevision (internal/httpapi/wireshape's drift gate tracks a
// request-only member's enum widening as additive, not a wire break — see
// that package's Sides/widensAdditively), so this constant stays 2 too: a
// revision-2 client (this one, and the S2 client already on main) must keep
// talking to a revision-2 server rather than refusing it over a bump nothing
// here required.
const ClientWireRevision = 2

// ClientMinWireRevision is the oldest SERVER-reported wire_revision this
// client tolerates — the other half of DESIGN.txt sec 4's "Client rule":
// handshake once per Store and gate on api_version == "v0" AND wire_revision
// within [client_min, client_max]. It is 0, not 2, because a decoded 0 means
// only that the server omitted ContextResponse.wire_revision entirely: 0 and
// 1 are permanently retired values no server implementing the member will
// ever legitimately send (see that field's doc comment), and the one thing a
// server old enough to omit it can still do is answer revision/expected_version
// tokens as bare JSON integers rather than the decimal strings upstream #6053
// standardized — a shape this package tolerates on both halves of the wire:
// problem.go's legacyRevisionFields on the error path, and
// revision_tolerance.go's serverPredatesRevisionStrings on every success-path
// response type that carries a `revision` member. There is therefore nothing
// on the low end for this client to refuse.
const ClientMinWireRevision = 0

// checkWireRevision applies the handshake half of the Client rule to a decoded
// ContextResponse, returning the typed skew refusal when the server's wire
// shape falls outside what this client build can speak, or nil when it is
// safe to proceed.
//
// Two independent conditions trigger it: the server's own
// min_client_wire_revision already exceeds what this client declares (so
// every request would earn the same wire_revision_unsupported 400 the
// Bd-Wire-Revision header invites — refusing here spends no round trip
// learning what the handshake already answered), or the server's own
// wire_revision is past ClientWireRevision (a future, non-additive wire
// change this build predates). A decoded wire_revision of 0 never trips the
// second check on its own: per ClientMinWireRevision's doc, that is the
// "omitted" signal, not a value above range.
func (c *Client) checkWireRevision(body apigen.ContextResponse) error {
	switch {
	case body.MinClientWireRevision > ClientWireRevision:
		return &WireRevisionSkewError{
			ServerURL:             c.base.Redacted(),
			BdVersion:             stripControlRunes(body.BdVersion),
			ClientWireRevision:    ClientWireRevision,
			ServerWireRevision:    body.WireRevision,
			MinClientWireRevision: body.MinClientWireRevision,
		}
	case body.WireRevision > ClientWireRevision:
		return &WireRevisionSkewError{
			ServerURL:             c.base.Redacted(),
			BdVersion:             stripControlRunes(body.BdVersion),
			ClientWireRevision:    ClientWireRevision,
			ServerWireRevision:    body.WireRevision,
			MinClientWireRevision: body.MinClientWireRevision,
		}
	default:
		return nil
	}
}

// ErrWireRevisionSkew reports a handshake-time wire-shape mismatch this client
// cannot safely proceed past. See WireRevisionSkewError.
var ErrWireRevisionSkew = errors.New("bd serve speaks a wire revision this client does not")

// WireRevisionSkewError is DESIGN.txt sec 4's Client rule, violated: the
// server's wire shape is outside [ClientMinWireRevision, ClientWireRevision].
// It is raised by Handshake itself, from a 200 ContextResponse, which is what
// separates it from WireRevisionUnsupportedError (problem.go) — that one is
// the SERVER refusing a request with a 400 after reading this client's own
// declared Bd-Wire-Revision header; this one is the CLIENT declining to
// proceed after reading the server's.
type WireRevisionSkewError struct {
	ServerURL string
	BdVersion string
	// ClientWireRevision is this build's own declared revision.
	ClientWireRevision int
	// ServerWireRevision is the server's ContextResponse.wire_revision, decoded
	// as-is (0 means the server omitted the member; see ClientMinWireRevision).
	ServerWireRevision int
	// MinClientWireRevision is the server's ContextResponse.min_client_wire_revision.
	MinClientWireRevision int
}

func (e *WireRevisionSkewError) Error() string {
	if e.MinClientWireRevision > e.ClientWireRevision {
		return fmt.Sprintf("bd serve at %s (bd_version %s) requires a client wire revision of at least %d; this client speaks %d",
			e.ServerURL, e.BdVersion, e.MinClientWireRevision, e.ClientWireRevision)
	}
	return fmt.Sprintf("bd serve at %s (bd_version %s) speaks wire revision %d, newer than any shape this client build knows how to decode (max %d)",
		e.ServerURL, e.BdVersion, e.ServerWireRevision, e.ClientWireRevision)
}

func (e *WireRevisionSkewError) Unwrap() error { return ErrWireRevisionSkew }

// behaviorCapabilities mirrors the server's own behavior-token set (httpapi's
// behaviorCapabilities): the advertised tokens that name a server-wide behavior
// rather than an operation. TestCapabilityTableMatchesTheServerRouteTable proves
// union(opCapability tokens, this) set-equal with httpapi.Capabilities(), which is
// what makes the server change and this client change land together: the parity
// test goes red the moment one ships without the other.
var behaviorCapabilities = []string{
	CapProjectEnforce, CapBatchApplyLarge, CapListSort, CapCountScope,
	CapSweepWispsPlane, CapSweepLiveDependents, CapSweepLimit, CapSweepRetainIDs, CapSweepRetainedTypes,
	CapBatchApplyDepAddLineage, CapIssuesUpdateAllowTemplate, CapIssuesCreateDefaultPriority,
	CapCloseAutoCloseMolecule, CapBatchCloseClaimNext, CapListSearch,
	CapListNoAssignee, CapListTitle, CapListIDs, CapIssuesUpdatePersistence, CapBlockingIsBlocked, CapIssuesUpdateClaim,
	CapIssuesCreateGates, CapIssuesUpdateGates, CapListFilters,
	CapArrivalSeq, CapDeleteContainmentCascade, CapIssuesUpdateForceClaimBlocked, CapIssuesUpdateLabelPrefixes,
	CapIssuesUpdateClosedBySession,
	CapBlockingIsBlockedColumn,
}

// CapabilityFor reports the capability token gating op, and whether op is on
// this client's map at all. An operation with no token — liveness, the
// handshake — reports ("", true).
func CapabilityFor(op string) (string, bool) {
	token, ok := opCapability[op]
	return token, ok
}

// IsBaseline reports whether op dispatches without a capability pre-flight.
func IsBaseline(op string) bool { return baselineOps[op] }

// Snapshot is the parsed handshake: one ContextResponse and its capability list
// indexed for lookup.
type Snapshot struct {
	Context apigen.ContextResponse
	caps    map[string]struct{}
	// cached records a snapshot built from the cross-process ContextCache
	// rather than read from the server by this process.
	cached bool
}

// Cached reports whether the snapshot came from the cross-process context
// cache rather than from a read this process made.
func (s *Snapshot) Cached() bool { return s.cached }

// Has reports whether the server advertised token.
func (s *Snapshot) Has(token string) bool {
	_, ok := s.caps[token]
	return ok
}

// Capabilities is the advertised token list, sorted, as a copy.
func (s *Snapshot) Capabilities() []string {
	out := make([]string, 0, len(s.caps))
	for token := range s.caps {
		out = append(out, token)
	}
	slices.Sort(out)
	return out
}

type handshakeCache struct {
	mu   sync.Mutex
	snap *Snapshot
}

// Health drives the liveness probe. It is the one operation served with no
// credential, and it stays 200 while the database is wedged — so a green health
// check says the process is up and nothing more.
func (c *Client) Health(ctx context.Context) error {
	var out apigen.Health
	return c.Do(ctx, Request{Op: OpHealth, Method: http.MethodGet, Path: PathHealth}, &out)
}

// GetContext fetches the startup snapshot with no caching and no gates. Callers
// that want the process-wide, gated, identity-checked one want Handshake.
func (c *Client) GetContext(ctx context.Context) (apigen.ContextResponse, error) {
	var out apigen.ContextResponse
	err := c.Do(ctx, Request{Op: OpGetContext, Method: http.MethodGet, Path: PathContext}, &out)
	return out, err
}

// Handshake fetches the context once and caches it for the life of the client,
// applying the two gates that must not be skipped: api_version equality and, if
// the workspace recorded one, project identity.
//
// The fetch is lazy — it happens on the first post-baseline dispatch, not at
// open — so a `bd ready` against a server that serves only the baseline costs
// no extra round trip. A FAILED handshake is not cached: a server that was down
// when the first post-baseline command ran must not poison the rest of the
// process.
//
// With a ContextCache attached (UseContextCache), a body another process read
// recently stands in for the fetch, through the same gates; see ContextCache
// for what may and may not be answered from it.
func (c *Client) Handshake(ctx context.Context) (*Snapshot, error) {
	c.handshake.mu.Lock()
	defer c.handshake.mu.Unlock()
	if c.handshake.snap != nil {
		return c.handshake.snap, nil
	}
	key := c.resolveContextCacheKey(ctx)
	if snap := c.loadCachedHandshake(key); snap != nil {
		c.handshake.snap = snap
		return snap, nil
	}
	return c.liveHandshakeLocked(ctx, key)
}

// LiveHandshake is Handshake for a caller that needs the server's present
// answer: it never answers from the cross-process cache. A snapshot this
// process already read from the server is reused; one that came from the
// cache is replaced by a fresh read, which also refreshes the cache.
func (c *Client) LiveHandshake(ctx context.Context) (*Snapshot, error) {
	c.handshake.mu.Lock()
	defer c.handshake.mu.Unlock()
	if snap := c.handshake.snap; snap != nil && !snap.cached {
		return snap, nil
	}
	return c.liveHandshakeLocked(ctx, c.resolveContextCacheKey(ctx))
}

// HeldHandshake returns the snapshot this client holds without dialing, or
// nil before the first handshake. Snapshot.Cached reports whether it was
// borrowed from the cross-process cache.
func (c *Client) HeldHandshake() *Snapshot {
	c.handshake.mu.Lock()
	defer c.handshake.mu.Unlock()
	return c.handshake.snap
}

// liveHandshakeLocked reads and gates the context. The caller holds
// handshake.mu, which is what makes concurrent first handshakes one read, and
// passes the cache key it resolved before the read (nil for no cache).
//
// The body is stored only under the identity of the credential that fetched
// it. A read can outlive the credential it started with — a 401 refreshes the
// token and retries (Client.do), and a provider may rotate a token between
// RetryRead's attempts — so on success the identity is asked again, and a
// read across a change is not stored at all (the next process reads the
// server); the new identity is recorded for later invalidations.
//
// A failed read or gate drops the snapshot this client borrowed, if it holds
// one, so no later decision in this process is taken from the copy it was
// re-reading. It does not touch the disk entry on a failed READ (a transport
// error or a refusal says nothing about the server's capabilities, and the
// next process may borrow the entry again); a body that fails a GATE
// invalidates it.
func (c *Client) liveHandshakeLocked(ctx context.Context, key *contextCacheKey) (*Snapshot, error) {
	// The context read is a read: one a busy or rate-limiting server turned
	// away comes back, within RetryRead's bounds, rather than failing the
	// whole command over a Retry-After of a second.
	var body apigen.ContextResponse
	err := RetryRead(ctx, func() error {
		var err error
		body, err = c.GetContext(ctx)
		return err
	})
	if err != nil {
		c.dropBorrowedLocked()
		return nil, err
	}
	snap, err := c.gate(body)
	if err != nil {
		c.dropBorrowedLocked()
		// Whatever an earlier process cached for this server is now known to
		// be wrong.
		if key != nil {
			key.cache.Invalidate(key.identity)
		}
		return nil, err
	}
	c.handshake.snap = snap
	if key != nil && c.credentialUnchanged(ctx, key) {
		key.cache.Store(key.identity, body)
	}
	return snap, nil
}

// dropBorrowedLocked forgets a snapshot that came from the cross-process
// cache. The caller holds handshake.mu.
func (c *Client) dropBorrowedLocked() {
	if c.handshake.snap != nil && c.handshake.snap.cached {
		c.handshake.snap = nil
	}
}

// gate applies the handshake's gates to body and indexes its capabilities.
func (c *Client) gate(body apigen.ContextResponse) (*Snapshot, error) {
	if body.ApiVersion != APIVersion {
		return nil, c.relabel(&APIVersionError{ServerURL: c.base.Redacted(), Got: body.ApiVersion, Want: APIVersion})
	}
	// The Client rule's other half (DESIGN.txt sec 4), run right after the
	// api_version gate and before the identity gate: a server this client
	// cannot decode is not a server worth reporting a wrong-project diagnosis
	// against either, and api_version is the coarser, cheaper check of the two.
	if err := c.checkWireRevision(body); err != nil {
		return nil, err
	}
	if c.expectID != "" && body.ProjectId != c.expectID {
		// These three are server-controlled and end up in an error rendered to a
		// terminal — often through a per-id write sink (bd close/reopen/update)
		// that bypasses the CLI's display-layer strip — so their control runes are
		// removed at construction, the same source-layer strip mapProblem applies.
		// RepoRoot renders via %s (raw); Got and Database render via %q (already
		// escaped), stripped too so a future Error() change cannot reintroduce the
		// leak. Expected is the workspace's own pinned id, not server-controlled.
		//
		// repo_root is OPTIONAL on the wire, so the generated member is a pointer;
		// an absent one is the empty string here, which is exactly what Error()
		// already reads as "that server disclosed no root" (it omits the whole
		// parenthetical when Database and RepoRoot are both empty).
		return nil, c.relabel(&ProjectMismatchError{
			ServerURL: c.base.Redacted(),
			Expected:  c.expectID,
			Got:       stripControlRunes(body.ProjectId),
			Database:  stripControlRunes(body.Database),
			RepoRoot:  stripControlRunes(deref(body.RepoRoot)),
		})
	}

	caps := make(map[string]struct{}, len(body.Capabilities))
	for _, token := range body.Capabilities {
		caps[token] = struct{}{}
	}
	return &Snapshot{Context: body, caps: caps}, nil
}

// ServerContext is the handshake as the STORE's transport seam spells it: one
// gated, cached, identity-checked snapshot per process.
//
// It exists so a *Client satisfies that seam directly rather than through an
// adapter every build would have to write identically. The pointer is into the
// cache and the caller must treat it as read-only — the same rule Handshake's
// Snapshot carries, for the same reason.
func (c *Client) ServerContext(ctx context.Context) (*apigen.ContextResponse, error) {
	snap, err := c.Handshake(ctx)
	if err != nil {
		return nil, err
	}
	return &snap.Context, nil
}

// HandshakeContext is ServerContext together with whether the snapshot it
// answers from was borrowed from the cross-process context cache. Both come
// from ONE handshake snapshot, so a live re-read another goroutine makes in
// between cannot pair a borrowed body with a "live" flag. The body is a copy.
func (c *Client) HandshakeContext(ctx context.Context) (res *apigen.ContextResponse, borrowed bool, err error) {
	snap, err := c.Handshake(ctx)
	if err != nil {
		return nil, false, err
	}
	body := snap.Context
	return &body, snap.cached, nil
}

// HeldServerContext is the handshake this client already holds, without
// dialing (nil before the first one), and whether it was borrowed from the
// cross-process context cache rather than read by this process. The body is a
// copy. It is what lets every store sharing the client read the ONE handshake
// memo, so a live re-read made for any of them is seen by all.
func (c *Client) HeldServerContext() (res *apigen.ContextResponse, borrowed bool) {
	snap := c.HeldHandshake()
	if snap == nil {
		return nil, false
	}
	body := snap.Context
	return &body, snap.cached
}

// Preflight applies the two-speed policy to op, and is the call every dispatch
// site makes before building a request.
//
// A baseline operation returns immediately. Every other operation forces the
// handshake and checks its token, because an unrouted path on an older server
// answers a bare 404 that is INDISTINGUISHABLE from an entity's not_found — the
// version-skew signal would arrive spelled as "no such issue". Consulting the
// advertised list is the only way to tell the two apart, and it has to happen
// before the dial.
func (c *Client) Preflight(ctx context.Context, op string) error {
	token, known := CapabilityFor(op)
	if !known {
		return fmt.Errorf("no such v0 operation %q", op)
	}
	if IsBaseline(op) || token == "" {
		return nil
	}
	snap, err := c.Handshake(ctx)
	if err != nil {
		return err
	}
	if snap.Has(token) {
		return nil
	}
	if snap.cached {
		// Never refuse from a borrowed copy: the server may have gained the
		// capability since another process read it.
		if snap, err = c.LiveHandshake(ctx); err != nil {
			return err
		}
		if snap.Has(token) {
			return nil
		}
	}
	// BdVersion is server-controlled and reaches the case-2 taxonomy text AND a
	// per-id write sink that bypasses the display-layer strip, so its control runes
	// are removed at construction (Op and Capability are this client's own known
	// strings; Capabilities is a token-membership set, never rendered as free text).
	return &CapabilityError{
		Op:           op,
		Capability:   token,
		ServerURL:    c.base.Redacted(),
		BdVersion:    stripControlRunes(snap.Context.BdVersion),
		Capabilities: snap.Capabilities(),
	}
}

// ErrCapabilityAbsent reports that the server does not advertise the capability
// an operation needs.
var ErrCapabilityAbsent = errors.New("bd serve does not advertise the capability this operation needs")

// CapabilityError is the typed form of that refusal. It carries what the
// refusal taxonomy's case-2 text names — the server, its version, and the
// tokens it DOES advertise — so the rendering layer parses nothing.
type CapabilityError struct {
	Op           string
	Capability   string
	ServerURL    string
	BdVersion    string
	Capabilities []string
}

func (e *CapabilityError) Error() string {
	return fmt.Sprintf("bd serve at %s (bd_version %s) does not advertise capability %q, which %s requires",
		e.ServerURL, e.BdVersion, e.Capability, e.Op)
}

// Unwrap returns both arms, so a caller holding only a role interface can
// classify a version-skew refusal the same way as any other unsupported
// capability.
//
// errors.Is(err, ErrCapabilityAbsent) stays the precise diagnosis — this
// server, this token absent, this op — and errors.As(err, *issueops.ErrUnsupported)
// (equally storage.ErrUnsupported: both are the SAME aliased type, see
// beadserrors.ErrUnsupported) now also reaches it, because a backend that
// cannot serve an operation is exactly what a capability-absent server is from
// the caller's side of the role contract. The two are not in tension: the
// ledger-refusal twin of this (InexpressibleError, in package httpclient) earns
// its *storage.ErrUnsupported arm the same way, off a value this client itself
// decided to withhold rather than a server's version — Unwrap is what lets one
// errors.As site in a role catch both without caring which.
func (e *CapabilityError) Unwrap() []error {
	return []error{ErrCapabilityAbsent, &issueops.ErrUnsupported{Op: e.Op, Backend: "http", Capability: e.Capability}}
}

// NewCapabilityError builds the capability-absent refusal for a behavior the
// caller checked itself, off a handshake it already holds, rather than for an
// operation Preflight checked. The server-controlled version is stripped of
// control runes the way Preflight strips it, because the refusal reaches a
// terminal through sinks that bypass the display-layer strip.
func NewCapabilityError(op, token, serverURL string, ctx *apigen.ContextResponse) *CapabilityError {
	e := &CapabilityError{Op: op, Capability: token, ServerURL: serverURL}
	if ctx != nil {
		e.BdVersion = stripControlRunes(ctx.BdVersion)
		e.Capabilities = append([]string(nil), ctx.Capabilities...)
		slices.Sort(e.Capabilities)
	}
	return e
}

// ErrAPIVersion reports a server on a path major this client cannot address.
var ErrAPIVersion = errors.New("bd serve speaks a different api_version")

// APIVersionError names both versions, because neither alone tells an operator
// which side to move.
type APIVersionError struct {
	ServerURL string
	Got       string
	Want      string
	// Server names the kind of server in the error text; "" is bd serve.
	// A bdp client sets it (relabel), so its errors never say "bd serve".
	Server string
}

func (e *APIVersionError) Error() string {
	return fmt.Sprintf("%s at %s serves api_version %q; this client speaks %q", serverLabel(e.Server), e.ServerURL, e.Got, e.Want)
}

func (e *APIVersionError) Unwrap() error { return ErrAPIVersion }

// ErrInvalidProjectID reports that the workspace's pinned project id is not a
// value that can be sent as the Bd-Project-Id header on every request.
var ErrInvalidProjectID = errors.New("pinned project id is not a valid header value")

// InvalidProjectIDError is the loud refusal New raises when the pinned project id
// cannot be stamped. The id comes from the workspace's sidecar, recorded by
// `bd connect`, and it is stamped on EVERY request — so a corrupt one is caught
// once, at open, rather than skipped (which would leave the workspace unenforced)
// or deferred to a per-request transport failure. The offending value is rendered
// %q so its own bad bytes — the reason it is invalid — cannot inject into the
// error text on its way to a terminal.
type InvalidProjectIDError struct {
	ServerURL string
	ProjectID string
}

func (e *InvalidProjectIDError) Error() string {
	return fmt.Sprintf("the project id %q pinned for the workspace connected to bd serve at %s is not a valid %s header value; re-run bd connect to re-record the workspace's identity from its sidecar",
		e.ProjectID, e.ServerURL, ProjectIDHeader)
}

func (e *InvalidProjectIDError) Unwrap() error { return ErrInvalidProjectID }

// ErrProjectMismatch reports that the server owns a different workspace.
var ErrProjectMismatch = errors.New("bd serve owns a different workspace")

// ProjectMismatchRecovery is the one action that resolves a wrong-server
// mismatch: point the workspace back at the server that owns it. There is no
// local database to reconcile — bd doctor and bd bootstrap have nothing to fix
// on an http workspace — so reconnecting IS the whole recovery. It is exported
// so cmd/bd's pre-write identity check can render the same guidance the
// post-baseline read path already surfaces (design D1/D6) without restating the
// string in a second place that could drift.
const ProjectMismatchRecovery = "re-run bd connect against the server that owns this workspace"

// ProjectMismatchError is the wrong-server diagnostic. It names both project
// ids AND the server's own database and repo root, because "the ids differ" does
// not tell an operator WHICH wrong server answered — and on a shared host that
// is the whole question.
type ProjectMismatchError struct {
	// Server names the kind of server in the error text; "" is bd serve.
	// A bdp client sets it (relabel), so its errors never say "bd serve".
	Server    string
	ServerURL string
	Expected  string
	Got       string
	Database  string
	RepoRoot  string
}

func (e *ProjectMismatchError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s at %s owns project %q, but this workspace expects %q", serverLabel(e.Server), e.ServerURL, e.Got, e.Expected)
	if e.Database != "" || e.RepoRoot != "" {
		fmt.Fprintf(&b, " (that server serves database %q from %s)", e.Database, e.RepoRoot)
	}
	b.WriteString("; " + ProjectMismatchRecovery)
	return b.String()
}

func (e *ProjectMismatchError) Unwrap() error { return ErrProjectMismatch }

// BatchTooLargeError is a locally-refused issues:batchApply plan: the item
// count exceeds issueops.MaxApplyBatchItems, the absolute ceiling every v0
// server enforces regardless of capability (internal/httpapi's
// maxApplyBatchItems). ApplyBatch (writes.go) raises it before any network
// call — never dialing a plan this large — the same way Preflight never
// dials an operation the server has not advertised. It lives here rather
// than beside ApplyBatch because every exported method in writes.go is swept
// by TestEveryOperationMethodRoutesThroughTheSharedDispatch as an operation
// dispatch method; this type's two methods are not one.
//
// It unwraps to issueops.ErrValidation, the sentinel a server's own 400 on
// the same oversized plan would classify as, had the request been allowed to
// reach it.
type BatchTooLargeError struct {
	Op        string
	ServerURL string
	Count     int
	Limit     int
}

func (e *BatchTooLargeError) Error() string {
	return fmt.Sprintf("%s: a plan of %d items exceeds the %d-item ceiling bd serve at %s enforces; split it into requests of %d or fewer",
		e.Op, e.Count, e.Limit, e.ServerURL, e.Limit)
}

func (e *BatchTooLargeError) Unwrap() error { return issueops.ErrValidation }
