package httpclient

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/steveyegge/beads/internal/atomicfile"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient/oauth"
	"github.com/steveyegge/beads/internal/lockfile"
)

// The client_credentials disk cache (token_cache = disk, the default): one
// minted token per configuration, shared by every bd process that uses the
// same credentials file, so many short bd processes mint about once per
// token lifetime instead of once each. The normative text is the "On disk"
// part of engdocs/design/oauth-client-credentials.md.
//
// Layout, under bd's private dir (the directory of the credentials file in
// use: BEADS_CREDENTIALS_FILE's, else ~/.config/beads, else %APPDATA%\beads):
//
//	auth/                 0700
//	auth/cc/              0700
//	auth/cc/hmac.key      0600, 32 random bytes, created O_CREAT|O_EXCL
//	auth/cc/<k>.json      0600, one entry, k = sha256 of the cache key
//	auth/cc/<k>.lock      the entry's advisory mint lock; never deleted
//
// Nothing here ever holds the client secret: the cache key carries only its
// HMAC, keyed by hmac.key.
//
// Every failure falls back to the process store with one warning per
// process; the disk cache never fails a command.

// ccDiskLockWait bounds the wait for an entry's lock: one full mint attempt,
// the 30 s request timeout plus the 5 s Retry-After allowance. On timeout,
// which only a hung holder causes, bd mints without the lock. A variable so
// a test can shorten it.
var ccDiskLockWait = ccAttemptTimeout + ccMaxRetryAfter

// ccDiskLockPoll is how often a waiter retries a busy lock.
var ccDiskLockPoll = 20 * time.Millisecond

// ccDiskCleanupAge is how long past its expiry an entry is kept before a
// writer deletes it.
const ccDiskCleanupAge = time.Hour

// ccDiskMaxEntry bounds an entry file read.
const ccDiskMaxEntry = 64 << 10

// ccHMACKeyRetries and ccHMACKeyRetryWait bound how long a process that lost
// the hmac.key creation race waits for the winner to finish writing it.
var (
	ccHMACKeyRetries   = 50
	ccHMACKeyRetryWait = 10 * time.Millisecond
)

// ccFstat stats an opened cache file; a test replaces it to fake an owner.
var ccFstat = func(f *os.File) (os.FileInfo, error) { return f.Stat() }

// ccEntryName matches an entry's file name.
var ccEntryName = regexp.MustCompile(`^[0-9a-f]{64}\.json$`)

// ccDiskRef names one entry of one disk store.
type ccDiskRef struct {
	store *ccDiskStore
	name  string // <k>.json
}

// ccEntry is one disk-cache entry. Every key field must match the current
// configuration for the entry to be used.
type ccEntry struct {
	AccessToken   string    `json:"access_token"` //nolint:gosec // G117: the disk-cache entry format; the token is stored 0600 by design (engdocs/design/oauth-client-credentials.md)
	IssuedAt      time.Time `json:"issued_at"`
	ExpiresIn     int64     `json:"expires_in"`
	ExpiresAt     time.Time `json:"expires_at"`
	Issuer        string    `json:"issuer"`
	TokenEndpoint string    `json:"token_endpoint"`
	ClientID      string    `json:"client_id"`
	Scope         string    `json:"scope"`
	Audience      string    `json:"audience"`
	Resource      string    `json:"resource"`
	SecretHMAC    string    `json:"secret_hmac"`
}

// String never prints the token.
func (e ccEntry) String() string {
	return "ccEntry{access_token: " + secretState(e.AccessToken) + ", expires_at: " + e.ExpiresAt.Format(time.RFC3339) + ", client_id: " + e.ClientID + "}"
}

// GoString keeps %#v from printing the token.
func (e ccEntry) GoString() string { return e.String() }

func (e ccEntry) key() ccKey {
	return ccKey{issuer: e.Issuer, endpoint: e.TokenEndpoint, clientID: e.ClientID, secretMAC: e.SecretHMAC, scope: e.Scope, audience: e.Audience, resource: e.Resource}
}

