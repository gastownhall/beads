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

// BDP `list` (core.lumen#list): GET {base}/-/list, the scope's current
// resources as a ResourcePage {items, cursor?, head}. The client sends the
// parameters it is given and returns the page as the service wrote it; it
// does not walk the cursor or reshape the items.

// BDPListPath is the scope-level `list` action: the action fence with an
// empty left side.
const BDPListPath = "-/list"

// ListParams are the query parameters of one `list` request. A zero field
// is not sent.
type ListParams struct {
	// Where is the flat-AND Filter (core.lumen#Filter), as JSON.
	Where json.RawMessage
	// Select is the selector (core.lumen#selector), as JSON: the complete
	// form, which carries include, omit and expand together.
	Select json.RawMessage
	// Limit caps the page; 0 sends none, so the service's maxLimit bounds it.
	Limit int
	// After resumes after this cursor (exclusive).
	After string
}

// ListResult is the service's answer to `list`: the page on a 2xx,
// otherwise the Problem it answered with.
type ListResult struct {
	Status  int
	Page    json.RawMessage
	Problem json.RawMessage
}

// List reads one page with BDP `list`. Any answer the service gives is a
// ListResult; an error is returned only when no answer could be read. It is
// meaningful only for a ProtocolBDP client.
func (c *Client) List(ctx context.Context, p ListParams) (*ListResult, error) {
	res, err := c.list(ctx, p)
	return res, c.relabel(err)
}

func (c *Client) list(ctx context.Context, p ListParams) (*ListResult, error) {
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("list: the client speaks %s, not %s", c.Protocol(), ProtocolBDP)
	}
	query := url.Values{}
	if len(p.Where) > 0 {
		query.Set("where", string(p.Where))
	}
	if len(p.Select) > 0 {
		query.Set("select", string(p.Select))
	}
	if p.Limit > 0 {
		query.Set("limit", strconv.Itoa(p.Limit))
	}
	if p.After != "" {
		query.Set("after", p.After)
	}
	return c.readPage(ctx, "list", BDPListPath, query)
}

// readPage sends one windowed read (list, revisions) and returns the page on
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
		ctx, retry, err := c.refreshAfter401(ctx, challengeFrom(res.header), res.sentAuth)
		if err != nil {
			return nil, &CredentialError{Err: fmt.Errorf("%s: refreshing the credential for the %s at %s: %w", op, bdpServer, c.base.Redacted(), err)}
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
