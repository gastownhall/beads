package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Bearer authentication over a file of accepted tokens.
//
// The whole design is one rule: every non-empty line of the file is an accepted
// token, and the file is re-read while the server runs. That single rule is
// what makes rotation hitless and revocation possible without a restart —
// write {new,old}, roll the clients, drop old — and it is why there is no
// second mechanism here. A startup snapshot would instead make rotation a
// process restart and leave a leaked token live for as long as the process is.
//
// There is no token MINTING here and no identity: a token is a shared secret
// that grants the whole surface. Per-client identity, scopes and TLS are
// separate concerns that this file deliberately does not pretend to have.

const (
	// authReloadInterval is the floor between two reload ATTEMPTS, and so both
	// the cost bound and the staleness bound: one stat(2) per interval for the
	// whole server whatever the request rate, and a token added to or removed
	// from the file taking effect within one interval of the next request.
	authReloadInterval = time.Second
	// maxTokenFileBytes refuses to slurp a mis-pointed path. A token file is a
	// handful of lines; anything at this size is a wrong argument, and reading
	// it into memory on every reload would be the actual damage.
	maxTokenFileBytes = 1 << 20
)

// TokenFileAuth verifies presented bearer tokens against a file of accepted
// tokens, one per line, all accepted.
//
// The accepted set is held as SHA-256 digests, never as the tokens themselves,
// so a heap profile or core dump of a running server discloses no credential.
// Verification hashes the presented token and compares digests in constant
// time; hashing both sides also makes the compared lengths uniform, which is
// what subtle.ConstantTimeCompare requires to be constant-time at all.
//
// The zero value is not usable — build one with NewTokenFileAuth.
type TokenFileAuth struct {
	path string
	// reloadGate and now are the two test seams: they let the reload behavior
	// be exercised in milliseconds of fake time instead of real seconds. Both
	// fall back to the constants above when unset.
	reloadGate time.Duration
	now        func() time.Time

	// digests is the last-good accepted set, swapped as a whole. Readers take
	// it with a single atomic load, so the hot path takes no lock and a reload
	// never makes the server briefly accept nothing.
	digests atomic.Pointer[[][sha256.Size]byte]
	// lastAttempt is the unix-nanos of the last reload ATTEMPT — attempt, not
	// success, because the point is to bound the rate at which a storm of
	// unknown tokens can touch the filesystem.
	lastAttempt atomic.Int64

	// mu serializes stat + read + swap. modTime and size are the stat cache
	// that lets an unchanged file cost a stat and no read.
	mu      sync.Mutex
	modTime time.Time
	size    int64

	// pendingReload holds a reload error an Authenticate call triggered until
	// ReloadError hands it out. The server's own chain does not use it: it
	// takes the error per call, so the event names the request that hit it.
	pendingReload atomic.Pointer[error]
}

// NewTokenFileAuth reads path and returns the verifier for it.
//
// It is deliberately eager and strict: an unreadable, oversized or
// token-less file is an error here rather than a server that starts anyway.
// Both silent alternatives are worse than not starting — failing open serves
// the whole surface with no credential, and failing closed answers 401 to
// every client with nothing on stderr that says why.
func NewTokenFileAuth(path string) (*TokenFileAuth, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("no token file path given")
	}
	a := &TokenFileAuth{path: path}
	digests, modTime, size, err := readTokenFile(path)
	if err != nil {
		return nil, err
	}
	a.digests.Store(&digests)
	a.modTime, a.size = modTime, size
	return a, nil
}

