//go:build cgo

package main

// On an http workspace (`bd connect`) bd defer, bd undefer, bd note, bd
// priority and bd edit write through the server's updateIssue, the operation
// bd update already uses there (#8919). They used to call the store's
// UpdateIssue, which the http backend does not serve: each printed
// `operation "UpdateIssue" not supported by the http backend`, wrote nothing,
// and defer and undefer still exited 0.
//
// These cases run the real bd binary against an in-process bd serve over an
// embedded store (holderGuardServe), through the gateway double that records
// every write it forwards, so a case can tell a write the server received from
// one the CLI never sent.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

// httpDeferRow is the part of `bd show --json` these cases read.
type httpDeferRow struct {
	Status     string `json:"status"`
	DeferUntil string `json:"defer_until"`
	Notes      string `json:"notes"`
}

func httpDeferShow(t *testing.T, c *holderGuardClient, bd, id string) httpDeferRow {
	t.Helper()
	out := c.mustRun(t, bd, "show", id, "--json")
	var rows []httpDeferRow
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("parse show %s: %v\n%s", id, err, out)
	}
	return rows[0]
}

// failingUpdateUpstream sits between the gateway double and bd serve and
// answers every updateIssue of failID with a 500 while failID is set, the way a
// server fault would, so one id of a batch fails on the server and the others
// do not.
func failingUpdateUpstream(t *testing.T, upstream *url.URL, failID *atomic.Value) *url.URL {
	t.Helper()
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	director := proxy.Director
	proxy.Director = func(r *http.Request) {
		director(r)
		r.Host = upstream.Host
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := failID.Load().(string)
		if id != "" && r.Method == http.MethodPatch && r.URL.Path == "/v0/beads/issues/"+id {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"status":500,"title":"Internal Server Error","code":"internal","detail":"internal error","request_id":"req-defer-test"}`)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse the failing upstream's address: %v", err)
	}
	return u
}

func TestHTTPWorkspaceDeferUndeferAndNoteWriteThroughTheServer(t *testing.T) {
	bd := buildEmbeddedBD(t)
	var failID atomic.Value
	failID.Store("")
	served, st := holderGuardServeStore(t)
	upstream := failingUpdateUpstream(t, served, &failID)
	c := newHolderGuardClient(t, bd, upstream, "alice", "sp_alice-0001", "local-alice")

	notSupported := `not supported by the http backend`

	t.Run("defer sets the status and the date and appends the reason", func(t *testing.T) {
		id := c.create(t, bd, "defer over connect")
		c.mustRun(t, bd, "update", id, "--append-notes", "first note", "--json")
		mark := c.gateway.mark()
		stdout, stderr, err := c.run(t, bd, "defer", id, "--until", "2099-02-01", "--reason", "waiting on the API", "--json")
		if err != nil || strings.Contains(stderr, notSupported) {
			t.Fatalf("bd defer: exit %d, stderr:\n%s", holderGuardExitCode(err), stderr)
		}
		var printed []httpDeferRow
		if jerr := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &printed); jerr != nil || len(printed) != 1 || printed[0].Status != "deferred" {
			t.Errorf("bd defer --json printed %q (%v), want the one deferred issue", stdout, jerr)
		}
		if !c.gateway.sawWrite(mark, "/v0/beads/issues/"+id) {
			t.Errorf("the server received no write for %s", id)
		}
		row := httpDeferShow(t, c, bd, id)
		if row.Status != "deferred" || !strings.HasPrefix(row.DeferUntil, "2099-02-01") {
			t.Errorf("after bd defer: status %q, defer_until %q; want deferred, 2099-02-01", row.Status, row.DeferUntil)
		}
		if want := "first note\nwaiting on the API"; row.Notes != want {
			t.Errorf("after bd defer --reason: notes %q, want %q", row.Notes, want)
		}
	})

	t.Run("undefer opens a deferred issue and clears its date", func(t *testing.T) {
		id := c.create(t, bd, "undefer over connect")
		c.mustRun(t, bd, "update", id, "--defer", "2099-02-01", "--json")
		if row := httpDeferShow(t, c, bd, id); row.Status != "deferred" {
			t.Fatalf("setup: status %q, want deferred", row.Status)
		}
		stdout, stderr, err := c.run(t, bd, "undefer", id)
		if err != nil || strings.Contains(stderr, notSupported) {
			t.Fatalf("bd undefer: exit %d, stdout:\n%s\nstderr:\n%s", holderGuardExitCode(err), stdout, stderr)
		}
		if !strings.Contains(stdout, "Undeferred "+id+" (now open)") {
			t.Errorf("bd undefer printed %q", stdout)
		}
		if row := httpDeferShow(t, c, bd, id); row.Status != "open" || row.DeferUntil != "" {
			t.Errorf("after bd undefer: status %q, defer_until %q; want open and no date", row.Status, row.DeferUntil)
		}
	})

	t.Run("undefer of an issue that is not deferred exits 1 and sends no write", func(t *testing.T) {
		id := c.create(t, bd, "never deferred")
		mark := c.gateway.mark()
		_, stderr, err := c.run(t, bd, "undefer", id)
		if code := holderGuardExitCode(err); code != 1 {
			t.Errorf("bd undefer of an open issue: exit %d, want 1; stderr:\n%s", code, stderr)
		}
		if want := id + " is not deferred (status: open)"; !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want %q", stderr, want)
		}
		if c.gateway.sawWrite(mark, "/v0/beads/issues/") {
			t.Errorf("bd undefer sent a write for an issue that is not deferred")
		}
	})

	t.Run("note appends to the notes", func(t *testing.T) {
		id := c.create(t, bd, "note over connect")
		c.mustRun(t, bd, "note", id, "first", "--json")
		stdout, stderr, err := c.run(t, bd, "note", id, "second")
		if err != nil || strings.Contains(stderr, notSupported) {
			t.Fatalf("bd note: exit %d, stderr:\n%s", holderGuardExitCode(err), stderr)
		}
		if !strings.Contains(stdout, "Note added to "+id) {
			t.Errorf("bd note printed %q", stdout)
		}
		if row := httpDeferShow(t, c, bd, id); row.Notes != "first\nsecond" {
			t.Errorf("after two notes: notes %q, want %q", row.Notes, "first\nsecond")
		}
	})

	// Over bd connect a template is refused, in the CLI's words, by all five.
	// The server's update guards it for bd defer, bd undefer and bd edit, as it
	// does for bd update; bd note and bd priority refuse it before the write,
	// on every route. A local workspace's bd defer and bd undefer still write
	// one (the pending B8 ruling in template_guard_verbs_test.go), and so does
	// a direct bd edit.
	t.Run("a template is refused, in the CLI's words", func(t *testing.T) {
		tpl := &types.Issue{Title: "a template", IssueType: types.TypeTask, Status: types.StatusOpen, Priority: 2, IsTemplate: true}
		deferred := &types.Issue{Title: "a deferred template", IssueType: types.TypeTask, Status: types.StatusDeferred, Priority: 2, IsTemplate: true}
		for _, issue := range []*types.Issue{tpl, deferred} {
			if err := st.CreateIssue(context.Background(), issue, "seed"); err != nil {
				t.Fatalf("seed %q: %v", issue.Title, err)
			}
		}
		for _, args := range [][]string{{"defer", tpl.ID}, {"note", tpl.ID, "a note"}, {"priority", tpl.ID, "0"}, {"undefer", deferred.ID}} {
			_, stderr, err := c.run(t, bd, args...)
			if code := holderGuardExitCode(err); code != 1 {
				t.Errorf("bd %s of a template: exit %d, want 1; stderr:\n%s", args[0], code, stderr)
			}
			// The CLI's own sentence, as bd update prints it, not the wire's
			// template_read_only diagnostic.
			if !strings.Contains(stderr, "cannot modify template "+args[1]+": templates are read-only") || strings.Contains(stderr, "template_read_only") {
				t.Errorf("bd %s of a template: stderr %q, want the CLI's template refusal", args[0], stderr)
			}
		}
		// bd edit too: the editor runs, the write is refused, and the edit is
		// kept in a temp file.
		editor := filepath.Join(t.TempDir(), "editor.sh")
		if err := os.WriteFile(editor, []byte("#!/bin/sh\nprintf 'edited template' > \"$1\"\n"), 0o755); err != nil {
			t.Fatalf("write the editor: %v", err)
		}
		cmd := exec.Command(bd, "edit", tpl.ID, "--title")
		cmd.Dir = c.dir
		cmd.Env = append(append([]string{}, c.env...), "EDITOR="+editor)
		var editErr bytes.Buffer
		cmd.Stderr = &editErr
		err := cmd.Run()
		if code := holderGuardExitCode(err); code != 1 {
			t.Errorf("bd edit of a template: exit %d, want 1; stderr:\n%s", code, editErr.String())
		}
		if !strings.Contains(editErr.String(), "cannot modify template "+tpl.ID+": templates are read-only") || !strings.Contains(editErr.String(), "Your edits are preserved in:") {
			t.Errorf("bd edit of a template: stderr %q, want the CLI's template refusal and the preserved-edits path", editErr.String())
		}
		if row := httpDeferShow(t, c, bd, tpl.ID); row.Status != "open" || row.Notes != "" {
			t.Errorf("the template is %q with notes %q, want it open and untouched", row.Status, row.Notes)
		}
		var title []struct {
			Title string `json:"title"`
		}
		if out := c.mustRun(t, bd, "show", tpl.ID, "--json"); json.Unmarshal([]byte(strings.TrimSpace(out)), &title) != nil || len(title) != 1 || title[0].Title != "a template" {
			t.Errorf("the template's title is %q, want it unchanged", out)
		}
		if row := httpDeferShow(t, c, bd, deferred.ID); row.Status != "deferred" {
			t.Errorf("the deferred template is %q, want it still deferred", row.Status)
		}
	})

	t.Run("priority sets the priority", func(t *testing.T) {
		id := c.create(t, bd, "priority over connect")
		_, stderr, err := c.run(t, bd, "priority", id, "0")
		if err != nil || strings.Contains(stderr, notSupported) {
			t.Fatalf("bd priority: exit %d, stderr:\n%s", holderGuardExitCode(err), stderr)
		}
		out := c.mustRun(t, bd, "show", id, "--json")
		var rows []struct {
			Priority int `json:"priority"`
		}
		if jerr := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); jerr != nil || len(rows) != 1 || rows[0].Priority != 0 {
			t.Errorf("after bd priority 0: %q (%v), want priority 0", out, jerr)
		}
	})

	t.Run("edit replaces the field the editor changed, notes included", func(t *testing.T) {
		editor := filepath.Join(t.TempDir(), "editor.sh")
		if err := os.WriteFile(editor, []byte("#!/bin/sh\nprintf 'edited over connect' > \"$1\"\n"), 0o755); err != nil {
			t.Fatalf("write the editor: %v", err)
		}
		edit := func(t *testing.T, args ...string) (string, string, error) {
			t.Helper()
			cmd := exec.Command(bd, append([]string{"edit"}, args...)...)
			cmd.Dir = c.dir
			cmd.Env = append(append([]string{}, c.env...), "EDITOR="+editor)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			return stdout.String(), stderr.String(), err
		}
		id := c.create(t, bd, "edit over connect")
		c.mustRun(t, bd, "update", id, "--append-notes", "the notes before", "--json")
		// No flag edits the description, the default field.
		for _, args := range [][]string{{id, "--title"}, {id, "--notes"}, {id}} {
			stdout, stderr, err := edit(t, args...)
			if err != nil || strings.Contains(stderr, notSupported) {
				t.Fatalf("bd edit %v: exit %d, stdout:\n%s\nstderr:\n%s", args, holderGuardExitCode(err), stdout, stderr)
			}
		}
		out := c.mustRun(t, bd, "show", id, "--json")
		var rows []struct {
			Title       string `json:"title"`
			Notes       string `json:"notes"`
			Description string `json:"description"`
		}
		if jerr := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); jerr != nil || len(rows) != 1 {
			t.Fatalf("parse show %s: %v\n%s", id, jerr, out)
		}
		// The notes are replaced whole, as the local route replaces them: the
		// server's notes-overwrite fence does not refuse an editor's rewrite.
		const edited = "edited over connect"
		if rows[0].Title != edited || rows[0].Notes != edited || rows[0].Description != edited {
			t.Errorf("after bd edit: title %q, notes %q, description %q; want each %q", rows[0].Title, rows[0].Notes, rows[0].Description, edited)
		}
	})

	t.Run("defer with one id refused by the server exits 1 and defers the other", func(t *testing.T) {
		bad := c.create(t, bd, "defer refused by the server")
		good := c.create(t, bd, "defer beside a refused id")
		failID.Store(bad)
		t.Cleanup(func() { failID.Store("") })
		_, stderr, err := c.run(t, bd, "defer", bad, good)
		failID.Store("")
		if code := holderGuardExitCode(err); code != 1 {
			t.Errorf("bd defer with one id refused: exit %d, want 1; stderr:\n%s", code, stderr)
		}
		if !strings.Contains(stderr, "Error deferring "+bad+":") || !strings.Contains(stderr, "500 internal") {
			t.Errorf("stderr = %q, want the server's refusal of %s", stderr, bad)
		}
		if row := httpDeferShow(t, c, bd, bad); row.Status != "open" {
			t.Errorf("the refused id is %q, want open", row.Status)
		}
		if row := httpDeferShow(t, c, bd, good); row.Status != "deferred" {
			t.Errorf("the other id is %q, want deferred", row.Status)
		}
	})

	t.Run("undefer with one id refused by the server exits 1 and opens the other", func(t *testing.T) {
		bad := c.create(t, bd, "undefer refused by the server")
		good := c.create(t, bd, "undefer beside a refused id")
		c.mustRun(t, bd, "defer", bad, good)
		failID.Store(bad)
		t.Cleanup(func() { failID.Store("") })
		_, stderr, err := c.run(t, bd, "undefer", bad, good)
		failID.Store("")
		if code := holderGuardExitCode(err); code != 1 {
			t.Errorf("bd undefer with one id refused: exit %d, want 1; stderr:\n%s", code, stderr)
		}
		if !strings.Contains(stderr, "Error undeferring "+bad+":") {
			t.Errorf("stderr = %q, want the server's refusal of %s", stderr, bad)
		}
		if row := httpDeferShow(t, c, bd, bad); row.Status != "deferred" {
			t.Errorf("the refused id is %q, want deferred", row.Status)
		}
		if row := httpDeferShow(t, c, bd, good); row.Status != "open" {
			t.Errorf("the other id is %q, want open", row.Status)
		}
	})
}
