package httpclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/atomicfile"
	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// ContextCacheTTLEnv sets how long one bd process may take the server's
// context document (GET /v0/beads/context) from what an earlier process with
// the same server, project and credential read: a Go duration ("30s") or a
// number of seconds ("30"), or "0"/"off" to read it in every process. An
// unparseable or negative value turns the cache off; a value above
// MaxContextCacheTTL is held to it.
const ContextCacheTTLEnv = "BEADS_HTTP_CONTEXT_CACHE_TTL"

// DefaultContextCacheTTL bounds how stale a cached context can be.
//
// The document changes only when the server is redeployed or recomposed: its
// bd version, wire revision, schema version and capability list move with a
// release, and its project identity with a re-pointed URL. The gates re-check
// version and project on every borrowed copy; no refusal and no silent
// capability is decided from one (servesCapability), and the template guard a
// borrowed copy skips is backed by a member an older server refuses
// (wire.UpdateFlags.AllowTemplateExplicit). What this bounds is what remains:
// how long a server that DROPPED a capability can be sent a request naming a
// member or route it gates — which it refuses, failing that command visibly
// and dropping the entry — and how long a route or encoding choice whose
// absence only selects the older, still-working leg (wire.ContextCache lists
// them) can take that leg for a server that has since gained the capability. Thirty
// seconds keeps that window to a rollout's own length while collapsing a busy
// city's one-read-per-process into about one read per half minute per caller.
const DefaultContextCacheTTL = 30 * time.Second

// MaxContextCacheTTL caps ContextCacheTTLEnv. Entries are pruned only after a
// store, so an unbounded TTL would make one entry the answer for as long as
// nothing refreshed it.
const MaxContextCacheTTL = 10 * time.Minute

// contextCacheTTLJitter spreads each process's TTL by up to this fraction
// either way, so the processes of a busy city that borrowed one entry do not
// all come back to the server in the same instant when it ages out.
const contextCacheTTLJitter = 0.15

// contextCacheMaxAge is how old an entry file may be before a store prunes it.
// Entries are keyed by credential, so a rotated token leaves its old entry
// behind; this keeps the directory from growing with every rotation.
const contextCacheMaxAge = 24 * time.Hour

// contextCacheMaxFileSize bounds what Load reads from one entry. A context
// document is a few KiB; anything near this is not one of ours.
const contextCacheMaxFileSize = 1 << 20

// diskContextCache is wire.ContextCache as one small file per (protocol,
// server URL, pinned project, credential identity) under the user cache
// directory. The identity is a digest the credential provider computed
// (wire.CredentialIdentifier) and is only ever hashed again into the file
// name; no credential reaches the disk.
//
// The directory is private to the user (0700, owned by the effective uid; a
// looser one is tightened, and one that cannot be is not used), and an entry
// is read only if it is a regular file, not a symlink, owned by the effective
// uid, with no group or other permission bits, and at most
// contextCacheMaxFileSize long (readPrivateCacheFile). A shared or
// pre-created cache directory therefore cannot plant capabilities.
type diskContextCache struct {
	dir       string
	protocol  string
	url       string
	projectID string
	ttl       time.Duration
	now       func() time.Time
}

type contextCacheEntry struct {
	URL       string                 `json:"url"`
	ProjectID string                 `json:"project_id"`
	CheckedAt time.Time              `json:"checked_at"`
	Context   apigen.ContextResponse `json:"context"`
}

var _ wire.ContextCache = (*diskContextCache)(nil)

// newContextCache returns the cache for target, or nil when the target has no
// project pin, the TTL is off, or there is no user cache directory. The pin is
// required for the same reason the policy cache requires it: the handshake's
// identity gate is what a cached body is re-checked against.
func newContextCache(target Target) *diskContextCache {
	if target.BaseURL == nil || target.ExpectProjectID == "" {
		return nil
	}
	ttl := contextCacheTTL()
	if ttl <= 0 {
		return nil
	}
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		return nil
	}
	return &diskContextCache{
		dir:      filepath.Join(dir, "beads", "http-context"),
		protocol: target.Protocol,
		// Redacted: userinfo is refused at the target already, and this
		// string is written to the entry.
		url:       target.BaseURL.Redacted(),
		projectID: target.ExpectProjectID,
		ttl:       jitterContextCacheTTL(ttl, rand.Float64()), //nolint:gosec // G404: TTL jitter spreads expiries; it needs no crypto rand
		now:       time.Now,
	}
}

