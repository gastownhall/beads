package httpclient

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/creds"
	"github.com/steveyegge/beads/internal/httpclient/oauth"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/testutil/bazeltest"
)

// Canary values: never real credentials. No error, warning or header bound
// for the wrong host may contain any of them.
const (
	ccSecret   = "canary-cc-secret-7f3a"
	ccClientID = "canary-client-id"
	ccTokenPre = "canary-cc-token-"
)

// tokenAS is an httptest token endpoint. Each successful mint answers
// ccTokenPre+<n>, n counting from 1.
type tokenAS struct {
	srv   *httptest.Server
	mints atomic.Int64
	hits  atomic.Int64

	mu   sync.Mutex
	reqs []*http.Request
	form []url.Values
	// respond, when set, answers hit n (from 1) instead of the default.
	respond func(n int64, w http.ResponseWriter, r *http.Request) bool
	// expiresIn is the default answer's expires_in ("" leaves it out).
	expiresIn string
}

func newTokenAS(t *testing.T) *tokenAS {
	t.Helper()
	as := &tokenAS{expiresIn: "3600"}
	as.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := as.hits.Add(1)
		_ = r.ParseForm()
		as.mu.Lock()
		as.reqs = append(as.reqs, r.Clone(context.Background()))
		as.form = append(as.form, r.PostForm)
		as.mu.Unlock()
		if as.respond != nil && as.respond(n, w, r) {
			return
		}
		m := as.mints.Add(1)
		w.Header().Set("Content-Type", "application/json")
		exp := ""
		if as.expiresIn != "" {
			exp = `,"expires_in":` + as.expiresIn
		}
		fmt.Fprintf(w, `{"access_token":"%s%d","token_type":"Bearer"%s}`, ccTokenPre, m, exp)
	}))
	t.Cleanup(as.srv.Close)
	return as
}

func (as *tokenAS) endpoint() string { return as.srv.URL + "/oauth2/token" }

func (as *tokenAS) lastRequest(t *testing.T) (*http.Request, url.Values) {
	t.Helper()
	as.mu.Lock()
	defer as.mu.Unlock()
	if len(as.reqs) == 0 {
		t.Fatal("the token endpoint saw no request")
	}
	return as.reqs[len(as.reqs)-1], as.form[len(as.form)-1]
}

// dataServer is the beads server: it records every Authorization header and
// refuses the tokens in refuse with a Bearer challenge.
type dataServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	seen   []string
	refuse map[string]bool
	// hold, when set, holds every refused request until n have arrived.
	hold *gate
}

func newDataServer(t *testing.T, refuse ...string) *dataServer {
	t.Helper()
	d := &dataServer{refuse: map[string]bool{}}
	for _, tok := range refuse {
		d.refuse["Bearer "+tok] = true
	}
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		d.mu.Lock()
		d.seen = append(d.seen, auth)
		d.mu.Unlock()
		if d.refuse[auth] || auth == "" {
			if g := d.hold; g != nil && auth != "" {
				if g.arrived.Add(1) == int64(g.n) {
					close(g.open)
				}
				select {
				case <-g.open:
				case <-time.After(10 * time.Second):
				}
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="beads", error="invalid_token"`)
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"status":401,"code":"unauthenticated","detail":"missing or invalid bearer token","request_id":"r"}`)
			return
		}
		_, _ = io.WriteString(w, `{"has_more":false,"items":[]}`)
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func (d *dataServer) sent() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.seen...)
}

// sectionFor is the credentials-file section name for d's origin.
func (d *dataServer) sectionFor(t *testing.T) string {
	u := mustParseURL(t, d.srv.URL)
	return u.Hostname() + ":" + u.Port()
}

// writeSecretFile writes content to a fresh file with mode.
func writeSecretFile(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "client.secret")
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

// ccFixture is one test's token endpoint, beads server and credentials file.
type ccFixture struct {
	as      *tokenAS
	data    *dataServer
	path    string // the credentials file
	section string
}

// newCCFixture writes a client_credentials section for data's origin whose
// body is lines (each "key = value"); "{endpoint}" and "{secret_file}" are
// replaced. With no lines, a valid default section is written.
func newCCFixture(t *testing.T, data *dataServer, lines ...string) *ccFixture {
	t.Helper()
	clearCredentialEnvironment(t)
	resetClientCredentialsCache(t)
	as := newTokenAS(t)
	if data == nil {
		data = newDataServer(t)
	}
	secretFile := writeSecretFile(t, ccSecret+"\n", 0o600)
	if len(lines) == 0 {
		lines = []string{
			"method = client_credentials",
			"token_endpoint = {endpoint}",
			"client_id = " + ccClientID,
			"client_secret_file = {secret_file}",
			"scope = beads:read beads:write",
		}
	}
	section := data.sectionFor(t)
	body := "[" + section + "]\n" + strings.Join(lines, "\n") + "\n"
	body = strings.ReplaceAll(body, "{endpoint}", as.endpoint())
	body = strings.ReplaceAll(body, "{secret_file}", secretFile)
	path := writeSection(t, body)
	return &ccFixture{as: as, data: data, path: path, section: section}
}

func (f *ccFixture) client(t *testing.T) *wire.Client {
	t.Helper()
	base := mustParseURL(t, f.data.srv.URL)
	c, err := wire.New(base, NewBearerProvider(base), wire.Options{HTTPClient: f.data.srv.Client()})
	if err != nil {
		t.Fatalf("wire.New: %v", err)
	}
	return c
}

func (f *ccFixture) provider(t *testing.T) *BearerProvider {
	return NewBearerProvider(mustParseURL(t, f.data.srv.URL))
}

// authorizeTo runs p.Authorize on a GET to target.
func authorizeTo(t *testing.T, p *BearerProvider, target string) (string, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = p.Authorize(context.Background(), req)
	return req.Header.Get("Authorization"), err
}

// noCanary fails when s carries a canary secret or a minted token.
func noCanary(t *testing.T, what, s string) {
	t.Helper()
	for _, c := range []string{ccSecret, ccTokenPre, "canary-env-secret"} {
		if strings.Contains(s, c) {
			t.Errorf("%s leaks a credential (%s...): %s", what, c[:8], redact(s))
		}
	}
}

// fakeCCClock replaces ccNow for one test.
func fakeCCClock(t *testing.T) *atomic.Int64 {
	t.Helper()
	var offset atomic.Int64
	base := time.Now()
	prev := ccNow
	ccNow = func() time.Time { return base.Add(time.Duration(offset.Load())) }
	t.Cleanup(func() { ccNow = prev })
	return &offset
}

func TestClientCredentialsBasicWireFormatAndTheTokenReachesTheOrigin(t *testing.T) {
	f := newCCFixture(t, nil,
		"method = client_credentials",
		"token_endpoint = {endpoint}?tenant=a",
		"client_id = "+ccClientID,
		"client_secret_file = {secret_file}",
		"scope = beads:read beads:write",
		"audience = beads",
		"resource = https://api.example.com/beads/api/v0",
	)
	if err := f.client(t).Do(context.Background(), listIssuesRequest(), &struct{}{}); err != nil {
		t.Fatalf("Do: %v", err)
	}
	req, form := f.as.lastRequest(t)
	if req.Method != http.MethodPost {
		t.Errorf("method = %s, want POST", req.Method)
	}
	if req.URL.RawQuery != "tenant=a" {
		t.Errorf("query = %q, want the configured query kept verbatim", req.URL.RawQuery)
	}
	if got := req.Header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := req.Header.Get("Accept"); got != "application/json" {
		t.Errorf("Accept = %q", got)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(ccClientID)+":"+url.QueryEscape(ccSecret)))
	if got := req.Header.Get("Authorization"); got != want {
		t.Errorf("token request Authorization is not RFC 6749 §2.3.1 Basic for the configured id and secret")
	}
	wantForm := url.Values{
		"grant_type": {"client_credentials"},
		"scope":      {"beads:read beads:write"},
		"audience":   {"beads"},
		"resource":   {"https://api.example.com/beads/api/v0"},
	}
	if form.Encode() != wantForm.Encode() {
		t.Errorf("form = %v, want only the configured parameters %v", form, wantForm)
	}
	sent := f.data.sent()
	if len(sent) != 1 || sent[0] != "Bearer "+ccTokenPre+"1" {
		t.Fatalf("beads server saw %v, want the minted bearer once", redactAll(sent))
	}
	for _, h := range sent {
		if strings.Contains(h, "Basic") || strings.Contains(h, ccSecret) {
			t.Error("the client secret reached the beads server")
		}
	}
}

