// Contributed by gascity from bd-enterprise (internal/enterprise/httpstore/batchcloser.go@49d1df2f6)
// to OSS beads under the MIT license.
package httpclient

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/encode"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	storageops "github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// readySortPolicies names the only three sort policies a ClaimNext filter
// accepts, mirroring internal/workapi.BuildReadyFilter's vocabulary. It is
// redeclared here rather than imported for the reason list_walk.go, order.go
// and releaser.go each give: depguard denies internal/workapi to this package.
//
// A value outside this list is a deterministic request-validation failure —
// RunBatchCloserClaimFilterValueFailureIsARequestValidationFailure — and that
// holds REGARDLESS of whether the v0 wire can carry a ClaimNext at all: a bad
// sort policy is caught before the capability question is even asked, the same
// way an empty actor or a blank item id is.
var readySortPolicies = []string{"hybrid", "oldest", "priority"}

// validateReadySortPolicy refuses a ClaimNext filter's sort policy if it names
// anything outside readySortPolicies. An empty policy is the caller leaving it
// to the default and is always legal here.
func validateReadySortPolicy(policy string) error {
	if policy == "" || slices.Contains(readySortPolicies, policy) {
		return nil
	}
	return invalid("invalid sort policy '%s'. Valid values: hybrid, priority, oldest", policy)
}

// maxWireBatchCloseItems is the wire's cap on one batch close: maxBatchCloseItems
// in internal/httpapi/batch_close.go, redeclared here because importing the
// server would drag the storage engine into a client. A batch over the bound
// REFUSES rather than chunking — see ledger row L-close-cap and CloseBatch below.
const maxWireBatchCloseItems = 100

// httpBatchCloser serves issueops.BatchCloser over the v0 wire.
//
// WHERE THE WIRE CARRIES issues.batchClose, the whole CloseBatchRequest is one
// wire call: many items, per-item outcomes, and the atomic ClaimNext included.
// That is the operation this role was always waiting for — `bd close a b c` is
// one transaction with at most one history entry, and only a single wire call
// preserves that where a loop of closeIssue could not.
//
// WHERE IT DOES NOT — a server too old to advertise the capability — the role
// falls back to the ONE shape a bare closeIssue can honestly compose: a single
// item with no ClaimNext, which is the shape `bd close <id>` issues for the
// common case. Every other shape refuses in that leg rather than looping, because
// N sequential closes are N transactions and N history entries where the contract
// promises one, and ClaimNext runs INSIDE the closes' transaction and can see an
// unblocking the batch itself produced. See refuseUnservedCloseShape.
//
// CLIENT-SIDE VALIDATION happens first on both legs: the role contract calls an
// empty actor, an empty batch or a blank item id invalid, so they must not
// consume a write slot to be told so. The item cap is enforced here too, and it
// refuses — never chunks — for the reason L16's dependency-add cap does.
type httpBatchCloser struct {
	store *Store
	wire  WriteWire
}

var _ issueops.BatchCloser = (*httpBatchCloser)(nil)

