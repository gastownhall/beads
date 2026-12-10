package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestBDPUpdateLowering: update's modifiers lower to one root-addressed JSON
// Patch (bdp-cli.md §6): expectations first as tests, then /body, then
// /metadata; --patch-* paths rebased; the exclusivity rules refused.
func TestBDPUpdateLowering(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    bdpWriteFlags
		want string
		err  string
	}{
		{name: "keys", f: bdpWriteFlags{
			props: bdpTree{set: []string{"title=Hi", "n=2"}, unset: []string{"draft"}, expect: []string{"status=open"}},
			meta:  bdpTree{merge: `{"b":1,"a/x":true}`},
		}, want: `[{"op":"test","path":"/body/status","value":"open"},` +
			`{"op":"add","path":"/body/title","value":"Hi"},{"op":"add","path":"/body/n","value":2},{"op":"remove","path":"/body/draft"},` +
			`{"op":"add","path":"/metadata/b","value":1},{"op":"add","path":"/metadata/a~1x","value":true}]`},
		{name: "replace", f: bdpWriteFlags{props: bdpTree{replace: `{"t":"x"}`}},
			want: `[{"op":"replace","path":"/body","value":{"t":"x"}}]`},
		{name: "rebased patch", f: bdpWriteFlags{meta: bdpTree{patch: `[{"op":"move","from":"/a","path":"/b"}]`}},
			want: `[{"op":"move","path":"/metadata/b","from":"/metadata/a"}]`},
		{name: "raw patch", f: bdpWriteFlags{rawPatch: `[{"op":"replace","path":"/type","value":"t2"}]`, props: bdpTree{expect: []string{"s=1"}}},
			want: `[{"op":"test","path":"/body/s","value":1},{"op":"replace","path":"/type","value":"t2"}]`},
		{name: "key twice", f: bdpWriteFlags{props: bdpTree{set: []string{"a=1"}, unset: []string{"a"}}}, err: "touched by both"},
		{name: "whole and key", f: bdpWriteFlags{props: bdpTree{replace: `{}`, set: []string{"a=1"}}}, err: "exclusive"},
		{name: "raw and modifier", f: bdpWriteFlags{rawPatch: `[]`, props: bdpTree{set: []string{"a=1"}}}, err: "exclusive"},
		{name: "nothing", f: bdpWriteFlags{props: bdpTree{expect: []string{"a=1"}}}, err: "nothing to change"},
		{name: "bad kv", f: bdpWriteFlags{props: bdpTree{set: []string{"novalue"}}}, err: "want K=V"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.f.patchOps()
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err %v, want one containing %q", err, tc.err)
				}
				return
			}
			if err != nil || string(got) != tc.want {
				t.Errorf("patch %s (%v)\nwant  %s", got, err, tc.want)
			}
		})
	}
}

// TestBDPWriteBody: create's and put's WriteBody is the type, the authority
// as a bare ref, and the body and metadata the initializers build.
func TestBDPWriteBody(t *testing.T) {
	f := bdpWriteFlags{typ: "note", authority: "pkg/notes",
		props: bdpTree{merge: `{"title":"A"}`, set: []string{"n=3"}}, meta: bdpTree{set: []string{"o=x"}}}
	wb, err := f.writeBody()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(wb)
	if want := `{"authority":{"id":"pkg/notes"},"body":{"n":3,"title":"A"},"metadata":{"o":"x"},"type":"note"}`; string(b) != want {
		t.Errorf("body %s\nwant %s", b, want)
	}
	for _, bad := range []bdpWriteFlags{
		{},
		{typ: "t", authority: `{"id":"x"}`},
		{typ: "t", props: bdpTree{merge: `{"a":1}`, set: []string{"a=2"}}},
	} {
		if _, err := bad.writeBody(); err == nil {
			t.Errorf("%+v: no error", bad)
		}
	}
}

