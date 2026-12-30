//go:build cgo

package corpus_test

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"

	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/httpapi/apigen"
)

// The in-process BDP mode (v0 bridge, slice 3; plan:
// docs/plans/2026-12-07-bd-serve-bdp-call.md). With BEADS_TEST_PROTOCOL=bdp,
// the corpus server serves BDP beside /v0 (--protocol both) and every served
// side connects with `bd connect --protocol bdp` to the proxy's /v-bdp:
//
//	bd ──BDP call──▶ reference proxy ──BDP call──▶ server (/v-bdp)
//
// The translator is inside the server, so the reference proxy sees calls, not
// v0 requests. It judges each call as the v0 request it stands for
// (httpapi.BDPCallTarget, the rebuild the server dispatches): the same
// masks, the same refusals (carried as a Reply fault with the v0 problem in
// `v0`, as the server carries its own) and the same transcript entry, with
// the v0 status the Reply carries. So the v0 transcripts stay the goldens:
// a BDP run passes only if every call rebuilds the exact v0 request bd sends
// over v0. BDP's own requests (discovery, capabilities) pass through and are
// not part of any transcript. Unset, nothing changes: the v0 run is the
// control. BEADS_TEST_BDP_FRONT (the rust:v0 front) stays the outside check.

// testProtocolEnv selects the protocol the served tiers speak.
const testProtocolEnv = "BEADS_TEST_PROTOCOL"

// bdpInProcess reports whether served sides speak BDP to the server's own
// /v-bdp.
func bdpInProcess() bool { return os.Getenv(testProtocolEnv) == "bdp" }

// servedServeProtocol is the protocol the corpus server serves.
func servedServeProtocol() httpapi.ServeProtocol {
	if bdpInProcess() {
		return httpapi.ServeProtocolBoth
	}
	return httpapi.ServeProtocolV0
}

// connectURL is the url a served side connects to at proxyAddr.
func connectURL(proxyAddr string) string {
	if bdpInProcess() {
		return "http://" + proxyAddr + httpapi.BDPMountPath
	}
	return "http://" + proxyAddr
}

var bdpCallPath = regexp.MustCompile(`^` + regexp.QuoteMeta(httpapi.BDPMountPath) + `/sys/packages/asbuilt/([^/]+)/-/call$`)

// serveBDP answers a request under /v-bdp. A call is judged as its v0
// request; anything else passes through, counted but not recorded.
func (p *referenceProxy) serveBDP(w http.ResponseWriter, r *http.Request, body []byte) {
	subject := subjectUserAgent(r.UserAgent())
	if subject {
		p.requests.Add(1)
	} else {
		p.foreign.Add(1)
	}
	m := bdpCallPath.FindStringSubmatch(r.URL.Path)
	if m == nil || r.Method != http.MethodPost {
		p.rp.ServeHTTP(w, r)
		return
	}
	method, target, v0Body, err := httpapi.BDPCallTarget(m[1], body)
	if err != nil {
		// The server refuses it before dispatch; there is no v0 request to
		// judge or record.
		p.noteRefusal(r, "call does not rebuild a v0 request: "+err.Error())
		p.rp.ServeHTTP(w, r)
		return
	}
	v0, err := http.NewRequestWithContext(r.Context(), method, target, bytes.NewReader(v0Body))
	if err != nil {
		http.Error(w, "reference proxy: rebuild the v0 request: "+err.Error(), http.StatusBadGateway)
		return
	}
	v0.RequestURI = target
	v0.Header = r.Header.Clone()
	op := p.match(v0)

	var set func(int)
	if subject {
		set = p.wire.record(v0, op, v0Body)
	}
	out := httptest.NewRecorder()
	p.answerCall(out, r, v0, op, v0Body)
	if set != nil {
		set(replyV0Status(out.Code, out.Body.Bytes()))
	}
	maps.Copy(w.Header(), out.Header())
	w.WriteHeader(out.Code)
	_, _ = w.Write(out.Body.Bytes())
}