// Verify reports whether token is currently accepted, and returns any error
// from a reload it triggered so the caller can log it. A reload error is not a
// verification result: the last-good set stays in force, and ok is simply the
// answer that set gives.
//
// Freshness is checked BEFORE the comparison and on every call, not only on a
// mismatch, because those two are not the same property. A mismatch-triggered
// reload gives rotation — a client that rolled to a new token 401s once and
// succeeds on the retry — but it cannot give REVOCATION: a token the operator
// has just deleted from the file still matches the cached set, so it triggers
// nothing and stays accepted until some unrelated unknown token happens to
// arrive. Since revocation without a restart is the point, the check runs on
// the accepting path too.
//
// The cost of that is bounded by the same gate, so it is one stat(2) per
// interval for the whole server whatever the request rate — and an unchanged
// file stops at the stat, so the steady state reads nothing. There is no
// background goroutine and no work at all while the server is idle: the check
// rides the requests that care about it.
func (a *TokenFileAuth) Verify(token string) (ok bool, reloadErr error) {
	if token == "" {
		return false, nil
	}
	// A caller that loses the gate to a concurrent reload compares against the
	// set that reload is about to replace, rather than blocking on it. That is
	// a bounded staleness of one gate interval, which is the window this whole
	// mechanism is specified in; blocking every request behind one stat is not
	// a trade worth making.
	if a.claimReloadSlot() {
		reloadErr = a.reload()
	}
	return a.accepts(sha256.Sum256([]byte(token))), reloadErr
}

// accepts compares want against every cached digest with no early exit, so the
// time taken says nothing about WHICH token was closest.
func (a *TokenFileAuth) accepts(want [sha256.Size]byte) bool {
	match := 0
	for _, d := range *a.digests.Load() {
		match |= subtle.ConstantTimeCompare(d[:], want[:])
	}
	return match == 1
}

// claimReloadSlot admits at most one reload attempt per gate interval across
// all goroutines. It records the ATTEMPT, not the success, because what needs
// bounding is how often the filesystem is touched. The compare-and-swap is
// what makes a loser return immediately instead of queueing behind the
// winner's stat.
func (a *TokenFileAuth) claimReloadSlot() bool {
	gate := a.reloadGate
	if gate <= 0 {
		gate = authReloadInterval
	}
	clock := a.now
	if clock == nil {
		clock = time.Now
	}
	now := clock().UnixNano()
	last := a.lastAttempt.Load()
	if now-last < int64(gate) {
		return false
	}
	return a.lastAttempt.CompareAndSwap(last, now)
}

// reload re-reads the token file if it has changed, and swaps the accepted set.
//
// A failed read or a file that parses to zero tokens KEEPS the last-good set
// and reports the error. A writer that truncates before writing must not lock
// every client out of the server for the duration of its write — and because
// the stat cache is only updated on success, the next attempt past the gate
// re-reads and recovers by itself. (Operators should still write the file
// atomically, temp file plus rename; a Kubernetes secret mount already does.)
func (a *TokenFileAuth) reload() error {
	a.mu.Lock()
	defer a.mu.Unlock()

	fi, err := os.Stat(a.path)
	if err != nil {
		return fmt.Errorf("token file %s: %w", a.path, err)
	}
	if fi.ModTime().Equal(a.modTime) && fi.Size() == a.size {
		return nil
	}
	digests, modTime, size, err := readTokenFile(a.path)
	if err != nil {
		return err
	}
	a.digests.Store(&digests)
	a.modTime, a.size = modTime, size
	return nil
}

