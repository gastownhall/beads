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
	"strings"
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
//	auth/.gitignore       "*", written whenever it is missing
//	auth/cc/hmac.key      0600, 32 random bytes, published whole (link)
//	auth/cc/<k>.json      0600, one entry, k = sha256 of the cache key
//	auth/cc/<k>.lock      the entry's advisory mint lock; never deleted
//
// Nothing here ever holds the client secret: the cache key carries only its
// HMAC, keyed by hmac.key.
//
// Every failure falls back to the process store with one warning per
// process; the disk cache never fails a command.

// ccDiskLockWait bounds the wait for an entry's lock: one full mint, its one
// retry included (two ccAttemptTimeout attempts and the ccMaxRetryAfter wait
// between them, 65 s), so a holder that is still minting normally finishes
// first, even when the endpoint is slow and rate limiting. On timeout, which
// only a hung holder causes, bd mints without the lock. A variable so a test
// can shorten it.
var ccDiskLockWait = 2*ccAttemptTimeout + ccMaxRetryAfter

// ccDiskLockPoll is how often a waiter retries a busy lock.
var ccDiskLockPoll = 20 * time.Millisecond

// ccDiskCleanupAge is how long past its expiry an entry is kept before a
// writer deletes it.
const ccDiskCleanupAge = time.Hour

// ccDiskMaxEntry bounds an entry file read.
const ccDiskMaxEntry = 64 << 10

// ccHMACKeyRetries and ccHMACKeyRetryWait bound how long a process that lost
// the hmac.key creation race waits for the winner to finish writing it. Only
// the fallback for a filesystem without hard links needs them: a linked key
// is whole the moment it exists.
var (
	ccHMACKeyRetries   = 50
	ccHMACKeyRetryWait = 10 * time.Millisecond
)

// Test seams: ccFstat stats an opened cache file (a test fakes an owner);
// ccLink publishes hmac.key (a test fakes a filesystem without hard links);
// ccRemove deletes an entry (a test fakes a delete Windows refuses);
// ccHMACKeyBeforePublish and ccCleanupLocked let a test interleave another
// process at the step that matters.
var (
	ccFstat                = func(f *os.File) (os.FileInfo, error) { return f.Stat() }
	ccLink                 = os.Link
	ccRemove               = os.Remove
	ccHMACKeyBeforePublish = func() {}
	ccCleanupLocked        = func(string) {}
)

// ccEntryName matches an entry's file name; ccTempName a temporary file
// atomicfile (an entry) or ccLoadHMACKey (a key) left behind by a crash.
var (
	ccEntryName = regexp.MustCompile(`^[0-9a-f]{64}\.json$`)
	ccTempName  = regexp.MustCompile(`^\.~([0-9a-f]{64}\.json|hmac\.key)\.`)
)

// ccDiskRef names one entry of one disk store.
type ccDiskRef struct {
	key   ccKey
	store *ccDiskStore
	name  string // <k>.json
}

// ccEntry is one disk-cache entry. Every key field must match the current
// configuration for the entry to be used.
type ccEntry struct {
	Mount         string    `json:"named_mount,omitempty"`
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
	return "ccEntry{access_token: " + secretState(e.AccessToken) + ", expires_at: " + e.ExpiresAt.Format(time.RFC3339) + "}"
}

// GoString keeps %#v from printing the token.
func (e ccEntry) GoString() string { return e.String() }

