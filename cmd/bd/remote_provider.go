package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/credhelper"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

var errHelperInteraction = remoteProblem("unavailable", "helper needs interaction, run bd remote login NAME --provider ID")
var errWrongEndpoint = remoteProblem("untrusted", "provider is not configured for this endpoint, run bd remote providers NAME")
var errUnknownProvider = remoteProblem("unsupported", "unknown provider, run bd remote providers NAME")
var errProvider = remoteProblem("unavailable", "external authentication failed, check the installed provider")
var errTrust = remoteProblem("untrusted", "check the local authentication catalog, permissions, digests and resource policy")
var errProvidersUnsupported = remoteProblem("unsupported", "external providers are unsupported on this platform, where bd cannot check who owns authn.json or the credentials file; use --with-token or --token-env")

var providersIgnored sync.Once

// noteProvidersIgnored says once per process, in a build that cannot check
// file ownership (ownerChecked is false) and only when the user has
// configured external providers, that bd remote ignores them.
func noteProvidersIgnored() {
	providersIgnored.Do(func() {
		if providersConfigured() {
			fmt.Fprintln(os.Stderr, `Note: bd remote ignores authn.json and the credentials file's [remote "ID"] sections on this platform, where it cannot check who owns them; bearer logins (--with-token, --token-env) still work.`)
		}
	})
}

// providersConfigured reports whether a provider catalog exists, or the
// credentials file has a [remote "ID"] section. It reads the file only to
// decide whether to say so, and acts on nothing in it.
func providersConfigured() bool {
	var dirs []string
	if root, err := config.UserConfigDir(); err == nil {
		dirs = append(dirs, filepath.Join(root, "bd"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".config", "bd"))
	}
	for _, dir := range dirs {
		if _, err := os.Lstat(filepath.Join(dir, "authn.json")); err == nil {
			return true
		}
	}
	f, err := os.Open(configfile.CredentialsFilePath()) // #nosec G304 -- the user's own credentials file, read only to decide whether to print the note
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 1<<20))
	return err == nil && bytes.Contains(data, []byte(`[remote "`))
}

type providerSpec struct {
	NewLogin bool `json:"newLogin,omitempty"`
	// OnboardingAccount is the account handle bd derives for a new-login
	// provider and the resource it onboards, sent in the request's
	// onboarding extension, never in config. Part of the pin.
	OnboardingAccount string `json:"onboardingAccount,omitempty"`
	method, source    string
	section           *httpclient.NamedSection
	ID                string            `json:"id"`
	Helper            string            `json:"helper"`
	Config            map[string]string `json:"config"`
	Resources         []string          `json:"resources"`
}

