package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// The BDP dispatcher (v0 bridge piece C4): with Options.Protocol set to
// ProtocolBDP, Do sends every v0 operation as a BDP `call` on
// `{base}/v0/<Op>/-/call` instead of dialing the v0 route. Everything above
// Do (Preflight, the capability cache, the roles, the encoders, the error
// sentinels) is unchanged; getContext is just `call sys/packages/asbuilt/getContext`.

// Protocol names the wire a Client speaks.
type Protocol string

const (
	// ProtocolV0 is the v0 HTTP surface, the default.
	ProtocolV0 Protocol = "v0"
	// ProtocolBDP sends every v0 operation as a BDP call.
	ProtocolBDP Protocol = "bdp"
)

// ParseProtocol reads a protocol name; "" is ProtocolV0.
func ParseProtocol(s string) (Protocol, error) {
	switch Protocol(s) {
	case "", ProtocolV0:
		return ProtocolV0, nil
	case ProtocolBDP:
		return ProtocolBDP, nil
	}
	return "", fmt.Errorf("unknown protocol %q; want %q or %q", s, ProtocolV0, ProtocolBDP)
}

// ErrUnsupportedOverBDP reports an operation the BDP dispatcher does not
// carry: watchEvents streams outside Do, and a call is one request and one
// reply.
var ErrUnsupportedOverBDP = errors.New("operation is not supported over the bdp protocol")

// Protocol is the wire this client speaks.
func (c *Client) Protocol() Protocol {
	if c.protocol == "" {
		return ProtocolV0
	}
	return c.protocol
}

// AsdesiredEnabled reports whether the CLI experiment is enabled for BDP
// connections. v0 connections are unaffected.
func AsdesiredEnabled() bool {
	return os.Getenv("BD_EXPERIMENTAL_ASDESIRED") == "1"
}

// doBDP is Do's twin for ProtocolBDP. It differs from Do only where the wire
// does: the request is a call body POSTed to the operation's call path, the
// answer is a Reply (replyToV0 turns it back into the v0 response), and the
// read memo is keyed by operation and arguments rather than URL.
//
// The idempotency key is minted once per Do and rides in the body, so both
// of roundTrip's replays (a stalled replayable request, the 401 retry) resend
// it unchanged.
func (c *Client) doBDP(ctx context.Context, r Request, out any) error {
	return c.relabel(c.doBDPCall(ctx, r, out))
}

func (c *Client) doBDPCall(ctx context.Context, r Request, out any) error {
	if c.v0NotOffered {
		return &V0NotOfferedError{Op: r.Op, ServerURL: c.base.Redacted()}
	}
	// In the experiment, only discovery may use the v0 bridge. A command
	// without a native operation must fail before dialing or reusing a
	// cached asbuilt answer. Native operations use Client.Call directly.
	if r.Op != OpGetContext && AsdesiredEnabled() {
		return fmt.Errorf("%s: asbuilt fallback disabled in asdesired mode: %w", r.Op, ErrUnsupportedOverBDP)
	}
	if r.Op == OpWatchEvents {
		return fmt.Errorf("%s: %w", r.Op, ErrUnsupportedOverBDP)
	}
	call, err := EncodeCall(r, NewIdempotencyKey())
	if err != nil {
		return err
	}
	body, err := json.Marshal(call)
	if err != nil {
		return fmt.Errorf("%s: encoding the call: %w", r.Op, err)
	}

	var cr Request
	cr.Op = r.Op
	cr.Method = http.MethodPost
	cr.Path = CallPath(r.Op) + "/-/call"
	cr.IssueID, cr.DependsOnID, cr.Actor = r.IssueID, r.DependsOnID, r.Actor
	cr.Idempotent = r.Replayable()
	cr.Timeout = r.Timeout
	cr.carriesV0 = true
	u, err := c.resolve(cr.Path, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", r.Op, err)
	}

	var (
		res     *response
		memoKey string
		memoGen uint64
	)
	switch {
	case c.memo == nil:
	case memoable(r):
		args, err := json.Marshal(call.Arguments)
		if err != nil {
			return fmt.Errorf("%s: %w", r.Op, err)
		}
		key := "bdp " + r.Op + " " + string(args)
		if res, memoGen = c.memo.lookup(key); res == nil {
			memoKey = key
		}
	case r.Method != http.MethodGet:
		c.memo.clear()
		defer c.memo.clear()
	}
	if res == nil {
		if res, err = c.bdpRoundTrip(ctx, cr, u, body); err != nil {
			return err
		}
	}

	if res.status == http.StatusUnauthorized && c.creds != nil {
		retry, err := c.creds.Refresh(ctx)
		if err != nil {
			return fmt.Errorf("%s: refreshing the credential for the %s at %s: %w", r.Op, bdpServer, c.base.Redacted(), err)
		}
		if retry {
			if res, err = c.bdpRoundTrip(ctx, cr, u, body); err != nil {
				return err
			}
		}
	}

	if res.status < 200 || res.status >= 300 {
		prob := mapProblem(c.target(r), res.status, res.header, res.body, c.maxRetry)
		if res.status == http.StatusUnauthorized {
			prob.CredentialSource = credentialSource(c.creds)
		}
		return prob
	}
	if out == nil {
		return nil
	}
	if len(bytes.TrimSpace(res.body)) == 0 {
		return fmt.Errorf("%s: the %s at %s answered %d with an empty value", r.Op, bdpServer, c.base.Redacted(), res.status)
	}
	decodeBody := res.body
	if revisionBearingResponse(out) && c.serverPredatesRevisionStrings() {
		decodeBody = tolerateLegacyRevisionNumbers(decodeBody, out)
	}
	if err := json.Unmarshal(decodeBody, out); err != nil {
		return fmt.Errorf("%s: decoding the reply from the %s at %s: %w", r.Op, bdpServer, c.base.Redacted(), err)
	}
	if memoKey != "" {
		c.memo.put(memoKey, res, memoGen)
	}
	return nil
}

