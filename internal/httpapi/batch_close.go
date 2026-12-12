package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

const (
	// maxBatchCloseItems is the document's cap on `items`. It is
	// maxBatchCreateItems for that constant's reason — it bounds how long one
	// request may hold a write transaction — and it is a constant of its own
	// rather than a reference to that one because the two operations are free
	// to move independently and a shared name would make one move both.
	maxBatchCloseItems = 100
	// maxBatchCloseBodyBytes bounds the request body. A hundred items of an id
	// and a bounded reason is a fraction of what a create carries, so the
	// create's budget is generous here rather than tight.
	maxBatchCloseBodyBytes = 4 << 20
)

// batchCloseRequestMembers and batchCloseItemMembers are the document's member
// lists at each level, refused BY NAME for the reason every other body on this
// surface is.
var (
	batchCloseRequestMembers = []string{claimActorMember, "items", "session", "force", claimNextParam, autoCloseMoleculeMember}
	batchCloseItemMembers    = []string{"id", "reason"}
)

// handleBatchClose closes many issues and commits them together.
//
// IT IS THE ONE OPERATION ON THIS SURFACE WHOSE 200 CARRIES REFUSALS, and that
// shape is the ROLE's rather than this handler's arrangement. An id the batch
// refuses is skipped and the survivors commit, because an agent that finishes
// four of five steps and mistypes the fifth should keep the four — so a refusal
// is a RESULT of the batch, not an error of it.
//
// The division that falls out of that is the contract a client codes against: a
// non-2xx means the batch NEVER RAN, and a per-item `code` means that item did
// not land while others may have. batchCreateIssues is the deliberate opposite
// and says so in its own document.
//
// A collection-level custom method, spelled the way issues:batchCreate is.
// Hooks do not fire and the per-command auto-commit machinery does not run.
func (s *Server) handleBatchClose(w http.ResponseWriter, r *http.Request) {
	if !s.requireNoQuery(w, r) {
		return
	}
	if !s.requireJSONContent(w, r) {
		return
	}
	request, ok := s.batchCloseRequest(w, r)
	if !ok {
		return
	}

	closer, err := s.batchCloser(r)
	if err != nil {
		s.failBatchClose(w, r, err)
		return
	}
	closer = claimCheckedBatchCloser{inner: closer}
	result, err := closer.CloseBatch(r.Context(), request)
	if err != nil {
		// A claim_next filter the store refused is the caller's to fix and
		// wrote nothing (refuseClaimFilter says why), so it is the 400 on
		// `claim_next.<member>` the document promises, not a 500.
		if request.ClaimNext != nil && s.refuseClaimFilter(w, r, err, *request.ClaimNext, claimNextParam+".") {
			return
		}
		s.failBatchClose(w, r, err)
		return
	}
	// The role promises one outcome per requested item in request order, and
	// this projection preserves that: a client walks the array against its own
	// argument list, so dropping or reordering an entry would silently
	// misattribute every outcome after it.
	outcomes := make([]apigen.CloseOutcome, 0, len(result.Outcomes))
	for _, outcome := range result.Outcomes {
		outcomes = append(outcomes, closeOutcome(outcome))
	}
	// ClaimedNext is the role's *IssueWithCounts, which IS the generated
	// pointer type (the schema is x-go-type-pinned), so it passes through
	// unrewritten, and nil (no claim asked for, nothing closed, or nothing
	// eligible) omits the member.
	writeJSON(w, apigen.BatchCloseResponse{Outcomes: outcomes, ClaimedNext: result.ClaimedNext})
}

// claimCheckedBatchCloser refuses a result whose claim the request never
// earned. It wraps the server's own checked closer (checkedBatchCloser,
// roles.go), which refuses a miscounted outcome array first, so nothing here
// reads the outcomes for what landed until they are known to be the request's.
//
// THE RULE IS THE ROLE CONTRACT'S rather than this server's: a claim happens
// when the request asked for one AND at least one item actually landed, which
// is what both local close-batch compositions gate on. CHANGED is the test for
// "landed", so a batch of idempotent re-closes earns nothing.
//
// IT IS A WHOLE-BATCH REFUSAL. The claim belongs to no item, so there is no
// item to fold it into, and it reports a WRITE (the row it names is now
// assigned to the actor): projecting it hands a caller work it never asked for,
// while dropping it silently would hide an assignment that may really have
// happened. `claimed_next`'s PRESENCE is the whole signal a client reads.
type claimCheckedBatchCloser struct{ inner issueops.BatchCloser }