// valid reports whether the entry is well formed: a token, a lifetime in
// 1..oauth.MaxExpiresIn and an issue time.
func (e ccEntry) valid() bool {
	return e.AccessToken != "" && e.ExpiresIn >= 1 && e.ExpiresIn <= oauth.MaxExpiresIn && !e.IssuedAt.IsZero()
}

// token is the entry as a ccToken, its reuse window computed as for a fresh
// mint.
func (e ccEntry) token() ccToken {
	lifetime := time.Duration(e.ExpiresIn) * time.Second
	return ccToken{value: e.AccessToken, issued: e.IssuedAt, lifetime: lifetime, reuseUntil: e.IssuedAt.Add(ccReuseFor(lifetime))}
}

// usable reports whether the entry may be handed out at now. An issue time
// in the future (beyond a minute of clock step) is not trusted.
func (e ccEntry) usable(now time.Time) bool {
	return e.valid() && !e.IssuedAt.After(now.Add(time.Minute)) && now.Before(e.token().reuseUntil)
}

// ccEntryFileName is the entry file for key: sha256 of the whole key.
func ccEntryFileName(key ccKey) string {
	b, _ := json.Marshal([]string{key.issuer, key.endpoint, key.clientID, key.secretMAC, key.scope, key.audience, key.resource}) //nolint:errchkjson // a []string always marshals
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]) + ".json"
}

func ccLockFileName(entry string) string { return entry[:len(entry)-len(".json")] + ".lock" }

// ccCacheDir is <private dir>/auth/cc for the credentials file at path, or
// why the disk cache cannot be used for it.
func ccCacheDir(credentialsPath string) (string, string) {
	dir := filepath.Join(filepath.Dir(credentialsPath), "auth", "cc")
	if !filepath.IsAbs(credentialsPath) {
		return dir, "is not used because the credentials file path " + credentialsPath + " is relative"
	}
	if problem := ccPlatformProblem(filepath.Dir(credentialsPath)); problem != "" {
		return dir, problem
	}
	return dir, ""
}

// ccStoreFor picks the store for a configuration: the process store for
// token_cache = process, else the private dir's disk store, or the process
// store (with one warning) when the disk cache cannot be used.
func ccStoreFor(cfg ccConfig, sec *configfile.CredentialsSection) ccTokenStore {
	if cfg.cache != CacheDisk {
		return ccProcess
	}
	dir, problem := ccCacheDir(sec.Path)
	if problem != "" {
		ccWarnDisk(dir, problem)
		return ccProcess
	}
	d := ccProcess.diskStore(dir)
	if d.key == nil {
		return ccProcess // it never opened (warned)
	}
	// Once opened, the disk store stays the store even after a failure
	// turns its disk half off: its ccKey (its HMAC key) must not change
	// under a token this process already holds.
	return d
}

// ccWarnDisk warns once per process per cache directory that the disk cache
// is not used.
func ccWarnDisk(dir, problem string) {
	warnSectionOnce("cc-disk "+dir, fmt.Sprintf("Warning: the client_credentials token cache %s %s; bd keeps tokens in this process only.\n", dir, problem))
}

// diskStore returns the process's disk store for dir, opening it once.
func (s *ccProcessStore) diskStore(dir string) *ccDiskStore {
	s.mu.Lock()
	d := s.disks[dir]
	if d == nil {
		d = &ccDiskStore{mem: s, dir: dir}
		s.disks[dir] = d
	}
	s.mu.Unlock()
	d.once.Do(d.open)
	return d
}

// ccDiskStore is one private dir's auth/cc, with the process store as its
// first level.
type ccDiskStore struct {
	mem  *ccProcessStore
	dir  string
	once sync.Once
	key  []byte
	// failed turns the disk off for the rest of the process after a trust
	// or write failure (one warning, ccWarnDisk).
	failed atomic.Bool
}

