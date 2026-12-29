package wire

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage/uow"
)

// TestBdServeChallengeRoundTrip: bd's own client against a real bd serve with
// a token file. Every 401 now carries a realm and an RFC 6750 error code, and
// the client still maps it to ErrUnauthenticated, without and with a
// credential.
func TestBdServeChallengeRoundTrip(t *testing.T) {
	tokens := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(tokens, []byte("canary-roundtrip-good\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	auth, err := httpapi.NewTokenFileAuth(tokens)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := httpapi.Listen(httpapi.Config{
		Addr:     "127.0.0.1:0",
		Provider: refusingProvider{},
		Auth:     auth,
		Stdout:   io.Discard,
		Stderr:   io.Discard,
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	serveCtx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(serveCtx) }()
	t.Cleanup(func() {
		stop()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("Serve did not return")
		}
	})
	base, err := url.Parse("http://" + srv.Addr())
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		creds CredentialProvider
		want  string
	}{
		{"no credential", nil, `Bearer realm="beads"`},
		{"refused token", &staticToken{tokens: []string{"canary-roundtrip-wrong"}}, `Bearer realm="beads", error="invalid_token"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &challengeRecorder{next: http.DefaultTransport}
			c, err := New(base, tc.creds, Options{HTTPClient: &http.Client{Transport: rt, Timeout: 20 * time.Second}})
			if err != nil {
				t.Fatal(err)
			}
			err = c.Do(ctx(t), listIssues(), &struct{}{})
			if !errors.Is(err, ErrUnauthenticated) {
				t.Fatalf("Do = %v, want ErrUnauthenticated", err)
			}
			if got := rt.last(); !slices.Equal(got, []string{tc.want}) {
				t.Errorf("WWW-Authenticate = %q, want %q", got, tc.want)
			}
		})
	}
}

// refusingProvider is a database that is never reached: every request in the
// round trip is refused by the credential check first.
type refusingProvider struct{}

func (refusingProvider) NewUOW(context.Context) (uow.UnitOfWork, error) {
	return nil, errors.New("refusingProvider: no database in a credential test")
}
func (refusingProvider) Close(context.Context) error { return nil }

// challengeRecorder keeps the WWW-Authenticate values of the last response.
type challengeRecorder struct {
	next http.RoundTripper
	mu   sync.Mutex
	vals []string
}

func (c *challengeRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := c.next.RoundTrip(req)
	if resp != nil {
		c.mu.Lock()
		c.vals = slices.Clone(resp.Header.Values("WWW-Authenticate"))
		c.mu.Unlock()
	}
	return resp, err
}

func (c *challengeRecorder) last() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vals
}