func (p providerSpec) pin() string {
	data, _ := json.Marshal(p)
	if p.source != "" {
		data = append(data, []byte("\x00"+p.source+"\x00"+p.method)...)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func providerCatalog() ([]providerSpec, error) {
	if config.IsDotenvKey("HOME") || config.IsDotenvKey("XDG_CONFIG_HOME") {
		return nil, errTrust
	}
	root, err := config.UserConfigDir()
	if err != nil || !filepath.IsAbs(root) {
		return nil, errTrust
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return nil, errTrust
	}
	file := ""
	var info os.FileInfo
	for _, candidate := range []string{filepath.Join(root, "bd", "authn.json"), filepath.Join(home, ".config", "bd", "authn.json")} {
		if candidate == file {
			continue
		}
		st, statErr := os.Lstat(candidate)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return nil, errTrust
		}
		if file != "" && !os.SameFile(info, st) {
			return nil, remoteProblem("conflict", "found two authentication catalogs, keep only one")
		}
		file, info = candidate, st
	}
	if file == "" {
		return nil, nil
	}
	dir := filepath.Dir(file)
	if !info.Mode().IsRegular() || !providerOwner(info) || info.Mode().Perm()&0077 != 0 || info.Size() > 1<<20 {
		return nil, errTrust
	}
	if parent, err := os.Lstat(dir); err != nil || !parent.IsDir() || !providerOwner(parent) || parent.Mode().Perm()&0022 != 0 {
		return nil, errTrust
	}
	f, err := openPersonalFile(file)
	if err != nil {
		return nil, errTrust
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, errTrust
	}
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return nil, errTrust
	}
	var entries []providerSpec
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&entries) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errTrust
	}
	seen := map[string]bool{}
	for i := range entries {
		p := &entries[i]
		if p.ID == "linked-bearer" || !personalName.MatchString(p.ID) || seen[p.ID] || filepath.Clean(p.Helper) != p.Helper {
			return nil, errTrust
		}
		if p.NewLogin {
			if !filepath.IsAbs(p.Helper) || p.Resources != nil {
				return nil, errTrust
			}
			st, e := os.Stat(p.Helper)
			if e != nil || !st.Mode().IsRegular() || !trustedLoginExecutable(st) || st.Mode().Perm()&0111 == 0 || st.Mode().Perm()&0022 != 0 {
				return nil, remoteProblem("untrusted", "new login requires a trusted absolute helper executable, check bd remote providers NAME")
			}
		} else if len(p.Resources) == 0 || strings.TrimSpace(p.Config["account"]) == "" {
			return nil, errTrust
		}
		if _, err := credhelper.ParseSection(p.ID, map[string]string{"helper": p.Helper}, nil, nil); err != nil {
			return nil, errTrust
		}
		for j, raw := range p.Resources {
			u, err := url.Parse(raw)
			if err != nil {
				return nil, errTrust
			}
			canonical, err := httpclient.LoginScope(u)
			if err != nil || strings.Contains(raw, "#") {
				return nil, errTrust
			}
			p.Resources[j] = canonical
		}
		seen[p.ID] = true
	}
	return entries, nil
}

func installedProvider(id, resource, pin string) (providerSpec, error) {
	entries, err := allProviders(resource)
	if err != nil {
		return providerSpec{}, err
	}
	for _, p := range entries {
		if p.ID == id {
			if p.section == nil && !filepath.IsAbs(p.Helper) {
				if config.IsDotenvKey("PATH") {
					return providerSpec{}, errTrust
				}
				cfg := credhelper.Config{Where: p.ID, Helper: p.Helper}
				p.Helper, err = cfg.Executable()
				if err != nil {
					return providerSpec{}, errProvider
				}
			}
			if p.NewLogin {
				_, target, e := p.helper(resource)
				if e != nil {
					return providerSpec{}, e
				}
				p.OnboardingAccount = fmt.Sprintf("bd-%x", sha256.Sum256([]byte(p.ID+"\x00"+target.Resource)))
			} else if !slices.Contains(p.Resources, resource) {
				return providerSpec{}, errWrongEndpoint
			}
			if p.method == "password" {
				mac, e := p.section.PasswordPin(pin == "")
				if e != nil {
					return providerSpec{}, remoteProblem("unavailable", "cannot verify private credentials key for provider %s", p.ID)
				}
				p.Config = map[string]string{"password": mac}
			}
			if pin != "" && p.pin() != pin {
				return providerSpec{}, errTrust
			}
			return p, nil
		}
	}
	if !ownerChecked {
		return providerSpec{}, errProvidersUnsupported
	}
	if pin != "" {
		return providerSpec{}, errProvider
	}
	return providerSpec{}, errUnknownProvider
}

// Helper state belongs to the configured account, never to a remote alias.
func (p providerSpec) account(resource string) remoteAccount {
	return remoteAccount{Resource: resource, Provider: p.ID, Pin: p.pin(), Handle: fmt.Sprintf("%x", sha256.Sum256([]byte(p.identity())))}
}

func (a remoteAccount) installed(scope string) (providerSpec, error) {
	p, err := installedProvider(a.Provider, scope, a.Pin)
	if err != nil {
		return p, err
	}
	u, err := url.Parse(a.Resource)
	if err != nil {
		return p, errTrust
	}
	canonical, err := httpclient.LoginScope(u)
	a.Display = remoteDisplay{}
	if err != nil || canonical != scope || a != p.account(a.Resource) {
		return p, errTrust
	}
	return p, nil
}

