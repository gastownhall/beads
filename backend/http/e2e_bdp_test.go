//go:build cgo

package bdhttp_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"

	"github.com/steveyegge/beads/internal/httpapi"
)

// The e2e tier over BDP (v0 bridge, slice 5, tier A; plan:
// docs/plans/2026-12-07-bd-serve-bdp-call.md). With BEADS_TEST_PROTOCOL=bdp
// the in-process server serves BDP beside /v0 (--protocol both), and every
// e2e workspace connects with `bd connect <addr>/v-bdp --protocol bdp`:
//
//	bd ──BDP call──▶ (counting proxy) ──BDP call──▶ server (/v-bdp)
//
// The e2e tests pin the v0 requests a command makes: their counts, lines
// and queries. Over BDP each call carries one v0 request (the one the
// server's call layer rebuilds and dispatches, httpapi.BDPCallTarget), so
// the proxies record that request in place of the call and every pinned line
// keeps its meaning: a BDP run passes only if each call stands for exactly
// the v0 request bd sends over v0. BDP's own requests (discovery,
// capabilities) pass through unrecorded, as the corpus's reference proxy
// does. Unset, nothing changes: the v0 run is the control.

// e2eProtocolEnv selects the protocol the e2e tier speaks.
const e2eProtocolEnv = "BEADS_TEST_PROTOCOL"

// e2eBDP reports whether e2e workspaces speak BDP to the server's /v-bdp.
func e2eBDP() bool { return os.Getenv(e2eProtocolEnv) == "bdp" }

// e2eServeProtocol is the protocol the e2e server serves.
func e2eServeProtocol() httpapi.ServeProtocol {
	if e2eBDP() {
		return httpapi.ServeProtocolBoth
	}
	return httpapi.ServeProtocolV0
}

// e2eConnect is `bd connect` to the server (or proxy) at addr, in the
// tier's protocol, followed by more.
func e2eConnect(addr string, more ...string) []string {
	args := []string{"connect", "http://" + addr}
	if e2eBDP() {
		args = []string{"connect", "http://" + addr + httpapi.BDPMountPath, "--protocol", "bdp"}
	}
	return append(args, more...)
}

var e2eBDPCallPath = regexp.MustCompile(`^` + regexp.QuoteMeta(httpapi.BDPMountPath) + `/sys/packages/asbuilt/([^/]+)/-/call$`)

// e2eV0Request is the v0 request r carries, for a proxy that records what a
// command sends. Under v0 it is r. Under BDP a call is rebuilt as its v0
// request (r's body is restored for the forward); any other BDP request,
// and a call that does not rebuild, is nil: it is not part of the v0 record.
func e2eV0Request(r *http.Request) *http.Request {
	m := e2eBDPCallPath.FindStringSubmatch(r.URL.Path)
	if m == nil || r.Method != http.MethodPost {
		if e2eBDP() {
			return nil
		}
		return r
	}
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	method, target, _, err := httpapi.BDPCallTarget(m[1], body)
	if err != nil {
		return nil
	}
	u, err := url.ParseRequestURI(target)
	if err != nil {
		return nil
	}
	v0 := r.Clone(r.Context())
	v0.Method, v0.URL, v0.RequestURI = method, u, target
	return v0
}

// e2eIsContextRead reports whether r (as e2eV0Request rebuilt it) is the
// v0 handshake read.
func e2eIsContextRead(v0 *http.Request) bool {
	return v0 != nil && v0.Method == http.MethodGet && v0.URL.Path == "/v0/beads/context"
}

// e2eMaskContext rewrites a handshake answer through mask: a v0 context body
// as is, or, under BDP, the value of a call Reply's success outcome. Any
// other answer comes back unchanged.
func e2eMaskContext(raw []byte, mask func(map[string]any)) ([]byte, error) {
	if !e2eBDP() {
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			return nil, err
		}
		mask(body)
		return json.Marshal(body)
	}
	var reply map[string]json.RawMessage
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, err
	}
	var outcome struct {
		Kind  string         `json:"kind"`
		Value map[string]any `json:"value"`
	}
	if json.Unmarshal(reply["outcome"], &outcome) != nil || outcome.Kind != "success" || outcome.Value == nil {
		return raw, nil
	}
	mask(outcome.Value)
	var err error
	if reply["outcome"], err = json.Marshal(map[string]any{"kind": "success", "value": outcome.Value}); err != nil {
		return nil, err
	}
	return json.Marshal(reply)
}