// CloseBatch closes the batch, on the wire's batchClose operation where the
// server advertises it and by composing a single closeIssue where it does not.
func (b *httpBatchCloser) CloseBatch(ctx context.Context, req issueops.CloseBatchRequest) (result issueops.CloseBatchResult, err error) {
	// Write-side parity with reads: decorates a bare *encode.RefusedError into
	// *InexpressibleError so errors.As(err, &unsupported) reaches
	// *storage.ErrUnsupported, same as inexpressible does for a read role.
	defer func() { err = b.store.inexpressible("BatchCloser.CloseBatch", err) }()
	// Request validation first, and all of it client-side. A non-nil error here
	// carries no outcomes, which the method's contract requires.
	if err := requireActor(req.Actor); err != nil {
		return issueops.CloseBatchResult{}, err
	}
	if len(req.Items) == 0 {
		return issueops.CloseBatchResult{}, invalid("a batch close names no items")
	}
	for i, item := range req.Items {
		if item.IssueID == "" {
			return issueops.CloseBatchResult{}, invalid("items[%d].issue_id is required", i)
		}
	}
	// ClaimNext's OWN request rules run before the capability question is asked,
	// the same ordering ReadyClaimer.ClaimNext uses: a filter that is invalid on
	// every backend (a limit, an offset, a brief projection, or an unknown sort
	// policy) is ErrValidation here, not a refusal of a capability the wire
	// might have had. RunBatchCloserClaimFilterValueFailureIsARequestValidationFailure
	// pins this — the item is real and closeable, so a backend that ran the
	// batch before discovering the bad filter would still have to undo it.
	if req.ClaimNext != nil {
		if err := storageops.ValidateClaimNextRequest(issueops.ClaimNextRequest{Actor: req.Actor, Filter: *req.ClaimNext}); err != nil {
			return issueops.CloseBatchResult{}, err
		}
		if err := validateReadySortPolicy(req.ClaimNext.Sort); err != nil {
			return issueops.CloseBatchResult{}, err
		}
		// The wire's claim_next object has no `sort` member: bd serve claims in
		// `priority` order, `bd close --claim-next`'s. Any other policy (the
		// empty one included, which is the storage layer's `hybrid`) would claim
		// a different row than the caller asked for, so it refuses before the
		// dial rather than being dropped. W-CloseBatchRequest.ClaimNext.
		if req.ClaimNext.Sort != wireClaimNextSort {
			return issueops.CloseBatchResult{}, refuse(encode.OpBatchCloseIssues, "W-CloseBatchRequest.ClaimNext")
		}
	}
	// The wire's item cap, enforced before the dial and NEVER by chunking: a
	// split batch is N transactions where the caller asked for one. L-close-cap.
	if len(req.Items) > maxWireBatchCloseItems {
		return issueops.CloseBatchResult{}, refuse(encode.OpBatchCloseIssues, "L-close-cap")
	}

	served, err := b.servesBatchClose(ctx)
	if err != nil {
		return issueops.CloseBatchResult{}, err
	}
	// AutoCloseMolecule rides the member only where the server advertises it;
	// elsewhere the batch is refused before it is dialed (molecule.go).
	if err := b.store.requireAutoCloseMolecule(ctx, "BatchCloser.CloseBatch", req.AutoCloseMolecule); err != nil {
		return issueops.CloseBatchResult{}, err
	}
	if served {
		return b.serveBatch(ctx, req)
	}
	return b.serveComposedSingle(ctx, req)
}

// servesBatchClose reports whether the server advertises issues.batchClose. It
// forces the one lazy handshake the store already owns and reads the cached
// capability list, so the check costs at most one round trip and none once the
// handshake has run.
//
// IT RETURNS THE HANDSHAKE'S ERROR, and servesListSort (list_walk.go) — the
// same probe against the same snapshot — deliberately swallows its own and
// reports false. The asymmetry is the design, and neither should be "fixed"
// into the other: this is a WRITE whose only legs both dial, so a handshake
// that cannot be obtained means the close cannot be attempted at all and
// hiding that would turn a transport failure into a silent down-level route.
// listIssues is a baseline READ whose fallback leg needs no handshake and
// worked before the capability existed, so propagating there would newly fail
// a `bd list` that succeeds today.
func (b *httpBatchCloser) servesBatchClose(ctx context.Context) (bool, error) {
	snap, err := b.store.snapshot(ctx)
	if err != nil {
		return false, err
	}
	if snap == nil {
		return false, nil
	}
	token, _ := wire.CapabilityFor(wire.OpBatchCloseIssues)
	return slices.Contains(snap.Capabilities, token), nil
}

// serveBatch sends the whole request on one issues:batchClose call and reads the
// per-item outcomes back.
func (b *httpBatchCloser) serveBatch(ctx context.Context, req issueops.CloseBatchRequest) (issueops.CloseBatchResult, error) {
	body := batchCloseBody(req)
	// The claim_next object, behind issues.batchClose.claimNext: gated on the
	// handshake, then encoded, both before the dial.
	if err := b.store.requireClaimNext(ctx, req); err != nil {
		return issueops.CloseBatchResult{}, err
	}
	if err := addClaimNext(&body, req); err != nil {
		return issueops.CloseBatchResult{}, err
	}
	resp, err := b.wire.BatchCloseIssues(ctx, body)
	if err != nil {
		return issueops.CloseBatchResult{}, err
	}
	return decodeBatchCloseResult(req, resp)
}

