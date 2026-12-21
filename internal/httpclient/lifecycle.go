// Contributed by gascity from bd-enterprise (internal/enterprise/httpstore/lifecycle.go@49d1df2f6)
// to OSS beads under the MIT license.
package httpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/encode"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage"
	storageops "github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// httpLifecycle serves issueops.Lifecycle WHOLE (design D8 row 16): Create over
// POST createIssue, Update over PATCH updateIssue, and Close and Reopen over
// their custom methods.
//
// It was PARTIAL until the create landed: POST /v0/beads/issues was deliberately
// left free on the wire when issues:batchCreate chose a custom method, and
// upstream #5483 filled it with the single create this role now dials.
type httpLifecycle struct {
	store *Store
	wire  WriteWire
}

var _ issueops.Lifecycle = (*httpLifecycle)(nil)

// Create dials POST /v0/beads/issues.
//
// The whole request maps but for two members, and both refuse rather than
// dropping: IDPrefix where it would act on an explicit, unforced id, which the
// server publishes no member for on purpose (W-CreateRequest.IDPrefix), and
// every member of the issue outside the wire's twenty-four (W-CreateRequest.Issue)
// — save a CreatedBy that names the actor, which the server's create role
// defaults to on its own (issueops.PreparePublicCreateRequest). A create that reported success having silently dropped the
// storage class, the molecule type or the creation time is a row the caller
// believes they wrote and did not.
//
// The four gate members of those twenty-four are carried only to a server
// advertising issues.create.gates; against any other the create refuses
// before the dial naming the token (Store.requireCapabilityBeforeDial).
//
// The RESPONSE is the row as stored — the minted id, the defaulted status, the
// persisted timestamps — so nothing here echoes the request back.
func (l *httpLifecycle) Create(ctx context.Context, req issueops.CreateRequest) (result issueops.CreateResult, err error) {
	// Write-side parity with reads: decorates a bare *encode.RefusedError —
	// however deeply createBody/refuseUnwirableCreateIssue/createEdge nested it
	// inside an "Issue.%s:"/"dependencies[%d]:" prefix — into
	// *InexpressibleError so errors.As(err, &unsupported) reaches
	// *storage.ErrUnsupported, same as inexpressible does for a read role. The
	// original composite message (including that prefix) is preserved in the
	// decorated error's own text.
	defer func() { err = l.store.inexpressible("Lifecycle.Create", err) }()
	if err := requireActor(req.Actor); err != nil {
		return issueops.CreateResult{}, err
	}
	body, err := createBody(req)
	if err != nil {
		return issueops.CreateResult{}, err
	}
	if issueCarriesGates(req.Issue) {
		if err := l.store.requireCapabilityBeforeDial(ctx, wire.OpCreateIssue, wire.CapIssuesCreateGates); err != nil {
			return issueops.CreateResult{}, err
		}
	}
	if err := l.store.pinCreateDefaultPriority(ctx, &body.Priority); err != nil {
		return issueops.CreateResult{}, err
	}

	issue, err := l.wire.CreateIssue(ctx, body)
	if err != nil {
		err = gateFieldRefusal(err)
		// The wire's already_exists carries `param: "id"` and no id, because the
		// request already said it — the same argument the problem mapper's
		// target makes for the conflicts it rebuilds. Putting the caller's own
		// id back is what lets `bd create --id X` say WHICH id is taken, the way
		// a local backend's refusal does. Nothing else about the refusal is
		// recomposed: the sentinel and the server's detail are its own.
		if req.Issue != nil && req.Issue.ID != "" && errors.Is(err, issueops.ErrAlreadyExists) {
			return issueops.CreateResult{}, fmt.Errorf("%s: %w", req.Issue.ID, err)
		}
		// The same for a retired id: the 410 names the member, not the id, so
		// the typed refusal gets the caller's own id back.
		var expired *issueops.IdempotencyExpiredError
		if req.Issue != nil && errors.As(err, &expired) && expired.ID == "" {
			expired.ID = req.Issue.ID
		}
		return issueops.CreateResult{}, err
	}
	return issueops.CreateResult{Issue: issue}, nil
}

// createBody projects the role's request onto the wire's flat create body.
//
// FLAT is the shape that makes this operation different from every other write
// here: the issue's own members are top-level members of the request rather than
// a nested document, so this function is the only place the two vocabularies
// meet and the allowlist below is the whole of it.
func createBody(req issueops.CreateRequest) (apigen.CreateIssueRequest, error) {
	if req.Issue == nil {
		return apigen.CreateIssueRequest{}, invalid("a create names no issue")
	}
	if len(req.Issue.Comments) > 0 || len(req.Issue.Dependencies) > 0 {
		// The ROLE's own rule, not a wire divergence: edges are supplied through
		// the request's own Dependencies, where their direction can be stated,
		// and a create has no way to supply comments at all. A local backend
		// refuses this too.
		return apigen.CreateIssueRequest{}, invalid(
			"Issue carries comments or dependencies; supply edges through the request's own Dependencies")
	}
	if req.IDPrefix != "" && req.Issue.ID != "" && !req.ForceIDPrefix {
		// Refused only where the override would ACT. The role reads it for one
		// thing — checking an explicit id it was not told to force — so a create
		// that mints its id, or forces one, asks the server for nothing it cannot
		// do. `bd create` sends the workspace's prefix on every create, and an
		// unconditional refusal would refuse every create in a workspace whose
		// config.yaml names one.
		return apigen.CreateIssueRequest{}, refuse(encode.OpCreateIssue, "W-CreateRequest.IDPrefix")
	}
	if err := refuseUnwirableIssueMembers(req.Issue, req.Actor, encode.OpCreateIssue, "W-CreateRequest.Issue"); err != nil {
		return apigen.CreateIssueRequest{}, err
	}

	issue := req.Issue
	priority, err := wirePriority(issue.Priority, req.DefaultPriority)
	if err != nil {
		return apigen.CreateIssueRequest{}, err
	}
	body := apigen.CreateIssueRequest{Actor: req.Actor, Title: issue.Title, Priority: priority}

	setItemString(&body.Id, issue.ID)
	setItemString(&body.Description, issue.Description)
	setItemString(&body.Design, issue.Design)
	setItemString(&body.AcceptanceCriteria, issue.AcceptanceCriteria)
	setItemString(&body.Notes, issue.Notes)
	setItemString(&body.Status, string(issue.Status))
	setItemString(&body.IssueType, string(issue.IssueType))
	setItemString(&body.Assignee, issue.Assignee)
	setItemString(&body.Owner, issue.Owner)
	setItemString(&body.Sender, issue.Sender)
	setItemString(&body.ParentId, req.ParentID)
	if issue.ExternalRef != nil {
		// Sent THROUGH the pointer rather than through setItemString: this is
		// the one text member the role models as nullable, so a set-but-empty
		// ref stores the empty string where an absent one stores NULL, and
		// collapsing the two would drop a state the caller can observe.
		ref := *issue.ExternalRef
		body.ExternalRef = &ref
	}
	if issue.EstimatedMinutes != nil {
		minutes := *issue.EstimatedMinutes
		body.EstimatedMinutes = &minutes
	}
	body.DueAt = copyTime(issue.DueAt)
	body.DeferUntil = copyTime(issue.DeferUntil)
	if len(issue.Labels) > 0 {
		labels := append([]string(nil), issue.Labels...)
		body.Labels = &labels
	}
	if len(issue.Metadata) > 0 {
		// The blob travels as the bytes the caller sent, applyDepAddItem's rule:
		// the role is the single definition of what the metadata plane accepts,
		// and a second parse here would be a second definition.
		//
		// WELL-FORMEDNESS is a different question from acceptance, and it is
		// this layer's: bytes that are not JSON at all cannot go on a JSON wire,
		// and letting them through would surface as a marshal fault at the
		// transport where the role promises ErrValidation.
		if err := requireJSON("Issue.Metadata", issue.Metadata); err != nil {
			return apigen.CreateIssueRequest{}, err
		}
		body.Metadata = append(apigen.MetadataValue(nil), issue.Metadata...)
	}
	// The four booleans are sent only when TRUE. Each selects something — a
	// plane, an inheritance, a bypass — so an explicit false is the default said
	// twice, and `ephemeral` and `no_history` are mutually exclusive on the
	// wire, which a pair of explicit falses would not trip but a pair of
	// explicit trues would.
	setItemBool(&body.Ephemeral, issue.Ephemeral)
	setItemBool(&body.NoHistory, issue.NoHistory)
	setGateMembers(issue, &body.AwaitType, &body.AwaitId, &body.Timeout, &body.Waiters)
	setItemBool(&body.InheritLabelsFromParent, req.InheritLabelsFromParent)
	setItemBool(&body.ForceIdPrefix, req.ForceIDPrefix)

	if len(req.Dependencies) > 0 {
		edges := make([]apigen.CreateIssueDependency, 0, len(req.Dependencies))
		for i, dep := range req.Dependencies {
			edge, err := createEdge(i, dep)
			if err != nil {
				return apigen.CreateIssueRequest{}, err
			}
			edges = append(edges, edge)
		}
		body.Dependencies = &edges
	}
	if req.WaitsFor != nil {
		gate := apigen.CreateIssueWaitsFor{SpawnerId: req.WaitsFor.SpawnerID}
		setItemString(&gate.Gate, req.WaitsFor.Gate)
		body.WaitsFor = &gate
	}
	return body, nil
}

