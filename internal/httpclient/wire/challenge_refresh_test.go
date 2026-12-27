package wire

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
)

// canaryToken is never a real credential; the tests assert it never reaches
// an error.
const canaryToken = "canary-tok-7f3a9c"

// challengeToken is a provider that implements both refresh halves, so the
// tests can see which one the client chose and what it was told.
type challengeToken struct {
	mu       sync.Mutex
	tokens   []string
	retry    bool
	err      error
	infos    []RefreshInfo
	refreshN int
	source   string
}

func (p *challengeToken) Authorize(_ context.Context, req *http.Request) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.tokens) > 0 && p.tokens[0] != "" {
		req.Header.Set("Authorization", "Bearer "+p.tokens[0])
	}
	return nil
}

func (p *challengeToken) Refresh(context.Context) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refreshN++
	return false, nil
}

func (p *challengeToken) RefreshChallenge(_ context.Context, info RefreshInfo) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.infos = append(p.infos, info)
	if p.err != nil {
		return false, p.err
	}
	if p.retry && len(p.tokens) > 1 {
		p.tokens = p.tokens[1:]
	}
	return p.retry, nil
}

func (p *challengeToken) Source() string { return p.source }

// UnauthenticatedHint marks this test provider as standing in for the
// default ladder, whose settings the hint names.
func (p *challengeToken) UnauthenticatedHint() string { return UnauthenticatedHint }

func (p *challengeToken) seen() []RefreshInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]RefreshInfo(nil), p.infos...)
}

