package httpapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// Core's resource primitives over bd's issues (OPS-1506, slice 2).
// [EXPERIMENTAL]
//
// Each primitive is one call into bd's own domain layer, the roles bd's
// commands call, and never a composition of other primitives:
//
//	show       GET    /{id}            BatchGetter.GetMany
//	enumerate  GET    /-/enumerate     Reader.List, keyset-paged
//	pull       GET    /sys/enumerations/{token}/-/pull
//	                                   Reader.List from the cursor's position
//	create     POST   /-/create        Lifecycle.Create
//	put        PUT    /{id}            Lifecycle.Update (or Create when absent)
//	patch      PATCH  /{id}            Lifecycle.Update
//	delete     DELETE /{id}            Deleter.Delete
//	export     GET    /-/export        issueops.ReadExport   (bdp_bulk.go)
//	import     POST   /-/import        Importer.ImportBatch  (bdp_bulk.go)
//
// A write that guards on the current state (put, patch, delete) reads the
// issue first and then writes under ExpectedVersion, the row's opaque
// RowVersion: the write is one transaction that lands only if the row is
// still the one the guard was evaluated against, so a guard and its write
// can never see two different issues. A lost race is retried from the read.
//
// The scope is `unversioned` and `reusable`: no Rev is minted or accepted
// (If-Match is declined, ifRevision: false), and a deleted id is simply
// absent. `revisions` is not offered, and dependencies are not resources
// here: they stay reachable through the operations.

// bdpMaxLimit is the largest page enumerate or a pull of its channel
// returns (EnumerateCaps.maxLimit), and the page an absent limit gets.
const bdpMaxLimit = 1000

// bdpEnumerationsPrefix is where the channels enumerate opens live. A
// channel's id carries its selection (the where it was opened with), so the
// channel needs no state on the server and is never retired.
const bdpEnumerationsPrefix = "sys/enumerations/"

// bdpWriteRetries bounds how often a guarded write re-reads after losing
// the race to another writer.
const bdpWriteRetries = 3

// maxBDPWriteBodyBytes bounds a create, put or patch body.
const maxBDPWriteBodyBytes = 4 << 20

// bdpDefaultActor is the actor a write records when the request names none.
const bdpDefaultActor = "bdp"

// bdpRefBody is a ResourceRef answer: the id alone (unversioned).
type bdpRefBody struct {
	ID string `json:"id"`
}

// bdpWriteProblem answers err as a Core Problem: a state refusal as the
// write's own 409 failure, anything else as bdpClassify maps it.
func (s *Server) bdpWriteProblem(w http.ResponseWriter, r *http.Request, err error) {
	rec := requestInfo(r.Context())
	var tf *bdpTestFailed
	if errors.As(err, &tf) {
		s.failBDP(w, r, "precondition-failed", "patch: "+tf.Error())
		return
	}
	if failure := bdpStateRefusal(err); failure != nil {
		// OPEN(core): failure codes pending #638. A plain put, patch or
		// delete refused for the issue's state "has no home yet" (asdesired,
		// "A refusal because of the issue's state is the operation's own
		// failure"): it is answered as call answers it, 409, as a Problem
		// whose code is the failure code and whose v0 member is bd's own.
		rec.code = Code(failure.Code)
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(bdpV0Upstream{
			bdpProblem: bdpProblem{
				Type: bdpProblemTypePrefix + failure.Code, Title: "Refused for the resource's state",
				Status: http.StatusConflict, Code: failure.Code, Retry: bdpRetry(http.StatusConflict), Detail: failure.Detail,
			},
			V0: failure.V0,
		})
		return
	}
	status, problem := bdpClassify(err)
	rec.code = Code(problem.Code)
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(problem)
}

// bdpResourceID is the issue id a resource-level request names: the path
// below the scope, one segment. ok is false for any other path.
func bdpResourceID(r *http.Request) (string, bool) {
	id := strings.TrimPrefix(r.URL.Path, BDPMountPath+"/")
	if id == "" || id == r.URL.Path || strings.Contains(id, "/") || id == "-" {
		return "", false
	}
	return id, true
}