// The provider has already been revalidated for this exact scope.
func (p providerSpec) helper(scope string) (credhelper.Config, credhelper.Target, error) {
	var cfg credhelper.Config
	var target credhelper.Target
	u, err := url.Parse(scope)
	if err != nil || u.Port() == "" {
		return cfg, target, errTrust
	}
	host := u.Hostname()
	target.Origin = u.Scheme + "://" + net.JoinHostPort(host, u.Port())
	target.Resource = target.Origin + u.EscapedPath()
	if u.Scheme == "https" && u.Port() == "443" || u.Scheme == "http" && u.Port() == "80" {
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		target.Resource = u.Scheme + "://" + host + u.EscapedPath()
	}
	cfg = credhelper.Config{Helper: p.Helper, Keys: p.Config, Where: p.ID}
	if p.NewLogin {
		cfg.Onboarding = &credhelper.Onboarding{Account: p.OnboardingAccount}
	}
	return cfg, target, nil
}

func helperError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	var e *credhelper.Error
	if errors.As(err, &e) {
		selection := selectedLogin.Load()
		if diagnostic := e.Diagnostic(); diagnostic != "" && (selection == nil || !selection.quiet) {
			fmt.Fprintln(os.Stderr, "credential helper:", diagnostic)
		}
		switch e.Code {
		case credhelper.CodeInteractionRequired:
			return errHelperInteraction
		case credhelper.CodeAccessDenied:
			return remoteProblem("unavailable", "helper denied access (access_denied)")
		case credhelper.CodeUnsupportedVersion:
			return remoteProblem("unsupported", "helper does not support beads.credential/v1")
		case credhelper.CodeInvalidRequest:
			return remoteProblem("invalid", "helper rejected the request, check its local configuration")
		}
	}
	return errProvider
}

func (a remoteAccount) session(ctx context.Context, scope string, login bool, report *bearerReport) (bool, error) {
	p, err := a.installed(scope)
	if err != nil {
		return false, err
	}
	if p.section != nil {
		if err := p.section.Session(ctx, login); err != nil {
			if errors.Is(err, context.Canceled) {
				return false, context.Canceled
			}
			return false, remoteProblem("unavailable", "provider %s: check client_secret_file or client_secret_env, token_endpoint and cache permissions", p.ID)
		}
		return true, nil
	}
	cfg, target, err := p.helper(scope)
	if err != nil {
		return false, err
	}
	action := credhelper.Logout
	if login {
		action = credhelper.Login
	}
	session, err := action(ctx, cfg, target)
	if err == nil && report != nil {
		report.observe(session.Provider, session.Subject)
	}
	var e *credhelper.Error
	if errors.As(err, &e) && e.Code == credhelper.CodeUnsupportedAction {
		if login && p.NewLogin {
			return false, remoteProblem("unsupported", "new login requires helper login support, run bd remote providers NAME")
		}
		return false, nil
	}
	return err == nil, helperError(err)
}

func (a remoteAccount) get(ctx context.Context, scope string, info wire.RefreshInfo) (credhelper.Token, error) {
	p, err := a.installed(scope)
	if err != nil {
		return credhelper.Token{}, err
	}
	return p.get(ctx, scope, info)
}
func (p providerSpec) get(ctx context.Context, scope string, info wire.RefreshInfo) (credhelper.Token, error) {
	if p.section != nil {
		value, e := p.section.Resolve(ctx)
		if e != nil || checkBearer(value) != nil {
			return credhelper.Token{}, remoteProblem("unavailable", "provider %s: cannot resolve credentials, check the selected section", p.ID)
		}
		return credhelper.Token{Value: value}, nil
	}
	cfg, t, err := p.helper(scope)
	if err != nil {
		return credhelper.Token{}, err
	}
	if refused, ok := strings.CutPrefix(info.Refused, "Bearer "); ok && refused != "" {
		t.Refresh = true
		t.RefusedSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(refused)))
		if c := info.Challenge; c != nil {
			t.Challenge = credhelper.FilterChallenge(c.Scheme, c.Realm, c.Error, c.Scope, c.ResourceMetadata)
		}
	}
	token, err := credhelper.Resolve(ctx, cfg, t)
	if err != nil {
		return credhelper.Token{}, helperError(err)
	}
	if checkBearer(token.Value) != nil {
		return credhelper.Token{}, errProvider
	}
	if strings.Contains(token.Subject, token.Value) {
		token.Subject = ""
	}
	return token, nil
}

