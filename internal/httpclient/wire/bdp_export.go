package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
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

// Export reads one part of an export. Any answer the service gives is an
// ExportResult; an error is returned only when no answer could be read. It
// is meaningful only for a ProtocolBDP client.
func (c *Client) Export(ctx context.Context, p ExportParams) (*ExportResult, error) {
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("export: the client speaks %s, not %s", c.Protocol(), ProtocolBDP)
	}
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
		return nil, fmt.Errorf("export: %w", err)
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
	body := bytes.TrimSpace(res.body)
	if json.Valid(body) && len(body) > 0 {
		out.Problem = json.RawMessage(body)
	} else {
		quoted, _ := json.Marshal(string(body))
		out.Problem = json.RawMessage(`{"status":` + strconv.Itoa(res.status) + `,"detail":` + string(quoted) + `}`)
	}
	return out, nil
}