// readTokenFile reads and parses the whole file, returning the stat it read it
// under so the caller's cache describes the bytes it actually holds.
func readTokenFile(path string) (digests [][sha256.Size]byte, modTime time.Time, size int64, err error) {
	// #nosec G304 -- opening an operator-named path IS the feature: the path
	// comes from --auth-token-file (or its BEADS_SERVE_* alias), which only the
	// person starting the process supplies. No request influences it.
	f, err := os.Open(path)
	if err != nil {
		return nil, time.Time{}, 0, fmt.Errorf("token file %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return nil, time.Time{}, 0, fmt.Errorf("token file %s: %w", path, err)
	}
	if fi.IsDir() {
		return nil, time.Time{}, 0, fmt.Errorf("token file %s is a directory", path)
	}

	// One byte past the cap, so an oversized file is detected rather than
	// silently truncated into an accepted set missing its last token.
	data, err := io.ReadAll(io.LimitReader(f, maxTokenFileBytes+1))
	if err != nil {
		return nil, time.Time{}, 0, fmt.Errorf("token file %s: %w", path, err)
	}
	if len(data) > maxTokenFileBytes {
		return nil, time.Time{}, 0, fmt.Errorf("token file %s is larger than %d bytes; that is a mis-pointed path, not a token file",
			path, maxTokenFileBytes)
	}

	digests = parseTokens(data)
	if len(digests) == 0 {
		return nil, time.Time{}, 0, fmt.Errorf("token file %s contains no tokens", path)
	}
	return digests, fi.ModTime(), fi.Size(), nil
}

// parseTokens turns the file into the accepted digest set: every non-empty
// line, trimmed, is one token. Trimming handles CRLF and stray indentation; no
// comment syntax is invented, because a "#" line would be a token an operator
// believed was disabled.
func parseTokens(data []byte) [][sha256.Size]byte {
	var out [][sha256.Size]byte
	for line := range strings.SplitSeq(string(data), "\n") {
		tok := strings.TrimSpace(line)
		if tok == "" {
			continue
		}
		out = append(out, sha256.Sum256([]byte(tok)))
	}
	return out
}

// ValidateAuthPosture refuses the flag combinations that would ship a server
// nobody meant to ship. It is called from the CLI so the refusal is immediate,
// and again from Listen so the library cannot be misused by a second caller.
//
// The rule the whole slice turns on: loopback with no token file is today's
// behavior, byte for byte. Everything else is either authenticated or refused,
// with one explicitly-named escape hatch.
//
// hasAuthenticator is whether the server checks credentials at all: a token
// file, or any other configured authenticator.
func ValidateAuthPosture(allowNonLoopback, hasAuthenticator, insecureNoAuth bool) error {
	if insecureNoAuth && hasAuthenticator {
		return errors.New("--insecure-no-auth contradicts --auth-token-file; pass one or the other")
	}
	if insecureNoAuth && !allowNonLoopback {
		return errors.New("--insecure-no-auth applies only to a bind beyond loopback; on loopback there is nothing to waive, so pass --allow-non-loopback or drop the flag")
	}
	if allowNonLoopback && !hasAuthenticator && !insecureNoAuth {
		return errors.New("--allow-non-loopback requires --auth-token-file (or the explicit --insecure-no-auth): every peer that can reach the address gets full read and claim access")
	}
	return nil
}

// ---------------------------------------------------------------------------
// The authenticator chain.
//
// A server checks a request's credential by walking an ordered list of
// Authenticators. Config.Auth, the token file above, is always the first
// member; Config.Authenticators carries any later ones. The rules are few and
// fixed:
//
//   - members are asked in order, and the first acceptance wins;
//   - ErrNotMine (the request carries no credential this member can vouch
//     for) moves on to the next member;
//   - a refusal (*AuthRefusal: a credential of that member's kind, presented
//     and bad) is final, and the chain never falls through past it to a
//     member that might accept something else;
//   - any other error from a member is a refusal with reason "error": a
//     member that cannot decide (its key set is unreachable, say) never lets
//     the request through to the next one;
//   - a request presenting more than one credential carrier is refused 400
//     ambiguous_credential, but only on a server with more than one member,
//     so a token-file-only server answers exactly what it answered before the
//     chain existed.
//
// The trust model, for anyone adding a member:
//
//   - The server is only as strict as its most permissive member. A member
//     accepts only a credential it has verified itself.
//   - Every later member sees every Bearer token the token file does not hold,
//     mistyped and rotated-out static tokens included. A member must never send
//     a credential to another host (token introspection, say) unless that host
//     is the token's intended audience.
//   - A JWT member should answer not-mine for a Bearer token that is not
//     JWT-shaped, so a rotated-out static token keeps logging unknown_token.

// ErrNotMine is what an Authenticator returns when the request carries no
// credential it can vouch for. It is never a refusal on its own: the chain
// moves on to the next member, and refuses only once every member has said it.
//
// Test for it with errors.Is; NotMine wraps it with a refusal reason.
var ErrNotMine = errors.New("httpapi: the request carries no credential of this kind")

// NotMine returns an error that is ErrNotMine (under errors.Is) and carries the
// reason the chain logs if no member accepts or refuses the request. reason is
// a fixed token chosen by the authenticator ("missing", "unknown_token"),
// matching [a-z0-9_]{1,64}; it must never be built from the request.
func NotMine(reason string) error { return notMine{reason: reason} }

type notMine struct{ reason string }

func (e notMine) Error() string        { return ErrNotMine.Error() + " (" + e.reason + ")" }
func (e notMine) Is(target error) bool { return target == ErrNotMine }

// AuthRefusal is a presented credential that its authenticator rejects.
type AuthRefusal struct {
	// Reason is a fixed token ("malformed", "expired") that goes on the
	// auth_refused log line. It must match [a-z0-9_]{1,64} (the chain logs
	// invalid_reason otherwise) and must never quote the credential.
	Reason string
	// Code is the RFC 6750 §3.1 error code for the challenge, such as
	// "invalid_request" or "invalid_token", or "" for none. It goes on this
	// member's challenges in the 401's WWW-Authenticate, and only if it is a
	// short lowercase token ([a-z_]{1,64}); anything else is dropped.
	Code string
}

func (e *AuthRefusal) Error() string { return "credential refused: " + e.Reason }

// Principal is who (or what) an accepted credential speaks for.
type Principal struct {
	// Method names the authenticator kind that accepted the request:
	// "static-bearer" for the token file, later "jwt" or "edge-assertion".
	// The request line logs "unknown" for an acceptance that leaves it empty.
	Method string
	// Subject is the verified identity, or "" for a shared secret: a token
	// from the token file grants the whole surface and names nobody.
	Subject string
	// Issuer and Org qualify Subject when an authenticator verifies one.
	Issuer string
	Org    string
	// Roles are the verified roles, if the authenticator asserts any.
	Roles []string
	// Basis is the BDP provenance basis. It is "channel-authenticated" only
	// when Subject is verified, and "" otherwise.
	Basis string
	// Cnf (the DPoP key thumbprint) is reserved.
}

// ChallengeParam is one auth-param of a WWW-Authenticate challenge.
type ChallengeParam struct {
	Name, Value string
}

// Challenge is one WWW-Authenticate challenge.
type Challenge struct {
	Scheme string
	Params []ChallengeParam
}

// String renders the challenge in RFC 9110 §11.6.1 form, every param value as
// a quoted-string. Characters a token cannot hold are dropped from the scheme
// and param names; control characters are dropped from values (a
// quoted-string cannot carry them, and a header must never carry CR or LF), and
// `"` and `\` are escaped.
func (c Challenge) String() string {
	var b strings.Builder
	b.WriteString(httpToken(c.Scheme))
	for i, p := range c.Params {
		if i == 0 {
			b.WriteByte(' ')
		} else {
			b.WriteString(", ")
		}
		b.WriteString(httpToken(p.Name))
		b.WriteString(`="`)
		for _, r := range p.Value {
			switch {
			case r == '"' || r == '\\':
				b.WriteByte('\\')
				b.WriteRune(r)
			case r < ' ' || r == 0x7f || (r >= 0x80 && r <= 0x9f):
				// dropped
			default:
				b.WriteRune(r)
			}
		}
		b.WriteByte('"')
	}
	return b.String()
}

// httpToken keeps only RFC 9110 tchar characters of s.
func httpToken(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			strings.ContainsRune("!#$%&'*+-.^_`|~", r)) {
			return r
		}
		return -1
	}, s)
}

