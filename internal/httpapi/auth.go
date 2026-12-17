package httpapi

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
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
//   - ErrNotMine (the request carries no credential of that member's kind)
//     moves on to the next member;
//   - a refusal (*AuthRefusal: a credential of that kind, presented and bad) is
//     final, and the chain never falls through past it to a member that might
//     accept something else;
//   - a request presenting more than one credential carrier is refused 400
//     ambiguous_credential, but only on a server with more than one member,
//     so a token-file-only server answers exactly what it answered before the
//     chain existed.

// ErrNotMine is what an Authenticator returns when the request carries no
// credential of its kind. It is never a refusal on its own: the chain moves on
// to the next member, and refuses only once every member has said it.
//
// Test for it with errors.Is; NotMine wraps it with a refusal reason.
var ErrNotMine = errors.New("httpapi: the request carries no credential of this kind")

// NotMine returns an error that is ErrNotMine (under errors.Is) and carries the
// reason the chain logs when every member says not-mine. reason is a fixed
// token chosen by the authenticator ("missing", "malformed"); it must never be
// built from the request.
func NotMine(reason string) error { return notMine{reason: reason} }

type notMine struct{ reason string }

func (e notMine) Error() string        { return ErrNotMine.Error() + " (" + e.reason + ")" }
func (e notMine) Is(target error) bool { return target == ErrNotMine }

// AuthRefusal is a presented credential that its authenticator rejects. Reason
// is a fixed token ("malformed", "unknown_token") that goes on the
// auth_refused log line; it must never quote the credential.
type AuthRefusal struct {
	Reason string
}

func (e *AuthRefusal) Error() string { return "credential refused: " + e.Reason }

// Principal is who (or what) an accepted credential speaks for.
type Principal struct {
	// Method names the authenticator kind that accepted the request:
	// "static-bearer" for the token file, later "jwt" or "edge-assertion".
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

// Challenge is an authenticator's contribution to WWW-Authenticate on a 401.
type Challenge struct {
	Scheme string
	Params []ChallengeParam
}

// String renders the challenge in RFC 9110 §11.6.1 form, every param value as
// a quoted-string.
func (c Challenge) String() string {
	var b strings.Builder
	b.WriteString(c.Scheme)
	for i, p := range c.Params {
		if i == 0 {
			b.WriteByte(' ')
		} else {
			b.WriteString(", ")
		}
		b.WriteString(p.Name)
		b.WriteString(`="`)
		b.WriteString(strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(p.Value))
		b.WriteByte('"')
	}
	return b.String()
}

// Authenticator checks one kind of credential.
type Authenticator interface {
	// Authenticate returns (p, nil) when it accepts the request's credential,
	// an error that is ErrNotMine when the request carries no credential of
	// its kind, and a *AuthRefusal when it carries one it rejects.
	Authenticate(r *http.Request) (Principal, error)
	// Challenge is its contribution to WWW-Authenticate on a 401.
	Challenge() Challenge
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
type CredentialCarrier interface {
	CredentialHeader() string
}

// MethodStaticBearer is the Principal.Method of a token-file acceptance.
const MethodStaticBearer = "static-bearer"

// Authenticate makes the token file a chain member. A missing Authorization
// header and a scheme other than Bearer are not its kind of credential; a
// Bearer credential with no token, or a token not in the file, is refused.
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
			return Principal{}, &AuthRefusal{Reason: reason}, nil
		}
		return Principal{}, NotMine(reason), nil
	}
	ok, reloadErr := a.Verify(token)
	if !ok {
		return Principal{}, &AuthRefusal{Reason: "unknown_token"}, reloadErr
	}
	return Principal{Method: MethodStaticBearer}, nil, reloadErr
}

// Challenge is the bare Bearer scheme v0 answers with today.
func (a *TokenFileAuth) Challenge() Challenge { return Challenge{Scheme: "Bearer"} }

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
	authAccepted authVerdict = iota
	authRefused
	authAmbiguous
)

// ReasonAmbiguousCredential qualifies the 400 CodeInvalidArgument for a
// request that presents more than one credential carrier to a server with more
// than one authenticator, and is the auth_refused reason logged for it. A
// server with a single authenticator never emits it.
const ReasonAmbiguousCredential Reason = "ambiguous_credential"

// ambiguousCredentialDetail is fixed: the 400 never quotes what was presented.
const ambiguousCredentialDetail = "the request presents more than one credential; send exactly one"

// credentialCarriers counts the credential carriers the request presents:
// every field line of every header some member reads its credential from.
// Authorization is always one of those headers.
func credentialCarriers(r *http.Request, chain []Authenticator) int {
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
	}
	return n
}
