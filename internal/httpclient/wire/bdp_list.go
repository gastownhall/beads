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

// BDP `enumerate` (core.lumen#enumerate): GET {base}/-/enumerate, the
// scope's current resources as a ResourcePage {items, channel?, cursor?}.
// When more remain, channel holds every match from the first and cursor is
// the position just after items: the next page is a pull of the channel
// after that cursor (PullPage). enumerate replaced Core's `list`
// (gastownhall/bdp#819), GET {base}/-/list, whose pages resumed with
// `after`; a service from before then is sent that instead (OldList). The
// client sends the parameters it is given and returns the page as the
// service wrote it; it does not walk the cursor or reshape the items.

// BDPEnumeratePath is the scope-level `enumerate` action: the action fence
// with an empty left side.
const BDPEnumeratePath = "-/enumerate"

// BDPListPath is Core's `list` from before gastownhall/bdp#819.
const BDPListPath = "-/list"

// ListParams are the query parameters of one `list` request. A zero field
// is not sent.
type ListParams struct {
	// Where is the flat-AND Filter (core.lumen#Filter), as JSON.
	Where json.RawMessage
	// Select is the selector (core.lumen#selector), as JSON: the complete
	// form, which carries include, omit and expand together.
	Select json.RawMessage
	// Sort is the ordering ([core.lumen#SortKey]), as JSON. A service
	// that does not advertise sort refuses it.
	Sort json.RawMessage
	// Limit caps the page; 0 sends none, so the service's own page size
	// applies. A limit of 0 is never sent: on enumerate it asks for no items.
	Limit int
	// After resumes after this cursor (exclusive). Only `list` takes it
	// (OldList); enumerate's later pages are pulls of its channel.
	After string
	// OldList sends Core's `list` from before gastownhall/bdp#819.
	OldList bool
}

// ListResult is the service's answer to `enumerate` or `list`: the page on a 2xx,
// otherwise the Problem it answered with.
type ListResult struct {
	Status  int
	Page    json.RawMessage
	Problem json.RawMessage
}

// List reads one page with BDP `enumerate`, or `list` on a service from
// before gastownhall/bdp#819 (OldList). Any answer the service gives is a
// ListResult; an error is returned only when no answer could be read. It is
// meaningful only for a ProtocolBDP client.
func (c *Client) List(ctx context.Context, p ListParams) (*ListResult, error) {
	res, err := c.list(ctx, p)
	return res, c.relabel(err)
}

func (c *Client) list(ctx context.Context, p ListParams) (*ListResult, error) {
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("enumerate: the client speaks %s, not %s", c.Protocol(), ProtocolBDP)
	}
	query := url.Values{}
	if len(p.Where) > 0 {
		query.Set("where", string(p.Where))
	}
	if len(p.Select) > 0 {
		query.Set("select", string(p.Select))
	}
	if len(p.Sort) > 0 {
		query.Set("sort", string(p.Sort))
	}
	if p.Limit > 0 {
		query.Set("limit", strconv.Itoa(p.Limit))
	}
	if !p.OldList {
		if p.After != "" {
			return nil, fmt.Errorf("enumerate: takes no after; the next page is a pull of the channel the first named")
		}
		return c.readPage(ctx, "enumerate", BDPEnumeratePath, query)
	}
	if p.After != "" {
		query.Set("after", p.After)
	}
	return c.readPage(ctx, "list", BDPListPath, query)
}

// readPage sends one windowed read (enumerate, list, revisions, pull) and returns the page on
// a 2xx, otherwise the service's Problem, retrying once after a credential
// refresh on 401. An error is returned only when no answer was read.
func (c *Client) readPage(ctx context.Context, op, path string, query url.Values) (*ListResult, error) {
	var r Request
	r.Op = op
	r.Method = http.MethodGet
	r.Path = path
	r.Query = query
	r.Idempotent = true
	u, err := c.resolve(path, query)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	res, err := c.roundTrip(ctx, r, u, nil)
	if err != nil {
		return nil, err
	}
	if res.status == http.StatusUnauthorized && c.creds != nil {
		retry, err := c.creds.Refresh(ctx)
		if err != nil {
			return nil, fmt.Errorf("%s: refreshing the credential for the %s at %s: %w", op, bdpServer, c.base.Redacted(), err)
		}
		if retry {
			if res, err = c.roundTrip(ctx, r, u, nil); err != nil {
				return nil, err
			}
		}
	}
	out := &ListResult{Status: res.status}
	body := bytes.TrimSpace(res.body)
	if res.status >= 200 && res.status < 300 {
		if op == "pull" && bytes.HasPrefix(body, []byte("[")) && json.Valid(body) {
			// Some services answer a pull with the items alone, and name
			// where the next page starts in the BDP-Cursor header, as an
			// export does. It is the same page.
			page := map[string]any{"items": json.RawMessage(body)}
			if cursor := res.header.Get(BDPCursorHeader); cursor != "" {
				page["cursor"] = cursor
			}
			if head := res.header.Get(BDPHeadHeader); head != "" {
				page["head"] = head == "true"
			}
			out.Page, _ = json.Marshal(page)
			return out, nil
		}
		if !bytes.HasPrefix(body, []byte("{")) || !json.Valid(body) {
			return nil, fmt.Errorf("%s: the BDP service answered with something that is not a page (status %d)", op, res.status)
		}
		out.Page = json.RawMessage(body)
		return out, nil
	}
	if json.Valid(body) && len(body) > 0 {
		out.Problem = json.RawMessage(body)
	} else {
		quoted, _ := json.Marshal(string(body))
		out.Problem = json.RawMessage(`{"status":` + strconv.Itoa(res.status) + `,"detail":` + string(quoted) + `}`)
	}
	return out, nil
}

// PullPage reads one page of a finite channel with BDP `pull`
// (core.lumen#pull), in the page transport: GET {base}/{channel}/-/pull.
// It is how the rest of an enumerate, a revisions or a standard-library
// query is read: the channel's id and a cursor are all the request
// carries. after is empty for the channel's first value; a channel holds
// its sequence from the first, so the page after a first answer is the
// pull after that answer's cursor. Like List, it returns the page as the service wrote
// it and does not walk the cursor.
func (c *Client) PullPage(ctx context.Context, channel, after string, limit int) (*ListResult, error) {
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("pull: the client speaks %s, not %s", c.Protocol(), ProtocolBDP)
	}
	path, err := idPath(channel)
	if err != nil {
		return nil, fmt.Errorf("pull: %w", err)
	}
	query := url.Values{}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	if after != "" {
		query.Set("after", after)
	}
	res, err := c.readPage(ctx, "pull", path+"/-/pull", query)
	return res, c.relabel(err)
}
