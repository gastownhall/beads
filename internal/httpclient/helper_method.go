package httpclient

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"time"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/creds"
	"github.com/steveyegge/beads/internal/httpclient/credhelper"
)

// MethodHelper is the credentials-file method that runs a
// beads.credential/v1 helper (engdocs/design/credential-helper-v1.md).
const MethodHelper = "helper"

func init() {
	sectionMethods[MethodHelper] = helperMethod{}
}

// helperMethod is `method = helper`: a SectionMethod and SectionInvalidator
// over internal/httpclient/credhelper.
type helperMethod struct{}

var (
	_ SectionMethod      = helperMethod{}
	_ SectionInvalidator = helperMethod{}
)

func helperConfig(req SectionRequest) (credhelper.Config, error) {
	sec := req.Section
	return credhelper.ParseSection(req.Where, sec.Keys, sec.DuplicateKeys, sec.CaseVariantKeys)
}

// helperTarget is the request's server in the helper protocol's terms. The
// challenge is passed only on a refresh that names the refused token.
func helperTarget(req SectionRequest) credhelper.Target {
	t := credhelper.Target{Origin: req.Origin, Refresh: req.Refresh, RefusedSHA256: req.RefusedSHA256}
	if req.Resource != nil {
		t.Resource = req.Resource.String()
	}
	if req.Refresh && req.RefusedSHA256 != "" && req.Challenge != nil {
		c := req.Challenge
		t.Challenge = credhelper.FilterChallenge(c.Scheme, c.Realm, c.Error, c.Scope, c.ResourceMetadata)
	}
	return t
}

func (helperMethod) Resolve(ctx context.Context, req SectionRequest) (creds.Credential, bool, error) {
	cfg, err := helperConfig(req)
	if err != nil {
		return creds.Credential{}, true, err
	}
	tok, err := credhelper.Resolve(ctx, cfg, helperTarget(req))
	if err != nil {
		return creds.Credential{}, true, err
	}
	// Expiry is the end of the token's reuse window in bd's helper cache, so
	// BearerProvider resolves again then (and the cache runs the helper)
	// instead of holding the token until a server refuses it. A window that
	// has already ended when the answer arrives (a token reported with less
	// than the cache's skew left, a clock ahead of the helper's) is held for
	// minReresolveInterval, as the token command's proactive refresh is, so
	// the helper runs at most that often rather than once per request.
	expiry := tok.ReuseUntil
	if floor := ccNow().Add(minReresolveInterval); expiry.Before(floor) {
		expiry = floor
	}
	return creds.Credential{Value: tok.Value, Kind: creds.KindIdentity, Expiry: expiry}, true, nil
}

// holds reports whether a helper's cached token is refused: only then can
// InvalidateIf drop anything. It is the sectionTokenHolder side that #8851's
// file rung consults before reading the credentials file after a 401; without
// it a registered helper would make every env-token 401 read the file.
func (helperMethod) holds(refused string) bool { return credhelper.Holds(refused) }

func (helperMethod) InvalidateIf(_ context.Context, req SectionRequest, refused string) {
	cfg, err := helperConfig(req)
	if err != nil {
		return
	}
	credhelper.InvalidateIf(cfg, helperTarget(req), refused)
}

// Describe reports the helper's name, resolved path, helper.<key> keys
// (names only: values are configuration a helper reads, shown by name so
// a status never prints what a user may have mistaken for a place to put a
// secret) and the process cache. It never runs the helper.
func (helperMethod) Describe(req SectionRequest) MethodStatus {
	cfg, err := helperConfig(req)
	if err != nil {
		return MethodStatus{Err: err}
	}
	ms := MethodStatus{Details: []MethodDetail{{Name: "helper", Value: cfg.Name()}}}
	exe, exeErr := cfg.Executable()
	if exeErr == nil {
		ms.Details = append(ms.Details, MethodDetail{Name: "path", Value: exe})
	}
	keys := make([]string, 0, len(cfg.Keys))
	for k := range cfg.Keys {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		ms.Details = append(ms.Details, MethodDetail{Name: "config", Value: credhelper.ConfigKeyPrefix + k})
	}
	if exeErr != nil {
		ms.Err = exeErr
		return ms
	}
	st := credhelper.Describe(cfg, exe, helperTarget(req))
	cs := &CacheStatus{
		Mode:   CacheProcess,
		State:  st.State,
		Detail: "the helper runs on first use in each bd process and its token is reused until it expires; bd auth status does not run it",
	}
	if !st.Expires.IsZero() {
		exp := st.Expires
		cs.Expires = &exp
	}
	ms.Cache = cs
	return ms
}

// HelperSession is what a helper's login or logout reported.
type HelperSession struct {
	// Helper is the helper's display name.
	Helper  string
	Subject string
	// Expires is when the helper's session ends, when it said.
	Expires time.Time
}

// ErrNoHelperSection reports that the credentials file has no
// `method = helper` section for the server.
var ErrNoHelperSection = errors.New("no method = helper section in the credentials file for this server")

// RunHelperLogin runs the login action of the helper the credentials file
// configures for base, in the foreground (bd auth login). It is internal
// API for that verb; no CLI verb calls it yet.
func RunHelperLogin(ctx context.Context, base *url.URL) (HelperSession, error) {
	return runHelperSession(ctx, base, credhelper.Login)
}

// RunHelperLogout runs the logout action of the helper the credentials file
// configures for base and drops this process's cached token (bd auth
// logout). Internal API for that verb.
func RunHelperLogout(ctx context.Context, base *url.URL) (HelperSession, error) {
	return runHelperSession(ctx, base, credhelper.Logout)
}

func runHelperSession(ctx context.Context, base *url.URL, run func(context.Context, credhelper.Config, credhelper.Target) (credhelper.Session, error)) (HelperSession, error) {
	src := newCredentialsFileTokenSource(base, nil)
	if src.Host == "" || src.Port <= 0 {
		return HelperSession{}, ErrNoHelperSection
	}
	sec, err := configfile.ReadCredentialsSection(src.Host, src.Port)
	if err != nil {
		return HelperSession{}, err
	}
	if sec == nil || sec.Keys["method"] != MethodHelper {
		return HelperSession{}, fmt.Errorf("%s: %w", src.sectionLabel(), ErrNoHelperSection)
	}
	req := src.request(sec)
	cfg, err := helperConfig(req)
	if err != nil {
		return HelperSession{}, err
	}
	s, err := run(ctx, cfg, helperTarget(req))
	if err != nil {
		return HelperSession{}, err
	}
	return HelperSession{Helper: cfg.Name(), Subject: s.Subject, Expires: s.Expires}, nil
}
