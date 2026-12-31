// Written fresh for OSS beads S6 (no bd-enterprise source copied): closes
// the S6 review's MED-4 finding. BearerProvider.warnInsecure (credential.go)
// only ever WARNED that a bearer was bound for a non-loopback http:// target;
// `bd connect` (connect.go) separately REFUSES that combination, but only at
// connect time, and only for the ambient ladder it dials with there. Every
// ordinary open after that — Open, OpenReadOnly (the registered dialer) and
// OpenWith (the per-open seam backend/http's embedder door uses) — had no
// refusal at all: a sidecar or an embedder-supplied Target pinned at a
// non-loopback http:// host, however that happened, would have every later
// `bd` command send its bearer in the clear with nothing stopping it.
package httpclient

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// AllowInsecureCredentialEnv opts a process into sending a credential over
// plain http to a non-loopback bd serve, on the ambient ladder's dials only.
// "1" or "true" grants it for every target; "0" or "false" grants nothing; a
// host[:port] value grants it for the targets that pattern names (CAFileEnv's
// host matching: no port is the host on any port). Anything else grants
// nothing.
//
// It is the CLI's only persistent plaintext grant. `bd connect
// --allow-plaintext` covers connect's own handshake and records nothing: the
// sidecar it writes lives in the workspace, where a repository can ship one,
// so it cannot carry a grant (Target.AllowInsecureCredential).
//
// It exists because the ambient ladder's callers — every bd command but
// connect, through Open/OpenReadOnly, and an OpenWith with no credential —
// have no flag of their own to thread an opt-in through, unlike
// `bd connect --allow-plaintext`. Setting it is a deliberate, informed
// decision (the same one --allow-plaintext makes for connect itself): the
// operator trusts the network path, typically a reverse proxy terminating TLS
// in front of bd serve.
//
// The explicit-credential door (DialWithCredential, which OpenWith with a
// ProvidedCredential and backend/http's Options.Credential ride) never reads
// it: a process-wide grant would be one tenant's decision applied to every
// tenant's credential. That door's only plaintext grant is
// Target.AllowInsecureCredential (or DialOptions.AllowInsecureCredential), and
// its refusal names that grant instead of this one.
//
// #nosec G101 -- the NAME of an environment variable, not a credential.
const AllowInsecureCredentialEnv = "BEADS_HTTP_ALLOW_INSECURE"

func allowInsecureCredentialFromEnv(target Target) bool {
	v := strings.TrimSpace(getenv(AllowInsecureCredentialEnv))
	if v == "1" || strings.EqualFold(v, "true") {
		return true
	}
	if v == "0" || strings.EqualFold(v, "false") {
		return false
	}
	if v == "" || strings.ContainsAny(v, "=, \t") {
		return false
	}
	if _, _, err := splitCAHostPort(v, ""); err != nil {
		return false
	}
	matches, err := caHostMatches(v, target)
	return err == nil && matches
}

// guardInsecureCredential wraps creds so that, once bound for a plain-http,
// non-loopback target, it refuses to let ANY credential header it adds reach
// the wire — unless allowed, which is true when EITHER opts.AllowInsecureCredential
// (DialOptions, which connect.go's own Handshake probe sets from
// --allow-plaintext before any sidecar exists) OR target.AllowInsecureCredential
// (an embedder's in-code grant; never read from the sidecar — see
// Target.AllowInsecureCredential's own doc) is true, or — only when
// consultEnv is true — BEADS_HTTP_ALLOW_INSECURE grants this target. consultEnv is false on the explicit-credential
// door (DialWithCredential): an open that was handed its own credential takes
// no plaintext grant from the process environment, so one tenant's grant is
// never another's, and its refusal offers only the grants that door honors.
//
// It wraps the resolved wire.CredentialProvider itself, never switching on
// its concrete type, so the refusal is uniform across the ambient
// BearerProvider ladder (Dial, Open, OpenReadOnly) AND an embedder-supplied
// ProvidedCredential (backends.OpenOptions.Credential, OpenWith's seam) — any
// implementation at all, including third-party ones this package has never
// heard of.
//
// A nil creds (the tip server's loopback-trust posture: no Authorization
// header is ever sent for an unauthenticated open) passes through untouched —
// there is nothing to guard, and refusing an unauthenticated plaintext dial
// would be a different, broader policy than the one this finding asks for
// ("refuse SENDING CREDENTIALS over http:// to non-loopback").
func guardInsecureCredential(target Target, creds CredentialProvider, allowed, consultEnv bool) CredentialProvider {
	if creds == nil {
		return nil
	}
	base := target.BaseURL
	if base == nil || base.Scheme != "http" || IsStrictLoopbackHost(base.Hostname()) {
		return creds
	}
	if allowed || (consultEnv && allowInsecureCredentialFromEnv(target)) {
		return creds
	}
	return &insecureCredentialGuard{
		inner:          creds,
		endpoint:       base.Redacted(),
		consultEnv:     consultEnv,
		legacySidecar:  target.legacyAllowPlaintext,
		unspecifiedFix: UnspecifiedHostAdvice(base.Hostname()),
	}
}

