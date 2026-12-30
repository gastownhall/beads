package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/steveyegge/beads/internal/atomicfile"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// The resource address never includes an identity. Only the user selects
// the account. The keyring address is independent of the remote's name.
type remoteAccount struct {
	Display  remoteDisplay `json:"display,omitzero"`
	Resource string        `json:"resource,omitempty"`
	Provider string        `json:"provider,omitempty"`
	Handle   string        `json:"handle,omitempty"`
	Pin      string        `json:"provider_digest,omitempty"`
	Env      string        `json:"token_env,omitempty"`
	// Store is where a saved bearer is kept: inKeychain or inFileStore.
	Store string `json:"store,omitempty"`
}
type remoteLogins struct {
	Default  string                   `json:"default,omitempty"`
	Accounts map[string]remoteAccount `json:"accounts"`
}
type loginBook struct {
	Version int                      `json:"version"`
	Scopes  map[string]*remoteLogins `json:"scopes"`
}

// signedOutDefault is the URL default of a URL whose own login was logged
// out: the URL selects no saved login, and every request to it fails closed
// until bd remote login saves a new one. It is never an account handle
// (accountLabel), so no bd finds a login for it.
const signedOutDefault = "(signed out)"

type loginSelection struct {
	metadata       atomic.Pointer[remoteDisplay]
	quiet          bool
	external       *remoteAccount
	scope, account string
	candidate      string // only for the duration of a login handshake
}

