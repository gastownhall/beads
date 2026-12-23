package httpclient

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient/credhelper"
)

// Outcomes of AuthLogin and AuthLogout (bd auth login|logout --json
// "outcome"). Part of that schema.
const (
	OutcomeLoggedIn  = "logged_in"
	OutcomeLoggedOut = "logged_out"
	// OutcomeNothingToDo: the credential in use is not one bd logs in to or
	// out of (an env rung, a static password, a method without the verb).
	OutcomeNothingToDo = "nothing_to_do"
)

// SessionResult is what a method's login or logout reported. It never holds
// a token or a secret.
type SessionResult struct {
	// Helper is a helper's display name (method = helper).
	Helper string
	// Subject is who the session is for, when the method said.
	Subject string
	// Expires is when the helper's session, or the minted token, ends; zero
	// when unknown.
	Expires time.Time
	// Removed counts the stored token entries a logout deleted.
	Removed int
}

// SectionLogin is the optional half of a SectionMethod that has a login
// step (bd auth login): method = helper runs the helper's login action,
// method = client_credentials mints once to prove the configuration.
type SectionLogin interface {
	Login(ctx context.Context, req SectionRequest) (SessionResult, error)
}

// SectionSessionLogout is the optional half of a SectionMethod whose logout
// runs something and so takes the command's context (method = helper runs
// the helper's logout action). A method that only forgets stored tokens
// implements SectionLogout instead.
type SectionSessionLogout interface {
	SessionLogout(ctx context.Context, req SectionRequest) (SessionResult, error)
}

// ErrNoCredentialSection reports that the credentials file has no section
// for the server, or one that supplies no credential.
var ErrNoCredentialSection = errors.New("the credentials file has no section that supplies a credential for this server")

// AuthSessionReport is what bd auth login or logout did. Every field is a
// name, a path, a state or a non-secret value.
type AuthSessionReport struct {
	// Origin is the server, scheme://host:port.
	Origin string
	// Rung is the ladder rung in use (LadderStatus.Active).
	Rung string
	// Variable is an env rung's variable name.
	Variable string
	// File and Section are the credentials file and the section spelling
	// that matched ("" when it has none).
	File, Section string
	// Spelling is the section name bd looks up first for the server
	// (without brackets): what to add when there is no section.
	Spelling string
	// Method is the section's mechanism: a method name or MechanismPassword.
	Method string
	// Outcome is OutcomeLoggedIn, OutcomeLoggedOut or OutcomeNothingToDo.
	Outcome string
	// Reason says, for OutcomeNothingToDo, why and how the credential is
	// configured.
	Reason string
	// Shadowed reports a credentials-file section that an env rung hides.
	Shadowed bool
	SessionResult
}

// AuthLogin runs bd auth login for base: the login step of the method the
// credentials file's section selects. An env rung in use, a static password
// or a method without a login step is OutcomeNothingToDo, not an error.
func AuthLogin(ctx context.Context, base *url.URL) (AuthSessionReport, error) {
	return authSession(ctx, base, true)
}

// AuthLogout runs bd auth logout for base: the method's logout (a helper's
// logout action, or deleting client_credentials tokens). It never touches a
// file bd does not own.
func AuthLogout(ctx context.Context, base *url.URL) (AuthSessionReport, error) {
	return authSession(ctx, base, false)
}

