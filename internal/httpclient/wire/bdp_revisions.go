package wire

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
)

// BDP `revisions` (core.lumen#revisions): GET {base}/{id}/-/revisions, one
// resource's history as a ResourcePage {items, channel?, cursor?}, the same
// page `enumerate` answers: when more remain, the rest is a pull of the
// channel after the cursor (PullPage). The target is unpinned; `select`
// projects each revision. Like enumerate, the client returns the page as
// the service wrote it.

// BDPRevisionsAction is `revisions`' action, right of the action fence.
const BDPRevisionsAction = "-/revisions"

// RevisionsParams are the query parameters of one `revisions` request. A
// zero field is not sent. revisions takes no Filter.
type RevisionsParams struct {
	Select []byte
	Limit  int
	// After is the cursor of a service from before gastownhall/bdp#819,
	// whose revisions resumed by itself.
	After string
}

// Revisions reads one page of the history of the resource at path id id.
// Any answer the service gives is a ListResult; an error is returned only
// when no answer could be read. It is meaningful only for a ProtocolBDP
// client.
func (c *Client) Revisions(ctx context.Context, id string, p RevisionsParams) (*ListResult, error) {
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("revisions: the client speaks %s, not %s", c.Protocol(), ProtocolBDP)
	}
	path, err := idPath(id)
	if err != nil {
		return nil, fmt.Errorf("revisions: %w", err)
	}
	query := url.Values{}
	if len(p.Select) > 0 {
		query.Set("select", string(p.Select))
	}
	if p.Limit > 0 {
		query.Set("limit", strconv.Itoa(p.Limit))
	}
	if p.After != "" {
		query.Set("after", p.After)
	}
	res, err := c.readPage(ctx, "revisions", path+"/"+BDPRevisionsAction, query)
	return res, c.relabel(err)
}
