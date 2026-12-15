package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// The BDP write primitives (core.lumen#create, #put, #patch, #delete), as
// bdp-cli.md §3 routes them:
//
//	create  POST   /-/create  body: a WriteBody          -> 201, the pinned ref
//	put     PUT    /{id}      body: a WriteBody          -> the pinned ref
//	patch   PATCH  /{id}      body: an RFC 6902 patch    -> the pinned ref
//	delete  DELETE /{id}                                 -> a DeleteResult
//
// Write guards ride the request line, never the body (core.lumen#put):
// If-Match (ifRevision), If-None-Match: * (ifAbsent, put only) and
// ?precondition= (a Filter). bd sends what it is given and reports what the
// service answers; it interprets neither the body nor the answer.

// BDPCreatePath is create's scope action, under the action fence.
const BDPCreatePath = "-/create"

// WriteGuards are a write's preconditions.
type WriteGuards struct {
	// IfRevision is sent as If-Match.
	IfRevision string
	// IfAbsent sends If-None-Match: * (put only).
	IfAbsent bool
	// Precondition is a Filter, sent as ?precondition=.
	Precondition json.RawMessage
}

// DeleteOptions are delete's query flags beyond the guards.
type DeleteOptions struct {
	Cascade bool
	DryRun  bool
}

// WriteResult is a write's answer: on a 2xx its JSON body (the written ref,
// or a DeleteResult) and the Location and ETag headers; otherwise the
// service's Problem. An error is returned only when no answer was read.
type WriteResult struct {
	Status   int
	Answer   json.RawMessage
	Location string
	ETag     string
	Problem  json.RawMessage
}

// Create sends body (a WriteBody) to create. idempotencyKey, when not empty,
// is sent as Idempotency-Key.
func (c *Client) Create(ctx context.Context, body json.RawMessage, idempotencyKey string) (*WriteResult, error) {
	h := http.Header{}
	if idempotencyKey != "" {
		h.Set("Idempotency-Key", idempotencyKey)
	}
	res, err := c.bdpWrite(ctx, "create", http.MethodPost, BDPCreatePath, nil, h, body)
	return res, c.relabel(err)
}

// Put sends body (a WriteBody) to put at path id id.
func (c *Client) Put(ctx context.Context, id string, body json.RawMessage, g WriteGuards) (*WriteResult, error) {
	path, err := idPath(id)
	if err != nil {
		return nil, fmt.Errorf("put: %w", err)
	}
	h, q := g.header(), g.query()
	if g.IfAbsent {
		h.Set("If-None-Match", "*")
	}
	res, err := c.bdpWrite(ctx, "put", http.MethodPut, path, q, h, body)
	return res, c.relabel(err)
}

// Patch sends patch (an RFC 6902 JSON Patch, root-addressed) to the
// resource at path id id.
func (c *Client) Patch(ctx context.Context, id string, patch json.RawMessage, g WriteGuards) (*WriteResult, error) {
	path, err := idPath(id)
	if err != nil {
		return nil, fmt.Errorf("patch: %w", err)
	}
	h := g.header()
	h.Set("Content-Type", "application/json-patch+json")
	res, err := c.bdpWrite(ctx, "patch", http.MethodPatch, path, g.query(), h, patch)
	return res, c.relabel(err)
}

// Delete retires the resource at path id id.
func (c *Client) Delete(ctx context.Context, id string, g WriteGuards, o DeleteOptions) (*WriteResult, error) {
	path, err := idPath(id)
	if err != nil {
		return nil, fmt.Errorf("delete: %w", err)
	}
	q := g.query()
	if o.Cascade {
		q.Set("cascade", "true")
	}
	if o.DryRun {
		q.Set("dryRun", "true")
	}
	res, err := c.bdpWrite(ctx, "delete", http.MethodDelete, path, q, g.header(), nil)
	return res, c.relabel(err)
}

