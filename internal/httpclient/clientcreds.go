package httpclient

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/creds"
	"github.com/steveyegge/beads/internal/httpclient/oauth"
)

// The built-in OAuth 2.0 client_credentials method (RFC 6749 §4.4) of the
// credentials-file rung. A [host:port] section with
// `method = client_credentials` names a token endpoint, a client id and where
// the client secret lives; bd mints an access token there and sends it as a
// Bearer to that section's origin only. The normative text is
// engdocs/design/oauth-client-credentials.md; this file follows it, except
// that `issuer` discovery (PR-O) is not built yet. The disk cache that shares
// tokens across bd processes is clientcreds_disk.go.

// methodClientCredentials is the section's method value.
const methodClientCredentials = "client_credentials"

// clientCredentialsSourceName is the provenance slug of a token this method
// supplies: the file rung's method stamp for client_credentials, so
// BearerProvider scopes it to the section's origin, re-resolves it after its
// reuse window and names the section on a 401.
const clientCredentialsSourceName = methodSourcePrefix + methodClientCredentials

// ccAttemptTimeout bounds one token request, as for the command rung. A
// variable only so a test can shorten it.
var ccAttemptTimeout = 30 * time.Second

const (
	// ccMaxRetryAfter is the longest Retry-After a 429 or 503 is retried
	// after; a longer one fails at once rather than spend the rate budget.
	ccMaxRetryAfter = 5 * time.Second
	// ccDefaultLifetime is assumed when the response has no expires_in.
	ccDefaultLifetime = 60 * time.Second
	// ccMaxReuse caps how long any token is reused, whatever it claims.
	ccMaxReuse = 24 * time.Hour
	// ccFailureFloor is how long a final mint failure answers for its
	// configuration's next mint in this process, unless the endpoint asked
	// for longer with Retry-After (ccFailureHold). A long-lived process (an
	// embedder's in-process ladder) re-resolves a lapsed token on its next
	// request; without this it would ask a failing or rate-limited token
	// endpoint once per request.
	ccFailureFloor = 5 * time.Second
	// ccFailureMaxHold caps the Retry-After a failure is held for.
	ccFailureMaxHold = 5 * time.Minute
)

var (
	// ccNow is the clock of the reuse window; a test moves it.
	ccNow = time.Now
	// ccSleep waits out a short Retry-After; a test may shorten it.
	ccSleep = func(ctx context.Context, d time.Duration) error {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// ccHTTPClient builds the client for a token endpoint with the data
	// plane's transport rules: BEADS_HTTP_CA_FILE when its host pattern names
	// the endpoint, proxies from the environment. A plain-http endpoint (only
	// ever a host IsStrictLoopbackHost accepts, the predicate every other
	// plaintext decision in this package uses) never goes through a proxy:
	// the request carries the client secret in clear text. RequestToken
	// refuses redirects on it.
	ccHTTPClient = func(endpoint *url.URL) (*http.Client, error) {
		if endpoint.Scheme == "http" {
			return &http.Client{Transport: ccDirectTransport()}, nil
		}
		rt, err := TransportFor(Target{BaseURL: endpoint})
		if err != nil {
			return nil, err
		}
		if rt == nil {
			rt = baselineTransport()
		}
		return &http.Client{Transport: rt}, nil
	}
)

// ccDirectTransport is the proxy-free transport for a loopback http token
// endpoint, built once.
var ccDirectTransport = sync.OnceValue(func() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone() //nolint:errcheck // http.DefaultTransport is always *http.Transport
	t.Proxy = nil
	return t
})

// ccKeys is every key a client_credentials section may hold. `password` is
// tolerated (ignored, read by older bd); `issuer` is reserved for PR-O.
var ccKeys = []string{
	"method", "password", "token_endpoint", "client_id", "client_secret_file",
	"client_secret_env", "scope", "audience", "resource",
	"token_endpoint_auth_method", "token_cache", "dpop",
}

// ccEnvName is the syntax of a client_secret_env variable name.
var ccEnvName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ccConfig is a validated client_credentials section. It holds no secret,
// only where the secret is.
type ccConfig struct {
	mount      string
	where      string // "the credentials file <path> [<section>]"
	endpoint   *url.URL
	clientID   string
	secretFile string
	secretEnv  string
	scope      string
	audience   string
	resource   string
	authMethod string
	// cache is "disk" (the default) or "process"; see ccStoreFor.
	cache string
	// hasPassword records an ignored password key. Ordinary commands stay
	// quiet about it; `bd auth status` reports it.
	hasPassword bool
}

// ccSectionLabel names the file and section, never a value.
func ccSectionLabel(sec *configfile.CredentialsSection) string {
	return "the credentials file " + sec.Path + " [" + sec.Name + "]"
}

