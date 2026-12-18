// Contributed by gascity from bd-enterprise (internal/httpapi/import.go@b5794e35)
// to OSS beads under the MIT license.
package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// The wire adapter over issueops.Importer: `bd import`'s upsert of interchange
// rows, as ONE transaction.
//
// It carries the batch operations' posture verbatim. The actor is
// caller-ASSERTED provenance for the audit trail; hooks do not fire and the
// per-command auto-commit machinery does not run. A row's own created_by and
// its comments' authors are the ROW's provenance and pass through unchanged —
// who may write them is an authorization question the deployment in front of
// this server answers, not a value this surface rewrites.
//
// EVERYTHING ABOVE THE ROLE IS ARGUMENT VALIDATION that needs no database. What
// a row MEANS — whether its status and type are in this workspace's
// vocabulary, whether a stored row is newer, which of its edges can land —
// belongs to issueops.Importer. This file decodes a body four levels deep,
// applies the row defaults `bd import`'s parser applies, refuses the shapes
// the document refuses BY NAME, bounds every short text and integer a row
// carries to what storage holds, refuses timestamps from the future, and maps
// the role's typed row refusal onto the row it names.

const (
	// maxImportRows is the document's cap on `issues`. It bounds how long one
	// request may hold a write transaction, exactly as batchApply's does, and a
	// client chunks a larger import across requests (each converges on its
	// own).
	maxImportRows = 1000
	// maxImportBodyBytes is batchApply's body bound, shared for its reason: a
	// thousand rows carrying descriptions, comments and metadata is the shape
	// this has to admit.
	maxImportBodyBytes = maxApplyBatchBodyBytes
	// importDefaultSource names the history entry's source when the request
	// names none.
	importDefaultSource = "http"
	// importItemKind is the `item_kind` every row refusal carries: the rows
	// are homogeneous, so the kind is the operation's own.
	importItemKind = "import"
)

// The document's member list at each level of this body. Every schema is
// additionalProperties: false, so anything else is refused BY NAME — at the
// request, at a row, inside the row's `issue`, and inside each of the issue's
// nested records.
//
// The issue's members are not a list anyone keeps by hand: they are the
// canonical struct's JSON tags, computed by reflection, because the row IS a
// types.Issue (ImportIssue is x-go-type-pinned to it and joins the bijection
// test). A field added to the struct is a member this operation accepts in the
// same change that the bijection test forces into the document.
var (
	importRequestMembers    = []string{"actor", "allow_stale", "conflict_skip", "dry_run", "issues", "source"}
	importRowMembers        = []string{"issue", "wisp_plane"}
	importIssueMembers      = jsonMemberNames(reflect.TypeOf(types.Issue{}))
	importDependencyMembers = jsonMemberNames(reflect.TypeOf(types.Dependency{}))
	importCommentMembers    = jsonMemberNames(reflect.TypeOf(types.Comment{}))
	importBondRefMembers    = jsonMemberNames(reflect.TypeOf(types.BondRef{}))
)

// importNestedArrays are the issue members that carry arrays of records, each
// checked member-by-member like the levels above them.
var importNestedArrays = []struct {
	member  string
	allowed []string
}{
	{"dependencies", importDependencyMembers},
	{"comments", importCommentMembers},
	{"bonded_from", importBondRefMembers},
}

// jsonMemberNames is the set of JSON member names encoding/json reads into rt,
// sorted: tagged names, untagged exported fields under their Go name, embedded
// structs flattened, and `json:"-"` fields excluded.
func jsonMemberNames(rt reflect.Type) []string {
	var out []string
	var walk func(reflect.Type)
	walk = func(rt reflect.Type) {
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			tag := f.Tag.Get("json")
			if tag == "-" {
				continue
			}
			name, _, _ := strings.Cut(tag, ",")
			if f.Anonymous && name == "" {
				ft := f.Type
				if ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				if ft.Kind() == reflect.Struct {
					walk(ft)
					continue
				}
			}
			if !f.IsExported() {
				continue
			}
			if name == "" {
				name = f.Name
			}
			out = append(out, name)
		}
	}
	walk(rt)
	slices.Sort(out)
	return slices.Compact(out)
}

