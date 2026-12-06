package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

// The BDP dispatcher (v0 bridge piece C4): with Options.Protocol set to
// ProtocolBDP, Do sends every v0 operation as a BDP `call` on
// `{base}/v0/<Op>/-/call` instead of dialing the v0 route. Everything above
// Do (Preflight, the capability cache, the roles, the encoders, the error
// sentinels) is unchanged; getContext is just `call v0/getContext`.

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

// doBDP is Do's twin for ProtocolBDP. It differs from Do only where the wire
// does: the request is a call body POSTed to the operation's call path, the
// answer is a Reply (replyToV0 turns it back into the v0 response), and the
// read memo is keyed by operation and arguments rather than URL.
//
// The idempotency key is minted once per Do and rides in the body, so both
// of roundTrip's replays (a stalled replayable request, the 401 retry) resend
// it unchanged.
func (c *Client) doBDP(ctx context.Context, r Request, out any) error {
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
			return fmt.Errorf("%s: refreshing the credential for bd serve at %s: %w", r.Op, c.base.Redacted(), err)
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
		return fmt.Errorf("%s: bd serve at %s answered %d with an empty body", r.Op, c.base.Redacted(), res.status)
	}
	decodeBody := res.body
	if revisionBearingResponse(out) && c.serverPredatesRevisionStrings() {
		decodeBody = tolerateLegacyRevisionNumbers(decodeBody, out)
	}
	if err := json.Unmarshal(decodeBody, out); err != nil {
		return fmt.Errorf("%s: decoding the response from bd serve at %s: %w", r.Op, c.base.Redacted(), err)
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
	return replyToV0(cr.Op, res)
}

// ServiceDescriptor is the part of a BDP discovery signpost
// (core.lumen#ServiceDescriptor, `GET /` on the service base) this client
// reads.
type ServiceDescriptor struct {
	// Version is the BDP protocol version the service speaks, a full SemVer.
	Version string `json:"version"`
}

// Discover reads the BDP discovery signpost at the client's base URL. It is
// meaningful only for a ProtocolBDP client, and refuses on any other.
func (c *Client) Discover(ctx context.Context) (*ServiceDescriptor, error) {
	const op = "bdpDiscovery"
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("%s: the client speaks %s, not %s", op, c.Protocol(), ProtocolBDP)
	}
	var dr Request
	dr.Op, dr.Method, dr.Path = op, http.MethodGet, "/"
	u, err := c.resolve(dr.Path, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	res, err := c.roundTrip(ctx, dr, u, nil)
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