func externalBearer(base *url.URL) httpclient.ExternalBearer {
	sel := selectedLogin.Load()
	if sel == nil || sel.external == nil {
		return nil
	}
	return func(ctx context.Context, info wire.RefreshInfo) (string, *httpclient.NamedSection, error) {
		scope, err := httpclient.LoginScope(base)
		if err != nil || scope != sel.scope {
			return "", nil, errTrust
		}
		p, err := sel.external.installed(scope)
		if err != nil {
			return "", nil, err
		}
		token, err := p.get(ctx, scope, info)
		if err == nil && !sel.quiet && sel.account == "" {
			d := remoteDisplay{}
			d.observe(token.Provider, token.Subject)
			sel.metadata.Store(&d)
		}
		return token.Value, p.section, err
	}
}

func eligibleProviders(scope string) ([]providerSpec, string, error) {
	entries, err := allProviders(scope)
	if err != nil {
		return nil, "", err
	}
	linked := "bearer"
	var eligible []providerSpec
	for _, p := range entries {
		if p.ID == "bearer" {
			linked = "linked-bearer"
		}
		if p.NewLogin || scope == "" || slices.Contains(p.Resources, scope) {
			eligible = append(eligible, p)
		}
	}
	return eligible, linked, nil
}

func selectProvider(cmd *cobra.Command, entry config.NamedRemote, scope string) (*providerSpec, string, error) {
	id, _ := cmd.Flags().GetString("provider")
	browser, _ := cmd.Flags().GetBool("browser")
	device, _ := cmd.Flags().GetBool("device")
	if browser || device {
		return nil, "", remoteProblem("unsupported", "method selection is unsupported, use --provider and configure the helper locally")
	}
	entries, linked, err := eligibleProviders(scope)
	if err != nil {
		return nil, "", err
	}
	input := cmd.Flags().Changed("token-file") || cmd.Flags().Changed("token-env") || cmd.Flags().Changed("with-token")
	if !cmd.Flags().Changed("provider") {
		switch {
		case input:
			id = linked
		case entry.Provider != "":
			id = entry.Provider
		case entry.Account != "" || len(entries) == 0:
			id = linked
		default:
			ids := []string{linked}
			for _, p := range entries {
				ids = append(ids, p.ID)
			}
			slices.Sort(ids)
			return nil, "", remoteProblem("ambiguous", "choose --provider from %s", strings.Join(ids, ", "))
		}
		if !input && entry.Provider != "" && id == linked {
			return nil, "", errProvider
		}
	}
	if id == linked {
		return nil, linked, nil
	}
	p, err := installedProvider(id, scope, "")
	if err != nil {
		if !cmd.Flags().Changed("provider") && errors.Is(err, errUnknownProvider) {
			err = errProvider
		}
		return nil, "", err
	}
	if p.NewLogin && !cmd.Flags().Changed("provider") {
		return nil, "", remoteProblem("invalid", "new login requires remote login NAME --provider ID")
	}
	if input {
		return nil, "", remoteProblem("unsupported", "helpers manage credentials directly")
	}
	return &p, id, nil
}