func TestClientCredentialsPostWireFormat(t *testing.T) {
	f := newCCFixture(t, nil,
		"method = client_credentials",
		"token_endpoint = {endpoint}",
		"client_id = "+ccClientID,
		"client_secret_file = {secret_file}",
		"token_endpoint_auth_method = client_secret_post",
	)
	if err := f.client(t).Do(context.Background(), listIssuesRequest(), &struct{}{}); err != nil {
		t.Fatalf("Do: %v", err)
	}
	req, form := f.as.lastRequest(t)
	if got := req.Header.Get("Authorization"); got != "" {
		t.Error("client_secret_post also sent an Authorization header")
	}
	want := url.Values{"grant_type": {"client_credentials"}, "client_id": {ccClientID}, "client_secret": {ccSecret}}
	if form.Encode() != want.Encode() {
		t.Errorf("form keys = %v, want grant_type, client_id and client_secret only", keysOf(form))
	}
}

func keysOf(v url.Values) []string {
	var out []string
	for k := range v {
		out = append(out, k)
	}
	return out
}

func TestClientCredentialsBasicEncodesTheAppendixBVector(t *testing.T) {
	clearCredentialEnvironment(t)
	resetClientCredentialsCache(t)
	as := newTokenAS(t)
	data := newDataServer(t)
	// Appendix B's characters other than the space, which a secret may not
	// hold (content rules); the id keeps the space.
	secret := "%&+£€" + ccSecret
	id := "a b:" + ccClientID
	secretFile := writeSecretFile(t, secret, 0o600)
	writeSection(t, fmt.Sprintf("[%s]\nmethod = client_credentials\ntoken_endpoint = %s\nclient_id = %s\nclient_secret_file = %s\n",
		data.sectionFor(t), as.endpoint(), id, secretFile))
	p := NewBearerProvider(mustParseURL(t, data.srv.URL))
	if _, err := authorizeTo(t, p, data.srv.URL+"/v0/issues"); err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	req, _ := as.lastRequest(t)
	raw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(req.Header.Get("Authorization"), "Basic "))
	if want := "a+b%3A" + ccClientID + ":%25%26%2B%C2%A3%E2%82%AC" + ccSecret; string(raw) != want {
		t.Errorf("Basic credential is not form-encoded per RFC 6749 Appendix B")
	}
}

func TestClientCredentialsTokenGoesOnlyToTheSectionOrigin(t *testing.T) {
	f := newCCFixture(t, nil)
	other := newDataServer(t)
	p := f.provider(t)
	if got, err := authorizeTo(t, p, f.data.srv.URL+"/v0/issues"); err != nil || got == "" {
		t.Fatalf("Authorize to the origin: header set=%v err=%v", got != "", err)
	}
	for _, target := range []string{
		other.srv.URL + "/v0/issues",                                    // same host, other port
		strings.Replace(f.data.srv.URL, "http://", "https://", 1) + "/", // other scheme
		"http://api.example.com/v0/issues",
	} {
		got, err := authorizeTo(t, p, target)
		if got != "" {
			t.Errorf("the access token was attached to a request for %s", target)
		}
		if err == nil {
			t.Errorf("Authorize for %s did not refuse", target)
		} else {
			noCanary(t, "the origin refusal", err.Error())
		}
	}
	// The token endpoint never sees the access token.
	f.as.mu.Lock()
	for _, r := range f.as.reqs {
		if strings.Contains(r.Header.Get("Authorization"), ccTokenPre) {
			t.Error("the access token reached the token endpoint")
		}
	}
	f.as.mu.Unlock()
}

func TestClientCredentials401ReMintsOnceAndRetries(t *testing.T) {
	data := newDataServer(t, ccTokenPre+"1")
	f := newCCFixture(t, data)
	if err := f.client(t).Do(context.Background(), listIssuesRequest(), &struct{}{}); err != nil {
		t.Fatalf("Do: %v", err)
	}
	sent := data.sent()
	if len(sent) != 2 || sent[0] != "Bearer "+ccTokenPre+"1" || sent[1] != "Bearer "+ccTokenPre+"2" {
		t.Fatalf("beads server saw %v, want t1 refused then one retry with t2", redactAll(sent))
	}
	if n := f.as.mints.Load(); n != 2 {
		t.Errorf("minted %d times, want 2", n)
	}
}

func TestClientCredentialsSecond401IsFinalAndNamesTheSection(t *testing.T) {
	data := newDataServer(t, ccTokenPre+"1", ccTokenPre+"2", ccTokenPre+"3")
	f := newCCFixture(t, data)
	err := f.client(t).Do(context.Background(), listIssuesRequest(), &struct{}{})
	if !errors.Is(err, wire.ErrUnauthenticated) {
		t.Fatalf("err = %v, want the 401 to surface", err)
	}
	if got := len(data.sent()); got != 2 {
		t.Errorf("beads server saw %d requests, want 2 (one retry only)", got)
	}
	noCanary(t, "the 401 error", err.Error())
	if !strings.Contains(err.Error(), f.section) || !strings.Contains(err.Error(), "client_credentials") {
		t.Errorf("the 401 does not name the client_credentials section: %v", err)
	}
}

func TestClientCredentialsEightConcurrent401sMintOnce(t *testing.T) {
	const burst = 8
	data := newDataServer(t, ccTokenPre+"1")
	data.hold = &gate{n: burst, open: make(chan struct{})}
	f := newCCFixture(t, data)
	c := f.client(t)
	// Resolve t1 first so every request of the burst carries it.
	if _, err := authorizeTo(t, f.provider(t), data.srv.URL+"/"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make([]error, burst)
	for i := range burst {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = c.Do(context.Background(), listIssuesRequest(), &struct{}{})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("request %d: %v", i, err)
		}
	}
	if n := f.as.mints.Load(); n != 2 {
		t.Errorf("minted %d times, want 2: the first mint and one re-mint for the whole burst", n)
	}
}

func TestClientCredentialsProvidersShareOneMintPerSection(t *testing.T) {
	f := newCCFixture(t, nil)
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := f.as.hits.Load(); n != 1 {
		t.Errorf("token endpoint hit %d times by 6 providers, want 1 (process cache, single flight)", n)
	}
}

func TestClientCredentialsRefreshesBeforeExpiry(t *testing.T) {
	clock := fakeCCClock(t)
	f := newCCFixture(t, nil)
	f.as.expiresIn = "90"
	p := f.provider(t)
	target := f.data.srv.URL + "/"
	get := func() string {
		t.Helper()
		h, err := authorizeTo(t, p, target)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	if got := get(); got != "Bearer "+ccTokenPre+"1" {
		t.Fatalf("first token = %s", redact(got))
	}
	clock.Store(int64(79 * time.Second))
	if got := get(); got != "Bearer "+ccTokenPre+"1" {
		t.Errorf("at 79s of a 90s token: %s, want t1 reused", redact(got))
	}
	clock.Store(int64(81 * time.Second))
	if got := get(); got != "Bearer "+ccTokenPre+"2" {
		t.Errorf("at 81s of a 90s token: %s, want a fresh mint", redact(got))
	}
}

func TestClientCredentialsReuseIsCappedAt24Hours(t *testing.T) {
	clock := fakeCCClock(t)
	f := newCCFixture(t, nil)
	f.as.expiresIn = "31536000"
	p := f.provider(t)
	if _, err := authorizeTo(t, p, f.data.srv.URL+"/"); err != nil {
		t.Fatal(err)
	}
	clock.Store(int64(24*time.Hour + time.Second))
	got, err := authorizeTo(t, p, f.data.srv.URL+"/")
	if err != nil {
		t.Fatal(err)
	}
	if got != "Bearer "+ccTokenPre+"2" {
		t.Errorf("after 24h a one-year token was reused")
	}
}

func TestClientCredentialsAbsentExpiresInMeans60Seconds(t *testing.T) {
	clock := fakeCCClock(t)
	f := newCCFixture(t, nil)
	f.as.expiresIn = ""
	p := f.provider(t)
	if _, err := authorizeTo(t, p, f.data.srv.URL+"/"); err != nil {
		t.Fatal(err)
	}
	clock.Store(int64(51 * time.Second)) // 60s lifetime, 10s margin
	got, _ := authorizeTo(t, p, f.data.srv.URL+"/")
	if got != "Bearer "+ccTokenPre+"2" {
		t.Errorf("a token without expires_in was reused past 50s")
	}
}

func TestClientCredentialsReuseWindow(t *testing.T) {
	for _, tc := range []struct {
		lifetime, want time.Duration
	}{
		{90 * time.Second, 80 * time.Second},
		{time.Hour, 59 * time.Minute},
		{4 * time.Second, 2 * time.Second},
		{1 * time.Second, 500 * time.Millisecond},
		{20 * time.Second, 10 * time.Second},
		{200 * time.Second, 180 * time.Second},
		{1000 * time.Second, 940 * time.Second},
		{365 * 24 * time.Hour, 24 * time.Hour},
		{25 * time.Hour, 24 * time.Hour},
	} {
		if got := ccReuseFor(tc.lifetime); got != tc.want {
			t.Errorf("ccReuseFor(%s) = %s, want %s", tc.lifetime, got, tc.want)
		}
	}
}

func TestClientCredentials429WithShortRetryAfterIsRetriedOnce(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			f := newCCFixture(t, nil)
			f.as.respond = func(n int64, w http.ResponseWriter, _ *http.Request) bool {
				if n > 1 {
					return false
				}
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(status)
				return true
			}
			if _, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/"); err != nil {
				t.Fatalf("Authorize: %v", err)
			}
			if n := f.as.hits.Load(); n != 2 {
				t.Errorf("token endpoint hit %d times, want 2", n)
			}
		})
	}
}

