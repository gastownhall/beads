package wire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// The generic BDP call (`bd call`, piece C10). The v0 dispatcher (doBDP) knows
// one family of operations, bd's own v0/<operationId>, and turns each Reply
// back into a v0 response. Call knows none: it sends any operation path with
// whatever arguments it is given, and returns the answer as the service gave
// it, without reading the value.

// CallResult is the answer to a generic BDP call.
type CallResult struct {
	// Status is the HTTP status of the answer.
	Status int
	// Outcome is the call's core.lumen#Outcome exactly as the service sent
	// it: `kind` and, by arm, `value`, `error`, `problem` or `reason`. It is
	// nil when the call never ran, and Problem says why.
	Outcome json.RawMessage
	// Kind is Outcome's `kind`: success, failure, fault, canceled, or an arm
	// this client does not know (the union is open).
	Kind string
	// Problem is the bare Problem the service refused the call with before
	// dispatching it (bad arguments, no credential, no such operation). It is
	// set only when Outcome is nil.
	Problem json.RawMessage
	// NotOffered says that refusal means the service has no such operation,
	// or does not take calls at all: a 404, 405 or 501 that carries no v0
	// problem.
	NotOffered bool
	// CallID and Cause are the Reply's identifiers, when it had them.
	CallID string
	Cause  string
}

// NormalizeCallOp is the operation path a user typed, made into the path a
// call is POSTed under: a leading "/" is dropped, and a path with nothing
// in it, a query, a fragment, an empty segment, a dot segment or a
// malformed percent-escape is refused.
func NormalizeCallOp(op string) (string, error) {
	p := strings.TrimPrefix(strings.TrimSpace(op), "/")
	if p == "" {
		return "", errors.New("no operation path given")
	}
	if strings.ContainsAny(p, "?#") {
		return "", fmt.Errorf("operation path %q has a query or fragment; an operation path is segments only", op)
	}
	for _, seg := range strings.Split(p, "/") {
		switch seg {
		case "":
			return "", fmt.Errorf("operation path %q has an empty segment", op)
		case ".", "..", "-":
			return "", fmt.Errorf("operation path %q has a %q segment", op, seg)
		}
		if err := checkEscapes(seg); err != nil {
			return "", fmt.Errorf("operation path %q: %w", op, err)
		}
	}
	return p, nil
}

// CallOnlyReads reports whether a call on the operation path op (as
// NormalizeCallOp gives it) is known to change nothing: one of bd's own v0
// operations (AsbuiltCallPrefix + operationId) that the embedded v0 document
// routes as a GET, or the standard library's reflect, a pure function
// (stdlib.lumen `fn reflect`). It is read from this build's own copy of the
// v0 document, not from the service, so a service cannot talk its way past
// it. bd cannot tell what any other operation does, so bd's read-only mode
// refuses it.
func CallOnlyReads(op string) bool {
	if op == StdlibCallPrefix+"reflect" {
		return true
	}
	id, ok := strings.CutPrefix(op, AsbuiltCallPrefix)
	if !ok {
		return false
	}
	so, err := lookupSpecOp(id)
	return err == nil && so.Method == http.MethodGet
}

// Call sends one BDP call: POST {base}/{op}/-/call with arguments and a
// freshly minted idempotency key. Any answer the service gives is a
// CallResult; an error is returned only when no answer could be read
// (the service unreachable, a refused redirect, a reply that is not JSON).
//
// It is meaningful only for a ProtocolBDP client, and refuses on any other.
// The call is not replayed when the connection stalls, since nothing here
// knows whether the operation is safe to repeat; a 401 is retried once after
// refreshing the credential, as every request is, because a call refused
// for its credential never ran.
func (c *Client) Call(ctx context.Context, op string, args []CallArgument) (*CallResult, error) {
	res, err := c.call(ctx, op, args, false)
	return res, c.relabel(err)
}

// CallNamed explicitly selects the named-object profile. Only one
// transmission is permitted, even on a credential rejection.
func (c *Client) CallNamed(ctx context.Context, op string, args []CallArgument) (*CallResult, error) {
	res, err := c.call(ctx, op, args, true)
	return res, c.relabel(err)
}

func (c *Client) call(ctx context.Context, op string, args []CallArgument, named bool) (*CallResult, error) {
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("call %s: the client speaks %s, not %s", op, c.Protocol(), ProtocolBDP)
	}
	path, err := NormalizeCallOp(op)
	if err != nil {
		return nil, err
	}
	if args == nil {
		args = []CallArgument{}
	}
	var request any = CallRequest{Arguments: args, IdempotencyKey: NewIdempotencyKey()}
	if named {
		fields := make(map[string]any, len(args))
		for _, a := range args {
			if _, ok := fields[a.Name]; ok {
				return nil, fmt.Errorf("duplicate named argument %q", a.Name)
			}
			fields[a.Name] = a.Value
		}
		request = map[string]any{"arguments": fields}
	}
	body, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("call %s: encoding the call: %w", path, err)
	}

	var cr Request
	cr.Op = path
	cr.Method = http.MethodPost
	cr.Path = path + "/-/call"
	u, err := c.resolve(cr.Path, nil)
	if err != nil {
		return nil, fmt.Errorf("call %s: %w", path, err)
	}
	res, err := c.roundTrip(ctx, cr, u, body)
	if err != nil {
		return nil, err
	}
	if !named && res.status == http.StatusUnauthorized && c.creds != nil {
		ctx, retry, err := c.refreshAfter401(ctx, challengeFrom(res.header), res.sentAuth)
		if err != nil {
			return nil, &CredentialError{Err: fmt.Errorf("call %s: refreshing the credential for the %s at %s: %w", path, bdpServer, c.base.Redacted(), err)}
		}
		if retry {
			if res, err = c.roundTrip(ctx, cr, u, body); err != nil {
				return nil, err
			}
		}
	}
	return c.readCallResult(path, res)
}

// readCallResult reads the service's answer to a call: a Reply with an
// outcome, or a bare Problem.
func (c *Client) readCallResult(op string, res *response) (*CallResult, error) {
	out := &CallResult{Status: res.status}
	var reply struct {
		Outcome json.RawMessage `json:"outcome"`
		CallID  string          `json:"callId"`
		Cause   string          `json:"cause"`
	}
	decodeErr := json.Unmarshal(res.body, &reply)
	if decodeErr == nil && len(reply.Outcome) > 0 && !isJSONNull(reply.Outcome) {
		var o struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(reply.Outcome, &o); err != nil || o.Kind == "" {
			return nil, fmt.Errorf("call %s: the %s at %s answered %d with an outcome that has no kind", op, bdpServer, c.base.Redacted(), res.status)
		}
		out.Outcome, out.Kind, out.CallID, out.Cause = reply.Outcome, o.Kind, reply.CallID, reply.Cause
		return out, nil
	}
	if res.status >= 200 && res.status < 300 {
		return nil, fmt.Errorf("call %s: the %s at %s answered %d with no outcome", op, bdpServer, c.base.Redacted(), res.status)
	}
	if decodeErr != nil || !strings.HasPrefix(strings.TrimSpace(string(res.body)), "{") {
		// Not a Problem at all (a proxy's HTML page, say): mapProblem says
		// what the status means and quotes what it can.
		var r Request
		r.Op = op
		return nil, mapProblem(c.target(r), res.status, res.header, res.body, c.maxRetry)
	}
	out.Problem = res.body
	out.NotOffered = notOffered(res)
	return out, nil
}