// answerCall is ServeHTTP's masking for a call whose v0 request is v0.
func (p *referenceProxy) answerCall(w *httptest.ResponseRecorder, r, v0 *http.Request, op *referenceOperation, v0Body []byte) {
	if p.unmasked {
		p.rp.ServeHTTP(w, r)
		return
	}
	if v0.Method == http.MethodGet && v0.URL.Path == "/v0/beads/context" {
		p.rp.ServeHTTP(w, r)
		p.maskContextReply(w)
		return
	}
	if op == nil {
		p.noteRefusal(v0, "operation not published by the reference server")
		detail := "no such route on this server"
		writeV0Fault(w, httpapi.Result{Problem: apigen.Problem{
			Status: http.StatusNotFound,
			Title:  http.StatusText(http.StatusNotFound),
			Code:   string(httpapi.CodeNotFound),
			Detail: &detail,
		}})
		return
	}
	if offender := firstUnknown(slices.Collect(maps.Keys(v0.URL.Query())), op.query); offender != "" {
		p.noteRefusal(v0, "query parameter "+offender+" unknown to "+op.OperationID)
		writeV0Fault(w, httpapi.InvalidArgument(offender, httpapi.ReasonUnknownParameter,
			"unknown query parameter "+offender))
		return
	}
	var members map[string]json.RawMessage
	if len(bytes.TrimSpace(v0Body)) > 0 && json.Unmarshal(v0Body, &members) == nil {
		if offender := firstUnknown(slices.Collect(maps.Keys(members)), op.body); offender != "" {
			p.noteRefusal(v0, "request member "+offender+" unknown to "+op.OperationID)
			writeV0Fault(w, httpapi.InvalidArgument(offender, httpapi.ReasonUnknownParameter,
				"json: unknown field \""+offender+"\""))
			return
		}
	}
	p.rp.ServeHTTP(w, r)
}

// maskContextReply masks the ContextResponse inside a successful
// call sys/packages/asbuilt/getContext Reply, as serveContext masks it on /v0.
func (p *referenceProxy) maskContextReply(w *httptest.ResponseRecorder) {
	var reply map[string]json.RawMessage
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
		return
	}
	var outcome struct {
		Kind  string          `json:"kind"`
		Value json.RawMessage `json:"value"`
	}
	if json.Unmarshal(reply["outcome"], &outcome) != nil || outcome.Kind != "success" {
		return
	}
	masked, err := p.maskContext(outcome.Value)
	if err != nil {
		return
	}
	reply["outcome"], _ = json.Marshal(map[string]any{"kind": "success", "value": json.RawMessage(masked)})
	raw, _ := json.Marshal(reply)
	w.Body.Reset()
	_, _ = w.Body.Write(raw)
	w.Header().Del("Content-Length")
}

// writeV0Fault answers a call with the v0 refusal res carried as bd serve
// carries one: a Reply fault at the Core code for its status, the v0 problem
// in `v0` (internal/httpapi/bdp_call.go).
func writeV0Fault(w *httptest.ResponseRecorder, res httpapi.Result) {
	v0 := httptest.NewRecorder()
	httpapi.Write(v0, res)
	status, code := http.StatusNotFound, "resource-not-found"
	if v0.Code == http.StatusBadRequest {
		status, code = http.StatusBadRequest, "invalid-parameter"
	}
	reply, _ := json.Marshal(map[string]any{
		"outcome": map[string]any{"kind": "fault", "problem": map[string]any{
			"type": "tag:bdp.dev,2026:problem/" + code, "title": res.Problem.Title, "status": status,
			"code": code, "retry": "never", "v0": json.RawMessage(v0.Body.Bytes()),
		}},
		"cause":  "reference-proxy",
		"callId": "reference-proxy",
	})
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(reply)
}

// replyV0Status is the v0 status a call's answer stands for, which is what
// bd's client hands back as the v0 response (wire.replyToV0): a success at
// the call's own 2xx, a failure or fault at its v0 problem's status, and a
// bare Problem at the call's status.
func replyV0Status(callStatus int, raw []byte) int {
	var reply struct {
		Outcome *struct {
			Kind    string               `json:"kind"`
			Error   struct{ Status int } `json:"error"`
			Problem struct {
				Status int                   `json:"status"`
				V0     *struct{ Status int } `json:"v0"`
			} `json:"problem"`
		} `json:"outcome"`
	}
	if json.Unmarshal(raw, &reply) != nil || reply.Outcome == nil {
		return callStatus
	}
	switch o := reply.Outcome; o.Kind {
	case "success":
		return callStatus
	case "failure":
		return o.Error.Status
	case "fault":
		if o.Problem.V0 != nil && o.Problem.V0.Status != 0 {
			return o.Problem.V0.Status
		}
		return o.Problem.Status
	}
	return callStatus
}

// requestLine is "METHOD path" for r, and for a BDP call the v0 request's
// method and path, so a log of what bd asked for reads the same in both
// modes.
func requestLine(r *http.Request) string {
	line := r.Method + " " + r.URL.Path
	m := bdpCallPath.FindStringSubmatch(r.URL.Path)
	if !bdpInProcess() || m == nil || r.Method != http.MethodPost {
		return line
	}
	body, err := bufferBody(r)
	if err != nil {
		return line
	}
	method, target, _, err := httpapi.BDPCallTarget(m[1], body)
	if err != nil {
		return line
	}
	u, err := url.ParseRequestURI(target)
	if err != nil {
		return line
	}
	return method + " " + u.Path
}