// bdpNonIssueWrite answers a write at an id that is no issue's: a system
// resource is read-only (capability-not-supported, as before this slice),
// and any other path is no resource this scope hosts.
func (s *Server) bdpNonIssueWrite(w http.ResponseWriter, r *http.Request, primitive string) {
	path := strings.TrimPrefix(r.URL.Path, BDPMountPath+"/")
	if path == "sys" || strings.HasPrefix(path, "sys/") {
		s.failBDP(w, r, "capability-not-supported", primitive+": this scope's system resources are read-only")
		return
	}
	if primitive == "put" {
		s.failBDP(w, r, "invalid-parameter", "put: this scope hosts only issues, each at a one-segment id (core.lumen.md#d8-400)")
		return
	}
	s.failBDP(w, r, "resource-not-found", r.Method+" /"+path)
}

// bdpActor is the actor a write records: the first principal the request's
// BDP-Provenance header attests (core.lumen#CallerProvenance), its
// displayName or else its id.
//
// OPEN(core): Core's provenance is optional on every write, and bd records
// an actor on every one. A write that attests no principal is recorded as
// bdpDefaultActor, where bd v0 refused it for want of `actor`.
func bdpActor(r *http.Request) (string, error) {
	return bdpActorOr(r, bdpDefaultActor)
}

// A signed comment requires a real principal even if other writes accept
// the default actor. An empty fallback refuses missing attribution.
func bdpActorOr(r *http.Request, fallback string) (string, error) {
	raw := strings.TrimSpace(r.Header.Get("BDP-Provenance"))
	if raw == "" {
		if fallback == "" {
			return "", bdpFail("invalid-parameter", "BDP-Provenance requires a principal")
		}
		return fallback, nil
	}
	var prov struct {
		Principals []struct {
			ID          string   `json:"id"`
			DisplayName string   `json:"displayName,omitempty"`
			Roles       []string `json:"roles,omitempty"`
		} `json:"principals,omitempty"`
		Message  string          `json:"message,omitempty"`
		Metadata json.RawMessage `json:"metadata,omitempty"`
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&prov); err != nil {
		return "", bdpFail("invalid-parameter", "BDP-Provenance: not a CallerProvenance (core.lumen#CallerProvenance): %v", err)
	}
	for _, p := range prov.Principals {
		if p.ID == "" {
			return "", bdpFail("invalid-parameter", "BDP-Provenance: a principal names its id")
		}
	}
	if len(prov.Principals) == 0 {
		if fallback == "" {
			return "", bdpFail("invalid-parameter", "BDP-Provenance requires a principal")
		}
		return fallback, nil
	}
	name := prov.Principals[0].DisplayName
	if strings.TrimSpace(name) == "" {
		name = prov.Principals[0].ID
	}
	actor, res := validateNameMember("actor", name)
	if res != nil {
		return "", bdpFail("invalid-parameter", "BDP-Provenance: the principal cannot be recorded as bd's actor: %s", bdpResultDetail(*res))
	}
	return actor, nil
}

func bdpResultDetail(res Result) string {
	if res.Problem.Detail != nil {
		return *res.Problem.Detail
	}
	return res.Problem.Title
}

// bdpQuery checks a request's query against the parameters a primitive
// takes. Core's projection and ordering parameters are named so their
// refusal says what is not offered.
func bdpQuery(r *http.Request, primitive string, allowed ...string) (map[string]string, error) {
	q := r.URL.Query()
	out := map[string]string{}
	for name, values := range q {
		switch {
		case contains(allowed, name):
		case name == "select" || name == "include" || name == "omit" || name == "expand":
			return nil, bdpFail("invalid-parameter", "%s: %s: this scope honors no projection (selector: false)", primitive, name)
		case name == "sort":
			return nil, bdpFail("invalid-parameter", "%s: sort: this scope offers no server-side sort (sort: false)", primitive)
		default:
			return nil, bdpFail("invalid-parameter", "%s: unknown query parameter %q", primitive, name)
		}
		if len(values) != 1 {
			return nil, bdpFail("invalid-parameter", "%s: %s is given more than once", primitive, name)
		}
		out[name] = values[0]
	}
	return out, nil
}

// bdpBoolParam reads a boolean query parameter.
func bdpBoolParam(q map[string]string, name string) (bool, error) {
	v, ok := q[name]
	if !ok {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, bdpFail("invalid-parameter", "%s: want true or false", name)
	}
	return b, nil
}