// open creates auth/ and auth/cc/ (0700) if missing, checks both, and loads
// or creates hmac.key.
func (d *ccDiskStore) open() {
	auth := filepath.Dir(d.dir)
	for _, p := range []string{auth, d.dir} {
		if err := os.Mkdir(p, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			d.fail(fmt.Sprintf("cannot be created (%s)", ccErrText(err)))
			return
		}
		if problem := ccCheckDir(p); problem != "" {
			d.fail(problem)
			return
		}
	}
	key, problem := ccLoadHMACKey(d.dir)
	if problem != "" {
		d.fail(problem)
		return
	}
	d.key = key
}

// fail turns the disk store off for this process, warning once.
func (d *ccDiskStore) fail(problem string) {
	d.failed.Store(true)
	ccWarnDisk(d.dir, problem)
}

func (d *ccDiskStore) hmacKey() []byte { return d.key }

func (d *ccDiskStore) path(name string) string { return filepath.Join(d.dir, name) }

// lock takes the process's lock for key, then the entry's advisory file
// lock, waiting at most ccDiskLockWait for it; after that it returns without
// the file lock, so the caller mints anyway (one extra mint, not a stall).
func (d *ccDiskStore) lock(ctx context.Context, key ccKey) (func(), error) {
	unlockMem, err := d.mem.lock(ctx, key)
	if err != nil {
		return nil, err
	}
	if d.failed.Load() {
		return unlockMem, nil
	}
	f, err := d.lockFile(ctx, ccLockFileName(ccEntryFileName(key)), ccDiskLockWait, true)
	if err != nil {
		unlockMem()
		return nil, err
	}
	if f == nil {
		return unlockMem, nil
	}
	return func() {
		ccUnlock(f)
		unlockMem()
	}, nil
}

// lockFile opens name (creating it) and takes its exclusive advisory lock,
// retrying a busy lock until wait passes. It returns nil, nil when the lock
// was not taken (busy past wait, or the file cannot be opened); report turns
// an unusable lock file into the store's failure. Only ctx's end is an
// error.
func (d *ccDiskStore) lockFile(ctx context.Context, name string, wait time.Duration, report bool) (*os.File, error) {
	path := d.path(name)
	f, err := ccOpen(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		if report {
			d.fail(fmt.Sprintf("cannot be used: the lock file %s %s", name, ccOpenProblem(path, err)))
		}
		return nil, nil
	}
	deadline := time.Now().Add(wait)
	for {
		err := lockfile.FlockExclusiveNonBlocking(f)
		if err == nil {
			return f, nil
		}
		if !lockfile.IsLocked(err) || !time.Now().Before(deadline) {
			_ = f.Close()
			return nil, nil
		}
		t := time.NewTimer(ccDiskLockPoll)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			_ = f.Close()
			return nil, ctx.Err()
		}
	}
}

func ccUnlock(f *os.File) {
	_ = lockfile.FlockUnlock(f)
	_ = f.Close()
}

// load returns key's token from this process, else from its disk entry when
// that entry is trusted, matches key and is inside its reuse window.
func (d *ccDiskStore) load(key ccKey, now time.Time) (ccToken, bool) {
	if tok, ok := d.mem.load(key, now); ok {
		return tok, true
	}
	if d.failed.Load() {
		return ccToken{}, false
	}
	name := ccEntryFileName(key)
	e, problem, err := d.readEntry(name)
	switch {
	case problem != "":
		d.fail(problem)
		return ccToken{}, false
	case err != nil || e.key() != key || !e.usable(now):
		return ccToken{}, false
	}
	tok := e.token()
	d.mem.save(key, tok)
	d.mem.noteDisk(ccDiskRef{d, name}, tok.value)
	return tok, true
}