func (e ccEntry) key() ccKey {
	return ccKey{mount: e.Mount, issuer: e.Issuer, endpoint: e.TokenEndpoint, clientID: e.ClientID, secretMAC: e.SecretHMAC, scope: e.Scope, audience: e.Audience, resource: e.Resource}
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
	fields := []string{key.issuer, key.endpoint, key.clientID, key.secretMAC, key.scope, key.audience, key.resource}
	if key.mount != "" {
		fields = append(fields, key.mount)
	}
	b, _ := json.Marshal(fields) //nolint:errchkjson // a []string always marshals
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
	warnSectionOnce("cc-disk "+dir, fmt.Sprintf("Warning: the client_credentials token cache %s %s; bd keeps tokens in this process only (set token_cache = process in the section to do so without this warning).\n", dir, problem))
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

// open creates auth/ (with a .gitignore of "*") and auth/cc/ (0700) if
// missing, checks both, and loads or creates hmac.key.
func (d *ccDiskStore) open() {
	auth := filepath.Dir(d.dir)
	for _, p := range []string{auth, d.dir} {
		err := os.Mkdir(p, 0o700)
		if err != nil && !errors.Is(err, os.ErrExist) {
			d.fail(fmt.Sprintf("cannot be created (%s)", ccErrText(err)))
			return
		}
		if problem := ccCheckDir(p); problem != "" {
			d.fail(problem)
			return
		}
		if p == auth {
			// Keep tokens out of a repository the private dir sits in,
			// whenever the file is missing (an auth/ from an older bd, or
			// one whose .gitignore was deleted).
			gi := filepath.Join(auth, ".gitignore")
			if _, err := os.Lstat(gi); errors.Is(err, os.ErrNotExist) {
				_ = atomicfile.WriteFile(gi, []byte("*\n"), 0o600)
			}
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
// was not taken: busy past wait, or a lock file that cannot be opened or
// locked, which with report set turns the store off with one warning (busy
// never does). Only ctx's end is an error.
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
		if !lockfile.IsLocked(err) {
			_ = f.Close()
			if report {
				d.fail(fmt.Sprintf("cannot be used: the lock file %s cannot be locked (%s)", name, ccErrText(err)))
			}
			return nil, nil
		}
		if !time.Now().Before(deadline) {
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
// that entry is trusted, matches key, is inside its reuse window and does
// not hold a token this process saw refused.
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
	case err != nil || e.key() != key || !e.usable(now) || d.mem.isStale(e.AccessToken):
		return ccToken{}, false
	}
	tok := e.token()
	d.mem.save(key, tok)
	d.mem.noteDisk(ccDiskRef{key: key, store: d, name: name}, tok.value)
	return tok, true
}

// save keeps tok in this process and writes its entry atomically (0600, a
// temporary file in auth/cc renamed over the entry), then deletes long-expired
// entries and leftovers.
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
		Mount:         key.mount,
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
	d.mem.noteDisk(ccDiskRef{key: key, store: d, name: name}, tok.value)
	d.cleanup(name, ccNow())
}

// cleanup deletes entries that expired more than ccDiskCleanupAge ago, each
// only while holding that entry's own lock (skipping it if busy) and only if
// a re-read under the lock still finds it long expired; and temporary files
// a crash left behind, once they are as old. It never deletes a .lock file:
// one removed while another process holds or waits on it would let two
// processes lock different files for the same key. Untrusted or unreadable
// entries are skipped, as bd auth status skips them. own is the entry the
// caller just wrote, under its lock.
func (d *ccDiskStore) cleanup(own string, now time.Time) {
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return
	}
	for _, de := range entries {
		name := de.Name()
		if ccTempName.MatchString(name) {
			d.cleanupTemp(name)
			continue
		}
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
		ccCleanupLocked(name)
		if e, problem, err := d.readEntry(name); problem == "" && err == nil && ccLongExpired(e, now) {
			_ = ccRemove(d.path(name))
		}
		ccUnlock(f)
	}
}

// cleanupTemp deletes a temporary file left by a crashed writer: a regular
// file of ours, last written more than ccDiskCleanupAge ago (by the wall
// clock: a live writer renames or removes its file within seconds).
func (d *ccDiskStore) cleanupTemp(name string) {
	fi, err := os.Lstat(d.path(name))
	if err != nil || !fi.Mode().IsRegular() || ccOwnerProblem(fi) != "" || time.Since(fi.ModTime()) <= ccDiskCleanupAge {
		return
	}
	_ = os.Remove(d.path(name))
}

func ccLongExpired(e ccEntry, now time.Time) bool {
	return !e.ExpiresAt.IsZero() && now.Sub(e.ExpiresAt) > ccDiskCleanupAge
}

// invalidateEntry is the disk half of the 401 compare-and-invalidate: under
// the entry's lock, delete it only if it still holds refused. A process that
// already replaced it is left alone, so a burst of 401s for one token mints
// once. If the lock stays busy past ccDiskLockWait the compare runs without
// it, as a mint would. A delete that fails (Windows refuses one while another
// process reads the file) marks the token stale in this process, so it is
// never loaded from disk again here.
func (d *ccDiskStore) invalidateEntry(ctx context.Context, name, refused string) {
	if d.failed.Load() {
		return
	}
	f, err := d.lockFile(ctx, ccLockFileName(name), ccDiskLockWait, true)
	if err != nil {
		// The request gave up waiting for another process's lock. The
		// entry stays for that process to settle; this one already marked
		// the token stale (ccInvalidateIf), so it never loads it again.
		return
	}
	if f != nil {
		defer ccUnlock(f)
	}
	// A delete that fails leaves the entry, which this process never loads:
	// ccInvalidateIf marked the token stale before taking the lock.
	if e, problem, err := d.readEntry(name); problem == "" && err == nil && e.AccessToken == refused {
		_ = ccRemove(d.path(name))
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
	if fi, lerr := os.Lstat(path); lerr == nil && fi.Mode()&os.ModeIrregular != 0 {
		return "is a junction or another reparse point"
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

// ccLoadHMACKey reads auth/cc/hmac.key, creating it when it is missing.
//
// The key is published whole: 32 random bytes go to a fresh O_EXCL
// temporary file in auth/cc, are synced, and the file is hard-linked to
// hmac.key, which fails with EEXIST if another process published first; the
// loser then reads the winner's key. The temporary file is always removed.
// So hmac.key never exists short, and a short one is corruption, reported at
// once. Only where the filesystem has no hard links does bd create hmac.key
// directly with O_CREAT|O_EXCL, removing it again if the write fails, and
// there a race loser retries briefly on a short read.
func ccLoadHMACKey(dir string) ([]byte, string) {
	path := filepath.Join(dir, "hmac.key")
	if key, problem, found := ccReadHMACKeyAt(path); found {
		return key, problem
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, "cannot be used: no random source"
	}
	tmp, err := os.CreateTemp(dir, ".~hmac.key.")
	if err != nil {
		return nil, "cannot be written (hmac.key: " + ccErrText(err) + ")"
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := ccWriteKey(tmp, key); err != nil {
		return nil, "cannot be written (hmac.key: " + ccErrText(err) + ")"
	}
	ccHMACKeyBeforePublish()
	err = ccLink(tmp.Name(), path)
	switch {
	case err == nil:
		return key, ""
	case errors.Is(err, os.ErrExist):
		if key, problem, found := ccReadHMACKeyAt(path); found {
			return key, problem
		}
		return nil, "cannot be used: hmac.key vanished while it was read"
	case ccLinkUnsupported(err):
		return ccCreateHMACKeyDirect(path, key)
	default:
		return nil, "cannot be written (hmac.key: " + ccErrText(err) + ")"
	}
}

// ccWriteKey writes key to f, syncs and closes it.
func ccWriteKey(f *os.File, key []byte) error {
	_, werr := f.Write(key)
	serr := f.Sync()
	cerr := f.Close()
	return errors.Join(werr, serr, cerr)
}

// ccReadHMACKeyAt reads an existing hmac.key. found is false only when it
// does not exist. A key published by link is never short, so a short key is
// corruption and refused at once, except one written in the last few seconds:
// on a filesystem without hard links its creator (ccCreateHMACKeyDirect) may
// still be writing it, so that one is re-read briefly first.
func ccReadHMACKeyAt(path string) (key []byte, problem string, found bool) {
	for attempt := 0; ; attempt++ {
		f, err := ccOpen(path, os.O_RDONLY, 0)
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", false
		}
		if err != nil {
			return nil, "cannot be used: hmac.key " + ccOpenProblem(path, err), true
		}
		key, problem, short := ccReadHMACKey(f)
		fresh := short && ccJustWritten(f)
		_ = f.Close()
		switch {
		case !short:
			return key, problem, true
		case !fresh || attempt >= ccHMACKeyRetries:
			return nil, ccShortKeyProblem(path), true
		}
		time.Sleep(ccHMACKeyRetryWait)
	}
}

// ccHMACKeyFreshAge is how recently a short hmac.key must have been written
// to be waited on rather than refused.
const ccHMACKeyFreshAge = 5 * time.Second

// ccJustWritten reports whether f was modified within ccHMACKeyFreshAge (by
// the wall clock, either side, so a clock step cannot make it wait long).
func ccJustWritten(f *os.File) bool {
	info, err := ccFstat(f)
	if err != nil {
		return false
	}
	age := time.Since(info.ModTime())
	return age < ccHMACKeyFreshAge && age > -ccHMACKeyFreshAge
}

func ccShortKeyProblem(path string) string {
	return "cannot be used: " + path + " is shorter than 32 bytes; delete it so bd can create a new one"
}

// ccCreateHMACKeyDirect is the fallback for a filesystem without hard
// links: O_CREAT|O_EXCL on hmac.key itself. A failed write removes the file,
// so it cannot stick; a race loser retries briefly while the winner writes.
func ccCreateHMACKeyDirect(path string, key []byte) ([]byte, string) {
	for attempt := 0; attempt <= ccHMACKeyRetries; attempt++ {
		f, err := ccOpen(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			if err := ccWriteKey(f, key); err != nil {
				_ = os.Remove(path)
				return nil, "cannot be written (hmac.key: " + ccErrText(err) + ")"
			}
			return key, ""
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, "cannot be written (hmac.key: " + ccErrText(err) + ")"
		}
		f, err = ccOpen(path, os.O_RDONLY, 0)
		if errors.Is(err, os.ErrNotExist) {
			continue // the winner's write failed and it removed the file
		}
		if err != nil {
			return nil, "cannot be used: hmac.key " + ccOpenProblem(path, err)
		}
		winner, problem, short := ccReadHMACKey(f)
		_ = f.Close()
		if !short {
			return winner, problem
		}
		time.Sleep(ccHMACKeyRetryWait)
	}
	return nil, ccShortKeyProblem(path)
}

// ccReadHMACKey reads an opened hmac.key. short reports fewer than 32 bytes.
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

// ccDescribeCache is the cache line of bd auth status. It answers what a
// request would do, without creating anything:
//   - the directories and hmac.key get the checks a request gives them, and a
//     key a request would refuse (short, long) refuses here too;
//   - where a request would have to create auth/, auth/cc/ or hmac.key, the
//     deepest existing directory must be writable;
//   - it never reads the secret, so it cannot compute the secret's HMAC and
//     name the exact entry a request would use. It reports the entries whose
//     configuration (issuer, token endpoint, client id, scope, audience,
//     resource) matches the section, whatever secret they were minted with.
//     An untrusted entry is skipped and counted, not a refusal: it may be
//     another configuration's, which a request never reads.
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
	auth := filepath.Dir(dir)
	deepest := filepath.Dir(auth)
	for _, p := range []string{auth, dir} {
		if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
			break
		}
		if problem := ccCheckDir(p); problem != "" {
			return refused(problem)
		}
		deepest = p
	}
	keyPath := filepath.Join(dir, "hmac.key")
	_, problem, keyFound := ccReadHMACKeyAt(keyPath)
	if keyFound && problem != "" {
		return refused(dir + " " + problem)
	}
	if !keyFound && !ccDirWritable(deepest) {
		return refused(dir + " cannot be created (" + deepest + " is not writable)")
	}
	if deepest != dir {
		return &CacheStatus{Mode: CacheDisk, State: "miss", Detail: dir + ", created on first use"}
	}
	if !ccDirWritable(dir) {
		return refused(dir + " cannot be written")
	}
	d := &ccDiskStore{dir: dir}
	want := cfg.sectionKey()
	now := ccNow()
	var found, untrusted int
	var best *time.Time
	for _, name := range d.entryNames() {
		e, problem, err := d.readEntry(name)
		if problem != "" {
			untrusted++
			continue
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
	if untrusted > 0 {
		st.Detail += fmt.Sprintf("; %d untrusted entr%s skipped (a request that needs one keeps its token in the process)", untrusted, map[bool]string{true: "y", false: "ies"}[untrusted == 1])
	}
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

// ErrCacheNotCleared reports that a client_credentials logout dropped the
// process's tokens but could not clear bd's disk token cache.
var ErrCacheNotCleared = errors.New("bd's token cache was not cleared")

// ccLogoutDisk deletes every trusted disk entry of cfg's section whatever its
// secret HMAC, each under its lock, and returns how many it deleted. It
// creates nothing but lock files and never deletes one. A cache directory
// that does not exist, or a disk cache this configuration never uses (a
// relative credentials path, the Windows profile rule), holds nothing of
// bd's and is not an error. A directory bd cannot trust, an entry it cannot
// check (it may be this section's) or a failed delete is: the error says
// what was left, and nothing is changed or deleted that bd does not trust.
// The wait for an entry's lock ends with ctx (bd's first Ctrl-C), with what
// was deleted so far and ctx's error.
func ccLogoutDisk(ctx context.Context, cfg ccConfig, sec *configfile.CredentialsSection) (int, error) {
	dir, problem := ccCacheDir(sec.Path)
	if problem != "" {
		return 0, nil
	}
	for _, d := range []string{filepath.Dir(dir), dir} {
		if _, err := os.Lstat(d); errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		if problem := ccCheckDir(d); problem != "" {
			return 0, fmt.Errorf("the client_credentials token cache %s %s; its entries were not removed: %w", dir, problem, ErrCacheNotCleared)
		}
	}
	d := &ccDiskStore{dir: dir}
	want := cfg.sectionKey()
	removed, unchecked := 0, 0
	var firstProblem string
	var removeErr error
	for _, name := range d.entryNames() {
		e, problem, err := d.readEntry(name)
		if problem != "" {
			unchecked++
			if firstProblem == "" {
				firstProblem = problem
			}
			continue
		}
		if err != nil || !e.key().sameSection(want) {
			continue
		}
		f, err := d.lockFile(ctx, ccLockFileName(name), ccDiskLockWait, true)
		if err != nil {
			return removed, err
		}
		if e, problem, err := d.readEntry(name); problem == "" && err == nil && e.key().sameSection(want) {
			if err := ccRemove(d.path(name)); err != nil {
				if removeErr == nil {
					removeErr = fmt.Errorf("the client_credentials token cache %s: entry %s could not be removed (%s): %w", dir, name, ccErrText(err), ErrCacheNotCleared)
				}
			} else {
				removed++
			}
		}
		if f != nil {
			ccUnlock(f)
		}
	}
	if removeErr != nil {
		return removed, removeErr
	}
	if unchecked > 0 {
		return removed, fmt.Errorf("the client_credentials token cache %s: %d entries could not be checked and were not removed (the first %s); removed %d of this section's: %w", dir, unchecked, strings.TrimPrefix(firstProblem, "cannot be used: "), removed, ErrCacheNotCleared)
	}
	return removed, nil
}