// contextCacheTTL parses ContextCacheTTLEnv: 0 means off.
func contextCacheTTL() time.Duration {
	d, err := parseDurationKnob(os.Getenv(ContextCacheTTLEnv), DefaultContextCacheTTL)
	if err != nil {
		return 0
	}
	return min(d, MaxContextCacheTTL)
}

// errBadDurationKnob is parseDurationKnob's refusal of a value it cannot read.
var errBadDurationKnob = errors.New("want a non-negative duration such as 30s or 30, or off")

// parseDurationKnob reads one of this package's duration knobs: a Go duration
// ("30s", "5m") or a number of seconds ("30"), "off" for 0, and empty for
// def. A negative or unparseable value is errBadDurationKnob; each caller decides
// what that means (the caches turn themselves off, a dial refuses).
func parseDurationKnob(raw string, def time.Duration) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def, nil
	}
	if strings.EqualFold(raw, "off") {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		d, err = time.ParseDuration(raw + "s")
	}
	if err != nil || d < 0 {
		return 0, errBadDurationKnob
	}
	return d, nil
}

// jitterContextCacheTTL spreads ttl by up to contextCacheTTLJitter either way
// for a draw u in [0, 1), and holds the result to MaxContextCacheTTL.
func jitterContextCacheTTL(ttl time.Duration, u float64) time.Duration {
	factor := 1 - contextCacheTTLJitter + 2*contextCacheTTLJitter*u
	return min(time.Duration(float64(ttl)*factor), MaxContextCacheTTL)
}

func (c *diskContextCache) path(identity string) string {
	sum := sha256.Sum256([]byte(c.protocol + "\x00" + c.url + "\x00" + c.projectID + "\x00" + identity))
	return filepath.Join(c.dir, hex.EncodeToString(sum[:16])+".json")
}

// Load returns the cached body while it is fresh. An entry written in the
// future (a clock that stepped back) is not trusted, and neither is one for
// another URL or project (a hash collision, or a file renamed into place).
func (c *diskContextCache) Load(identity string) (apigen.ContextResponse, bool) {
	if ensurePrivateCacheDir(c.dir, false) != nil {
		return apigen.ContextResponse{}, false
	}
	raw, err := readPrivateCacheFile(c.path(identity), contextCacheMaxFileSize)
	if err != nil {
		return apigen.ContextResponse{}, false
	}
	var e contextCacheEntry
	if json.Unmarshal(raw, &e) != nil || e.URL != c.url || e.ProjectID != c.projectID {
		return apigen.ContextResponse{}, false
	}
	age := c.now().Sub(e.CheckedAt)
	if age < 0 || age >= c.ttl {
		return apigen.ContextResponse{}, false
	}
	return e.Context, true
}

// Store records a body this process read and gated. It is best effort: a
// cache that cannot be written only costs the next process a read. The write
// is atomic (temp file and rename), so a concurrent Load sees the old entry
// or the new one, never part of either.
func (c *diskContextCache) Store(identity string, body apigen.ContextResponse) {
	raw, err := json.Marshal(contextCacheEntry{URL: c.url, ProjectID: c.projectID, CheckedAt: c.now().UTC(), Context: body})
	if err != nil {
		return
	}
	if ensurePrivateCacheDir(c.dir, true) != nil {
		return
	}
	if atomicfile.WriteFile(c.path(identity), raw, 0o600) == nil {
		c.maybePrune()
	}
}

// Invalidate drops the entry, so the next process reads the server.
func (c *diskContextCache) Invalidate(identity string) {
	_ = os.Remove(c.path(identity))
}

// contextCachePruneEvery is how often, at most, a store scans the directory
// for entries to prune. A provider that mints a fresh token per process
// stores on every run, and a scan per store would make each of those runs
// read the whole directory.
const contextCachePruneEvery = time.Hour

// contextCacheMaxEntries caps the directory. A prune that finds more removes
// the oldest until this many remain, so a stream of one-shot credentials
// cannot grow it without bound between the hourly scans' age cutoffs.
const contextCacheMaxEntries = 256

// contextCachePruneStamp is the file whose mtime records the last prune.
const contextCachePruneStamp = ".pruned"

// maybePrune prunes when the last prune (by any process) is older than
// contextCachePruneEvery.
func (c *diskContextCache) maybePrune() {
	stamp := filepath.Join(c.dir, contextCachePruneStamp)
	now := c.now()
	if info, err := os.Lstat(stamp); err == nil && info.Mode().IsRegular() {
		if age := now.Sub(info.ModTime()); age >= 0 && age < contextCachePruneEvery {
			return
		}
	}
	if atomicfile.WriteFile(stamp, nil, 0o600) == nil {
		_ = os.Chtimes(stamp, now, now)
	}
	c.prune()
}