func TestClientCredentialsRateLimitsAreNotRetriedOtherwise(t *testing.T) {
	for _, tc := range []struct {
		name, retryAfter string
		status, hits     int
		want             string
	}{
		{"long Retry-After", "30", http.StatusTooManyRequests, 1, "retry after 30s"},
		{"no Retry-After", "", http.StatusTooManyRequests, 1, "rate limited by"},
		{"second 429", "0", http.StatusTooManyRequests, 2, "rate limited by"},
		{"500", "0", http.StatusInternalServerError, 1, "HTTP 500"},
		{"502", "", http.StatusBadGateway, 1, "HTTP 502"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCCFixture(t, nil)
			f.as.respond = func(_ int64, w http.ResponseWriter, _ *http.Request) bool {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				return true
			}
			_, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/")
			if err == nil {
				t.Fatal("Authorize succeeded")
			}
			if n := f.as.hits.Load(); n != int64(tc.hits) {
				t.Errorf("token endpoint hit %d times, want %d", n, tc.hits)
			}
			for _, want := range []string{tc.want, f.path, f.section} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error lacks %q: %v", want, err)
				}
			}
			noCanary(t, "the rate-limit error", err.Error())
		})
	}
}

func TestClientCredentialsTokenEndpointErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       string
	}{
		{"invalid_client", `{"error":"invalid_client"}`, 401, "client authentication failed at"},
		{"invalid_scope", `{"error":"invalid_scope","error_description":"no such scope"}`, 400, "invalid_scope"},
		{"dpop token", `{"access_token":"canary-cc-token-x","token_type":"DPoP","expires_in":60}`, 200, "DPoP-bound"},
		{"mac token", `{"access_token":"canary-cc-token-x","token_type":"mac","expires_in":60}`, 200, "token_type"},
		{"expires_in zero", `{"access_token":"canary-cc-token-x","token_type":"Bearer","expires_in":0}`, 200, "expires_in"},
		{"expires_in too large", `{"access_token":"canary-cc-token-x","token_type":"Bearer","expires_in":31536001}`, 200, "expires_in"},
		{"not json", `canary-cc-token-x`, 200, "invalid token response"},
		{"echoed secret", `{"error":"invalid_client","error_description":"bad canary-cc-secret-7f3a"}`, 401, "withheld"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCCFixture(t, nil)
			f.as.respond = func(_ int64, w http.ResponseWriter, _ *http.Request) bool {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
				return true
			}
			got, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/")
			if err == nil || got != "" {
				t.Fatalf("Authorize: header set=%v err=%v; want a refusal", got != "", err)
			}
			for _, want := range []string{tc.want, f.path, f.section} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error lacks %q: %v", want, err)
				}
			}
			if tc.name == "invalid_client" && !strings.Contains(err.Error(), ccClientID) {
				t.Errorf("invalid_client does not name the client_id: %v", err)
			}
			noCanary(t, "the token-endpoint error", err.Error())
			if n := f.as.hits.Load(); n != 1 {
				t.Errorf("token endpoint hit %d times, want 1 (final)", n)
			}
		})
	}
}

func TestClientCredentialsRedirectIsRefused(t *testing.T) {
	f := newCCFixture(t, nil)
	elsewhere := newTokenAS(t)
	f.as.respond = func(_ int64, w http.ResponseWriter, r *http.Request) bool {
		http.Redirect(w, r, elsewhere.endpoint(), http.StatusTemporaryRedirect)
		return true
	}
	_, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/")
	if err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("err = %v, want a redirect refusal", err)
	}
	if n := elsewhere.hits.Load(); n != 0 {
		t.Error("the redirect was followed")
	}
}

func TestClientCredentialsNarrowerScopeWarnsOnce(t *testing.T) {
	warn := captureSectionWarnings(t)
	f := newCCFixture(t, nil)
	f.as.respond = func(n int64, w http.ResponseWriter, _ *http.Request) bool {
		fmt.Fprintf(w, `{"access_token":"%s%d","token_type":"bearer","expires_in":1,"scope":"beads:read"}`, ccTokenPre, n)
		return true
	}
	clock := fakeCCClock(t)
	p := f.provider(t)
	for i := range 3 {
		clock.Store(int64(time.Duration(i) * time.Hour))
		if _, err := authorizeTo(t, p, f.data.srv.URL+"/"); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(warn.String(), "beads:write"); n != 1 {
		t.Errorf("narrower-scope warning appeared %d times, want once naming the missing scope: %q", n, warn.String())
	}
	noCanary(t, "the scope warning", warn.String())
}

func TestClientCredentialsPasswordIsIgnoredQuietly(t *testing.T) {
	warn := captureSectionWarnings(t)
	f := newCCFixture(t, nil,
		"method = client_credentials",
		"password = canary-cc-secret-7f3a-static",
		"token_endpoint = {endpoint}",
		"client_id = "+ccClientID,
		"client_secret_file = {secret_file}",
	)
	got, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/")
	if err != nil || got != "Bearer "+ccTokenPre+"1" {
		t.Fatalf("Authorize: %s, %v; want the minted token, not the password", redact(got), err)
	}
	// Only `bd auth status` reports an ignored password; ordinary commands
	// stay quiet.
	if warn.Len() != 0 {
		t.Errorf("an ordinary request warned: %q", warn.String())
	}
}

func TestClientCredentialsEnvironmentRungsStillWin(t *testing.T) {
	f := newCCFixture(t, nil)
	t.Setenv(TokenEnv, "127.0.0.1=canary-env-token")
	got, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/")
	if err != nil || got != "Bearer canary-env-token" {
		t.Fatalf("Authorize: %s, %v", redact(got), err)
	}
	if n := f.as.hits.Load(); n != 0 {
		t.Errorf("the token endpoint was called %d times although a higher rung matched (R2/R5)", n)
	}
}

func TestASectionWithoutMethodNeverCallsATokenEndpoint(t *testing.T) {
	f := newCCFixture(t, nil,
		"password = canary-static-bearer",
		"token_endpoint = {endpoint}",
		"client_id = "+ccClientID,
		"client_secret_file = {secret_file}",
		"Scopes = whatever",
	)
	got, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/")
	if err != nil || got != "Bearer canary-static-bearer" {
		t.Fatalf("Authorize: %s, %v; want today's static bearer", redact(got), err)
	}
	if n := f.as.hits.Load(); n != 0 {
		t.Errorf("a section without method called the token endpoint")
	}
}

func TestDoltPasswordLookupIgnoresClientCredentials(t *testing.T) {
	f := newCCFixture(t, nil,
		"method = client_credentials",
		"password = canary-dolt-password",
		"token_endpoint = {endpoint}",
		"client_id = "+ccClientID,
		"client_secret_file = {secret_file}",
	)
	u := mustParseURL(t, f.data.srv.URL)
	port := endpointPort(u)
	if got := configfile.LookupCredentialsPassword(u.Hostname(), port); got != "canary-dolt-password" {
		t.Errorf("LookupCredentialsPassword = %q, want the section's password unchanged", redact(got))
	}
	f2 := newCCFixture(t, nil)
	u2 := mustParseURL(t, f2.data.srv.URL)
	if got := configfile.LookupCredentialsPassword(u2.Hostname(), endpointPort(u2)); got != "" {
		t.Errorf("LookupCredentialsPassword on a password-less client_credentials section = %q, want empty", redact(got))
	}
	if f.as.hits.Load()+f2.as.hits.Load() != 0 {
		t.Error("the Dolt password lookup called a token endpoint")
	}
}

func TestClientCredentialsSecretFileTrimsOneLineEnding(t *testing.T) {
	for _, content := range []string{ccSecret, ccSecret + "\n", ccSecret + "\r\n"} {
		f := newCCFixture(t, nil)
		secretFile := writeSecretFile(t, content, 0o600)
		writeSection(t, fmt.Sprintf("[%s]\nmethod = client_credentials\ntoken_endpoint = %s\nclient_id = %s\nclient_secret_file = %s\n",
			f.section, f.as.endpoint(), ccClientID, secretFile))
		if _, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/"); err != nil {
			t.Fatalf("content %q: %v", redact(content), err)
		}
		req, _ := f.as.lastRequest(t)
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte(ccClientID+":"+ccSecret))
		if req.Header.Get("Authorization") != want {
			t.Errorf("content %q: the secret was not trimmed to the bare value", redact(content))
		}
	}
}