func (g WriteGuards) header() http.Header {
	h := http.Header{}
	if g.IfRevision != "" {
		h.Set("If-Match", entityTag(g.IfRevision))
	}
	return h
}

// entityTag is a revision as If-Match carries it: a strong entity-tag, the
// revision in double quotes (core.lumen's HTTP binding, RFC 9110 §8.8.3).
// A value that is already an entity-tag, or "*", is sent as given.
func entityTag(rev string) string {
	if rev == "*" || strings.HasPrefix(rev, `"`) || strings.HasPrefix(rev, `W/"`) {
		return rev
	}
	return `"` + rev + `"`
}

func (g WriteGuards) query() url.Values {
	q := url.Values{}
	if len(g.Precondition) > 0 {
		q.Set("precondition", string(g.Precondition))
	}
	return q
}

// bdpWrite sends one write and reads its answer, retrying once after a
// credential refresh on 401 as get and list do.
func (c *Client) bdpWrite(ctx context.Context, op, method, path string, query url.Values, header http.Header, body []byte) (*WriteResult, error) {
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("%s: the client speaks %s, not %s", op, c.Protocol(), ProtocolBDP)
	}
	var r Request
	r.Op = op
	r.Method = method
	r.Path = path
	r.Query = query
	r.Header = header
	u, err := c.resolve(path, query)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	res, err := c.roundTrip(ctx, r, u, body)
	if err != nil {
		return nil, err
	}
	if res.status == http.StatusUnauthorized && c.creds != nil {
		retry, err := c.creds.Refresh(ctx)
		if err != nil {
			return nil, fmt.Errorf("%s: refreshing the credential for the %s at %s: %w", op, bdpServer, c.base.Redacted(), err)
		}
		if retry {
			if res, err = c.roundTrip(ctx, r, u, body); err != nil {
				return nil, err
			}
		}
	}
	out := &WriteResult{Status: res.status}
	answer := bytes.TrimSpace(res.body)
	if res.status >= 200 && res.status < 300 {
		out.Location = res.header.Get("Location")
		out.ETag = res.header.Get("ETag")
		switch {
		case len(answer) == 0:
		case json.Valid(answer):
			out.Answer = json.RawMessage(answer)
		default:
			return nil, fmt.Errorf("%s: the %s answered with something that is not JSON (status %d)", op, bdpServer, res.status)
		}
		return out, nil
	}
	if json.Valid(answer) && len(answer) > 0 {
		out.Problem = json.RawMessage(answer)
	} else {
		quoted, _ := json.Marshal(string(answer))
		out.Problem = json.RawMessage(`{"status":` + strconv.Itoa(res.status) + `,"detail":` + string(quoted) + `}`)
	}
	return out, nil
}

// BDPImportPath is the scope-level `import` action.
const BDPImportPath = "-/import"

// ImportOptions are Core's ImportStrategy members that travel as query
// parameters (core.lumen#import). A false field is not sent.
type ImportOptions struct {
	// Dedup skips a record already present instead of faulting.
	Dedup bool
	// AllowStale admits a record whose revision is behind the store's.
	AllowStale bool
	// DryRun validates and reports, and writes nothing.
	DryRun bool
}

// Import sends stream, the JSON lines of an export (a begin record, one
// resource a line, an end record), to the scope's import in one request.
// The answer is Core's ImportAck.
func (c *Client) Import(ctx context.Context, stream []byte, o ImportOptions) (*WriteResult, error) {
	q := url.Values{}
	if o.Dedup {
		q.Set("dedup", "true")
	}
	if o.AllowStale {
		q.Set("allowStale", "true")
	}
	if o.DryRun {
		q.Set("dryRun", "true")
	}
	h := http.Header{"Content-Type": {"application/jsonl"}}
	res, err := c.bdpWrite(ctx, "import", http.MethodPost, BDPImportPath, q, h, stream)
	return res, c.relabel(err)
}