// CloseBatch refuses a claim the request never earned.
func (c claimCheckedBatchCloser) CloseBatch(ctx context.Context, req issueops.CloseBatchRequest) (issueops.CloseBatchResult, error) {
	result, err := c.inner.CloseBatch(ctx, req)
	if err != nil || result.ClaimedNext == nil {
		return result, err
	}
	// The row FIRST, because the refusals below name it: types.IssueWithCounts
	// embeds *Issue, so a claim built without one is non-nil and rowless.
	if result.ClaimedNext.Issue == nil {
		return issueops.CloseBatchResult{}, fmt.Errorf("close batch: the closer reported a claim without an issue")
	}
	if req.ClaimNext == nil {
		return issueops.CloseBatchResult{}, fmt.Errorf(
			"close batch: the closer reported a claim of %q for a request that asked for none", result.ClaimedNext.ID)
	}
	if !closeBatchLanded(result.Outcomes) {
		return issueops.CloseBatchResult{}, fmt.Errorf(
			"close batch: the closer reported a claim of %q for a batch that closed nothing", result.ClaimedNext.ID)
	}
	return result, nil
}

// closeBatchLanded reports whether any item persisted a mutation, which is what
// the claim's "at least one item closed" means: an idempotent re-close is a
// per-item success that wrote nothing, and a refused item wrote nothing either.
func closeBatchLanded(outcomes []issueops.CloseOutcome) bool {
	for _, outcome := range outcomes {
		if outcome.Err == nil && outcome.Changed {
			return true
		}
	}
	return false
}

// closeOutcome projects one role outcome onto the wire.
//
// `code`'s PRESENCE is the discriminator the document publishes, so the two
// branches here are disjoint by construction rather than by convention: a
// refused item carries the code and nothing else, and a successful one carries
// the row, the idempotence flag and the count.
//
// THE REFUSAL BRANCH READS TYPED FIELDS, never prose — the same rule every 409
// on this surface follows, applied one scope down. `open_children` comes from
// *issueops.CloseOpenChildrenError's own field, filled inside the transaction
// that refused, and its ABSENCE is what tells a client the other not_closable
// refusal (a live blocker) apart from this one. That refusal's `blockers` come
// from *issueops.BlockedError's typed list, the same member the single close
// carries.
//
// AN UNRECOGNIZED ITEM ERROR IS NOT SILENTLY DROPPED. The role documents three
// refusals and this maps three; anything else becomes a `not_closable` carrying
// no members would be a lie, so it takes the outcome's only honest shape — a
// refusal with the generic internal code — rather than being reported as a
// success with no row, which is the shape a `default: success` would produce.
func closeOutcome(outcome issueops.CloseOutcome) apigen.CloseOutcome {
	wire := apigen.CloseOutcome{IssueId: outcome.IssueID}
	if outcome.Err == nil {
		alreadyClosed := !outcome.Changed
		openChildren := outcome.OpenChildren
		issue := outcome.Issue
		wire.AlreadyClosed = &alreadyClosed
		wire.OpenChildren = &openChildren
		if issue != nil {
			wire.Issue = issue
		}
		wire.AutoClosedMolecule = outcome.AutoClosedMolecule
		wire.MoleculeAutoCloseRefusal = optionalString(outcome.MoleculeAutoCloseRefusal)
		return wire
	}

	var openChildren *issueops.CloseOpenChildrenError
	var notAssignee *issueops.CloseNotAssigneeError
	var (
		code   Code
		detail string
	)
	switch {
	case errors.As(outcome.Err, &openChildren):
		code, detail = CodeNotClosable, "this issue has open children; close them first, or send `force`"
		count := openChildren.OpenChildren
		wire.OpenChildren = &count

	case errors.Is(outcome.Err, issueops.ErrCloseBlocked):
		// No `open_children`, and its ABSENCE is what tells a client which of
		// the two close-policy refusals this item got. The blockers travel as
		// the single close's do, so a client names them per item.
		code = CodeNotClosable
		detail, wire.Blockers = closeBlocked(outcome.Err, "this issue is blocked", "clear the blocker, or send `force`")

	// The close guards answer per item exactly as the single close answers
	// them — the shared mapping's code and detail — with the holder on the
	// outcome's own `assignee` member.
	case errors.Is(outcome.Err, issueops.ErrTemplateReadOnly),
		errors.Is(outcome.Err, issueops.ErrPinned),
		errors.As(outcome.Err, &notAssignee):
		res := ClassifyError(outcome.Err)
		code, detail = Code(res.Problem.Code), derefString(res.Problem.Detail)
		wire.Assignee = res.Problem.Assignee

	case errors.Is(outcome.Err, storage.ErrNotFound):
		code, detail = CodeNotFound, "no issue with this id in either plane"

	default:
		code, detail = CodeInternal, staticDetail[CodeInternal]
	}
	wire.Code = ptrTo(string(code))
	wire.Detail = ptrTo(detail)
	return wire
}

