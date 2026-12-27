package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/steveyegge/beads/internal/atomicfile"
	"github.com/steveyegge/beads/internal/config"
)

// A named login's bearer (bd remote login --provider bearer, --with-token,
// --token-file) is kept at rest in the OS keychain when one answers, and
// otherwise in bd's private file store: owner-only files beside the login
// book. Headless Linux without a D-Bus Secret Service, CI, containers, SSH
// sessions, a locked or non-interactive macOS keychain and a Windows session
// without the Credential Manager all land in the file store. No keychain call
// can hang bd or wait on a prompt: each one has keychainTimeout to answer, one
// that does not is treated as unavailable, and after the first keychain
// failure of a process bd does not ask the keychain again until the next
// command.

// errSecretNotFound reports that a store holds no secret for a key.
var errSecretNotFound = errors.New("no saved secret")

// errKeychainTimeout reports a keychain call that did not answer within
// keychainTimeout, as a locked keychain waiting on a prompt would not.
var errKeychainTimeout = errors.New("the OS keychain did not answer in time")

// errNoSessionBus reports that no D-Bus session bus can be found without
// launching one, so the Secret Service is not asked (keychainReachable).
var errNoSessionBus = errors.New("no D-Bus session bus")

// errKeychainFailed reports a keychain call that panicked inside go-keyring or
// its D-Bus library, on data or an event from the session bus.
var errKeychainFailed = errors.New("the OS keychain call failed")

// errKeychainNotSaved and errKeychainNotRemoved report a keychain Set or
// Delete that returned success while its read back did not confirm it: the
// read back found otherwise (go-keyring v0.2.9 treats a dismissed prompt as
// success; KWallet answers a cancel with Completed(true)), or failed. The
// keychain may hold the login either way.
var (
	errKeychainNotSaved   = errors.New("the OS keychain did not confirm the save")
	errKeychainNotRemoved = errors.New("the OS keychain did not confirm the removal")
)

// errKeychainNotAsked reports a call that did not reach the keychain, because
// an earlier call in the same command failed (layeredStore.ask).
var errKeychainNotAsked = errors.New("bd did not ask the OS keychain again after it failed earlier in this command")

// secretStore holds named logins' bearers at rest, keyed by (service,
// account). Implementations never put a secret in an error.
type secretStore interface {
	Get(service, account string) (string, error)
	Set(service, account, secret string) error
	Delete(service, account string) error
}

// Where a named login's bearer is kept, as the login book records it
// (remoteAccount.Store). A login recorded before bd recorded this reads as
// neither.
const (
	inKeychain  = "keychain"
	inFileStore = "file"
)

// bearerVault is where named logins' bearers are kept: a secretStore that
// also says where it saved a secret, and reads one from where the login book
// says it is.
type bearerVault interface {
	secretStore
	Save(service, account, secret string) (where string, err error)
	Load(where, service, account string) (string, error)
}

// keychainStore is the OS keychain through go-keyring: the macOS Keychain
// (through /usr/bin/security), the freedesktop Secret Service over D-Bus, and
// the Windows Credential Manager. On Linux, macOS and Windows none of them
// needs cgo. go-keyring's Secret Service backend needs cgo on FreeBSD and
// DragonFly, so the FreeBSD release, built without cgo, has no keychain
// (keyring.ErrUnsupportedPlatform) and keeps every login in the file store.
// A call first checks that the keychain can be asked without side effects
// (keychainReachable).
type keychainStore struct{}

func (keychainStore) Get(service, account string) (string, error) {
	if err := keychainReachable(); err != nil {
		return "", err
	}
	v, err := keyring.Get(service, account)
	if errors.Is(err, keyring.ErrNotFound) {
		return "", errSecretNotFound
	}
	return v, err
}

func (keychainStore) Set(service, account, secret string) error {
	if err := keychainReachable(); err != nil {
		return err
	}
	return keyring.Set(service, account, secret)
}

func (keychainStore) Delete(service, account string) error {
	if err := keychainReachable(); err != nil {
		return err
	}
	err := keyring.Delete(service, account)
	if errors.Is(err, keyring.ErrNotFound) {
		return errSecretNotFound
	}
	return err
}

