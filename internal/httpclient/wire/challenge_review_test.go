package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"unicode"
	"unicode/utf8"
)

const doorCanary = "canary-door-77ab"

// doorProvider implements the challenge half and rotates to its next token
// on a refresh.
type doorProvider struct {
	mu     sync.Mutex
	tokens []string
	infos  []RefreshInfo
}

func (p *doorProvider) Authorize(_ context.Context, req *http.Request) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.tokens) > 0 {
		req.Header.Set("Authorization", "Bearer "+p.tokens[0])
	}
	return nil
}

func (p *doorProvider) Refresh(context.Context) (bool, error) { return false, nil }

func (p *doorProvider) RefreshChallenge(_ context.Context, info RefreshInfo) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.infos = append(p.infos, info)
	if len(p.tokens) > 1 {
		p.tokens = p.tokens[1:]
		return true, nil
	}
	return false, nil
}

// TestEveryBDPPathHandsRefreshChallengeTheRefusedValue walks every BDP door
// that retries a 401: each must hand the provider the exact refused value and
// the parsed challenge, retry once, and replay the same body.
func TestEveryBDPPathHandsRefreshChallengeTheRefusedValue(t *testing.T) {
	type door struct {
		name string
		call func(c *Client) error
	}
	doors := []door{
		{"Get", func(c *Client) error { _, err := c.Get(context.Background(), "issues/bd-1"); return err }},
		{"List", func(c *Client) error { _, err := c.List(context.Background(), ListParams{Limit: 5}); return err }},
		{"Revisions", func(c *Client) error {
			_, err := c.Revisions(context.Background(), "issues/bd-1", RevisionsParams{})
			return err
		}},
		{"Create", func(c *Client) error {
			_, err := c.Create(context.Background(), json.RawMessage(`{"title":"t"}`), "idem-1")
			return err
		}},
		{"Put", func(c *Client) error {
			_, err := c.Put(context.Background(), "issues/bd-1", json.RawMessage(`{"title":"t"}`), WriteGuards{})
			return err
		}},
		{"Patch", func(c *Client) error {
			_, err := c.Patch(context.Background(), "issues/bd-1", json.RawMessage(`[]`), WriteGuards{})
			return err
		}},
		{"Delete", func(c *Client) error {
			_, err := c.Delete(context.Background(), "issues/bd-1", WriteGuards{}, DeleteOptions{})
			return err
		}},
		{"Call", func(c *Client) error {
			_, err := c.Call(context.Background(), "some/op", []CallArgument{{Name: "x", Value: 1}})
			return err
		}},
		{"Pull", func(c *Client) error {
			s, err := c.Pull(context.Background(), "sys/changes", "")
			if s != nil {
				s.Close()
			}
			return err
		}},
		{"WatchEvents/BDP", func(c *Client) error {
			s, err := c.WatchEvents(context.Background(), 0)
			if s != nil {
				s.Close()
			}
			return err
		}},
	}
	for _, d := range doors {
		t.Run(d.name, func(t *testing.T) {
			p := &doorProvider{tokens: []string{doorCanary, "canary-door-2"}}
			var mu sync.Mutex
			var bodies [][]byte
			c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, p, func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				mu.Lock()
				bodies = append(bodies, b)
				mu.Unlock()
				if r.Header.Get("Authorization") == "Bearer "+doorCanary {
					w.Header().Set("WWW-Authenticate", `Bearer realm="beads", error="invalid_token"`)
					problemJSON(w, http.StatusUnauthorized, `{"type":"x","title":"u","status":401,"code":"unauthenticated","retry":"never"}`)
					return
				}
				if strings.HasSuffix(r.URL.Path, "/-/pull") {
					writeSSE(t, w, "id: 1\ndata: {\"seq\":1}\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"outcome":{"kind":"success","value":{}},"cause":"c","callId":"i"}`)
			})
			_ = d.call(c)
			p.mu.Lock()
			infos := append([]RefreshInfo(nil), p.infos...)
			p.mu.Unlock()
			if len(infos) != 1 || infos[0].Refused != "Bearer "+doorCanary {
				t.Errorf("RefreshChallenge saw %d infos, want one with the refused value", len(infos))
			} else if infos[0].Challenge == nil || infos[0].Challenge.Error != "invalid_token" {
				t.Errorf("Challenge = %+v, want the parsed challenge", infos[0].Challenge)
			}
			if rec.count() != 2 {
				t.Errorf("made %d requests, want the 401 and one retry", rec.count())
			}
			mu.Lock()
			defer mu.Unlock()
			if len(bodies) == 2 && !bytes.Equal(bodies[0], bodies[1]) {
				t.Errorf("the retry sent a different body:\n%s\n%s", bodies[0], bodies[1])
			}
		})
	}
}