func ptrTo[T any](v T) *T { return &v }

// batchCloseRequest decodes and validates the body. Every refusal here happens
// BEFORE any database work, and every one of them means the batch never ran.
func (s *Server) batchCloseRequest(w http.ResponseWriter, r *http.Request) (issueops.CloseBatchRequest, bool) {
	members, res := decodeJSONObject(w, r, maxBatchCloseBodyBytes)
	if res != nil {
		s.fail(w, r, *res)
		return issueops.CloseBatchRequest{}, false
	}
	if offender, unknown := unknownMember(members, batchCloseRequestMembers); unknown {
		s.failUnknownMember(w, r, offender, batchCloseRequestMembers)
		return issueops.CloseBatchRequest{}, false
	}

	actor, ok := s.bodyActor(w, r, members)
	if !ok {
		return issueops.CloseBatchRequest{}, false
	}
	session, ok := s.storedTextMember(w, r, members, "session")
	if !ok {
		return issueops.CloseBatchRequest{}, false
	}
	force, ok := s.booleanMember(w, r, members, "force")
	if !ok {
		return issueops.CloseBatchRequest{}, false
	}
	autoCloseMolecule, ok := s.booleanMember(w, r, members, autoCloseMoleculeMember)
	if !ok {
		return issueops.CloseBatchRequest{}, false
	}
	items, ok := s.batchCloseItems(w, r, members)
	if !ok {
		return issueops.CloseBatchRequest{}, false
	}
	claimNext, ok := s.batchCloseClaimNext(w, r, members)
	if !ok {
		return issueops.CloseBatchRequest{}, false
	}
	return issueops.CloseBatchRequest{
		Actor:             actor,
		Items:             items,
		Session:           session,
		Force:             force,
		ClaimNext:         claimNext,
		AutoCloseMolecule: autoCloseMolecule,
	}, true
}

// batchCloseClaimNext decodes the optional claim_next onto the ready-request
// type through the SAME readyFilters the query decode runs. Absent stays nil:
// no claim was asked for. The filter's Limit and Offset stay unset here, which
// is what ClaimNext's contract requires and readyFilters never sets, so the
// role's own limit/offset refusal is unreachable from this front door.
//
// THE ORDER IS batchCloseClaimSort, `priority`, rather than the storage
// layer's empty-policy fallback (`hybrid`), because `bd close --claim-next`
// claims in priority order on every local backend and the two policies pick
// different rows.
func (s *Server) batchCloseClaimNext(w http.ResponseWriter, r *http.Request, members map[string]json.RawMessage) (*issueops.ReadyRequest, bool) {
	raw, ok := members[claimNextParam]
	if !ok {
		return nil, true
	}
	var claimMembers map[string]json.RawMessage
	if err := json.Unmarshal(raw, &claimMembers); err != nil || claimMembers == nil {
		s.fail(w, r, InvalidArgument(claimNextParam, ReasonInvalidValue, "`"+claimNextParam+"` must be an object"))
		return nil, false
	}
	src := newReadyFilterObject(claimMembers)
	req := readyFilters(src)
	if res := src.result(); res != nil {
		s.fail(w, r, *res)
		return nil, false
	}
	req.Sort = batchCloseClaimSort
	return &req, true
}

// batchCloseClaimSort is the order claim_next claims in: `bd close
// --claim-next`'s, which cmd/bd's closeClaimNextRequest spells with the same
// typed constant, and the only order the http client sends a ClaimNext in
// (wireClaimNextSort). It is NOT readySortDefault. That one is `bd ready
// --sort`'s default and moves with that flag (TestDefaultsMatchCLIFlags), and
// a change to the listing's default must not silently change which row a
// close claims. TestBatchCloseReturnsClaimedNext asserts the literal.
const batchCloseClaimSort = string(types.SortPolicyPriority)

// claimNextParam is the batch close's next-claim member, and it prefixes a
// refusal inside it, so `claim_next.priority` tells a client which member of
// which object it must fix.
const claimNextParam = "claim_next"

