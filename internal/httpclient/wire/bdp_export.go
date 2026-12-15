package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// BDP `export` (core.lumen#export): GET {base}/-/export, the scope as a
// stream of JSON lines: a begin record, one resource a line, an end record.
// A service may cut the stream across requests. A part that is not the last
// names where the next starts in the BDP-Cursor response header, and the
// next request sends that cursor and nothing of the selection
// (gastownhall/bdp#806).

// BDPExportPath is the scope-level `export` action.
const BDPExportPath = "-/export"

// BDPCursorHeader carries the resume cursor of a jsonl read.
const BDPCursorHeader = "BDP-Cursor"

// BDPHeadHeader says, beside a page sent as its items alone, whether the
// page reached the head of what it reads.
const BDPHeadHeader = "BDP-Head"

// ExportParams are the query parameters of one `export` request. A zero
// field is not sent.
type ExportParams struct {
	// Where is the flat-AND Filter, as JSON; Select the selector, as JSON.
	Where  json.RawMessage
	Select json.RawMessage
	// Revisions asks for every revision instead of the current state.
	Revisions bool
	// Limit caps the records of this part; 0 sends none.
	Limit int
	// After resumes after this cursor.
	After string
}

// ExportResult is the service's answer to `export`: on a 2xx the JSON lines
// as it wrote them and, when more parts remain, the cursor of the next;
// otherwise the Problem it answered with.
type ExportResult struct {
	Status  int
	Lines   []byte
	Cursor  string
	Problem json.RawMessage
}

// ExportStream is the service's answer to `export`, read as it arrives: on
// a 2xx, Lines is the body, unread, and Cursor the BDP-Cursor header, which
// names where the next part starts when more remain; otherwise the Problem
// it answered with, and Lines nil. The caller closes Lines.
type ExportStream struct {
	Status  int
	Lines   io.ReadCloser
	Cursor  string
	Problem json.RawMessage
}

// ExportStream reads one part of an export as a stream (gastownhall/bdp#809).
// An export has no upper size, so its 2xx body is handed to the caller
// unread and uncapped, with no client timeout: the caller copies it out as
// it comes, and its context ends it. The cursor is read from the headers,
// before the body. A refusal's body is a bounded Problem, read and capped as
// every other answer is. An error is returned only when no answer could be
// read. It is meaningful only for a ProtocolBDP client.
func (c *Client) ExportStream(ctx context.Context, p ExportParams) (*ExportStream, error) {
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("export: the client speaks %s, not %s", c.Protocol(), ProtocolBDP)
	}
	r, u, err := c.exportRequest(p)
	if err != nil {
		return nil, err
	}
	resp, err := c.exportDo(ctx, r, u)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized && c.creds != nil {
		_ = resp.Body.Close()
		retry, err := c.creds.Refresh(ctx)
		if err != nil {
			return nil, fmt.Errorf("export: refreshing the credential for the %s at %s: %w", bdpServer, c.base.Redacted(), err)
		}
		if !retry {
			return &ExportStream{Status: resp.StatusCode, Problem: exportProblem(resp.StatusCode, nil)}, nil
		}
		if resp, err = c.exportDo(ctx, r, u); err != nil {
			return nil, err
		}
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_ = resp.Body.Close()
		return nil, redirectRefused(r.Op, c.base.Redacted(), resp)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return &ExportStream{Status: resp.StatusCode, Lines: resp.Body, Cursor: resp.Header.Get(BDPCursorHeader)}, nil
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, c.maxBytes+1))
	if err != nil {
		return nil, &ConnectError{Op: r.Op, ServerURL: c.base.Redacted(), Err: err}
	}
	if int64(len(raw)) > c.maxBytes {
		return nil, &ResponseTooLargeError{Op: r.Op, ServerURL: c.base.Redacted(), Limit: c.maxBytes}
	}
	return &ExportStream{Status: resp.StatusCode, Problem: exportProblem(resp.StatusCode, raw)}, nil
}

// exportRequest is the one `export` request p asks for, and its URL.
func (c *Client) exportRequest(p ExportParams) (Request, *url.URL, error) {
	query := url.Values{}
	if len(p.Where) > 0 {
		query.Set("where", string(p.Where))
	}
	if len(p.Select) > 0 {
		query.Set("select", string(p.Select))
	}
	if p.Revisions {
		query.Set("revisions", "true")
	}
	if p.Limit > 0 {
		query.Set("limit", strconv.Itoa(p.Limit))
	}
	if p.After != "" {
		query.Set("after", p.After)
	}
	var r Request
	r.Op = "export"
	r.Method = http.MethodGet
	r.Path = BDPExportPath
	r.Query = query
	r.Idempotent = true
	r.Header = http.Header{"Accept": {"application/jsonl, application/problem+json"}}
	u, err := c.resolve(r.Path, query)
	if err != nil {
		return r, nil, fmt.Errorf("export: %w", err)
	}
	return r, u, nil
}

// exportDo sends one stamped export request on the stream client, which
// keeps the client's transport and refused redirects but has no timeout.
func (c *Client) exportDo(ctx context.Context, r Request, u *url.URL) (*http.Response, error) {
	req, err := c.newRequest(ctx, r, u, nil)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	//nolint:gosec // G704: the URL is the workspace's configured server; dialing it IS the feature.
	resp, err := c.streamClient().Do(req)
	if err != nil {
		if de := dialFailure(r.Op, u.Host, err, time.Since(started)); de != nil && ctx.Err() == nil {
			return nil, &ConnectError{Op: r.Op, ServerURL: c.base.Redacted(), Err: de}
		}
		return nil, &ConnectError{Op: r.Op, ServerURL: c.base.Redacted(), Err: err}
	}
	return resp, nil
}

// exportProblem is a refusal's body as a Problem: the body itself when it is
// JSON, else one that carries the status and the body as its detail.
func exportProblem(status int, raw []byte) json.RawMessage {
	body := bytes.TrimSpace(raw)
	if json.Valid(body) && len(body) > 0 {
		return json.RawMessage(body)
	}
	quoted, _ := json.Marshal(string(body))
	return json.RawMessage(`{"status":` + strconv.Itoa(status) + `,"detail":` + string(quoted) + `}`)
}

// Export reads one part of an export. Any answer the service gives is an
// ExportResult; an error is returned only when no answer could be read. It
// is meaningful only for a ProtocolBDP client.
func (c *Client) Export(ctx context.Context, p ExportParams) (*ExportResult, error) {
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("export: the client speaks %s, not %s", c.Protocol(), ProtocolBDP)
	}
	r, u, err := c.exportRequest(p)
	if err != nil {
		return nil, err
	}
	res, err := c.roundTrip(ctx, r, u, nil)
	if err != nil {
		return nil, c.relabel(err)
	}
	if res.status == http.StatusUnauthorized && c.creds != nil {
		retry, err := c.creds.Refresh(ctx)
		if err != nil {
			return nil, fmt.Errorf("export: refreshing the credential for the %s at %s: %w", bdpServer, c.base.Redacted(), err)
		}
		if retry {
			if res, err = c.roundTrip(ctx, r, u, nil); err != nil {
				return nil, c.relabel(err)
			}
		}
	}
	out := &ExportResult{Status: res.status}
	if res.status >= 200 && res.status < 300 {
		out.Lines = res.body
		out.Cursor = res.header.Get(BDPCursorHeader)
		return out, nil
	}
	out.Problem = exportProblem(res.status, res.body)
	return out, nil
}