// bdpRoundTrip sends the call and returns the v0 response its Reply stands
// for.
func (c *Client) bdpRoundTrip(ctx context.Context, cr Request, u *url.URL, body []byte) (*response, error) {
	res, err := c.roundTrip(ctx, cr, u, body)
	if err != nil {
		return nil, err
	}
	v0, err := replyToV0(cr.Op, res)
	var no *V0NotOfferedError
	if errors.As(err, &no) {
		no.ServerURL = c.base.Redacted()
	}
	return v0, err
}

// ServiceDescriptor is the part of a BDP discovery signpost
// (core.lumen#ServiceDescriptor, `GET /` on the service base) this client
// reads.
type ServiceDescriptor struct {
	// Version is the BDP protocol version the service speaks, a full SemVer
	// that may carry a pre-release or build suffix (gastownhall/bdp#721).
	Version string `json:"version"`
	// Revision is the spec revision the service was built against, when it
	// says. It is shown, never checked. supportedVersions is not read: its
	// shape is still settling (gastownhall/bdp#721), and 0.2.3 has one
	// dialect.
	Revision string `json:"revision,omitempty"`
}

// SpokenBDPMinor is the BDP major.minor this client speaks. A patch release
// within it is compatible, so the patch is never compared.
const SpokenBDPMinor = "0.2"

// BDPMinor is version's major.minor, ignoring the patch and any pre-release
// or build suffix, or an error when version is not a SemVer.
func BDPMinor(version string) (string, error) {
	core := version
	if i := strings.IndexAny(core, "-+"); i >= 0 {
		core = core[:i]
	}
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return "", fmt.Errorf("BDP version %q is not major.minor.patch", version)
	}
	for _, p := range parts {
		if _, err := strconv.ParseUint(p, 10, 64); err != nil {
			return "", fmt.Errorf("BDP version %q is not major.minor.patch", version)
		}
	}
	return parts[0] + "." + parts[1], nil
}

// maxDiscoveryRedirects bounds the same-origin redirects discovery follows.
const maxDiscoveryRedirects = 3

// Discover reads the BDP discovery signpost at the client's base URL. It is
// meaningful only for a ProtocolBDP client, and refuses on any other.
func (c *Client) Discover(ctx context.Context) (*ServiceDescriptor, error) {
	sd, err := c.discover(ctx)
	return sd, c.relabel(err)
}

func (c *Client) discover(ctx context.Context) (*ServiceDescriptor, error) {
	const op = "bdpDiscovery"
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("%s: the client speaks %s, not %s", op, c.Protocol(), ProtocolBDP)
	}
	var dr Request
	dr.Op, dr.Method, dr.Path = op, http.MethodGet, "/"
	dr.passRedirect = true
	u, err := c.resolve(dr.Path, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	res, err := c.roundTrip(ctx, dr, u, nil)
	// A canonical (version-less) discovery url may answer 307 to the current
	// version's pinned url (gastownhall/bdp#721). Only 307: the canonical url
	// is a moving pointer to whichever version is current, so a 308
	// (permanent) there is a service bug, and is refused with every other
	// redirect. Discovery follows a 307 only within the same scheme and host:
	// a redirect elsewhere would carry the credential to a host the user
	// never named.
	for hops := 0; err == nil && res.status == http.StatusTemporaryRedirect; hops++ {
		next, ok := sameOriginRedirect(u, res.header.Get("Location"))
		if !ok || hops == maxDiscoveryRedirects {
			return nil, redirectRefused(op, c.base.Redacted(), &http.Response{StatusCode: res.status, Header: res.header})
		}
		u = next
		res, err = c.roundTrip(ctx, dr, u, nil)
	}
	if err != nil {
		return nil, err
	}
	if res.status < 200 || res.status >= 300 {
		return nil, mapProblem(c.target(dr), res.status, res.header, res.body, c.maxRetry)
	}
	var sd ServiceDescriptor
	if err := json.Unmarshal(res.body, &sd); err != nil {
		return nil, fmt.Errorf("%s: decoding the discovery document from %s: %w", op, c.base.Redacted(), err)
	}
	if sd.Version == "" {
		return nil, fmt.Errorf("%s: the discovery document from %s names no version", op, c.base.Redacted())
	}
	return &sd, nil
}