// TestBDPWritesAgainstAService runs create, put, update and delete against a
// stand-in service and checks each request's method, route, guards and body,
// and that a refusal exits 4 and delete without --force sends nothing.
func TestBDPWritesAgainstAService(t *testing.T) {
	type seen struct{ method, uri, ctype, ifMatch, ifNone, idem, body string }
	var got []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, seen{r.Method, r.URL.RequestURI(), r.Header.Get("Content-Type"), r.Header.Get("If-Match"),
			r.Header.Get("If-None-Match"), r.Header.Get("Idempotency-Key"), string(b)})
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "taken") {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"code":"identity-taken","status":409}`)
			return
		}
		if r.Method == http.MethodDelete {
			_, _ = io.WriteString(w, `{"rev":"r9","cascaded":[],"dryRun":false}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"n/a","rev":"r1"}`)
	}))
	t.Cleanup(srv.Close)

	run := func(t *testing.T, cmdName string, f *bdpWriteFlags, set bdpWriteFlags, args ...string) (string, int) {
		t.Helper()
		got = nil
		*f = set
		bdpScopeFlag = srv.URL
		bdpSetOutputModeForTest(t, "raw")
		t.Cleanup(func() { *f = bdpWriteFlags{}; bdpScopeFlag = "" })
		cmd := map[string]func([]string) error{
			"create": func(a []string) error { return bdpCreateCmd.RunE(bdpCreateCmd, a) },
			"put":    func(a []string) error { return bdpPutCmd.RunE(bdpPutCmd, a) },
			"update": func(a []string) error { return bdpUpdateCmd.RunE(bdpUpdateCmd, a) },
			"delete": func(a []string) error { return bdpDeleteCmd.RunE(bdpDeleteCmd, a) },
		}[cmdName]
		var runErr error
		out := captureStdout(t, func() error { runErr = cmd(args); return nil })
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
	writes := func() []seen {
		var w []seen
		for _, s := range got {
			if s.method != http.MethodGet {
				w = append(w, s)
			}
		}
		return w
	}

	t.Run("create", func(t *testing.T) {
		out, code := run(t, "create", &bdpCreateFlags, bdpWriteFlags{typ: "note", id: "n/a", idemKey: "k1", props: bdpTree{set: []string{"title=Hi"}}})
		w := writes()
		if code != 0 || strings.TrimSpace(out) != `{"id":"n/a","rev":"r1"}` || len(w) != 1 {
			t.Fatalf("exit %d out %s writes %+v", code, out, w)
		}
		if w[0].method != "POST" || w[0].uri != "/-/create" || w[0].idem != "k1" ||
			w[0].body != `{"body":{"title":"Hi"},"requestedId":{"kind":"exact","value":"n/a"},"type":"note"}` {
			t.Errorf("sent %+v", w[0])
		}
	})

	t.Run("put guards", func(t *testing.T) {
		_, code := run(t, "put", &bdpPutFlags, bdpWriteFlags{typ: "note", ifRevision: "r3", precondition: `[{"kind":"has","field":["title"]}]`, props: bdpTree{set: []string{"a=1"}}}, "n/a")
		w := writes()
		if code != 0 || len(w) != 1 || w[0].method != "PUT" || w[0].ifMatch != `"r3"` || !strings.HasPrefix(w[0].uri, "/n/a?precondition=") {
			t.Errorf("exit %d sent %+v", code, w)
		}
		_, code = run(t, "put", &bdpPutFlags, bdpWriteFlags{typ: "note", ifAbsent: true}, "taken/x")
		if w := writes(); code != bdpExitClientError || len(w) != 1 || w[0].ifNone != "*" {
			t.Errorf("if-absent on a taken id: exit %d sent %+v", code, w)
		}
	})

	t.Run("update", func(t *testing.T) {
		_, code := run(t, "update", &bdpUpdateFlags, bdpWriteFlags{props: bdpTree{set: []string{"a=1"}}}, "n/a")
		w := writes()
		if code != 0 || len(w) != 1 || w[0].method != "PATCH" || w[0].ctype != "application/json-patch+json" ||
			w[0].body != `[{"op":"add","path":"/body/a","value":1}]` {
			t.Errorf("exit %d sent %+v", code, w)
		}
	})

	t.Run("delete", func(t *testing.T) {
		if _, code := run(t, "delete", &bdpDeleteFlags, bdpWriteFlags{}, "n/a"); code != bdpExitLocal || len(writes()) != 0 {
			t.Errorf("delete without --force: exit %d, sent %+v", code, writes())
		}
		out, code := run(t, "delete", &bdpDeleteFlags, bdpWriteFlags{dryRun: true, cascade: true}, "n/a")
		w := writes()
		if code != 0 || len(w) != 1 || w[0].method != "DELETE" || w[0].uri != "/n/a?cascade=true&dryRun=true" || !strings.Contains(out, `"rev":"r9"`) {
			t.Errorf("exit %d out %s sent %+v", code, out, w)
		}
	})
}

// TestBDPPrintValue: text shows a list of non-resources as a table of their
// scalar members, an object as a property view, a scalar on one line.
func TestBDPPrintValue(t *testing.T) {
	var buf bytes.Buffer
	if err := bdpPrintValue(&buf, json.RawMessage(`[{"memberName":"reflect","safe":true,"authority":{"id":"x"}},{"memberName":"getIssue","async":"no"}]`)); err != nil {
		t.Fatal(err)
	}
	want := "MEMBERNAME  SAFE  ASYNC\n" +
		"reflect     true  -\n" +
		"getIssue    -     no\n" +
		"\n(2 shown)\n"
	if buf.String() != want {
		t.Errorf("list:\n%s\nwant:\n%s", buf.String(), want)
	}
	buf.Reset()
	_ = bdpPrintValue(&buf, json.RawMessage(`81490`))
	if buf.String() != "81490\n" {
		t.Errorf("scalar = %q", buf.String())
	}
	buf.Reset()
	_ = bdpPrintValue(&buf, json.RawMessage(`{"a":1}`))
	if buf.String() != "a:  1\n" {
		t.Errorf("object = %q", buf.String())
	}
}

// TestPrintPullEvent: raw is the event as one compact line, json pretty, and
// text one tab-separated line of ordinal, time, kind and subject.
func TestPrintPullEvent(t *testing.T) {
	ev := []byte(`{"at":"2026-12-08T18:27:05Z", "kind":"created","ordinal":1,"subject":{"id":"xx-1","rev":"1"}}`)
	for mode, want := range map[string]string{
		"raw":  `{"at":"2026-12-08T18:27:05Z","kind":"created","ordinal":1,"subject":{"id":"xx-1","rev":"1"}}` + "\n",
		"":     `{"at":"2026-12-08T18:27:05Z","kind":"created","ordinal":1,"subject":{"id":"xx-1","rev":"1"}}` + "\n",
		"text": "1\t2026-12-08T18:27:05Z\tcreated\txx-1@1\n",
	} {
		var buf bytes.Buffer
		if err := printPullEvent(&buf, mode, ev); err != nil || buf.String() != want {
			t.Errorf("%q: %q (%v), want %q", mode, buf.String(), err, want)
		}
	}
	var buf bytes.Buffer
	_ = printPullEvent(&buf, "json", ev)
	if !strings.HasPrefix(buf.String(), "{\n  \"at\"") {
		t.Errorf("json = %q", buf.String())
	}
	buf.Reset()
	_ = printPullEvent(&buf, "text", []byte(`{"other":1}`))
	if buf.String() != "{\"other\":1}\n" {
		t.Errorf("text of an event with no known members = %q", buf.String())
	}
}

// TestPrintCallAnswerText: text shows a success's value by its shape, and a
// fault's problem as a property view.
func TestPrintCallAnswerText(t *testing.T) {
	out := captureStdout(t, func() error {
		return printCallAnswer("text", json.RawMessage(`{"kind":"success","value":{"id":"xx-1","title":"T"}}`))
	})
	if out != "id:     xx-1\ntitle:  T\n" {
		t.Errorf("success = %q", out)
	}
	out = captureStdout(t, func() error {
		return printCallAnswer("text", json.RawMessage(`{"kind":"fault","problem":{"code":"resource-not-found","status":404}}`))
	})
	if out != "code:    resource-not-found\nstatus:  404\n" {
		t.Errorf("fault = %q", out)
	}
	out = captureStdout(t, func() error {
		return printCallAnswer("raw", json.RawMessage("{\n \"kind\": \"success\", \"value\": 1}"))
	})
	if out != "{\"kind\":\"success\",\"value\":1}\n" {
		t.Errorf("raw = %q", out)
	}
}