// bdpLimit reads a page size: absent is the maximum, a larger one clamps,
// and one below min is invalid.
func bdpLimit(q map[string]string, min int) (int, error) {
	v, ok := q["limit"]
	if !ok {
		return bdpMaxLimit, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < min {
		return 0, bdpFail("invalid-parameter", "limit: want an integer of at least %d", min)
	}
	if n > bdpMaxLimit {
		n = bdpMaxLimit
	}
	return n, nil
}

// bdpReadIssue reads one issue, nil when there is none.
func (s *Server) bdpReadIssue(r *http.Request, id string) (*types.Issue, error) {
	bg, err := s.batchGetter(r)
	if err != nil {
		return nil, err
	}
	res, err := bg.GetMany(r.Context(), issueops.GetManyRequest{IDs: []string{id}})
	if err != nil {
		return nil, err
	}
	for _, is := range res.Issues {
		if is != nil && is.ID == id {
			return is, nil
		}
	}
	return nil, nil
}

// bdpRepValue is an issue's representation as a generic JSON value; nil
// for an absent issue.
func bdpRepValue(is *types.Issue) (map[string]any, error) {
	if is == nil {
		return nil, nil
	}
	return bdpGeneric(bdpRepOf(is))
}

// bdpGuard reads the `?precondition=` state guard.
func bdpGuard(q map[string]string) (bdpFilter, error) {
	raw, ok := q["precondition"]
	if !ok {
		return nil, nil
	}
	return bdpParseFilter("precondition", []byte(raw))
}

// bdpCheckGuard evaluates a state guard against the current issue (nil when
// absent: every member absent, so only `missing` matches).
func bdpCheckGuard(guard bdpFilter, cur *types.Issue) error {
	if guard == nil {
		return nil
	}
	rep, err := bdpRepValue(cur)
	if err != nil {
		return err
	}
	if !guard.match(rep, bdpSupertypes) {
		return bdpFail("precondition-failed", "the resource does not satisfy the precondition")
	}
	return nil
}

// bdpShow answers GET /{id}: show (core.lumen#show).
func (s *Server) bdpShow(w http.ResponseWriter, r *http.Request) {
	id, ok := bdpResourceID(r)
	if !ok {
		s.bdpUnrouted(w, r)
		return
	}
	if _, err := bdpQuery(r, "show"); err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	is, err := s.bdpReadIssue(r, id)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	if is == nil {
		s.failBDP(w, r, "resource-not-found", "GET /"+id)
		return
	}
	writeJSON(w, bdpRepOf(is))
}

// bdpResourcePage is core.lumen#ResourcePage.
type bdpResourcePage struct {
	Items   []bdpIssueRep `json:"items"`
	Cursor  string        `json:"cursor,omitempty"`
	Channel *bdpRefBody   `json:"channel,omitempty"`
}

// bdpChannelToken is the channel id segment that carries a selection.
func bdpChannelToken(where []byte) string {
	return base64.RawURLEncoding.EncodeToString(where)
}

// bdpEnumerate answers GET /-/enumerate (core.lumen#enumerate).
func (s *Server) bdpEnumerate(w http.ResponseWriter, r *http.Request) {
	q, err := bdpQuery(r, "enumerate", "where", "limit")
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	where := []byte("[]")
	if raw, ok := q["where"]; ok {
		var buf bytes.Buffer
		if err := json.Compact(&buf, []byte(raw)); err != nil {
			s.failBDP(w, r, "invalid-parameter", "where: not a Filter, a JSON array of conditions (core.lumen#Filter)")
			return
		}
		where = buf.Bytes()
	}
	filter, err := bdpParseFilter("where", where)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	limit, err := bdpLimit(q, 0)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	// Each answer opens its own channel (core.lumen#enumerate).
	w.Header().Set("Cache-Control", "no-store")
	channel := &bdpRefBody{ID: bdpEnumerationsPrefix + bdpChannelToken(where)}
	if limit == 0 {
		writeJSON(w, bdpResourcePage{Items: []bdpIssueRep{}, Channel: channel})
		return
	}
	items, cursor, err := s.bdpScan(r, filter, nil, limit)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	page := bdpResourcePage{Items: items}
	if cursor != "" {
		page.Cursor, page.Channel = cursor, channel
	}
	writeJSON(w, page)
}

// bdpEnumerationPull answers GET /sys/enumerations/{token}/-/pull: pull on
// a channel enumerate opened, in the page transport. The selection rides
// the channel's id and was checked when enumerate opened it; a pull carries
// only a position and a window size.
func (s *Server) bdpEnumerationPull(w http.ResponseWriter, r *http.Request) {
	requestInfo(r.Context()).op = "bdpPull:/" + strings.TrimSuffix(bdpEnumerationsPrefix, "/")
	where, err := base64.RawURLEncoding.DecodeString(r.PathValue("token"))
	if err != nil {
		s.failBDP(w, r, "resource-not-found", "no such channel")
		return
	}
	filter, err := bdpParseFilter("where", where)
	if err != nil {
		s.failBDP(w, r, "resource-not-found", "no such channel")
		return
	}
	q, err := bdpQuery(r, "pull", "after", "limit", "format", "transport")
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	for _, name := range []string{"format", "transport"} {
		if v, ok := q[name]; ok && v != "page" {
			s.failBDP(w, r, "invalid-parameter", name+": an enumeration is pulled in the page transport only")
			return
		}
	}
	var after *cursorPosition
	if raw, ok := q["after"]; ok {
		pos, ok := decodeCursor(raw, orderCreated)
		if !ok {
			s.failBDP(w, r, "invalid-parameter", "after: not a cursor of this channel")
			return
		}
		after = &pos
	}
	limit, err := bdpLimit(q, 1)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	items, cursor, err := s.bdpScan(r, filter, after, limit)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	writeJSON(w, bdpResourcePage{Items: items, Cursor: cursor})
}

// bdpScan reads up to limit issues matching filter, in the listing's
// created order (created_at DESC, id ASC), after a keyset position. It is
// one Reader.List: the conditions the query layer can take are pushed down
// (bdpPushdown), and the filter is then evaluated over every row in memory,
// so when some condition is not pushed down the read is not bounded by the
// limit. cursor is the position after the last item while more remain, ""
// at the end.
//
// OPEN(asdesired): every issue is a current resource, whatever its status,
// type or plane (wisps, templates, gates and infra types included), as
// export's All reads them; asdesired says nothing to narrow it.
func (s *Server) bdpScan(r *http.Request, filter bdpFilter, after *cursorPosition, limit int) ([]bdpIssueRep, string, error) {
	rd, err := s.reader(r)
	if err != nil {
		return nil, "", err
	}
	req := issueops.ListRequest{
		AllFlag:         true,
		IncludeAllTypes: true,
		SkipLabels:      true,
		SkipCounts:      true,
		SortBy:          string(orderCreated),
	}
	n := 0 // unlimited: every remaining row is evaluated
	if bdpPushdown(filter, &req) {
		n = limit + 1
	}
	req.Limit = &n
	if after != nil {
		req.AfterCreatedAt = &after.CreatedAt
		req.AfterID = after.ID
	}
	page, err := rd.List(r.Context(), req)
	if err != nil {
		return nil, "", err
	}
	items := make([]bdpIssueRep, 0, min(limit, len(page.Items)))
	// last is the last row consumed, matched or not: the next window starts
	// after it, since every row up to it has been decided.
	var last *types.Issue
	more := false
	for _, item := range page.Items {
		if item == nil || item.Issue == nil {
			continue
		}
		rep := bdpRepOf(item.Issue)
		matched := true
		if len(filter) > 0 {
			g, err := bdpGeneric(rep)
			if err != nil {
				return nil, "", err
			}
			matched = filter.match(g, bdpSupertypes)
		}
		if matched && len(items) == limit {
			more = true
			break
		}
		if matched {
			items = append(items, rep)
		}
		last = item.Issue
	}
	if !more && n != 0 && page.HasMore {
		more = true
	}
	if !more || last == nil {
		return items, "", nil
	}
	return items, encodeCursor(cursorPosition{Order: orderCreated, CreatedAt: last.CreatedAt, ID: last.ID}), nil
}

// bdpReadBody reads a write's JSON body, bounded.
func bdpReadBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return nil, bdpFail("request-too-large", "the body exceeds %d bytes", limit)
		}
		return nil, bdpFail("malformed-request", "reading the body: %v", err)
	}
	return raw, nil
}