// Authenticator checks one kind of credential.
type Authenticator interface {
	// Authenticate returns (p, nil) when it accepts the request's credential,
	// an error that is ErrNotMine when the request carries no credential it
	// can vouch for, and a *AuthRefusal when it carries one it rejects.
	Authenticate(r *http.Request) (Principal, error)
	// Challenge is its contribution to WWW-Authenticate on a 401: zero or
	// more challenges, since one member may offer several schemes (RFC 9449
	// §7.1: Bearer and DPoP side by side).
	Challenge() []Challenge
	// Label describes it for logs. It never holds a secret.
	Label() string
}

// ReloadReporter is optional. An authenticator that re-reads its material
// while the server runs implements it so a failed reload, which leaves the
// last-good material in force and so is not a refusal, still reaches the
// operator as an auth_reload_error event. ReloadError returns the error from
// a reload that an earlier Authenticate triggered, once, and nil after that.
type ReloadReporter interface {
	ReloadError() error
}

// CredentialCarrier is optional. An authenticator that reads its credential
// from a header other than Authorization names it, so the ambiguity rule
// counts that header as a carrier.
//
// A header that only accompanies a credential is not a carrier and must not
// be named here: a DPoP proof (RFC 9449, the DPoP header) travels beside the
// Authorization header it binds, and naming it would make every DPoP request
// ambiguous.
type CredentialCarrier interface {
	CredentialHeader() string
}