func TestClientCredentialsSecretFromTheEnvironment(t *testing.T) {
	f := newCCFixture(t, nil,
		"method = client_credentials",
		"token_endpoint = {endpoint}",
		"client_id = "+ccClientID,
		"client_secret_env = CI_BEADS_CLIENT_SECRET_TEST",
	)
	t.Setenv("CI_BEADS_CLIENT_SECRET_TEST", ccSecret+"\n")
	if _, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/"); err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	req, _ := f.as.lastRequest(t)
	if req.Header.Get("Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte(ccClientID+":"+ccSecret)) {
		t.Error("the env secret was not sent as the client secret")
	}
}

func TestClientCredentialsRotatedSecretMintsAgain(t *testing.T) {
	f := newCCFixture(t, nil,
		"method = client_credentials",
		"token_endpoint = {endpoint}",
		"client_id = "+ccClientID,
		"client_secret_env = CI_BEADS_ROTATE_TEST",
	)
	t.Setenv("CI_BEADS_ROTATE_TEST", ccSecret+"-a")
	if _, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CI_BEADS_ROTATE_TEST", ccSecret+"-b")
	got, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/")
	if err != nil || got != "Bearer "+ccTokenPre+"2" {
		t.Errorf("a rotated secret reused the old token: %s, %v", redact(got), err)
	}
}

// TestClientCredentialsConfigRefusals covers every configuration rule. Each
// refusal names the file and the section, never a value, and never calls the
// token endpoint.
func TestClientCredentialsConfigRefusals(t *testing.T) {
	good := map[string]string{
		"method":             "client_credentials",
		"token_endpoint":     "{endpoint}",
		"client_id":          ccClientID,
		"client_secret_file": "{secret_file}",
	}
	with := func(changes ...string) []string {
		m := map[string]string{}
		for k, v := range good {
			m[k] = v
		}
		var extra []string
		for i := 0; i+1 < len(changes); i += 2 {
			k, v := changes[i], changes[i+1]
			switch {
			case v == "<delete>":
				delete(m, k)
			case strings.HasPrefix(k, "+"):
				extra = append(extra, strings.TrimPrefix(k, "+")+" = "+v)
			default:
				m[k] = v
			}
		}
		var lines []string
		for _, k := range []string{"method", "token_endpoint", "client_id", "client_secret_file", "client_secret_env"} {
			if v, ok := m[k]; ok {
				lines = append(lines, k+" = "+v)
				delete(m, k)
			}
		}
		for k, v := range m {
			lines = append(lines, k+" = "+v)
		}
		return append(lines, extra...)
	}
	abs := func(rel string) string { return filepath.Join(t.TempDir(), rel) }
	dir := t.TempDir()
	for _, tc := range []struct {
		name  string
		lines []string
		setup func(t *testing.T, f *ccFixture)
		want  string
	}{
		{name: "no token_endpoint", lines: with("token_endpoint", "<delete>"), want: "token_endpoint"},
		{name: "issuer is not in this bd", lines: with("token_endpoint", "<delete>", "issuer", "https://auth.example.com"), want: "issuer"},
		{name: "http to a non-loopback endpoint", lines: with("token_endpoint", "http://auth.example.com/token"), want: "https"},
		{name: "relative endpoint", lines: with("token_endpoint", "/oauth2/token"), want: "token_endpoint"},
		{name: "endpoint with userinfo", lines: with("token_endpoint", "https://canary-cc-secret-7f3a@auth.example.com/token"), want: "userinfo"},
		{name: "endpoint with a query is valid", lines: with("token_endpoint", "{endpoint}?x=1&y=2"), want: ""},
		{name: "no client_id", lines: with("client_id", "<delete>"), want: "client_id"},
		{name: "empty client_id", lines: with("client_id", ""), want: "client_id"},
		{name: "client_id with a control character", lines: with("client_id", "a\x01b"), want: "control"},
		{name: "inline client_secret", lines: with("client_secret_file", "<delete>", "client_secret", ccSecret), want: "client_secret_file or client_secret_env"},
		{name: "no secret source", lines: with("client_secret_file", "<delete>"), want: "client_secret_file or client_secret_env"},
		{name: "both secret sources", lines: with("client_secret_env", "CI_BEADS_X"), want: "only one"},
		{name: "relative secret file", lines: with("client_secret_file", "client.secret"), want: "absolute"},
		{name: "missing secret file", lines: with("client_secret_file", abs("absent")), want: "client_secret_file"},
		{name: "secret file is a directory", lines: with("client_secret_file", dir), want: "regular file"},
		{name: "secret file readable by others", setup: func(t *testing.T, f *ccFixture) {
			if runtime.GOOS == "windows" {
				t.Skip("no mode bits on Windows")
			}
			rewriteSecret(t, f, ccSecret, 0o644)
		}, want: "group or other"},
		{name: "empty secret", setup: func(t *testing.T, f *ccFixture) { rewriteSecret(t, f, "\n", 0o600) }, want: "empty"},
		{name: "secret with whitespace", setup: func(t *testing.T, f *ccFixture) { rewriteSecret(t, f, "canary-cc-secret-7f3a more", 0o600) }, want: "whitespace"},
		{name: "secret with two line endings", setup: func(t *testing.T, f *ccFixture) { rewriteSecret(t, f, ccSecret+"\n\n", 0o600) }, want: "whitespace"},
		{name: "secret with a byte-order mark", setup: func(t *testing.T, f *ccFixture) { rewriteSecret(t, f, "\ufeff"+ccSecret, 0o600) }, want: "byte-order mark"},
		{name: "http to 0.0.0.0", lines: with("token_endpoint", "http://0.0.0.0:1/token"), want: "https"},
		{name: "http to [::]", lines: with("token_endpoint", "http://[::]:1/token"), want: "https"},
		{name: "http to [::ffff:0.0.0.0]", lines: with("token_endpoint", "http://[::ffff:0.0.0.0]:1/token"), want: "https"},
		{name: "curl header file", setup: func(t *testing.T, f *ccFixture) {
			rewriteSecret(t, f, "Authorization: Bearer canary-cc-secret-7f3a", 0o600)
		}, want: "curl header file"},
		{name: "bad env name", lines: with("client_secret_file", "<delete>", "client_secret_env", "1BAD-NAME"), want: "client_secret_env"},
		{name: "env name a .beads/.env could set", lines: with("client_secret_file", "<delete>", "client_secret_env", "BEADS_CLIENT_TOKEN"), want: ".beads/.env"},
		{name: "env name a .beads/.env could set, lower case", lines: with("client_secret_file", "<delete>", "client_secret_env", "bd_client_key"), want: ".beads/.env"},
		{name: "env Dolt remote password", lines: with("client_secret_file", "<delete>", "client_secret_env", "DOLT_REMOTE_PASSWORD"), want: ".beads/.env"},
		{name: "env unset", lines: with("client_secret_file", "<delete>", "client_secret_env", "CI_BEADS_UNSET_FOR_TEST"), want: "not set"},
		{name: "env from .beads/.env", lines: with("client_secret_file", "<delete>", "client_secret_env", "CI_BEADS_DOTENV_TEST"), setup: func(t *testing.T, _ *ccFixture) {
			t.Setenv("CI_BEADS_DOTENV_TEST", "canary-env-secret")
			config.MarkDotenvValue("CI_BEADS_DOTENV_TEST", "canary-env-secret")
			t.Cleanup(func() { config.MarkDotenvValue("CI_BEADS_DOTENV_TEST", "\x00unmarked") })
		}, want: ".beads/.env"},
		{name: "relative resource", lines: with("+resource", "api/v0"), want: "resource"},
		{name: "private_key_jwt", lines: with("+token_endpoint_auth_method", "private_key_jwt"), want: "not supported by this bd"},
		{name: "tls_client_auth", lines: with("+token_endpoint_auth_method", "tls_client_auth"), want: "not supported by this bd"},
		{name: "unknown auth method", lines: with("+token_endpoint_auth_method", "none"), want: "token_endpoint_auth_method"},
		{name: "bad token_cache", lines: with("+token_cache", "memory"), want: "token_cache"},
		{name: "dpop required", lines: with("+dpop", "required"), want: "dpop"},
		{name: "unknown key", lines: with("+scopes", "beads:read"), want: `"scopes"`},
		{name: "duplicate key", lines: with("+client_id", "other"), want: "more than once"},
		{name: "case variant key", lines: with("+Scope", "beads:read"), want: `"Scope"`},
		{name: "scope with a control character", lines: with("+scope", "a\x7fb"), want: "scope"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCCFixture(t, nil, tc.lines...)
			if tc.setup != nil {
				tc.setup(t, f)
			}
			// bd auth status reports, from the same validation, what the
			// ladder will fail on: everything except the secret's content,
			// which status never reads.
			st := LadderStatusFor(mustParseURL(t, f.data.srv.URL))
			noCanary(t, "bd auth status", statusText(t, st))
			fr := rungOf(t, st, RungCredentialsFile)
			got, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/")
			contentRule := strings.HasPrefix(tc.name, "secret with") || tc.name == "empty secret" || tc.name == "curl header file"
			switch {
			case err == nil || contentRule:
				if fr.State != StateConfigured || fr.File.Mechanism != methodClientCredentials {
					t.Errorf("status = %s (%s), want configured client_credentials", fr.State, fr.Error)
				}
			case fr.State != StateError || !strings.Contains(err.Error(), fr.Error):
				t.Errorf("status = %s %q; the ladder fails with %v", fr.State, fr.Error, err)
			}
			if tc.want == "" {
				if err != nil {
					t.Fatalf("a valid section was refused: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Authorize sent %s; want a refusal mentioning %q", redact(got), tc.want)
			}
			if got != "" {
				t.Error("a refused section set an Authorization header")
			}
			for _, want := range []string{tc.want, f.path, "[" + f.section + "]"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error lacks %q: %v", want, err)
				}
			}
			noCanary(t, "the configuration error", err.Error())
			if n := f.as.hits.Load(); n != 0 {
				t.Errorf("a refused configuration called the token endpoint %d times", n)
			}
		})
	}
}