// bdpMediaType is a request's declared media type, "" when it declares none
// or an unreadable one.
func bdpMediaType(r *http.Request) string {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return ""
	}
	return mt
}

// bdpCreate answers POST /-/create (core.lumen#create).
func (s *Server) bdpCreate(w http.ResponseWriter, r *http.Request) {
	if _, err := bdpQuery(r, "create"); err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	actor, err := bdpActor(r)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	raw, err := bdpReadBody(w, r, maxBDPWriteBodyBytes)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	wb, err := bdpReadWriteBody(raw, "create")
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	id := ""
	if wb.requestedID != nil {
		var req struct {
			Kind  string `json:"kind"`
			Value string `json:"value"`
		}
		dec := json.NewDecoder(bytes.NewReader(wb.requestedID))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil || req.Value == "" {
			s.failBDP(w, r, "invalid-parameter", "requestedId: {kind: exact | prefix, value} (core.lumen#RequestedId)")
			return
		}
		switch req.Kind {
		case "exact":
			id = req.Value
		case "prefix":
			// OPEN(core): bd mints ids under the workspace's own prefix, and
			// a child id under its parent's only with a parent-child edge;
			// minting a leaf under an arbitrary prefix is not a bd operation.
			s.failBDP(w, r, "invalid-parameter", "requestedId: this scope honors the exact arm only, not prefix")
			return
		default:
			s.failBDP(w, r, "invalid-parameter", "requestedId.kind: exact or prefix")
			return
		}
	}
	if err := bdpValidateBody(wb.typ, wb.body); err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	issue, err := bdpNewIssue(id, wb)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	lc, err := s.lifecycle(r)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	res, err := lc.Create(r.Context(), issueops.CreateRequest{Actor: actor, Issue: issue})
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	created := id
	if res.Issue != nil {
		created = res.Issue.ID
	}
	w.Header().Set("Location", bdpBase(r)+"/"+created)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(bdpRefBody{ID: created})
}