func invalidToken(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="beads", error="invalid_token", error_description="expired"`)
	problemJSON(w, http.StatusUnauthorized, `{"status":401,"code":"unauthenticated","detail":"missing or invalid bearer token","request_id":"r"}`)
}

func TestA401PrefersRefreshChallengeAndHandsItTheRefusedValue(t *testing.T) {
	creds := &challengeToken{tokens: []string{canaryToken, "canary-tok-2"}, retry: true}
	c, rec := newTestClient(t, Options{}, creds, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer canary-tok-2" {
			invalidToken(w)
			return
		}
		_, _ = io.WriteString(w, `{"has_more":false,"items":[]}`)
	})

	var page apigen.IssuesPage
	if err := c.Do(ctx(t), listIssues(), &page); err != nil {
		t.Fatalf("Do: %v", err)
	}
	if rec.count() != 2 {
		t.Fatalf("made %d requests, want the 401 and one retry", rec.count())
	}
	infos := creds.seen()
	if len(infos) != 1 || creds.refreshN != 0 {
		t.Fatalf("RefreshChallenge ran %d times and Refresh %d; want 1 and 0", len(infos), creds.refreshN)
	}
	info := infos[0]
	if info.Refused != "Bearer "+canaryToken {
		t.Errorf("Refused = %q, want the exact Authorization value of the refused attempt", info.Refused)
	}
	if info.Challenge == nil || info.Challenge.Error != "invalid_token" || info.Challenge.Realm != "beads" {
		t.Errorf("Challenge = %+v, want the parsed Bearer challenge", info.Challenge)
	}
}

func TestRefreshChallengeIsToldThereWasNoChallenge(t *testing.T) {
	creds := &challengeToken{tokens: []string{canaryToken}}
	c, _ := newTestClient(t, Options{}, creds, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized) // an edge: no challenge, no body
	})
	err := c.Do(ctx(t), listIssues(), &struct{}{})
	if !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("err = %v, want ErrUnauthenticated", err)
	}
	infos := creds.seen()
	if len(infos) != 1 || infos[0].Challenge != nil || infos[0].Refused != "Bearer "+canaryToken {
		t.Errorf("infos = %+v, want one with no challenge and the refused value", infos)
	}
}

func TestRefreshChallengeKeepsTheOneRetryRule(t *testing.T) {
	creds := &challengeToken{tokens: []string{canaryToken, "canary-tok-2", "canary-tok-3"}, retry: true}
	c, rec := newTestClient(t, Options{}, creds, func(w http.ResponseWriter, _ *http.Request) {
		invalidToken(w)
	})
	err := c.Do(ctx(t), listIssues(), &struct{}{})
	if !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("err = %v, want ErrUnauthenticated", err)
	}
	if rec.count() != 2 || len(creds.seen()) != 1 {
		t.Errorf("made %d requests and %d refreshes, want 2 and 1", rec.count(), len(creds.seen()))
	}
}

func TestAFailingRefreshChallengeFailsClosed(t *testing.T) {
	creds := &challengeToken{tokens: []string{canaryToken}, err: errors.New("token command exited 1")}
	c, rec := newTestClient(t, Options{}, creds, func(w http.ResponseWriter, _ *http.Request) {
		invalidToken(w)
	})
	err := c.Do(ctx(t), listIssues(), &struct{}{})
	if err == nil || !strings.Contains(err.Error(), "token command exited 1") {
		t.Fatalf("err = %v, want the refresh failure", err)
	}
	if rec.count() != 1 {
		t.Errorf("made %d requests, want 1: a failed refresh sends nothing more", rec.count())
	}
	if strings.Contains(err.Error(), canaryToken) {
		t.Errorf("the credential leaked into the error: %v", err)
	}
}

func TestTheWatchStreamHandsRefreshChallengeTheRefusedValue(t *testing.T) {
	creds := &challengeToken{tokens: []string{canaryToken, "canary-tok-2"}, retry: true}
	c, _ := newTestClient(t, Options{}, creds, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer canary-tok-2" {
			invalidToken(w)
			return
		}
		writeSSE(t, w, "id: 1\ndata: {\"seq\":1}\n\n")
	})
	stream, err := c.WatchEvents(ctx(t), 0)
	if err != nil {
		t.Fatalf("WatchEvents: %v", err)
	}
	stream.Close()
	infos := creds.seen()
	if len(infos) != 1 || infos[0].Refused != "Bearer "+canaryToken {
		t.Fatalf("infos = %+v, want one carrying the refused value", infos)
	}
	if infos[0].Challenge == nil || infos[0].Challenge.Error != "invalid_token" {
		t.Errorf("Challenge = %+v, want the parsed challenge", infos[0].Challenge)
	}
}

func TestABDPCallHandsRefreshChallengeTheRefusedValue(t *testing.T) {
	f := &fakeBDP{}
	n := 0
	creds := &challengeToken{tokens: []string{canaryToken, "canary-tok-2"}, retry: true}
	c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, creds, f.handler(t, func(string, CallRequest) (int, string) {
		n++
		if n == 1 {
			return 401, `{"type":"x","title":"u","status":401,"code":"unauthenticated","retry":"never"}`
		}
		return 200, success(`{"id":"bd-1"}`)
	}))
	var r Request
	r.Op, r.Method, r.Path = OpCreateIssue, http.MethodPost, PathIssues
	r.Body = apigen.CreateIssueRequest{Title: "t"}
	if err := c.Do(context.Background(), r, &apigen.Issue{}); err != nil {
		t.Fatal(err)
	}
	infos := creds.seen()
	if len(infos) != 1 || infos[0].Refused != "Bearer "+canaryToken {
		t.Fatalf("infos = %+v, want one carrying the refused value", infos)
	}
}

// TestTheFinal401SaysWhatWasRefusedAndHowToFixIt: the error names the origin's
// rung, the server's sanitized error and realm, and the hint, and never the
// credential.
func TestTheFinal401SaysWhatWasRefusedAndHowToFixIt(t *testing.T) {
	creds := &challengeToken{tokens: []string{canaryToken}, source: "BEADS_HTTP_TOKEN_COMMAND"}
	c, _ := newTestClient(t, Options{}, creds, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", "Bearer realm=\"be\\\u00e9ads\", error=\"invalid_token\"")
		problemJSON(w, http.StatusUnauthorized, `{"status":401,"code":"unauthenticated","detail":"missing or invalid bearer token","request_id":"r"}`)
	})
	err := c.Do(ctx(t), listIssues(), &struct{}{})
	if !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("err = %v, want ErrUnauthenticated", err)
	}
	msg := err.Error()
	for _, want := range []string{"credential from BEADS_HTTP_TOKEN_COMMAND", `error="invalid_token"`, `realm=`, UnauthenticatedHint} {
		if !strings.Contains(msg, want) {
			t.Errorf("error lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, canaryToken) {
		t.Errorf("the credential leaked into the error: %s", msg)
	}
	var prob *ProblemError
	if !errors.As(err, &prob) || prob.Challenge == nil || prob.Challenge.Error != "invalid_token" {
		t.Errorf("ProblemError.Challenge = %+v, want the parsed challenge", prob)
	}
}

func TestTheFinal401SanitizesTheServersWords(t *testing.T) {
	creds := &challengeToken{tokens: []string{canaryToken}, source: "BEADS_HTTP_TOKEN"}
	c, _ := newTestClient(t, Options{}, creds, func(w http.ResponseWriter, _ *http.Request) {
		// obs-text is legal in a quoted-string; an ANSI escape is not, but the
		// rendering must stay one safe line whatever was accepted.
		w.Header().Set("WWW-Authenticate", "Bearer realm=\"line\u0085break\", error=\"x\"")
		w.WriteHeader(http.StatusUnauthorized)
	})
	err := c.Do(ctx(t), listIssues(), &struct{}{})
	if err == nil {
		t.Fatal("want an error")
	}
	if strings.ContainsRune(err.Error(), '\u0085') || strings.ContainsAny(err.Error(), "\n\r\x1b") {
		t.Errorf("a control rune from the challenge reached the error: %q", err.Error())
	}
}

func TestAn401WithNoCredentialSaysNoneWasConfiguredForTheOrigin(t *testing.T) {
	for name, creds := range map[string]CredentialProvider{
		"no provider":             nil,
		"a provider with no rung": &challengeToken{},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newTestClient(t, Options{}, creds, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="beads"`)
				w.WriteHeader(http.StatusUnauthorized) // an edge 401: no problem body
			})
			err := c.Do(ctx(t), listIssues(), &struct{}{})
			if !errors.Is(err, ErrUnauthenticated) {
				t.Fatalf("err = %v, want ErrUnauthenticated", err)
			}
			u, _ := url.Parse(c.base.String())
			want := "no credential configured for " + u.Scheme + "://" + u.Host
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error lacks %q:\n%s", want, err)
			}
			if strings.Contains(err.Error(), "credential from") {
				t.Errorf("a refusal with no credential named a source: %s", err)
			}
		})
	}
}

