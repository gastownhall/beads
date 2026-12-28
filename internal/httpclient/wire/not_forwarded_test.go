package wire

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
)

// notForwarded is the hosted gateway's refusal of a request it never sent to
// the project's service: a 503 `unavailable` whose reason is `not_forwarded`,
// with the gateway's Retry-After. ErrBusy is what mapProblem's 503 default
// branch gives the gateway's code.
func notForwarded(retryAfter time.Duration) *ProblemError {
	return &ProblemError{
		Status: http.StatusServiceUnavailable, Code: CodeGatewayUnavailable, Reason: ReasonNotForwarded,
		Err: ErrBusy, RetryAfter: retryAfter,
	}
}

func TestNotForwardedIsTheGatewaysUnsentRefusalOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		prob *ProblemError
		want bool
	}{
		{"503 unavailable not_forwarded", notForwarded(2 * time.Second), true},
		{"503 unavailable, no reason", &ProblemError{Status: http.StatusServiceUnavailable, Code: CodeGatewayUnavailable, Err: ErrBusy}, false},
		{"503 busy not_forwarded (bd serve's code)", &ProblemError{Status: http.StatusServiceUnavailable, Code: "busy", Reason: ReasonNotForwarded, Err: ErrBusy}, false},
		{"503 db_unavailable not_forwarded", &ProblemError{Status: http.StatusServiceUnavailable, Code: "db_unavailable", Reason: ReasonNotForwarded, Err: ErrDBUnavailable}, false},
		{"429 unavailable not_forwarded", &ProblemError{Status: http.StatusTooManyRequests, Code: CodeGatewayUnavailable, Reason: ReasonNotForwarded}, false},
		{"502 outcome_unknown", &ProblemError{Status: http.StatusBadGateway, Code: "outcome_unknown", Err: ErrServerFault}, false},
		{"503 unavailable, reason in another case", &ProblemError{Status: http.StatusServiceUnavailable, Code: CodeGatewayUnavailable, Reason: "NOT_FORWARDED", Err: ErrBusy}, false},
	} {
		if got := tc.prob.NotForwarded(); got != tc.want {
			t.Errorf("%s: NotForwarded() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestTheGatewaysNotForwardedAnswerDecodes: the body the gateway sends
// (gascity/beads-team-server#563, v0gw.NotForwarded) decodes to a problem
// that says so, carries the Retry-After, and is still the 503 every read
// already comes back to.
func TestTheGatewaysNotForwardedAnswerDecodes(t *testing.T) {
	header := http.Header{}
	header.Set("Retry-After", "2")
	body := []byte(gatewayNotForwarded)
	prob := mapProblem(target{op: OpCreateIssue, serverURL: "https://beads.example.com"}, http.StatusServiceUnavailable, header, body, DefaultMaxRetryAfter)
	if !prob.NotForwarded() {
		t.Fatalf("decoded %+v, want NotForwarded", prob)
	}
	if prob.RetryAfter != 2*time.Second {
		t.Errorf("RetryAfter = %v, want the gateway's 2s", prob.RetryAfter)
	}
	if !prob.Retryable() || !errors.Is(prob, ErrBusy) {
		t.Errorf("Retryable() = %v, errors.Is(ErrBusy) = %v; want the 503 class a read retries", prob.Retryable(), errors.Is(prob, ErrBusy))
	}
}

func TestRetryNotForwardedResendsAWriteTheGatewayNeverSent(t *testing.T) {
	slept := stubReadRetry(t, noJitter)
	send, calls := answers(notForwarded(2*time.Second), notForwarded(2*time.Second))
	if err := RetryNotForwarded(ctx(t), send); err != nil {
		t.Fatalf("RetryNotForwarded = %v, want the third attempt's success", err)
	}
	if *calls != 3 {
		t.Errorf("sent %d times, want 3", *calls)
	}
	if want := []time.Duration{2 * time.Second, 2 * time.Second}; len(*slept) != 2 || (*slept)[0] != want[0] || (*slept)[1] != want[1] {
		t.Errorf("slept %v, want %v (each Retry-After as given)", *slept, want)
	}
}

func TestRetryNotForwardedStopsAfterMaxReadAttempts(t *testing.T) {
	stubReadRetry(t, noJitter)
	send, calls := answers(notForwarded(0), notForwarded(0), notForwarded(0), notForwarded(0))
	err := RetryNotForwarded(ctx(t), send)
	var prob *ProblemError
	if !errors.As(err, &prob) || !prob.NotForwarded() {
		t.Fatalf("RetryNotForwarded = %v, want the last refusal", err)
	}
	if *calls != MaxReadAttempts {
		t.Errorf("sent %d times, want %d", *calls, MaxReadAttempts)
	}
}

func TestRetryNotForwardedBacksOffWhenTheGatewayNamesNoWait(t *testing.T) {
	slept := stubReadRetry(t, noJitter)
	send, _ := answers(notForwarded(0), notForwarded(0))
	if err := RetryNotForwarded(ctx(t), send); err != nil {
		t.Fatalf("RetryNotForwarded: %v", err)
	}
	if want := []time.Duration{BaseReadRetryBackoff, 2 * BaseReadRetryBackoff}; len(*slept) != 2 || (*slept)[0] != want[0] || (*slept)[1] != want[1] {
		t.Errorf("slept %v, want %v", *slept, want)
	}
}

func TestRetryNotForwardedJitterOnlyLengthensTheWait(t *testing.T) {
	slept := stubReadRetry(t, maxJitter)
	send, _ := answers(notForwarded(2 * time.Second))
	if err := RetryNotForwarded(ctx(t), send); err != nil {
		t.Fatalf("RetryNotForwarded: %v", err)
	}
	if want := 2*time.Second + MaxReadRetryJitter; len(*slept) != 1 || (*slept)[0] != want {
		t.Errorf("slept %v, want [%v] (Retry-After plus the capped jitter)", *slept, want)
	}
}

func TestRetryNotForwardedGivesUpRatherThanWaitPastTheCap(t *testing.T) {
	slept := stubReadRetry(t, noJitter)
	wait := MaxReadRetryWait/2 + time.Second
	send, calls := answers(notForwarded(wait), notForwarded(wait))
	if err := RetryNotForwarded(ctx(t), send); err == nil {
		t.Fatal("RetryNotForwarded succeeded past the wait cap")
	}
	if *calls != 2 || len(*slept) != 1 {
		t.Errorf("sent %d times after sleeping %v, want 2 sends and one sleep", *calls, *slept)
	}
	*slept = nil
	send, calls = answers(notForwarded(MaxReadRetryWait + time.Second))
	if err := RetryNotForwarded(ctx(t), send); err == nil || *calls != 1 || len(*slept) != 0 {
		t.Errorf("err=%v sends=%d slept=%v, want the refusal at once", err, *calls, *slept)
	}
}

// TestRetryNotForwardedSendsEveryOtherAnswerOnce: nothing but the gateway's
// not_forwarded refusal says a request was never sent, so a write answered any
// other way, a 503 included, is not sent again. A 502 outcome_unknown is a
// write that may have been applied.
func TestRetryNotForwardedSendsEveryOtherAnswerOnce(t *testing.T) {
	stubReadRetry(t, noJitter)
	for name, first := range map[string]error{
		"503 unavailable without the reason": &ProblemError{Status: http.StatusServiceUnavailable, Code: CodeGatewayUnavailable, Err: ErrBusy, RetryAfter: 5 * time.Second},
		"503 busy":                           busy(time.Second),
		"503 db_unavailable":                 &ProblemError{Status: http.StatusServiceUnavailable, Code: "db_unavailable", Err: ErrDBUnavailable},
		"429":                                rateLimited(time.Second),
		"502 outcome_unknown":                &ProblemError{Status: http.StatusBadGateway, Code: "outcome_unknown", Err: ErrServerFault},
		"500 internal":                       &ProblemError{Status: http.StatusInternalServerError, Code: "internal", Err: ErrServerFault},
		"409 already_claimed":                &ProblemError{Status: http.StatusConflict, Code: "already_claimed"},
		"a transport error":                  errors.New("connection reset by peer"),
	} {
		send, calls := answers(first)
		if err := RetryNotForwarded(ctx(t), send); err != first || *calls != 1 {
			t.Errorf("%s: err=%v sends=%d, want the first answer, sent once", name, err, *calls)
		}
	}
}

// TestRetryNotForwardedStopsAtTheFirstOtherAnswer: a resend that is answered
// any other way is not resent again, even with attempts left.
func TestRetryNotForwardedStopsAtTheFirstOtherAnswer(t *testing.T) {
	stubReadRetry(t, noJitter)
	unknown := &ProblemError{Status: http.StatusBadGateway, Code: "outcome_unknown", Err: ErrServerFault}
	send, calls := answers(notForwarded(0), unknown, notForwarded(0))
	if err := RetryNotForwarded(ctx(t), send); err != unknown || *calls != 2 {
		t.Errorf("err=%v sends=%d, want the outcome_unknown after 2 sends", err, *calls)
	}
}

func TestRetryNotForwardedReturnsTheRefusalWhenTheCallerGivesUp(t *testing.T) {
	stubReadRetry(t, noJitter)
	c, cancel := context.WithCancel(context.Background())
	cancel()
	refusal := notForwarded(time.Second)
	send, calls := answers(refusal)
	if err := RetryNotForwarded(c, send); err != refusal || *calls != 1 {
		t.Errorf("err=%v sends=%d, want the refusal itself, not the context error", err, *calls)
	}
}

// gatewayNotForwarded is the body the hosted gateway sends with its refusal of
// a request it never sent on (gascity/beads-team-server#563,
// v0gw.NotForwarded, member for member), and gatewayUnavailable its other 503.
const (
	gatewayNotForwarded = `{"status":503,"title":"Service Unavailable","code":"unavailable",` +
		`"detail":"the gateway's request slots for this project are in use, so this request was not sent and nothing was performed; retry after the indicated delay",` +
		`"reason":"not_forwarded","request_id":"v0gw_7f512e676fb34d913ada6914"}`
	gatewayUnavailable = `{"status":503,"title":"Service Unavailable","code":"unavailable",` +
		`"detail":"the project's beads service is unavailable; retry after the indicated delay","request_id":"v0gw_test"}`
	gatewayOutcomeUnknown = `{"status":502,"title":"Bad Gateway","code":"outcome_unknown",` +
		`"detail":"the write may have been applied; check before retrying","request_id":"v0gw_test"}`
)

// refuseFirst answers the first n requests with status, body and a 2s
// Retry-After, then 200 {}.
func refuseFirst(n, status int, body string) http.HandlerFunc {
	var mu sync.Mutex
	refused := 0
	return func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		refuse := refused < n
		if refuse {
			refused++
		}
		mu.Unlock()
		if refuse {
			w.Header().Set("Retry-After", "2")
			problemJSON(w, status, body)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}
}

func createRequest() Request {
	return Request{Op: OpCreateIssue, Method: http.MethodPost, Path: PathIssues, Query: url.Values{"q": {"1"}}, Body: map[string]string{"title": "t", "actor": "a"}}
}

// TestDoResendsAWriteTheGatewayDidNotForward: the same bytes go out again,
// after the gateway's Retry-After, and the resend's answer is the write's.
func TestDoResendsAWriteTheGatewayDidNotForward(t *testing.T) {
	slept := stubReadRetry(t, noJitter)
	// A pinned project and a bearer, so the identity and auth headers are real.
	c, rec := newTestClient(t, Options{ExpectProjectID: "proj-1"}, &staticToken{tokens: []string{"tok-1"}}, refuseFirst(2, http.StatusServiceUnavailable, gatewayNotForwarded))
	if err := c.Do(ctx(t), createRequest(), nil); err != nil {
		t.Fatalf("Do = %v, want the third send's success", err)
	}
	if rec.count() != 3 {
		t.Fatalf("sent %d times, want 3", rec.count())
	}
	first := rec.at(t, 0)
	for i := 1; i < 3; i++ {
		got := rec.at(t, i)
		if got.method != first.method || got.rawPath != first.rawPath || got.rawQuery != first.rawQuery || !bytes.Equal(got.body, first.body) {
			t.Errorf("send %d was %s %s?%s %q, want the first send's %s %s?%s %q", i, got.method, got.rawPath, got.rawQuery, got.body, first.method, first.rawPath, first.rawQuery, first.body)
		}
		for _, h := range []string{"Content-Type", "Accept", "Authorization", ProjectIDHeader, WireRevisionHeader} {
			if got.header.Get(h) == "" || got.header.Get(h) != first.header.Get(h) {
				t.Errorf("send %d's %s is %q, want the first send's %q", i, h, got.header.Get(h), first.header.Get(h))
			}
		}
	}
	if want := []time.Duration{2 * time.Second, 2 * time.Second}; len(*slept) != 2 || (*slept)[0] != want[0] || (*slept)[1] != want[1] {
		t.Errorf("slept %v, want %v", *slept, want)
	}
}

// TestDoSendsAWriteOnceOnAnyOtherRefusal: the gateway's 503 without the
// marker, its 502 outcome_unknown, bd serve's busy and a 429 each make no
// claim that the write was not delivered.
func TestDoSendsAWriteOnceOnAnyOtherRefusal(t *testing.T) {
	stubReadRetry(t, noJitter)
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"the gateway's 503 without not_forwarded": {http.StatusServiceUnavailable, gatewayUnavailable},
		"the gateway's 502 outcome_unknown":       {http.StatusBadGateway, gatewayOutcomeUnknown},
		"bd serve's 503 busy":                     {http.StatusServiceUnavailable, `{"status":503,"code":"busy","title":"Service Unavailable"}`},
		"a 429":                                   {http.StatusTooManyRequests, `{"status":429,"code":"RATE_LIMITED","title":"Too Many Requests"}`},
	} {
		c, rec := newTestClient(t, Options{}, nil, refuseFirst(1, tc.status, tc.body))
		err := c.Do(ctx(t), createRequest(), nil)
		var prob *ProblemError
		if !errors.As(err, &prob) || prob.Status != tc.status {
			t.Errorf("%s: Do = %v, want the %d unretried", name, err, tc.status)
		}
		if rec.count() != 1 {
			t.Errorf("%s: sent %d times, want 1", name, rec.count())
		}
	}
}

// TestDoSendsAReadOnceOnNotForwarded: a read's retry is its caller's
// (RetryRead in the store's dispatch and the handshake), so Do does not loop
// on it too.
func TestDoSendsAReadOnceOnNotForwarded(t *testing.T) {
	stubReadRetry(t, noJitter)
	c, rec := newTestClient(t, Options{}, nil, refuseFirst(1, http.StatusServiceUnavailable, gatewayNotForwarded))
	read := Request{Op: OpListReadyWork, Method: http.MethodGet, Path: PathReady}
	err := c.Do(ctx(t), read, nil)
	var prob *ProblemError
	if !errors.As(err, &prob) || !prob.NotForwarded() {
		t.Fatalf("Do = %v, want the refusal for the caller's own retry", err)
	}
	if rec.count() != 1 {
		t.Errorf("sent %d times, want 1", rec.count())
	}
}

// TestCloseIssueResendsWhenTheGatewayDidNotForward: an operation method's
// write reaches the same resend through its preflight-then-Do dispatch.
func TestCloseIssueResendsWhenTheGatewayDidNotForward(t *testing.T) {
	stubReadRetry(t, noJitter)
	closes := 0
	c, _ := newTestClient(t, Options{}, nil, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == PathContext:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(contextBodyWithWireRevision("v0", "", ClientWireRevision, 0, "issues.close")))
		case strings.HasSuffix(r.URL.Path, MethodClose):
			closes++
			if closes == 1 {
				w.Header().Set("Retry-After", "2")
				problemJSON(w, http.StatusServiceUnavailable, gatewayNotForwarded)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"revision":"99"}`))
		default:
			problemJSON(w, http.StatusNotFound, `{"status":404,"code":"not_found"}`)
		}
	})
	resp, err := c.CloseIssue(ctx(t), "be-1", apigen.CloseIssueRequest{Actor: "agent-1"})
	if err != nil {
		t.Fatalf("CloseIssue = %v, want the resent close's answer", err)
	}
	if resp.Revision != "99" || closes != 2 {
		t.Errorf("revision %q after %d closes, want \"99\" after 2", resp.Revision, closes)
	}
}

// TestBDPDoesNotResendAWriteOnNotForwarded: over BDP nothing is resent. A BDP
// answer's status is the problem body's, lifted from a failure outcome of a
// call the service ran as well as from a bare problem, so the marker proves
// nothing there; and a resend would carry a second idempotency key.
func TestBDPDoesNotResendAWriteOnNotForwarded(t *testing.T) {
	stubReadRetry(t, noJitter)
	refusal := `{"status":503,"title":"Service Unavailable","code":"unavailable","reason":"not_forwarded"}`
	for name, answer := range map[string]struct {
		status int
		body   string
	}{
		"a bare problem":    {http.StatusServiceUnavailable, refusal},
		"a failure outcome": {http.StatusOK, `{"outcome":{"kind":"failure","error":` + refusal + `},"cause":"c","callId":"i"}`},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeBDP{}
			c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, f.handler(t, func(string, CallRequest) (int, string) {
				return answer.status, answer.body
			}))
			err := c.Do(ctx(t), Request{Op: OpCreateIssue, Method: http.MethodPost, Path: PathIssues, Body: apigen.CreateIssueRequest{Title: "t"}}, nil)
			if err == nil {
				t.Fatal("Do succeeded against a service that only refuses")
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.calls) != 1 {
				t.Errorf("the service got %d calls, want 1 (err %v)", len(f.calls), err)
			}
		})
	}
}