// insecureCredentialGuard is guardInsecureCredential's refusal. It lets the
// inner provider run first (so a provider that attaches nothing — an
// unconfigured ambient ladder — is never refused) and only turns the request
// into an error when Authorize actually added a header: the diff is taken on
// the header count rather than on any named header, deliberately, since
// CredentialProvider's own doc names more than one scheme ("Authorization:
// Bearer, DPoP, ...") and a third-party provider may add a header this
// package has never heard of either.
type insecureCredentialGuard struct {
	inner    CredentialProvider
	endpoint string
	// consultEnv is guardInsecureCredential's own. When false (the
	// explicit-credential door), AllowInsecureCredentialEnv grants nothing,
	// so the refusal must not send the caller after it.
	consultEnv bool
	// legacySidecar: the workspace's http_target.json carries the
	// "allow_plaintext" an older bd wrote, which no longer grants anything.
	legacySidecar bool
	// unspecifiedFix is UnspecifiedHostAdvice for a 0.0.0.0 / [::] target:
	// the refusal then points at loopback, never at a plaintext grant.
	unspecifiedFix string
}

// legacyAllowPlaintextNote explains an ignored sidecar "allow_plaintext".
const legacyAllowPlaintextNote = "; this workspace's http_target.json says \"allow_plaintext\", which bd no longer honors: the file lives in the workspace, where a repository can ship one, so it cannot waive this check"

func (g *insecureCredentialGuard) Authorize(ctx context.Context, req *http.Request) error {
	// A provider that would mint its credential first (a client_credentials
	// section sends the client secret to a token endpoint) is refused before
	// it mints: the token could never be sent here anyway.
	if m, ok := g.inner.(interface{ mintsCredential() bool }); ok && m.mintsCredential() {
		return g.refusal(req)
	}
	before := len(req.Header)
	if err := g.inner.Authorize(ctx, req); err != nil {
		return err
	}
	if len(req.Header) > before {
		return g.refusal(req)
	}
	return nil
}

// refusal is the error for a credential bound for a plain-http,
// non-loopback target.
func (g *insecureCredentialGuard) refusal(req *http.Request) error {
	note := ""
	if g.legacySidecar {
		note = legacyAllowPlaintextNote
	}
	if g.unspecifiedFix != "" {
		return fmt.Errorf("refusing to send a credential to %s over plain http: %s%s", g.endpoint, g.unspecifiedFix, note)
	}
	if !g.consultEnv {
		return fmt.Errorf(
			"refusing to send a credential to %s over plain http: %s is not loopback, and the credential would cross the network unencrypted; use https://, or set Target.AllowInsecureCredential in code to accept the risk knowingly for this server (a workspace's http_target.json cannot carry it); an explicitly supplied credential takes no plaintext grant from the environment%s",
			g.endpoint, req.URL.Hostname(), note)
	}
	return fmt.Errorf(
		"refusing to send a credential to %s over plain http: %s is not loopback, and the credential would cross the network unencrypted; use https://, or, to accept the risk knowingly, set %s=%s (this server only) or %s=1 in your shell environment — a setting in the workspace's %s cannot grant it%s",
		g.endpoint, req.URL.Hostname(), AllowInsecureCredentialEnv, req.URL.Host, AllowInsecureCredentialEnv, TargetFileName, note)
}

// Refresh delegates unchanged: a refused request never reaches a 401, so this
// guard has nothing of its own to add here.
func (g *insecureCredentialGuard) Refresh(ctx context.Context) (bool, error) {
	return g.inner.Refresh(ctx)
}

// RefreshChallenge forwards the 401 details to an inner provider that takes
// them (wire.ChallengeRefresher), else delegates to its Refresh, so wrapping a
// provider never hides the refused credential from it.
func (g *insecureCredentialGuard) RefreshChallenge(ctx context.Context, info wire.RefreshInfo) (bool, error) {
	if cr, ok := g.inner.(wire.ChallengeRefresher); ok {
		return cr.RefreshChallenge(ctx, info)
	}
	return g.inner.Refresh(ctx)
}

// UnauthenticatedHint forwards the inner provider's hint, if it gives one, so
// wrapping the default ladder keeps its hint and wrapping anything else adds
// none.
func (g *insecureCredentialGuard) UnauthenticatedHint() string {
	if h, ok := g.inner.(interface{ UnauthenticatedHint() string }); ok {
		return h.UnauthenticatedHint()
	}
	return ""
}

// Source forwards the inner provider's provenance report, structurally
// satisfying wire's unexported credentialSourceReporter without importing it,
// so a 401 after an ALLOWED insecure dial still names the right ladder rung.
func (g *insecureCredentialGuard) Source() string {
	if r, ok := g.inner.(interface{ Source() string }); ok {
		return r.Source()
	}
	return ""
}

func (g *insecureCredentialGuard) UsesCredentialHelper() bool {
	inner, ok := g.inner.(interface{ UsesCredentialHelper() bool })
	return ok && inner.UsesCredentialHelper()
}

func (g *insecureCredentialGuard) RefreshForRetry(ctx context.Context, info wire.RefreshInfo) (context.Context, bool, error) {
	if inner, ok := g.inner.(wire.RetryRefresher); ok {
		return inner.RefreshForRetry(ctx, info)
	}
	retry, err := g.RefreshChallenge(ctx, info)
	return ctx, retry, err
}

func (g *insecureCredentialGuard) Rejected(ctx context.Context, header string) {
	if observer, ok := g.inner.(wire.RejectionObserver); ok {
		observer.Rejected(ctx, header)
	}
}
