package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestBDPRevisionsAgainstAService: bd bdp revisions reads GET
// /{id}/-/revisions and prints the page (a history table in text, the page
// itself in raw); ID@REV is refused before anything is sent, and an
// un-offered revisions exits 3 (bdp-cli.md §10).
func TestBDPRevisionsAgainstAService(t *testing.T) {
	const page = `{"items":[` +
		`{"id":{"id":"notes/hi","rev":"r1"},"type":"note","body":{"title":"Hello"},"provenance":{"committedAt":"2026-12-08T10:00:00Z"}},` +
		`{"id":{"id":"notes/hi","rev":"r2"},"type":"note","body":null,"retired":true,"provenance":{"committedAt":"2026-12-08T11:00:00Z"}}` +
		`],"cursor":"c2","head":false}`
	var uris []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uris = append(uris, r.Method+" "+r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/gone/") {
			w.WriteHeader(http.StatusMethodNotAllowed)
			_, _ = io.WriteString(w, `{"code":"capability-not-supported","status":405}`)
			return
		}
		_, _ = io.WriteString(w, page)
	}))
	t.Cleanup(srv.Close)

	run := func(t *testing.T, mode string, args ...string) (string, int) {
		t.Helper()
		uris = nil
		bdpScopeFlag = srv.URL
		bdpSetOutputModeForTest(t, mode)
		t.Cleanup(func() { bdpScopeFlag = ""; bdpRevisionsLimit = 0; bdpRevisionsCursor = "" })
		var runErr error
		out := captureStdout(t, func() error { runErr = bdpRevisionsCmd.RunE(bdpRevisionsCmd, args); return nil })
		code := 0
		if runErr != nil {
			c, ok := exitCodeFromError(runErr)
			if !ok {
				t.Fatalf("err %v is not an exit code", runErr)
			}
			code = c
		}
		return out, code
	}

	t.Run("raw", func(t *testing.T) {
		bdpRevisionsLimit, bdpRevisionsCursor = 2, "c1"
		out, code := run(t, "raw", "notes/hi")
		if code != 0 || strings.TrimSpace(out) != page {
			t.Errorf("exit %d, out %s; want the page as sent", code, out)
		}
		if len(uris) != 1 || uris[0] != "GET /notes/hi/-/revisions?after=c1&limit=2" {
			t.Errorf("sent %v", uris)
		}
	})
	t.Run("text", func(t *testing.T) {
		out, code := run(t, "text", "notes/hi")
		for _, want := range []string{"REV", "COMMITTED", "TITLE", "r1", "2026-12-08T10:00:00Z", "Hello", "notes/hi (retired)", "--cursor c2"} {
			if !strings.Contains(out, want) {
				t.Errorf("exit %d; text output lacks %q:\n%s", code, want, out)
			}
		}
	})
	t.Run("pinned ref refused", func(t *testing.T) {
		_, code := run(t, "raw", "notes/hi@r1")
		if code != bdpExitLocal || len(uris) != 0 {
			t.Errorf("exit %d, sent %v; want %d and nothing sent", code, uris, bdpExitLocal)
		}
	})
	t.Run("not offered", func(t *testing.T) {
		_, code := run(t, "raw", "gone/x")
		if code != bdpExitNotSupported {
			t.Errorf("exit %d, want %d", code, bdpExitNotSupported)
		}
	})
}

// TestBDPPrintResourceTableHistory: only the history form leads with REV and
// COMMITTED and marks a tombstone; the plain form is unchanged.
func TestBDPPrintResourceTableHistory(t *testing.T) {
	const page = `{"items":[{"id":{"id":"a","rev":"r1"},"type":"t","body":{"title":"x"}},{"id":{"id":"a","rev":"r2"},"type":"t","body":null,"retired":true}]}`
	var plain, history bytes.Buffer
	if err := bdpPrintResourceTable(&plain, []byte(page), false); err != nil {
		t.Fatal(err)
	}
	if err := bdpPrintResourceTable(&history, []byte(page), true); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain.String(), "REV") || strings.Contains(plain.String(), "(retired)") {
		t.Errorf("plain table grew history columns:\n%s", plain.String())
	}
	if !strings.HasPrefix(history.String(), "REV") || !strings.Contains(history.String(), "a (retired)") {
		t.Errorf("history table:\n%s", history.String())
	}
}