// save keeps tok in this process and writes its entry atomically (0600, a
// temporary file in auth/cc renamed over the entry), then deletes long-expired
// entries.
func (d *ccDiskStore) save(key ccKey, tok ccToken) {
	d.mem.save(key, tok)
	if d.failed.Load() {
		return
	}
	name := ccEntryFileName(key)
	e := ccEntry{
		AccessToken:   tok.value,
		IssuedAt:      tok.issued.UTC(),
		ExpiresIn:     int64(tok.lifetime / time.Second),
		ExpiresAt:     tok.issued.Add(tok.lifetime).UTC(),
		Issuer:        key.issuer,
		TokenEndpoint: key.endpoint,
		ClientID:      key.clientID,
		Scope:         key.scope,
		Audience:      key.audience,
		Resource:      key.resource,
		SecretHMAC:    key.secretMAC,
	}
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	defer clear(b)
	if err := atomicfile.WriteFile(d.path(name), b, 0o600); err != nil {
		d.fail("cannot be written (" + ccErrText(err) + ")")
		return
	}
	d.mem.noteDisk(ccDiskRef{d, name}, tok.value)
	d.cleanup(name, ccNow())
}

// cleanup deletes entries that expired more than ccDiskCleanupAge ago, each
// only while holding that entry's own lock (skipping it if busy), and never
// a .lock file: a lock file removed while another process holds or waits on
// it would let two processes lock different files for the same key. own is
// the entry the caller just wrote, under its lock.
func (d *ccDiskStore) cleanup(own string, now time.Time) {
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return
	}
	for _, de := range entries {
		name := de.Name()
		if name == own || !ccEntryName.MatchString(name) {
			continue
		}
		if e, problem, err := d.readEntry(name); problem != "" || err != nil || !ccLongExpired(e, now) {
			continue
		}
		f, _ := d.lockFile(context.Background(), ccLockFileName(name), 0, false)
		if f == nil {
			continue
		}
		if e, problem, err := d.readEntry(name); problem == "" && err == nil && ccLongExpired(e, now) {
			_ = os.Remove(d.path(name))
		}
		ccUnlock(f)
	}
}

func ccLongExpired(e ccEntry, now time.Time) bool {
	return !e.ExpiresAt.IsZero() && now.Sub(e.ExpiresAt) > ccDiskCleanupAge
}

// invalidateEntry is the disk half of the 401 compare-and-invalidate: under
// the entry's lock, delete it only if it still holds refused. A process that
// already replaced it is left alone, so a burst of 401s for one token mints
// once. If the lock stays busy past ccDiskLockWait the compare runs without
// it, as a mint would.
func (d *ccDiskStore) invalidateEntry(name, refused string) {
	if d.failed.Load() {
		return
	}
	f, _ := d.lockFile(context.Background(), ccLockFileName(name), ccDiskLockWait, false)
	if f != nil {
		defer ccUnlock(f)
	}
	if e, problem, err := d.readEntry(name); problem == "" && err == nil && e.AccessToken == refused {
		_ = os.Remove(d.path(name))
	}
}

// readEntry reads and parses one entry. problem is a trust failure (a
// symbolic link, another owner, group or other access, not a regular file),
// which turns the disk store off; err is a miss (absent, unreadable as JSON,
// malformed).
func (d *ccDiskStore) readEntry(name string) (ccEntry, string, error) {
	path := d.path(name)
	f, err := ccOpen(path, os.O_RDONLY, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ccEntry{}, "", err
		}
		return ccEntry{}, "cannot be used: the entry " + name + " " + ccOpenProblem(path, err), nil
	}
	defer func() { _ = f.Close() }()
	if problem := ccCheckFile(f, "the entry "+name); problem != "" {
		return ccEntry{}, problem, nil
	}
	b, err := io.ReadAll(io.LimitReader(f, ccDiskMaxEntry+1))
	defer clear(b)
	if err != nil || len(b) > ccDiskMaxEntry {
		return ccEntry{}, "", errors.New("unreadable entry")
	}
	var e ccEntry
	if err := json.Unmarshal(b, &e); err != nil || !e.valid() {
		return ccEntry{}, "", errors.New("malformed entry")
	}
	return e, "", nil
}