// createEdge projects one requested edge onto createIssue's own edge, which
// carries `reverse` and `metadata` where batchCreateIssues' does not — a create
// has an id for a target to point back at, and a batch item has none.
func createEdge(index int, dep issueops.CreateDependency) (apigen.CreateIssueDependency, error) {
	where := func(err error) error { return fmt.Errorf("dependencies[%d]: %w", index, err) }
	switch {
	case dep.TargetID == "":
		return apigen.CreateIssueDependency{}, where(invalid("target_id is required"))
	case dep.Type == "":
		return apigen.CreateIssueDependency{}, where(invalid("type is required"))
	case dep.ThreadID != "":
		return apigen.CreateIssueDependency{}, where(refuse(encode.OpCreateIssue, "W-CreateDependency.ThreadID"))
	}
	edge := apigen.CreateIssueDependency{TargetId: dep.TargetID, Type: string(dep.Type)}
	setItemBool(&edge.Reverse, dep.Reverse)
	if dep.Metadata != "" {
		if err := requireJSON("metadata", []byte(dep.Metadata)); err != nil {
			return apigen.CreateIssueDependency{}, where(err)
		}
		edge.Metadata = apigen.MetadataValue(dep.Metadata)
	}
	return edge, nil
}

// requireJSON refuses a raw blob that is not JSON, before it can become a
// request body.
//
// It is NOT a judgment about the metadata plane's vocabulary — that belongs to
// the role, which is why the blob travels verbatim — only about whether these
// bytes can be sent at all. Without it a malformed blob fails inside
// json.Marshal and reaches the caller as a transport fault, where every role
// contract promises a deterministic validation failure.
func requireJSON(member string, raw []byte) error {
	if !json.Valid(raw) {
		return invalid("%s is not valid JSON", member)
	}
	return nil
}

// createCarriedIssueMembers is the wire's create vocabulary: the twenty-four
// members of apigen.CreateIssueRequest that describe the issue itself, keyed by
// the types.Issue field each one carries.
//
// It is the ALLOWLIST half of refuse-not-drop for this operation. What it does
// not name is refused, and there is no third arm — see refuseUnwirableIssueMembers.
//
// The last four, the gate members, are carried only to a server that
// advertises issues.create.gates. Against any other the
// create refuses before the dial naming the token (issueCarriesGates and
// Store.requireCapabilityBeforeDial), so they are never dropped: they are
// carried or the request does not leave.
var createCarriedIssueMembers = map[string]string{
	"ID":                 "id",
	"Title":              "title",
	"Description":        "description",
	"Design":             "design",
	"AcceptanceCriteria": "acceptance_criteria",
	"Notes":              "notes",
	"Status":             "status",
	"Priority":           "priority",
	"IssueType":          "issue_type",
	"Assignee":           "assignee",
	"Owner":              "owner",
	"EstimatedMinutes":   "estimated_minutes",
	"ExternalRef":        "external_ref",
	"DueAt":              "due_at",
	"DeferUntil":         "defer_until",
	"Sender":             "sender",
	"Metadata":           "metadata",
	"Labels":             "labels",
	"Ephemeral":          "ephemeral",
	"NoHistory":          "no_history",
	"AwaitType":          "await_type",
	"AwaitID":            "await_id",
	"Timeout":            "timeout",
	"Waiters":            "waiters",
}

// issueCarriesGates reports whether a create names any gate member, in the
// same terms setGateMembers sends them: the request needs
// issues.create.gates exactly when the body would carry one.
func issueCarriesGates(issue *issueops.Issue) bool {
	return issue != nil && (issue.AwaitType != "" || issue.AwaitID != "" || issue.Timeout != 0 || len(issue.Waiters) > 0)
}

// setGateMembers writes the four gate members of a create body, each only
// when populated, so an empty waiter list is absent rather than []: a create
// has no list to clear, while a patch must spell its clear (setGatePatch).
// The values travel as given: the bounds (await_type <= 32,
// await_id <= 255, the waiter list's JSON <= one TEXT column, timeout >= 0)
// are the role's (issueops.ValidateGateFields) and the server answers a
// breach with a 400 naming the member, so a second copy of them here would
// only be a second definition. Timeout travels in NANOSECONDS, the encoding
// Issue.timeout reads back, and the waiter list verbatim (duplicates kept:
// deduplicating is the caller's).
func setGateMembers(issue *issueops.Issue, awaitType, awaitID **string, timeout **int64, waiters **[]string) {
	setItemString(awaitType, issue.AwaitType)
	setItemString(awaitID, issue.AwaitID)
	if issue.Timeout != 0 {
		nanos := int64(issue.Timeout)
		*timeout = &nanos
	}
	if len(issue.Waiters) > 0 {
		list := append([]string(nil), issue.Waiters...)
		*waiters = &list
	}
}

// setItemBool writes an optional wire boolean, leaving it absent when the caller
// asked for nothing. The pointer addresses a local copy, never the caller's field.
func setItemBool(dest **bool, value bool) {
	if !value {
		return
	}
	v := value
	*dest = &v
}

// copyTime detaches an optional timestamp from the caller's request, so nothing
// downstream can be surprised by a value the caller still holds a pointer to.
func copyTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	v := *value
	return &v
}

