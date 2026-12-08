package httpclient

import (
	"context"
	"errors"
	"fmt"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// HandshakeResult is what `bd connect` learned from a handshake. Over v0 it
// is the context alone. Over bdp it also names the BDP version discovery
// reported and whether the service offers bd's v0 operations; a service that
// does not has no Context.
type HandshakeResult struct {
	Context      *apigen.ContextResponse
	BDPVersion   string
	V0NotOffered bool
}

// BDPHandshake is `bd connect --protocol bdp`'s handshake. BDP discovery
// (GET /) must answer, or it fails. Then, if the capabilities advertise
// `call` (or cannot be read), `call sys/packages/asbuilt/getContext` runs the usual api_version
// and project-pin checks. A service that does not advertise `call`, or
// answers that it has no sys/packages/asbuilt/getContext, still handshakes: the result has no
// Context and says V0NotOffered.
func BDPHandshake(ctx context.Context, target Target, opts DialOptions) (HandshakeResult, error) {
	var r HandshakeResult
	conn, err := Dial(target, opts)
	if err != nil {
		return r, err
	}
	sd, err := conn.Discover(ctx)
	if err != nil {
		return r, fmt.Errorf("BDP discovery: %w", err)
	}
	r.BDPVersion = sd.Version
	if callOK, capErr := conn.CallAdvertised(ctx); capErr == nil && !callOK {
		r.V0NotOffered = true
		return r, nil
	}
	snapshot, err := conn.ServerContext(ctx)
	if errors.Is(err, wire.ErrV0NotOffered) {
		r.V0NotOffered = true
		return r, nil
	}
	if err != nil {
		return r, err
	}
	r.Context = snapshot
	return r, nil
}

// DiscoverBDP reads target's BDP discovery document, dialing it as bdp
// whatever protocol target records. It is how a v0 connect that failed tells
// a BDP service apart from a url that is not a bd serve at all.
func DiscoverBDP(ctx context.Context, target Target, opts DialOptions) (*wire.ServiceDescriptor, error) {
	probe := target
	probe.Protocol = string(wire.ProtocolBDP)
	probe.ExpectProjectID = ""
	probe.V0NotOffered = false
	conn, err := Dial(probe, opts)
	if err != nil {
		return nil, err
	}
	return conn.Discover(ctx)
}