// apiKeyProvider authorizes with a header of its own and cannot name where its
// credential comes from: a CredentialProvider may authorize a request any way
// it likes.
type apiKeyProvider struct{}

func (apiKeyProvider) Authorize(_ context.Context, req *http.Request) error {
	req.Header.Set("X-Api-Key", canaryToken)
	return nil
}

func (apiKeyProvider) Refresh(context.Context) (bool, error) { return false, nil }

// TestAn401ToAProviderThatCannotNameItsSourceDoesNotClaimNone: a request with
// no Authorization header from a provider that cannot report its source is not
// said to have had no credential configured; it may have sent one some other
// way.
func TestAn401ToAProviderThatCannotNameItsSourceDoesNotClaimNone(t *testing.T) {
	c, rec := newTestClient(t, Options{}, apiKeyProvider{}, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="beads"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	err := c.Do(ctx(t), listIssues(), &struct{}{})
	if !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("err = %v, want ErrUnauthenticated", err)
	}
	if got := rec.at(t, 0).header.Get("X-Api-Key"); got != canaryToken {
		t.Fatalf("the provider's own header was not sent: %q", got)
	}
	if strings.Contains(err.Error(), "no credential configured") {
		t.Errorf("a provider that sent its own credential was said to have none: %s", err)
	}
	if strings.Contains(err.Error(), canaryToken) {
		t.Errorf("the credential leaked into the error: %s", err)
	}
}