// serveComposedSingle is the down-level fallback: the single-item, no-ClaimNext
// shape composed onto closeIssue, with every other shape refused citing the
// missing capability. It is TODAY's serve, reached only when issues.batchClose
// is absent.
func (b *httpBatchCloser) serveComposedSingle(ctx context.Context, req issueops.CloseBatchRequest) (issueops.CloseBatchResult, error) {
	if err := b.store.refuseUnservedCloseShape(req); err != nil {
		return issueops.CloseBatchResult{}, err
	}
	item := req.Items[0]
	body := closeBody(req.Actor, item.Reason, req.Session, req.Force)
	if req.AutoCloseMolecule {
		autoClose := true
		body.AutoCloseMolecule = &autoClose
	}
	res, err := b.wire.CloseIssue(ctx, item.IssueID, body)
	if err != nil {
		if outcome, ok := perItemCloseRefusal(item.IssueID, err); ok {
			// A per-item refusal is a RESULT and never the method's error. The
			// batch of one has nothing left to commit, but the caller still reads
			// its answer out of Outcomes like any other batch.
			return issueops.CloseBatchResult{Outcomes: []issueops.CloseOutcome{outcome}}, nil
		}
		return issueops.CloseBatchResult{}, err
	}

	issue := res.Issue
	return issueops.CloseBatchResult{Outcomes: []issueops.CloseOutcome{{
		IssueID:                  item.IssueID,
		Issue:                    &issue,
		Changed:                  !res.AlreadyClosed,
		OpenChildren:             res.OpenChildren,
		AutoClosedMolecule:       res.AutoClosedMolecule,
		MoleculeAutoCloseRefusal: derefStringPtr(res.MoleculeAutoCloseRefusal),
	}}}, nil
}

// batchCloseBody projects the role request onto the wire body. Reasons ride per
// item, and session and force are request-wide. ClaimNext is added by
// serveBatch (addClaimNext), because encoding it can refuse.
func batchCloseBody(req issueops.CloseBatchRequest) apigen.BatchCloseRequest {
	items := make([]apigen.BatchCloseItem, len(req.Items))
	for i, item := range req.Items {
		items[i] = apigen.BatchCloseItem{Id: item.IssueID}
		if item.Reason != "" {
			reason := item.Reason
			items[i].Reason = &reason
		}
	}
	body := apigen.BatchCloseRequest{Actor: req.Actor, Items: items}
	if req.Session != "" {
		session := req.Session
		body.Session = &session
	}
	if req.Force {
		force := true
		body.Force = &force
	}
	if req.AutoCloseMolecule {
		autoClose := true
		body.AutoCloseMolecule = &autoClose
	}
	return body
}

// decodeBatchCloseResult reads the wire response back into the role's result.
//
// The server's contract is one outcome per item in request order; a length that
// disagrees is a broken server, which is the METHOD's failure and carries no
// outcomes rather than a per-item one the caller might trust.
//
// The result carries the served claimed_next, held to the role contract by
// checkServedClaim. A server that does not advertise issues.batchClose.claimNext
// never receives a claim_next, so against it the member is absent.
func decodeBatchCloseResult(req issueops.CloseBatchRequest, resp *apigen.BatchCloseResponse) (issueops.CloseBatchResult, error) {
	if len(resp.Outcomes) != len(req.Items) {
		return issueops.CloseBatchResult{}, fmt.Errorf(
			"bd serve returned %d batch-close outcomes for %d items", len(resp.Outcomes), len(req.Items))
	}
	outcomes := make([]issueops.CloseOutcome, len(resp.Outcomes))
	for i := range resp.Outcomes {
		outcomes[i] = decodeBatchCloseOutcome(req.Actor, resp.Outcomes[i])
	}
	if err := checkServedClaim(req, resp.ClaimedNext, outcomes); err != nil {
		return issueops.CloseBatchResult{}, err
	}
	return issueops.CloseBatchResult{Outcomes: outcomes, ClaimedNext: resp.ClaimedNext}, nil
}

// decodeBatchCloseOutcome reads ONE wire outcome.
//
// `code` IS THE DISCRIMINATOR, which is the wire's own rule: present means the
// item refused and nothing was written for it; absent means it succeeded and
// the snapshot, `already_closed` and `open_children` are all present. The
// members are FLAT on the outcome rather than nested under an error object, so
// `open_children` is read from the same field in both branches and means two
// different things depending on which one — see the schema.
func decodeBatchCloseOutcome(actor string, item apigen.CloseOutcome) issueops.CloseOutcome {
	out := issueops.CloseOutcome{IssueID: item.IssueId}
	if item.Code != nil {
		out.Err = perItemCloseError(item.IssueId, actor, item)
		return out
	}
	// A successful outcome carries the snapshot; already_closed is the idempotent
	// re-close (Changed false), and open_children is what a forced close observed.
	out.Issue = item.Issue
	if item.OpenChildren != nil {
		out.OpenChildren = *item.OpenChildren
	}
	out.Changed = item.AlreadyClosed == nil || !*item.AlreadyClosed
	out.AutoClosedMolecule = item.AutoClosedMolecule
	if item.MoleculeAutoCloseRefusal != nil {
		out.MoleculeAutoCloseRefusal = *item.MoleculeAutoCloseRefusal
	}
	return out
}