// prune removes entries nobody has refreshed for contextCacheMaxAge, then the
// oldest of what remains beyond contextCacheMaxEntries. A temp file a store
// left behind (atomicfile's ".~" prefix; the store died before its rename)
// is removed at the same age and never counts toward the cap.
func (c *diskContextCache) prune() {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	type aged struct {
		name string
		mod  time.Time
	}
	var kept []aged
	cutoff := c.now().Add(-contextCacheMaxAge)
	for _, entry := range entries {
		leftover := strings.HasPrefix(entry.Name(), ".~")
		if !entry.Type().IsRegular() || (!leftover && !strings.HasSuffix(entry.Name(), ".json")) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(c.dir, entry.Name()))
			continue
		}
		if leftover {
			continue
		}
		kept = append(kept, aged{entry.Name(), info.ModTime()})
	}
	if len(kept) <= contextCacheMaxEntries {
		return
	}
	slices.SortFunc(kept, func(a, b aged) int { return a.mod.Compare(b.mod) })
	for _, e := range kept[:len(kept)-contextCacheMaxEntries] {
		_ = os.Remove(filepath.Join(c.dir, e.name))
	}
}

// contextCacheUser is the optional transport half a store attaches its
// context cache through; *wire.Client (and so *Conn) implements it.
type contextCacheUser interface {
	UseContextCache(wire.ContextCache)
}

// liveContextReader is the optional transport half that answers the context
// from the server rather than from the cross-process cache.
type liveContextReader interface {
	LiveServerContext(ctx context.Context) (*apigen.ContextResponse, error)
}

// contextCacheInvalidator is the optional transport half that drops a cached
// context the store has just found wanting. It dials nothing and never calls
// the credential provider.
type contextCacheInvalidator interface {
	InvalidateContextCache() bool
}

// handshakeMemo is the optional transport half that holds the handshake for
// the connection (*wire.Client, and so *Conn). A Store whose transport has one
// reads it rather than a copy of its own (Store.snapshot), and asks it whether
// the snapshot is borrowed from the cross-process cache.
type handshakeMemo interface {
	ServerContext(ctx context.Context) (*apigen.ContextResponse, error)
	HandshakeContext(ctx context.Context) (res *apigen.ContextResponse, borrowed bool, err error)
	HeldServerContext() (res *apigen.ContextResponse, borrowed bool)
}

// silentCapabilities are the capabilities whose ABSENCE an older server does
// not refuse: each one changes what an accepted request does, not whether it
// is accepted, so a server that lacks it answers 2xx and quietly does the
// older thing. Acting on a borrowed snapshot that advertises one would let a
// server rolled back within the context cache's TTL do that older thing with
// no error on either side:
//
//   - issues.delete.containmentCascade: an older server reads the same
//     `cascade` member as "delete every transitive dependent";
//   - issues.sweep.retainedTypes: an older server's plain sweep deletes the
//     rows of a retained type with no tombstone;
//   - issues.create.defaultPriority: an older server stores P0 for an absent
//     priority.
//
// So a decision on one of them is never taken from a borrowed snapshot: it
// re-reads the server first (Store.servesCapability).
//
// issues.update.allowTemplate is silent in the same way (a server without it
// has no template guard and applies an update to a template), but it is
// answered from a borrowed snapshot on purpose, because every update asks it
// and a re-read there would cost every warm `bd update` a context read.
// Instead, an update whose template guard was skipped on a BORROWED "present"
// sends `allow_template: false` explicitly
// (wire.UpdateFlags.AllowTemplateExplicit): a server with the guard reads
// that as absent, and one without it refuses the member as unknown, which
// fails the update visibly and drops the cached entry. A borrowed "absent"
// answers a plain update (the client then runs the guard itself on a
// pre-read, as a guarding server would), but not a stand-down
// (AllowTemplate): stripping it is confirmed live first (toRefuse), since a
// server that gained the token would refuse the stripped edit.
//
// Every other capability is either a refusal when absent, or a member left
// off the wire when absent that a newer server would read differently
// (issues.sweep.liveDependents), each confirmed live first (toRefuse), or a
// route or encoding choice whose stale "present" the server refuses visibly
// and whose stale "absent" takes a leg every server serves (toChooseRoute).
var silentCapabilities = map[string]bool{
	wire.CapDeleteContainmentCascade:    true,
	wire.CapSweepRetainedTypes:          true,
	wire.CapIssuesCreateDefaultPriority: true,
}