// Update dials PATCH updateIssue.
//
// Everything hard about it is the PATCH shape, and it is hard for one reason:
// on this operation PRESENCE is the signal and an explicit null is the CLEAR, so
// "omitted" and "set to nothing" are different requests. issueops.Field carries
// that distinction; apigen.IssuePatchBody cannot — its members are pointers with
// `omitempty`, which collapses a nil clear into an absent member — so the body
// is built as an ordered document here and the wire marshals it verbatim.
//
// Refuse-not-drop governs every member the wire's issuePatchMembers list
// excludes, and every UpdateRequest member with no wire counterpart. A dropped
// patch member is an edit the caller believes landed; a dropped precondition is
// a conditional write turned unconditional. Both are the failure class the
// divergence ledger exists to make impossible.
//
// A CLAIM rides the same request (upstream #6890): `claim` is a top-level
// member beside the patch, so a claim alone, a claim with a patch and a claim
// with a version guard are each ONE updateIssue call, claimed and patched in
// one transaction by the same role the direct route runs, resolved on both
// planes (a wisp included), and answered with the post-write `revision` like
// every other update. That is what a server advertising
// wire.CapIssuesUpdateClaim serves, and the token is read from the cached
// handshake BEFORE the dial (claimWithoutUpdateClaim): against a server without
// it a claim alone goes to claimIssue (claimOnlyUpdate) and a claim beside
// anything else is refused, naming the token, without a dial.
func (l *httpLifecycle) Update(ctx context.Context, req issueops.UpdateRequest) (result issueops.UpdateResult, err error) {
	// Write-side parity with reads: decorates a bare *encode.RefusedError —
	// however deeply refuseUnwirableUpdateMembers/encodeIssuePatch/
	// refuseExcludedPatchMembers nested it, and transitively covering
	// claimOnlyUpdate's own refusals since every one of its returns flows back
	// through this method's single call site — into *InexpressibleError so
	// errors.As(err, &unsupported) reaches *storage.ErrUnsupported, same as
	// inexpressible does for a read role.
	defer func() { err = l.store.inexpressible("Lifecycle.Update", err) }()
	if err := requireActor(req.Actor); err != nil {
		return issueops.UpdateResult{}, err
	}
	if err := requireID("issue id", req.IssueID); err != nil {
		return issueops.UpdateResult{}, err
	}
	if err := refuseUnwirableUpdateMembers(req); err != nil {
		return issueops.UpdateResult{}, err
	}

	patch, err := encodeIssuePatch(req.Patch)
	if err != nil {
		return issueops.UpdateResult{}, err
	}
	if len(patch) == 0 && !req.Claim {
		// The server answers a 400 for an empty patch — except beside `claim`,
		// where the claim is the write — and so does the local role's own
		// validation. Saying it here keeps a write that writes nothing off the
		// wire entirely.
		return issueops.UpdateResult{}, invalid("update names no field to write")
	}

	if err := l.requirePersistenceMove(ctx, req); err != nil {
		return issueops.UpdateResult{}, err
	}
	if patchCarriesGates(req.Patch) {
		if err := l.store.requireCapabilityBeforeDial(ctx, wire.OpUpdateIssue, wire.CapIssuesUpdateGates); err != nil {
			return issueops.UpdateResult{}, err
		}
	}
	if patchCarriesLabelPrefixes(req.Patch) {
		if err := l.store.requireCapabilityBeforeDial(ctx, wire.OpUpdateIssue, wire.CapIssuesUpdateLabelPrefixes); err != nil {
			return issueops.UpdateResult{}, err
		}
	}
	if req.Patch.ClosedBySession.Set {
		if err := l.store.requireCapabilityBeforeDial(ctx, wire.OpUpdateIssue, wire.CapIssuesUpdateClosedBySession); err != nil {
			return issueops.UpdateResult{}, err
		}
	}
	// Read BEFORE the `claim` fallback below: a force_claim_blocked request
	// cannot ride claimIssue (the fallback serves a claim ALONE, and the
	// member would be refused as unknown there), so a server that predates
	// the member gets the refusal here rather than a dial that would only
	// skew-400 — or, through a server that predates the REFUSAL too, a claim
	// of a blocked issue nobody meant to allow.
	if req.ForceClaimBlocked {
		if err := l.store.requireCapabilityBeforeDial(ctx, wire.OpUpdateIssue, wire.CapIssuesUpdateForceClaimBlocked); err != nil {
			return issueops.UpdateResult{}, err
		}
	}
	if req.Claim {
		// A claim alone has a down-level route (claimWithoutUpdateClaim); a
		// claim beside anything else is refused without the token, so that
		// absence is confirmed against the server first.
		use := toChooseRoute
		if !isClaimOnlyUpdate(req) {
			use = toRefuse
		}
		served, err := l.store.servesCapability(ctx, wire.CapIssuesUpdateClaim, use)
		if err != nil {
			return issueops.UpdateResult{}, err
		}
		if !served {
			return l.claimWithoutUpdateClaim(ctx, req)
		}
	}

	req, guardBorrowed, err := l.applyTemplateGuardForServer(ctx, req)
	if err != nil {
		return issueops.UpdateResult{}, err
	}

	flags := updateFlags(req)
	// The template guard was skipped on a borrowed "present": say
	// allow_template:false out loud, so a server rolled back below the token
	// refuses it rather than editing a template (silentCapabilities).
	flags.AllowTemplateExplicit = guardBorrowed
	res, err := l.wire.UpdateIssue(ctx, req.IssueID, req.Actor, patch, updateGuards(req), flags)
	if err != nil {
		return issueops.UpdateResult{}, gateFieldRefusal(err)
	}
	// The stitch releaser.go documents: types.Issue.RowVersion is `json:"-"`, so
	// the decoded row carries no token and updateIssue publishes the post-write
	// revision as a sibling member. Riding it back onto Issue.RowVersion is what
	// lets a guarded read-modify-write compose its next ExpectedVersion from the
	// result rather than paying a Get to re-read a token the write already answered.
	issue := res.Issue
	if issue.RowVersion, err = parseRevision("updateIssue", res.Revision); err != nil {
		return issueops.UpdateResult{}, err
	}
	return issueops.UpdateResult{Issue: &issue, Changed: res.Changed}, nil
}

// updateGuards carries the request's three compare-and-set preconditions onto
// the wire.
//
// EVERY ONE IS A POINTER ON BOTH SIDES AND THE COPY IS A NIL CHECK, which is the
// whole implementation and is the point: a zero value is a REQUEST on all three
// — `expected_version` 0 is a token the migration-0054 backfill really wrote,
// and an empty `expected_assignee` is the guard that says "only if nobody holds
// it" — so absent has to stay absent. No sentinel is encoded here, in either
// direction.
//
// The pointers address LOCAL copies, so nothing downstream can be surprised by
// a value the caller still holds.
func updateGuards(req issueops.UpdateRequest) wire.UpdateGuards {
	var guards wire.UpdateGuards
	guards.ExpectedVersion = revisionGuard(req.ExpectedVersion)
	if req.ExpectedStatus != nil {
		status := string(*req.ExpectedStatus)
		guards.ExpectedStatus = &status
	}
	if req.ExpectedAssignee != nil {
		assignee := *req.ExpectedAssignee
		guards.ExpectedAssignee = &assignee
	}
	return guards
}

// updateFlags carries the claim and the four force overrides onto the wire.
// The wire sends each only when true, so a request that sets none of them is
// byte-identical to one built before any of them was carried.
func updateFlags(req issueops.UpdateRequest) wire.UpdateFlags {
	return wire.UpdateFlags{
		Claim:                 req.Claim,
		ForceAssigneeTransfer: req.ForceAssigneeTransfer,
		ForceClaimBlocked:     req.ForceClaimBlocked,
		ForceClosePolicy:      req.ForceClosePolicy,
		ForceNotesOverwrite:   req.ForceNotesOverwrite,
		AllowTemplate:         req.AllowTemplate,
	}
}

