package jira

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDoRequest_RetryOn429(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if n <= 2 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"rate limited"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(Issue{ID: "1", Key: "PROJ-1"})
	}))
	defer srv.Close()

	c := newTestClient(srv.URL, "3")
	body, err := c.doRequest(context.Background(), "GET", srv.URL+"/rest/api/3/issue/PROJ-1", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if atomic.LoadInt32(&attempts) < 3 {
		t.Errorf("expected at least 3 attempts for 429 retry, got %d", atomic.LoadInt32(&attempts))
	}
	if !strings.Contains(string(body), "PROJ-1") {
		t.Errorf("unexpected body: %s", body)
	}
}

func TestDoRequest_RetryOn503(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"service unavailable"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(Issue{ID: "1", Key: "PROJ-1"})
	}))
	defer srv.Close()

	c := newTestClient(srv.URL, "3")
	body, err := c.doRequest(context.Background(), "GET", srv.URL+"/rest/api/3/issue/PROJ-1", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if atomic.LoadInt32(&attempts) < 2 {
		t.Errorf("expected at least 2 attempts for 503 retry, got %d", atomic.LoadInt32(&attempts))
	}
	if !strings.Contains(string(body), "PROJ-1") {
		t.Errorf("unexpected body: %s", body)
	}
}

func TestDoRequest_NoRetryOn400(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"bad request"}`))
	}))
	defer srv.Close()

	c := newTestClient(srv.URL, "3")
	_, err := c.doRequest(context.Background(), "GET", srv.URL+"/rest/api/3/issue/PROJ-1", nil)
	if err == nil {
		t.Fatal("expected error for 400")
	}
	if !strings.Contains(err.Error(), "400") {
		t.Errorf("error should mention 400: %v", err)
	}
	if !strings.Contains(err.Error(), "bad request") {
		t.Errorf("error should include response body: %v", err)
	}
	if atomic.LoadInt32(&attempts) != 1 {
		t.Errorf("expected exactly 1 attempt for 400, got %d", atomic.LoadInt32(&attempts))
	}
}

func TestDoRequest_MaxRetriesExceeded(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"rate limited"}`))
	}))
	defer srv.Close()

	c := newTestClient(srv.URL, "3")
	_, err := c.doRequest(context.Background(), "GET", srv.URL+"/rest/api/3/issue/PROJ-1", nil)
	if err == nil {
		t.Fatal("expected error after max retries")
	}
	if !strings.Contains(err.Error(), "max retries") {
		t.Errorf("error should mention max retries: %v", err)
	}
	expectedAttempts := int32(MaxRetries + 1)
	if atomic.LoadInt32(&attempts) != expectedAttempts {
		t.Errorf("expected %d attempts, got %d", expectedAttempts, atomic.LoadInt32(&attempts))
	}
}

// A 400 answer must surface as a typed *APIError that carries the parsed
// Jira error envelope, while Error() keeps exactly the text the untyped
// error returned before, so log readers and the retry tests are unaffected
// (gastownhall/beads#8700).
func TestDoRequestReturnsTypedAPIError(t *testing.T) {
	body := `{"errorMessages":["Operation not permitted"],"errors":{"priority":"The priority selected is invalid."}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	c := newTestClient(srv.URL, "3")
	_, err := c.doRequest(context.Background(), "GET", srv.URL+"/rest/api/3/issue/PROJ-1", nil)
	if err == nil {
		t.Fatal("expected error for 400")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("doRequest error is %T, want an *APIError errors.As can find: %v", err, err)
	}
	if apiErr.StatusCode != http.StatusBadRequest {
		t.Errorf("StatusCode = %d, want 400", apiErr.StatusCode)
	}
	if got := apiErr.FieldErrors["priority"]; got != "The priority selected is invalid." {
		t.Errorf("FieldErrors[priority] = %q, want Jira's field error", got)
	}
	if len(apiErr.ErrorMessages) != 1 || apiErr.ErrorMessages[0] != "Operation not permitted" {
		t.Errorf("ErrorMessages = %v, want the parsed errorMessages array", apiErr.ErrorMessages)
	}
	if want := "jira API returned 400: " + body; apiErr.Error() != want {
		t.Errorf("Error() = %q, want %q", apiErr.Error(), want)
	}
}

// A 400 whose body is not Jira's error envelope must still be a typed
// *APIError, with the envelope fields left empty rather than guessed.
func TestDoRequestTypedAPIErrorUnparsableBody(t *testing.T) {
	body := `<html>Bad Request</html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	c := newTestClient(srv.URL, "3")
	_, err := c.doRequest(context.Background(), "GET", srv.URL+"/rest/api/3/issue/PROJ-1", nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("doRequest error is %T, want an *APIError: %v", err, err)
	}
	if apiErr.StatusCode != http.StatusBadRequest {
		t.Errorf("StatusCode = %d, want 400", apiErr.StatusCode)
	}
	if len(apiErr.ErrorMessages) != 0 || len(apiErr.FieldErrors) != 0 {
		t.Errorf("envelope fields should stay empty on a non-JSON body, got %v / %v",
			apiErr.ErrorMessages, apiErr.FieldErrors)
	}
	if want := "jira API returned 400: " + body; apiErr.Error() != want {
		t.Errorf("Error() = %q, want %q", apiErr.Error(), want)
	}
}