// perItemCloseError is the shared code -> error table that turns a refused wire
// outcome into the canonical close vocabulary a local batch would have
// returned, so a caller classifies a remote per-item refusal with the same
// errors.Is/errors.As arms it already has:
//
//	not_found                    -> issueops.ErrNotFound
//	not_closable + open_children -> *issueops.CloseOpenChildrenError
//	not_closable                 -> issueops.ErrCloseBlocked
//	template_read_only           -> *issueops.TemplateReadOnlyError
//	issue_pinned                 -> *issueops.PinnedError
//	not_assignee + assignee      -> *issueops.CloseNotAssigneeError (the
//	                                closing actor is the request's own)
//	an unknown code              -> *wire.UnknownItemCodeError (the generic
//	                                typed per-item error, so version skew lands
//	                                as a typed refusal rather than a silent gap)
//
// The member-presence discriminator on not_closable is the same one the single
// close's 409 uses, and it comes from the typed field, never from parsing prose.
//
// It is only ever called with a refused outcome — Code non-nil — which the one
// caller above guarantees.
func perItemCloseError(issueID, actor string, item apigen.CloseOutcome) error {
	var code string
	if item.Code != nil {
		code = *item.Code
	}
	switch code {
	case codeNotFound:
		return issueops.ErrNotFound
	case codeNotClosable:
		if item.OpenChildren != nil {
			return &issueops.CloseOpenChildrenError{IssueID: issueID, OpenChildren: *item.OpenChildren}
		}
		return issueops.ErrCloseBlocked
	case codeTemplateReadOnly:
		return &issueops.TemplateReadOnlyError{IssueID: issueID}
	case codeIssuePinned:
		return &issueops.PinnedError{IssueID: issueID}
	case codeNotAssignee:
		var assignee string
		if item.Assignee != nil {
			assignee = stripItemControlRunes(*item.Assignee)
		}
		return &issueops.CloseNotAssigneeError{IssueID: issueID, Assignee: assignee, Actor: actor}
	default:
		var detail string
		if item.Detail != nil {
			detail = stripItemControlRunes(*item.Detail)
		}
		return &wire.UnknownItemCodeError{
			IssueID: issueID,
			Code:    stripItemControlRunes(code),
			Detail:  detail,
		}
	}
}

// The per-item refusal codes this outcome can carry. They are the
// `Problem.code` spellings, restated here rather than imported because
// importing the server package would drag the storage engine into a client.
const (
	codeNotFound         = "not_found"
	codeNotClosable      = "not_closable"
	codeTemplateReadOnly = "template_read_only"
	codeIssuePinned      = "issue_pinned"
	codeNotAssignee      = "not_assignee"
)

// stripItemControlRunes removes control runes from a server-controlled per-item
// string before it becomes a typed error, mirroring the wire problem mapper's
// own source-layer strip: the unknown-code carrier reaches the same per-id
// stderr sinks a decoded ProblemError does.
func stripItemControlRunes(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return -1
		}
		return r
	}, s)
}

// refuseUnservedCloseShape names the shape that refused in the DOWN-LEVEL leg, so
// the refusal says which of the two reasons it is rather than "batch close is
// unsupported". It survives only in that leg: where issues.batchClose is
// advertised, every shape is served on one wire call and nothing reaches here.
//
// ClaimNext refuses here (W-CloseBatchRequest.ClaimNext): closeIssue has no
// member for a claim, and closing then claiming would split the role's one
// transaction in two.
func (s *Store) refuseUnservedCloseShape(req issueops.CloseBatchRequest) error {
	if req.ClaimNext != nil {
		return refuse(encode.OpBatchCloseIssues, "W-CloseBatchRequest.ClaimNext")
	}
	if len(req.Items) > 1 {
		return s.unsupported("BatchCloser.CloseBatch(multi-item)")
	}
	return nil
}

