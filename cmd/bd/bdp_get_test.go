package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/config"
)

// TestBDPPropertyView: text mode shows one resource as id and type, then
// its body's properties in their order, then the rest of the envelope, one
// aligned line each, with nulls left out.
func TestBDPPropertyView(t *testing.T) {
	var buf bytes.Buffer
	err := bdpPrint(&buf, "text", json.RawMessage(`{"id":{"id":"collections/a","rev":"r3"},"type":"article",
		"body":{"title":"Ask","tags":["x","y"],"gone":null,"count":2},"links":{"self":"/collections/a"}}`), false)
	if err != nil {
		t.Fatalf("bdpPrint: %v", err)
	}
	want := "id:     collections/a\n" +
		"type:   article\n" +
		"title:  Ask\n" +
		"tags:   [\"x\",\"y\"]\n" +
		"count:  2\n" +
		"rev:    r3\n" +
		"links:  {\"self\":\"/collections/a\"}\n"
	if buf.String() != want {
		t.Errorf("property view:\n%s\nwant:\n%s", buf.String(), want)
	}
}

// TestBDPOutputModePrecedence: --output-mode wins, then --json (raw), then
// the bdp.output-mode setting, then text; a bad value names its source.
func TestBDPOutputModePrecedence(t *testing.T) {
	initConfigForTest(t)
	mk := func(flag string) *cobra.Command {
		c := &cobra.Command{Use: "x"}
		c.Flags().StringVar(&bdpOutputModeFlag, "output-mode", "", "")
		if flag != "" {
			if err := c.Flags().Set("output-mode", flag); err != nil {
				t.Fatal(err)
			}
		}
		return c
	}
	t.Cleanup(func() { bdpOutputModeFlag, jsonOutput = "", false })

	for _, tc := range []struct {
		flag, setting string
		json          bool
		want          string
	}{
		{"", "", false, "text"},
		{"", "json", false, "json"},
		{"", "json", true, "raw"},
		{"text", "json", true, "text"},
		{"raw", "", false, "raw"},
		{"markdown", "", false, "markdown"},
		{"", "markdown", false, "markdown"},
	} {
		config.Set(bdpOutputModeKey, tc.setting)
		jsonOutput = tc.json
		got, err := bdpOutputMode(mk(tc.flag))
		if err != nil || got != tc.want {
			t.Errorf("flag %q setting %q json %v: %q, %v; want %q", tc.flag, tc.setting, tc.json, got, err, tc.want)
		}
	}

	jsonOutput = false
	config.Set(bdpOutputModeKey, "yaml")
	if _, err := bdpOutputMode(mk("")); err == nil || !strings.Contains(err.Error(), bdpOutputModeKey) {
		t.Errorf("bad setting: %v, want an error naming %s", err, bdpOutputModeKey)
	}
}

