package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// The BDP surface of bd serve (v0 bridge, slice 1; plan:
// docs/plans/2026-12-07-bd-serve-bdp-call.md).
//
// With Config.Protocol set to ServeProtocolBDP or ServeProtocolBoth, bd serve
// answers BDP 0.2.3 Core (third_party/bdp/spec/specs/src/core/core.lumen) at the
// service root beside /v0. The original /v-bdp prefix remains an alias. It answers the floor Core requires
// of every scope (the discovery document, `GET /`, and a readable
// /sys/capabilities) and `call`, on which every v0 operation is callable as
// `sys/packages/asbuilt/<operationId>` (bdp_call.go).
//
// Every BDP mount answers in BDP's vocabulary, not v0's: a refusal is a Core
// Problem (`tag:bdp.dev,2026:problem/<code>`), never a v0 problem. It asks for
// the bearer credential as every v0 operation but health does, and skips the
// v0-only parts of the pipeline: BDP carries no Bd-Project-Id stamp and no
// Bd-Wire-Revision floor, and discovery takes no database slot.

// ServeProtocol names the wire protocols bd serve answers.
type ServeProtocol string

const (
	// ServeProtocolV0 serves /v0 alone: the default, and what a zero Config
	// serves.
	ServeProtocolV0 ServeProtocol = "v0"
	// ServeProtocolBDP serves BDP alone, under BDPMountPath; of /v0's
	// operations only liveness (/healthz) stays mounted.
	ServeProtocolBDP ServeProtocol = "bdp"
	// ServeProtocolBoth serves /v0 and BDP side by side.
	ServeProtocolBoth ServeProtocol = "both"
)

// ParseServeProtocol reads bd serve's --protocol value; "" is ServeProtocolV0.
func ParseServeProtocol(s string) (ServeProtocol, error) {
	switch p := ServeProtocol(s); p {
	case "", ServeProtocolV0:
		return ServeProtocolV0, nil
	case ServeProtocolBDP, ServeProtocolBoth:
		return p, nil
	default:
		return "", fmt.Errorf("unknown protocol %q: want v0, bdp or both", s)
	}
}

func (p ServeProtocol) servesV0() bool {
	return p == "" || p == ServeProtocolV0 || p == ServeProtocolBoth
}

func (p ServeProtocol) servesBDP() bool {
	return p == ServeProtocolBDP || p == ServeProtocolBoth
}

// BDPMountPath is the BDP scope's base path on bd serve.
const BDPMountPath = "/v-bdp"

const (
	// bdpVersion is the BDP protocol version this surface speaks (the pinned
	// checkpoint's, third_party/bdp/bdp.pin).
	bdpVersion = "0.2.3"
	// bdpSpecRevision is the pin's spec-revision, which discovery echoes as
	// `revision`. TestBDPDiscoveryRevisionIsThePins holds it to the pin.
	bdpSpecRevision = "8bbd46c8a3c215a2c79b53204cc899cf38e85174"
	// bdpSpecCommit is the pin's commit, where the documents the surface
	// cites by URL live. TestBDPDiscoveryRevisionIsThePins holds it to the
	// pin.
	bdpSpecCommit = "ae2c501e22a4f38270dc1329f2e6926dd5fc6ea6"
)

// bdpProblemTypePrefix prefixes every Core problem-type URI.
const bdpProblemTypePrefix = "tag:bdp.dev,2026:problem/"

// bdpProblem is a Core Problem (core.lumen#Problem).
type bdpProblem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Code   string `json:"code"`
	Retry  string `json:"retry"`
	Detail string `json:"detail,omitempty"`
}

