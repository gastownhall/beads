// Contributed by gascity from bd-enterprise (internal/enterprise/httpstore/role_reader.go@49d1df2f6)
// to OSS beads under the MIT license.
package httpclient

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/encode"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// httpReader is issueops.Reader over the v0 wire (design D8 row 1): Ready is
// listReadyWork, List is listIssues, Get is getIssue.
//
// It builds no filter and applies no default. Both request types are handed to
// the encoder whole, and the SERVER runs the same two workapi builders a local
// command would — against its own authoritative vocabulary, which is what heals
// L7's degraded client-side status/type set for every query that goes through
// here. What stays on this side is the part the wire genuinely cannot carry:
// the display order, the caller-supplied keyset position and the MaxRows cap,
// all three of them ledgered client-side in the encoder table and all three
// implemented in list_walk.go.
type httpReader struct{ store *Store }

// Ready serves listReadyWork.
//
// One request, no paging: the operation publishes no cursor, so `limit` and the
// server's own has_more ARE the page contract. An Offset is refused by the
// encoder rather than dropped — ready work carries no keyset position, so there
// is no honest way to page it (E-ReadyRequest.Offset).
//
// An explicit Limit of 0 (unlimited) is NOT sent as `limit=0`: it becomes one
// request bounded at the client cap plus one, refused past the cap rather than
// truncated (unlimited_read.go).
func (r httpReader) Ready(ctx context.Context, req issueops.ReadyRequest) (issueops.IssuePage, error) {
	params, err := encode.ReadyParams(req)
	if err != nil {
		return issueops.IssuePage{}, r.store.inexpressible("Reader.Ready", err)
	}
	readCap, err := boundUnlimitedPage(params, req.Limit != nil && *req.Limit == 0)
	if err != nil {
		return issueops.IssuePage{}, err
	}
	var body apigen.ReadyPage
	if err := r.store.dispatch(ctx, wire.Request{
		Op:     wire.OpListReadyWork,
		Method: http.MethodGet,
		Path:   wire.PathReady,
		Query:  params,
	}, &body); err != nil {
		return issueops.IssuePage{}, err
	}
	rows := wireRows(body.Items, req.Brief)
	// gastownhall/beads#8991: a row the metadata filter does not admit proves
	// the server ignored it, and only then is the page read again with the
	// filter applied here (readyByMetadata). When every row matches, the page
	// is the right one: the server's rows are a prefix of its order, and a
	// prefix of matching rows is the prefix of the matching rows. Only
	// has_more can then count rows a server applying the filter would have
	// left out. Against bd serve every row matches, so this costs nothing.
	if metadata := newMetadataFilter(req.HasMetadataKey, req.MetadataFields); !metadata.admitsAllRows(rows) {
		limit := defaultReadyLimit
		if req.Limit != nil {
			limit = *req.Limit
		}
		rows, hasMore, _, err := r.store.readyByMetadata(ctx, params, limit, req.Brief, metadata)
		if err != nil {
			return issueops.IssuePage{}, err
		}
		return issueops.IssuePage{Items: rows, HasMore: hasMore}, nil
	}
	if err := checkUnlimitedPage(wire.OpListReadyWork, readCap, len(body.Items), body.HasMore); err != nil {
		return issueops.IssuePage{}, err
	}
	return issueops.IssuePage{Items: rows, HasMore: body.HasMore}, nil
}

// List serves listIssues, through the pager in list_walk.go.
//
// `--title-contains` is folded onto `title` first (encode.FoldTitleContains:
// the two compile to one predicate), so it is gated by issues.list.title like
// `--title` is, and refused before the dial against a server without it.
func (r httpReader) List(ctx context.Context, req issueops.ListRequest) (issueops.IssuePage, error) {
	req = encode.FoldTitleContains(req)
	if err := r.refuseUnservedListFilters(ctx, req); err != nil {
		return issueops.IssuePage{}, err
	}
	params, err := encode.ListParams(req)
	if err != nil {
		return issueops.IssuePage{}, r.store.inexpressible("Reader.List", err)
	}
	return r.store.walkIssues(ctx, params, req)
}

// tokenedListFilters are the ListRequest members listIssues carries only on a
// server advertising a behavior token of their own, each with that token:
// `bd search`'s text (S26), `bd list --title`, `--id` and `--no-assignee`
// (S15b), and the rest of `bd list`'s filters behind issues.list.filters.
// `--title-contains` is folded onto TitleSearch first
// (encode.FoldTitleContains), so alone it is gated by issues.list.title;
// only one that differs from `--title` keeps TitleContains, which rides
// `title_contains` with the filters.
// Order decides which token a request carrying several names; each refusal is
// complete on its own, so any order is honest.
var tokenedListFilters = []struct {
	token string
	set   func(issueops.ListRequest) bool
}{
	{wire.CapListSearch, func(r issueops.ListRequest) bool { return r.Query != "" }},
	{wire.CapListNoAssignee, func(r issueops.ListRequest) bool { return r.NoAssignee }},
	{wire.CapListTitle, func(r issueops.ListRequest) bool { return r.TitleSearch != "" }},
	// An id set naming no id (only commas and blanks) sends no `id`, so it
	// needs no token.
	{wire.CapListIDs, func(r issueops.ListRequest) bool {
		return strings.TrimSpace(strings.ReplaceAll(r.IDFilter, ",", "")) != ""
	}},
	// The rest of `bd list`'s filter vocabulary, one token for the set: the
	// members are encode.ListFiltersMembers, the same list the encoder emits
	// from, so a member cannot ride the wire without asking for the token.
	{wire.CapListFilters, encode.ListFiltersSet},
}