// keychainTimeout bounds each keychain operation: a read, or a save or
// removal together with its read back (boundedStore.together). A healthy
// keychain answers in well under a second; one that has not answered by then
// is waiting on something bd cannot provide, such as an unlock prompt in a
// session with no one to answer it. A variable so tests can shorten it.
var keychainTimeout = 3 * time.Second

// boundedStore runs each call of inner with keychainTimeout to answer. A call
// that does not answer in time returns errKeychainTimeout and is left to
// finish on its own: go-keyring offers no cancellation, so a macOS security
// process waiting on a prompt may outlive the command, and a Set that
// completes late leaves a copy in the keychain, which a later command's Get
// reads first and its Delete removes.
type boundedStore struct {
	inner secretStore
}

type secretResult struct {
	value string
	err   error
}

func (b boundedStore) call(fn func() (string, error)) (string, error) {
	done := make(chan secretResult, 1)
	go func() {
		// go-keyring v0.2.9 panics on what the session bus sends: a
		// Collections property of the wrong type, and a connection that
		// closes while an unlock prompt is up (handlePrompt reads a nil
		// signal). The prompt case can come long after bd stopped waiting,
		// in a call left running past keychainTimeout. A panic is a failed
		// keychain call, never a crash of bd; done has room for its one
		// result either way.
		defer func() {
			if recover() != nil {
				done <- secretResult{err: errKeychainFailed}
			}
		}()
		v, err := fn()
		done <- secretResult{v, err}
	}()
	timer := time.NewTimer(keychainTimeout)
	defer timer.Stop()
	select {
	case r := <-done:
		return r.value, r.err
	case <-timer.C:
		return "", errKeychainTimeout
	}
}

func (b boundedStore) Get(service, account string) (string, error) {
	return b.call(func() (string, error) { return b.inner.Get(service, account) })
}

func (b boundedStore) Set(service, account, secret string) error {
	_, err := b.call(func() (string, error) { return "", b.inner.Set(service, account, secret) })
	return err
}

func (b boundedStore) Delete(service, account string) error {
	_, err := b.call(func() (string, error) { return "", b.inner.Delete(service, account) })
	return err
}

// together runs fn against the inner store as one call, under one
// keychainTimeout: a save or removal and its read back wait one timeout
// between them, not one each.
func (b boundedStore) together(fn func(secretStore) error) error {
	_, err := b.call(func() (string, error) { return "", fn(b.inner) })
	return err
}

// fileStore keeps secrets in owner-only files under the directory dir
// returns, one file per (service, account), named by the SHA-256 of the pair
// so neither appears in a file name. A file is read only if it is a regular
// file the user owns with no group or other permission (openPersonalFile),
// and written atomically with mode 0600 into a directory that is the user's
// own with mode 0700.
type fileStore struct {
	dir func() (string, error)
}

func (f fileStore) path(service, account string) (string, error) {
	dir, err := f.dir()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(service + "\x00" + account))
	return filepath.Join(dir, hex.EncodeToString(sum[:])), nil
}

func (f fileStore) Get(service, account string) (string, error) {
	p, err := f.path(service, account)
	if err != nil {
		return "", err
	}
	fh, err := openPersonalFile(p)
	if config.IsAbsentPath(err) {
		return "", errSecretNotFound
	}
	if err != nil {
		return "", fmt.Errorf("the saved login in %s is not a private file of yours", filepath.Dir(p))
	}
	defer func() { _ = fh.Close() }()
	b, err := io.ReadAll(io.LimitReader(fh, 65537))
	if err != nil {
		return "", fmt.Errorf("reading the saved login in %s: %w", filepath.Dir(p), err)
	}
	if len(b) > 65536 {
		return "", fmt.Errorf("the saved login in %s is too large", filepath.Dir(p))
	}
	return strings.TrimSuffix(string(b), "\n"), nil
}

func (f fileStore) Set(service, account, secret string) error {
	p, err := f.path(service, account)
	if err != nil {
		return err
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating %s: %w", dir, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("checking %s: %w", dir, err)
	}
	if !privateDirOK(info) {
		return fmt.Errorf("%s must be a directory of yours that no one else can read or write", dir)
	}
	return atomicfile.WriteFile(p, []byte(secret+"\n"), 0o600)
}

