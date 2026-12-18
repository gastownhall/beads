package wire

import (
	"context"
	"net/http"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
)

// The two workspace-wide label writes (labels:rename, labels:propagate). Each
// is one transaction on the server, so each is one request here: there is no
// client-side split and no composed fallback. A server that does not
// advertise the token is refused by Preflight before the dial, naming it.

// RenameLabel moves every carrier of old_label onto new_label.
//
// It carries no IssueID: the request names a label, not a resource, and the
// server resolves the carriers.
func (c *Client) RenameLabel(ctx context.Context, body apigen.RenameLabelRequest) (*apigen.RenameLabelResponse, error) {
	// LargeApplyTimeout, always: bd serve runs both label writes in its
	// one-wide large-write slot under the extended budget on a detached
	// context, so a client that gave up at DefaultTimeout would report a
	// failure for a rename the server goes on to commit.
	r := Request{Op: OpRenameLabel, Method: http.MethodPost, Path: PathLabelsRename, Body: body, Actor: body.Actor, Timeout: LargeApplyTimeout}
	var out apigen.RenameLabelResponse
	if err := c.dispatch(ctx, r, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// PropagateLabel adds label to every child of parent_id. The parent is the
// one id the request names, so a 404 maps onto it.
func (c *Client) PropagateLabel(ctx context.Context, body apigen.PropagateLabelRequest) (*apigen.PropagateLabelResponse, error) {
	r := Request{
		Op: OpPropagateLabel, Method: http.MethodPost, Path: PathLabelsPropagate, Body: body,
		IssueID: body.ParentId, Actor: body.Actor, Timeout: LargeApplyTimeout,
	}
	var out apigen.PropagateLabelResponse
	if err := c.dispatch(ctx, r, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
