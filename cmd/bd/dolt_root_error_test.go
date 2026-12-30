package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
)

// TestRenderTypedOpenErrorDoltRoot: the store-open paths share
// renderTypedOpenError, which must render a wrapped *DoltRootError (GH#8819)
// as the refusal that names the root, in text and JSON, and escape a path
// that carries terminal control characters.
func TestRenderTypedOpenErrorDoltRoot(t *testing.T) {
	const home = "/nonexistent/home"
	rootErr := &embeddeddolt.DoltRootError{
		Source: embeddeddolt.DoltRootSourceHome,
		Path:   home,
		Cause:  errors.New("stat /nonexistent/home: no such file or directory"),
	}
	wrapped := fmt.Errorf("embeddeddolt: init schema: embeddeddolt: open db: %w", rootErr)

	t.Run("text", func(t *testing.T) {
		pinJSONOutput(t, false)
		var handled bool
		stdout, stderr := captureDriftStdio(t, func() { handled = renderTypedOpenError(wrapped) })
		if !handled {
			t.Fatal("renderTypedOpenError did not handle a wrapped DoltRootError")
		}
		if stdout != "" {
			t.Errorf("text refusal wrote to stdout: %q", stdout)
		}
		for _, want := range []string{"HOME=" + home, "DOLT_ROOT_PATH", "the store is unchanged"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("text refusal lacks %q:\n%s", want, stderr)
			}
		}
		for _, unwanted := range []string{"database not found", "bd init", "failed to open database"} {
			if strings.Contains(stderr, unwanted) {
				t.Errorf("text refusal carries %q:\n%s", unwanted, stderr)
			}
		}
	})

	for _, mode := range envelopeModes {
		t.Run("json "+mode.name, func(t *testing.T) {
			pinJSONOutput(t, true)
			t.Setenv("BD_JSON_ENVELOPE", mode.env)
			var handled bool
			stdout, stderr := captureDriftStdio(t, func() { handled = renderTypedOpenError(wrapped) })
			if !handled {
				t.Fatal("renderTypedOpenError did not handle a wrapped DoltRootError")
			}
			if stdout != "" {
				t.Errorf("JSON refusal wrote to stdout: %q", stdout)
			}
			var doc map[string]any
			if err := json.Unmarshal([]byte(stderr), &doc); err != nil {
				t.Fatalf("stderr is not one JSON document: %v\n%s", err, stderr)
			}
			obj := doc
			if mode.envelope {
				inner, ok := doc["data"].(map[string]any)
				if !ok {
					t.Fatalf("envelope mode: no data object:\n%s", stderr)
				}
				obj = inner
			}
			if got, _ := obj["error"].(string); got != rootErr.Error() {
				t.Errorf("error = %q, want %q", got, rootErr.Error())
			}
			if got, _ := obj["hint"].(string); got != rootErr.Hint() || !strings.Contains(got, "DOLT_ROOT_PATH") {
				t.Errorf("hint = %q, want %q naming DOLT_ROOT_PATH", got, rootErr.Hint())
			}
			if got, _ := obj["dolt_root_source"].(string); got != "HOME" {
				t.Errorf("dolt_root_source = %q, want HOME", got)
			}
			if got, _ := obj["dolt_root"].(string); got != home {
				t.Errorf("dolt_root = %q, want %q", got, home)
			}
		})
	}

	t.Run("caller exits 1 after one refusal", func(t *testing.T) {
		pinJSONOutput(t, false)
		var err error
		_, stderr := captureDriftStdio(t, func() { err = refuseUnverifiablePreviewOpen(wrapped) })
		assertExit1(t, err)
		if strings.Contains(stderr, "could not verify workspace identity") {
			t.Errorf("preview refusal still carries the identity-check wrapper:\n%s", stderr)
		}
	})

	t.Run("control characters in the path are escaped", func(t *testing.T) {
		pinJSONOutput(t, false)
		hostile := &embeddeddolt.DoltRootError{
			Source: embeddeddolt.DoltRootSourceDoltRootPath,
			Path:   "/tmp/x\x1b[2J\ny",
			Cause:  errors.New("stat /tmp/x\x1b[2J\ny: not a directory"),
		}
		_, stderr := captureDriftStdio(t, func() { renderTypedOpenError(hostile) })
		if strings.ContainsRune(stderr, '\x1b') {
			t.Errorf("refusal printed a raw escape character: %q", stderr)
		}
		if n := strings.Count(strings.TrimRight(stderr, "\n"), "\n"); n != 0 {
			t.Errorf("refusal split over %d extra lines by the path: %q", n, stderr)
		}
	})

	t.Run("account home source", func(t *testing.T) {
		pinJSONOutput(t, true)
		t.Setenv("BD_JSON_ENVELOPE", "")
		acct := &embeddeddolt.DoltRootError{Source: embeddeddolt.DoltRootSourceAccount, Path: "/home/svc", Cause: errors.New("boom")}
		_, stderr := captureDriftStdio(t, func() { renderTypedOpenError(acct) })
		var doc map[string]any
		if err := json.Unmarshal([]byte(stderr), &doc); err != nil {
			t.Fatalf("stderr is not one JSON document: %v\n%s", err, stderr)
		}
		if got, _ := doc["dolt_root_source"].(string); got != "account_home" {
			t.Errorf("dolt_root_source = %q, want account_home", got)
		}
	})
}