// keyLabel renders a key name for an error: a key is configuration, not a
// secret, but it is bounded and quoted like a method name.
func keyLabel(k string) string { return methodLabel(k) }

// parseClientCredentials validates a section whose method is
// client_credentials. Errors name the file, the section and the rule broken,
// never a value.
//
// where names the file and the section for errors (SectionRequest.Where);
// "" uses the section's own path and spelling.
func parseClientCredentials(sec *configfile.CredentialsSection, where string) (ccConfig, error) {
	if where == "" {
		where = ccSectionLabel(sec)
	}
	fail := func(format string, args ...any) (ccConfig, error) {
		return ccConfig{}, fmt.Errorf("%s: method client_credentials: %s", where, fmt.Sprintf(format, args...))
	}
	keys := sec.Keys
	if len(sec.CaseVariantKeys) > 0 {
		return fail("key names are lower case; %s is not a key this method reads", quoteKeys(sec.CaseVariantKeys))
	}
	if len(sec.DuplicateKeys) > 0 {
		return fail("%s is set more than once", quoteKeys(sec.DuplicateKeys))
	}
	if _, ok := keys["client_secret"]; ok {
		return fail("an inline client_secret is refused; reference the secret with client_secret_file or client_secret_env (an absolute path to a 0600 file, or the name of an environment variable)")
	}
	if _, ok := keys["issuer"]; ok {
		return fail("issuer discovery is not supported by this bd; set token_endpoint instead")
	}
	var unknown []string
	for k := range keys {
		if !slices.Contains(ccKeys, k) {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return fail("unknown key %s", quoteKeys(unknown))
	}

	cfg := ccConfig{mount: sec.NamedMount, where: where, authMethod: oauth.AuthClientSecretBasic, cache: "disk"}
	_, cfg.hasPassword = keys["password"]

	raw, ok := keys["token_endpoint"]
	if !ok || raw == "" {
		return fail("token_endpoint is required")
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil || !u.IsAbs() || u.Opaque != "" || u.Hostname() == "":
		return fail("token_endpoint is not an absolute https URL")
	case u.User != nil:
		return fail("token_endpoint must not carry userinfo")
	case u.Fragment != "" || u.RawFragment != "" || strings.Contains(raw, "#"):
		return fail("token_endpoint must not carry a fragment")
	case u.Scheme == "https":
	case u.Scheme == "http" && IsStrictLoopbackHost(u.Hostname()):
	case u.Scheme == "http":
		return fail("token_endpoint must be https (plain http only to a loopback host)")
	default:
		return fail("token_endpoint is not an absolute https URL")
	}
	cfg.endpoint = u

	cfg.clientID = keys["client_id"]
	if cfg.clientID == "" {
		return fail("client_id is required")
	}
	if strings.ContainsFunc(cfg.clientID, unicode.IsControl) {
		return fail("client_id contains a control character")
	}

	file, hasFile := keys["client_secret_file"]
	env, hasEnv := keys["client_secret_env"]
	switch {
	case hasFile && hasEnv:
		return fail("set only one of client_secret_file and client_secret_env")
	case !hasFile && !hasEnv:
		return fail("the client secret is required: set client_secret_file or client_secret_env")
	case hasFile:
		if !filepath.IsAbs(file) {
			return fail("client_secret_file must be an absolute path")
		}
		cfg.secretFile = file
	default:
		if !ccEnvName.MatchString(env) {
			return fail("client_secret_env must be an environment variable name ([A-Za-z_][A-Za-z0-9_]*)")
		}
		if admitted, _ := creds.AllowedProjectEnvKey(env); admitted {
			return fail("client_secret_env names %s, which a project .beads/.env may set; use a name a .beads/.env can never set, such as CI_BEADS_CLIENT_SECRET", keyLabel(env))
		}
		cfg.secretEnv = env
	}

	for _, k := range []string{"scope", "audience"} {
		if strings.ContainsFunc(keys[k], unicode.IsControl) {
			return fail("%s contains a control character", k)
		}
	}
	cfg.scope, cfg.audience = keys["scope"], keys["audience"]
	if r, ok := keys["resource"]; ok {
		ru, err := url.Parse(r)
		switch {
		case err != nil || !ru.IsAbs():
			return fail("resource is not an absolute URI")
		case ru.Fragment != "" || ru.RawFragment != "" || strings.Contains(r, "#"):
			return fail("resource must not carry a fragment")
		case strings.ContainsFunc(r, unicode.IsControl):
			return fail("resource contains a control character")
		}
		cfg.resource = r
	}

	if m, ok := keys["token_endpoint_auth_method"]; ok {
		switch m {
		case oauth.AuthClientSecretBasic, oauth.AuthClientSecretPost:
			cfg.authMethod = m
		case "private_key_jwt", "tls_client_auth":
			return fail("token_endpoint_auth_method %s is not supported by this bd", m)
		default:
			return fail("token_endpoint_auth_method must be client_secret_basic or client_secret_post")
		}
	}
	if c, ok := keys["token_cache"]; ok {
		if c != "disk" && c != "process" {
			return fail("token_cache must be disk or process")
		}
		cfg.cache = c
	}
	if d, ok := keys["dpop"]; ok && d != "never" {
		return fail("dpop must be never; this bd does not send DPoP proofs")
	}
	return cfg, nil
}

func quoteKeys(keys []string) string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = keyLabel(k)
	}
	return strings.Join(out, ", ")
}