// readyFilterObject decodes the ready filter vocabulary from a JSON object, the
// claim_next front door onto readyFilters. It is *query's twin: the same five
// accessors, each validating its own value and recording a first refusal, plus
// the unknown-member refusal *query reports for a parameter it never read.
type readyFilterObject struct {
	members map[string]json.RawMessage
	// read marks every member readyFilters asked for, so the allowlist is the
	// vocabulary itself rather than a second copy of it: a member no accessor
	// reads is, by construction, unknown.
	read map[string]bool
	// res holds the FIRST refusal, so the answer does not depend on the order
	// the filters happen to be read in.
	res *Result
}

func newReadyFilterObject(members map[string]json.RawMessage) *readyFilterObject {
	return &readyFilterObject{members: members, read: map[string]bool{}}
}

func (o *readyFilterObject) param(name string) string { return claimNextParam + "." + name }

func (o *readyFilterObject) invalid(name, detail string) {
	if o.res == nil {
		res := InvalidArgument(o.param(name), ReasonInvalidValue, detail)
		o.res = &res
	}
}

// raw marks name read, so it is not reported as an unknown member, and
// returns its value if the object carried one.
func (o *readyFilterObject) raw(name string) (json.RawMessage, bool) {
	o.read[name] = true
	v, ok := o.members[name]
	return v, ok
}

// str decodes through a POINTER so an explicit `null` reaches the type-mismatch
// branch rather than sliding through as the empty string.
func (o *readyFilterObject) str(name string) string {
	raw, ok := o.raw(name)
	if !ok {
		return ""
	}
	var v *string
	if err := json.Unmarshal(raw, &v); err != nil || v == nil {
		o.invalid(name, "`"+name+"` must be a string")
		return ""
	}
	return *v
}

func (o *readyFilterObject) boolean(name string) bool {
	raw, ok := o.raw(name)
	if !ok {
		return false
	}
	var v *bool
	if err := json.Unmarshal(raw, &v); err != nil || v == nil {
		o.invalid(name, "`"+name+"` must be a boolean")
		return false
	}
	return *v
}

func (o *readyFilterObject) list(name string) []string {
	raw, ok := o.raw(name)
	if !ok {
		return nil
	}
	var v []string
	if err := json.Unmarshal(raw, &v); err != nil {
		o.invalid(name, "`"+name+"` must be an array of strings")
		return nil
	}
	return v
}

func (o *readyFilterObject) integer(name string) *int {
	raw, ok := o.raw(name)
	if !ok {
		return nil
	}
	var v *int
	if err := json.Unmarshal(raw, &v); err != nil || v == nil {
		o.invalid(name, "`"+name+"` must be an integer")
		return nil
	}
	return v
}

func (o *readyFilterObject) metadataFields(name string) map[string]string {
	entries := o.list(name)
	return splitMetadataFields(entries, func(bad string) {
		o.invalid(name, fmt.Sprintf("%q is not key=value", bad))
	})
}