// bdpCodes are the Core codes this surface answers as a bare Problem, with
// their statuses (core.lumen, Appendix D.8) and titles.
var bdpCodes = map[string]struct {
	status int
	title  string
}{
	"unauthenticated":          {http.StatusUnauthorized, "Authentication required"},
	"resource-not-found":       {http.StatusNotFound, "No such resource"},
	"capability-not-supported": {http.StatusMethodNotAllowed, "Capability not supported"},
	"malformed-request":        {http.StatusBadRequest, "Malformed request"},
	"invalid-parameter":        {http.StatusBadRequest, "Invalid parameter"},
	"request-too-large":        {http.StatusRequestEntityTooLarge, "Request too large"},
	"unsupported-media-type":   {http.StatusUnsupportedMediaType, "Unsupported media type"},
	// The rest of Core's register, which the catalog-driven call layer and
	// the Core primitives answer (bdp_packages.go, bdpClassify).
	"forbidden":               {http.StatusForbidden, "Forbidden"},
	"resource-erased":         {http.StatusGone, "Resource erased"},
	"revision-mismatch":       {http.StatusPreconditionFailed, "Revision mismatch"},
	"precondition-failed":     {http.StatusPreconditionFailed, "Precondition failed"},
	"identity-taken":          {http.StatusConflict, "Identity taken"},
	"referential-integrity":   {http.StatusConflict, "Referential integrity"},
	"validation-failed":       {http.StatusBadRequest, "Validation failed"},
	"cursor-expired":          {http.StatusGone, "Cursor expired"},
	"limit-exceeded":          {http.StatusBadRequest, "Limit exceeded"},
	"rate-limited":            {http.StatusTooManyRequests, "Rate limited"},
	"temporarily-unavailable": {http.StatusServiceUnavailable, "Temporarily unavailable"},
}

// failBDP writes a Core Problem and records its code for the request line.
func (s *Server) failBDP(w http.ResponseWriter, r *http.Request, code, detail string) {
	c, ok := bdpCodes[code]
	if !ok {
		panic("httpapi: undeclared BDP problem code " + code)
	}
	rec := requestInfo(r.Context())
	rec.code = Code(code)
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(c.status)
	_ = json.NewEncoder(w).Encode(bdpProblem{
		Type:   bdpProblemTypePrefix + code,
		Title:  c.title,
		Status: c.status,
		Code:   code,
		Retry:  "never",
		Detail: detail,
	})
}