// readSecret loads the client secret from its configured source and applies
// the content rules. The caller owns, and zeroes, the returned slice.
func (c ccConfig) readSecret() ([]byte, error) {
	var raw []byte
	var what string
	if c.secretFile != "" {
		what = "client_secret_file"
		b, err := readSecretFile(c.secretFile)
		if err != nil {
			return nil, c.secretFileErr(err)
		}
		raw = b
	} else {
		what = "client_secret_env " + c.secretEnv
		if err := c.checkSecretEnv(); err != nil {
			return nil, err
		}
		raw = []byte(getenv(c.secretEnv))
	}
	secret, problem := secretContent(raw)
	if problem != "" {
		clear(raw)
		return nil, fmt.Errorf("%s: method client_credentials: %s %s", c.where, what, problem)
	}
	return secret, nil
}

// checkSecretSource applies every rule readSecret applies to the secret's
// source without reading the secret: the file is opened and its descriptor
// checked, and the variable must be set and not from .beads/.env. The
// content rules need the content, so only readSecret applies them.
func (c ccConfig) checkSecretSource() error {
	if c.secretFile != "" {
		f, err := openCheckedSecretFile(c.secretFile)
		if err != nil {
			return c.secretFileErr(err)
		}
		_ = f.Close()
		return nil
	}
	return c.checkSecretEnv()
}

func (c ccConfig) secretFileErr(err error) error {
	return fmt.Errorf("%s: method client_credentials: client_secret_file: %w", c.where, err)
}

// checkSecretEnv requires the variable to be set and not imported from a
// project .beads/.env. It never returns the value.
func (c ccConfig) checkSecretEnv() error {
	if getenv(c.secretEnv) == "" {
		return fmt.Errorf("%s: method client_credentials: client_secret_env %s is not set", c.where, c.secretEnv)
	}
	if config.IsDotenvKey(c.secretEnv) {
		return fmt.Errorf("%s: method client_credentials: client_secret_env %s came from a project .beads/.env; set it in your own environment", c.where, c.secretEnv)
	}
	return nil
}

// secretContent trims one trailing LF or CRLF and refuses empty content,
// whitespace or control characters, and a curl header file. problem never
// holds a value.
func secretContent(raw []byte) (secret []byte, problem string) {
	switch {
	case len(raw) >= 2 && raw[len(raw)-2] == '\r' && raw[len(raw)-1] == '\n':
		raw = raw[:len(raw)-2]
	case len(raw) >= 1 && raw[len(raw)-1] == '\n':
		raw = raw[:len(raw)-1]
	}
	if len(raw) == 0 {
		return nil, "is empty"
	}
	if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
		return nil, "starts with a UTF-8 byte-order mark; save it without one"
	}
	if len(raw) >= len("authorization:") && strings.EqualFold(string(raw[:len("authorization:")]), "authorization:") {
		return nil, "holds an Authorization: header; this is a curl header file, put the bare secret in its own file"
	}
	if strings.ContainsFunc(string(raw), func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return nil, "holds whitespace or a control character; it must hold only the bare secret"
	}
	return raw, ""
}