// refuseUnservedListFilters is the pre-dial gate for the tokened members. An
// older server answers each one's parameter with 400 unknown_parameter, so a
// request carrying one against a server that does not advertise its token is
// refused HERE, with the typed capability error naming that token: never a
// round trip that is refused anyway, and never a wider listing (the
// unsearched one, every in-progress bead instead of the unassigned ones, the
// whole workspace instead of an id set) passed off as the answer.
//
// listIssues is a baseline operation, so dispatch preflights nothing for it;
// this is the one handshake a tokened request costs, and a request without
// any of these members never asks for it.
func (r httpReader) refuseUnservedListFilters(ctx context.Context, req issueops.ListRequest) error {
	var snap *apigen.ContextResponse
	for _, f := range tokenedListFilters {
		if !f.set(req) {
			continue
		}
		if snap == nil {
			var err error
			if snap, err = r.store.snapshot(ctx); err != nil {
				return err
			}
		}
		if snap == nil || !slices.Contains(snap.Capabilities, f.token) {
			return r.store.unsupportedCapability("Reader.List", f.token)
		}
	}
	return nil
}

// Get serves getIssue, including the two landed include parameters that retired
// ledger row L4.
//
// A 404 arrives as the `not_found` problem code, which the wire's problem
// mapper has already turned into issueops.ErrNotFound — the same sentinel a
// local miss answers with — so the role's "a miss is ErrNotFound, a backend
// failure passes through unchanged" promise holds without a single decision
// here. The nil detail view on any error is the other half of it.
func (r httpReader) Get(ctx context.Context, req issueops.GetRequest) (*issueops.IssueDetails, error) {
	id, params := encode.GetTarget(req)
	path, err := wire.IssuePath(id)
	if err != nil {
		return nil, err
	}
	var details types.IssueDetails
	if err := r.store.dispatch(ctx, wire.Request{
		Op:      wire.OpGetIssue,
		Method:  http.MethodGet,
		Path:    path,
		Query:   params,
		IssueID: id,
	}, &details); err != nil {
		return nil, err
	}
	// Issue.RowVersion is json:"-"; the wire's only spelling of the token is
	// Revision (the decimal string getIssue publishes), so a bare decode
	// leaves RowVersion at its zero value on every read — a guarded write
	// built off this result would carry a token the row never held, same as
	// bd-enterprise's (*Store).GetIssue bridge below and the write
	// responses parseRevision already stitches this way.
	version, err := parseRevision("getIssue", details.Revision)
	if err != nil {
		return nil, err
	}
	details.Issue.RowVersion = version
	return &details, nil
}

// wireRows lifts a wire page onto the pointer slice the role's page carries,
// and stamps the projection marker the wire cannot carry.
//
// The element type is an ALIAS of types.IssueWithCounts — the same struct the
// server projects onto and the same one `bd list --json` marshals — so this
// takes an address and copies nothing under the header. The result is never
// nil: an empty page is an empty slice on every surface, and a caller must not
// have to tell null from empty to learn that nothing matched.
//
// brief IS A PARAMETER RATHER THAN A FIELD ON ANYTHING, so every page decode on
// this client has to answer the question. types.Issue.IsLitePartial is
// `json:"-"` — it never crosses — and a `brief` page therefore arrives
// byte-identical to a page of genuinely textless rows. The only thing that can
// tell them apart is having ASKED, which is what issueops.ListRequest.Brief's
// own leaf says a wire consumer distinguishes them by, and this client is the
// consumer that asked. A call site that could forget it would be a page whose
// rows lie about being whole; making it an argument means the compiler asks.
//
// IT IS NEVER STAMPED ON A HYDRATED READ. The marker means "the heavy columns
// were not selected", so setting it on a full page would send a caller to
// refetch a body it already has — the same defect as the missing stamp, pointed
// the other way.
func wireRows(items []apigen.IssueWithCounts, brief bool) []*types.IssueWithCounts {
	out := make([]*types.IssueWithCounts, 0, len(items))
	for i := range items {
		row := &items[i]
		if brief && row.Issue != nil {
			row.IsLitePartial = true
		}
		out = append(out, row)
	}
	return out
}