// claimWithoutUpdateClaim is the claim against a server that does not
// advertise wire.CapIssuesUpdateClaim — one that predates `claim` on
// updateIssue (upstream #6890) and answers the member with the skew 400, or a
// build that serves it untokened. The handshake decides; the client never
// dials updateIssue with a claim to find out.
//
// A claim ALONE is exactly claimIssue's request (isClaimOnlyUpdate), so it
// goes there (claimOnlyUpdate): an ordinary issue is claimed as before, and a
// wisp, which claimIssue's role excludes, refuses by name
// (W-ClaimRequest.Wisp). A claim beside a patch, a guard, a force override or
// AllowTemplate is refused before the dial with ErrUnsupported naming the
// token, rather than split into claimIssue then updateIssue (a caller could
// observe the issue claimed but not patched) or sent to a server that would
// 400 it.
//
// The template read-only guard runs HERE, on a pre-read, whatever the
// handshake says about wire.CapIssuesUpdateAllowTemplate: that token means
// updateIssue guards templates, and this route never dials updateIssue.
// claimIssue's role has no template check (bd-jkp9v3), so without this read
// a claim alone would claim a template, which Update refuses on every other
// route. Any other row goes on to claimIssue as before (a wisp to its refusal
// by name), and so does an id the pre-read cannot find: claimIssue's
// not-found is the one to report.
func (l *httpLifecycle) claimWithoutUpdateClaim(ctx context.Context, req issueops.UpdateRequest) (issueops.UpdateResult, error) {
	if !isClaimOnlyUpdate(req) {
		return issueops.UpdateResult{}, l.store.unsupportedCapability("Lifecycle.Update", wire.CapIssuesUpdateClaim)
	}
	before, err := l.store.GetIssue(ctx, req.IssueID)
	switch {
	case errors.Is(err, storage.ErrNotFound):
	case err != nil:
		return issueops.UpdateResult{}, err
	default:
		if err := storageops.AuthorizeTemplateUpdate(before, req); err != nil {
			return issueops.UpdateResult{}, err
		}
	}
	return l.claimOnlyUpdate(ctx, req)
}

// requirePersistenceMove refuses, before anything is dialed, an update that
// moves the row between planes (IssuePatch.Persistence: `bd promote`, `bd
// update --persistent`) against a server that does not advertise
// wire.CapIssuesUpdatePersistence. Such a server refuses `patch.persistence`
// as an unknown parameter, and the move is one transaction on the server, so
// there is no client-side fallback: the refusal is the typed capability error
// naming the token (*wire.CapabilityError, which unwraps to
// *storage.ErrUnsupported with Capability set), never a dropped member and a
// "no change" answer.
func (l *httpLifecycle) requirePersistenceMove(ctx context.Context, req issueops.UpdateRequest) error {
	if !req.Patch.Persistence.Set {
		return nil
	}
	// The case-2 text names the server and the token, so `bd promote`
	// against an older server says what to upgrade rather than only that the
	// operation is unsupported. It unwraps to *storage.ErrUnsupported with
	// Capability set, like every other capability refusal.
	return l.store.requireCapabilityBeforeDial(ctx, wire.OpUpdateIssue, wire.CapIssuesUpdatePersistence)
}

// requireCapabilityBeforeDial refuses, before anything is dialed, a write
// that needs a behavior token the cached handshake does not advertise. The
// refusal is the typed capability error naming the token
// (*wire.CapabilityError, which unwraps to *storage.ErrUnsupported with
// Capability set), never a dropped member: a server without the token answers
// the member as an unknown parameter at best.
//
// A snapshot borrowed from the cross-process context cache is confirmed
// against the server before it refuses (servesCapability).
func (s *Store) requireCapabilityBeforeDial(ctx context.Context, op, token string) error {
	served, err := s.servesCapability(ctx, token, toRefuse)
	if err != nil {
		return err
	}
	if served {
		return nil
	}
	return wire.NewCapabilityError(op, token, s.target.String(), s.cachedSnapshot())
}

// patchCarriesGates reports whether a patch names a gate member (await_id,
// waiters), which both patch documents carry only to a server advertising
// issues.update.gates.
func patchCarriesGates(patch issueops.IssuePatch) bool {
	return patch.AwaitID.Set || patch.Waiters.Set
}

// patchCarriesLabelPrefixes reports whether a patch names a prefix removal
// (LabelPatch.RemovePrefixes, GH#5657), which both patch documents carry only
// to a server advertising issues.update.labelPrefixes. It is the encoders' own
// condition: they send a non-empty list and omit an empty one. An older server
// answers the member with its unknown-member 400, and dropping it would leave
// the old values of the dimension beside the new one, so the client refuses
// instead.
func patchCarriesLabelPrefixes(patch issueops.IssuePatch) bool {
	return len(patch.Labels.RemovePrefixes) > 0
}

// ServesLabelPrefixPatch implements storage.LabelPrefixPatchProber from the
// handshake: whether this server takes LabelPatch.RemovePrefixes
// (issues.update.labelPrefixes). `bd set-state` asks before it writes its
// event, and against a server that does not sends the exact labels it read.
func (s *Store) ServesLabelPrefixPatch(ctx context.Context) (bool, error) {
	return s.servesCapability(ctx, wire.CapIssuesUpdateLabelPrefixes, toChooseRoute)
}

var _ storage.LabelPrefixPatchProber = (*Store)(nil)

// ServesClosedBySessionPatch implements storage.ClosedBySessionPatchProber
// from the handshake: whether this server's updateIssue takes
// `closed_by_session` (issues.update.closedBySession). `bd update --status
// closed` asks before it builds the patch, and against a server that does not
// omits the session and says so on stderr.
func (s *Store) ServesClosedBySessionPatch(ctx context.Context) (bool, error) {
	return s.servesCapability(ctx, wire.CapIssuesUpdateClosedBySession, toChooseRoute)
}

var _ storage.ClosedBySessionPatchProber = (*Store)(nil)

// gateFieldRefusal rebuilds the role's *issueops.GateFieldError from the 400
// a gate member past its bound earns. The server answers the role's refusal
// as invalid_argument / invalid_value with `param` naming the member at its
// level (await_type, patch.waiters, items[2].create.timeout,
// items[0].update.patch.await_id), so the member is read off that typed
// coordinate and never off the prose. The problem itself stays in the chain,
// so errors.Is still reaches its sentinel and a batch refusal still becomes
// its *issueops.ItemError (applyBatchRefusal reads through the wrapper).
func gateFieldRefusal(err error) error {
	var problem *wire.ProblemError
	if !errors.As(err, &problem) || problem.Code != "invalid_argument" || problem.Reason != "invalid_value" {
		return err
	}
	param := problem.Param
	if rest, ok := strings.CutPrefix(param, "items["); ok {
		end := strings.Index(rest, "].")
		if end < 0 {
			return err
		}
		param = rest[end+2:]
	}
	for _, level := range []string{"create.", "update.patch.", "patch."} {
		if rest, ok := strings.CutPrefix(param, level); ok {
			param = rest
			break
		}
	}
	switch param {
	case issueops.GateFieldAwaitType, issueops.GateFieldAwaitID, issueops.GateFieldTimeout, issueops.GateFieldWaiters:
	default:
		return err
	}
	return &gateFieldProblem{
		field:   &issueops.GateFieldError{Field: param, Detail: problem.Detail},
		problem: err,
	}
}