// MethodStaticBearer is the Principal.Method of a token-file acceptance.
const MethodStaticBearer = "static-bearer"

// Authenticate makes the token file a chain member.
//
// A missing Authorization header, a scheme other than Bearer, and a Bearer
// token that is not in the file are all not-mine: the last so that a later
// member (a JWT verifier, say) can still accept a Bearer token the file does
// not hold. A Bearer credential with no token at all is refused.
//
// On a token-file-only server every one of these is the same 401 with the same
// logged reason as before the chain.
func (a *TokenFileAuth) Authenticate(r *http.Request) (Principal, error) {
	p, err, reloadErr := a.authenticate(r)
	if reloadErr != nil {
		a.pendingReload.Store(&reloadErr)
	}
	return p, err
}

// ReloadError returns, once, the error from a reload that Authenticate
// triggered.
func (a *TokenFileAuth) ReloadError() error {
	if p := a.pendingReload.Swap(nil); p != nil {
		return *p
	}
	return nil
}

// authenticate is Authenticate with the reload error returned beside the
// result. The chain calls it directly so the auth_reload_error event is
// attributed to the very request whose check triggered the reload, exactly as
// before the chain existed.
func (a *TokenFileAuth) authenticate(r *http.Request) (p Principal, err, reloadErr error) {
	header := r.Header.Get("Authorization")
	token, reason := bearerCredential(header)
	switch reason {
	case "":
	case "missing":
		return Principal{}, NotMine(reason), nil
	default:
		// "malformed" covers two cases: a Bearer scheme with no token, which
		// is this member's kind presented badly, and another scheme, which is
		// not its kind at all.
		if scheme, _, _ := strings.Cut(strings.TrimSpace(header), " "); strings.EqualFold(scheme, "Bearer") {
			return Principal{}, &AuthRefusal{Reason: reason, Code: "invalid_request"}, nil
		}
		return Principal{}, NotMine(reason), nil
	}
	ok, reloadErr := a.Verify(token)
	if !ok {
		return Principal{}, NotMine("unknown_token"), reloadErr
	}
	return Principal{Method: MethodStaticBearer}, nil, reloadErr
}

// Challenge is the bare Bearer scheme. The server adds the realm, and the
// RFC 6750 error code when there is one (challengeValues).
func (a *TokenFileAuth) Challenge() []Challenge { return []Challenge{{Scheme: "Bearer"}} }

// Label names the token FILE, never a token: the path is configuration an
// operator already knows, and the contents are the secret.
func (a *TokenFileAuth) Label() string { return "bearer (" + a.path + ")" }

// bearerCredential extracts the token from an Authorization header value. It
// returns a non-empty reason instead when there is nothing to verify, so the
// log can separate a misconfigured client from a wrong or stale token.
//
// The scheme is matched case-insensitively, which RFC 9110 requires.
func bearerCredential(header string) (token, reason string) {
	if strings.TrimSpace(header) == "" {
		return "", "missing"
	}
	rest, ok := strings.CutPrefix(header, "Bearer ")
	if !ok {
		scheme, tail, split := strings.Cut(header, " ")
		if !split || !strings.EqualFold(scheme, "Bearer") {
			return "", "malformed"
		}
		rest = tail
	}
	if token = strings.TrimSpace(rest); token == "" {
		return "", "malformed"
	}
	return token, ""
}

// authVerdict is the chain's answer for one request.
type authVerdict int