// TestBDPGetAgainstAService runs bd bdp get against a stand-in service: one
// GET of the path id (plus discovery and, for a selector, capabilities), a
// pinned ref sends revision and checks the answer, the selector rides as
// `select` when advertised and is applied by bd when not, and a refusal
// exits by bdp-cli.md §10.
func TestBDPGetAgainstAService(t *testing.T) {
	const rep = `{"id":{"id":"a/b","rev":"r2"},"type":"t","body":{"title":"x","status":"open"}}`
	serve := func(selector bool) (*httptest.Server, *[]string) {
		var seen []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen = append(seen, r.Method+" "+r.URL.RequestURI())
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/sys/capabilities":
				_, _ = io.WriteString(w, `{"id":{"id":"sys/capabilities"},"type":"capabilities","body":{"core":{"get":{"selector":`+map[bool]string{true: "true", false: "false"}[selector]+`}}}}`)
			case "/a/b":
				_, _ = io.WriteString(w, rep)
			default:
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"code":"resource-not-found","status":404}`)
			}
		}))
		t.Cleanup(srv.Close)
		return srv, &seen
	}
	run := func(t *testing.T, scope, id string, args ...string) (string, int) {
		t.Helper()
		bdpScopeFlag = scope
		bdpSetOutputModeForTest(t, "raw")
		bdpGetSelect, bdpGetInclude, bdpGetOmit, bdpGetExpand = "", nil, nil, nil
		t.Cleanup(func() {
			bdpScopeFlag = ""
			bdpGetSelect, bdpGetInclude, bdpGetOmit, bdpGetExpand = "", nil, nil, nil
		})
		for i := 0; i+1 < len(args); i += 2 {
			switch args[i] {
			case "--include":
				bdpGetInclude = append(bdpGetInclude, args[i+1])
			case "--expand":
				bdpGetExpand = append(bdpGetExpand, args[i+1])
			}
		}
		var runErr error
		out := captureStdout(t, func() error {
			runErr = bdpGetCmd.RunE(bdpGetCmd, []string{id})
			return nil
		})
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
	gets := func(seen []string) []string {
		var out []string
		for _, s := range seen {
			if strings.HasPrefix(s, "GET /a/") || strings.HasPrefix(s, "GET /missing") {
				out = append(out, s)
			}
		}
		return out
	}

	t.Run("plain", func(t *testing.T) {
		srv, seen := serve(true)
		out, code := run(t, srv.URL, "a/b")
		if code != 0 || strings.TrimSpace(out) != rep {
			t.Errorf("exit %d, out %s", code, out)
		}
		if g := gets(*seen); len(g) != 1 || g[0] != "GET /a/b" {
			t.Errorf("get requests = %v", g)
		}
		for _, s := range *seen {
			if s != "GET /" && s != "GET /a/b" {
				t.Errorf("sent %s, which is not get or discovery", s)
			}
		}
	})

	t.Run("pinned", func(t *testing.T) {
		srv, seen := serve(true)
		if _, code := run(t, srv.URL, "a/b@r2"); code != 0 {
			t.Fatalf("exit %d", code)
		}
		if g := gets(*seen); len(g) != 1 || !strings.Contains(g[0], "revision=r2") {
			t.Errorf("get requests = %v", g)
		}
		if _, code := run(t, srv.URL, "a/b@r1"); code != bdpExitLocal {
			t.Errorf("a pin the service did not answer: exit %d, want %d", code, bdpExitLocal)
		}
	})

	t.Run("service selector", func(t *testing.T) {
		srv, seen := serve(true)
		if _, code := run(t, srv.URL, "a/b", "--include", "/body/title"); code != 0 {
			t.Fatalf("exit %d", code)
		}
		if g := gets(*seen); len(g) != 1 || !strings.Contains(g[0], "select="+url.QueryEscape(`{"include":["/body/title"]}`)) {
			t.Errorf("get requests = %v, want the select parameter", g)
		}
	})

	t.Run("client selector", func(t *testing.T) {
		srv, seen := serve(false)
		out, code := run(t, srv.URL, "a/b", "--include", "/body/title")
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
		if g := gets(*seen); len(g) != 1 || strings.Contains(g[0], "select=") {
			t.Errorf("get requests = %v, want no selector", g)
		}
		if want := `{"body":{"title":"x"},"id":{"id":"a/b","rev":"r2"},"type":"t"}`; strings.TrimSpace(out) != want {
			t.Errorf("out %s, want %s", out, want)
		}
	})

	t.Run("expand needs the service", func(t *testing.T) {
		srv, seen := serve(false)
		if _, code := run(t, srv.URL, "a/b", "--expand", "owner"); code != bdpExitLocal {
			t.Errorf("exit %d, want %d", code, bdpExitLocal)
		}
		if g := gets(*seen); len(g) != 0 {
			t.Errorf("get was sent: %v", g)
		}
	})

	t.Run("not found", func(t *testing.T) {
		srv, _ := serve(true)
		out, code := run(t, srv.URL, "missing/x")
		if code != bdpExitClientError || !strings.Contains(out, "resource-not-found") {
			t.Errorf("exit %d, out %s", code, out)
		}
	})

	t.Run("bad ref", func(t *testing.T) {
		srv, seen := serve(true)
		if _, code := run(t, srv.URL, "a/b@"); code != bdpExitLocal {
			t.Errorf("exit %d, want %d", code, bdpExitLocal)
		}
		if len(*seen) != 0 {
			t.Errorf("sent %v for a bad ref", *seen)
		}
	})
}

// bdpSetOutputModeForTest sets --output-mode on bd bdp as the command line
// would, and puts it back unset when the test ends.
func bdpSetOutputModeForTest(t *testing.T, mode string) {
	t.Helper()
	f := bdpCmd.PersistentFlags().Lookup("output-mode")
	if err := f.Value.Set(mode); err != nil {
		t.Fatal(err)
	}
	f.Changed = true
	t.Cleanup(func() {
		_ = f.Value.Set("")
		f.Changed = false
	})
}