// gateFieldProblem carries both the rebuilt *issueops.GateFieldError and the
// problem it was read from, and reads as the problem.
type gateFieldProblem struct {
	field   *issueops.GateFieldError
	problem error
}

func (e *gateFieldProblem) Error() string   { return e.problem.Error() }
func (e *gateFieldProblem) Unwrap() []error { return []error{e.field, e.problem} }

// setGatePatch writes the two gate members of a patch document. Presence
// alone decides, as on assignee: an empty await_id CLEARS it, and a set
// waiter list is a WHOLE-VALUE replacement whose nil or empty value clears
// it. The clear travels as the empty array, because neither member is
// nullable and a nil []string marshals to null.
func setGatePatch(out map[string]any, patch issueops.IssuePatch) {
	setString(out, "await_id", patch.AwaitID)
	if patch.Waiters.Set {
		out["waiters"] = append([]string{}, patch.Waiters.Value...)
	}
}

// applyTemplateGuardForServer decides, BEFORE the dial and from the cached
// handshake, how the template read-only guard (storage
// issueops.AuthorizeTemplateUpdate) reaches the server this request goes to.
//
// A server advertising wire.CapIssuesUpdateAllowTemplate enforces the guard in
// the update's own transaction and accepts `allow_template`, so req goes out
// as is. A server without the token predates both: it would edit a template
// for any caller, and it refuses `allow_template` as an unknown parameter. So
// against it the client runs the same rule itself, on a pre-read of the row —
// the refusal `bd update` and `bd assign` always made before dialing — and
// clears AllowTemplate, which that server has no guard to stand down. A row
// the pre-read cannot find goes out unchanged: the server's own not-found
// answer is the one to report.
//
// borrowed reports that the guard was left to the server on the word of a
// snapshot borrowed from the cross-process context cache. The caller then
// sends `allow_template` explicitly (wire.UpdateFlags.AllowTemplateExplicit),
// so a server that has since lost the token refuses the request visibly
// instead of applying it to a template; a request made on a live answer is
// unchanged.
func (l *httpLifecycle) applyTemplateGuardForServer(ctx context.Context, req issueops.UpdateRequest) (_ issueops.UpdateRequest, borrowed bool, _ error) {
	// Stripping a stand-down on "absent" is not an encoding choice: a server
	// that has since gained the token reads the stripped request as a guarded
	// edit and refuses it. So that absence is confirmed live first.
	use := toChooseRoute
	if req.AllowTemplate {
		use = toRefuse
	}
	served, borrowed, err := l.store.servesCapabilityFrom(ctx, wire.CapIssuesUpdateAllowTemplate, use)
	if err != nil {
		return req, false, err
	}
	if served {
		return req, borrowed, nil
	}
	if req.AllowTemplate {
		req.AllowTemplate = false
		return req, false, nil
	}
	before, err := l.store.GetIssue(ctx, req.IssueID)
	if errors.Is(err, storage.ErrNotFound) {
		// GetIssue answers a miss with ErrNotFound, like the local stores.
		return req, false, nil
	}
	if err != nil {
		return req, false, err
	}
	return req, false, storageops.AuthorizeTemplateUpdate(before, req)
}

// Close dials POST issues/{id}:close.
func (l *httpLifecycle) Close(ctx context.Context, req issueops.CloseRequest) (issueops.CloseResult, error) {
	if err := requireActor(req.Actor); err != nil {
		return issueops.CloseResult{}, err
	}
	if err := requireID("issue id", req.IssueID); err != nil {
		return issueops.CloseResult{}, err
	}

	body := closeBody(req.Actor, req.Reason, req.Session, req.Force)
	body.ExpectedVersion = revisionGuard(req.ExpectedVersion)
	// AutoCloseMolecule rides the member only where the server advertises it;
	// elsewhere the close is refused before it is dialed (molecule.go).
	if err := l.store.requireAutoCloseMolecule(ctx, "IssueLifecycle.Close", req.AutoCloseMolecule); err != nil {
		return issueops.CloseResult{}, err
	}
	if req.AutoCloseMolecule {
		autoClose := true
		body.AutoCloseMolecule = &autoClose
	}
	res, err := l.wire.CloseIssue(ctx, req.IssueID, body)
	if err != nil {
		return issueops.CloseResult{}, err
	}
	// The stitch releaser.go documents; an idempotent re-close carries the current
	// token too, so a close-then-reopen chain composes its next ExpectedVersion here.
	issue := res.Issue
	if issue.RowVersion, err = parseRevision("closeIssue", res.Revision); err != nil {
		return issueops.CloseResult{}, err
	}
	result := issueops.CloseResult{
		Issue:              &issue,
		Changed:            !res.AlreadyClosed,
		OpenChildren:       res.OpenChildren,
		AutoClosedMolecule: res.AutoClosedMolecule,
	}
	if res.MoleculeAutoCloseRefusal != nil {
		result.MoleculeAutoCloseRefusal = *res.MoleculeAutoCloseRefusal
	}
	return result, nil
}

// Reopen dials POST issues/{id}:reopen.
func (l *httpLifecycle) Reopen(ctx context.Context, req issueops.ReopenRequest) (result issueops.ReopenResult, err error) {
	// Write-side parity with reads: decorates a bare *encode.RefusedError into
	// *InexpressibleError so errors.As(err, &unsupported) reaches
	// *storage.ErrUnsupported, same as inexpressible does for a read role.
	defer func() { err = l.store.inexpressible("Lifecycle.Reopen", err) }()
	if err := requireActor(req.Actor); err != nil {
		return issueops.ReopenResult{}, err
	}
	if err := requireID("issue id", req.IssueID); err != nil {
		return issueops.ReopenResult{}, err
	}
	if req.Provenance != "" {
		return issueops.ReopenResult{}, refuse(encode.OpReopenIssue, "W-ReopenRequest.Provenance")
	}

	body := apigen.ReopenIssueRequest{Actor: req.Actor, ExpectedVersion: revisionGuard(req.ExpectedVersion)}
	if req.Reason != "" {
		body.Reason = &req.Reason
	}
	res, err := l.wire.ReopenIssue(ctx, req.IssueID, body)
	if err != nil {
		return issueops.ReopenResult{}, err
	}
	// The stitch releaser.go documents; a recovery flow that reopens and then
	// re-closes composes its next ExpectedVersion from this token.
	issue := res.Issue
	if issue.RowVersion, err = parseRevision("reopenIssue", res.Revision); err != nil {
		return issueops.ReopenResult{}, err
	}
	return issueops.ReopenResult{Issue: &issue, Changed: !res.AlreadyOpen}, nil
}

// revisionGuard spells a row-version precondition for the wire.
//
// The Go contract holds the token as an int64 (types.Issue.RowVersion, the
// request's ExpectedVersion) and the wire carries it as a decimal STRING
// (upstream #6053: the token spans the full 64-bit range and a JSON number
// would be rounded past 2^53 by any IEEE-754-double consumer, so the server
// refuses a bare number on `expected_version` with a 400). types.RevisionToken
// is the one spelling of that encoding and this is the one place the client
// applies it on the way out.
//
// NIL STAYS NIL and 0 becomes "0": the token is opaque and compared for
// equality alone, and 0 is one a row really holds — the migration-0054 backfill
// wrote it — so an absent guard and a guard on zero are different requests.
// Every verb that publishes the member goes through here, so there is one place
// the rule can be read and one place it could be broken.
func revisionGuard(version *int64) *string {
	if version == nil {
		return nil
	}
	token := types.RevisionToken(*version)
	return &token
}