// handleImportIssues lands the request's rows as one transaction, or refuses
// the whole request before anything is written.
func (s *Server) handleImportIssues(w http.ResponseWriter, r *http.Request) {
	if !s.requireNoQuery(w, r) {
		return
	}
	if !s.requireJSONContent(w, r) {
		return
	}
	request, ok := s.importRequest(w, r, time.Now())
	if !ok {
		return
	}

	// The one-wide large-write slot batchApply takes, for the same reason and
	// at the same threshold: at most one oversized transaction holds a write
	// connection at a time, under the extended budget built when it is
	// admitted. A request at or under the threshold never touches it.
	if len(request.Issues) > largeApplyItemThreshold {
		runCtx, release, err := s.acquireLargeApply(r.Context())
		if err != nil {
			s.failImport(w, r, err)
			return
		}
		defer release()
		r = r.WithContext(runCtx)
	}

	importer, err := s.importer(r)
	if err != nil {
		s.failImport(w, r, err)
		return
	}
	result, err := importer.ImportBatch(r.Context(), request)
	if err != nil {
		s.failImport(w, r, err)
		return
	}
	// COUNTS ONLY. A row is user content — titles, descriptions, comment text
	// — and the operator's log is not where it belongs.
	s.event("import_applied", "request_id", requestInfo(r.Context()).id,
		"rows", len(request.Issues), "applied", result.Created,
		"stale_rejected", len(result.StaleRejectedIDs),
		"skipped_dependencies", len(result.SkippedDependencies),
		"dry_run", request.DryRun)
	writeJSON(w, importResponse(request, result))
}

// importRequest decodes and validates the body, and reports whether the
// request may proceed. Every refusal here happens BEFORE any database work,
// which is what lets these 400s reflect the caller's own input back.
func (s *Server) importRequest(w http.ResponseWriter, r *http.Request, now time.Time) (issueops.ImportBatchRequest, bool) {
	refuse := func(res *Result) (issueops.ImportBatchRequest, bool) {
		s.fail(w, r, *res)
		return issueops.ImportBatchRequest{}, false
	}

	members, res := decodeJSONObject(w, r, maxImportBodyBytes)
	if res != nil {
		return refuse(res)
	}
	if offender, unknown := unknownMember(members, importRequestMembers); unknown {
		s.failUnknownMember(w, r, offender, importRequestMembers)
		return issueops.ImportBatchRequest{}, false
	}
	actor, ok := s.bodyActor(w, r, members)
	if !ok {
		return issueops.ImportBatchRequest{}, false
	}
	allowStale, res := applyBoolMember(members, "", "allow_stale")
	if res != nil {
		return refuse(res)
	}
	conflictSkip, res := applyBoolMember(members, "", "conflict_skip")
	if res != nil {
		return refuse(res)
	}
	dryRun, res := applyBoolMember(members, "", "dry_run")
	if res != nil {
		return refuse(res)
	}
	source, res := applyTextMember(members, "", "source")
	if res != nil {
		return refuse(res)
	}
	if strings.TrimSpace(source) == "" {
		source = importDefaultSource
	}
	issues, res := importRows(members, now)
	if res != nil {
		return refuse(res)
	}
	// No Memories and no SyncIssuePrefix: neither is on the wire. Memories
	// ride their own operation, and the served workspace owns its prefix — an
	// import must not be a way to rewrite it. SkipPrefixValidation is what
	// `bd import` has always done: interchange rows keep their ids, foreign
	// prefixes included.
	return issueops.ImportBatchRequest{
		Actor:                actor,
		Issues:               issues,
		AllowStale:           allowStale,
		SkipPrefixValidation: true,
		Source:               source,
		ConflictSkip:         conflictSkip,
		DryRun:               dryRun,
	}, true
}

// importRows validates `issues` and projects it onto the role's rows, in
// request order.
func importRows(members map[string]json.RawMessage, now time.Time) ([]*types.Issue, *Result) {
	refuse := func(detail string) *Result {
		res := InvalidArgument("issues", ReasonInvalidValue, detail)
		return &res
	}
	raw, ok := members["issues"]
	if !ok {
		return nil, refuse("`issues` is required")
	}
	var rawRows []json.RawMessage
	if err := json.Unmarshal(raw, &rawRows); err != nil || rawRows == nil {
		return nil, refuse("`issues` must be an array of rows")
	}
	switch {
	case len(rawRows) == 0:
		return nil, refuse("`issues` must carry at least one row; a request that writes nothing is refused rather than answered")
	case len(rawRows) > maxImportRows:
		return nil, refuse(fmt.Sprintf("`issues` carries %d rows; the limit is %d per request", len(rawRows), maxImportRows))
	}

	issues := make([]*types.Issue, 0, len(rawRows))
	for i, rawRow := range rawRows {
		issue, res := importRow(i, rawRow, now)
		if res != nil {
			return nil, res
		}
		issues = append(issues, issue)
	}
	return issues, nil
}

