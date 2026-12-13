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
// answers BDP 0.2.3 Core (third_party/bdp/spec/specs/src/core/core.lumen) under
// BDPMountPath, beside /v0. A bd serve process is one BDP Scope whose base URL
// is http://HOST:PORT/v-bdp, so BDP's own reserved first segments (`bdp`, `sys`)
// sit under it: /v-bdp/sys/capabilities. It answers the floor Core requires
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
		// The scope-level actions of the Core primitives this scope does not
		// offer. A request for an un-offered primitive is refused
		// capability-not-supported, not a bare 404 (core.lumen#Capabilities),
		// so a client can tell "no such primitive here" from "no such
		// resource".
		// enumerate is Core's listing at the scope root since gastownhall/bdp#819
		// (GET, and POST when the selection spills into a body); /-/list is
		// what it replaced, kept so an older client is refused the same way.
		{pattern: "GET " + BDPMountPath + "/-/enumerate", handler: s.bdpRoute("bdpEnumerate", s.bdpNotOffered("enumerate")), bdpOp: "bdpEnumerate"},
		{pattern: "POST " + BDPMountPath + "/-/enumerate", handler: s.bdpRoute("bdpEnumerate", s.bdpNotOffered("enumerate")), bdpOp: "bdpEnumerate"},
		{pattern: "GET " + BDPMountPath + "/-/list", handler: s.bdpRoute("bdpList", s.bdpNotOffered("list")), bdpOp: "bdpList"},
		{pattern: "POST " + BDPMountPath + "/-/create", handler: s.bdpRoute("bdpCreate", s.bdpNotOffered("create")), bdpOp: "bdpCreate"},
		{pattern: "GET " + BDPMountPath + "/-/export", handler: s.bdpRoute("bdpExport", s.bdpNotOffered("export")), bdpOp: "bdpExport"},
		{pattern: "POST " + BDPMountPath + "/-/import", handler: s.bdpRoute("bdpImport", s.bdpNotOffered("import")), bdpOp: "bdpImport"},
		// The resource-level writes, on any id: put, patch and delete are
		// not offered either, so they too answer capability-not-supported
		// rather than the unrouted 404 below.
		{pattern: "PUT " + BDPMountPath + "/", handler: s.bdpRoute("bdpPut", s.bdpNotOffered("put")), bdpOp: "bdpPut"},
		{pattern: "PATCH " + BDPMountPath + "/", handler: s.bdpRoute("bdpPatch", s.bdpNotOffered("patch")), bdpOp: "bdpPatch"},
		{pattern: "DELETE " + BDPMountPath + "/", handler: s.bdpRoute("bdpDelete", s.bdpNotOffered("delete")), bdpOp: "bdpDelete"},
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

// bdpBase is the scope's absolute base URL as this request reached it. The
// Host has already passed checkHost.
func bdpBase(r *http.Request) string {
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
		Core struct {
			Get struct {
				Selector bool `json:"selector"`
			} `json:"get"`
			Call struct {
				Async bool `json:"async"`
			} `json:"call"`
			Pull struct {
				SSE      bool `json:"sse"`
				JSONL    bool `json:"jsonl"`
				Filter   bool `json:"filter"`
				Selector bool `json:"selector"`
			} `json:"pull"`
		} `json:"core"`
		Scope struct {
			StorageClasses []string `json:"storageClasses"`
			RevisionModel  string   `json:"revisionModel"`
			IDModel        string   `json:"idModel"`
		} `json:"scope"`
	} `json:"body"`
}

// bdpCapabilities advertises the floor, `get` without a selector, and `call`,
// sync only. The scope
// traits are those of a scope that hosts no resources of its own yet: no
// storage classes, no revisions, reusable ids (the pair Core permits).
func (s *Server) bdpCapabilities(w http.ResponseWriter, r *http.Request) {
	var rep bdpCapabilitiesRep
	rep.ID.ID = "sys/capabilities"
	rep.Type = "core/capabilities"
	// pull reads the changefeed (bdp_changes.go): page and sse, no jsonl,
	// no filter, no projection.
	rep.Body.Core.Pull.SSE = true
	rep.Body.Scope.StorageClasses = []string{}
	rep.Body.Scope.RevisionModel = "unversioned"
	rep.Body.Scope.IDModel = "reusable"
	writeJSON(w, rep)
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