// readSecretFile opens path and checks the opened file (fstat), so the file
// checked is the file read: a regular file owned by the euid that grants
// nothing to group or other (checkSecretFile, per platform).
func readSecretFile(path string) ([]byte, error) {
	f, err := openCheckedSecretFile(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	const maxSecretFile = 64 << 10
	buf, err := io.ReadAll(io.LimitReader(f, maxSecretFile+1))
	if err != nil {
		clear(buf)
		return nil, fmt.Errorf("cannot read %s", path)
	}
	if len(buf) > maxSecretFile {
		clear(buf)
		return nil, fmt.Errorf("%s is over %d bytes", path, maxSecretFile)
	}
	return buf, nil
}

// openCheckedSecretFile opens path without blocking and checks the opened
// descriptor: a regular file that checkSecretFile accepts. Nothing is read.
func openCheckedSecretFile(path string) (*os.File, error) {
	f, err := openSecretFile(path)
	if err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			return nil, fmt.Errorf("cannot open %s: %v", path, pe.Err)
		}
		return nil, fmt.Errorf("cannot open %s", path)
	}
	info, err := f.Stat()
	switch {
	case err != nil:
		err = fmt.Errorf("cannot stat %s", path)
	case !info.Mode().IsRegular():
		err = fmt.Errorf("%s is not a regular file", path)
	default:
		err = checkSecretFile(path, info)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// ccReuseFor is how long a token of the given lifetime is reused: its
// lifetime minus max(10 s, 10%), the margin capped at 60 s and at half the
// lifetime, and the whole capped at 24 h.
func ccReuseFor(lifetime time.Duration) time.Duration {
	margin := max(10*time.Second, lifetime/10)
	margin = min(margin, 60*time.Second, lifetime/2)
	return min(lifetime-margin, ccMaxReuse)
}

// ccKey identifies one configuration's tokens. The secret appears only as an
// HMAC, so a rotated secret is a different key. The HMAC key is the store's:
// the disk store's is per private dir (auth/cc/hmac.key), so every bd process
// computes the same key; the process store's is per process.
type ccKey struct {
	mount                                                            string
	issuer, endpoint, clientID, secretMAC, scope, audience, resource string
}

// sameSection reports whether k and o are the same section's configuration,
// whatever secret each was made with (bd auth logout).
func (k ccKey) sameSection(o ccKey) bool {
	k.secretMAC, o.secretMAC = "", ""
	return k == o
}

var ccProcessHMACKey = func() []byte {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		panic("crypto/rand: " + err.Error())
	}
	return k
}()

func (c ccConfig) key(secret, hmacKey []byte) ccKey {
	k := c.sectionKey()
	m := hmac.New(sha256.New, hmacKey)
	m.Write(secret)
	k.secretMAC = hex.EncodeToString(m.Sum(nil))
	return k
}

// sectionKey is c's key without a secret HMAC: what bd auth status and
// bd auth logout match disk entries on, since neither reads the secret.
func (c ccConfig) sectionKey() ccKey {
	return ccKey{
		mount:    c.mount,
		endpoint: c.endpoint.String(),
		clientID: c.clientID,
		scope:    c.scope,
		audience: c.audience,
		resource: c.resource,
	}
}

// ccToken is one minted access token and the end of its reuse window.
// issued and lifetime are what the disk cache records (issued_at,
// expires_in); reuseUntil is always issued + ccReuseFor(lifetime).
type ccToken struct {
	value      string
	reuseUntil time.Time
	issued     time.Time
	lifetime   time.Duration
}

// String never prints the token.
func (t ccToken) String() string {
	return "ccToken{value: " + secretState(t.value) + ", reuseUntil: " + t.reuseUntil.Format(time.RFC3339) + "}"
}

// GoString keeps %#v from printing the token.
func (t ccToken) GoString() string { return t.String() }

func secretState(v string) string {
	if v == "" {
		return "<empty>"
	}
	return "<redacted>"
}

// ccTokenStore is where minted tokens live between requests, and what makes a
// mint single-flight: the process store below, or the disk store
// (clientcreds_disk.go, token_cache = disk), which shares tokens across bd
// processes and uses the process store as its first level. A 401's
// compare-and-invalidate needs no key, so it is not a store method but
// ccInvalidateIf, which reaches both.
type ccTokenStore interface {
	// hmacKey keys the secret's HMAC in this store's ccKey.
	hmacKey() []byte
	// lock serializes mints for key until unlock is called.
	lock(ctx context.Context, key ccKey) (unlock func(), err error)
	// load returns key's token if it is still inside its reuse window.
	load(key ccKey, now time.Time) (ccToken, bool)
	save(key ccKey, tok ccToken)
}

var ccProcess = newCCProcessStore()

// ccProcessStore is one process's tokens. It also holds the process's disk
// stores (one per private dir) and which disk entry each token came from,
// so a test that replaces it starts a fresh "process".
type ccProcessStore struct {
	mu    sync.Mutex
	slots map[ccKey]*ccSlot
	// disks is the disk store per private dir, opened on first use.
	disks map[string]*ccDiskStore
	// fromDisk maps a disk entry to the token this process last read from
	// or wrote to it, for the 401 compare-and-invalidate.
	fromDisk map[ccDiskRef]string
	// stale holds the SHA-256 of every token a server refused, marked when
	// the 401 arrives, before the disk entry's lock is taken, so this process
	// never loads it from disk again: not while another process holds the
	// entry, and not after a delete that failed. A mark is dropped after
	// ccMaxReuse, which no token's reuse window outlasts.
	stale map[[sha256.Size]byte]time.Time
}