// ccCheckDir checks an auth directory on the descriptor opened without
// following a symbolic link: a directory, owned by the euid, no group or
// other access.
func ccCheckDir(path string) string {
	f, err := ccOpen(path, os.O_RDONLY, 0)
	if err != nil {
		return "cannot be used: " + path + " " + ccOpenProblem(path, err)
	}
	defer func() { _ = f.Close() }()
	info, err := ccFstat(f)
	switch {
	case err != nil:
		return "cannot be used: cannot stat " + path
	case !info.IsDir():
		return "cannot be used: " + path + " is not a directory"
	}
	if problem := ccOwnerProblem(info); problem != "" {
		return "cannot be used: " + path + " " + problem
	}
	return ""
}

// ccCheckFile checks an opened cache file: a regular file, owned by the
// euid, no group or other access. what names it in the problem.
func ccCheckFile(f *os.File, what string) string {
	info, err := ccFstat(f)
	switch {
	case err != nil:
		return "cannot be used: cannot stat " + what
	case !info.Mode().IsRegular():
		return "cannot be used: " + what + " is not a regular file"
	}
	if problem := ccOwnerProblem(info); problem != "" {
		return "cannot be used: " + what + " " + problem
	}
	return ""
}

// ccOpenProblem explains a failed open of path without a value.
func ccOpenProblem(path string, err error) string {
	if fi, lerr := os.Lstat(path); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "is a symbolic link"
	}
	return "cannot be opened (" + ccErrText(err) + ")"
}

// ccErrText is an error's cause without the path os errors repeat.
func ccErrText(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return le.Err.Error()
	}
	return err.Error()
}

// ccLoadHMACKey reads auth/cc/hmac.key, creating it with O_CREAT|O_EXCL when
// it is missing. A process that loses the creation race reads the winner's
// key, retrying briefly while the winner is still writing it.
func ccLoadHMACKey(dir string) ([]byte, string) {
	path := filepath.Join(dir, "hmac.key")
	for attempt := 0; attempt <= ccHMACKeyRetries; attempt++ {
		f, err := ccOpen(path, os.O_RDONLY, 0)
		if err == nil {
			key, problem, short := ccReadHMACKey(f)
			_ = f.Close()
			if !short {
				return key, problem
			}
			time.Sleep(ccHMACKeyRetryWait)
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, "cannot be used: hmac.key " + ccOpenProblem(path, err)
		}
		f, err = ccOpen(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue // lost the race: read the winner's key
		}
		if err != nil {
			return nil, "cannot be written (hmac.key: " + ccErrText(err) + ")"
		}
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			_ = f.Close()
			return nil, "cannot be used: no random source"
		}
		_, werr := f.Write(key)
		serr := f.Sync()
		cerr := f.Close()
		if err := errors.Join(werr, serr, cerr); err != nil {
			return nil, "cannot be written (hmac.key: " + ccErrText(err) + ")"
		}
		return key, ""
	}
	return nil, "cannot be used: " + path + " is shorter than 32 bytes; delete it so bd can create a new one"
}

// ccReadHMACKey reads an opened hmac.key. short reports a key still being
// written (fewer than 32 bytes), which the caller retries.
func ccReadHMACKey(f *os.File) (key []byte, problem string, short bool) {
	if problem := ccCheckFile(f, "hmac.key"); problem != "" {
		return nil, problem, false
	}
	b, err := io.ReadAll(io.LimitReader(f, 33))
	switch {
	case err != nil:
		return nil, "cannot be used: hmac.key cannot be read", false
	case len(b) < 32:
		return nil, "", true
	case len(b) > 32:
		return nil, "cannot be used: hmac.key is longer than 32 bytes", false
	}
	return b, "", false
}

