package httpclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// HandshakeResult is what `bd connect` learned from a handshake. Over v0 it
// is the context alone. Over bdp it also names the BDP version discovery
// reported and whether the service offers bd's v0 operations; a service that
// does not has no Context.
type HandshakeResult struct {
	Context      *apigen.ContextResponse
	BDPScope     string
	BDPVersion   string
	BDPRevision  string
	V0NotOffered bool
}

// BDPHandshake is `bd connect --protocol bdp`'s handshake. BDP discovery
// (GET /) must answer, or it fails. Then, if the capabilities advertise
// `call` (or cannot be read), `call sys/packages/asbuilt/getContext` runs the usual api_version
// and project-pin checks. A service that does not advertise `call`, or
// answers that it has no sys/packages/asbuilt/getContext, still handshakes: the result has no
// Context and says V0NotOffered.
func BDPHandshake(ctx context.Context, target Target, opts DialOptions) (HandshakeResult, error) {
	return bdpHandshake(ctx, target, opts, false)
}

// BDPLoginHandshake checks a candidate before publishing it. A public
// descriptor and an absent v0 adapter cannot override a failed read.
func BDPLoginHandshake(ctx context.Context, target Target, opts DialOptions) (HandshakeResult, error) {
	return bdpHandshake(ctx, target, opts, true)
}

func bdpHandshake(ctx context.Context, target Target, opts DialOptions, login bool) (HandshakeResult, error) {
	var r HandshakeResult
	conn, err := Dial(target, opts)
	if err != nil {
		return r, err
	}
	sd, err := conn.Discover(ctx)
	if err != nil {
		return r, fmt.Errorf("BDP discovery: %w", err)
	}
	r.BDPScope = sd.Scope
	r.BDPVersion, r.BDPRevision = sd.Version, sd.Revision
	if err := CheckBDPVersion(sd.Version); err != nil {
		return r, err
	}
	callOK, capErr := conn.CallAdvertised(ctx)
	if login && capErr != nil {
		var problem *wire.ProblemError
		if errors.Is(capErr, wire.ErrUnauthenticated) || (errors.As(capErr, &problem) &&
			(problem.Status == http.StatusUnauthorized || problem.Status == http.StatusForbidden)) {
			return r, wire.ErrUnauthenticated
		}
	}
	if capErr == nil && !callOK {
		r.V0NotOffered = true
		return r, nil
	}
	snapshot, err := conn.ServerContext(ctx)
	if errors.Is(err, wire.ErrV0NotOffered) {
		// A legacy service may confirm the credential through getContext
		// even if it lacks readable capabilities. Here neither succeeded.
		if login && capErr != nil {
			return r, capErr
		}
		r.V0NotOffered = true
		return r, nil
	}
	if err != nil {
		return r, err
	}
	r.Context = snapshot
	return r, nil
}

// CheckBDPVersion refuses a service whose BDP major.minor this bd does not
// speak. The patch, and any pre-release or build suffix, is never compared:
// a patch release is compatible within its minor (gastownhall/bdp#721).
func CheckBDPVersion(version string) error {
	minor, err := wire.BDPMinor(version)
	if err != nil {
		return fmt.Errorf("BDP discovery: %w", err)
	}
	if minor != wire.SpokenBDPMinor {
		return fmt.Errorf("the service speaks BDP %s; this bd speaks BDP %s.x (upgrade bd, or connect to a %s.x url the service lists)", version, wire.SpokenBDPMinor, wire.SpokenBDPMinor)
	}
	return nil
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
