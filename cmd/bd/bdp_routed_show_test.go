package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/bdproute"
)

// showAnswer is what a service that returns relationships answers a show's
// get with: the resource, and each direction's edges with their total.
const showAnswer = `{"id":{"id":"bd-1","rev":"r1"},"type":"issue/task","body":{"title":"Write rows","status":"open","priority":2},
	"outbound":{"total":4,"items":[
		{"type":"rel/dependency/blocks","id":{"id":"e1"},"far":{"id":"bd-2"},"rep":{"id":{"id":"bd-2"},"type":"issue/task","body":{"title":"Parse the file","status":"closed","priority":1}}},
		{"type":"rel/dependency/blocks","id":{"id":"e2"},"far":{"id":"bd-3"},"rep":{"id":{"id":"bd-3"},"type":"issue/bug","body":{"title":"Schema is wrong","status":"open","priority":0}}},
		{"type":"rel/dependency/parent-child","id":{"id":"e3"},"far":{"id":"bd-9"},"rep":{"id":{"id":"bd-9"},"type":"issue/epic","body":{"title":"Ship the importer","status":"open","priority":1}}},
		{"type":"rel/dependency/related","id":{"id":"e4"},"far":{"id":"bd-6"},"rep":{"id":{"id":"bd-6"},"type":"issue/task","body":{"title":"Old notes","status":"open","priority":4}}}]},
	"inbound":{"total":2,"items":[
		{"type":"rel/dependency/blocks","id":{"id":"e5"},"far":{"id":"bd-4"},"rep":{"id":{"id":"bd-4"},"type":"issue/task","body":{"title":"Document it","status":"open","priority":3}}},
		{"type":"rel/dependency/discovered-from","id":{"id":"e6"},"far":{"id":"bd-3"},"rep":{"id":{"id":"bd-3"},"type":"issue/bug","body":{"title":"Schema is wrong","status":"open","priority":0}}}]}}`

func bothWays(far bool) bdproute.Request {
	clause := func() *bdproute.EdgeSelect {
		c := &bdproute.EdgeSelect{Limit: 50}
		if far {
			c.Far = &bdproute.FarSelect{Include: []string{"/body/title"}}
		}
		return c
	}
	return bdproute.Request{Primitive: "get", ID: "bd-1", Outbound: clause(), Inbound: clause()}
}

// A show that asks for relationships is still exactly one request: they
// ride the get's selector.
func TestRoutedShowIsOneRequest(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q, _ := url.QueryUnescape(r.URL.RawQuery)
		got = append(got, r.Method+" "+r.URL.Path+"?"+q)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, showAnswer)
	}))
	t.Cleanup(srv.Close)
	conn, serverURL, err := dialBDPScope(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	var sendErr error
	out := captureStdout(t, func() error {
		sendErr = routedSend(context.Background(), conn, "text", serverURL, bothWays(true))
		return nil
	})
	if sendErr != nil {
		t.Fatal(sendErr)
	}
	const want = `GET /bd-1?select={"inbound":{"limit":50,"far":{"include":["/body/title"]}},"outbound":{"limit":50,"far":{"include":["/body/title"]}}}`
	if len(got) != 1 || got[0] != want {
		t.Errorf("requests:\n got %q\nwant %q", got, want)
	}
	if !strings.Contains(out, "DEPENDS ON") || !strings.Contains(out, "bd-4: Document it") {
		t.Errorf("the relationships did not print:\n%s", out)
	}
}

func TestRoutedShowSelector(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  bdproute.Request
		want string
	}{
		{"a bare get has no selector", bdproute.Request{Primitive: "get", ID: "bd-1"}, ""},
		{"references only", bothWays(false), `{"inbound":{"limit":50},"outbound":{"limit":50}}`},
		{"one direction, with comments", bdproute.Request{Primitive: "get", ID: "bd-1", Expand: []string{"comments"}, Inbound: &bdproute.EdgeSelect{Limit: 50}},
			`{"expand":["comments"],"inbound":{"limit":50}}`},
	} {
		if got := string(routedShowSelector(tc.req)); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
	}
}