// bdpMounts are the registrations the BDP surface adds to s.mounts(). Each
// names the BDP operation it answers in bdpOp, which is what the request line
// books and what lets the mount-table census tell a BDP mount from a stray.
func (s *Server) bdpMounts() []mount {
	discovery := s.bdpRoute("bdpDiscovery", s.bdpDiscovery)
	out := []mount{
		// The base URL with and without its slash: a client joins `/` onto
		// http://HOST/v-bdp and gets /v-bdp/, and an operator types /v-bdp.
		{pattern: "GET " + BDPMountPath, handler: discovery, bdpOp: "bdpDiscovery"},
		{pattern: "GET " + BDPMountPath + "/{$}", handler: discovery, bdpOp: "bdpDiscovery"},
		{pattern: "GET " + BDPMountPath + "/sys/capabilities", handler: s.bdpRoute("bdpGetCapabilities", s.bdpCapabilities), bdpOp: "bdpGetCapabilities"},
		{pattern: "POST " + BDPMountPath + "/" + bdpCallPrefix + "{op}/-/call", handler: s.bdpRoute("bdpCall", s.bdpCall), bdpOp: "bdpCall"},
		{pattern: "POST " + BDPMountPath + "/" + bdpReflectCall + "/-/call", handler: s.bdpRoute("bdpReflect", s.bdpReflect), bdpOp: "bdpReflect"},
		{pattern: "GET " + BDPMountPath + bdpChangesPath, handler: s.bdpRoute("bdpGetChanges", s.bdpChangesDescriptor), bdpOp: "bdpGetChanges"},
		{pattern: "GET " + BDPMountPath + bdpChangesPullPath, handler: s.bdpStreamRoute("bdpPull", s.bdpChanges), bdpOp: "bdpPull"},
		// Core's primitives over bd's issues (bdp_core.go, bdp_bulk.go).
		// enumerate is Core's listing at the scope root since
		// gastownhall/bdp#819; its channels are pulled under
		// sys/enumerations/. A POST enumerate is the selection spilled into a
		// body, which this scope does not advertise (bodyFormSpill), so it is
		// refused as an over-budget selection.
		{pattern: "GET " + BDPMountPath + "/-/enumerate", handler: s.bdpRoute("bdpEnumerate", s.bdpEnumerate), bdpOp: "bdpEnumerate"},
		{pattern: "POST " + BDPMountPath + "/-/enumerate", handler: s.bdpRoute("bdpEnumerate", s.bdpNoSpill), bdpOp: "bdpEnumerate"},
		{pattern: "GET " + BDPMountPath + "/" + bdpEnumerationsPrefix + "{token}/-/pull", handler: s.bdpRoute("bdpPull", s.bdpEnumerationPull), bdpOp: "bdpPull"},
		{pattern: "POST " + BDPMountPath + "/-/create", handler: s.bdpRoute("bdpCreate", s.bdpCreate), bdpOp: "bdpCreate"},
		{pattern: "GET " + BDPMountPath + "/-/export", handler: s.bdpRoute("bdpExport", s.bdpExport), bdpOp: "bdpExport"},
		{pattern: "POST " + BDPMountPath + "/-/import", handler: s.bdpRoute("bdpImport", s.bdpImport), bdpOp: "bdpImport"},
		// show, on a one-segment id: an issue. Any other GET falls through to
		// the unrouted answer below.
		{pattern: "GET " + BDPMountPath + "/{id}", handler: s.bdpRoute("bdpShow", s.bdpShow), bdpOp: "bdpShow"},
		// The resource-level writes, on any id: an issue's is served, and a
		// system resource's or another path's refused (bdpNonIssueWrite).
		{pattern: "PUT " + BDPMountPath + "/", handler: s.bdpRoute("bdpPut", s.bdpPut), bdpOp: "bdpPut"},
		{pattern: "PATCH " + BDPMountPath + "/", handler: s.bdpRoute("bdpPatch", s.bdpPatch), bdpOp: "bdpPatch"},
		{pattern: "DELETE " + BDPMountPath + "/", handler: s.bdpRoute("bdpDelete", s.bdpDelete), bdpOp: "bdpDelete"},
		// Core's listing before gastownhall/bdp#819, kept so an older client
		// is refused as such rather than with a 404.
		{pattern: "GET " + BDPMountPath + "/-/list", handler: s.bdpRoute("bdpList", s.bdpNotOffered("list")), bdpOp: "bdpList"},
	}
	// The catalog's operations this build serves (bdp_packages.go).
	out = append(out, s.bdpPackageMounts()...)
	// Everything else under the scope: Core's own unrouted answer.
	return append(out, mount{pattern: BDPMountPath + "/", handler: s.bdpRoute("bdpUnrouted", s.bdpUnrouted), bdpOp: "bdpUnrouted"})
}

// bdpRoute is the request pipeline every BDP mount runs: the request deadline
// and the bearer credential, answered as a Core Problem.
func (s *Server) bdpRoute(op string, h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := requestInfo(r.Context())
		rec.op = op
		ctx, cancel := context.WithTimeout(r.Context(), requestDeadline)
		defer cancel()
		r = r.WithContext(ctx)
		if s.auth != nil && !s.credentialAccepted(r, rec) {
			s.failBDP(w, r, "unauthenticated", "")
			return
		}
		h(w, r)
	})
}

// Keep one route table for both URL spellings. The public request and
// request log retain the caller's URL. Only the internal mux sees the prefix.
type rootScopeKey struct{}

func bdpRootRequest(r *http.Request) *http.Request {
	path := r.URL.Path
	if path == "/healthz" || path == "/v0" || strings.HasPrefix(path, "/v0/") || path == BDPMountPath || strings.HasPrefix(path, BDPMountPath+"/") {
		return r
	}
	inner := r.WithContext(context.WithValue(r.Context(), rootScopeKey{}, true))
	u := *r.URL
	u.Path = BDPMountPath + path
	if u.RawPath != "" {
		u.RawPath = BDPMountPath + u.RawPath
	}
	inner.URL = &u
	return inner
}