// capabilityUse says what a capability check is for, which decides whether a
// borrowed snapshot may answer it.
type capabilityUse int

const (
	// toChooseRoute picks between two routes or encodings that both work on a
	// server without the capability (a fast leg and the one this client has
	// always taken), and nothing refuses on "absent". A borrowed "absent"
	// takes the always-working leg; a borrowed "present" that no longer holds
	// is refused by the server visibly (confirmRouteServed for a route).
	toChooseRoute capabilityUse = iota
	// toRefuse precedes anything that refuses, or keeps a client-side refusal,
	// when the capability is absent — including a refusal a caller outside
	// this package makes from a prober's false — and anything that, on
	// "absent", changes the request in a way a server that has the capability
	// reads differently from what the caller meant (a stripped template
	// stand-down, an omitted protect_live_dependents). A borrowed "absent" is
	// re-read live first: a server may have gained it since another process
	// read the copy.
	toRefuse
)

// servesCapability reports whether the server advertises token. It is the one
// place a capability decision is read from the handshake, and it applies the
// rules for a snapshot borrowed from the cross-process context cache
// (wire.ContextCache):
//
//   - a silent capability (silentCapabilities) is never answered from a
//     borrowed snapshot, present or absent;
//   - an absent capability that is about to be refused (toRefuse) is
//     confirmed by the server first;
//   - anything else is answered from the snapshot in hand.
//
// A re-read is LiveHandshake's: it replaces the borrowed snapshot on the
// connection (and refreshes the cache), so a process pays it at most once and
// every later check, in any store on the connection, answers from the live
// copy. It returns the handshake's error rather than reading a failure as
// "not served".
func (s *Store) servesCapability(ctx context.Context, token string, use capabilityUse) (bool, error) {
	served, _, err := s.servesCapabilityFrom(ctx, token, use)
	return served, err
}

// servesCapabilityFrom is servesCapability that also reports whether the
// answer was taken from a borrowed snapshot (no live read confirmed it), for
// a caller that has to make a stale answer visible to the server
// (applyTemplateGuardForServer).
func (s *Store) servesCapabilityFrom(ctx context.Context, token string, use capabilityUse) (served, borrowed bool, err error) {
	snap, borrowed, err := s.snapshotOrigin(ctx)
	if err != nil {
		return false, false, err
	}
	served = snap != nil && slices.Contains(snap.Capabilities, token)
	if !borrowed {
		return served, false, nil
	}
	if !silentCapabilities[token] && (served || use != toRefuse) {
		return served, true, nil
	}
	if snap, err = s.liveSnapshot(ctx); err != nil {
		return false, false, err
	}
	return snap != nil && slices.Contains(snap.Capabilities, token), false, nil
}

// requireCapability is servesCapability for a refusal: nil when the server
// advertises token, and the typed capability refusal (unsupportedCapability)
// naming op when it does not — after a borrowed snapshot has been confirmed
// against the server.
func (s *Store) requireCapability(ctx context.Context, op, token string) error {
	served, err := s.servesCapability(ctx, token, toRefuse)
	if err != nil {
		return err
	}
	if !served {
		return s.unsupportedCapability(op, token)
	}
	return nil
}

// confirmRouteServed is what a route chosen because the snapshot advertised
// token does with its own answer. A 404 from such a route while the snapshot
// is borrowed may mean the server was rolled back under the copy and no
// longer has the route — bd serve answers an unrouted path with the same
// coded not_found as a missing row (wire.contextChangeSignal) — so the server
// is re-read once. If the server (as last read live) no longer advertises
// token, the answer is the typed capability refusal for op rather than a
// "not found" that would repeat in every process for the cache's TTL; the
// re-read has already replaced the cached entry. Any other outcome returns
// err unchanged.
//
// The snapshot and whether it is borrowed are read together
// (snapshotOrigin), so a live re-read another goroutine made since the route
// was chosen is used rather than missed.
func (s *Store) confirmRouteServed(ctx context.Context, err error, op, token string) error {
	var prob *wire.ProblemError
	if err == nil || !errors.As(err, &prob) || prob.Status != http.StatusNotFound || s.memo() == nil {
		return err
	}
	snap, borrowed, snapErr := s.snapshotOrigin(ctx)
	if snapErr != nil {
		return err
	}
	if borrowed {
		if snap, snapErr = s.liveSnapshot(ctx); snapErr != nil {
			return err
		}
	}
	if snap == nil || slices.Contains(snap.Capabilities, token) {
		return err
	}
	return s.unsupportedCapability(op, token)
}