// result reports the refusal claim_next earned, if any. A malformed value on a
// member this server DOES know is reported ahead of an unknown one, the query's
// ordering, because the two carry opposite client recoveries.
func (o *readyFilterObject) result() *Result {
	if o.res != nil {
		return o.res
	}
	var unknown []string
	for name := range o.members {
		if !o.read[name] {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	// One offender, chosen deterministically so a client dispatching on `param`
	// never sees it depend on map order.
	offender := slices.Min(unknown)
	res := InvalidArgument(o.param(offender), ReasonUnknownParameter,
		"`"+claimNextParam+"` carries the listReadyWork filter vocabulary and nothing else")
	return &res
}

// batchCloseItems validates `items` and projects it onto the role's items. It
// is batchCreateItems' body over a narrower item, and it refuses the same three
// request shapes for the same reasons.
func (s *Server) batchCloseItems(w http.ResponseWriter, r *http.Request, members map[string]json.RawMessage) ([]issueops.BatchCloseItem, bool) {
	raw, ok := members["items"]
	if !ok {
		s.fail(w, r, InvalidArgument("items", ReasonInvalidValue, "`items` is required"))
		return nil, false
	}
	var rawItems []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawItems); err != nil || rawItems == nil {
		s.fail(w, r, InvalidArgument("items", ReasonInvalidValue, "`items` must be an array of objects"))
		return nil, false
	}
	switch {
	case len(rawItems) == 0:
		s.fail(w, r, InvalidArgument("items", ReasonInvalidValue,
			"`items` must carry at least one issue; a close that closes nothing is refused rather than answered"))
		return nil, false
	case len(rawItems) > maxBatchCloseItems:
		s.fail(w, r, InvalidArgument("items", ReasonInvalidValue,
			fmt.Sprintf("`items` carries %d issues; the limit is %d per request", len(rawItems), maxBatchCloseItems)))
		return nil, false
	}

	items := make([]issueops.BatchCloseItem, 0, len(rawItems))
	for i, rawItem := range rawItems {
		if rawItem == nil {
			s.fail(w, r, InvalidArgument(batchCloseItemParam(i, ""), ReasonInvalidValue, "an item must be a JSON object"))
			return nil, false
		}
		if offender, unknown := unknownMember(rawItem, batchCloseItemMembers); unknown {
			s.failUnknownMember(w, r, batchCloseItemParam(i, offender), batchCloseItemMembers)
			return nil, false
		}
		item, res := batchCloseItem(i, rawItem)
		if res != nil {
			s.fail(w, r, *res)
			return nil, false
		}
		items = append(items, item)
	}
	return items, true
}

// batchCloseItem projects one decoded item onto the role's item.
//
// The id is BOUNDED HERE, which the single close gets from the custom-method
// dispatcher and this operation has no dispatcher to get it from: an id longer
// than the column, or carrying a control character a percent-escape decoded to,
// names no row that can exist. It is a 400 rather than a per-item `not_found`
// because it is a statement about the REQUEST — the batch never ran — and
// because reporting it as a miss would let a caller map this server's notion of
// a well-formed id.
func batchCloseItem(index int, raw map[string]json.RawMessage) (issueops.BatchCloseItem, *Result) {
	refuse := func(member, detail string) *Result {
		res := InvalidArgument(batchCloseItemParam(index, member), ReasonInvalidValue, detail)
		return &res
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return issueops.BatchCloseItem{}, refuse("", "an item must be a JSON object")
	}
	var wire apigen.BatchCloseItem
	if err := json.Unmarshal(encoded, &wire); err != nil {
		return issueops.BatchCloseItem{}, refuse("", "an item member carries the wrong JSON type")
	}
	// The custom-method dispatcher's own two checks, applied here because this
	// operation is not on its pattern.
	switch {
	case wire.Id == "":
		return issueops.BatchCloseItem{}, refuse("id", "`id` is required")
	case types.CheckFieldLen("id", wire.Id) != nil:
		return issueops.BatchCloseItem{}, refuse("id",
			fmt.Sprintf("`id` is %d characters; storage holds at most %d",
				utf8.RuneCountInString(wire.Id), types.MaxFieldLen))
	case strings.ContainsFunc(wire.Id, isControlChar):
		return issueops.BatchCloseItem{}, refuse("id", "`id` must not contain control characters")
	}
	reason := ""
	if wire.Reason != nil {
		// storedTextMember's rules, applied to an item member: the value lands
		// in a column a renderer prints, so an unfiltered C1 introducer would
		// make a close reason an escape-sequence payload.
		switch {
		case types.CheckFieldLen("reason", *wire.Reason) != nil:
			return issueops.BatchCloseItem{}, refuse("reason",
				fmt.Sprintf("`reason` is %d characters; storage holds at most %d",
					utf8.RuneCountInString(*wire.Reason), types.MaxFieldLen))
		case strings.ContainsFunc(*wire.Reason, isControlChar):
			return issueops.BatchCloseItem{}, refuse("reason", "`reason` must not contain control characters")
		}
		reason = *wire.Reason
	}
	return issueops.BatchCloseItem{IssueID: wire.Id, Reason: reason}, nil
}

// batchCloseItemParam names an item member the way a client reads it back off
// `param`: indexed, so an offender in a hundred-item request is found without a
// search. It is batchCreateItemParam's spelling, deliberately.
func batchCloseItemParam(index int, member string) string {
	if member == "" {
		return fmt.Sprintf("items[%d]", index)
	}
	return fmt.Sprintf("items[%d].%s", index, member)
}

// failBatchClose answers a request that never ran.
//
// The role's own error is reserved for request validation, cancellation and
// infrastructure — a non-nil error and populated outcomes are mutually
// exclusive — so there is nothing here to classify per item. The role's
// ErrValidation is defensively unreachable: an empty actor, an empty item list
// and a blank item id are all refused at the edge.
func (s *Server) failBatchClose(w http.ResponseWriter, r *http.Request, err error) {
	if !errors.Is(err, storage.ErrValidation) {
		s.failErr(w, r, err)
		return
	}
	s.event("request_refused", "request_id", requestInfo(r.Context()).id, "error", err.Error())
	s.fail(w, r, InvalidArgument("", ReasonInvalidValue,
		"the request was refused by this workspace's own validation; nothing was written"))
}
