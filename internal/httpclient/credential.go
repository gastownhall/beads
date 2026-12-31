// Contributed by gascity from bd-enterprise (internal/enterprise/httpstore/credential.go@49d1df2f6)
// to OSS beads under the MIT license.
package httpclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"golang.org/x/net/idna"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/creds"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// CredentialProvider authorizes outbound requests to a bd serve.
//
// It is the wire package's interface, aliased here because design D5 places it
// on this package: any embedder-supplied auth scheme (token sources, mutual
// TLS helpers, gateway auto-detection) implements it against this name. One
// type, two spellings.
type CredentialProvider = wire.CredentialProvider

const (
	// TokenEnv carries the bearer token itself, the highest rung, scoped to one
	// server: "host[:port]=token" (see scopedEnvValue).
	// #nosec G101 -- the NAME of an environment variable, not a credential.
	TokenEnv = "BEADS_HTTP_TOKEN"
	// TokenCommandEnv names a helper that prints a token, either bare or in the
	// kubectl ExecCredential envelope {"token","expirationTimestamp"}, scoped the
	// same way: "host[:port]=command".
	// #nosec G101 -- the NAME of an environment variable, not a credential.
	TokenCommandEnv = "BEADS_HTTP_TOKEN_COMMAND"
)

// getenv is this package's own reader for the variables that choose or grant
// a credential: the env rungs of the bearer ladder (TokenEnv, TokenCommandEnv),
// the CA rung (CAFileEnv) and the plaintext opt-in (AllowInsecureCredentialEnv)
// all go through it. It is a variable only so a test can prove the
// explicit-credential door (DialWithCredential, OpenWith with a
// ProvidedCredential) never calls it; production never reassigns it.
//
// It is not every environment read a dial can make. The ladder's
// credentials-file rung reads BEADS_CREDENTIALS_FILE inside configfile, and
// the explicit door never builds that rung. The transports this package
// builds read the proxy variables (HTTP_PROXY, HTTPS_PROXY, NO_PROXY; see
// baselineTransport and caAwareProxy), and on !unix a configured CA file
// reads BEADS_ALLOW_INSECURE_CA_FILE_PERMISSIONS (checkCAFilePermissions),
// directly and on every door. Neither chooses a credential or grants
// plaintext.
var getenv = os.Getenv

// BearerProvider is the default credential ladder for the http backend
// (design D5): BEADS_HTTP_TOKEN, then BEADS_HTTP_TOKEN_COMMAND, then the
// credentials file's [host:port] section, then no credential at all — which is
// the tip OSS server's loopback-trust posture and a legitimate answer, not a
// failure.
//
// Every rung is scoped to the server it authorizes against: the credentials
// file by its section key, the two env rungs by the host pattern their value
// carries. The server comes from the workspace's http_target.json, which a
// cloned repo can supply, so an unscoped rung would hand an operator's token to
// whatever server that file names.
//
// The ladder fails closed. A rung the operator configured that then errors
// aborts the request; it never falls through to a lower rung, because the
// difference between a broken token command and an unauthenticated request is
// exactly what nobody notices.
//
// The resolved token is held in memory and is never logged: the only place it
// appears is the Authorization header. A static token (the env rung, the
// credentials file, a token command that reports no expiry) is held for the
// life of the provider. A token with a reported lifetime (a token command's
// expirationTimestamp or expires_in) is resolved again once it is within
// creds.ExpirySkew of expiring, so a long-running command — a thousand-id batch
// read, a watch — does not present a token it already knows is stale. Those
// proactive re-resolves are at least minReresolveInterval apart, and one that
// fails while the held token has not yet expired keeps the held token; a 401
// (Refresh) is never throttled.
type BearerProvider struct {
	external     ExternalBearer
	namedMachine *ccKey
	personal     func() (string, error)
	// base is the server this provider authorizes against; the env rungs match
	// their host pattern against it. endpoint renders it for the posture warning
	// only. host/port key the credentials-file rung.
	base     *url.URL
	endpoint string
	host     string
	port     int
	// insecure records a bearer bound for a non-loopback host over plain http.
	insecure bool
	warnOnce sync.Once
	warnTo   io.Writer

	mu       sync.Mutex
	resolved bool
	token    string
	// expiry is when token stops being usable, as its rung reported it; zero for
	// a static token. For a credentials-file method it is the end of the
	// token's reuse window (dueForReresolve).
	expiry time.Time
	// resolvedAt is when the ladder was last walked (successfully, or by a
	// proactive re-resolve that failed); the next proactive re-resolve waits
	// minReresolveInterval after it. now is the clock, time.Now outside tests.
	resolvedAt time.Time
	now        func() time.Time
	// source is the provenance slug of the rung that yielded token — the env var
	// name, the token-command env var, or credentialsFileSourceName — so a 401 can
	// name which credential the server refused (design D7). Never the token.
	source string
}