// The account lock spans lookup and activation. Two concurrent first logins
// must not both decide it is safe to mutate the same helper session.
func (row *remoteLogins) prepareHelper(ctx context.Context, scope, resource string, candidate *stagedLogin, report *bearerReport) (bool, error) {
	p := report.provider
	candidate.source = p.account(resource)
	bound := false
	for key, existing := range row.Accounts {
		if existing.Handle != candidate.source.Handle {
			continue
		}
		// A rotated password is inert until explicit login verifies it. Never
		// repin the old handle in place: other aliases must stay signed out.
		if p.method == "password" && existing.Provider == p.ID && existing.Pin != candidate.source.Pin {
			bound = true
			continue
		}
		prior, err := existing.installed(scope)
		if err != nil {
			return false, err
		}
		if prior.NewLogin != p.NewLogin || !maps.Equal(prior.Config, p.Config) {
			return false, remoteProblem("conflict", "account already bound with different settings, select a separate account or log out first")
		}
		bound = true
		// Preserve each provider label and its own configuration pin.
		if existing.Provider == p.ID {
			candidate.source, candidate.account = existing, key
		}
	}
	// The protected probe performs get. Never call login on a bound account.
	if bound {
		return true, nil
	}
	supported, err := candidate.source.session(ctx, scope, true, report)
	if err != nil {
		return false, err
	}
	report.HelperAction = "login"
	if !supported {
		report.HelperAction = "loginUnsupported"
	}
	return false, nil
}

// Display data is scoped to the saved login. Never use these values to
// select an installation or decide whether accounts share credentials.
type remoteDisplay struct {
	Info    credhelper.ProviderInfo `json:"providerInfo,omitzero"`
	Name    string                  `json:"providerName,omitempty"`
	Grant   string                  `json:"grant,omitempty"`
	Subject string                  `json:"helperSubject,omitempty"`
}

func (d *remoteDisplay) observe(info credhelper.ProviderInfo, subject string) {
	if info = info.Safe(); info.ID != "" {
		d.Info = info
		d.Name = info.Name
	}
	if subject != "" {
		d.Subject = authSanitize(credhelper.Sanitize(subject))
	}
}
func (d remoteDisplay) add(out map[string]any) {
	if d.Name != "" {
		out["providerName"] = d.Name
	}
	if d.Info.ID != "" {
		out["providerInfo"] = d.Info
	}
	if d.Grant != "" {
		out["grant"] = d.Grant
	}
}
func providerDisplay(p *providerSpec) remoteDisplay {
	id, name, grant := "bearer", "Bearer token", ""
	if p != nil {
		switch p.method {
		case "password":
			id, name = "password", "Static password"
		case "client_credentials":
			id, name, grant = "client_credentials", "OAuth 2.0", "Client credentials"
		default:
			base := strings.TrimPrefix(filepath.Base(p.Helper), "bd-credential-")
			return remoteDisplay{Name: authSanitize(credhelper.Sanitize(base))}
		}
	}
	return remoteDisplay{Info: credhelper.ProviderInfo{ID: id, Name: name}, Name: name, Grant: grant}
}

func (a remoteAccount) display() remoteDisplay {
	if a.Provider == "" {
		return providerDisplay(nil)
	}
	d := a.Display
	d.Info = d.Info.Safe()
	d.Name = authSanitize(credhelper.Sanitize(d.Name))
	d.Subject = authSanitize(credhelper.Sanitize(d.Subject))
	d.Grant = authSanitize(credhelper.Sanitize(d.Grant))
	if d.Name == "" {
		d.Name = a.Provider
	}
	return d
}

func savedDisplay(entry config.NamedRemote) (remoteDisplay, string) {
	if entry.Account == "" {
		return remoteDisplay{}, "signedOut"
	}
	file, err := loginFile()
	if err != nil {
		return remoteDisplay{}, "unavailable"
	}
	book, err := loadLoginBook(file)
	if err != nil {
		return remoteDisplay{}, "unavailable"
	}
	u, err := url.Parse(entry.URL)
	if err != nil {
		return remoteDisplay{}, "unavailable"
	}
	scope, err := httpclient.LoginScope(u)
	if err != nil {
		return remoteDisplay{}, "unavailable"
	}
	a, ok := book.row(scope).Accounts[entry.Account]
	if !ok || a.Provider != entry.Provider {
		return remoteDisplay{}, "signedOut"
	}
	return a.display(), "signedIn"
}
func newRemoteTable() *tabwriter.Writer { return tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0) }