// bdpBase is the scope's absolute base URL as this request reached it. The
// Host has already passed checkHost.
func bdpBase(r *http.Request) string {
	if root, _ := r.Context().Value(rootScopeKey{}).(bool); root {
		return "http://" + r.Host
	}
	return "http://" + r.Host + BDPMountPath
}

// bdpDiscoveryDoc is core.lumen#ServiceDescriptor.
type bdpDiscoveryDoc struct {
	Version  string          `json:"version"`
	Revision string          `json:"revision"`
	Base     string          `json:"base"`
	Links    bdpServiceLinks `json:"links"`
}

// bdpServiceLinks is core.lumen#ServiceLinks. A relation's absence means the
// service does not offer it: no OpenAPI document (`serviceDesc`) yet.
type bdpServiceLinks struct {
	ServiceMeta string `json:"serviceMeta"`
	Changes     string `json:"changes"`
}

func (s *Server) bdpDiscovery(w http.ResponseWriter, r *http.Request) {
	base := bdpBase(r)
	meta := base + "/sys/capabilities"
	changes := base + bdpChangesPath
	w.Header().Set("Link", "<"+meta+`>; rel="service-meta", <`+changes+`>; rel="tag:bdp.dev,2026:rel/changes"`)
	writeJSON(w, bdpDiscoveryDoc{
		Version:  bdpVersion,
		Revision: bdpSpecRevision,
		Base:     base,
		Links:    bdpServiceLinks{ServiceMeta: meta, Changes: changes},
	})
}

// bdpCapabilitiesRep is the representation of /sys/capabilities: a
// core.lumen#rep of core.lumen#Capabilities.
type bdpCapabilitiesRep struct {
	ID struct {
		ID string `json:"id"`
	} `json:"id"`
	Type string `json:"type"`
	Body struct {
		Core  bdpCoreCaps `json:"core"`
		Scope struct {
			StorageClasses []string `json:"storageClasses"`
			RevisionModel  string   `json:"revisionModel"`
			IDModel        string   `json:"idModel"`
		} `json:"scope"`
	} `json:"body"`
}

// bdpCoreCaps is core.lumen#CoreCapabilities, in the primitive names of
// Core's current text (asdesired's Core): `show` (once `get`) and
// `enumerate` (once `list`). bd's client reads either spelling.
type bdpCoreCaps struct {
	Show struct {
		Selector bool `json:"selector"`
	} `json:"show"`
	Enumerate struct {
		Conditions    []string `json:"conditions"`
		Selector      bool     `json:"selector"`
		Sort          bool     `json:"sort"`
		CompactFilter bool     `json:"compactFilter"`
		MatchModes    []string `json:"matchModes"`
		MaxLimit      int      `json:"maxLimit"`
	} `json:"enumerate"`
	Pull struct {
		SSE      bool `json:"sse"`
		JSONL    bool `json:"jsonl"`
		Filter   bool `json:"filter"`
		Selector bool `json:"selector"`
	} `json:"pull"`
	Create struct {
		ServerAllocatesID bool `json:"serverAllocatesId"`
		ClientProposedID  bool `json:"clientProposedId"`
		IdempotencyKey    bool `json:"idempotencyKey"`
	} `json:"create"`
	Put struct {
		IfRevision   bool `json:"ifRevision"`
		IfAbsent     bool `json:"ifAbsent"`
		Precondition bool `json:"precondition"`
		Revive       bool `json:"revive"`
	} `json:"put"`
	Patch struct {
		IfRevision   bool `json:"ifRevision"`
		Precondition bool `json:"precondition"`
	} `json:"patch"`
	Delete struct {
		IfRevision   bool `json:"ifRevision"`
		Precondition bool `json:"precondition"`
		DryRun       bool `json:"dryRun"`
	} `json:"delete"`
	Export struct {
		Revisions bool `json:"revisions"`
		Selector  bool `json:"selector"`
	} `json:"export"`
	Import *struct {
		HistoryRestore bool `json:"historyRestore"`
	} `json:"import,omitempty"`
	Call struct {
		Async bool `json:"async"`
	} `json:"call"`
}