// perItemCloseRefusal separates the close vocabulary an ITEM answers with from
// the failures the METHOD answers with, for the composed single-item leg.
//
// The three it recognizes are exactly what Lifecycle.Close returns, and exactly
// what the wire's problem mapper reconstructs: not_found becomes ErrNotFound,
// not_closable carrying open_children becomes *CloseOpenChildrenError, and
// not_closable without it becomes ErrCloseBlocked. Everything else — a transport
// failure, a 503, an unknown 4xx — is the method's, because it says nothing about
// this item and would be a lie as a per-item outcome.
func perItemCloseRefusal(issueID string, err error) (issueops.CloseOutcome, bool) {
	var openChildren *issueops.CloseOpenChildrenError
	switch {
	case errors.As(err, &openChildren):
	case errors.Is(err, issueops.ErrNotFound):
	case errors.Is(err, issueops.ErrCloseBlocked):
	case errors.Is(err, issueops.ErrTemplateReadOnly):
	case errors.Is(err, issueops.ErrPinned):
	case errors.As(err, new(*issueops.CloseNotAssigneeError)):
	default:
		return issueops.CloseOutcome{}, false
	}
	return issueops.CloseOutcome{IssueID: issueID, Err: err}, true
}

// wireClaimNextSort is the one ready order the batch close's claim_next
// expresses: `bd close --claim-next`'s order on every local backend
// (closeClaimNextRequest), which bd serve applies because the object has no
// `sort` member. The token does not promise it: a server that advertises
// issues.batchClose.claimNext but predates its claim-order fix claims in
// `hybrid` order, and nothing on the wire lets this client tell the two apart
// (ledger row W-CloseBatchRequest.ClaimNext).
const wireClaimNextSort = "priority"

// addClaimNext encodes req's ClaimNext onto body's claim_next object, through
// the shared ready refusal walk, so a filter the wire cannot express (MolType)
// refuses before the dial; a nil ClaimNext stays absent.
func addClaimNext(body *apigen.BatchCloseRequest, req issueops.CloseBatchRequest) error {
	if req.ClaimNext == nil {
		return nil
	}
	claim, err := encode.ClaimNextBody(*req.ClaimNext)
	if err != nil {
		return err
	}
	body.ClaimNext = &claim
	return nil
}

// requireClaimNext gates a ClaimNext on the server advertising
// issues.batchClose.claimNext: a server without it would answer the member
// with a 400 the user cannot attribute, so the handshake this store already
// holds turns that into "upgrade the server" before anything closes. A request
// with no ClaimNext is never gated.
func (s *Store) requireClaimNext(ctx context.Context, req issueops.CloseBatchRequest) error {
	if req.ClaimNext == nil {
		return nil
	}
	served, err := s.servesCapability(ctx, wire.CapBatchCloseClaimNext)
	if err != nil {
		return err
	}
	if !served {
		return s.unsupportedCapability("BatchCloser.CloseBatch(ClaimNext)", wire.CapBatchCloseClaimNext)
	}
	return nil
}

// checkServedClaim holds a served `claimed_next` to the role contract: a claim
// carries a row, answers a request that asked for one, and follows a batch in
// which at least one item landed. The server holds its own closer to the same
// rule; this protects THIS client from a server that is not it. A claim that
// breaks the rule is a broken server — the METHOD's failure, carrying no
// outcomes — and refusing it denies the hook decorator above this store an
// on_update for a claim nobody earned.
//
// The claimed id is checked against nothing: it names the next READY row,
// which the caller never enumerated, and a parent whose child closed in the
// batch is a correct claim.
func checkServedClaim(req issueops.CloseBatchRequest, claimed *types.IssueWithCounts, outcomes []issueops.CloseOutcome) error {
	if claimed == nil {
		return nil
	}
	if claimed.Issue == nil {
		return fmt.Errorf("the server returned a batch-close claim carrying no issue")
	}
	if req.ClaimNext == nil {
		return fmt.Errorf("the server returned a batch-close claim of %q for a request that asked for none", claimed.ID)
	}
	if !closeBatchLanded(outcomes) {
		return fmt.Errorf("the server returned a batch-close claim of %q for a batch that closed nothing", claimed.ID)
	}
	return nil
}

// closeBatchLanded reports whether any item persisted a mutation: an
// idempotent re-close is a per-item success that wrote nothing, and a refused
// item wrote nothing either.
func closeBatchLanded(outcomes []issueops.CloseOutcome) bool {
	for _, outcome := range outcomes {
		if outcome.Err == nil && outcome.Changed {
			return true
		}
	}
	return false
}