// NewBearerProvider builds the default provider for base.
func NewBearerProvider(base *url.URL) *BearerProvider {
	p := &BearerProvider{warnTo: os.Stderr, now: time.Now}
	if base == nil {
		return p
	}
	p.base = base
	if externalBearerFor != nil {
		p.external = externalBearerFor(base)
	}
	if p.external == nil && personalBearerFor != nil {
		p.personal = personalBearerFor(base)
	}
	p.endpoint = withoutUserinfo(base).String()
	p.host = base.Hostname()
	p.port = endpointPort(base)
	p.insecure = base.Scheme == "http" && !IsStrictLoopbackHost(p.host)
	return p
}

// endpointPort is the credentials-file section key's port half. The file is
// keyed [host:port] with a literal number, so a URL that leans on its scheme's
// default port needs that default spelled out or it could never have an entry.
func endpointPort(base *url.URL) int {
	if raw := base.Port(); raw != "" {
		if port, err := strconv.Atoi(raw); err == nil {
			return port
		}
		return 0
	}
	if base.Scheme == "https" {
		return 443
	}
	return 80
}

// Authorize sets the bearer header when a credential is configured. No
// credential configured is not an error: it is how this client talks to the
// unauthenticated loopback server upstream ships.
func (p *BearerProvider) Authorize(ctx context.Context, req *http.Request) error {
	if (p.personal != nil || p.external != nil) && !withinBearerScope(p.base, req.URL) {
		return fmt.Errorf("refusing to send a saved login outside its base URL")
	}
	if p.external != nil {
		if retry, ok := ctx.Value(retryKey{p}).(func() string); ok {
			req.Header.Set("Authorization", "Bearer "+retry())
			return nil
		}
		token, err := p.resolveExternal(ctx, wire.RefreshInfo{})
		if err != nil {
			return err
		}
		if token == "" {
			return fmt.Errorf("empty provider response")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	}
	if p.personal != nil {
		token, err := p.personal()
		if err != nil {
			return err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		return nil
	}
	token, method, err := p.current(ctx)
	if err != nil {
		return err
	}
	if token == "" {
		return nil
	}
	if method && !p.sameOrigin(req.URL) {
		// A credential a method minted goes only to its section's origin (R6).
		return fmt.Errorf("the access token from %s is for %s only; refusing to send it to another origin", p.Source(), p.endpoint)
	}
	p.warnInsecure()
	req.Header.Set("Authorization", "Bearer "+token)
	return nil
}

// Refresh re-walks the ladder after a 401 and reports whether the request is
// worth re-issuing.
//
// This is the client half of the server's rotation contract: the server re-reads
// its token file on a ~1s gate, so rotation is write {new,old}, roll the
// clients, drop old — and a client that rolled mid-flight 401s once. Re-walking
// the ladder is what "rolled" means on this side, since every rung is re-read.
//
// A token command's cached result is dropped first when it is the token just
// refused: the command cache trusts the helper's reported expiry, and a server
// that refused the token before then (a revoked key, an over-reported lifetime,
// a clock that disagrees) would otherwise get the identical token back here,
// and the one retry would be skipped.
//
// A credential that did not change is not retried. Sending the same token that
// was just refused would turn a clear 401 into a second one, and the one retry
// the wire client allows is spent for nothing.
func (p *BearerProvider) Refresh(ctx context.Context) (bool, error) {
	if p.external != nil || p.personal != nil {
		return false, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.resolved && p.source == TokenCommandEnv {
		commandTokenSource{Var: TokenCommandEnv, Base: p.base}.InvalidateIf(p.token)
	}
	// A refresh walk: a method learns it runs after a 401 (Refresh), though
	// not which token was refused.
	cred, err := p.resolveLadder(ctx, refreshLadder(p.base, wire.RefreshInfo{}))
	if err != nil {
		return false, err
	}
	fresh := cred.Value
	changed := !p.resolved || fresh != p.token
	p.keep(cred)
	// A ladder that now resolves to nothing has nothing to retry with either:
	// an unauthenticated retry against a server that just answered 401 is a
	// round trip whose answer is already known.
	return changed && fresh != "", nil
}

// RefreshChallenge is Refresh told which credential the server refused
// (wire.ChallengeRefresher, preferred by the wire client over Refresh).
//
// When the refused value is a bearer, the token command's cache entry is
// dropped only if it still holds that token (commandTokenSource.InvalidateIf),
// then the ladder is re-walked. The refused value comes from the wire because
// once one request of a burst has refreshed, p.token is already the new token:
// dropping p.token, as plain Refresh does, would re-run the command for every
// 401 in the burst. For the same reason the retry decision compares the fresh
// token with the refused one, so every request of the burst retries once with
// the token the first one minted. A re-walk that fails drops the held token
// if it is the refused one, so the next request walks the ladder again rather
// than resending what the server refused; a held token the server did not
// refuse is kept.
//
// "Once per refused token" holds when the command prints a new token. One
// that prints the refused token again, or fails, is run again by each further
// 401 of the burst, one at a time, as in 1.4.2.
func (p *BearerProvider) RefreshChallenge(ctx context.Context, info wire.RefreshInfo) (bool, error) {
	if p.personal != nil {
		return false, nil
	}
	if p.external != nil {
		_, retry, err := p.RefreshForRetry(ctx, info)
		return retry, err
	}
	refused, ok := strings.CutPrefix(info.Refused, "Bearer ")
	if !ok || refused == "" {
		// Nothing was sent, or not a bearer this provider would have set:
		// there is no cached token to compare, so this is plain Refresh.
		return p.Refresh(ctx)
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	// Every rung that caches what it resolves drops the refused token, if it
	// still holds it: the command rung, and a credentials-file method that
	// caches (SectionInvalidator). The server's challenge goes down to a
	// credentials-file method, which may act on it (a scope, a resource).
	ladder := refreshLadder(p.base, info)
	for _, s := range ladder {
		switch inv := s.(type) {
		case contextInvalidator:
			inv.InvalidateIfContext(ctx, refused)
		case creds.Invalidator:
			inv.InvalidateIf(refused)
		}
	}

	cred, err := p.resolveLadder(ctx, ladder)
	if err != nil {
		// The refused token is not sent again. A held token the server did
		// not refuse (a late 401 for an older one, after another request
		// already re-minted) stays, as #8910's proactive refresh keeps one.
		if p.token == refused {
			p.token, p.source, p.expiry, p.resolved = "", "", time.Time{}, false
		}
		return false, err
	}
	p.keep(cred)
	return cred.Value != "" && cred.Value != refused, nil
}

// minReresolveInterval is the least time between two proactive re-resolves of a
// token near its expiry. A helper that keeps answering with a token already
// inside creds.ExpirySkew (one that hands back its own cached token until it
// lapses, an expiry in the past, a client clock running fast) would otherwise
// be run on every request.
const minReresolveInterval = 5 * time.Second

// current returns the token to send and whether a credentials-file method
// supplied it, which scopes it to the section's origin.
//
// A held token is resolved again before it is sent when it is due
// (dueForReresolve). A proactive re-resolve of a rung's token that fails
// while that token has not expired keeps it: the server may well still accept
// it, and failing the request would turn a helper's brief hiccup into an
// outage. A method's failure is returned: its reuse window has already ended.
func (p *BearerProvider) current(ctx context.Context) (token string, method bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.clock()
	if p.resolved && !p.dueForReresolve(now) {
		return p.token, isMethodSource(p.source), nil
	}
	cred, err := p.resolve(ctx)
	if err != nil {
		if p.resolved && !isMethodSource(p.source) && now.Before(p.expiry) {
			p.resolvedAt = now
			return p.token, false, nil
		}
		return "", false, err
	}
	p.keep(cred)
	return p.token, isMethodSource(p.source), nil
}

// dueForReresolve reports whether the held credential is resolved again
// before it is sent. The caller holds mu.
//
//   - A credentials-file method's credential is due at the end of its reuse
//     window, its Expiry, which already carries the method's own margin
//     (client_credentials reuses a token until its expiry minus that margin).
//   - Any other rung's token is due from creds.ExpirySkew before the expiry it
//     reported (a token command's expirationTimestamp or expires_in), at most
//     once every minReresolveInterval, so a helper that keeps answering with
//     a near-expired token is not run on every request. A static token
//     (no reported expiry) is never due.
//
// A method's window is judged by ccNow, the clock its store judges it by,
// and every other rung by p.clock; the two are one clock in production, but
// a test moves a method's with fakeCCClock and a rung's with fakeClock.
func (p *BearerProvider) dueForReresolve(now time.Time) bool {
	if isMethodSource(p.source) {
		return !p.expiry.IsZero() && !ccNow().Before(p.expiry)
	}
	if !(creds.Credential{Expiry: p.expiry}).NeedsRefresh(now) {
		return false
	}
	return now.Sub(p.resolvedAt) >= minReresolveInterval
}

// keep makes cred the current credential, with the expiry its rung reported
// (for a method, the end of its reuse window). The caller holds mu.
func (p *BearerProvider) keep(cred creds.Credential) {
	p.token, p.source, p.expiry, p.resolved = cred.Value, cred.Source, cred.Expiry, true
	p.resolvedAt = p.clock()
}

// mintsCredential reports whether this provider's credential for base would
// come from a credentials-file method (which may send a secret somewhere to
// mint it, as client_credentials does) rather than be read from a rung: the
// plaintext guard refuses such a provider before it runs the method. It
// never runs one. An env rung that names base, or one that fails to parse,
// answers false and is left to the normal path.
func (p *BearerProvider) mintsCredential() bool {
	if p.personal != nil || p.external != nil {
		return p.external != nil
	}
	p.mu.Lock()
	resolved, source := p.resolved, p.source
	p.mu.Unlock()
	if resolved {
		return isMethodSource(source)
	}
	if p.base == nil || p.host == "" || p.port <= 0 {
		return false
	}
	for _, rung := range []struct{ name, what string }{{TokenEnv, "token"}, {TokenCommandEnv, "command"}} {
		if _, ok, err := scopedEnvValue(rung.name, rung.what, p.base); ok || err != nil {
			return false
		}
	}
	sec, err := configfile.ReadCredentialsSection(p.host, p.port)
	if err != nil || sec == nil {
		return false
	}
	return planSection(sec, "").impl != nil
}

// sameOrigin reports whether u is p.base's origin: the scheme, and the host
// and port as the credentials file matches them (IDNA, lower case, default
// ports).
func (p *BearerProvider) sameOrigin(u *url.URL) bool {
	if p.base == nil || u == nil || !strings.EqualFold(u.Scheme, p.base.Scheme) {
		return false
	}
	wantHost, wantPort, err := splitCAHostPort(p.base.Host, p.base.Scheme)
	if err != nil {
		return false
	}
	host, port, err := splitCAHostPort(u.Host, strings.ToLower(u.Scheme))
	if err != nil {
		return false
	}
	return host != "" && host == wantHost && port == wantPort
}

// clock is p.now, or time.Now for a provider built without NewBearerProvider.
func (p *BearerProvider) clock() time.Time {
	if p.now == nil {
		return time.Now()
	}
	return p.now()
}

// UnauthenticatedHint is the next step a final 401 suggests for a credential
// from this ladder: which of its settings to check. The wire client shows it
// only for a provider that gives one.
func (p *BearerProvider) UnauthenticatedHint() string { return wire.UnauthenticatedHint }

// Source names the ladder rung the current credential came from, in the terms an
// operator configured it (design D7): the env var, the token-command env var, or
// the credentials file keyed by [host:port]. It is what lets a refused-credential
// 401 say WHICH source to rotate or fix. It never returns the credential itself,
// and returns "" both before a token has been resolved and when the ladder
// yielded none — the no-auth posture, where there is no source to name.
func (p *BearerProvider) Source() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch p.source {
	case "":
		return ""
	case credentialsFileSourceName:
		// The rung reads the first of these sections that has a password
		// key. An IPv6 host's section has two spellings, so both are named,
		// in that order; any other host's has one.
		return "the credentials file [" + strings.Join(configfile.CredentialsSectionKeys(p.host, p.port), "] or [") + "]"
	default:
		if method, ok := strings.CutPrefix(p.source, methodSourcePrefix); ok {
			return "the credentials file [" + strings.Join(configfile.CredentialsSectionKeys(p.host, p.port), "] or [") + "] (method " + method + ")"
		}
		// The env and token-command rungs carry their env var name as the slug,
		// which is exactly the source to name.
		return p.source
	}
}

// resolve walks the ladder. The caller holds mu, so a burst of concurrent
// requests runs the token command once rather than once each. It returns the
// resolved credential: its value, the provenance slug of the rung that
// yielded it and the expiry that rung reported (all empty when the ladder is
// unconfigured; a zero expiry for a static token).
func (p *BearerProvider) resolve(ctx context.Context) (creds.Credential, error) {
	return p.resolveLadder(ctx, defaultLadder(p.base))
}

// resolveLadder is resolve over an already-built ladder.
func (p *BearerProvider) resolveLadder(ctx context.Context, ladder []creds.Source) (creds.Credential, error) {
	cred, ok, err := creds.ResolveLadder(ctx, ladder...)
	if err != nil {
		return creds.Credential{}, err
	}
	if !ok {
		return creds.Credential{}, nil
	}
	return cred, nil
}

// defaultLadder is the bearer ladder for base, highest rung first:
// BEADS_HTTP_TOKEN, then BEADS_HTTP_TOKEN_COMMAND, then the credentials file's
// [host:port] section. Each rung is scoped to base. New credentials-file
// methods live inside the file rung (selected by the section's method key),
// never as extra rungs, so the order an operator relies on never moves.
func defaultLadder(base *url.URL) []creds.Source {
	return ladderFor(base, nil)
}

// refreshLadder is the ladder walked after a 401: the credentials-file
// rung's method is told it runs for a refresh, the server's challenge, and
// the SHA-256 of the bearer the server refused (never the token itself).
func refreshLadder(base *url.URL, info wire.RefreshInfo) []creds.Source {
	ladder := ladderFor(base, info.Challenge)
	for i, s := range ladder {
		if f, ok := s.(credentialsFileTokenSource); ok {
			f.Refresh = true
			if refused, ok := strings.CutPrefix(info.Refused, "Bearer "); ok && refused != "" {
				sum := sha256.Sum256([]byte(refused))
				f.RefusedSHA256 = hex.EncodeToString(sum[:])
			}
			ladder[i] = f
		}
	}
	return ladder
}

// ladderFor is defaultLadder with the server's challenge, after a 401, for
// the credentials-file rung's method.
func ladderFor(base *url.URL, challenge *wire.Challenge) []creds.Source {
	return []creds.Source{
		envTokenSource{Var: TokenEnv, Base: base},
		commandTokenSource{Var: TokenCommandEnv, Base: base},
		newCredentialsFileTokenSource(base, challenge),
	}
}

// warnInsecure fires once per provider, and only when a token is actually
// configured and about to be offered to Authorize's caller. bd serve has no
// TLS of its own, so a bearer bound anywhere but loopback crosses the network
// in the clear if it is sent at all; that is an operator decision to make
// knowingly, in front of a reverse proxy that terminates TLS.
//
// This fires BEFORE guardInsecureCredential (insecure_credential_guard.go)
// gets a chance to refuse the request outright on an unallowed target
// (bee-ghosttrack CHANGES_REQUESTED on #7288, should-fix 2's warning-text
// half): the two layers do not coordinate, so the wording here must stay
// true on EITHER outcome rather than asserting the token is being sent — a
// claim that used to read as misleading immediately above a refusal error
// saying the opposite.
func (p *BearerProvider) warnInsecure() {
	if !p.insecure {
		return
	}
	p.warnOnce.Do(func() {
		if advice := UnspecifiedHostAdvice(p.host); advice != "" {
			fmt.Fprintf(p.warnTo, "Warning: a bearer token is configured for %s, which is plain http; %s.\n", p.endpoint, advice)
			return
		}
		fmt.Fprintf(p.warnTo, "Warning: a bearer token is configured for %s, which is plain http and not loopback; the token would cross the network in the clear unless refused. Put bd serve behind TLS, bind it to loopback, or accept the risk knowingly with BEADS_HTTP_ALLOW_INSECURE=<host[:port]> (or =1) in your shell environment.\n", p.endpoint)
	})
}

// envTokenSource is the token-in-the-environment rung. The value is read at
// resolution time rather than at construction, so Refresh sees a token the
// process was handed after this provider was built.
type envTokenSource struct {
	Var  string
	Base *url.URL
}

func (s envTokenSource) Name() string { return s.Var }

func (s envTokenSource) Resolve(context.Context) (creds.Credential, bool, error) {
	value, ok, err := scopedEnvValue(s.Var, "token", s.Base)
	if err != nil || !ok {
		return creds.Credential{}, false, err
	}
	return creds.Credential{Value: value, Kind: creds.KindIdentity, Source: s.Var}, true, nil
}

// commandTokenSource runs an operator-named helper and reads a token from its
// stdout — the credential-process idiom bd already uses for database passwords.
// A helper scoped to another server is not run at all.
//
// The helper owns its own error text: internal/creds folds the helper's stderr
// into the failure, exactly as it does on the postgres ladder, so a helper must
// keep secrets off stderr the way `bd __gw-credential` does with its canned
// messages.
type commandTokenSource struct {
	Var  string
	Base *url.URL
}

func (s commandTokenSource) Name() string { return s.Var }

func (s commandTokenSource) Resolve(ctx context.Context) (creds.Credential, bool, error) {
	command, ok, err := scopedEnvValue(s.Var, "command", s.Base)
	if err != nil || !ok {
		return creds.Credential{}, false, err
	}
	cred, configured, err := creds.CommandSource{Command: command, Kind: creds.KindIdentity, Label: s.Var}.Resolve(ctx)
	if err != nil {
		return cred, configured, err
	}
	// A DPoP-bound token is useless as a bearer and bd cannot sign the proofs
	// it needs, so it is refused here, on the HTTP rung only. The shared
	// parser stays type-blind, so the Dolt credential command is unaffected.
	// Bearer in any case, N_A and an absent type are accepted.
	// The type is compared trimmed; one with anything but printable ASCII (a
	// control character, a zero-width or other format character, a letter
	// outside ASCII) is refused outright, so no spelling of "DPoP" can slip
	// past the comparison.
	tokenType := strings.TrimSpace(cred.TokenType)
	if strings.ContainsFunc(tokenType, func(r rune) bool { return r < 0x20 || r > 0x7e }) {
		return creds.Credential{}, true, errors.New("this credential command returned a token_type that is not printable ASCII")
	}
	if strings.EqualFold(tokenType, "dpop") {
		return creds.Credential{}, true, errors.New("this credential command returned a DPoP-bound token; bd cannot sign DPoP requests")
	}
	return cred, configured, nil
}

// InvalidateIf drops refused from the token command's cache if the cache still
// holds it, so the next Resolve runs the helper (creds.Invalidator). A variable
// that no longer names this server, or no longer parses, has nothing cached
// under it to drop.
func (s commandTokenSource) InvalidateIf(refused string) {
	command, ok, err := scopedEnvValue(s.Var, "command", s.Base)
	if err != nil || !ok {
		return
	}
	creds.CommandSource{Command: command}.InvalidateIf(refused)
}

// scopedEnvValue reads one of the env rungs, which take CAFileEnv's host-scoped
// syntax, "host[:port]=value", and match it with the same caHostMatches: a
// pattern with no port names the host on any port, one with a port names that
// host:port alone. It returns the value only when the pattern names base. An
// unset variable is not configured; so is a well-formed one scoped to another
// server, which falls through to the next rung exactly as CAFileEnv falls
// through to the sidecar. A malformed value — the bare form included — is an
// error, so the ladder fails closed on it rather than falling through. A bare
// token that contains "=" can still parse as a pattern naming no real server;
// that fails safe, since the token then goes nowhere.
func scopedEnvValue(name, what string, base *url.URL) (string, bool, error) {
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return "", false, nil
	}
	pattern, value, err := parseScopedEnv(raw, what)
	if err != nil {
		return "", false, err
	}
	matches, err := caHostMatches(pattern, Target{BaseURL: base})
	if err != nil {
		// The pattern parsed above, so what failed is the target's own host,
		// which carries no secret.
		return "", false, err
	}
	if !matches {
		return "", false, nil
	}
	return value, true, nil
}

// parseScopedEnv splits a host-scoped env value on its FIRST "=": a host
// pattern never contains one, and a token (base64 padding) or a command (a
// --flag=value) may. Nothing from raw is echoed into an error. The value is a
// credential, and a bare token that happens to contain "=" would put part of
// itself in the pattern half.
func parseScopedEnv(raw, what string) (hostPattern, value string, err error) {
	want := fmt.Sprintf("want host[:port]=%s, e.g. serve.example.com=<%s> or serve.example.com:8443=<%s> (the value is not echoed)", what, what, what)
	eq := strings.Index(raw, "=")
	if eq < 0 {
		return "", "", fmt.Errorf("an unscoped %s would be used for whatever server the workspace's %s names; %s", what, TargetFileName, want)
	}
	hostPattern = strings.TrimSpace(raw[:eq])
	value = strings.TrimSpace(raw[eq+1:])
	if hostPattern == "" || value == "" {
		return "", "", fmt.Errorf("nothing on one side of the first \"=\"; %s", want)
	}
	if strings.HasSuffix(hostPattern, ":") {
		return "", "", fmt.Errorf("the host pattern ends with \":\" and no port; %s", want)
	}
	if _, _, splitErr := splitCAHostPort(hostPattern, ""); splitErr != nil {
		return "", "", fmt.Errorf("the text before the first \"=\" is not a host[:port]; %s", want)
	}
	return hostPattern, value, nil
}

// credentialsFileTokenSource reads the bearer from the shared credentials file's
// [host:port] section, under the same `password` key every other endpoint uses
// there. It is the lowest configured rung and, like the postgres ladder's copy,
// opportunistic: a missing file or a section without an entry is
// indistinguishable from "not configured here" and falls through rather than
// failing the walk. Fail-closed is for rungs an operator named explicitly.
type credentialsFileTokenSource struct {
	Host string
	Port int
	// Base is the server, without userinfo (SectionRequest.Resource), and
	// Challenge its parsed challenge after a 401, for a method.
	Base      *url.URL
	Challenge *wire.Challenge
	// Refresh and RefusedSHA256 are SectionRequest's: set on the walk after
	// a 401 (refreshLadder).
	Refresh       bool
	RefusedSHA256 string
}

func newCredentialsFileTokenSource(base *url.URL, challenge *wire.Challenge) credentialsFileTokenSource {
	s := credentialsFileTokenSource{Challenge: challenge}
	if base != nil {
		// The resource is the server's base URL alone: no userinfo, query
		// or fragment. A copy: base is the caller's (Target.BaseURL), and
		// withoutUserinfo returns base itself when it has no userinfo.
		b := *base
		b.User = nil
		b.RawQuery, b.ForceQuery, b.Fragment, b.RawFragment = "", false, "", ""
		s.Base = &b
		s.Host, s.Port = base.Hostname(), endpointPort(base)
	}
	return s
}

// request is what a method is handed for sec.
func (s credentialsFileTokenSource) request(sec *configfile.CredentialsSection) SectionRequest {
	return SectionRequest{
		Section:       sec,
		Where:         s.sectionLabel(),
		Origin:        Origin(s.Base),
		Resource:      s.Base,
		Challenge:     s.Challenge,
		Refresh:       s.Refresh,
		RefusedSHA256: s.RefusedSHA256,
	}
}

// credentialsFileSourceName is the provenance slug for the file rung, shared by
// the source's Name and BearerProvider.Source so the two cannot drift.
const credentialsFileSourceName = "credentials-file"

// methodSourcePrefix starts the provenance slug of a credential a
// credentials-file method supplied: methodSourcePrefix + the method's name.
const methodSourcePrefix = credentialsFileSourceName + " method "

// isMethodSource reports whether source is a credentials-file method's.
func isMethodSource(source string) bool { return strings.HasPrefix(source, methodSourcePrefix) }

func (s credentialsFileTokenSource) Name() string { return credentialsFileSourceName }

func (s credentialsFileTokenSource) Resolve(ctx context.Context) (creds.Credential, bool, error) {
	if s.Host == "" || s.Port <= 0 {
		return creds.Credential{}, false, nil
	}
	// The section reader warns on a group- or world-readable file, which is the
	// 0600 posture this rung inherits rather than restates. A split method
	// section is a configured error: fail closed.
	sec, err := configfile.ReadCredentialsSection(s.Host, s.Port)
	if err != nil {
		return creds.Credential{}, true, err
	}
	if sec == nil {
		return creds.Credential{}, false, nil
	}
	req := s.request(sec)
	plan := planSection(sec, req.Where)
	switch {
	case plan.err != nil:
		return creds.Credential{}, true, plan.err
	case plan.impl != nil:
		// A supported method runs; a password beside it is ignored here,
		// and bd auth status says so (design R1).
		cred, ok, err := plan.impl.Resolve(ctx, req)
		if err != nil {
			return creds.Credential{}, true, err
		}
		if !ok || cred.Value == "" {
			// A section that selects a method is configured: it never falls
			// through to "no credential" (fail closed).
			return creds.Credential{}, true, fmt.Errorf("%s: method %s supplied no credential", req.Where, methodLabel(plan.method))
		}
		// The source names the file's section and the method, so a 401
		// names them, and so BearerProvider scopes the credential to the
		// section's origin and honors its Expiry as a reuse window.
		cred.Source = methodSourcePrefix + plan.method
		return cred, true, nil
	case plan.mechanism != MechanismPassword:
		return creds.Credential{}, false, nil
	}
	if plan.method != "" {
		// An unsupported method with a password, which older bd reads.
		warnSectionOnce(s.sectionLabel(), "Warning: "+plan.warning+"\n")
	}
	return creds.Credential{Value: plan.password, Kind: creds.KindIdentity, Source: s.Name()}, true, nil
}

// contextInvalidator is a rung whose compare-and-invalidate can wait (a
// method's shared disk entry is dropped under its lock), so it is handed the
// 401's context: a canceled request does not keep the provider, whose mutex
// RefreshChallenge holds, waiting on another process's lock.
type contextInvalidator interface {
	InvalidateIfContext(ctx context.Context, refused string)
}

// InvalidateIf is InvalidateIfContext with no deadline (creds.Invalidator).
func (s credentialsFileTokenSource) InvalidateIf(refused string) {
	s.InvalidateIfContext(context.Background(), refused)
}

// InvalidateIfContext drops a method's cached token if it is still the
// refused one (SectionInvalidator). A section without a method, or one whose
// method caches nothing, has nothing to drop. It runs on every 401, whichever
// rung supplied the refused token, so it reads nothing when no registered
// method may hold the token, and never warns about the file's permissions:
// the ladder's own read of the file already did.
func (s credentialsFileTokenSource) InvalidateIfContext(ctx context.Context, refused string) {
	if s.Host == "" || s.Port <= 0 || !anyMethodMayHold(refused) {
		return
	}
	sec, err := configfile.ReadCredentialsSectionQuietly(s.Host, s.Port)
	if err != nil || sec == nil {
		return
	}
	req := s.request(sec)
	if inv, ok := planSection(sec, req.Where).impl.(SectionInvalidator); ok {
		inv.InvalidateIf(ctx, req, refused)
	}
}

// sectionTokenHolder is an optional SectionInvalidator side: whether the
// method may hold refused at all. When no registered method can, a 401 on
// another rung's token never reads the credentials file.
type sectionTokenHolder interface{ holds(refused string) bool }

// anyMethodMayHold reports whether some registered method that caches may
// hold refused; a method that cannot say is assumed to.
func anyMethodMayHold(refused string) bool {
	for _, m := range sectionMethods {
		if _, ok := m.(SectionInvalidator); !ok {
			continue
		}
		if h, ok := m.(sectionTokenHolder); !ok || h.holds(refused) {
			return true
		}
	}
	return false
}

// sectionLabel names the file and the section spellings, never a value.
func (s credentialsFileTokenSource) sectionLabel() string {
	return "the credentials file " + configfile.CredentialsFilePath() + " [" + strings.Join(configfile.CredentialsSectionKeys(s.Host, s.Port), "] or [") + "]"
}

// methodLabel renders a method name for an error: quoted, control runes
// escaped, bounded. A method name is configuration, not a secret.
func methodLabel(method string) string {
	return strconv.Quote(boundMethodName(method))
}

// boundMethodName caps a method name as it is reported (an error, bd auth
// status's text and JSON): the file's value is unbounded.
func boundMethodName(method string) string {
	const maxMethodLabel = 64
	if len(method) > maxMethodLabel {
		// Cut on a UTF-8 boundary: drop a rune the cap split in two.
		method = strings.ToValidUTF8(method[:maxMethodLabel], "") + "..."
	}
	return method
}

// sectionWarn holds the once-per-process state of warnSectionOnce.
var sectionWarn = struct {
	mu   sync.Mutex
	to   io.Writer
	seen map[string]bool
}{to: os.Stderr, seen: map[string]bool{}}

// warnSectionOnce writes msg the first time a section is warned about in this
// process. A ladder is re-walked on every refresh, and a warning per walk
// would bury the one line that matters.
func warnSectionOnce(where, msg string) {
	sectionWarn.mu.Lock()
	defer sectionWarn.mu.Unlock()
	if sectionWarn.seen[where] {
		return
	}
	sectionWarn.seen[where] = true
	_, _ = io.WriteString(sectionWarn.to, msg)
}

var personalBearerFor func(*url.URL) func() (string, error)

func RegisterPersonalBearer(resolve func(*url.URL) func() (string, error)) {
	personalBearerFor = resolve
}

// ExternalBearer returns the selected section only for named machine grants,
// so a final refusal can evict exactly that grant without reopening config.
type ExternalBearer func(context.Context, wire.RefreshInfo) (string, *NamedSection, error)

// RegisterExternalBearer installs the CLI provider for per-request
// presentations. No response or secret is cached by the bearer ladder.
var externalBearerFor func(*url.URL) ExternalBearer

func RegisterExternalBearer(resolve func(*url.URL) ExternalBearer) {
	externalBearerFor = resolve
}

// NewBearerProvider builds the default provider for base.
func LoginScope(u *url.URL) (string, error) {
	if u == nil || u.RawQuery != "" || u.ForceQuery {
		return "", fmt.Errorf("login requires a base URL without a query")
	}
	origin, err := bearerOrigin(u)
	if err != nil {
		return "", err
	}
	return origin + u.EscapedPath(), nil
}

// Request queries are allowed. Never interpret an escaped separator or
// dot segment as evidence that a request belongs to a particular mount.
func bearerOrigin(u *url.URL) (string, error) {
	if u == nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" || u.Opaque != "" || u.RawPath != "" || strings.ContainsAny(u.Path, "\\%") || strings.Contains(u.Path, "//") {
		return "", fmt.Errorf("login requires an HTTP(S) URL without credentials, fragment or ambiguous path")
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == "." || part == ".." {
			return "", fmt.Errorf("login URL must not contain dot segments")
		}
	}
	port := u.Port()
	if port == "" {
		if strings.HasSuffix(u.Host, ":") {
			return "", fmt.Errorf("missing port")
		}
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	} else {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return "", fmt.Errorf("invalid port")
		}
		port = strconv.FormatUint(n, 10)
	}
	host := u.Hostname()
	if !strings.Contains(host, ":") {
		ascii, err := idna.Lookup.ToASCII(host)
		if err != nil || ascii == "" {
			return "", fmt.Errorf("invalid login hostname")
		}
		host = ascii
	}
	return u.Scheme + "://" + net.JoinHostPort(strings.ToLower(host), port), nil
}