const (
	// authAccepted: a member accepted the credential.
	authAccepted authVerdict = iota
	// authUnclaimed: every member said not-mine. Today this is the same 401
	// as authRefused; it is kept apart so a challenge can tell "no
	// credential" from "a bad one" (RFC 6750 §3.1).
	authUnclaimed
	// authRefused: a member refused a presented credential.
	authRefused
	// authAmbiguous: more than one credential carrier on a multi-member chain.
	authAmbiguous
)

// authResult is the chain's whole answer for one request.
type authResult struct {
	verdict   authVerdict
	principal Principal
	// reason is the auth_refused log reason for any verdict but authAccepted.
	reason string
	// code is the refusing member's RFC 6750 error code (authRefused only).
	code string
	// by is the index in the chain of the member that refused (authRefused
	// only), so its challenges, and only its, carry code.
	by int
	// header names the carrier that made the request ambiguous.
	header string
}

// Fallback log reasons for members that break the contract.
const (
	reasonError         = "error"
	reasonInvalidReason = "invalid_reason"
	reasonMissing       = "missing"
	methodUnknown       = "unknown"
)

// ReasonAmbiguousCredential qualifies the 400 CodeInvalidArgument for a
// request that presents more than one credential carrier to a server with more
// than one authenticator, and is the auth_refused reason logged for it. A
// server with a single authenticator never emits it.
const ReasonAmbiguousCredential Reason = "ambiguous_credential"

// ambiguousCredentialDetail is fixed: the 400 never quotes what was presented.
const ambiguousCredentialDetail = "the request presents more than one credential; send exactly one"

// runChain walks chain over r. onReload receives every reload error a member
// reports, in order; it is how the server turns them into events.
func runChain(chain []Authenticator, r *http.Request, onReload func(error)) authResult {
	// The ambiguity rule only exists where there is a choice to be ambiguous
	// about. A single-member server keeps reading the first Authorization
	// value, exactly as it did before the chain.
	if len(chain) > 1 {
		if h := ambiguousCarrier(r, chain); h != "" {
			return authResult{verdict: authAmbiguous, reason: string(ReasonAmbiguousCredential), header: h}
		}
	}

	// reason is the first not-mine reason any member gave: on a server whose
	// token file comes first, the token file's "missing", "malformed" or
	// "unknown_token", exactly as before the chain.
	reason := ""
	for i, a := range chain {
		p, err := authenticateOne(a, r, onReload)
		if err == nil {
			if p.Method == "" {
				p.Method = methodUnknown
			}
			return authResult{verdict: authAccepted, principal: p}
		}
		var refusal *AuthRefusal
		if errors.As(err, &refusal) {
			if refusal == nil {
				return authResult{verdict: authRefused, reason: reasonError, by: i}
			}
			return authResult{verdict: authRefused, reason: logReason(refusal.Reason, reasonError), code: refusal.Code, by: i}
		}
		if !errors.Is(err, ErrNotMine) {
			return authResult{verdict: authRefused, reason: reasonError, by: i}
		}
		var nm notMine
		if reason == "" && errors.As(err, &nm) && nm.reason != "" {
			reason = logReason(nm.reason, reasonInvalidReason)
		}
	}
	if reason == "" {
		reason = reasonMissing
	}
	return authResult{verdict: authUnclaimed, reason: reason}
}

// authenticateOne asks one member and hands a reload error it reports to
// onReload.
func authenticateOne(a Authenticator, r *http.Request, onReload func(error)) (Principal, error) {
	var (
		p         Principal
		err       error
		reloadErr error
	)
	if tf, ok := a.(*TokenFileAuth); ok {
		p, err, reloadErr = tf.authenticate(r)
	} else {
		p, err = a.Authenticate(r)
		if rr, ok := a.(ReloadReporter); ok {
			reloadErr = rr.ReloadError()
		}
	}
	if reloadErr != nil {
		onReload(reloadErr)
	}
	return p, err
}