// TestABDP401InsideA200StillKnowsWhatWasSent: a BDP reply can carry a 401
// failure outcome on an HTTP 200. The refused value still reaches the
// provider, and the error does not claim nothing was configured.
func TestABDP401InsideA200StillKnowsWhatWasSent(t *testing.T) {
	p := &doorProvider{tokens: []string{doorCanary}}
	c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, p, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"outcome":{"kind":"failure","error":{"status":401,"code":"unauthenticated","detail":"d"}},"cause":"c","callId":"i"}`)
	})
	var r Request
	r.Op, r.Method, r.Path = OpListIssues, http.MethodGet, PathIssues
	err := c.Do(context.Background(), r, &struct{}{})
	if err == nil {
		t.Fatal("want the 401")
	}
	p.mu.Lock()
	infos := append([]RefreshInfo(nil), p.infos...)
	p.mu.Unlock()
	if len(infos) != 1 || infos[0].Refused != "Bearer "+doorCanary {
		t.Errorf("RefreshChallenge saw %d infos (refused set: %v), want the refused value", len(infos), len(infos) == 1 && infos[0].Refused != "")
	}
	if strings.Contains(err.Error(), "no credential configured") {
		t.Errorf("the error claims nothing was configured although a credential was sent: %v", err)
	}
	if strings.Contains(err.Error(), doorCanary) {
		t.Errorf("the credential leaked into the error: %v", err)
	}
}

// TestDiscoveryAndCapabilities401sSayWhatWasRefused: the BDP discovery and
// capabilities reads, which take no refresh, still name the rung the refused
// credential came from on their 401.
func TestDiscoveryAndCapabilities401sSayWhatWasRefused(t *testing.T) {
	for name, call := range map[string]func(c *Client) error{
		"Discover":         func(c *Client) error { _, err := c.Discover(context.Background()); return err },
		"CoreCapabilities": func(c *Client) error { _, err := c.CoreCapabilities(context.Background()); return err },
	} {
		t.Run(name, func(t *testing.T) {
			p := &challengeToken{tokens: []string{doorCanary}, source: "BEADS_HTTP_TOKEN"}
			c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, p, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("WWW-Authenticate", `Bearer realm="beads", error="invalid_token"`)
				problemJSON(w, http.StatusUnauthorized, `{"type":"x","title":"u","status":401,"code":"unauthenticated","retry":"never"}`)
			})
			err := call(c)
			if !errors.Is(err, ErrUnauthenticated) {
				t.Fatalf("err = %v, want ErrUnauthenticated", err)
			}
			if !strings.Contains(err.Error(), "credential from BEADS_HTTP_TOKEN") {
				t.Errorf("the 401 does not name the rung: %s", err)
			}
			if strings.Contains(err.Error(), doorCanary) {
				t.Errorf("the credential leaked into the error: %s", err)
			}
		})
	}
}

// TestChallengeEchoEscapesWhatItCannotStrip: the echo is safe for any
// Challenge, including one an embedder built by hand: bidi overrides,
// zero-width characters and raw high bytes are escaped, quotes are quoted,
// and each value is capped.
func TestChallengeEchoEscapesWhatItCannotStrip(t *testing.T) {
	for name, v := range map[string]string{
		"rlo bidi override": "\u202egnp.exe",
		"zero width space":  "zw\u200bsp",
		"raw high byte":     "raw\x9b31mRED",
		"invalid utf-8":     "bad\xff\xfe",
	} {
		t.Run(name, func(t *testing.T) {
			echo := challengeEcho(&Challenge{Error: v, Realm: v})
			if !utf8.ValidString(echo) {
				t.Fatalf("echo is not valid UTF-8: %q", echo)
			}
			for _, r := range echo {
				if !unicode.IsPrint(r) {
					t.Errorf("non-printable rune %U in echo %q", r, echo)
				}
			}
		})
	}
	if got, want := challengeEcho(&Challenge{Realm: `a "q" \ b`}), `realm="a \"q\" \\ b"`; got != want {
		t.Errorf("echo = %s, want %s", got, want)
	}
	long := strings.Repeat("A", 300)
	echo := challengeEcho(&Challenge{Realm: long})
	if n := strings.Count(echo, "A"); n != maxChallengeEcho {
		t.Errorf("echo carries %d bytes of the value, want the %d-byte cap", n, maxChallengeEcho)
	}
	if !strings.Contains(echo, "...") {
		t.Errorf("a capped echo does not say it was cut: %s", echo)
	}
}

// TestAChallengeValueIsKeptExactlyOrNotAtAll: a value that is not clean text
// (a zero-width space, a tab, a soft hyphen, a bidi override, a raw high byte,
// invalid UTF-8, a line separator) is dropped, never cleaned, so no consumer
// reads text the server did not send: cleaning would have turned these into
// realm "admin", scope "readwrite" and error "invalid_token". Clean values
// beside them are kept byte for byte, and a dropped param still counts
// against the duplicate and param-count bounds.
func TestAChallengeValueIsKeptExactlyOrNotAtAll(t *testing.T) {
	cs := ParseChallenges([]string{"Bearer realm=\"ad\u200bmin\", scope=\"read\twrite\", error=\"inv\u00adalid_token\", " +
		"error_description=\"a\u202eb\x9bc\xffd\", resource_metadata=\"x\u2028y\", title=\"caf\u00e9, kept as sent\""})
	if len(cs) != 1 {
		t.Fatalf("ParseChallenges = %+v, want one challenge", cs)
	}
	c := cs[0]
	if c.Realm != "" || c.Scope != "" || c.Error != "" || c.ResourceMetadata != "" {
		t.Errorf("an unclean value survived: realm %q, scope %q, error %q, resource_metadata %q", c.Realm, c.Scope, c.Error, c.ResourceMetadata)
	}
	if want := "caf\u00e9, kept as sent"; len(c.Params) != 1 || c.Params["title"] != want {
		t.Errorf("Params = %q, want only title = %q, byte for byte", c.Params, want)
	}
	if got := ParseChallenges([]string{"Bearer realm=\"a\u200bb\", REALM=\"admin\""}); got != nil {
		t.Errorf("a duplicate of a dropped param parsed: %+v", got)
	}
	if got := ParseChallenges([]string{"Bearer x=\"\u200b\", " + manyParams(maxChallengeParams)}); got != nil {
		t.Errorf("a dropped param did not count against the param limit: %+v", got)
	}
	if got := ParseChallenges([]string{"Bearer x=\"\u200b\", " + manyParams(maxChallengeParams-1)}); len(got) != 1 || len(got[0].Params) != maxChallengeParams-1 {
		t.Errorf("exactly maxChallengeParams params, one dropped, = %+v", got)
	}
}

// TestTheHintIsTheProvidersToGive: the configuration hint names the default
// ladder's settings, so it is shown only when the provider says that is where
// its credential comes from.
func TestTheHintIsTheProvidersToGive(t *testing.T) {
	plain := &staticToken{tokens: []string{"canary-plain"}}
	c, _ := newTestClient(t, Options{}, plain, func(w http.ResponseWriter, _ *http.Request) { unauthenticated(w) })
	err := c.Do(ctx(t), listIssues(), &struct{}{})
	if err == nil || strings.Contains(err.Error(), UnauthenticatedHint) {
		t.Errorf("a provider that gives no hint got the default ladder's: %v", err)
	}
	c, _ = newTestClient(t, Options{}, nil, func(w http.ResponseWriter, _ *http.Request) { unauthenticated(w) })
	if err := c.Do(ctx(t), listIssues(), &struct{}{}); err == nil || strings.Contains(err.Error(), UnauthenticatedHint) {
		t.Errorf("a client with no provider got the default ladder's hint: %v", err)
	}
}