// ccDescribeCache is the cache line of bd auth status. It never reads the
// secret, so it cannot compute the secret's HMAC and name the exact entry a
// request would use: it reports the entries whose configuration (issuer,
// token endpoint, client id, scope, audience, resource) matches the section,
// whatever secret they were minted with. It creates nothing.
func ccDescribeCache(cfg ccConfig, sec *configfile.CredentialsSection) *CacheStatus {
	if cfg.cache != CacheDisk {
		return &CacheStatus{Mode: CacheProcess, Detail: "token_cache = process: each bd process mints its own token and reuses it until shortly before it expires"}
	}
	refused := func(why string) *CacheStatus {
		return &CacheStatus{Mode: CacheProcess, State: "unknown", Detail: "the disk cache " + why + "; each bd process mints its own token"}
	}
	dir, problem := ccCacheDir(sec.Path)
	if problem != "" {
		return refused(dir + " " + problem)
	}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return &CacheStatus{Mode: CacheDisk, State: "miss", Detail: dir + ", created on first use"}
	}
	for _, p := range []string{filepath.Dir(dir), dir} {
		if problem := ccCheckDir(p); problem != "" {
			return refused(problem)
		}
	}
	if f, err := ccOpen(filepath.Join(dir, "hmac.key"), os.O_RDONLY, 0); err == nil {
		problem := ccCheckFile(f, "hmac.key")
		_ = f.Close()
		if problem != "" {
			return refused(dir + " " + problem)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return refused(dir + " cannot be used: hmac.key " + ccOpenProblem(filepath.Join(dir, "hmac.key"), err))
	}
	d := &ccDiskStore{dir: dir}
	want := cfg.sectionKey()
	now := ccNow()
	var found int
	var best *time.Time
	for _, name := range d.entryNames() {
		e, problem, err := d.readEntry(name)
		if problem != "" {
			return refused(dir + " " + problem)
		}
		if err != nil || !e.key().sameSection(want) {
			continue
		}
		found++
		if e.usable(now) {
			until := e.token().reuseUntil
			if best == nil || until.After(*best) {
				best = &until
			}
		}
	}
	st := &CacheStatus{Mode: CacheDisk, Detail: dir + ", shared by bd processes; entries are matched on the section's configuration, not on its secret, which bd auth status never reads"}
	switch {
	case best != nil:
		st.State, st.Expires = "fresh", best
	case found > 0:
		st.State = "expired"
	default:
		st.State = "miss"
	}
	return st
}

// entryNames lists the entry files in the store's directory.
func (d *ccDiskStore) entryNames() []string {
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, de := range entries {
		if ccEntryName.MatchString(de.Name()) {
			names = append(names, de.Name())
		}
	}
	return names
}

// ccLogoutDisk deletes every trusted disk entry of cfg's section whatever its
// secret HMAC, each under its lock, and returns how many it deleted. It
// creates nothing but lock files and never deletes one.
func ccLogoutDisk(cfg ccConfig, sec *configfile.CredentialsSection) int {
	dir, problem := ccCacheDir(sec.Path)
	if problem != "" || ccCheckDir(filepath.Dir(dir)) != "" || ccCheckDir(dir) != "" {
		return 0
	}
	d := &ccDiskStore{dir: dir}
	want := cfg.sectionKey()
	removed := 0
	for _, name := range d.entryNames() {
		if e, problem, err := d.readEntry(name); problem != "" || err != nil || !e.key().sameSection(want) {
			continue
		}
		f, _ := d.lockFile(context.Background(), ccLockFileName(name), ccDiskLockWait, false)
		if e, problem, err := d.readEntry(name); problem == "" && err == nil && e.key().sameSection(want) {
			if os.Remove(d.path(name)) == nil {
				removed++
			}
		}
		if f != nil {
			ccUnlock(f)
		}
	}
	return removed
}