// logReason admits a member-supplied reason onto the log only if it is a
// short lowercase token. An empty one becomes ifEmpty; anything else becomes
// invalid_reason, so a member that builds a reason from the request can never
// put caller text, or a credential, on the log line.
func logReason(reason, ifEmpty string) string {
	if reason == "" {
		return ifEmpty
	}
	if len(reason) > 64 {
		return reasonInvalidReason
	}
	for i := 0; i < len(reason); i++ {
		c := reason[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return reasonInvalidReason
		}
	}
	return reason
}

// ambiguousCarrier returns the header that makes the request present more than
// one credential carrier, or "" when it presents at most one. Every field line
// of every header some member reads its credential from is a carrier;
// Authorization is always one of those headers. The header named is the one
// whose field line is the second carrier.
func ambiguousCarrier(r *http.Request, chain []Authenticator) string {
	headers := []string{"Authorization"}
	for _, a := range chain {
		if c, ok := a.(CredentialCarrier); ok {
			h := http.CanonicalHeaderKey(c.CredentialHeader())
			if h != "" && !slices.Contains(headers, h) {
				headers = append(headers, h)
			}
		}
	}
	n := 0
	for _, h := range headers {
		n += len(r.Header.Values(h))
		if n > 1 {
			return h
		}
	}
	return ""
}

// validAuthenticators refuses a nil member, including a typed nil (a nil
// *TokenFileAuth in the interface), which would otherwise panic on the first
// request instead of at startup.
func validAuthenticators(chain []Authenticator) error {
	for i, a := range chain {
		if a == nil {
			return fmt.Errorf("httpapi: Config.Authenticators[%d] is nil", i)
		}
		switch v := reflect.ValueOf(a); v.Kind() {
		case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.Interface:
			if v.IsNil() {
				return fmt.Errorf("httpapi: Config.Authenticators[%d] is a nil %T", i, a)
			}
		}
	}
	return nil
}

// ServeRealm is the realm of every challenge bd serve sends (RFC 6750 §3,
// RFC 9110 §11.5). It is a constant, not configuration: a bd serve process
// guards one protection space, and the realm only has to be stable so a client
// can key a cached credential on it. "beads" names the protected resource,
// not the binary, and is the realm the hosted beads gateway already answers
// with, so a client sees one realm for the same API whether bd serve or a
// hosted deployment answers.
const ServeRealm = "beads"

// RFC 6750 §3.1 error codes the server itself puts on a challenge.
const (
	challengeInvalidRequest = "invalid_request"
	challengeInvalidToken   = "invalid_token"
)

// challengeValues is the WWW-Authenticate field values for a refusal: every
// chain member's challenges, in chain order with exact duplicates dropped,
// each one naming ServeRealm and, where RFC 6750 §3.1 calls for one, an error
// code. It returns nil for an acceptance.
//
//   - Nobody claimed the request and it carries no credential in a scheme any
//     member challenges with (no Authorization header, or another scheme): no
//     error code, which is what RFC 6750 §3.1 asks for a request that "lacks
//     any authentication information".
//   - Nobody claimed a credential presented in a challenged scheme (a Bearer
//     token nobody holds): error="invalid_token" on that scheme's challenges.
//   - A member refused it: that member's AuthRefusal.Code on its challenges.
//   - More than one credential carrier (the 400): error="invalid_request" on
//     every challenge.
//
// A member's own realm or error param is replaced, so the realm is the same on
// every challenge and the error code is the server's verdict. Values are
// rendered by Challenge.String, which drops CR, LF and other control
// characters and quotes the rest, and a refusal code that is not a short
// lowercase token is dropped, so a member cannot put caller text or a header
// break on the wire.
func challengeValues(chain []Authenticator, res authResult, r *http.Request) []string {
	code := ""
	target := func(int, Challenge) bool { return false }
	switch res.verdict {
	case authAccepted:
		return nil
	case authAmbiguous:
		code = challengeInvalidRequest
		target = func(int, Challenge) bool { return true }
	case authRefused:
		code = challengeCode(res.code)
		target = func(i int, _ Challenge) bool { return i == res.by }
	case authUnclaimed:
		if scheme, ok := presentedScheme(r); ok {
			code = challengeInvalidToken
			target = func(_ int, c Challenge) bool { return strings.EqualFold(httpToken(c.Scheme), scheme) }
		}
	}
	var out []string
	// coded marks the values that carry an error code. They are sent first,
	// so a client that reads only the first Bearer challenge (bd's own does)
	// sees the verdict.
	coded := map[string]bool{}
	add := func(c Challenge, withCode bool) {
		withCode = withCode && code != ""
		params := []ChallengeParam{{Name: "realm", Value: ServeRealm}}
		for _, p := range c.Params {
			if keepChallengeParam(httpToken(p.Name), withCode) {
				params = append(params, p)
			}
		}
		if withCode {
			params = append(params, ChallengeParam{Name: "error", Value: code})
		}
		v := Challenge{Scheme: c.Scheme, Params: params}.String()
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
		coded[v] = coded[v] || withCode
	}
	for i, a := range chain {
		for _, c := range a.Challenge() {
			if httpToken(c.Scheme) == "" {
				continue
			}
			add(c, target(i, c))
		}
	}
	if len(out) == 0 {
		// RFC 9110 §15.5.2: a 401 carries at least one challenge. A chain
		// whose members offer none still says Bearer.
		add(Challenge{Scheme: "Bearer"}, res.verdict == authAmbiguous)
	}
	slices.SortStableFunc(out, func(a, b string) int {
		switch {
		case coded[a] && !coded[b]:
			return -1
		case coded[b] && !coded[a]:
			return 1
		}
		return 0
	})
	return out
}