// parseRevision reads the `revision` a write answered with back to the int64
// the Go contract carries, revisionGuard's inverse.
//
// The member is required on every response that publishes it, and the server
// spells it with types.RevisionToken, so ParseRevisionToken accepts exactly what
// a conforming server emits. A token it cannot read is a server this client
// cannot follow, reported the way the package reports every other malformed
// answer (a batch-apply result of the wrong arity, a count with no `groups`):
// as a plain error naming bd serve, the operation and the member, rather than
// stitching 0 onto the row — 0 is a real token and the corruption would only
// surface as a precondition_failed on the NEXT request.
func parseRevision(op, token string) (int64, error) {
	version, err := types.ParseRevisionToken(token)
	if err != nil {
		return 0, fmt.Errorf("%s: bd serve answered a `revision` this client cannot read as a token (%q): %w", op, token, err)
	}
	return version, nil
}

// closeBody builds the close request. The three optional members are pointers on
// the wire, and an omitted one is not the same as an empty one: the server
// distinguishes "no reason supplied" from an explicit null, which it refuses.
func closeBody(actor, reason, session string, force bool) apigen.CloseIssueRequest {
	body := apigen.CloseIssueRequest{Actor: actor}
	if reason != "" {
		body.Reason = &reason
	}
	if session != "" {
		body.Session = &session
	}
	if force {
		body.Force = &force
	}
	return body
}

// claimOnlyUpdate is the claim a server without wire.CapIssuesUpdateClaim
// can still serve: a claim and nothing else, dialed as claimIssue through the
// Claimer role. Update reaches it only through claimWithoutUpdateClaim, and
// only for a claim-only request (isClaimOnlyUpdate) — claimIssue's own request
// is `{actor}` alone (see apigen.ClaimRequest), so a claim-only UpdateRequest
// IS that request, and anything beside the claim would be dropped by it.
//
// That keeps `bd update <id> --claim --json` — gc's exclusive claim path —
// working against an older bd serve. The two roles' result shapes line up
// member for member (Issue, Changed): same-actor re-claim is the idempotent
// Changed=false Claimer already promises, and a foreign holder or an
// ineligible status is the same *issueops.ClaimConflictError updateIssue's
// claim raises.
//
// What this route cannot match, it says. claimIssue answers the bare row
// (issueops/claimer.go's ClaimResult doc, pinned against the Claimer role
// directly by TestServedClaimerClaimsAnUnassignedOpenIssueAndAnswersTheBareRow),
// where updateIssue answers the hydrated one, so the LABELS and CreatedBy are
// read back below for CommandUpdateMutation's shared `bd update --json`
// renderer — the hydration is composed HERE rather than by widening Claimer's
// promise, which backend/conformance's ClaimerFixture suite holds every backend
// to. claimIssue also carries no `revision`, so the result's RowVersion stays
// unset rather than borrowing the follow-up read's token: that read is a second
// snapshot, and a token from it could postdate a write this claim never saw,
// arming a guard that should have missed. And claimIssue excludes the wisp
// plane, so a wisp id refuses by name (W-ClaimRequest.Wisp).
func (l *httpLifecycle) claimOnlyUpdate(ctx context.Context, req issueops.UpdateRequest) (issueops.UpdateResult, error) {
	claimer, err := l.store.IssueClaimer()
	if err != nil {
		return issueops.UpdateResult{}, err
	}
	res, err := claimer.Claim(ctx, issueops.ClaimRequest{Actor: req.Actor, IssueID: req.IssueID})
	if err != nil {
		// claimIssue excludes wisps (issueops.Claimer's own contract), where the
		// direct route's `bd update <id> --claim` claims one through Lifecycle's
		// general issue-or-wisp routing. A wisp id therefore reaches THIS branch
		// as the wire's generic not-found — "no issue or wisp with that id" —
		// indistinguishable from an id that names nothing at all. The probe
		// below runs ONLY here, on a not-found answer, rather than ahead of
		// every claim attempt, so an ordinary claim of a real, non-wisp issue
		// costs no probe. A refusal for any other reason (already claimed, not
		// eligible from its current status, actor/id validation) needs no probe
		// and returns unchanged.
		if errors.Is(err, issueops.ErrNotFound) {
			if issue, probeErr := l.store.GetIssue(ctx, req.IssueID); probeErr == nil && issue != nil && isWispIssue(issue) {
				return issueops.UpdateResult{}, refuse(encode.OpUpdateIssue, "W-ClaimRequest.Wisp")
			}
			// Not a wisp — either the probe also found nothing (the id truly
			// names no row), or the probe itself failed. Either way, the
			// original not-found error from claimIssue is the right thing to
			// return, unmodified: it is what lets a not-found-sensitive caller
			// (gc's Claim among them) recognize a missing id over http exactly
			// as it recognizes one against a local workspace.
		}
		return issueops.UpdateResult{}, err
	}
	issue := res.Issue
	// Best-effort hydration for output parity with the direct route (see the
	// doc above): the claim itself already committed, so a failed follow-up
	// read is not this call's failure to report — fall back to the bare row
	// issueops.Claimer promised rather than failing an otherwise-successful
	// claim. Labels and CreatedBy ONLY: the read's RowVersion is another
	// snapshot's, and the doc above is why it must not ride onto this row. A
	// guard composed from the unset token fails closed (ErrVersionMismatch: the
	// caller re-reads), where a borrowed one could pass over a write this claim
	// never saw. Against a current server the claim rides updateIssue instead,
	// whose `revision` Update stitches as it does for any patch, so the real
	// token is missing only on this fallback, against a server without
	// issues.update.claim.
	if issue != nil {
		if hydrated, hydrateErr := l.store.GetIssue(ctx, req.IssueID); hydrateErr == nil && hydrated != nil {
			withLabels := *issue
			withLabels.Labels = hydrated.Labels
			withLabels.CreatedBy = hydrated.CreatedBy
			issue = &withLabels
		}
	}
	return issueops.UpdateResult{Issue: issue, Changed: res.Changed}, nil
}

// isClaimOnlyUpdate reports whether req carries nothing but the claim itself
// (and the Actor/IssueID pair every UpdateRequest needs) — whether claimIssue,
// whose wire request is the actor alone, can carry ALL of it. Any other
// UpdateRequest member holding a non-zero value — a Patch field, a guard, a
// force override, a provenance label — is one claimIssue has no place for, so
// claimOnlyUpdate's fallback would drop it.
//
// reflect.DeepEqual against the zero IssuePatch, rather than a hand-enumerated
// field list, is deliberate: a future IssuePatch member defaults to unset, so
// it is caught by this check without this function needing to learn its name.
func isClaimOnlyUpdate(req issueops.UpdateRequest) bool {
	return reflect.DeepEqual(req.Patch, issueops.IssuePatch{}) &&
		!req.ForceAssigneeTransfer &&
		!req.ForceClaimBlocked &&
		!req.ForceClosePolicy &&
		!req.ForceNotesOverwrite &&
		!req.AllowTemplate &&
		!req.IssuePlaneOnly &&
		req.Provenance == "" &&
		req.ExpectedVersion == nil &&
		req.ExpectedAssignee == nil &&
		req.ExpectedStatus == nil
}

// isWispIssue reports whether issue lives on the wisp plane, mirroring
// internal/storage/issueops.IsWisp's flags-not-id-pattern rule (unexported
// there, and this package does not import it): a row is a wisp because it is
// Ephemeral or NoHistory, never because of what its id looks like. It does
// not read WispPlaneOverride, which only matters mid-import — a row this
// client just fetched off a live server is never an in-flight import record.
func isWispIssue(issue *types.Issue) bool {
	return issue.Ephemeral || issue.NoHistory
}

