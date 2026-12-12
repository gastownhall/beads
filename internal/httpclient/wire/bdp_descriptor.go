package wire

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

// Descriptor reads the service's signpost, GET / (core.lumen
// #ServiceDescriptor): the one read every BDP scope answers. It returns
// the descriptor as the service sent it. A non-2xx answer, or one that is
// not a JSON object, is an error.
func (c *Client) Descriptor(ctx context.Context) (json.RawMessage, error) {
	const op = "bdpDescriptor"
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("%s: the client speaks %s, not %s", op, c.Protocol(), ProtocolBDP)
	}
	var r Request
	r.Op, r.Method, r.Path = op, http.MethodGet, "/"
	u, err := c.resolve(r.Path, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	res, err := c.roundTrip(ctx, r, u, nil)
	if err != nil {
		return nil, c.relabel(err)
	}
	if res.status < 200 || res.status >= 300 {
		return nil, c.relabel(mapProblem(c.target(r), res.status, res.header, res.body, c.maxRetry))
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(res.body, &doc); err != nil {
		return nil, fmt.Errorf("%s: %s did not answer with a service descriptor: %w", op, c.base.Redacted(), err)
	}
	return json.RawMessage(res.body), nil
}
