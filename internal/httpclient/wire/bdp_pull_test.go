package wire

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
)

// TestBDPPullReadsTheChannelRaw: Pull is GET {base}/{channel}/-/pull with
// the sse transport and the cursor as `after`, and each event comes back as
// the service sent it, a `v0` member included.
func TestBDPPullReadsTheChannelRaw(t *testing.T) {
	const ev1 = `{"kind":"updated","cursor":"7","v0":{"seq":7}}`
	const ev2 = `{"kind":"created","cursor":"8"}`
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": heartbeat\n\nid: 7\ndata: "+ev1+"\n\nid: 8\ndata: "+ev2+"\n\n")
	})
	stream, err := c.Pull(context.Background(), "streams/team-a", "6")
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	defer stream.Close()
	for _, want := range []string{ev1, ev2} {
		got, err := stream.Next()
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if string(got.Data) != want {
			t.Errorf("event data = %s, want %s", got.Data, want)
		}
	}
	if _, err := stream.Next(); err == nil {
		t.Error("the stream did not end with the body")
	}
	got := rec.at(t, 0)
	if got.method != http.MethodGet || got.rawPath != "/streams/team-a/-/pull" || got.rawQuery != "after=6" {
		t.Errorf("sent %s %s?%s", got.method, got.rawPath, got.rawQuery)
	}
	if got.header.Get("transport") != "sse" || got.header.Get("format") != "sse" || got.header.Get("Accept") != "text/event-stream" {
		t.Errorf("headers transport=%q format=%q accept=%q", got.header.Get("transport"), got.header.Get("format"), got.header.Get("Accept"))
	}
}

// TestBDPPullRefusals: a refusal before the stream opens is a ProblemError
// with the service's status; a channel that is not a path id, and a v0
// client, send nothing.
func TestBDPPullRefusals(t *testing.T) {
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		problemJSON(w, http.StatusNotFound, `{"type":"tag:bdp.dev,2026:problem/resource-not-found","status":404,"code":"resource-not-found","title":"No such resource"}`)
	})
	_, err := c.Pull(context.Background(), "no/such", "")
	var prob *ProblemError
	if !errors.As(err, &prob) || prob.Status != http.StatusNotFound {
		t.Errorf("Pull on an absent channel = %v, want a 404 ProblemError", err)
	}
	if got := rec.at(t, 0); got.rawQuery != "" {
		t.Errorf("a pull with no cursor sent the query %q", got.rawQuery)
	}
	for _, bad := range []string{"", "/sys/changes", "a/-/b"} {
		if _, err := c.Pull(context.Background(), bad, ""); err == nil {
			t.Errorf("Pull(%q) was accepted", bad)
		}
	}
	if rec.count() != 1 {
		t.Errorf("made %d requests, want only the first", rec.count())
	}
	v0, v0rec := newTestClient(t, Options{}, nil, func(http.ResponseWriter, *http.Request) {})
	if _, err := v0.Pull(context.Background(), "sys/changes", ""); err == nil || v0rec.count() != 0 {
		t.Errorf("a v0 client pulled: %v, %d requests", err, v0rec.count())
	}
}