// refuseUnwirableUpdateMembers walks the UpdateRequest members the wire's
// updateIssue body has no place for.
//
// The claim and the four force overrides are NOT on this switch: updateIssue
// publishes all five (internal/httpapi/apigen's UpdateIssueRequest), the
// server reads them (internal/httpapi/update.go), and Update sends them beside
// the patch as wire.UpdateFlags. Their W-UpdateRequest rows are RETIRED.
//
// The order is the ledger's, and each refusal cites its row rather than a
// sentence, so the taxonomy renders the same reason the design recorded.
func refuseUnwirableUpdateMembers(req issueops.UpdateRequest) error {
	switch {
	case req.IssuePlaneOnly:
		return refuse(encode.OpUpdateIssue, "W-UpdateRequest.IssuePlaneOnly")
	case req.Provenance != "":
		return refuse(encode.OpUpdateIssue, "W-UpdateRequest.Provenance")
	}
	return nil
}

// encodeIssuePatch turns the role's patch into the wire's patch document.
//
// A member that is Set becomes a member of the document; a member that is not
// stays out of it. The four NULLABLE members are the reason the document is a
// map of any rather than a struct: their Field values wrap a POINTER, and a set
// nil pointer has to reach the server as a literal null — the clear — where an
// unset one has to be absent entirely.
//
// Every member the wire excludes refuses here rather than being skipped. Reading
// this function as the wire's allowlist is the point: what it does not write, it
// refuses, and there is no third arm.
func encodeIssuePatch(patch issueops.IssuePatch) (map[string]any, error) {
	// REFUSE FIRST, then encode. The excluded members are decided before any
	// member is written, so a patch that both names one and carries a malformed
	// metadata blob reports the refusal — the fact about the WIRE — rather than
	// whichever error the encoder happened to reach first.
	if err := refuseExcludedPatchMembers(patch); err != nil {
		return nil, err
	}
	out := map[string]any{}

	setString(out, "title", patch.Title)
	setString(out, "description", patch.Description)
	setString(out, "design", patch.Design)
	setString(out, "acceptance_criteria", patch.AcceptanceCriteria)
	setString(out, "notes", patch.Notes)
	setString(out, "append_notes", patch.AppendNotes)
	if patch.Priority.Set {
		out["priority"] = patch.Priority.Value
	}
	if patch.IssueType.Set {
		out["issue_type"] = string(patch.IssueType.Value)
	}
	// The closing session (issues.update.closedBySession). Update has
	// already refused it, before the dial, against a server that does not
	// advertise the token; this only spells it. A plain string: presence
	// decides, as for the other text members.
	setString(out, "closed_by_session", patch.ClosedBySession)

	// The four members upstream #5484 added.
	//
	// PRESENCE ALONE DECIDES all three of the strings, and on two of them the
	// EMPTY STRING is a request rather than an absence: an empty `assignee`
	// unassigns, and an empty `parent_id` removes every parent-child edge. A
	// builder that skipped a member because its value was empty would turn both
	// into no edit at all — silently, since the server answers `changed: false`
	// and the caller reads a 200.
	//
	// `status` is not a second spelling of close and reopen. Those two carry
	// semantics a status write has nowhere to put — the reason and session under
	// first-close-wins, the done-status normalization, the already-closed
	// idempotence flag — and stay the operations to reach for. This member is
	// the status moved ALONGSIDE other fields in one transaction, which is the
	// thing two calls cannot do. It answers to close policy either way: a
	// crossing into the done category earns the server's own not_closable.
	if patch.Status.Set {
		out["status"] = string(patch.Status.Value)
	}
	setString(out, "assignee", patch.Assignee)
	setString(out, "parent_id", patch.ParentID)
	// The gate members (issues.update.gates). Update has already refused them,
	// before the dial, against a server that does not advertise the token;
	// this only spells them.
	setGatePatch(out, patch)
	// The plane move (issues.update.persistence). Update has already refused
	// it, before the dial, against a server that does not advertise the token;
	// this only spells it.
	if patch.Persistence.Set {
		out["persistence"] = string(patch.Persistence.Value)
	}
	if metadataPatched(patch.Metadata) {
		document, err := encodeMetadataPatch(patch.Metadata)
		if err != nil {
			return nil, err
		}
		out["metadata"] = document
	}

	// The nullable four. A set member always lands, and lands as null when its
	// pointer is nil, because that is the clear.
	setNullable(out, "estimated_minutes", patch.EstimatedMinutes)
	setNullable(out, "external_ref", patch.ExternalRef)
	setNullableTime(out, "due_at", patch.DueAt)
	setNullableTime(out, "defer_until", patch.DeferUntil)

	// THE ORDERED LABEL EDIT, whole. The wire spells it as FLAT members where
	// applyBatch nests them under one object, and the difference is historical
	// rather than meaningful: `labels` shipped as a bare array, and nesting it
	// now would re-type a published member. What both spell is the role's own
	// algebra — replace, then the prefix removal, then add, then remove, so
	// REMOVAL WINS where a label appears in more than one — and the server
	// assembles them into ONE issueops.LabelPatch, so the order is never this
	// client's to arrange.
	//
	// AN INCREMENTAL EDIT USED TO REFUSE HERE (W-IssuePatch.Labels), and it is
	// worth saying what the refusal was protecting: a client that degraded an add
	// to the replace-only member would have to read the set, add to it and write
	// it back, which silently drops any label another writer added in between —
	// and `bd label add` and every agent that tags work concurrently are exactly
	// that caller. The members retire the refusal rather than the argument.
	if patch.Labels.Replace.Set {
		labels := patch.Labels.Replace.Value
		if labels == nil {
			// An empty array clears the set; a JSON null on this member is not
			// a clear and the server refuses it.
			labels = []string{}
		}
		out["labels"] = labels
	}
	// EMITTED ONLY WHEN NON-EMPTY, which is not a drop: Add and Remove are bare
	// slices on the role, so nil and empty are one value there — an Add carrying
	// nothing changes nothing and reports Changed false — and sending an empty
	// array would put a member on the wire that says nothing while turning a
	// patch that edits nothing into one the server has to refuse for a different
	// reason. It is encodeApplyLabelPatch's rule, on the flat spelling.
	if len(patch.Labels.Add) > 0 {
		out["add_labels"] = append([]string(nil), patch.Labels.Add...)
	}
	if len(patch.Labels.Remove) > 0 {
		out["remove_labels"] = append([]string(nil), patch.Labels.Remove...)
	}
	// The prefix removal (issues.update.labelPrefixes). Update has already
	// refused it, before the dial, against a server that does not advertise
	// the token; this only spells it.
	if len(patch.Labels.RemovePrefixes) > 0 {
		out["remove_label_prefixes"] = append([]string(nil), patch.Labels.RemovePrefixes...)
	}
	return out, nil
}