// keepChallengeParam reports whether a member's auth-param, by its sanitized
// name, goes on the wire. The server owns realm and error. error_description
// and error_uri (RFC 6750 §3) only explain an error code, so they are dropped
// from a challenge that carries none. A name that sanitizes to nothing would
// render as a bare `="…"`, which no parser accepts.
func keepChallengeParam(name string, withCode bool) bool {
	switch {
	case name == "":
		return false
	case !strings.EqualFold(name, "realm") && !strings.EqualFold(name, "error"):
		if strings.EqualFold(name, "error_description") || strings.EqualFold(name, "error_uri") {
			return withCode
		}
		return true
	}
	return false
}

// presentedScheme is the scheme of the request's Authorization header when it
// carries a credential after the scheme, and false otherwise.
func presentedScheme(r *http.Request) (string, bool) {
	scheme, cred, _ := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
	if scheme == "" || strings.TrimSpace(cred) == "" {
		return "", false
	}
	return scheme, true
}

// challengeCode admits a member's RFC 6750 error code onto the wire only if it
// is a short lowercase token, the shape of every code RFC 6750 and its
// extensions define.
func challengeCode(code string) string {
	if code == "" || len(code) > 64 {
		return ""
	}
	for i := 0; i < len(code); i++ {
		if c := code[i]; (c < 'a' || c > 'z') && c != '_' {
			return ""
		}
	}
	return code
}

// defaultChallenge is the challenge on a 401 written by a path that did not
// run the chain: the token file's Bearer, with the realm.
var defaultChallenge = Challenge{Scheme: "Bearer", Params: []ChallengeParam{{Name: "realm", Value: ServeRealm}}}.String()

// relayChallenge is for a BDP door that relays an inner v0 answer: when the
// relayed status is 401 it carries the inner response's challenges (the v0
// route's own check refused, as when the token file rotates between the
// mount's check and the route's), or the default challenge when the inner
// response had none.
func relayChallenge(w http.ResponseWriter, status int, inner http.Header) {
	if status != http.StatusUnauthorized {
		return
	}
	vals := inner.Values("WWW-Authenticate")
	if len(vals) == 0 {
		vals = []string{defaultChallenge}
	}
	setChallenges(w, vals)
}

// setChallenges puts vals on w as one WWW-Authenticate field line each, which
// RFC 9110 §11.6.1 allows and spares a client splitting one line on commas.
func setChallenges(w http.ResponseWriter, vals []string) {
	h := w.Header()
	h.Del("WWW-Authenticate")
	for _, v := range vals {
		h.Add("WWW-Authenticate", v)
	}
}