func TestRoutedPrintShow(t *testing.T) {
	print := func(t *testing.T, mode string, req bdproute.Request, answer string) (out, errOut string) {
		t.Helper()
		var o, e bytes.Buffer
		if err := routedPrintShow(&o, &e, mode, req, json.RawMessage(answer)); err != nil {
			t.Fatal(err)
		}
		return o.String(), e.String()
	}
	const bare = `{"id":{"id":"bd-1"},"type":"issue/task","body":{"title":"Write rows"}}`

	t.Run("each relationship prints under its heading, as native bd show prints it", func(t *testing.T) {
		out, errOut := print(t, "text", bothWays(true), showAnswer)
		// The sections, in native order: outbound, inbound, then RELATED.
		want := []string{
			"title:", "PARENT", "  ↑ ○ bd-9: (EPIC) Ship the importer P1",
			"DEPENDS ON", "  → ✓ bd-2: Parse the file P1", "  → ○ bd-3: (BUG) Schema is wrong P0",
			"BLOCKS", "  ← ○ bd-4: Document it P3",
			"DISCOVERED", "  ◊ ○ bd-3: (BUG) Schema is wrong P0",
			"RELATED", "  ↔ ○ bd-6: Old notes P4",
		}
		at := 0
		for _, w := range want {
			i := strings.Index(out[at:], w)
			if i < 0 {
				t.Fatalf("missing, or out of order: %q in\n%s", w, out)
			}
			at += i + len(w)
		}
		// The lists are sections, not two more properties, and nothing
		// was left out, so nothing says so.
		if strings.Contains(out, "outbound") || strings.Contains(out, "RELATIONSHIPS") || errOut != "" {
			t.Errorf("unexpected text:\n%s\nstderr: %s", out, errOut)
		}
	})

	t.Run("a reference with no summary prints as its id", func(t *testing.T) {
		answer := `{"id":{"id":"bd-1"},"type":"issue/task","body":{},
			"outbound":{"total":1,"items":[{"type":"rel/dependency/blocks","id":{"id":"e1"},"far":{"id":"bd-2"}}]},
			"inbound":{"total":1,"items":[{"type":"rel/custom/mentions","id":{"id":"e2"},"far":{"id":"bd-7"}}]}}`
		out, _ := print(t, "text", bothWays(false), answer)
		for _, w := range []string{"DEPENDS ON\n  → bd-2\n", "MENTIONS (INBOUND)\n  ← bd-7\n"} {
			if !strings.Contains(out, w) {
				t.Errorf("missing %q in\n%s", w, out)
			}
		}
		// Asked for a summary and given none, bd says the far end is
		// unreadable instead of printing an empty title.
		out, _ = print(t, "text", bothWays(true), answer)
		if !strings.Contains(out, "  → bd-2 (cannot be read)\n") {
			t.Errorf("an unreadable far end:\n%s", out)
		}
	})

	t.Run("a far end that is not an issue prints without a status or a priority", func(t *testing.T) {
		answer := `{"id":{"id":"c/1"},"type":"collection","body":{},
			"outbound":{"total":2,"items":[
				{"type":"rel/entry","id":{"id":"e1"},"far":{"id":"posts/a"},"rep":{"id":{"id":"posts/a"},"type":"post","body":{"title":"A post"}}},
				{"type":"rel/entry","id":{"id":"e2"},"far":{"id":"posts/b"},"rep":{"id":{"id":"posts/b"},"type":"post","body":{}}}]},
			"inbound":{"total":0,"items":[]}}`
		out, _ := print(t, "text", bothWays(true), answer)
		if !strings.Contains(out, "ENTRY\n  → posts/a: A post\n  → posts/b\n") {
			t.Errorf("plain far ends:\n%s", out)
		}
	})

	t.Run("a cut list says how many there are", func(t *testing.T) {
		answer := `{"id":{"id":"bd-1"},"type":"issue/task","body":{},
			"outbound":{"total":0,"items":[]},
			"inbound":{"total":2311,"items":[{"type":"rel/dependency/blocks","id":{"id":"e1"},"far":{"id":"bd-2"}}]}}`
		out, _ := print(t, "text", bothWays(false), answer)
		if !strings.Contains(out, "RELATIONSHIPS\n  inbound: 1 of 2311 shown\n") || strings.Contains(out, "outbound:") {
			t.Errorf("the cut:\n%s", out)
		}
	})

	t.Run("a direction that was not asked for is not reported missing", func(t *testing.T) {
		req := bothWays(false)
		req.Inbound = nil
		out, _ := print(t, "text", req, `{"id":{"id":"bd-1"},"type":"issue/task","body":{},"outbound":{"total":0,"items":[]}}`)
		if strings.Contains(out, "RELATIONSHIPS") {
			t.Errorf("nothing was left out:\n%s", out)
		}
		// One that was asked for and did not come back is.
		out, _ = print(t, "text", bothWays(false), `{"id":{"id":"bd-1"},"type":"issue/task","body":{},"outbound":{"total":0,"items":[]}}`)
		if !strings.Contains(out, "  inbound: not shown: the service did not return them\n") {
			t.Errorf("a direction the service dropped:\n%s", out)
		}
	})

	t.Run("relationships bd could not ask for are named, never silently absent", func(t *testing.T) {
		req := bdproute.Request{Primitive: "get", ID: "bd-1", NotShown: "this service cannot"}
		out, errOut := print(t, "text", req, bare)
		if !strings.Contains(out, "RELATIONSHIPS\n  not shown: this service cannot\n") || errOut != "" {
			t.Errorf("text:\n%s\nstderr: %s", out, errOut)
		}
		// In the JSON modes stdout is the answer alone, so the note goes
		// to stderr.
		out, errOut = print(t, "raw", req, bare)
		if strings.TrimSpace(out) != bare || errOut != "Note: relationships are not shown: this service cannot.\n" {
			t.Errorf("raw:\n%s\nstderr: %s", out, errOut)
		}
	})

	t.Run("markdown prints the resource, then one table of its relationships", func(t *testing.T) {
		out, errOut := print(t, "markdown", bothWays(true), showAnswer)
		const want = "# Write rows\n\n`bd-1` · issue/task · rev `r1`\n\n- **status:** open\n- **priority:** 2\n\n" +
			"## RELATIONSHIPS\n\n" +
			"| relation   | id     | type       | title             | status | priority |\n" +
			"| ---------- | ------ | ---------- | ----------------- | ------ | -------- |\n" +
			"| parent     | `bd-9` | issue/epic | Ship the importer | open   | 1        |\n" +
			"| depends on | `bd-2` | issue/task | Parse the file    | closed | 1        |\n" +
			"| depends on | `bd-3` | issue/bug  | Schema is wrong   | open   | 0        |\n" +
			"| blocks     | `bd-4` | issue/task | Document it       | open   | 3        |\n" +
			"| discovered | `bd-3` | issue/bug  | Schema is wrong   | open   | 0        |\n" +
			"| related    | `bd-6` | issue/task | Old notes         | open   | 4        |\n"
		if out != want || errOut != "" {
			t.Errorf("markdown:\n%s\nwant:\n%s\nstderr: %s", out, want, errOut)
		}
	})

	t.Run("markdown says what is cut, unreadable or not shown", func(t *testing.T) {
		answer := `{"id":{"id":"bd-1"},"type":"issue/task","body":{},
			"outbound":{"total":1,"items":[{"type":"rel/dependency/blocks","id":{"id":"e1"},"far":{"id":"bd-2"}}]},
			"inbound":{"total":2311,"items":[{"type":"rel/custom/mentions","id":{"id":"e2"},"far":{"id":"bd-7"}}]}}`
		out, _ := print(t, "markdown", bothWays(true), answer)
		const want = "# bd-1\n\n`bd-1` · issue/task\n\n" +
			"## RELATIONSHIPS\n\n" +
			"| relation           | id     |\n" +
			"| ------------------ | ------ |\n" +
			"| depends on         | `bd-2` |\n" +
			"| mentions (inbound) | `bd-7` |\n\n" +
			"- inbound: 1 of 2311 shown\n- bd-2: cannot be read\n- bd-7: cannot be read\n"
		if out != want {
			t.Errorf("markdown:\n%s\nwant:\n%s", out, want)
		}
		// With nothing to list, the section holds the note alone, and with
		// nothing to say there is no section.
		out, errOut := print(t, "markdown", bdproute.Request{Primitive: "get", ID: "bd-1", NotShown: "this service cannot"}, bare)
		if !strings.HasSuffix(out, "\n\n## RELATIONSHIPS\n\n- not shown: this service cannot\n") || errOut != "" {
			t.Errorf("markdown:\n%s\nstderr: %s", out, errOut)
		}
		out, _ = print(t, "markdown", bothWays(true), `{"id":{"id":"bd-1"},"type":"issue/task","body":{"title":"T"},"outbound":{"total":0,"items":[]},"inbound":{"total":0,"items":[]}}`)
		if out != "# T\n\n`bd-1` · issue/task\n" {
			t.Errorf("markdown, no relationships:\n%s", out)
		}
	})

	t.Run("the JSON modes print the answer as the service gave it", func(t *testing.T) {
		out, errOut := print(t, "raw", bothWays(true), showAnswer)
		var doc struct {
			Outbound, Inbound struct {
				Total int               `json:"total"`
				Items []json.RawMessage `json:"items"`
			}
		}
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Outbound.Total != 4 || len(doc.Outbound.Items) != 4 || doc.Inbound.Total != 2 || len(doc.Inbound.Items) != 2 || errOut != "" {
			t.Errorf("raw:\n%s\nstderr: %s", out, errOut)
		}
	})
}