// bdpWriteGuards are the request-line guards of put, patch and delete.
type bdpWriteGuards struct {
	precondition bdpFilter
	ifAbsent     bool
}

// bdpReadGuards reads the guards a write carries. If-Match is declined: the
// scope is unversioned (ifRevision: false).
func bdpReadGuards(r *http.Request, q map[string]string, primitive string) (bdpWriteGuards, error) {
	var g bdpWriteGuards
	if r.Header.Get("If-Match") != "" {
		return g, bdpFail("invalid-parameter", "%s: If-Match: this scope is unversioned and honors no revision guard (ifRevision: false)", primitive)
	}
	if v := r.Header.Get("If-None-Match"); v != "" {
		if primitive != "put" || strings.TrimSpace(v) != "*" {
			return g, bdpFail("invalid-parameter", "%s: If-None-Match: only put takes it, and only as *", primitive)
		}
		g.ifAbsent = true
	}
	var err error
	g.precondition, err = bdpGuard(q)
	return g, err
}

// bdpPut answers PUT /{id} (core.lumen#put): the full new state.
func (s *Server) bdpPut(w http.ResponseWriter, r *http.Request) {
	id, ok := bdpResourceID(r)
	if !ok {
		s.bdpNonIssueWrite(w, r, "put")
		return
	}
	q, err := bdpQuery(r, "put", "precondition", "revive")
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	if revive, err := bdpBoolParam(q, "revive"); err != nil || revive {
		if err == nil {
			err = bdpFail("invalid-parameter", "put: revive: this scope keeps no tombstones to revive (revive: false)")
		}
		s.bdpWriteProblem(w, r, err)
		return
	}
	guards, err := bdpReadGuards(r, q, "put")
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	actor, err := bdpActor(r)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	raw, err := bdpReadBody(w, r, maxBDPWriteBodyBytes)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	wb, err := bdpReadWriteBody(raw, "put")
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	if err := bdpValidateBody(wb.typ, wb.body); err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	err = s.bdpUpsert(r, id, actor, guards, func(*types.Issue) (*bdpWriteBody, error) { return wb, nil })
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	writeJSON(w, bdpRefBody{ID: id})
}

// bdpUpsert writes the state desired(current) to id: an update under
// ExpectedVersion when the issue exists, a create at the id when it does not
// (put only: desired is nil-safe and create is allowed only when
// allowCreate). Guards are evaluated against the state the write lands on.
func (s *Server) bdpUpsert(r *http.Request, id, actor string, guards bdpWriteGuards, desired func(*types.Issue) (*bdpWriteBody, error)) error {
	return s.bdpUpdateLoop(r, id, actor, guards, true, desired)
}