func rewriteSecret(t *testing.T, f *ccFixture, content string, mode os.FileMode) {
	t.Helper()
	path := writeSecretFile(t, content, mode)
	raw, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "client_secret_file") {
			line = "client_secret_file = " + path
		}
		out = append(out, line)
	}
	if err := os.WriteFile(f.path, []byte(strings.Join(out, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A '#' starts a comment in the credentials file, so a fragment can never be
// read from it; the rule is still enforced on the parsed section.
func TestClientCredentialsFragmentsAreRefused(t *testing.T) {
	for _, tc := range []struct{ key, value string }{
		{"token_endpoint", "https://auth.example.com/token#canary-cc-secret-7f3a"},
		{"resource", "https://api.example.com/x#canary-cc-secret-7f3a"},
	} {
		keys := map[string]string{
			"method":             "client_credentials",
			"token_endpoint":     "https://auth.example.com/token",
			"client_id":          ccClientID,
			"client_secret_file": "/abs/secret",
		}
		keys[tc.key] = tc.value
		_, err := parseClientCredentials(&configfile.CredentialsSection{Path: "/p/credentials", Name: "api.example.com:443", Keys: keys}, "")
		if err == nil || !strings.Contains(err.Error(), "fragment") || !strings.Contains(err.Error(), tc.key) {
			t.Errorf("%s with a fragment: err = %v", tc.key, err)
		}
		if err != nil {
			noCanary(t, "the fragment error", err.Error())
		}
	}
}

// resetClientCredentialsCache gives the test a fresh process store.
func resetClientCredentialsCache(t *testing.T) {
	t.Helper()
	prev := ccProcess
	ccProcess = newCCProcessStore()
	t.Cleanup(func() { ccProcess = prev })
}

func TestClientCredentialsLoopbackRuleIsNarrow(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost":         true,
		"LOCALHOST.":        true,
		"127.0.0.1":         true,
		"127.1.2.3":         true,
		"::1":               true,
		"[::1]":             true,
		"::ffff:127.0.0.1":  true,
		"0.0.0.0":           false,
		"::":                false,
		"[::]":              false,
		"::ffff:0.0.0.0":    false,
		"fe80::1%lo":        false,
		"192.0.2.1":         false,
		"localhost.example": false,
		"127.0.0.1.nip.io":  false,
		"127.0.0.1.":        false, // resolved as a name, through DNS
		"[::1].":            false,
		"":                  false,
	} {
		if got := IsStrictLoopbackHost(host); got != want {
			t.Errorf("IsStrictLoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
	// The token endpoint is held to it: a plain-http endpoint spelled with a
	// trailing dot is refused at configuration time.
	f := newCCFixture(t, nil, "method = client_credentials", "token_endpoint = http://127.0.0.1.:8080/token", "client_id = "+ccClientID, "client_secret_file = {secret_file}")
	if _, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/"); err == nil {
		t.Error("a plain-http token endpoint at 127.0.0.1. was accepted")
	} else {
		noCanary(t, "the refusal", err.Error())
	}
	if n := f.as.hits.Load(); n != 0 {
		t.Errorf("the token endpoint was asked %d times", n)
	}
}

func TestClientCredentialsHTTPTokenEndpointTransportHasNoProxy(t *testing.T) {
	hc, err := ccHTTPClient(mustParseURL(t, "http://127.0.0.1:1/token"))
	if err != nil {
		t.Fatal(err)
	}
	tr, ok := hc.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Errorf("a plain-http token endpoint's transport may use a proxy (%T)", hc.Transport)
	}
}

// ccProxyChildEnv marks the child process of
// TestClientCredentialsPlainHTTPSecretNeverReachesAProxy.
const ccProxyChildEnv = "BD_TEST_CC_PROXY_CHILD"

// TestClientCredentialsPlainHTTPSecretNeverReachesAProxy runs its checks in a
// child process: net/http reads the proxy variables once per process, so
// HTTP_PROXY must be set before the process starts.
func TestClientCredentialsPlainHTTPSecretNeverReachesAProxy(t *testing.T) {
	if os.Getenv(ccProxyChildEnv) == "1" {
		ccProxyChild(t)
		return
	}
	var mu sync.Mutex
	var proxied []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		proxied = append(proxied, r.Method+" "+r.URL.String()+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	var env []string
	for _, e := range bazeltest.ShardFreeEnv(os.Environ()) {
		name, _, _ := strings.Cut(e, "=")
		switch strings.ToUpper(name) {
		case "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "REQUEST_METHOD":
			continue
		}
		env = append(env, e)
	}
	env = append(env, ccProxyChildEnv+"=1", "HTTP_PROXY="+proxy.URL, "http_proxy="+proxy.URL, "NO_PROXY=", "no_proxy=")
	cmd := exec.Command(os.Args[0], "-test.run=^TestClientCredentialsPlainHTTPSecretNeverReachesAProxy$", "-test.v")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	noCanary(t, "the child's output", string(out))
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "cc-proxy-child-ran") {
		t.Fatalf("the child did not run the checks:\n%s", out)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, p := range proxied {
		if strings.Contains(p, "Basic") || strings.Contains(p, ccSecret) || strings.Contains(p, "oauth2") {
			t.Errorf("a token request went through HTTP_PROXY: %s", redact(p))
		}
	}
}

func ccProxyChild(t *testing.T) {
	clearCredentialEnvironment(t)
	as := newTokenAS(t)
	port := mustParseURL(t, as.srv.URL).Port()
	data := newDataServer(t)
	secretFile := writeSecretFile(t, ccSecret+"\n", 0o600)
	for _, tc := range []struct {
		host    string
		refused bool
	}{
		{"0.0.0.0", true},
		{"[::]", true},
		{"[::ffff:0.0.0.0]", true},
		{"127.0.0.1", false},
		{"localhost", false},
	} {
		resetClientCredentialsCache(t)
		endpoint := "http://" + tc.host + ":" + port + "/oauth2/token"
		writeSection(t, fmt.Sprintf("[%s]\nmethod = client_credentials\ntoken_endpoint = %s\nclient_id = %s\nclient_secret_file = %s\n",
			data.sectionFor(t), endpoint, ccClientID, secretFile))
		before := as.hits.Load()
		_, err := authorizeTo(t, NewBearerProvider(mustParseURL(t, data.srv.URL)), data.srv.URL+"/")
		switch {
		case tc.refused && (err == nil || !strings.Contains(err.Error(), "https")):
			t.Errorf("%s: err = %v, want the plain-http endpoint refused", tc.host, err)
		case !tc.refused && err != nil:
			t.Errorf("%s: %v", tc.host, err)
		case !tc.refused && as.hits.Load() != before+1:
			t.Errorf("%s: the token request did not reach the endpoint directly", tc.host)
		}
	}
	fmt.Println("cc-proxy-child-ran")
}

// The plaintext guard refuses a client_credentials provider for a plain-http,
// non-loopback beads server before it mints: the client secret never leaves.
func TestClientCredentialsPlaintextGuardRefusesBeforeMinting(t *testing.T) {
	clearCredentialEnvironment(t)
	resetClientCredentialsCache(t)
	as := newTokenAS(t)
	secretFile := writeSecretFile(t, ccSecret, 0o600)
	writeSection(t, fmt.Sprintf("[192.0.2.10:8080]\nmethod = client_credentials\ntoken_endpoint = %s\nclient_id = %s\nclient_secret_file = %s\n",
		as.endpoint(), ccClientID, secretFile))
	base := mustParseURL(t, "http://192.0.2.10:8080")
	p := NewBearerProvider(base)
	p.warnTo = io.Discard
	g := guardInsecureCredential(Target{BaseURL: base}, p, false, true)
	req, _ := http.NewRequest(http.MethodGet, "http://192.0.2.10:8080/v0/x", nil)
	err := g.Authorize(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "plain http") {
		t.Fatalf("err = %v, want the plaintext refusal", err)
	}
	if n := as.hits.Load(); n != 0 {
		t.Errorf("the token endpoint was called %d times for a request the guard refuses", n)
	}
	if req.Header.Get("Authorization") != "" {
		t.Error("the refused request carries a credential")
	}

	// Allowed knowingly, it mints as usual.
	allowed := guardInsecureCredential(Target{BaseURL: base}, NewBearerProvider(base), true, true)
	req2, _ := http.NewRequest(http.MethodGet, "http://192.0.2.10:8080/v0/x", nil)
	if err := allowed.Authorize(context.Background(), req2); err != nil || as.hits.Load() != 1 {
		t.Errorf("an allowed plaintext target: err=%v hits=%d", err, as.hits.Load())
	}
}

func TestClientCredentialsAttemptDeadline(t *testing.T) {
	prevTimeout := ccAttemptTimeout
	t.Cleanup(func() { ccAttemptTimeout = prevTimeout })
	if prevTimeout != 30*time.Second {
		t.Errorf("ccAttemptTimeout = %s, want 30s", prevTimeout)
	}
	ccAttemptTimeout = 2 * time.Second
	f := newCCFixture(t, nil)
	var left atomic.Int64
	prev := ccHTTPClient
	ccHTTPClient = func(endpoint *url.URL) (*http.Client, error) {
		hc, err := prev(endpoint)
		if err != nil {
			return nil, err
		}
		inner := hc.Transport
		return &http.Client{Transport: ccRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			if d, ok := r.Context().Deadline(); ok {
				left.Store(int64(time.Until(d)))
			}
			return inner.RoundTrip(r)
		})}, nil
	}
	t.Cleanup(func() { ccHTTPClient = prev })
	if _, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/"); err != nil {
		t.Fatal(err)
	}
	if d := time.Duration(left.Load()); d <= time.Second || d > 2*time.Second {
		t.Errorf("deadline left at send = %s, want just under ccAttemptTimeout", d)
	}

	// A token endpoint that never answers fails after one attempt's deadline.
	ccAttemptTimeout = 300 * time.Millisecond
	f.as.respond = func(_ int64, _ http.ResponseWriter, r *http.Request) bool {
		<-r.Context().Done()
		return true
	}
	resetClientCredentialsCache(t)
	if err := os.RemoveAll(filepath.Join(filepath.Dir(f.path), "auth")); err != nil { // a cold disk cache too
		t.Fatal(err)
	}
	start := time.Now()
	_, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/")
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a hanging token endpoint: err = %v, want a deadline error", err)
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Errorf("a hanging token endpoint took %s", el)
	}
}