// bdpCapabilities advertises exactly what the scope serves: show without a
// selector; enumerate over every condition kind, with no projection, no
// sort and no compact filter; pull, on the changefeed (page and sse) and on
// enumerate's channels (page); create, put, patch and delete with their
// state guard and no revision guard (the scope is unversioned, so delete's
// guard is `precondition`, which a reusable scope must offer,
// core.lumen#IdModel); export of current state only; import when this
// server has the import role; and call, sync only.
//
// The scope hosts bd's issues: `durable` ones and `ephemeral` wisps, with
// no revisions and reusable ids (a plain `bd delete` erases the row).
func (s *Server) bdpCapabilities(w http.ResponseWriter, r *http.Request) {
	var rep bdpCapabilitiesRep
	rep.ID.ID = "sys/capabilities"
	rep.Type = "core/capabilities"
	core := &rep.Body.Core
	core.Enumerate.Conditions = bdpConditionKinds
	core.Enumerate.MatchModes = bdpMatchModes
	core.Enumerate.MaxLimit = bdpMaxLimit
	core.Pull.SSE = true
	core.Create.ServerAllocatesID = true
	core.Create.ClientProposedID = true
	core.Put.IfAbsent = true
	core.Put.Precondition = true
	core.Patch.Precondition = true
	core.Delete.Precondition = true
	core.Delete.DryRun = true
	if s.offersImport() {
		core.Import = &struct {
			HistoryRestore bool `json:"historyRestore"`
		}{}
	}
	rep.Body.Scope.StorageClasses = []string{"durable", "ephemeral"}
	rep.Body.Scope.RevisionModel = "unversioned"
	rep.Body.Scope.IDModel = "reusable"
	writeJSON(w, rep)
}

// bdpNoSpill answers POST /-/enumerate: the selection spilled into a body,
// which this scope does not advertise.
//
// OPEN(core): Core names request-too-large for an over-budget guard on a
// scope without the spill; the same answer serves an enumerate selection.
func (s *Server) bdpNoSpill(w http.ResponseWriter, r *http.Request) {
	s.failBDP(w, r, "request-too-large", "enumerate: this scope does not take the selection in a body (no bodyFormSpill); send it on GET")
}

// bdpNotOffered answers a Core primitive this scope does not advertise in
// /sys/capabilities: capability-not-supported (405), naming the primitive.
func (s *Server) bdpNotOffered(primitive string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.failBDP(w, r, "capability-not-supported", primitive+": this scope does not offer it (see /sys/capabilities)")
	}
}

// bdpUnrouted answers every other path under the scope: an absent resource,
// including a call on an operation outside sys/packages/asbuilt/. The one
// exception is `revisions` (GET /{id}/-/revisions): this scope keeps no
// revisions, so it is refused capability-not-supported on any id, as the
// other un-offered primitives are. The id is slash-bearing, so no mux
// pattern can match it; the action is read off the raw path, right of its
// last fence (core.lumen#PathString).
func (s *Server) bdpUnrouted(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && bdpFencedAction(r.URL.EscapedPath()) == "revisions" {
		requestInfo(r.Context()).op = "bdpRevisions"
		s.bdpNotOffered("revisions")(w, r)
		return
	}
	s.failBDP(w, r, "resource-not-found", r.Method+" "+strings.TrimPrefix(r.URL.Path, BDPMountPath))
}

// bdpFencedAction is the action right of a raw path's last action fence
// (`/-/`), or "" when the path has none.
func bdpFencedAction(rawPath string) string {
	i := strings.LastIndex(rawPath, "/-/")
	if i < 0 {
		return ""
	}
	return rawPath[i+len("/-/"):]
}