// importRow projects one row onto the role's issue. A refusal names the row
// in `param` and carries the row's index (and its id, once one was read) in
// the `item_*` members, exactly as a refusal the role raises does.
func importRow(index int, encoded json.RawMessage, now time.Time) (*types.Issue, *Result) {
	rowParam := fmt.Sprintf("issues[%d]", index)
	issueParam := rowParam + ".issue"
	id := ""
	refuse := func(param, detail string) (*types.Issue, *Result) {
		res := InvalidArgument(param, ReasonInvalidValue, detail).WithBatchItem(index, importItemKind, "", importEchoID(id))
		return nil, &res
	}
	unknown := func(prefix, offender string, allowed []string) (*types.Issue, *Result) {
		if len(allowed) > 12 {
			// The interchange record's member list is the whole of
			// types.Issue's encoding; spelling all of it in a detail would
			// bury the offender, which `param` already names.
			res := InvalidArgument(prefix+"."+offender, ReasonUnknownParameter,
				"this member is not part of the interchange record (ImportIssue)").WithBatchItem(index, importItemKind, "", importEchoID(id))
			return nil, &res
		}
		res := applyUnknownMember(prefix+".", offender, allowed).WithBatchItem(index, importItemKind, "", importEchoID(id))
		return nil, &res
	}

	var row map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &row); err != nil || row == nil {
		return refuse(rowParam, "a row must be a JSON object")
	}
	if offender, bad := unknownMember(row, importRowMembers); bad {
		return unknown(rowParam, offender, importRowMembers)
	}
	rawIssue, ok := row["issue"]
	if !ok {
		return refuse(issueParam, "`issue` is required")
	}
	var issueMembers map[string]json.RawMessage
	if err := json.Unmarshal(rawIssue, &issueMembers); err != nil || issueMembers == nil {
		return refuse(issueParam, "`issue` must be a JSON object")
	}
	if offender, bad := unknownMember(issueMembers, importIssueMembers); bad {
		return unknown(issueParam, offender, importIssueMembers)
	}
	// The nested records are checked member-by-member too, and an entry must be
	// an object: a `null` entry would reach the role as a nil record.
	for _, nested := range importNestedArrays {
		rawList, present := issueMembers[nested.member]
		if !present || string(rawList) == "null" {
			continue
		}
		listParam := issueParam + "." + nested.member
		var entries []json.RawMessage
		if err := json.Unmarshal(rawList, &entries); err != nil {
			return refuse(listParam, "`"+nested.member+"` must be an array of objects")
		}
		for j, rawEntry := range entries {
			entryParam := fmt.Sprintf("%s[%d]", listParam, j)
			var entry map[string]json.RawMessage
			if err := json.Unmarshal(rawEntry, &entry); err != nil || entry == nil {
				return refuse(entryParam, "each entry of `"+nested.member+"` must be a JSON object")
			}
			if offender, bad := unknownMember(entry, nested.allowed); bad {
				return unknown(entryParam, offender, nested.allowed)
			}
		}
	}

	issue := &types.Issue{}
	if err := json.Unmarshal(rawIssue, issue); err != nil {
		param, detail := issueParam, "`issue` does not decode as an interchange record"
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) && typeErr.Field != "" {
			param = issueParam + "." + typeErr.Field
			detail = fmt.Sprintf("`%s` must be a JSON %s", typeErr.Field, importJSONKind(typeErr.Type))
		} else {
			var timeErr *time.ParseError
			if errors.As(err, &timeErr) {
				detail = "a timestamp in `issue` is not an RFC 3339 date-time"
			}
		}
		return refuse(param, detail)
	}
	id = issue.ID
	// The defaults `bd import`'s own parser applies to every row it reads
	// (status `open`, issue_type `task`; priority keeps its zero, P0, exactly
	// as there). This handler IS that parse step for the wire, so a row that
	// omits them lands as the same line would land through `bd import`, rather
	// than being refused by the role for an empty status the document never
	// required.
	issue.SetDefaults()

	wispPlane, res := applyBoolMember(row, rowParam+".", "wisp_plane")
	if res != nil {
		withItem := res.WithBatchItem(index, importItemKind, "", importEchoID(id))
		return nil, &withItem
	}
	issue.WispPlaneOverride = nil
	if _, present := row["wisp_plane"]; present {
		issue.WispPlaneOverride = &wispPlane
	}

	if param, detail := issueops.ImportRowRefusal(issueParam, issue, now); param != "" {
		return refuse(param, detail)
	}
	return issue, nil
}