func withinBearerScope(base, dest *url.URL) bool {
	origin, err := bearerOrigin(base)
	if err != nil || base.RawQuery != "" || base.ForceQuery {
		return false
	}
	target, err := bearerOrigin(dest)
	if err != nil || target != origin {
		return false
	}
	return dest.Path == base.Path || strings.HasPrefix(dest.Path, strings.TrimSuffix(base.Path, "/")+"/")
}

type retryKey struct{ provider *BearerProvider }

func (p *BearerProvider) RefreshForRetry(ctx context.Context, info wire.RefreshInfo) (context.Context, bool, error) {
	if p.external == nil {
		retry, err := p.RefreshChallenge(ctx, info)
		return ctx, retry, err
	}
	if !strings.HasPrefix(info.Refused, "Bearer ") {
		return ctx, false, nil
	}
	token, err := p.resolveExternal(ctx, info)
	if err != nil || token == "" || "Bearer "+token == info.Refused {
		return ctx, false, err
	}
	// Keep the token out of printable context values and off the shared provider.
	return context.WithValue(ctx, retryKey{p}, func() string { return token }), true, nil
}

func (p *BearerProvider) UsesCredentialHelper() bool { return p.external != nil }

// Rejected evicts a named machine token even on the terminal response.
// The ordinary ladder keeps its own challenge-driven invalidation rules.
func (p *BearerProvider) Rejected(ctx context.Context, header string) {
	if p.external == nil {
		return
	}
	refused, ok := strings.CutPrefix(header, "Bearer ")
	if !ok {
		return
	}
	p.mu.Lock()
	key := p.namedMachine
	p.mu.Unlock()
	if key != nil {
		ccInvalidateSection(ctx, key, refused)
	}
}

func (p *BearerProvider) resolveExternal(ctx context.Context, info wire.RefreshInfo) (string, error) {
	token, section, err := p.external(ctx, info)
	if err == nil && section != nil && section.machine != nil {
		key := section.machine.sectionKey()
		p.mu.Lock()
		p.namedMachine = &key
		p.mu.Unlock()
	}
	return token, err
}