var selectedLogin atomic.Pointer[loginSelection]
var accountLabel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9@._+-]{0,126}$`)
var tokenVariable = regexp.MustCompile(`^BD_TOKEN_[A-Z0-9_]+$`)

func loginFile() (string, error) {
	file, err := config.UserConfigYamlPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(file), "auth.json"), nil
}

func loadLoginBook(file string) (loginBook, error) {
	b := loginBook{Version: 1, Scopes: map[string]*remoteLogins{}}
	f, err := openPersonalFile(file)
	if config.IsAbsentPath(err) {
		return b, nil
	}
	if err != nil {
		// Every connection to a URL with a saved login reads this file, so
		// say which file is wrong and what it must be. Mode bits mean
		// nothing where bd cannot check who owns a file (Windows).
		if !ownerChecked {
			return b, remoteProblem("untrusted", "the login book %s must be a regular file bd can open", file)
		}
		return b, remoteProblem("untrusted", "the login book %s must be a regular file you own with mode 0600 (no symlink, nothing for group or other)", file)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return b, remoteProblem("untrusted", "cannot read the login book %s", file)
	}
	var saved loginBook
	if json.Unmarshal(data, &saved) != nil || saved.Version != 1 || saved.Scopes == nil {
		return b, fmt.Errorf("invalid bd auth.json, restore the user authentication file")
	}
	for _, row := range saved.Scopes {
		if row == nil || row.Accounts == nil {
			return b, fmt.Errorf("invalid bd auth.json account list")
		}
		for _, account := range row.Accounts {
			if account.Provider != "" && (account.Pin == "" || account.Handle == "") {
				return b, errTrust
			}
		}
	}
	return saved, nil
}

func (b loginBook) save(file string) error {
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(file, append(data, '\n'), 0600)
}

func keyringService(scope string) string {
	return fmt.Sprintf("bd.http.%x", sha256.Sum256([]byte(scope)))
}

// Read the literal path once. Never retain it or surface filesystem errors.
func readTokenFile(path string) (string, error) {
	invalid := remoteProblem("invalid", "expected a private regular token file with one bearer token (up to 65536 bytes)")
	// Only a build that can check who owns the file reads one (ownerChecked).
	if !ownerChecked {
		return "", remoteProblem("unsupported", "--token-file is not available on this platform, where bd cannot check who owns a file; use --with-token to give the bearer on standard input")
	}
	if path == "" || path == "-" {
		return "", invalid
	}
	f, err := openPersonalFile(path)
	if err != nil {
		return "", invalid
	}
	defer func() { _ = f.Close() }()
	// Allow one final CRLF and probe one byte beyond that limit.
	data, err := io.ReadAll(io.LimitReader(f, 65536+3))
	defer clear(data)
	if err != nil {
		return "", invalid
	}
	token := string(data)
	if line, ok := strings.CutSuffix(token, "\n"); ok {
		token = strings.TrimSuffix(line, "\r")
	}
	if checkBearer(token) != nil {
		return "", invalid
	}
	return token, nil
}

func checkBearer(s string) error {
	if s == "" || len(s) > 65536 || strings.IndexFunc(s, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return fmt.Errorf("expected one non-empty bearer token without whitespace")
	}
	return nil
}

func (a remoteAccount) token(scope, name string) (string, error) {
	if a.Provider != "" {
		return "", errTrust
	}
	if !accountLabel.MatchString(name) {
		return "", fmt.Errorf("invalid account label")
	}
	var token string
	if a.Env != "" {
		if !tokenVariable.MatchString(a.Env) {
			return "", remoteProblem("invalid", "expected a token variable named BD_TOKEN_ followed by uppercase letters, digits or underscores")
		}
		token = config.PrivateGetenv(a.Env)
		if token == "" {
			return "", fmt.Errorf("missing bearer in the caller's environment, run bd remote login again")
		}
	} else {
		var err error
		token, err = remoteSecrets.Load(a.Store, keyringService(scope), name)
		if errors.Is(err, errSecretNotFound) {
			return "", fmt.Errorf("no saved login for this account, run bd remote login again")
		}
		if err != nil {
			return "", fmt.Errorf("cannot read the saved login (%v), run bd remote login again", err)
		}
	}
	if err := checkBearer(token); err != nil {
		return "", err
	}
	return token, nil
}

// Snapshot the identity when constructing a provider. A refresh must never
// switch accounts or fall through to a legacy host-wide token.
func personalBearer(base *url.URL) func() (string, error) {
	fail := func(err error) func() (string, error) { return func() (string, error) { return "", err } }
	sel := selectedLogin.Load()
	// With no remote selected, the only login left to send is the URL
	// default, which nothing on the command line asked for. With
	// BD_NO_PERSONAL_REMOTES set the login book is not read at all, and the
	// ordinary credential ladder applies.
	if sel == nil && ambientRemotesOff() {
		return nil
	}
	file, err := loginFile()
	if err != nil {
		return fail(err)
	}
	book, err := loadLoginBook(file)
	if err != nil {
		return fail(err)
	}
	if len(book.Scopes) == 0 && sel == nil {
		return nil
	}
	scope, err := httpclient.LoginScope(base)
	if err != nil {
		return fail(err)
	}
	logins := book.Scopes[scope]
	name := ""
	if sel != nil {
		if sel.scope != scope {
			return fail(fmt.Errorf("selected login does not match this service URL"))
		}
		if sel.candidate != "" {
			return func() (string, error) { return sel.candidate, nil }
		}
		if sel.account == "" {
			// An explicitly unbound name is anonymous, never a request
			// to consult the URL default or a legacy host credential.
			return func() (string, error) { return "", nil }
		}
		name = sel.account
	}
	if name == "" && logins != nil {
		name = logins.Default
	}
	if name == "" {
		return nil
	}
	if logins != nil {
		if account, ok := logins.Accounts[name]; ok {
			// One read per provider, not per request: a keychain that does
			// not answer then costs one keychainTimeout per connection (and
			// remoteSecrets asks it at most once per process).
			return sync.OnceValues(func() (string, error) { return account.token(scope, name) })
		}
	}
	if sel == nil {
		// The URL default names no saved login: the URL's own login was
		// logged out (signedOutDefault, or the handle an earlier logout
		// left). Requests fail closed until a new login is saved.
		return fail(urlSignedOut(base))
	}
	return fail(fmt.Errorf("no login for account at this endpoint, run bd remote login again"))
}

// urlSignedOut is the error of a request to base after its own login was
// logged out. It names the login command as the URL login refusals do
// (bd remote login <url>, with Target.String).
func urlSignedOut(base *url.URL) error {
	shown := httpclient.Target{BaseURL: base}.String()
	return fmt.Errorf("signed out of %s; run bd remote login %s", shown, shown)
}

// Probe before changing the saved selection. Remote error bodies and
// headers may contain the submitted secret, so report only local guidance.
func verifyLogin(target httpclient.Target, scope, token string, entry *config.NamedRemote, external *remoteAccount, report *bearerReport) error {
	selection := &loginSelection{scope: scope, candidate: token, external: external, quiet: report == nil}
	prior := selectedLogin.Swap(selection)
	defer selectedLogin.Store(prior)
	probe := remoteProbe{target: target, login: true}
	if err := probe.verify(target.Protocol, target.Protocol != "", ""); err != nil {
		if errors.Is(err, errHelperInteraction) {
			return errHelperInteraction
		}
		var refusal caFileRefusal
		if errors.As(err, &refusal) {
			return refusal.failure
		}
		code := "unavailable"
		var problem *wire.ProblemError
		if errors.Is(err, wire.ErrProjectMismatch) {
			code = "conflict"
		} else if errors.Is(err, wire.ErrUnauthenticated) || (errors.As(err, &problem) && problem.Status == 403) {
			code = "rejected"
		}
		return remoteProblem(code, "login check failed at %s, check the token, service URL, TLS and project pin", scope)
	}
	if d := selection.metadata.Load(); report != nil && d != nil {
		report.observe(d.Info, d.Subject)
	}
	return probe.pin(entry)
}

// A terminal read can stay blocked after the CLI receives SIGINT. Stop
// waiting immediately and restore the caller's terminal before reporting
// cancellation. The batch exits without starting another read.
func readLoginToken(cmd *cobra.Command, stdin bool) (string, error) {
	ctx := getRootContext()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	fd := int(os.Stdin.Fd())
	var state *term.State
	if !stdin && term.IsTerminal(fd) {
		var err error
		state, err = term.GetState(fd)
		if err != nil {
			return "", fmt.Errorf("cannot inspect terminal")
		}
	}
	type response struct {
		value string
		err   error
	}
	result := make(chan response, 1)
	go func() {
		value, err := readBearerInput(cmd, stdin)
		result <- response{value, err}
	}()
	select {
	case <-ctx.Done():
		if state != nil {
			_ = term.Restore(fd, state)
			fmt.Fprintln(cmd.ErrOrStderr())
		}
		return "", ctx.Err()
	case answer := <-result:
		return answer.value, answer.err
	}
}

func readBearerInput(cmd *cobra.Command, stdin bool) (string, error) {
	if stdin {
		data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 65539))
		if err != nil {
			return "", fmt.Errorf("cannot read token from stdin")
		}
		return strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r"), nil
	}
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", fmt.Errorf("use --with-token to read a bearer from stdin or --token-env BD_TOKEN_NAME")
	}
	fmt.Fprint(cmd.ErrOrStderr(), "Bearer token (hidden): ")
	data, err := term.ReadPassword(fd)
	fmt.Fprintln(cmd.ErrOrStderr())
	if err != nil {
		return "", fmt.Errorf("cannot read token from terminal")
	}
	return string(data), nil
}

func (b loginBook) row(scope string) *remoteLogins {
	if b.Scopes[scope] == nil {
		b.Scopes[scope] = &remoteLogins{Accounts: map[string]remoteAccount{}}
	}
	return b.Scopes[scope]
}

// loginsCount is n logins in words: "1 login" or "n logins".
func loginsCount(n int) string {
	if n == 1 {
		return "1 login"
	}
	return fmt.Sprintf("%d logins", n)
}

// orphans are the accounts in row that no registered name uses and that are
// not the URL's own login (Default), sorted: a login a removed name left
// behind. bd remote logout URL removes them.
func (row *remoteLogins) orphans(r *config.PersonalRemotes, scope string) []string {
	var out []string
	for key := range row.Accounts {
		if key != row.Default && len(boundNames(r, scope, key)) == 0 {
			out = append(out, key)
		}
	}
	slices.Sort(out)
	return out
}

// The named and unnamed selectors are independent, even at the same URL.
func (row *remoteLogins) selection(named bool, entry config.NamedRemote) string {
	if named {
		return entry.Account
	}
	return row.Default
}

func runBearerAction(cmd *cobra.Command, arg string, report *bearerReport) error {
	file, err := loginFile()
	if err != nil {
		return err
	}
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return err
	}
	named := report.target == nil
	entry, exists := r.Remotes[arg]
	var target httpclient.Target
	if named {
		if !exists || entry != report.entry {
			return remoteProblem("conflict", "remote changed during authentication, retry")
		}
		target, err = remoteEndpoint(entry)
		if err != nil {
			return err
		}
	} else {
		target = *report.target
	}
	if requiresPlaintextConsent(target.BaseURL) {
		return fmt.Errorf("use HTTPS for a saved login outside loopback")
	}
	scope, err := httpclient.LoginScope(target.BaseURL)
	if err != nil {
		return err
	}
	before, err := loadLoginBook(file)
	if err != nil {
		return err
	}
	prior := before.row(scope)
	current := prior.selection(named, entry)
	previous, known := prior.Accounts[current]
	// bd remote logout URL also removes the logins at that URL that no
	// registered name uses and that are not the URL's own: one a removed
	// name left behind, which retireLogin keeps when it cannot remove its
	// saved bearer. No other command reaches them. Only the URL form sweeps
	// them: it names the URL, where a no-NAME logout names only the
	// directory's connection. whoami URL counts them.
	var orphans []string
	if report.byURL && (cmd.Name() == "logout" || cmd.Name() == "whoami") {
		orphans = prior.orphans(r, scope)
	}
	if cmd.Name() == "whoami" {
		report.Unbound = len(orphans)
		orphans = nil
	}
	if cmd.Name() != "login" {
		report.Provider = entry.Provider
		if known {
			report.remoteDisplay = previous.display()
			report.Provider = previous.Provider
			if report.Provider == "" {
				report.Provider = "bearer"
			}
		} else if len(orphans) > 0 {
			report.Provider = prior.Accounts[orphans[0]].Provider
			if report.Provider == "" {
				report.Provider = "bearer"
			}
		} else if cmd.Name() == "logout" && !named && current != "" {
			// The URL is signed out already: bd saves a URL's own login as
			// a bearer.
			report.Provider = "bearer"
		}
	}
	if cmd.Name() == "whoami" {
		switch {
		case current == "":
			report.State = "no saved selection"
		case !known:
			report.State = "signed out"
		case previous.Provider != "":
			token, err := previous.get(getRootContext(), scope, wire.RefreshInfo{})
			if err != nil {
				return err
			}
			report.State, report.Provider = "configured", previous.Provider
			report.Subject = ""
			report.observe(token.Provider, token.Subject)
		default:
			report.State, report.Provider = "configured", "bearer"
		}
		return nil
	}

	var candidate stagedLogin
	if cmd.Name() == "login" {
		report.remoteDisplay = providerDisplay(report.provider)
	}
	if cmd.Name() == "login" {
		// Opaque bearers give no evidence of account equivalence. Even a
		// re-login gets a new handle, never an update to a shared secret.
		candidate = stagedLogin{scope: scope, account: rand.Text()}
		if report.provider == nil {
			if report.destination != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), report.destination)
			}
			candidate.source.Env, _ = cmd.Flags().GetString("token-env")
			if cmd.Flags().Changed("token-file") {
				path, _ := cmd.Flags().GetString("token-file")
				candidate.token, err = readTokenFile(path)
			} else if candidate.source.Env == "" {
				stdin, _ := cmd.Flags().GetBool("with-token")
				candidate.token, err = readLoginToken(cmd, stdin)
			} else {
				candidate.token, err = candidate.source.token(scope, candidate.account)
			}
			if err != nil {
				return err
			}
			if err := checkBearer(candidate.token); err != nil {
				return err
			}
			if err := verifyLogin(target, scope, candidate.token, &entry, nil, report); err != nil {
				return err
			}
		}
	} else if (current == "" || (!known && named)) && len(orphans) == 0 {
		// A URL default that names no saved login is a signed-out URL,
		// which the logout below leaves signed out.
		return remoteProblem("unavailable", "no saved login selected for this destination")
	}

	handle := ""
	if report.provider != nil {
		handle = report.provider.account(entry.URL).Handle
	} else if cmd.Name() == "logout" {
		handle = previous.Handle
	}
	if handle != "" {
		unlock, err := r.LockRemoteAccount(sha256.Sum256([]byte(scope + "\x00" + handle)))
		if err != nil {
			return err
		}
		defer unlock()
	}
	// Recheck the full selected row on both sides of a helper interaction.
	// Unrelated registrations are never overwritten by a stale snapshot.
	validate := func() (*loginBook, error) {
		if err := getRootContext().Err(); err != nil {
			return nil, err
		}
		book, err := loadLoginBook(file)
		if err != nil {
			return nil, err
		}
		row := book.row(scope)
		if row.Default != prior.Default || !maps.Equal(row.Accounts, prior.Accounts) {
			return nil, remoteProblem("conflict", "login changed during authentication, retry")
		}
		return &book, nil
	}
	reuse := false
	if report.provider != nil {
		if err := r.WithRegistryLock(func(_ func() error) error { _, e := validate(); return e }); err != nil {
			return err
		}
		row := prior
		// Never activate over a pre-IDNA binding stored under another spelling.
		for raw, other := range before.Scopes {
			if raw == scope || len(other.Accounts) == 0 {
				continue
			}
			u, parseErr := url.Parse(raw)
			if parseErr == nil {
				if canonical, e := httpclient.LoginScope(u); e == nil && canonical == scope {
					return remoteProblem("conflict", "equivalent legacy login scope exists, reconcile saved logins before activating a helper")
				}
			}
		}
		reuse, err = row.prepareHelper(getRootContext(), scope, entry.URL, &candidate, report)
		if err != nil {
			return err
		}
		if err := verifyLogin(target, scope, "", &entry, &candidate.source, report); err != nil {
			if reuse && errors.Is(err, errHelperInteraction) {
				var names []string
				for key, a := range row.Accounts {
					if a.Handle == candidate.source.Handle {
						names = append(names, boundNames(r, scope, key)...)
					}
				}
				slices.Sort(names)
				if len(names) > 0 {
					return remoteProblem("unavailable", "helper needs interaction, run bd remote logout %s first (affects all aliases)", names[0])
				}
				return remoteProblem("unavailable", "helper needs interaction, sign out the unreferenced session with the helper first")
			}
			return err
		}
		if err := getRootContext().Err(); err != nil {
			return err
		}
	}
	return r.WithRegistryLock(func(saveRegistry func() error) error {
		book, err := validate()
		if err != nil {
			return err
		}
		row := book.row(scope)
		saved := row.Accounts[current]
		saveBook := func() error { return book.save(file) }
		// sweep removes the logins no name uses (orphans): none is bound, so
		// no alias or directory is affected, and a helper's session is its
		// own. Each removal is saved as it happens; a failure names what is
		// already gone.
		sweep := func(urlLoginRemoved bool) error {
			for _, key := range orphans {
				if err := row.forget(scope, key, saveBook, nil, nil); err != nil {
					switch {
					case urlLoginRemoved && report.AlsoRemoved == 0:
						return fmt.Errorf("the URL's own login is removed, but a login no name used is not: %w", err)
					case urlLoginRemoved:
						return fmt.Errorf("the URL's own login and %s no name used are removed, but another is not: %w", loginsCount(report.AlsoRemoved), err)
					case report.AlsoRemoved > 0:
						return fmt.Errorf("%s no name used are removed, but another is not: %w", loginsCount(report.AlsoRemoved), err)
					}
					return err
				}
				report.AlsoRemoved++
			}
			return nil
		}
		if cmd.Name() == "logout" && !known {
			// A logout of a signed-out URL succeeds. A default that still
			// names the login an earlier logout removed is marked signed out.
			if !named && current != "" && current != signedOutDefault {
				row.Default = signedOutDefault
				if err := saveBook(); err != nil {
					row.Default = current
					return err
				}
			}
			if err := sweep(false); err != nil {
				return err
			}
			report.State = "signed out"
			return nil
		}
		if cmd.Name() == "logout" {
			report.Affected = boundNames(r, scope, current)
			// Distinct provider IDs can point to one helper session. Remove all
			// their records in the same save and roll them all back on failure.
			shared := map[string]remoteAccount{}
			if saved.Provider != "" {
				for key, a := range row.Accounts {
					if key != current && a.Handle == saved.Handle {
						shared[key] = a
						report.Affected = append(report.Affected, boundNames(r, scope, key)...)
					}
				}
				slices.Sort(report.Affected)
			}
			for dir, n := range r.Directories {
				if slices.Contains(report.Affected, n) {
					report.Directories = append(report.Directories, dir)
				}
			}
			slices.Sort(report.Directories)
			// Keep the binding as a signed-out selection, including on
			// unnamed connections. A failed save leaves the key untouched.
			if err := row.forget(scope, current, saveBook, report, shared); err != nil {
				return err
			}
			if err := sweep(true); err != nil {
				return err
			}
			report.State = "signed out"
			return nil
		}
		if report.provider != nil {
			if _, err := candidate.source.installed(scope); err != nil {
				return err
			}
		}
		candidate.source.Display = report.remoteDisplay
		if named {
			entry.Account = candidate.account
			entry.Provider = candidate.source.Provider
			r.Remotes[arg] = entry
		} else {
			saveRegistry = nil
		}
		if _, exists := row.Accounts[candidate.account]; reuse && exists {
			if err := saveRegistry(); err != nil {
				return err
			}
		} else if err := candidate.publish(row, saveBook, saveRegistry); err != nil {
			return err
		}
		report.State = "configured"
		if report.Provider == "" {
			report.Provider = "bearer"
		}
		// Only retire a prior handle after committing the new selection.
		// Keep it when the URL default or another registration uses it.
		if known && row.Default != current && len(boundNames(r, scope, current)) == 0 {
			if err := row.forget(scope, current, saveBook, nil, nil); err != nil {
				fmt.Fprintln(cmd.ErrOrStderr(), "Login saved, but the previous credential could not be removed.")
			}
		}
		return nil
	})
}

type stagedLogin struct {
	scope, account, token string
	source                remoteAccount
}

// publish runs under the registry lock. Persist the new source before
// selecting it so readers always see a usable old or new selection.
func (c stagedLogin) publish(row *remoteLogins, saveBook, saveRegistry func() error) (err error) {
	if _, exists := row.Accounts[c.account]; exists {
		return remoteProblem("conflict", "login handle conflict, retry")
	}
	if c.source.Env == "" && c.source.Provider == "" {
		service := keyringService(c.scope)
		// saveErr, not err: the deferred cleanup below must see the named
		// result, which a shadowing err would hide from it.
		where, saveErr := remoteSecrets.Save(service, c.account, c.token)
		if saveErr != nil {
			return fmt.Errorf("cannot save the bearer: %v; or use --token-env BD_TOKEN_NAME", saveErr)
		}
		c.source.Store = where
		defer func() {
			if err != nil {
				if cleanup := remoteSecrets.Delete(service, c.account); cleanup != nil && !errors.Is(cleanup, errSecretNotFound) {
					err = fmt.Errorf("%w (could not clean up the staged saved login)", err)
				}
			}
		}()
	}
	oldDefault := row.Default
	row.Accounts[c.account] = c.source
	if saveRegistry == nil {
		row.Default = c.account
	}
	if err := saveBook(); err != nil {
		row.Default = oldDefault
		delete(row.Accounts, c.account)
		return err
	}
	if saveRegistry != nil {
		if err := saveRegistry(); err != nil {
			delete(row.Accounts, c.account)
			if rollback := saveBook(); rollback != nil {
				return fmt.Errorf("selection failed: %w (could not clean up staged login record)", err)
			}
			return fmt.Errorf("selection failed: %w", err)
		}
	}
	return nil
}

func (row *remoteLogins) forget(scope, account string, saveBook func() error, report *bearerReport, shared map[string]remoteAccount) error {
	source := row.Accounts[account]
	urlDefault := row.Default
	for key := range shared {
		delete(row.Accounts, key)
	}
	delete(row.Accounts, account)
	// A URL default that named a removed login becomes signed out in the
	// same save: it stays a selection, so the URL fails closed.
	if _, removed := shared[urlDefault]; removed || urlDefault == account {
		row.Default = signedOutDefault
	}
	restore := func() {
		row.Accounts[account] = source
		maps.Copy(row.Accounts, shared)
		row.Default = urlDefault
	}
	if err := saveBook(); err != nil {
		restore()
		return err
	}
	if source.Provider != "" {
		if report == nil {
			return nil
		}
		// A changed or missing installation must never be activated for
		// cleanup. The local selection is already durably signed out.
		if _, err := source.installed(scope); err != nil {
			report.HelperAction = "cleanupUnavailable"
			return nil
		}
		supported, err := source.session(getRootContext(), scope, false, report)
		if err == nil {
			report.HelperAction = "logout"
			if !supported {
				report.HelperAction = "logoutUnsupported"
			}
		} else {
			restore()
			if rollback := saveBook(); rollback != nil {
				return errProvider
			}
			return err
		}
	} else if source.Env == "" {
		if err := remoteSecrets.Delete(keyringService(scope), account); err != nil && !errors.Is(err, errSecretNotFound) {
			restore()
			if rollback := saveBook(); rollback != nil {
				return fmt.Errorf("cannot remove the saved login or restore its login record")
			}
			return fmt.Errorf("cannot remove the saved login: %v", err)
		}
	}
	return nil
}

type bearerReport struct {
	remoteDisplay
	HelperAction string
	provider     *providerSpec
	Name         string
	Provider     string
	State        string
	Affected     []string
	Directories  []string
	Failure      *remoteFailure
	target       *httpclient.Target
	entry        config.NamedRemote
	// destination is what a directory login prints before it reads a token.
	destination string
	// byURL marks the unnamed login of a URL given on the command line
	// (bd remote logout URL, whoami URL).
	byURL bool
	// AlsoRemoved counts the logins no name used that bd remote logout URL
	// removed besides the URL's own; Unbound counts those whoami URL found.
	AlsoRemoved int
	Unbound     int
}

// Only project public operation fields. Account handles, secret sources and
// the target used for an unnamed connection are private to this client.
func (row bearerReport) public(op string, revoke bool) map[string]any {
	out := map[string]any{}
	if row.target == nil {
		out["name"] = row.Name
	} else if row.byURL {
		out["url"] = row.Name
	}
	if row.Failure != nil {
		out["error"] = row.Failure
	}
	if row.Failure == nil {
		row.add(out)
		if row.Provider != "" {
			out["provider"] = row.Provider
		}
	}
	switch op {
	case "login":
		if row.Failure == nil {
			out["provider"] = row.Provider
		}
	case "logout":
		out["aliases"] = append([]string{}, row.Affected...)
		out["directories"] = append([]string{}, row.Directories...)
		out["removed"] = row.State == "signed out"
		if row.byURL {
			out["alsoRemoved"] = row.AlsoRemoved
		}
		out["revocation"] = "notRequested"
		if revoke && row.State == "signed out" {
			out["revocation"] = "unsupported"
		}
	case "whoami":
		state := "unknown"
		if row.Failure != nil {
			state = "unavailable"
		} else if row.State == "signed out" {
			state = "signedOut"
		}
		out["state"] = state
		login := "signedOut"
		if row.Failure != nil {
			login = "unavailable"
		} else if row.State == "configured" {
			login = "signedIn"
			if row.Subject != "" {
				out["helperSubject"] = row.Subject
			}
		}
		out["loginState"] = login
		if row.byURL {
			out["unboundLogins"] = row.Unbound
		}
	}
	return out
}

func boundNames(r *config.PersonalRemotes, scope, account string) []string {
	var names []string
	for n, e := range r.Remotes {
		if e.Account != account {
			continue
		}
		t, err := remoteEndpoint(e)
		if err != nil {
			continue
		}
		if s, err := httpclient.LoginScope(t.BaseURL); err == nil && s == scope {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	return names
}

func addRemoteAuthCommands(root *cobra.Command) {
	status := &cobra.Command{Use: "status [NAME]", Short: "Inspect a login or verify protected access", Args: remoteArgs(0, 1), SilenceUsage: true, SilenceErrors: true, Annotations: map[string]string{skipStoreAnnotation: "1"}, RunE: remoteStatus}
	status.Flags().Bool("check", false, "Verify protected access without prompting")
	root.AddCommand(status)
	for _, op := range []struct{ name, short string }{
		{"providers", "List available authentication providers"},
		{"login", "Verify and save a login for a remote service"},
		{"logout", "Forget saved logins without removing remote registrations"},
		{"whoami", "Inspect saved logins (opaque bearer identity is unknown)"},
	} {
		c := &cobra.Command{Use: op.name + " [NAME...]", Short: op.short, SilenceUsage: true, SilenceErrors: true,
			Annotations: map[string]string{skipStoreAnnotation: "1"}, RunE: runBearerCommands}
		if op.name == "login" || op.name == "logout" || op.name == "whoami" {
			c.Use = op.name + " [NAME... | URL]"
		}
		if op.name == "providers" {
			c.Use = "providers [NAME]"
			c.Args = remoteArgs(0, 1)
		} else {
			c.Flags().Bool("all", false, "Select all registered remotes instead of the current destination")
		}
		if op.name == "login" {
			c.Flags().String("provider", "bearer", "Authentication provider (see bd remote providers)")
			c.Flags().Bool("with-token", false, "Read a token from stdin and save it in the OS keychain (or, without one, bd's private file store)")
			c.Flags().String("token-file", "", "Read a private token file and save it in the OS keychain (or, without one, bd's private file store)")
			c.Flags().String("token-env", "", "Read a BD_TOKEN_ variable on every request")
			c.Flags().Bool("browser", false, "Reserved, configure browser login in the helper")
			c.Flags().Bool("device", false, "Reserved, configure device login in the helper")
			c.MarkFlagsMutuallyExclusive("browser", "device", "with-token", "token-env", "token-file")
			// Preserve Cobra's flag groups for help and completion. Report invalid
			// combinations through the same JSON envelope as other preflight errors.
			c.PreRunE = func(cmd *cobra.Command, _ []string) error {
				if err := cmd.ValidateFlagGroups(); err != nil {
					return remoteExit(remoteProblem("invalid", "choose only one login method"))
				}
				return nil
			}

		}
		if op.name == "logout" {
			c.Flags().Bool("revoke", false, "Request issuer revocation as well as local logout (unsupported by bearer)")
		}
		root.AddCommand(c)
	}
}

func bearerSubjects(cmd *cobra.Command, args []string) ([]bearerReport, error) {
	explicitName := len(args) == 1
	all, _ := cmd.Flags().GetBool("all")
	if all && len(args) != 0 {
		return nil, remoteProblem("invalid", "use remote names or --all, not both")
	}
	// A login may name this directory's connection by its URL instead of a
	// registered name (a name never contains "://"): that is how token input
	// confirms where the token goes.
	directoryURL := ""
	if cmd.Name() == "login" && len(args) == 1 && strings.Contains(args[0], "://") {
		directoryURL, args = args[0], nil
	}
	// A URL given to logout or whoami names the unnamed login saved for it,
	// from any directory: the directory connected to that URL may be gone.
	if (cmd.Name() == "logout" || cmd.Name() == "whoami") && slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, "://") }) {
		if len(args) != 1 {
			return nil, remoteProblem("invalid", "give one URL, or remote names")
		}
		target, err := unnamedLoginTarget(args[0])
		if err != nil {
			return nil, err
		}
		return []bearerReport{{Name: target.String(), target: &target, byURL: true}}, nil
	}
	if cmd.Name() == "login" {
		if cmd.Flags().Changed("token-file") {
			if !explicitName || all {
				return nil, remoteProblem("invalid", "--token-file requires exactly one explicit remote name")
			}
			if cmd.Flags().Changed("provider") {
				return nil, remoteProblem("invalid", "choose only one login method")
			}
		}
		if cmd.Flags().Changed("token-env") {
			variable, _ := cmd.Flags().GetString("token-env")
			if !tokenVariable.MatchString(variable) {
				return nil, remoteProblem("invalid", "expected a token variable named BD_TOKEN_ followed by uppercase letters, digits or underscores")
			}
		}
		singleInput := cmd.Flags().Changed("with-token") || cmd.Flags().Changed("token-env")
		multiple := slices.ContainsFunc(args, func(n string) bool { return n != args[0] })
		if singleInput && (all || multiple) {
			return nil, remoteProblem("invalid", "token input requires exactly one destination")
		}
	}
	if cmd.Name() == "providers" && len(args) == 0 {
		return nil, nil
	}
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return nil, err
	}
	if all {
		for n := range r.Remotes {
			args = append(args, n)
		}
		slices.Sort(args)
		if len(args) == 0 {
			return nil, remoteProblem("missing", "no registered remotes, run bd remote add NAME URL")
		}
	} else if len(args) == 0 {
		if ambientRemotesOff() && directoryURL == "" {
			// The directory's connection is workspace configuration, but the
			// login a no-NAME login, logout or whoami acts on is the user's
			// own for that URL, which BD_NO_PERSONAL_REMOTES keeps bd from
			// using implicitly. The URL forms stay: they name it.
			return nil, remoteProblem("missing", "select an HTTP remote by name, or give the connection's URL%s", ambientOffHint())
		}
		var name string
		if !hasLocalSelector(cmd) && directoryURL == "" {
			name, _, err = ambientRemote(r)
			if err != nil {
				return nil, err
			}
		}
		if name == "" {
			// The error a signed-out URL fails with names bd remote login
			// URL, which works where no directory connection is that URL.
			if cmd.Name() == "login" && directoryURL != "" && !connectedTo(cmd, directoryURL) {
				report, ok, err := signedOutLogin(cmd, directoryURL)
				if err != nil {
					return nil, err
				}
				if ok {
					return []bearerReport{report}, nil
				}
			}
			dir := connectionDir(cmd)
			if dir == "" {
				if directoryURL != "" {
					return nil, remoteProblem("missing", "no directory connection here to log in to by URL, register the service with bd remote add NAME URL")
				}
				return nil, remoteProblem("missing", "select an HTTP remote by name%s", ambientOffHint())
			}
			target, err := httpclient.LoadTarget(dir)
			if err != nil {
				return nil, remoteProblem("missing", "no usable directory connection, specify a remote name")
			}
			report := bearerReport{Name: "(directory)", target: &target}
			if cmd.Name() == "login" {
				// A repository can ship the connection's http_target.json:
				// a trust root the dial would refuse stops the login before
				// any token is read, with the dial's own reason (#8854).
				caPath, caSetting, err := httpclient.TrustRoot(target)
				if err != nil {
					return nil, remoteProblem("untrusted", "%v", err)
				}
				_, linked, err := eligibleProviders("")
				if err != nil {
					return nil, err
				}
				id, _ := cmd.Flags().GetString("provider")
				if cmd.Flags().Changed("provider") && id != linked || cmd.Flags().Changed("browser") || cmd.Flags().Changed("device") {
					return nil, remoteProblem("unsupported", "external login requires a named remote, for this directory use --provider %s", linked)
				}
				report.Provider = linked
				// Nobody reads a prompt for token input, so it must name the
				// destination itself: the connection's own URL, or a name.
				input := cmd.Flags().Changed("with-token") || cmd.Flags().Changed("token-env") || cmd.Flags().Changed("token-file")
				if directoryURL != "" {
					if err := sameConnection(directoryURL, target); err != nil {
						return nil, err
					}
				} else if input {
					return nil, remoteProblem("invalid", "token input for this directory's connection must name its URL: bd remote login %s with the same token option, or log in to a registered name", target.String())
				}
				report.destination = loginDestination(target, dir, caPath, caSetting)
			}
			return []bearerReport{report}, nil
		}
		args = []string{name}
	}
	seen := map[string]bool{}
	var rows []bearerReport
	for _, n := range args {
		if seen[n] {
			continue
		}
		seen[n] = true
		entry, ok := r.Remotes[n]
		if !ok {
			return nil, remoteProblem("missing", "unknown remote %q, run bd remote list", n)
		}
		t, err := remoteEndpoint(entry)
		if err != nil {
			return nil, fmt.Errorf("%s: bearer authentication requires an HTTP(S) endpoint: %w", n, err)
		}
		if _, err = httpclient.LoginScope(t.BaseURL); err != nil {
			return nil, err
		}
		if requiresPlaintextConsent(t.BaseURL) {
			return nil, remoteProblem("untrusted", "%s: use HTTPS outside loopback", n)
		}
		report := bearerReport{Name: n, entry: entry}
		if cmd.Name() == "login" {
			scope, err := httpclient.LoginScope(t.BaseURL)
			if err != nil {
				return nil, err
			}
			report.provider, report.Provider, err = selectProvider(cmd, entry, scope)
			if err != nil {
				if personalName.MatchString(n) && (errors.Is(err, errUnknownProvider) || errors.Is(err, errWrongEndpoint)) {
					return nil, remoteProblem(classifyRemote(err).Code, "%s", strings.ReplaceAll(err.Error(), "providers NAME", "providers "+n))
				}
				return nil, err
			}
			if report.provider != nil && report.provider.NewLogin && !explicitName {
				return nil, remoteProblem("invalid", "new login requires exactly one name: bd remote login NAME --provider ID")
			}
		}
		rows = append(rows, report)
	}
	return rows, nil
}

// connectionDir is the workspace whose connection a no-NAME login, logout or
// whoami acts on: "" when there is none here, or when a local selector or
// BEADS_DB/BD_DB names another database.
func connectionDir(cmd *cobra.Command) string {
	dir := beads.FindBeadsDir()
	if dir == "" || cmd.Root().PersistentFlags().Changed("db") || cmd.Root().PersistentFlags().Changed("database") || cmd.Root().PersistentFlags().Changed("global") || os.Getenv("BEADS_DB") != "" || os.Getenv("BD_DB") != "" {
		return ""
	}
	return dir
}

// connectedTo reports whether this directory's connection is raw's URL, as a
// no-NAME login finds the connection.
func connectedTo(cmd *cobra.Command, raw string) bool {
	dir := connectionDir(cmd)
	if dir == "" {
		return false
	}
	target, err := httpclient.LoadTarget(dir)
	return err == nil && sameConnection(raw, target) == nil
}

// signedOutLogin is bd remote login URL for a URL whose default names no saved
// login (its own login was logged out), run where no directory connection is
// that URL: the directories connected to it may be gone. The login goes to
// the URL itself, as bd remote logout URL and whoami URL name it, with TLS as
// for any URL bd dials without a sidecar, and is saved as the URL's own
// login. ok is false for any other URL, which keeps the usual refusals.
func signedOutLogin(cmd *cobra.Command, raw string) (bearerReport, bool, error) {
	target, err := unnamedLoginTarget(raw)
	if err != nil {
		return bearerReport{}, false, nil
	}
	scope, err := httpclient.LoginScope(target.BaseURL)
	if err != nil {
		return bearerReport{}, false, nil
	}
	file, err := loginFile()
	if err != nil {
		return bearerReport{}, false, nil
	}
	book, err := loadLoginBook(file)
	if err != nil {
		return bearerReport{}, false, nil
	}
	row := book.Scopes[scope]
	if row == nil || row.Default == "" {
		return bearerReport{}, false, nil
	}
	if _, saved := row.Accounts[row.Default]; saved {
		return bearerReport{}, false, nil
	}
	caPath, caSetting, err := httpclient.TrustRoot(target)
	if err != nil {
		return bearerReport{}, false, remoteProblem("untrusted", "%v", err)
	}
	_, linked, err := eligibleProviders("")
	if err != nil {
		return bearerReport{}, false, err
	}
	id, _ := cmd.Flags().GetString("provider")
	if cmd.Flags().Changed("provider") && id != linked || cmd.Flags().Changed("browser") || cmd.Flags().Changed("device") {
		return bearerReport{}, false, remoteProblem("unsupported", "external login requires a named remote, for this URL use --provider %s", linked)
	}
	report := bearerReport{Name: target.String(), target: &target, byURL: true, Provider: linked}
	report.destination = loginDestination(target, "", caPath, caSetting)
	return report, true, nil
}

// unnamedLoginTarget is the target of the unnamed login saved for raw, a URL
// given to bd remote logout or whoami. It reads no sidecar and dials nothing.
// It never repeats raw, which may carry a credential.
func unnamedLoginTarget(raw string) (httpclient.Target, error) {
	// Never repeat raw, which may carry a credential.
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return httpclient.Target{}, remoteProblem("invalid", "expected an HTTP(S) service URL; this one does not parse")
	case u.User != nil:
		return httpclient.Target{}, remoteProblem("invalid", "expected an HTTP(S) service URL without user information")
	case (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "":
		return httpclient.Target{}, remoteProblem("invalid", "expected an HTTP(S) service URL with a host name")
	}
	if _, err := httpclient.LoginScope(u); err != nil {
		return httpclient.Target{}, remoteProblem("invalid", "%v", err)
	}
	return httpclient.Target{BaseURL: u}, nil
}

// sameConnection accepts raw, a URL given to bd remote login, only when it
// names target's own login scope (scheme, host, port and mount). It never
// repeats raw, which may carry a credential.
func sameConnection(raw string, target httpclient.Target) error {
	if u, err := url.Parse(raw); err == nil && u.User == nil {
		if scope, err := httpclient.LoginScope(u); err == nil {
			if want, err := httpclient.LoginScope(target.BaseURL); err == nil && scope == want {
				return nil
			}
		}
	}
	return remoteProblem("conflict", "the URL is not this directory's connection (%s), bd remote login takes a registered name or that URL", target.String())
}

// loginDestination is the line a directory login prints before it reads a
// token: where the token goes and what TLS trusts there, since a repository
// can ship the connection's http_target.json. With dir "", it is the line of
// a signed-out URL's login (signedOutLogin).
func loginDestination(target httpclient.Target, dir, caPath, caSetting string) string {
	where := fmt.Sprintf("Logging in to %s, this directory's connection (%s)", target.String(), httpclient.TargetPath(dir))
	if dir == "" {
		// A signed-out URL, from a directory not connected to it.
		where = fmt.Sprintf("Logging in to %s, which is signed out", target.String())
	}
	switch {
	case target.BaseURL.Scheme == "http":
		return where + ", over plain http to loopback."
	case caPath == "":
		return where + "; TLS trusts the system roots."
	case caSetting == httpclient.CAFileEnv:
		return fmt.Sprintf("%s; TLS trusts only %s (%s).", where, caPath, httpclient.CAFileEnv)
	default:
		return fmt.Sprintf("%s; TLS trusts only %s (its ca_file).", where, caPath)
	}
}

// Preserve completed effects. Once canceled, never prompt or issue a
// request for another destination, even if the action returns a generic error.
func applyBearerRows(ctx context.Context, rows []bearerReport, revoke bool, action func(*bearerReport) error) bool {
	failed, canceled := false, false
	for i := range rows {
		row := &rows[i]
		if canceled || ctx.Err() != nil {
			row.Failure = classifyRemote(context.Canceled)
		} else if err := action(row); err != nil {
			if ctx.Err() != nil {
				err = context.Canceled
			}
			row.Failure = classifyRemote(err)
		} else if revoke {
			row.Failure = remoteProblem("unsupported", "signed out locally, issuer revocation is unsupported by bearer")
		}
		if row.Failure != nil {
			failed = true
			canceled = row.Failure.Code == remoteCanceled
		}
	}
	return failed
}

func runBearerCommands(cmd *cobra.Command, args []string) error {
	rows, err := bearerSubjects(cmd, args)
	if err != nil {
		return remoteExit(err)
	}
	if cmd.Name() == "providers" {

		var scope string
		if len(rows) > 0 {
			t, err := remoteEndpoint(rows[0].entry)
			if err != nil {
				return remoteExit(err)
			}
			scope, err = httpclient.LoginScope(t.BaseURL)
			if err != nil {
				return remoteExit(err)
			}
		}
		offers := []map[string]any{}
		entries, linked, err := eligibleProviders(scope)
		if err != nil {
			return remoteExit(err)
		}
		for _, p := range entries {
			method := "helper"
			switch p.method {
			case "password":
				method = "provision"
			case "client_credentials":
				method = "machine"
			}
			offer := map[string]any{"id": p.ID, "implementation": "external", "methods": []string{method}, "reason": "configured endpoints"}
			if scope != "" {

				offer["eligible"] = true
				offer["reason"] = "installed locally for the exact resource, no issuer discovery performed"
			}
			if p.NewLogin {
				offer["newLogin"] = true
				offer["reason"] = "new login for a registered endpoint, explicit selection required"
			}
			offers = append(offers, offer)
		}
		if jsonOutput {
			offer := map[string]any{"id": linked, "implementation": "linked", "methods": []string{"provision", "environment"}, "reason": "linked bearer provider"}
			if len(rows) > 0 {
				offer["eligible"] = true
				offer["reason"] = "local bearer provisioning policy only, no service discovery performed"
			}
			return outputJSON(append(offers, offer))
		}
		if quietFlag {
			return nil
		}
		registry, err := config.LoadPersonalRemotes()
		if err != nil {
			return remoteExit(err)
		}
		table := newRemoteTable()
		fmt.Fprintln(table, "ID\tMETHOD\tAPPLIES TO")
		for _, p := range entries {
			method := "Helper"
			switch p.method {
			case "password":
				method = "Static password"
			case "client_credentials":
				method = "OAuth 2.0"
			}
			applies := "Configured endpoints"
			if p.NewLogin {
				applies = "New login"
			} else {
				var aliases []string
				for alias, entry := range registry.Remotes {
					if !personalName.MatchString(alias) {
						continue
					}
					target, e := remoteEndpoint(entry)
					if e != nil {
						continue
					}
					canonical, e := httpclient.LoginScope(target.BaseURL)
					if e == nil && slices.Contains(p.Resources, canonical) {
						aliases = append(aliases, alias)
					}
				}
				slices.Sort(aliases)
				if len(aliases) > 0 {
					applies = strings.Join(aliases, ", ")
				}
			}
			fmt.Fprintf(table, "%s\t%s\t%s\n", p.ID, method, applies)
		}
		fmt.Fprintf(table, "%s\tBearer token\tRegistered endpoints\n", linked)
		return table.Flush()
	}
	revoke, _ := cmd.Flags().GetBool("revoke")
	type outcome struct {
		row bearerReport
		err error
	}
	signedOut := map[string]outcome{}
	failed := applyBearerRows(getRootContext(), rows, revoke, func(row *bearerReport) error {
		if result, ok := signedOut[row.Name]; ok {
			prior := result.row
			row.State, row.Affected, row.Directories = prior.State, prior.Affected, prior.Directories
			row.Provider, row.remoteDisplay = row.entry.Provider, prior.remoteDisplay
			if row.Provider == "" {
				row.Provider = prior.Provider
			}
			return result.err
		}
		err := runBearerAction(cmd, row.Name, row)
		if cmd.Name() == "logout" {
			for _, name := range row.Affected {
				signedOut[name] = outcome{*row, err}
			}
		}
		return err
	})
	table := newRemoteTable()
	if !jsonOutput && !quietFlag && cmd.Name() == "whoami" {
		fmt.Fprintln(table, "REMOTE\tPROVIDER\tIDENTITY\tSOURCE")
	}
	// notes follow the table, on stderr, so the table stays parseable.
	var notes []string
	for i := range rows {
		row := &rows[i]
		if row.HelperAction == "cleanupUnavailable" {
			fmt.Fprintf(cmd.ErrOrStderr(), "%s: signed out locally. Provider configuration changed or is unavailable. External session or cached grant may remain.\n", row.Name)
		}
		if jsonOutput && strings.HasSuffix(row.HelperAction, "Unsupported") && row.State != "" {
			fmt.Fprintf(cmd.ErrOrStderr(), "%s: helper does not support %s, local binding only\n", row.Name, cmd.Name())
		}
		if !jsonOutput {
			if row.Failure != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s\n", row.Name, row.Failure)
				continue
			}
			if quietFlag {
				continue
			}
			label := row.remoteDisplay.Name
			if label == "" {
				label = row.Provider
			}
			if label == "" {
				label = "-"
			}
			switch cmd.Name() {
			case "whoami":
				identity, source := "unknown", "unknown"
				if row.Subject != "" {
					identity, source = row.Subject, "helper-reported"
				}
				fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", row.Name, label, identity, source)
				if row.Unbound > 0 {
					notes = append(notes, fmt.Sprintf("Note: %s at %s no registered name uses; bd remote logout %s removes them, with the URL's own login.", loginsCount(row.Unbound), row.Name, row.Name))
				}
				continue
			case "login", "logout":
				verb := "Logged in to"
				if cmd.Name() == "logout" {
					verb = "Logged out of"
				}
				fmt.Printf("%s %s via %s", verb, row.Name, label)
				if label != row.Provider {
					fmt.Printf(" (%s)", row.Provider)
				}
				if row.Subject != "" {
					fmt.Printf(" (helper-reported subject %q)", row.Subject)
				}
				fmt.Print(".")
				if strings.HasSuffix(row.HelperAction, "Unsupported") {
					fmt.Print(" Helper action unsupported, local binding only.")
				}
				if row.AlsoRemoved > 0 {
					fmt.Printf(" Also removed %s no name used.", loginsCount(row.AlsoRemoved))
				}
			}
			if len(row.Affected) > 1 {
				fmt.Print(" Affected remotes: ", strings.Join(row.Affected, ", "))
			}
			if len(row.Directories) > 0 {
				fmt.Printf(" Affected directories: %q", row.Directories)
			}
			fmt.Println()
		}
	}
	if err := table.Flush(); err != nil {
		return err
	}
	for _, note := range notes {
		fmt.Fprintln(cmd.ErrOrStderr(), note)
	}
	if jsonOutput {
		out := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			out = append(out, row.public(cmd.Name(), revoke))
		}
		if err := outputJSON(out); err != nil {
			return err
		}
	}
	if failed {
		return SilentExit()
	}
	return nil
}