func (f fileStore) Delete(service, account string) error {
	p, err := f.path(service, account)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil {
		if config.IsAbsentPath(err) {
			return errSecretNotFound
		}
		return fmt.Errorf("removing the saved login in %s: %w", filepath.Dir(p), err)
	}
	return nil
}

// layeredStore puts a secret in the keychain when it answers, and in the file
// store when it does not; it reads the keychain first, then the file store, and
// deletes from both. A keychain save or removal counts only once a read back
// confirms it, and the two run as one bounded call (inKeychain), so either
// waits at most one keychainTimeout. It remembers the first keychain failure
// of the process
// (a call that did not answer, or any error but a missing secret or a value
// too large for the keychain) and does not ask the keychain again: a keychain
// that hangs costs one keychainTimeout per command, not one per request, and
// leaves at most one call running. Keychain calls are serialized, so
// concurrent requests wait for the first one instead of each starting their
// own.
type layeredStore struct {
	keychain secretStore
	file     fileStore
	stderr   io.Writer

	mu     sync.Mutex // serializes keychain calls and guards failed
	failed error      // the first keychain failure of the process
	warned sync.Once
}

// ask makes one keychain call, unless the keychain already failed in this
// process, and remembers a failure.
func (l *layeredStore) ask(call func() error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failed != nil {
		return l.failed
	}
	err := call()
	if err != nil && !errors.Is(err, errSecretNotFound) && !errors.Is(err, keyring.ErrSetDataTooBig) {
		l.failed = err
	}
	return err
}

// noteFallback says once per process why the file store is in use, naming
// the directory, never a secret. Only saving (removed false) and removing a
// login say it: a read that finds the login in the file store is the store
// working.
func (l *layeredStore) noteFallback(kerr error, removed bool) {
	l.warned.Do(func() {
		dir, err := l.file.dir()
		if err != nil {
			dir = "bd's private file store"
		}
		w := l.stderr
		if w == nil {
			w = os.Stderr
		}
		if removed {
			_, _ = fmt.Fprintf(w, "Note: %s; bd removed the login from its owner-only files under %s.\n", keychainProblem(kerr), dir)
			return
		}
		_, _ = fmt.Fprintf(w, "Note: %s; bd saved the login in an owner-only file under %s instead.\n", keychainProblem(kerr), dir)
	})
}

func (l *layeredStore) Get(service, account string) (string, error) {
	var v string
	kerr := l.ask(func() (err error) {
		v, err = l.keychain.Get(service, account)
		return err
	})
	if kerr == nil {
		return v, nil
	}
	v, ferr := l.file.Get(service, account)
	switch {
	case ferr == nil:
		return v, nil
	case !errors.Is(ferr, errSecretNotFound):
		return "", ferr
	case errors.Is(kerr, errSecretNotFound):
		return "", errSecretNotFound
	default:
		return "", fmt.Errorf("%s, and bd's private file store holds no saved login", keychainProblem(kerr))
	}
}

func (l *layeredStore) Set(service, account, secret string) error {
	_, err := l.Save(service, account, secret)
	return err
}

// inKeychain runs fn against the keychain as one operation: under one
// keychainTimeout when the keychain is bounded, so a save or removal and its
// read back never wait longer than one call would.
func (l *layeredStore) inKeychain(fn func(secretStore) error) error {
	if b, ok := l.keychain.(boundedStore); ok {
		return b.together(fn)
	}
	return fn(l.keychain)
}

// Save is Set, and says where the secret was kept: inKeychain, or
// inFileStore when the keychain failed or did not confirm the save.
func (l *layeredStore) Save(service, account, secret string) (string, error) {
	kerr := l.ask(func() error {
		return l.inKeychain(func(k secretStore) error {
			if err := k.Set(service, account, secret); err != nil {
				return err
			}
			if got, err := k.Get(service, account); err != nil || got != secret {
				return errKeychainNotSaved
			}
			return nil
		})
	})
	if kerr == nil {
		// A copy an earlier fallback left in the file store would be a stale
		// secret on disk; the keychain now holds the login.
		if err := l.file.Delete(service, account); err != nil && !errors.Is(err, errSecretNotFound) {
			return "", err
		}
		return inKeychain, nil
	}
	if ferr := l.file.Set(service, account, secret); ferr != nil {
		return "", fmt.Errorf("%s, and bd's private file store failed: %w", keychainProblem(kerr), ferr)
	}
	l.noteFallback(kerr, false)
	return inFileStore, nil
}