func authSession(ctx context.Context, base *url.URL, login bool) (AuthSessionReport, error) {
	if base == nil || base.Host == "" {
		return AuthSessionReport{}, errors.New("no server url")
	}
	verb := "log out of"
	if login {
		verb = "log in to"
	}
	st := LadderStatusFor(base)
	rep := AuthSessionReport{Origin: st.Origin, Rung: st.Active}
	var file *RungStatus
	for i := range st.Rungs {
		r := &st.Rungs[i]
		if r.Rung == RungCredentialsFile {
			file = r
			if r.File != nil {
				rep.File, rep.Section = r.File.Path, r.File.Section
				if len(r.File.Spellings) > 0 {
					rep.Spelling = r.File.Spellings[0]
				}
			}
		}
		if r.Rung == st.Active {
			rep.Variable = r.Variable
		}
	}
	switch st.Active {
	case RungEnvToken, RungEnvCommand:
		if st.Err != nil {
			// A broken env rung is not "nothing to do": every command fails
			// closed on it, so say what is wrong, as bd auth status does.
			return rep, st.Err
		}
		rep.Outcome = OutcomeNothingToDo
		rep.Shadowed = file != nil && file.Shadowed
		what := "a static token"
		if st.Active == RungEnvCommand {
			what = "a token command"
		}
		rep.Reason = fmt.Sprintf("the credential for %s comes from %s in %s, which bd cannot %s; change or unset %s", st.Origin, what, rep.Variable, verb, rep.Variable)
		if rep.Shadowed {
			if login {
				rep.Reason += " (it hides the credentials file's section)"
			} else {
				rep.Reason += fmt.Sprintf(" (it hides the credentials file's section, whose cached tokens stay until %s is unset and bd auth logout is run again)", rep.Variable)
			}
		}
		return rep, nil
	}
	if file == nil || file.State == StateNotFound || file.State == StateNoCredential {
		return rep, fmt.Errorf("%s: %w", st.Origin, ErrNoCredentialSection)
	}
	// A broken rung (StateError) is not refused here: the read and the plan
	// below report a broken file or section, and the method reports its own
	// configuration error, except where the verb does not need what is
	// broken (a client_credentials logout reads no secret).

	src := newCredentialsFileTokenSource(base, nil)
	sec, err := configfile.ReadCredentialsSection(src.Host, src.Port)
	if err != nil {
		return rep, err
	}
	if sec == nil {
		return rep, fmt.Errorf("%s: %w", st.Origin, ErrNoCredentialSection)
	}
	req := src.request(sec)
	plan := planSection(sec, req.Where)
	if plan.err != nil {
		return rep, plan.err
	}
	rep.Method = plan.mechanism
	if plan.impl == nil {
		rep.Outcome = OutcomeNothingToDo
		rep.Reason = fmt.Sprintf("the credential for %s is the static password in %s, which bd cannot %s; edit the section to change it", st.Origin, req.Where, verb)
		return rep, nil
	}
	nothing := func() (AuthSessionReport, error) {
		rep.Outcome = OutcomeNothingToDo
		rep.Reason = fmt.Sprintf("method %s in %s has nothing to %s", methodLabel(plan.method), req.Where, verb)
		return rep, nil
	}
	// A helper answering unsupported_action has no login or logout step (the
	// actions are optional in beads.credential/v1): nothing to do, not a
	// failure. The reason says the helper does not support the action, as
	// the protocol page does, and names the helper.
	unsupported := func(err error) bool {
		var he *credhelper.Error
		if !errors.As(err, &he) || he.Code != credhelper.CodeUnsupportedAction {
			return false
		}
		rep.SessionResult.Helper = credhelper.Sanitize(he.Helper)
		return true
	}
	notSupported := func() (AuthSessionReport, error) {
		rep.Outcome = OutcomeNothingToDo
		action := "logout"
		if login {
			action = "login"
		}
		rep.Reason = fmt.Sprintf("helper %s does not support %s", rep.SessionResult.Helper, action)
		return rep, nil
	}
	if login {
		m, ok := plan.impl.(SectionLogin)
		if !ok {
			return nothing()
		}
		res, err := m.Login(ctx, req)
		if unsupported(err) {
			return notSupported()
		}
		if err != nil {
			return rep, err
		}
		rep.Outcome, rep.SessionResult = OutcomeLoggedIn, res
		return rep, nil
	}
	switch m := plan.impl.(type) {
	case SectionSessionLogout:
		res, err := m.SessionLogout(ctx, req)
		if unsupported(err) {
			return notSupported()
		}
		if err != nil {
			return rep, err
		}
		rep.Outcome, rep.SessionResult = OutcomeLoggedOut, res
	case SectionLogout:
		n, err := m.Logout(ctx, req)
		if err != nil {
			if errors.Is(err, ErrCacheNotCleared) {
				rep.Removed = n
				rep.Reason = fmt.Sprintf("the section's tokens in this process were dropped and %d cache entries removed, but bd's token cache was not fully cleared; fix what the error names and run bd auth logout again", n)
			}
			return rep, err
		}
		rep.Outcome, rep.Removed = OutcomeLoggedOut, n
	default:
		return nothing()
	}
	return rep, nil
}

