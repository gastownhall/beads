package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/types"
)

// TestDepListOverHTTPStopsAtTheFirstRefusal drives `bd dep list a b c --json`
// through the real http store and wire client against a server that refuses
// every request it is sent (a gateway rate-limiting or forbidding the caller).
// The command must send one request, fail, and print the {"error": …} object
// on stdout, not a dependency array that reads as a complete listing, for
// either --direction.
func TestDepListOverHTTPStopsAtTheFirstRefusal(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusForbidden} {
		for _, direction := range []string{"down", "up"} {
			t.Run(fmt.Sprintf("%d/%s", status, direction), func(t *testing.T) {
				var refused atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == wire.PathContext {
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(apigen.ContextResponse{
							ApiVersion:   "v0",
							BdVersion:    "1.4.0",
							Backend:      "dolt",
							Database:     "beads",
							ProjectId:    "proj-refusal",
							Capabilities: []string{"issues.list", "issues.get", wire.CapListIDs},
						})
						return
					}
					refused.Add(1)
					w.Header().Set("Content-Type", "application/problem+json; charset=utf-8")
					// A wait the client will not make: one refusal stays one request
					// whether or not the client retries a 429.
					w.Header().Set("Retry-After", "30")
					w.WriteHeader(status)
					_, _ = fmt.Fprintf(w, `{"status":%d,"code":"refused","title":"refused"}`, status)
				}))
				t.Cleanup(srv.Close)

				base, err := url.Parse(srv.URL)
				if err != nil {
					t.Fatal(err)
				}
				client, err := wire.New(base, nil, wire.Options{HTTPClient: srv.Client()})
				if err != nil {
					t.Fatal(err)
				}
				useDepListStoreForTest(t, httpclient.New(httpclient.Target{BaseURL: base}, client, nil), direction)

				stdout, stderr, runErr := runDepListForTest(t, "bd-1", "bd-2", "bd-3")

				if runErr == nil {
					t.Fatalf("dep list succeeded against a server refusing every request; stdout:\n%s\nstderr:\n%s", stdout, stderr)
				}
				var exit *exitError
				if !errors.As(runErr, &exit) || exit.Code != 1 {
					t.Errorf("err = %v, want exit 1", runErr)
				}
				if got := refused.Load(); got != 1 {
					t.Errorf("sent %d refused requests, want 1: the batch must stop at the first refusal", got)
				}
				var envelope map[string]any
				if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
					t.Fatalf("stdout %q is not a JSON object: %v", stdout, err)
				}
				if msg, _ := envelope["error"].(string); !strings.Contains(msg, fmt.Sprint(status)) {
					t.Errorf("stdout = %s, want an {\"error\": …} naming the %d", stdout, status)
				}
				var asArray []*types.Dependency
				if json.Unmarshal([]byte(stdout), &asArray) == nil {
					t.Errorf("stdout = %s parses as a dependency array; a refusal must not read as a listing", stdout)
				}
				if strings.Contains(stderr, "(skipped)") {
					t.Errorf("stderr = %q, want no argument skipped over a refusal", stderr)
				}
			})
		}
	}
}

// useDepListStoreForTest points the command's globals at s with --json and the
// given --direction, restoring them after the test.
func useDepListStoreForTest(t *testing.T, s *httpclient.Store, direction string) {
	t.Helper()
	oldStore, oldCtx, oldJSON := store, rootCtx, jsonOutput
	store, rootCtx, jsonOutput = s, context.Background(), true
	if err := depListCmd.Flags().Set("direction", direction); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		store, rootCtx, jsonOutput = oldStore, oldCtx, oldJSON
		_ = depListCmd.Flags().Set("direction", "down")
	})
}

// runDepListForTest runs the dep list command with args, capturing stdout and
// stderr.
func runDepListForTest(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	outR, outW, perr := os.Pipe()
	if perr != nil {
		t.Fatalf("pipe: %v", perr)
	}
	errR, errW, perr := os.Pipe()
	if perr != nil {
		t.Fatalf("pipe: %v", perr)
	}
	stdioMutex.Lock()
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outW, errW
	outC, errC := make(chan string, 1), make(chan string, 1)
	go func() { b, _ := io.ReadAll(outR); outC <- string(b) }()
	go func() { b, _ := io.ReadAll(errR); errC <- string(b) }()
	err = depListCmd.RunE(depListCmd, args)
	os.Stdout, os.Stderr = oldOut, oldErr
	stdioMutex.Unlock()
	_ = outW.Close()
	_ = errW.Close()
	return <-outC, <-errC, err
}

// TestDepListBatchRefusalClassifiesTheRequestNotTheArgument pins which
// failures end a batch: those about the request (every remaining argument would
// fail the same way) stop it; those about one argument are still skipped.
func TestDepListBatchRefusalClassifiesTheRequestNotTheArgument(t *testing.T) {
	problem := func(status int) error { return &wire.ProblemError{Op: "listIssues", Status: status} }
	stop := map[string]error{
		"401":                     problem(http.StatusUnauthorized),
		"403":                     problem(http.StatusForbidden),
		"407":                     problem(http.StatusProxyAuthRequired),
		"429":                     problem(http.StatusTooManyRequests),
		"500":                     problem(http.StatusInternalServerError),
		"503":                     problem(http.StatusServiceUnavailable),
		"unreachable":             &wire.ConnectError{Op: "listIssues", ServerURL: "http://127.0.0.1:1", Err: errors.New("connection refused")},
		"stalled":                 &wire.ConnectError{Op: "listIssues", ServerURL: "http://127.0.0.1:1", Err: context.DeadlineExceeded},
		"interrupted mid-request": &wire.ConnectError{Op: "listIssues", ServerURL: "http://127.0.0.1:1", Err: context.Canceled},
		"interrupted":             fmt.Errorf("resolving: %w", context.Canceled),
		"deadline":                context.DeadlineExceeded,
		"token command failed":    fmt.Errorf("lookup: %w", &wire.CredentialError{Err: errors.New("listIssues: authorizing the request to bd serve at http://127.0.0.1:1: credential command failed: exit status 1")}),
	}
	for name, err := range stop {
		if !depListBatchRefusal(err) {
			t.Errorf("%s: depListBatchRefusal = false, want the batch stopped", name)
		}
	}
	skip := map[string]error{
		"400":     problem(http.StatusBadRequest),
		"404":     problem(http.StatusNotFound),
		"422":     problem(http.StatusUnprocessableEntity),
		"untyped": errors.New("no issue matches"),
	}
	for name, err := range skip {
		if depListBatchRefusal(err) {
			t.Errorf("%s: depListBatchRefusal = true, want the argument skipped", name)
		}
	}
}