// Load reads a secret saved where the login book says it is. A login kept in
// the file store is read without asking the keychain, so a locked keychain
// costs it no wait and shows no unlock dialog. One kept in the keychain, or
// recorded before bd recorded where, reads the keychain first, as Get does.
func (l *layeredStore) Load(where, service, account string) (string, error) {
	if where == inFileStore {
		return l.file.Get(service, account)
	}
	return l.Get(service, account)
}

// Delete removes the secret from both stores. It fails when it cannot tell
// that the secret is gone:
//   - the file store failed;
//   - this call's keychain removal was not confirmed by its read back. The
//     keychain may still hold the login, whether or not the file store held
//     a copy too (both exist after a save whose read back failed, or after a
//     keychain write that completed after its timeout). The file copy is
//     removed even so.
//   - the keychain did not answer, or was not asked because an earlier call
//     in this command failed, and the file store held no copy: the login may
//     have been saved in the keychain from a session that had one.
func (l *layeredStore) Delete(service, account string) error {
	asked := false
	kerr := l.ask(func() error {
		asked = true
		return l.inKeychain(func(k secretStore) error {
			if err := k.Delete(service, account); err != nil {
				return err // errSecretNotFound: there was nothing to remove
			}
			if _, err := k.Get(service, account); !errors.Is(err, errSecretNotFound) {
				return errKeychainNotRemoved
			}
			return nil
		})
	})
	ferr := l.file.Delete(service, account)
	if ferr != nil && !errors.Is(ferr, errSecretNotFound) {
		return ferr
	}
	if kerr == nil || errors.Is(kerr, errSecretNotFound) {
		return nil
	}
	if asked && errors.Is(kerr, errKeychainNotRemoved) {
		return fmt.Errorf("%s; run bd remote logout again, and accept the keychain's prompt if one appears", keychainProblem(kerr))
	}
	if !asked && (errors.Is(kerr, errKeychainNotRemoved) || errors.Is(kerr, errKeychainNotSaved)) {
		// ask returned an earlier call's unconfirmed change, which was about
		// another login: this one was not asked about at all.
		kerr = errKeychainNotAsked
	}
	if ferr == nil {
		l.noteFallback(kerr, true)
		return nil
	}
	return fmt.Errorf("%s; run bd remote logout where it is available to remove the saved login", keychainProblem(kerr))
}

// keychainProblem says why the keychain was not used, without echoing the
// keychain's own error text (D-Bus and security(1) errors are not bd's to
// show).
func keychainProblem(err error) string {
	switch {
	case errors.Is(err, keyring.ErrSetDataTooBig):
		return "the token is too large for the OS keychain"
	case errors.Is(err, errKeychainTimeout):
		return "the OS keychain did not answer in time"
	case errors.Is(err, errNoSessionBus):
		return "the OS keychain is unavailable (no D-Bus session bus)"
	case errors.Is(err, errKeychainFailed):
		return "the OS keychain failed"
	case errors.Is(err, errKeychainNotSaved), errors.Is(err, errKeychainNotRemoved), errors.Is(err, errKeychainNotAsked):
		return err.Error()
	case errors.Is(err, keyring.ErrUnsupportedPlatform):
		return "the OS keychain is not supported here"
	default:
		return "the OS keychain is unavailable"
	}
}

// remoteSecretDir is the file store's directory, beside the login book.
func remoteSecretDir() (string, error) {
	file, err := loginFile()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(file), "secrets"), nil
}

// remoteSecrets is where named logins' bearers are kept. A variable so tests
// can substitute stores.
var remoteSecrets bearerVault = &layeredStore{
	keychain: boundedStore{inner: keychainStore{}},
	file:     fileStore{dir: remoteSecretDir},
}