// importEchoID is the row id a refusal may echo in `item_issue_id`: the id as
// sent, unless it carries a U+0000, which no stored value can hold and which a
// client must not have reflected back into its logs or terminal. Such a row is
// still named by `item_index`.
func importEchoID(id string) string {
	if strings.ContainsRune(id, 0) {
		return ""
	}
	return id
}

// importJSONKind names the JSON kind a Go type decodes from, for a type
// mismatch's detail.
func importJSONKind(rt reflect.Type) string {
	if rt == nil {
		return "value of another type"
	}
	switch rt.Kind() {
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return "number"
	case reflect.Slice, reflect.Array:
		return "array"
	case reflect.Map, reflect.Struct:
		return "object"
	default:
		return "value of another type"
	}
}

// importResponse projects the role's result onto the wire. `ids` is read off
// the request's rows AFTER the call: a landed batch hands its normalized rows
// back, and every row carried an explicit id, so the list is the request's own
// ids in request order either way. Every array is non-nil, as the document
// promises.
func importResponse(request issueops.ImportBatchRequest, result issueops.ImportBatchResult) apigen.ImportIssuesResponse {
	ids := make([]string, 0, len(request.Issues))
	for _, issue := range request.Issues {
		ids = append(ids, issue.ID)
	}
	stale := append([]string{}, result.StaleRejectedIDs...)
	retired := append([]string{}, result.RetiredIDs...)
	skipped := make([]apigen.ImportSkippedDependency, 0, len(result.SkippedDependencies))
	for _, dep := range result.SkippedDependencies {
		skipped = append(skipped, apigen.ImportSkippedDependency{
			IssueId:     dep.IssueID,
			DependsOnId: dep.DependsOnID,
			Reason:      dep.Reason,
		})
	}
	return apigen.ImportIssuesResponse{
		Applied:             result.Created,
		Ids:                 ids,
		StaleRejectedIds:    stale,
		RetiredIds:          &retired,
		SkippedDependencies: skipped,
		DryRun:              request.DryRun,
	}
}

// failImport answers a refused import.
//
// A row the role refused on its content is an *issueops.ImportRowError: the
// 400 names that row (`param: issues[i].issue`) and carries its index and id
// in the `item_*` members. Any other ErrValidation is the request's own and is
// named on `issues`. NEITHER QUOTES THE ROLE'S MESSAGE — 4xx details reflect
// the caller's input back, never server internals — and the real refusal goes
// to the operator's log with the request id. A row refused because an id it
// carries is already held (ErrAlreadyExists: its own id on the other plane, or
// a comment's id on a different comment) says so in a fixed detail of its own,
// because "validation" would send the caller to the wrong member. Everything
// else is the shared classification: busy (including the large-write slot),
// unavailable, or 500.
func (s *Server) failImport(w http.ResponseWriter, r *http.Request, err error) {
	var rowErr *issueops.ImportRowError
	switch {
	case errors.As(err, &rowErr):
		s.refusedApplyBatch(r, err)
		detail := "this row was refused by this workspace's own validation (its status, type, priority, metadata or another value); nothing was written"
		if errors.Is(err, storage.ErrAlreadyExists) {
			detail = "an id this row carries is already held by a different record (the row's `id` by a row on the other plane — issues and wisps share one id space — or a comment's `id` by a different comment); nothing was written"
		}
		res := InvalidArgument(fmt.Sprintf("issues[%d].issue", rowErr.Index), ReasonInvalidValue, detail).
			WithBatchItem(rowErr.Index, importItemKind, "", importEchoID(rowErr.IssueID))
		s.fail(w, r, res)
	case errors.Is(err, storage.ErrValidation):
		s.refusedApplyBatch(r, err)
		s.fail(w, r, InvalidArgument("issues", ReasonInvalidValue,
			"the import was refused by this workspace's own validation; nothing was written"))
	default:
		s.failErr(w, r, err)
	}
}