// encodeMetadataPatch turns the role's metadata edit into the wire's own
// metadata document.
//
// It is a PROJECTION rather than a translation: apigen.ApplyMetadataPatch
// publishes replace, merge, set and unset, the role's MetadataPatch carries
// exactly those four, and the algebra over them — merge, then set in key order,
// then unset, with replace replacing the whole document and refusing beside the
// other three — is the ROLE's and is applied server-side by the same body a
// local workspace runs. Nothing here re-decides any of it, which is why the
// replace-plus-incremental contradiction is sent rather than pre-empted: both
// sides refuse it as a validation failure and writing nothing.
//
// It is a map for its parent's reason. apigen.ApplyMetadataPatch spells every
// member `omitempty`, and on THIS document that collapses the one state the
// role can express and the struct cannot: a set Replace holding no bytes is the
// CLEAR, and an omitted `replace` is no replacement at all.
//
// The two things it does decide, both because the alternative is not
// expressible on a JSON wire:
//
//   - a clear travels as `{}`. An empty json.RawMessage is not a JSON value —
//     json.Marshal fails on one — and `{}` is the document the role's own
//     ApplyMetadataPatch substitutes for it before it writes, so this is the
//     role's answer rather than a choice made here.
//   - a blob that is not JSON refuses as ErrValidation, the way the create's
//     does, rather than failing inside the marshaler as a transport fault.
func encodeMetadataPatch(patch issueops.MetadataPatch) (map[string]any, error) {
	out := map[string]any{}
	if patch.Replace.Set {
		replacement := append(json.RawMessage(nil), patch.Replace.Value...)
		if len(replacement) == 0 {
			replacement = json.RawMessage(`{}`)
		}
		if err := requireJSON("Metadata.Replace", replacement); err != nil {
			return nil, err
		}
		out["replace"] = replacement
	}
	if patch.Merge.Set {
		merge := append(json.RawMessage(nil), patch.Merge.Value...)
		if err := requireJSON("Metadata.Merge", merge); err != nil {
			return nil, err
		}
		out["merge"] = merge
	}
	if len(patch.Set) > 0 {
		values := make(map[string]json.RawMessage, len(patch.Set))
		// Sorted, so a patch breaking two keys always names the same offender.
		// The role applies them in key order for its own reasons; this is only
		// about which refusal a caller fixing one key at a time sees first.
		for _, key := range slices.Sorted(maps.Keys(patch.Set)) {
			value := append(json.RawMessage(nil), patch.Set[key]...)
			if err := requireJSON(fmt.Sprintf("Metadata.Set[%q]", key), value); err != nil {
				return nil, err
			}
			values[key] = value
		}
		out["set"] = values
	}
	if len(patch.Unset) > 0 {
		out["unset"] = append([]string(nil), patch.Unset...)
	}
	return out, nil
}

// refuseExcludedPatchMembers is the other half of the allowlist above: the
// IssuePatch members internal/httpapi/update.go's issuePatchMembers list leaves
// out.
func refuseExcludedPatchMembers(patch issueops.IssuePatch) error {
	switch {
	case patch.Owner.Set:
		return refuse(encode.OpUpdateIssue, "W-IssuePatch.Owner")
	case patch.SpecID.Set:
		return refuse(encode.OpUpdateIssue, "W-IssuePatch.SpecID")
	}
	return nil
}

func metadataPatched(m issueops.MetadataPatch) bool {
	return m.Replace.Set || m.Merge.Set || len(m.Set) > 0 || len(m.Unset) > 0
}

func setString(out map[string]any, member string, field issueops.Field[string]) {
	if field.Set {
		out[member] = field.Value
	}
}

// setNullable writes a member whose absence and whose null mean different
// things. The generic parameter is the POINTEE, so a nil Value marshals to null.
func setNullable[T any](out map[string]any, member string, field issueops.Field[*T]) {
	if !field.Set {
		return
	}
	if field.Value == nil {
		out[member] = nil
		return
	}
	out[member] = *field.Value
}

// setNullableTime is setNullable for the two timestamp members. It is separate
// only because a *time.Time dereferenced into an `any` would marshal through
// time.Time's own encoder either way, and spelling it out keeps the RFC 3339
// contract visible at the call site.
func setNullableTime(out map[string]any, member string, field issueops.Field[*time.Time]) {
	if !field.Set {
		return
	}
	if field.Value == nil {
		out[member] = nil
		return
	}
	out[member] = field.Value.UTC().Format(time.RFC3339Nano)
}

// CloseIssue is the OFF-ROLE raw close, mapped onto the same closeIssue
// operation the Lifecycle role uses (design D8's off-role list, extended by the
// `bd close` decision).
//
// Routing it onto the role's operation rather than refusing it is what keeps
// the molecule auto-close (which closes a parent whose children have all
// finished) and the other raw closes cmd/bd makes outside `bd close` working
// over http. It sends force because the raw close is the unguarded one
// everywhere else: dolt, embedded and proxied run it as
// issueops.CloseIssueInTx, which applies neither the close guards nor close
// policy, and its signature carries no force a caller could use to waive a
// refusal those backends never make. Sent unforced, a pinned or claimed root
// would stop closing over http and nowhere else. The template guard has no
// bypass on the wire, so a template still refuses here where the other
// backends close it; no raw caller is known to close one.
func (s *Store) CloseIssue(ctx context.Context, id, reason, actor, session string) error {
	w, err := s.roleWire("CloseIssue")
	if err != nil {
		return err
	}
	if err := requireActor(actor); err != nil {
		return err
	}
	if err := requireID("issue id", id); err != nil {
		return err
	}
	_, err = w.CloseIssue(ctx, id, closeBody(actor, reason, session, true))
	return err
}

// wirePriority projects a create's priority onto the wire's optional member.
//
// It is sent WHENEVER THE CALLER NAMED ONE, zero included: 0 is P0 and a real
// request, so an absent member would silently reprioritize critical work. It
// is absent only when the request asks for the default (DefaultPriority), and
// then the server's role applies the default — the one place it lives — rather
// than this client spelling the number, PROVIDED the server says it does:
// pinCreateDefaultPriority fills the member in for one that does not. The
// pointer addresses a local copy, never the caller's field.
func wirePriority(priority int, useDefault bool) (*int, error) {
	if err := storageops.ValidateCreatePriority(priority, useDefault); err != nil {
		return nil, err
	}
	if useDefault {
		return nil, nil
	}
	return &priority, nil
}

// pinCreateDefaultPriority decides, before the dial and from the cached
// handshake, whether the absent priorities among the given wire members may
// stay absent. A server advertising wire.CapIssuesCreateDefaultPriority stores
// the create default for an absent member; an older one reads absent as 0 and
// would store P0 (critical) for every create that asked for the default. So
// against an older server each absent member is set to
// issueops.DefaultCreatePriority explicitly. A request naming every priority
// costs no handshake.
//
// The decision assumes the create reaches the build that answered the
// handshake. A capability that gates a member an older server refuses is loud
// on a stale handshake (the `has_spawner` that refuseUnservedDepAddLineage
// gates draws a 400); this one gates the ABSENCE of a member every server
// already reads, so nothing refuses it. It is therefore a silent capability
// (silentCapabilities): a handshake borrowed from the cross-process context
// cache never answers it, and the server is read live first. What remains is
// the window of one command's own handshake — a server rolled back under a
// live Store, or mixed builds behind one URL — in which a create can still
// land on an older build with the member absent.
func (s *Store) pinCreateDefaultPriority(ctx context.Context, priorities ...**int) error {
	var absent []**int
	for _, p := range priorities {
		if *p == nil {
			absent = append(absent, p)
		}
	}
	if len(absent) == 0 {
		return nil
	}
	served, err := s.servesCapability(ctx, wire.CapIssuesCreateDefaultPriority, toChooseRoute)
	if err != nil {
		return err
	}
	if served {
		return nil
	}
	for _, p := range absent {
		priority := issueops.DefaultCreatePriority
		*p = &priority
	}
	return nil
}