type ccRoundTripFunc func(*http.Request) (*http.Response, error)

func (f ccRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Scope, audience and resource are each part of the cache key.
func TestClientCredentialsCacheKeySeparatesScopeAudienceResource(t *testing.T) {
	f := newCCFixture(t, nil)
	secretFile := writeSecretFile(t, ccSecret, 0o600)
	// One credentials file, rewritten: its directory is the private dir the
	// disk cache (and its HMAC key) lives in.
	write := func(extra string) {
		body := fmt.Sprintf("[%s]\nmethod = client_credentials\ntoken_endpoint = %s\nclient_id = %s\nclient_secret_file = %s\n%s\n",
			f.section, f.as.endpoint(), ccClientID, secretFile, extra)
		if err := os.WriteFile(f.path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	variants := []string{
		"",
		"scope = a",
		"scope = b",
		"audience = a",
		"audience = b",
		"resource = https://a.example/",
		"resource = https://b.example/",
	}
	for i, v := range variants {
		write(v)
		got, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/")
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("Bearer %s%d", ccTokenPre, i+1); got != want {
			t.Errorf("%q reused another configuration's token", v)
		}
	}
	// The first configuration's token is still cached.
	write("")
	if got, _ := authorizeTo(t, f.provider(t), f.data.srv.URL+"/"); got != "Bearer "+ccTokenPre+"1" {
		t.Errorf("returning to the first configuration minted again")
	}
}

// The reuse window is counted from when the request started, not from when
// the response arrived.
func TestClientCredentialsReuseWindowCountsFromTheRequest(t *testing.T) {
	clock := fakeCCClock(t)
	f := newCCFixture(t, nil)
	f.as.expiresIn = "90"
	f.as.respond = func(n int64, _ http.ResponseWriter, _ *http.Request) bool {
		if n == 1 {
			clock.Store(int64(30 * time.Second)) // a slow first response
		}
		return false
	}
	p := f.provider(t)
	if _, err := authorizeTo(t, p, f.data.srv.URL+"/"); err != nil {
		t.Fatal(err)
	}
	clock.Store(int64(79 * time.Second))
	if got, _ := authorizeTo(t, p, f.data.srv.URL+"/"); got != "Bearer "+ccTokenPre+"1" {
		t.Errorf("at 79s: %s, want t1", redact(got))
	}
	clock.Store(int64(81 * time.Second))
	if got, _ := authorizeTo(t, p, f.data.srv.URL+"/"); got != "Bearer "+ccTokenPre+"2" {
		t.Errorf("at 81s after the request started: %s, want a fresh mint", redact(got))
	}
}

func TestClientCredentialsRetryAfterBoundaries(t *testing.T) {
	var mu sync.Mutex
	var slept []time.Duration
	prev := ccSleep
	ccSleep = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		slept = append(slept, d)
		mu.Unlock()
		return nil
	}
	t.Cleanup(func() { ccSleep = prev })
	for _, tc := range []struct {
		name   string
		status int
		ra     func() string
		hits   int64
	}{
		{"429 5s", 429, func() string { return "5" }, 2},
		{"503 5s", 503, func() string { return "5" }, 2},
		{"429 6s", 429, func() string { return "6" }, 1},
		{"503 6s", 503, func() string { return "6" }, 1},
		{"429 date in 3s", 429, func() string { return time.Now().Add(3 * time.Second).UTC().Format(http.TimeFormat) }, 2},
		{"429 date in 20s", 429, func() string { return time.Now().Add(20 * time.Second).UTC().Format(http.TimeFormat) }, 1},
		{"429 date past", 429, func() string { return time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat) }, 2},
		{"429 garbage", 429, func() string { return "soon" }, 1},
		{"429 negative", 429, func() string { return "-1" }, 1},
		{"504 0s", 504, func() string { return "0" }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			slept = nil
			mu.Unlock()
			f := newCCFixture(t, nil)
			f.as.respond = func(n int64, w http.ResponseWriter, _ *http.Request) bool {
				if n > 1 {
					return false
				}
				w.Header().Set("Retry-After", tc.ra())
				w.WriteHeader(tc.status)
				return true
			}
			_, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/")
			if got := f.as.hits.Load(); got != tc.hits {
				t.Errorf("hits = %d, want %d (err %v)", got, tc.hits, err)
			}
			if (tc.hits == 2) != (err == nil) {
				t.Errorf("err = %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, d := range slept {
				if d > ccMaxRetryAfter {
					t.Errorf("slept %s, over the %s allowance", d, ccMaxRetryAfter)
				}
			}
			if err != nil {
				noCanary(t, "the rate-limit error", err.Error())
			}
		})
	}
}

// A 401 drops the refused token by value: the secret is not read to do it.
func TestClientCredentialsInvalidateNeedsNoSecret(t *testing.T) {
	f := newCCFixture(t, nil)
	if _, err := authorizeTo(t, f.provider(t), f.data.srv.URL+"/"); err != nil {
		t.Fatal(err)
	}
	u := mustParseURL(t, f.data.srv.URL)
	src := newCredentialsFileTokenSource(u, nil)
	// The secret file is unreadable now; invalidation must not need it.
	raw, _ := os.ReadFile(f.path)
	secretPath := ""
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "client_secret_file = "); ok {
			secretPath = v
		}
	}
	if err := os.Chmod(secretPath, 0); err != nil {
		t.Fatal(err)
	}
	src.InvalidateIf("canary-other") // another value: a no-op
	src.InvalidateIf(ccTokenPre + "1")
	if err := os.Chmod(secretPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := authorizeTo(t, f.provider(t), f.data.srv.URL+"/"); got != "Bearer "+ccTokenPre+"2" {
		t.Errorf("the refused token was not dropped: %s", redact(got))
	}
	if anyMethodMayHold("canary-not-cached") {
		t.Error("anyMethodMayHold is true for a value no method caches")
	}
}