func (s *Server) bdpUpdateLoop(r *http.Request, id, actor string, guards bdpWriteGuards, allowCreate bool, desired func(*types.Issue) (*bdpWriteBody, error)) error {
	lc, err := s.lifecycle(r)
	if err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		cur, err := s.bdpReadIssue(r, id)
		if err != nil {
			return err
		}
		if cur == nil && !allowCreate {
			return bdpFail("resource-not-found", "%s /%s", r.Method, id)
		}
		if cur != nil && guards.ifAbsent {
			return bdpFail("identity-taken", "put: If-None-Match: *, and %s exists", id)
		}
		if err := bdpCheckGuard(guards.precondition, cur); err != nil {
			return err
		}
		wb, err := desired(cur)
		if err != nil {
			return err
		}
		if cur == nil {
			issue, err := bdpNewIssue(id, wb)
			if err != nil {
				return err
			}
			_, err = lc.Create(r.Context(), issueops.CreateRequest{Actor: actor, Issue: issue})
			if errors.Is(err, issueops.ErrAlreadyExists) && !guards.ifAbsent && attempt < bdpWriteRetries {
				continue // created under us: write over it
			}
			return err
		}
		patch, changed, err := bdpPlanUpdate(cur, wb.typ, wb.issueType, wb.body, wb.hasMetadata, wb.metadata)
		if err != nil || !changed {
			return err
		}
		version := cur.RowVersion
		_, err = lc.Update(r.Context(), issueops.UpdateRequest{Actor: actor, IssueID: id, Patch: patch, ExpectedVersion: &version})
		if errors.Is(err, issueops.ErrVersionMismatch) && attempt < bdpWriteRetries {
			continue // another writer won: evaluate again against its state
		}
		if errors.Is(err, issueops.ErrVersionMismatch) {
			return bdpFail("temporarily-unavailable", "%s: the issue kept changing under the write; retry", id)
		}
		return err
	}
}

// bdpPatch answers PATCH /{id} (core.lumen#patch): a JSON Patch over the
// representation, root-addressed.
func (s *Server) bdpPatch(w http.ResponseWriter, r *http.Request) {
	id, ok := bdpResourceID(r)
	if !ok {
		s.bdpNonIssueWrite(w, r, "patch")
		return
	}
	if bdpMediaType(r) != "application/json-patch+json" {
		s.failBDP(w, r, "unsupported-media-type", "patch: the body is application/json-patch+json")
		return
	}
	q, err := bdpQuery(r, "patch", "precondition")
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	guards, err := bdpReadGuards(r, q, "patch")
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	actor, err := bdpActor(r)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	raw, err := bdpReadBody(w, r, maxBDPWriteBodyBytes)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	ops, err := bdpParsePatch(raw)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	err = s.bdpUpdateLoop(r, id, actor, guards, false, func(cur *types.Issue) (*bdpWriteBody, error) {
		return bdpPatched(cur, ops)
	})
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	writeJSON(w, bdpRefBody{ID: id})
}