var (
	_ SectionLogin         = helperMethod{}
	_ SectionSessionLogout = helperMethod{}
	_ SectionLogin         = clientCredentialsMethod{}
	_ SectionLogout        = clientCredentialsMethod{}
)

// Login runs the helper's login action in bd's foreground process group,
// with the user's terminal (credhelper.Login).
func (helperMethod) Login(ctx context.Context, req SectionRequest) (SessionResult, error) {
	return helperSession(ctx, req, true)
}

// SessionLogout runs the helper's logout action in a process group of its
// own, killed on interrupt (credhelper.Logout).
func (helperMethod) SessionLogout(ctx context.Context, req SectionRequest) (SessionResult, error) {
	return helperSession(ctx, req, false)
}

func helperSession(ctx context.Context, req SectionRequest, login bool) (SessionResult, error) {
	cfg, err := helperConfig(req)
	if err != nil {
		return SessionResult{}, err
	}
	run := credhelper.Logout
	if login {
		run = credhelper.Login
	}
	s, err := run(ctx, cfg, helperTarget(req))
	if err != nil {
		return SessionResult{}, err
	}
	return SessionResult{Helper: cfg.Name(), Subject: s.Subject, Expires: s.Expires}, nil
}

// Login mints one token with the section's configuration, whatever the
// cache holds, so it proves the client id and secret work now; the token
// is kept for the next request. It reports the token's expiry, never the
// token.
func (clientCredentialsMethod) Login(ctx context.Context, req SectionRequest) (SessionResult, error) {
	cfg, err := parseClientCredentials(req.Section, req.Where)
	if err != nil {
		return SessionResult{}, err
	}
	secret, err := cfg.readSecret()
	if err != nil {
		return SessionResult{}, err
	}
	defer clear(secret)
	store := ccStoreFor(cfg, req.Section)
	key := cfg.key(secret, store.hmacKey())
	unlock, err := store.lock(ctx, key)
	if err != nil {
		return SessionResult{}, fmt.Errorf("%s: method client_credentials: %w", cfg.where, err)
	}
	defer unlock()
	tok, err := cfg.mint(ctx, secret)
	if err != nil {
		return SessionResult{}, err
	}
	store.save(key, tok)
	return SessionResult{Expires: tok.issued.Add(tok.lifetime)}, nil
}

// NamedSection selects exactly one already matched personal section. It
// deliberately has no environment, command or other file fallback rungs.
type NamedSection struct {
	req     SectionRequest
	plan    sectionPlan
	machine *ccConfig
}

func NewNamedSection(sec *configfile.CredentialsSection) (NamedSection, error) {
	n := NamedSection{req: SectionRequest{Section: sec, Where: "selected remote section"}, plan: planSection(sec, "selected remote section")}
	if n.plan.err != nil {
		return n, n.plan.err
	}
	switch n.plan.method {
	case "client_credentials":
		cfg, err := parseClientCredentials(sec, n.req.Where)
		n.machine = &cfg
		return n, err
	case "":
		if len(sec.Keys) == 1 && n.plan.password != "" {
			return n, nil
		}
	}
	return n, errors.New("invalid remote credential method")
}

func (n NamedSection) Session(ctx context.Context, login bool) error {
	if n.plan.impl == nil {
		return nil
	}
	if login {
		_, err := n.plan.impl.(SectionLogin).Login(ctx, n.req)
		return err
	}
	_, err := n.plan.impl.(SectionLogout).Logout(ctx, n.req)
	return err
}

// CacheStatus returns only the public cache facts, never local paths.
func (n NamedSection) CacheStatus() *CacheStatus {
	if n.machine == nil {
		return nil
	}
	cache := ccDescribeCache(*n.machine, n.req.Section)
	cache.Detail = ""
	return cache
}

func (n NamedSection) Resolve(ctx context.Context) (string, error) {
	if n.plan.impl == nil {
		return n.plan.password, nil
	}
	c, ok, err := n.plan.impl.Resolve(ctx, n.req)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("no credential for selected remote")
	}
	return c.Value, nil
}
