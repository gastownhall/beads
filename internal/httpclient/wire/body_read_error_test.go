// The typed cut-off body (body_read_error.go) over the transports a client
// really negotiates.
package wire

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// abortingEdge stands up a TLS server that answers 200 and then aborts the
// body after cut bytes (http.ErrAbortHandler). h2 offers HTTP/2 over ALPN. The
// client returned dials it the way a CA-pinned workspace does: a clone of
// http.DefaultTransport (ForceAttemptHTTP2) with the server's certificate as
// its only root.
func abortingEdge(t *testing.T, h2 bool, cut int64) (*Client, *atomic.Value, *atomic.Int64) {
	t.Helper()
	var proto atomic.Value
	var requests atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		proto.Store(r.Proto)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		// The headers leave before the body.
		w.(http.Flusher).Flush()
		body := bytes.Repeat([]byte("x"), int(cut)*2)
		if n, _ := io.Copy(w, io.LimitReader(bytes.NewReader(body), cut+1)); n > cut {
			panic(http.ErrAbortHandler)
		}
	}))
	srv.EnableHTTP2 = h2
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)

	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	transport := http.DefaultTransport.(*http.Transport).Clone() //nolint:errcheck // http.DefaultTransport is always *http.Transport
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}
	t.Cleanup(transport.CloseIdleConnections)
	base, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse edge URL: %v", err)
	}
	c, err := New(base, nil, Options{HTTPClient: &http.Client{Transport: transport, Timeout: time.Minute}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c, &proto, &requests
}

func TestABodyCutOffAfterTheAnswerIsABodyReadError(t *testing.T) {
	for _, tc := range []struct {
		name  string
		h2    bool
		proto string
		// attempts is what the stall retry makes of the cut: a reset over
		// HTTP/1.1 is retried once on another connection; an HTTP/2 stream
		// error is not a stall.
		attempts int64
	}{
		{"HTTP/2 stream reset", true, "HTTP/2.0", 1},
		{"HTTP/1.1 connection closed", false, "HTTP/1.1", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const cut = 64 << 10
			c, proto, requests := abortingEdge(t, tc.h2, cut)
			var out map[string]any
			err := c.Do(context.Background(), Request{Op: OpListEvents, Method: http.MethodGet, Path: PathEvents,
				Query: url.Values{"since": {"0"}, "limit": {"200"}}}, &out)
			if got := proto.Load(); got != tc.proto {
				t.Fatalf("the edge saw %v, want %s (the transport did not negotiate what the edge offers)", got, tc.proto)
			}
			var connect *ConnectError
			var body *BodyReadError
			if !errors.As(err, &connect) || !errors.As(err, &body) {
				t.Fatalf("err = %v (%T), want a *BodyReadError inside a *ConnectError", err, err)
			}
			if body.Op != OpListEvents || body.Status != http.StatusOK || body.Read <= 0 || body.Read > cut+1 {
				t.Errorf("BodyReadError = {Op:%s Status:%d Read:%d}, want listEvents, 200 and the bytes that arrived", body.Op, body.Status, body.Read)
			}
			// The text is the transport's own, unchanged.
			if want := "cannot reach bd serve at " + connect.ServerURL + ": " + body.Err.Error(); err.Error() != want {
				t.Errorf("err text = %q, want %q", err.Error(), want)
			}
			if n := requests.Load(); n != tc.attempts {
				t.Errorf("the edge saw %d requests, want %d", n, tc.attempts)
			}
		})
	}

	t.Run("an HTTP/1.1 cut still reads as the reset it is", func(t *testing.T) {
		c, _, _ := abortingEdge(t, false, 1<<10)
		err := c.Do(context.Background(), Request{Op: OpListEvents, Method: http.MethodGet, Path: PathEvents,
			Query: url.Values{"since": {"0"}}}, nil)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("err = %v, want errors.Is io.ErrUnexpectedEOF through the BodyReadError", err)
		}
	})

	t.Run("a server that is never reached is not one", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()
		base, _ := url.Parse("http://" + addr)
		c, err := New(base, nil, Options{})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		err = c.Do(context.Background(), Request{Op: OpListEvents, Method: http.MethodGet, Path: PathEvents,
			Query: url.Values{"since": {"0"}}}, nil)
		var body *BodyReadError
		if err == nil || errors.As(err, &body) || !strings.Contains(err.Error(), "cannot reach bd serve") {
			t.Errorf("err = %v, want a connect failure that is not a BodyReadError", err)
		}
	})
}