// sameOriginRedirect resolves location against from and returns it when it
// keeps from's scheme and host.
func sameOriginRedirect(from *url.URL, location string) (*url.URL, bool) {
	if location == "" {
		return nil, false
	}
	loc, err := url.Parse(location)
	if err != nil {
		return nil, false
	}
	next := from.ResolveReference(loc)
	if next.Scheme != from.Scheme || next.Host != from.Host || next.User != nil {
		return nil, false
	}
	return next, true
}

// bdpServer is what a bdp client's errors call the server it dialed.
const bdpServer = "BDP service"

// serverLabel is the server noun an error's Server field selects: "" is
// bd serve, the v0 default.
func serverLabel(server string) string {
	if server == "" {
		return "bd serve"
	}
	return server
}

// relabel makes err name a BDP service rather than bd serve when the client
// speaks bdp. A v0 client's errors are returned untouched.
func (c *Client) relabel(err error) error {
	if err == nil || c.protocol != ProtocolBDP {
		return err
	}
	var (
		ce  *ConnectError
		pe  *ProblemError
		rr  *RedirectRefusedError
		tl  *ResponseTooLargeError
		ave *APIVersionError
		pm  *ProjectMismatchError
	)
	if errors.As(err, &ce) {
		ce.Server = bdpServer
	}
	if errors.As(err, &pe) {
		pe.Server = bdpServer
	}
	if errors.As(err, &rr) {
		rr.Server = bdpServer
	}
	if errors.As(err, &tl) {
		tl.Server = bdpServer
	}
	if errors.As(err, &ave) {
		ave.Server = bdpServer
	}
	if errors.As(err, &pm) {
		pm.Server = bdpServer
	}
	return err
}

// ErrV0NotOffered reports a BDP service that does not offer bd's v0
// operations (v0/<operationId>): a native BDP server, not a bridge in front of
// a bd serve.
var ErrV0NotOffered = errors.New("the BDP service does not offer bd's v0 operations")

// V0NotOfferedError is that refusal for one operation. It is what every
// v0-backed command gets from such a service, in place of a bare 404.
type V0NotOfferedError struct {
	Op        string
	ServerURL string
}

func (e *V0NotOfferedError) Error() string {
	return fmt.Sprintf("the BDP service at %s does not offer bd's v0 operations (it has no %s), so bd's issue commands cannot run against it; use `bd call <operation>` to reach its own operations",
		e.ServerURL, CallPath(e.Op))
}

func (e *V0NotOfferedError) Unwrap() error { return ErrV0NotOffered }

// CallAdvertised reports whether the service's capabilities
// (core.lumen#Capabilities, `GET /sys/capabilities`) advertise `call`.
func (c *Client) CallAdvertised(ctx context.Context) (bool, error) {
	core, err := c.CoreCapabilities(ctx)
	if err != nil {
		return false, err
	}
	_, ok := core["call"]
	return ok, nil
}

// CoreCapabilities reads the service's capabilities (`GET /sys/capabilities`)
// and returns their `core` member: one entry per primitive the service
// offers, each holding that primitive's limits (core.lumen#CoreCapabilities).
// A primitive with no entry is not offered.
func (c *Client) CoreCapabilities(ctx context.Context) (map[string]json.RawMessage, error) {
	const op = "bdpCapabilities"
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("%s: the client speaks %s, not %s", op, c.Protocol(), ProtocolBDP)
	}
	var cr Request
	cr.Op, cr.Method, cr.Path = op, http.MethodGet, "sys/capabilities"
	u, err := c.resolve(cr.Path, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	res, err := c.roundTrip(ctx, cr, u, nil)
	if err != nil {
		return nil, c.relabel(err)
	}
	if res.status < 200 || res.status >= 300 {
		return nil, c.relabel(mapProblem(c.target(cr), res.status, res.header, res.body, c.maxRetry))
	}
	var caps struct {
		Body struct {
			Core map[string]json.RawMessage `json:"core"`
		} `json:"body"`
	}
	if err := json.Unmarshal(res.body, &caps); err != nil {
		return nil, fmt.Errorf("%s: decoding the capabilities from %s: %w", op, c.base.Redacted(), err)
	}
	// Core renamed the primitive get to show (gastownhall/bdp#806): a
	// service on the new text advertises core.show, one on the old text
	// core.get, with the same members. The rest of bd asks for "get", so
	// bd files show's entry under get. show is the normative name, so when
	// a service advertises both, show's members are the ones bd reads.
	if show, ok := caps.Body.Core["show"]; ok {
		caps.Body.Core["get"] = show
	}
	// Core replaced list with enumerate (gastownhall/bdp#819), and the
	// rest of bd asks for "list" the same way. enumerate's entry is filed
	// under list too, and stays under its own name, which is how bd knows
	// to send GET /-/enumerate.
	if enumerate, ok := caps.Body.Core["enumerate"]; ok {
		caps.Body.Core["list"] = enumerate
	}
	return caps.Body.Core, nil
}