// bdpPatched applies a patch to an issue's representation and reads the
// result back as the state to write, refusing any change to a member that
// is not settable (core.lumen#patch): the envelope's service-set members,
// a computed or read-only body member, or an unserved one.
func bdpPatched(cur *types.Issue, ops []bdpPatchOp) (*bdpWriteBody, error) {
	before, err := bdpRepValue(cur)
	if err != nil {
		return nil, err
	}
	after, err := bdpApplyPatch(before, ops)
	if err != nil {
		return nil, err
	}
	for name := range bdpServiceSet {
		if !bdpValueEqual(before[name], after[name]) {
			return nil, bdpFail("invalid-parameter", "patch: /%s is set by the service and cannot be patched", name)
		}
	}
	for name := range after {
		if !bdpEnvelopeMembers[name] || name == "requestedId" {
			return nil, bdpFail("invalid-parameter", "patch: /%s is not a member of a representation", name)
		}
	}
	members, err := bdpRawMembers(after)
	if err != nil {
		return nil, err
	}
	typ, _ := after["type"].(string)
	beforeBody, _ := before["body"].(map[string]any)
	afterBody, ok := after["body"].(map[string]any)
	if !ok {
		return nil, bdpFail("invalid-parameter", "patch: /body: an issue's body is an object")
	}
	for name, v := range afterBody {
		m := bdpMemberFor(typ, name)
		if m == nil && !bdpUnservedMembers[name] {
			if typ != "" {
				return nil, bdpFail("invalid-parameter", "patch: /body/%s: %s declares no such member", name, typ)
			}
			continue
		}
		if (m == nil || m.access != bdpWritable) && !bdpValueEqual(beforeBody[name], v) {
			return nil, bdpFail("invalid-parameter", "patch: /body/%s is computed or read-only", name)
		}
	}
	for name := range beforeBody {
		if _, kept := afterBody[name]; kept {
			continue
		}
		if m := bdpMemberFor(typ, name); m != nil && m.access != bdpWritable {
			return nil, bdpFail("invalid-parameter", "patch: /body/%s is computed or read-only", name)
		}
	}
	raw, err := json.Marshal(members)
	if err != nil {
		return nil, err
	}
	wb, err := bdpReadWriteBody(raw, "put")
	if err != nil {
		return nil, err
	}
	if err := bdpValidateBody(wb.typ, wb.body); err != nil {
		return nil, err
	}
	return wb, nil
}

// bdpDeleteResult is core.lumen#DeleteResult: no rev (unversioned) and no
// cascade (not offered).
type bdpDeleteResult struct {
	Cascaded []bdpRefBody `json:"cascaded"`
	DryRun   bool         `json:"dryRun"`
}

// bdpDelete answers DELETE /{id} (core.lumen#delete).
func (s *Server) bdpDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := bdpResourceID(r)
	if !ok {
		s.bdpNonIssueWrite(w, r, "delete")
		return
	}
	q, err := bdpQuery(r, "delete", "precondition", "cascade", "dryRun")
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	if cascade, err := bdpBoolParam(q, "cascade"); err != nil || cascade {
		if err == nil {
			// asdesired's interim rule: no cascade until relationships are
			// Core's (the dependency pass).
			err = bdpFail("invalid-parameter", "delete: cascade: this scope does not offer it (delete.cascade is absent)")
		}
		s.bdpWriteProblem(w, r, err)
		return
	}
	dryRun, err := bdpBoolParam(q, "dryRun")
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	guards, err := bdpReadGuards(r, q, "delete")
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	actor, err := bdpActor(r)
	if err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	if err := s.bdpDeleteOne(r, id, actor, guards, dryRun); err != nil {
		s.bdpWriteProblem(w, r, err)
		return
	}
	writeJSON(w, bdpDeleteResult{Cascaded: []bdpRefBody{}, DryRun: dryRun})
}

// bdpDeleteOne deletes one issue under its guard. The scope is reusable, so
// an id with no issue is the idempotent success (core.lumen#delete: "for it
// 'already retired' and 'never existed' are the same state").
//
// OPEN(core): a precondition sent to delete an absent id is evaluated
// against the absent resource, as put's is against a tombstone: only
// `missing` matches, and anything else is precondition-failed.
func (s *Server) bdpDeleteOne(r *http.Request, id, actor string, guards bdpWriteGuards, dryRun bool) error {
	del, err := s.deleter(r)
	if err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		var cur *types.Issue
		if guards.precondition != nil || attempt > 0 {
			if cur, err = s.bdpReadIssue(r, id); err != nil {
				return err
			}
			if err := bdpCheckGuard(guards.precondition, cur); err != nil {
				return err
			}
			if cur == nil {
				return nil
			}
		}
		req := issueops.DeleteRequest{Actor: actor, IDs: []string{id}, DryRun: dryRun}
		if cur != nil {
			version := cur.RowVersion
			req.ExpectedVersion = &version
		}
		_, err = del.Delete(r.Context(), req)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, issueops.ErrNotFound) && cur == nil && guards.precondition == nil:
			return nil
		case (errors.Is(err, issueops.ErrVersionMismatch) || errors.Is(err, issueops.ErrNotFound)) && attempt < bdpWriteRetries:
			continue
		case errors.Is(err, issueops.ErrVersionMismatch):
			return bdpFail("temporarily-unavailable", "%s: the issue kept changing under the delete; retry", id)
		}
		return err
	}
}
