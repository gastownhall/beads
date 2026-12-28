package wire

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

// OpPull is BDP `pull` (core.lumen#pull) on any source channel, read live.
const OpPull = "pull"

// Pull opens BDP `pull` on channel (a path id, such as sys/changes) with the
// sse transport: GET {base}/{channel}/-/pull, resuming after the cursor
// after when it is not "". Each event's data comes back as the service sent
// it; nothing is unwrapped. A refusal before the stream opens is the typed
// error mapProblem gives it (a *ProblemError carrying the status). It is
// meaningful only for a ProtocolBDP client.
func (c *Client) Pull(ctx context.Context, channel, after string) (*EventStream, error) {
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("%s: the client speaks %s, not %s", OpPull, c.Protocol(), ProtocolBDP)
	}
	id, err := ParsePathID(channel)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", OpPull, err)
	}
	var q url.Values
	if after != "" {
		q = url.Values{"after": {after}}
	}
	u, err := c.resolve(id+"/-/pull", q)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", OpPull, err)
	}
	hc := c.streamClient()
	stream, sentAuth, err := c.dialStreamAs(ctx, hc, u, OpPull, true)
	if err != nil && c.creds != nil {
		var prob *ProblemError
		if errors.As(err, &prob) && prob.Status == http.StatusUnauthorized {
			ctx, retry, rerr := c.refreshAfter401(ctx, prob.Challenge, sentAuth)
			if rerr != nil {
				return nil, &CredentialError{Err: fmt.Errorf("%s: refreshing the credential for the %s at %s: %w", OpPull, bdpServer, c.base.Redacted(), rerr)}
			}
			if retry {
				stream, _, err = c.dialStreamAs(ctx, hc, u, OpPull, true)
			}
		}
	}
	return stream, c.relabel(err)
}