// A 401 on a BEADS_HTTP_TOKEN bearer does not read the credentials file (its
// permission warning would otherwise print).
func TestAnEnvToken401DoesNotReadTheCredentialsFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"status":401,"code":"unauthenticated","detail":"no","request_id":"r"}`)
	}))
	defer srv.Close()
	base := mustParseURL(t, srv.URL)
	clearCredentialEnvironment(t)
	credFile := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(credFile, []byte("[db.example.com:3307]\npassword=dolt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(credFile, 0o644)
	t.Setenv("BEADS_CREDENTIALS_FILE", credFile)
	t.Setenv(TokenEnv, base.Hostname()+"=canary-env-token")

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prev := os.Stderr
	os.Stderr = w
	c, err := wire.New(base, NewBearerProvider(base), wire.Options{HTTPClient: srv.Client()})
	if err != nil {
		os.Stderr = prev
		t.Fatal(err)
	}
	_ = c.Do(context.Background(), listIssuesRequest(), &struct{}{})
	os.Stderr = prev
	_ = w.Close()
	out, _ := io.ReadAll(r)
	if strings.Contains(string(out), "credentials file") {
		t.Errorf("the env-token 401 read the credentials file:\n%s", out)
	}
}

func TestClientCredentialsTokenNeverFormats(t *testing.T) {
	tok := ccToken{value: ccTokenPre + "fmt", reuseUntil: time.Now()}
	for _, s := range []string{fmt.Sprint(tok), fmt.Sprintf("%v %+v %#v %s", tok, tok, tok, tok), fmt.Sprint([]ccToken{tok})} {
		noCanary(t, "a formatted ccToken", s)
	}
}

func TestClientCredentialsStatusDescribesTheSection(t *testing.T) {
	f := newCCFixture(t, nil,
		"method = client_credentials",
		"password = canary-cc-secret-7f3a-static",
		"token_endpoint = {endpoint}?tenant=canary-cc-secret-7f3a",
		"client_id = "+ccClientID,
		"client_secret_file = {secret_file}",
		"scope = beads:read",
		"audience = beads",
		"resource = https://api.example.com/",
		"token_endpoint_auth_method = client_secret_post",
	)
	st := LadderStatusFor(mustParseURL(t, f.data.srv.URL))
	text := statusText(t, st)
	noCanary(t, "bd auth status", text)
	r := rungOf(t, st, RungCredentialsFile)
	if st.Active != RungCredentialsFile || r.State != StateConfigured || !r.File.MethodSupported || !r.File.PasswordIgnored {
		t.Fatalf("status = %+v / %+v", st, r.File)
	}
	got := map[string]string{}
	for _, d := range r.File.Details {
		got[d.Name] = d.Value
	}
	for name, want := range map[string]string{
		"token_endpoint":             f.as.endpoint(),
		"token_endpoint_query":       "set (not shown)",
		"client_id":                  ccClientID,
		"scope":                      "beads:read",
		"audience":                   "beads",
		"resource":                   "https://api.example.com/",
		"token_endpoint_auth_method": "client_secret_post",
		"client_secret_content":      "checked on use",
	} {
		if got[name] != want {
			t.Errorf("detail %s = %q, want %q", name, got[name], want)
		}
	}
	if !strings.HasSuffix(got["client_secret_file"], "client.secret") {
		t.Errorf("client_secret_file detail = %q, want the path", got["client_secret_file"])
	}
	if r.Cache == nil || r.Cache.Mode != CacheDisk || r.Cache.State != "miss" || !strings.Contains(r.Cache.Detail, "created on first use") {
		t.Errorf("cache = %+v", r.Cache)
	}
	if len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "password") {
		t.Errorf("warnings = %q, want the ignored password", r.Warnings)
	}
	if n := f.as.hits.Load(); n != 0 {
		t.Errorf("bd auth status called the token endpoint %d times", n)
	}
}

// Describe never reads the secret: a secret file that cannot be read for
// content is still described without the content rules.
func TestClientCredentialsDescribeDoesNotReadTheSecret(t *testing.T) {
	f := newCCFixture(t, nil)
	rewriteSecret(t, f, "canary-cc-secret-7f3a has spaces", 0o600)
	st := LadderStatusFor(mustParseURL(t, f.data.srv.URL))
	if r := rungOf(t, st, RungCredentialsFile); r.State != StateConfigured {
		t.Errorf("status read the secret's content: %s %q", r.State, r.Error)
	}
}

// Any registered method's credential is scoped to its origin and re-resolved
// after its Expiry, not only client_credentials.
type expiringMethod struct{ n *atomic.Int64 }

func (m expiringMethod) Resolve(context.Context, SectionRequest) (creds.Credential, bool, error) {
	n := m.n.Add(1)
	return creds.Credential{Value: fmt.Sprintf("%s%d", ccTokenPre, n), Kind: creds.KindIdentity, Expiry: ccNow().Add(time.Minute)}, true, nil
}

func (expiringMethod) Describe(SectionRequest) MethodStatus { return MethodStatus{} }

func TestARegisteredMethodsCredentialIsScopedAndExpires(t *testing.T) {
	clock := fakeCCClock(t)
	clearCredentialEnvironment(t)
	var n atomic.Int64
	withSectionMethod(t, "expiring", expiringMethod{&n})
	data := newDataServer(t)
	writeSection(t, "["+data.sectionFor(t)+"]\nmethod = expiring\n")
	p := NewBearerProvider(mustParseURL(t, data.srv.URL))
	if got, err := authorizeTo(t, p, data.srv.URL+"/"); err != nil || got != "Bearer "+ccTokenPre+"1" {
		t.Fatalf("Authorize: %s, %v", redact(got), err)
	}
	if got, err := authorizeTo(t, p, "http://api.example.com/"); err == nil || got != "" {
		t.Errorf("a method's credential went to another origin")
	}
	clock.Store(int64(61 * time.Second))
	if got, _ := authorizeTo(t, p, data.srv.URL+"/"); got != "Bearer "+ccTokenPre+"2" {
		t.Errorf("an expired method credential was reused: %s", redact(got))
	}
	if !strings.Contains(p.Source(), "(method expiring)") {
		t.Errorf("Source = %q", p.Source())
	}
}

func TestClientCredentialsSourceSlug(t *testing.T) {
	f := newCCFixture(t, nil)
	p := f.provider(t)
	if _, err := authorizeTo(t, p, f.data.srv.URL+"/"); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	src := p.source
	p.mu.Unlock()
	if src != clientCredentialsSourceName || !isMethodSource(src) {
		t.Errorf("source = %q, want %q", src, clientCredentialsSourceName)
	}
}

// A 401 on one configuration's token leaves another configuration's cached
// token alone (compare and invalidate by value, not "drop everything").
func TestClientCredentials401LeavesOtherConfigurationsCached(t *testing.T) {
	a := newDataServer(t, ccTokenPre+"1")
	fa := newCCFixture(t, a,
		"method = client_credentials",
		"token_endpoint = {endpoint}",
		"client_id = "+ccClientID,
		"client_secret_file = {secret_file}",
		"scope = a")
	// A second section, same file, other server and scope, same token endpoint.
	b := newDataServer(t)
	body := "[" + fa.section + "]\nmethod = client_credentials\ntoken_endpoint = " + fa.as.endpoint() +
		"\nclient_id = " + ccClientID + "\nclient_secret_file = " + writeSecretFile(t, ccSecret, 0o600) + "\nscope = a\n" +
		"[" + b.sectionFor(t) + "]\nmethod = client_credentials\ntoken_endpoint = " + fa.as.endpoint() +
		"\nclient_id = " + ccClientID + "\nclient_secret_file = " + writeSecretFile(t, ccSecret, 0o600) + "\nscope = b\n"
	writeSection(t, body)
	if _, err := authorizeTo(t, NewBearerProvider(mustParseURL(t, a.srv.URL)), a.srv.URL+"/"); err != nil { // t1 for A
		t.Fatal(err)
	}
	if _, err := authorizeTo(t, NewBearerProvider(mustParseURL(t, b.srv.URL)), b.srv.URL+"/"); err != nil { // t2 for B
		t.Fatal(err)
	}
	before := fa.as.mints.Load()
	// A's server refuses t1: one re-mint, for A only.
	if err := fa.client(t).Do(context.Background(), listIssuesRequest(), &struct{}{}); err != nil {
		t.Fatalf("A: %v", err)
	}
	// B, through a fresh provider, still finds t2 in the process cache.
	got, err := authorizeTo(t, NewBearerProvider(mustParseURL(t, b.srv.URL)), b.srv.URL+"/")
	if err != nil || got != "Bearer "+ccTokenPre+"2" {
		t.Errorf("B = %s, %v; want its cached t2", redact(got), err)
	}
	if n := fa.as.mints.Load() - before; n != 1 {
		t.Errorf("a 401 on A's token caused %d mints, want 1 (B's cached token was dropped too)", n)
	}
}

// TestClientCredentialsAFailedMintIsHeldNotRetriedPerRequest: once a token's
// reuse window has ended, a final mint failure answers for the next requests
// of the process until the endpoint's Retry-After (or ccFailureFloor) has
// passed, so a long-lived process does not ask a rate-limited endpoint once
// per request; and no request in between carries the lapsed token.
func TestClientCredentialsAFailedMintIsHeldNotRetriedPerRequest(t *testing.T) {
	clock := fakeCCClock(t)
	f := newCCFixture(t, nil)
	f.as.expiresIn = "90"
	p := f.provider(t)
	target := f.data.srv.URL + "/"
	if got, err := authorizeTo(t, p, target); err != nil || got != "Bearer "+ccTokenPre+"1" {
		t.Fatalf("first token = %s, %v", redact(got), err)
	}
	f.as.respond = func(_ int64, w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	}
	clock.Store(int64(81 * time.Second)) // past the 80s reuse window
	for i := range 5 {
		got, err := authorizeTo(t, p, target)
		if err == nil || got != "" {
			t.Fatalf("request %d: Authorization %s, err %v; want the mint's error and no header", i, redact(got), err)
		}
		if !strings.Contains(err.Error(), "retry after 60s") {
			t.Errorf("request %d: error lacks the endpoint's answer: %v", i, err)
		}
		if i > 0 && !strings.Contains(err.Error(), "bd asks the token endpoint again in") {
			t.Errorf("request %d: a held failure does not say so: %v", i, err)
		}
		noCanary(t, "the held failure", err.Error())
	}
	if n := f.as.hits.Load(); n != 2 {
		t.Errorf("token endpoint hit %d times, want 2 (one mint, one failed mint held for the rest)", n)
	}
	clock.Store(int64(81*time.Second + 61*time.Second))
	f.as.respond = nil
	if got, err := authorizeTo(t, p, target); err != nil || got != "Bearer "+ccTokenPre+"2" {
		t.Fatalf("after the Retry-After: %s, %v; want a fresh mint", redact(got), err)
	}
}

// TestClientCredentialsALapsedTokenIsNeverSentWhenTheReMintFails: a method
// token past its reuse window is not kept when the re-mint fails, as a
// token command's still-valid token would be: the request fails with the
// mint's error and carries no Authorization header.
func TestClientCredentialsALapsedTokenIsNeverSentWhenTheReMintFails(t *testing.T) {
	clock := fakeCCClock(t)
	f := newCCFixture(t, nil)
	f.as.expiresIn = "90"
	p := f.provider(t)
	target := f.data.srv.URL + "/"
	if _, err := authorizeTo(t, p, target); err != nil {
		t.Fatal(err)
	}
	f.as.respond = func(_ int64, w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusInternalServerError)
		return true
	}
	clock.Store(int64(81 * time.Second))
	got, err := authorizeTo(t, p, target)
	if err == nil || got != "" {
		t.Fatalf("Authorization %s, err %v; want the re-mint's error and no header", redact(got), err)
	}
	if !strings.Contains(err.Error(), "HTTP 500") {
		t.Errorf("error = %v, want the token endpoint's answer", err)
	}
}

// TestClientCredentialsACanceledMintIsNotHeld: a mint the caller gave up on
// says nothing about the endpoint, so the next request mints at once.
func TestClientCredentialsACanceledMintIsNotHeld(t *testing.T) {
	f := newCCFixture(t, nil)
	f.as.respond = func(n int64, _ http.ResponseWriter, r *http.Request) bool {
		if n > 1 {
			return false
		}
		<-r.Context().Done()
		return true
	}
	p := f.provider(t)
	target := f.data.srv.URL + "/"
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Authorize(ctx, req); err == nil {
		t.Fatal("a mint past its caller's deadline succeeded")
	}
	if got, err := authorizeTo(t, p, target); err != nil || got != "Bearer "+ccTokenPre+"1" {
		t.Fatalf("after a canceled mint: %s, %v; want a mint at once", redact(got), err)
	}
}

// TestClientCredentialsFailureHold pins how long a final failure is held.
func TestClientCredentialsFailureHold(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want time.Duration
	}{
		{"a plain failure", errors.New("boom"), ccFailureFloor},
		{"no Retry-After", &oauth.Error{HTTPStatus: 429}, ccFailureFloor},
		{"a shorter Retry-After", &oauth.Error{HTTPStatus: 429, RetryAfterPresent: true, RetryAfter: time.Second}, ccFailureFloor},
		{"a longer Retry-After", &oauth.Error{HTTPStatus: 429, RetryAfterPresent: true, RetryAfter: time.Minute}, time.Minute},
		{"a huge Retry-After", &oauth.Error{HTTPStatus: 503, RetryAfterPresent: true, RetryAfter: oauth.MaxRetryAfter}, ccFailureMaxHold},
		{"wrapped", &ccError{msg: "m", err: &oauth.Error{HTTPStatus: 429, RetryAfterPresent: true, RetryAfter: time.Minute}}, time.Minute},
	} {
		if got := ccFailureHold(tc.err); got != tc.want {
			t.Errorf("%s: ccFailureHold = %s, want %s", tc.name, got, tc.want)
		}
	}
}

// TestClientCredentialsAHeldFailureIsNotHeldForAnotherAuthMethod: the hold
// is for the configuration that failed. token_endpoint_auth_method is not in
// the cache key, but it decides whether a mint succeeds, so switching it
// mints at once rather than replaying the held invalid_client.
func TestClientCredentialsAHeldFailureIsNotHeldForAnotherAuthMethod(t *testing.T) {
	f := newCCFixture(t, nil)
	f.as.respond = func(_ int64, w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") == "" {
			return false // client_secret_post: the default answer mints
		}
		w.Header().Set("Retry-After", "120")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"invalid_client"}`)
		return true
	}
	target := f.data.srv.URL + "/"
	if _, err := authorizeTo(t, f.provider(t), target); err == nil {
		t.Fatal("client_secret_basic minted against an endpoint that refuses it")
	}
	raw, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(string(raw), "method = client_credentials\n", "method = client_credentials\ntoken_endpoint_auth_method = client_secret_post\n", 1)
	if err := os.WriteFile(f.path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := authorizeTo(t, f.provider(t), target)
	if err != nil || got != "Bearer "+ccTokenPre+"1" {
		t.Fatalf("after switching to client_secret_post: %s, %v; want a mint at once", redact(got), err)
	}
}

func TestNamedCredentialFinal401EvictsRetry(t *testing.T) {
	data := newDataServer(t, ccTokenPre+"1", ccTokenPre+"2")
	f := newCCFixture(t, data)
	p := f.provider(t)
	sec, err := configfile.ReadCredentialsSection(p.host, p.port)
	if err != nil || sec == nil {
		t.Fatal("fixture section unavailable")
	}
	sec.NamedMount = data.srv.URL
	n, err := NewNamedSection(sec)
	if err != nil {
		t.Fatal(err)
	}
	p.external = func(ctx context.Context, _ wire.RefreshInfo) (string, *NamedSection, error) {
		token, err := n.Resolve(ctx)
		return token, &n, err
	}
	c, err := wire.New(p.base, p, wire.Options{HTTPClient: data.srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Do(t.Context(), listIssuesRequest(), &struct{}{}); !errors.Is(err, wire.ErrUnauthenticated) || len(data.sent()) != 2 || f.as.mints.Load() != 2 {
		t.Fatal("expected exactly two refusals")
	}
	newProcess(t)
	if tok, err := n.Resolve(t.Context()); err != nil || tok != ccTokenPre+"3" || f.as.mints.Load() != 3 {
		t.Fatal("terminal refusal was cached")
	}
}