type ccSlot struct {
	sem chan struct{} // a one-slot semaphore: the mint lock
	tok ccToken
	ok  bool
	// failErr is the configuration's last final mint failure; it answers
	// for a new mint until failUntil (ccFailureHold), as long as the mint
	// would use the same token_endpoint_auth_method (failMethod), which the
	// cache key leaves out but which decides whether a mint succeeds.
	failErr    error
	failUntil  time.Time
	failMethod string
}

func newCCProcessStore() *ccProcessStore {
	return &ccProcessStore{slots: map[ccKey]*ccSlot{}, disks: map[string]*ccDiskStore{}, fromDisk: map[ccDiskRef]string{}, stale: map[[sha256.Size]byte]time.Time{}}
}

func (s *ccProcessStore) hmacKey() []byte { return ccProcessHMACKey }

func (s *ccProcessStore) slot(key ccKey) *ccSlot {
	s.mu.Lock()
	defer s.mu.Unlock()
	sl := s.slots[key]
	if sl == nil {
		sl = &ccSlot{sem: make(chan struct{}, 1)}
		s.slots[key] = sl
	}
	return sl
}

func (s *ccProcessStore) lock(ctx context.Context, key ccKey) (func(), error) {
	sl := s.slot(key)
	select {
	case sl.sem <- struct{}{}:
		return func() { <-sl.sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *ccProcessStore) load(key ccKey, now time.Time) (ccToken, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sl := s.slots[key]
	if sl == nil || !sl.ok || !now.Before(sl.tok.reuseUntil) {
		return ccToken{}, false
	}
	return sl.tok, true
}

func (s *ccProcessStore) save(key ccKey, tok ccToken) {
	sl := s.slot(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	sl.tok, sl.ok = tok, true
	sl.failErr, sl.failUntil, sl.failMethod = nil, time.Time{}, ""
}

// failure returns key's last final mint failure while it still answers for a
// new mint with authMethod, and when it stops.
func (s *ccProcessStore) failure(key ccKey, authMethod string, now time.Time) (error, time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sl := s.slots[key]
	if sl == nil || sl.failErr == nil || sl.failMethod != authMethod || !now.Before(sl.failUntil) {
		return nil, time.Time{}, false
	}
	return sl.failErr, sl.failUntil, true
}

// noteFailure records a final mint failure of key with authMethod, answering
// for its next mint until until.
func (s *ccProcessStore) noteFailure(key ccKey, authMethod string, err error, until time.Time) {
	sl := s.slot(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	sl.failErr, sl.failUntil, sl.failMethod = err, until, authMethod
}

// ccFailureHold is how long a final mint failure answers for its
// configuration's next mint: the endpoint's Retry-After when it sent a longer
// one, capped at ccFailureMaxHold, else ccFailureFloor.
func ccFailureHold(err error) time.Duration {
	var oe *oauth.Error
	if errors.As(err, &oe) && oe.RetryAfterPresent && oe.RetryAfter > ccFailureFloor {
		return min(oe.RetryAfter, ccFailureMaxHold)
	}
	return ccFailureFloor
}

func (s *ccProcessStore) holds(refused string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, sl := range s.slots {
		if key.mount == "" && sl.ok && sl.tok.value == refused {
			return true
		}
	}
	return refused == ""
}

func (s *ccProcessStore) invalidateIf(section *ccKey, refused string) {
	if refused == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, sl := range s.slots {
		if key.matchesSelection(section) && sl.ok && sl.tok.value == refused {
			sl.tok, sl.ok = ccToken{}, false
		}
	}
}

// dropSection forgets every token of key's section, whatever its secret
// HMAC (bd auth logout).
func (s *ccProcessStore) dropSection(key ccKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, sl := range s.slots {
		if k.sameSection(key) {
			sl.tok, sl.ok = ccToken{}, false
			sl.failErr, sl.failUntil = nil, time.Time{}
		}
	}
}

// markStale records a token a server refused, so this process never loads it
// from disk again. It keeps the token's SHA-256, never the token, and drops
// marks older than ccMaxReuse, so a long-lived process under persistent 401s
// holds at most a day of them.
func (s *ccProcessStore) markStale(tok string) {
	now := ccNow()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, at := range s.stale {
		if now.Sub(at) > ccMaxReuse {
			delete(s.stale, k)
		}
	}
	s.stale[sha256.Sum256([]byte(tok))] = now
}

func (s *ccProcessStore) isStale(tok string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.stale[sha256.Sum256([]byte(tok))]
	return ok
}

// noteDisk records that tok is the token in the disk entry ref.
func (s *ccProcessStore) noteDisk(ref ccDiskRef, tok string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fromDisk[ref] = tok
}

// takeDiskRefs removes and returns every disk entry this process last saw
// holding refused.
func (s *ccProcessStore) takeDiskRefs(section *ccKey, refused string) []ccDiskRef {
	s.mu.Lock()
	defer s.mu.Unlock()
	var refs []ccDiskRef
	for ref, tok := range s.fromDisk {
		if ref.key.matchesSelection(section) && tok == refused {
			refs = append(refs, ref)
			delete(s.fromDisk, ref)
		}
	}
	return refs
}

// ccInvalidateIf drops refused, a token a server just refused, from this
// process's cache and, under each entry's lock, from every disk entry that
// still holds it. It needs no key, so a 401 never re-reads the credentials
// file or the secret.
func ccInvalidateIf(ctx context.Context, refused string) { ccInvalidateSection(ctx, nil, refused) }

func (key ccKey) matchesSelection(section *ccKey) bool {
	if section == nil {
		return key.mount == ""
	}
	return key.sameSection(*section)
}

// ccInvalidateSection is ccInvalidateIf for one selection's entries: those of
// the named section section, or, with section nil, every unnamed one.
func ccInvalidateSection(ctx context.Context, section *ccKey, refused string) {
	if refused == "" {
		return
	}
	// Marked first: while this waits for an entry's lock, another provider
	// in this process must not load the refused token back from disk.
	ccProcess.markStale(refused)
	refs := ccProcess.takeDiskRefs(section, refused)
	ccProcess.invalidateIf(section, refused)
	for _, ref := range refs {
		ref.store.invalidateEntry(ctx, ref.name, refused)
	}
}

// resolveClientCredentials is the credentials-file rung for a
// client_credentials section: a cached token inside its reuse window, else
// one mint, single-flight per configuration.
func resolveClientCredentials(ctx context.Context, req SectionRequest) (creds.Credential, bool, error) {
	cfg, err := parseClientCredentials(req.Section, req.Where)
	if err != nil {
		return creds.Credential{}, true, err
	}
	secret, err := cfg.readSecret()
	if err != nil {
		return creds.Credential{}, true, err
	}
	defer clear(secret)
	store := ccStoreFor(cfg, req.Section)
	key := cfg.key(secret, store.hmacKey())
	credential := func(tok ccToken) creds.Credential {
		return creds.Credential{Value: tok.value, Kind: creds.KindIdentity, Expiry: tok.reuseUntil, Source: clientCredentialsSourceName}
	}
	if tok, ok := store.load(key, ccNow()); ok {
		return credential(tok), true, nil
	}
	unlock, err := store.lock(ctx, key)
	if err != nil {
		return creds.Credential{}, true, fmt.Errorf("%s: method client_credentials: %w", cfg.where, err)
	}
	defer unlock()
	if tok, ok := store.load(key, ccNow()); ok {
		return credential(tok), true, nil
	}
	// A mint that failed a moment ago answers for this one: a long-lived
	// process must not ask a failing or rate-limited endpoint once per
	// request (bd never spends a rate budget retrying in a loop).
	now := ccNow()
	if ferr, until, ok := ccProcess.failure(key, cfg.authMethod, now); ok {
		wait := (until.Sub(now) + time.Second - 1) / time.Second
		return creds.Credential{}, true, fmt.Errorf("%w (bd asks the token endpoint again in %ds)", ferr, wait)
	}
	tok, err := cfg.mint(ctx, secret)
	if err != nil {
		// The caller's own cancellation says nothing about the endpoint.
		if ctx.Err() == nil {
			ccProcess.noteFailure(key, cfg.authMethod, err, ccNow().Add(ccFailureHold(err)))
		}
		return creds.Credential{}, true, err
	}
	store.save(key, tok)
	return credential(tok), true, nil
}

// clientCredentialsMethod is method = client_credentials in the
// credentials-file rung's method registry (sectionMethods).
type clientCredentialsMethod struct{}

func init() { sectionMethods[methodClientCredentials] = clientCredentialsMethod{} }

// The optional sides the credentials-file rung and bd auth logout look for:
// a signature that drifts fails to compile here rather than going unseen.
var (
	_ SectionInvalidator = clientCredentialsMethod{}
	_ SectionLogout      = clientCredentialsMethod{}
	_ sectionTokenHolder = clientCredentialsMethod{}
)

// Resolve mints, or reuses, the section's access token.
func (clientCredentialsMethod) Resolve(ctx context.Context, req SectionRequest) (creds.Credential, bool, error) {
	return resolveClientCredentials(ctx, req)
}

// Describe reports the section's configuration for bd auth status from the
// same validation Resolve runs, so a refusal there is the refusal Resolve
// would fail on. It checks the secret's source (the file's descriptor, the
// variable's presence and provenance) but never reads the secret and never
// mints; the secret's content rules apply only when Resolve reads it.
func (clientCredentialsMethod) Describe(req SectionRequest) MethodStatus {
	st := MethodStatus{}
	cfg, err := parseClientCredentials(req.Section, req.Where)
	if err != nil {
		st.Err = err
		return st
	}
	st.Cache = ccDescribeCache(cfg, req.Section)
	add := func(name, value string) {
		if value != "" {
			st.Details = append(st.Details, MethodDetail{Name: name, Value: value})
		}
	}
	add("token_endpoint", endpointLabel(cfg.endpoint))
	if cfg.endpoint.RawQuery != "" {
		add("token_endpoint_query", "set (not shown)")
	}
	add("client_id", cfg.clientID)
	add("client_secret_file", cfg.secretFile)
	add("client_secret_env", cfg.secretEnv)
	add("scope", cfg.scope)
	add("audience", cfg.audience)
	add("resource", cfg.resource)
	add("token_endpoint_auth_method", cfg.authMethod)
	add("token_cache", cfg.cache)
	// The source is checked here; the content only when it is used, since
	// status never reads the secret.
	add("client_secret_content", "checked on use")
	st.Err = cfg.checkSecretSource()
	return st
}

// InvalidateIf drops a cached client_credentials token equal to refused
// (SectionInvalidator), in this process and on disk. It compares by value,
// so it reads no secret.
func (clientCredentialsMethod) InvalidateIf(ctx context.Context, _ SectionRequest, refused string) {
	ccInvalidateIf(ctx, refused)
}

// Logout forgets the section's tokens (SectionLogout): this process's, and
// every disk entry whose issuer, token endpoint, client id, scope, audience
// and resource match, whatever its secret HMAC, so entries minted with a
// secret that has since been rotated go too. It reads no secret and calls no
// token endpoint. removed counts the disk entries deleted.
func (clientCredentialsMethod) Logout(ctx context.Context, req SectionRequest) (removed int, err error) {
	cfg, err := parseClientCredentials(req.Section, req.Where)
	if err != nil {
		return 0, err
	}
	ccProcess.dropSection(cfg.sectionKey())
	return ccLogoutDisk(ctx, cfg, req.Section)
}

// holds reports whether a token equal to refused is cached, so the file rung
// can skip reading the credentials file after a 401 on another rung's token.
func (clientCredentialsMethod) holds(refused string) bool { return ccProcess.holds(refused) }

// mint requests one token: a 429 or 503 is retried once, only when its
// Retry-After is at most ccMaxRetryAfter; every other failure is final.
func (c ccConfig) mint(ctx context.Context, secret []byte) (ccToken, error) {
	hc, err := ccHTTPClient(c.endpoint)
	if err != nil {
		return ccToken{}, fmt.Errorf("%s: method client_credentials: the token endpoint's transport: %w", c.where, err)
	}
	form := url.Values{"grant_type": {"client_credentials"}}
	for k, v := range map[string]string{"scope": c.scope, "audience": c.audience, "resource": c.resource} {
		if v != "" {
			form.Set(k, v)
		}
	}
	req := oauth.TokenRequest{Endpoint: c.endpoint, AuthMethod: c.authMethod, ClientID: c.clientID, Secret: secret, Form: form}
	var tr oauth.TokenResponse
	var issued time.Time
	for attempt := 0; ; attempt++ {
		issued = ccNow()
		actx, cancel := context.WithTimeout(ctx, ccAttemptTimeout)
		tr, err = oauth.RequestToken(actx, hc, req)
		cancel()
		if err == nil {
			break
		}
		var oe *oauth.Error
		if errors.As(err, &oe) && (oe.HTTPStatus == http.StatusTooManyRequests || oe.HTTPStatus == http.StatusServiceUnavailable) {
			if attempt == 0 && oe.RetryAfterPresent && oe.RetryAfter <= ccMaxRetryAfter {
				if serr := ccSleep(ctx, oe.RetryAfter); serr != nil {
					return ccToken{}, fmt.Errorf("%s: method client_credentials: %w", c.where, serr)
				}
				continue
			}
			msg := "rate limited by " + oe.Endpoint
			if oe.RetryAfterPresent {
				msg += "; retry after " + strconv.FormatInt(int64((oe.RetryAfter+time.Second-1)/time.Second), 10) + "s"
			}
			// The cause stays reachable (errors.As), so the failure is held
			// for the endpoint's Retry-After (ccFailureHold).
			return ccToken{}, &ccError{msg: fmt.Sprintf("%s: method client_credentials: %s (HTTP %d)", c.where, msg, oe.HTTPStatus), err: err}
		}
		return ccToken{}, c.describe(err)
	}

	switch {
	case strings.EqualFold(tr.TokenType, "bearer"):
	case strings.EqualFold(tr.TokenType, "dpop"):
		return ccToken{}, fmt.Errorf("%s: method client_credentials: token endpoint %s issues DPoP-bound tokens; this bd cannot use them", c.where, endpointLabel(c.endpoint))
	default:
		return ccToken{}, fmt.Errorf("%s: method client_credentials: token endpoint %s answered token_type %s; only Bearer is supported", c.where, endpointLabel(c.endpoint), methodLabel(tr.TokenType))
	}
	if tr.ExpiresIn < 0 || tr.ExpiresIn > oauth.MaxExpiresIn {
		return ccToken{}, fmt.Errorf("%s: method client_credentials: token endpoint %s answered an expires_in outside 1..%d", c.where, endpointLabel(c.endpoint), oauth.MaxExpiresIn)
	}
	lifetime := ccDefaultLifetime
	if tr.ExpiresIn > 0 {
		lifetime = time.Duration(tr.ExpiresIn) * time.Second
	}
	c.warnNarrowerScope(tr.Scope)
	return ccToken{value: tr.AccessToken, reuseUntil: issued.Add(ccReuseFor(lifetime)), issued: issued, lifetime: lifetime}, nil
}

// describe turns a token-endpoint failure into an error naming the file, the
// section and the endpoint. *oauth.Error text never holds the secret or a
// token, and stays reachable with errors.As.
func (c ccConfig) describe(err error) error {
	var oe *oauth.Error
	if errors.As(err, &oe) && oe.Kind == oauth.KindOAuth {
		var b strings.Builder
		if oe.Code == "invalid_client" {
			fmt.Fprintf(&b, "client authentication failed at %s for client_id %s", oe.Endpoint, strconv.Quote(c.clientID))
		} else {
			code := oe.Code
			if code == "" {
				code = "an error"
			}
			fmt.Fprintf(&b, "token endpoint %s answered %s for client_id %s", oe.Endpoint, code, strconv.Quote(c.clientID))
		}
		fmt.Fprintf(&b, " (HTTP %d)", oe.HTTPStatus)
		if oe.Description != "" {
			b.WriteString(": " + oe.Description)
		}
		if oe.Withheld {
			b.WriteString("; the error text echoed a credential and was withheld")
		}
		return &ccError{msg: c.where + ": method client_credentials: " + b.String(), err: err}
	}
	return fmt.Errorf("%s: method client_credentials: %w", c.where, err)
}

// ccError is an error with its own text that still unwraps to the cause.
type ccError struct {
	msg string
	err error
}

func (e *ccError) Error() string { return e.msg }
func (e *ccError) Unwrap() error { return e.err }

// warnNarrowerScope warns once per process when the granted scope lacks some
// requested scope. An absent scope means "as requested" (RFC 6749 §5.1).
func (c ccConfig) warnNarrowerScope(granted string) {
	if granted == "" || c.scope == "" {
		return
	}
	have := strings.Fields(granted)
	var missing []string
	for _, s := range strings.Fields(c.scope) {
		if !slices.Contains(have, s) {
			missing = append(missing, s)
		}
	}
	if len(missing) == 0 {
		return
	}
	warnSectionOnce(c.where+" scope", fmt.Sprintf("Warning: %s: token endpoint %s granted less than the requested scope; missing: %s\n", c.where, endpointLabel(c.endpoint), strings.Join(missing, " ")))
}

// endpointLabel is scheme://host/path: never userinfo, query or fragment.
func endpointLabel(u *url.URL) string {
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}).String()
}

// PasswordPin authenticates a named static selection using the private
// credential key. Only explicit login may initialize that key. Never persist
// an unkeyed password verifier in the login book.
func (n NamedSection) PasswordPin(create bool) (string, error) {
	sec := n.req.Section
	dir, problem := ccCacheDir(sec.Path)
	unavailable := errors.New("cannot verify private credentials key")
	if problem != "" || n.plan.password == "" {
		return "", unavailable
	}
	if create {
		if ccProcess.diskStore(dir).key == nil {
			return "", unavailable
		}
	}
	if ccCheckDir(filepath.Dir(dir)) != "" || ccCheckDir(dir) != "" {
		return "", unavailable
	}
	key, problem, found := ccReadHMACKeyAt(filepath.Join(dir, "hmac.key"))
	if problem != "" || !found {
		return "", unavailable
	}
	defer clear(key)
	mac := hmac.New(sha256.New, key)
	_, _ = io.WriteString(mac, "bd remote password v1\x00"+sec.NamedMount+"\x00"+sec.Name+"\x00"+n.plan.password)
	return hex.EncodeToString(mac.Sum(nil)), nil
}
