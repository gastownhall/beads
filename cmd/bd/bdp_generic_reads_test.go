package main

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/steveyegge/beads/internal/bdproute"
)

// The reads that are not about one issue, against a stand-in for a native
// BDP service: each is one request, its filter is bd list's, and what it
// prints has the native shape.

const readsCore = `{"call":{},"pull":{},"get":{},"list":{"conditions":["compare","matches","has","missing","isType"]}}`

var readsMembers = []bdproute.Member{
	{Authority: stdlibAuthority, Name: "query"}, {Authority: stdlibAuthority, Name: "count"},
	{Authority: stdlibAuthority, Name: "getMany"},
}

// The frame every one of these puts round its filter: issues, without the
// gate and infrastructure types.
const readsFrame = `{"condition":{"exact":false,"kind":"isType","type":"issue"},"kind":"cond"},` +
	`{"condition":{"field":["type"],"kind":"compare","op":"ne","value":"issue/gate"},"kind":"cond"},` +
	`{"condition":{"field":["type"],"kind":"compare","op":"ne","value":"issue/agent"},"kind":"cond"},` +
	`{"condition":{"field":["type"],"kind":"compare","op":"ne","value":"issue/role"},"kind":"cond"},` +
	`{"condition":{"field":["type"],"kind":"compare","op":"ne","value":"issue/message"},"kind":"cond"}`

const readsAllTypes = `{"condition":{"exact":false,"kind":"isType","type":"issue"},"kind":"cond"}`

// freshFlags is a command with cmd's flags and none of them set, so one
// test's flags never reach the next.
func freshFlags(t *testing.T, register func(*cobra.Command), args ...string) *cobra.Command {
	t.Helper()
	cmd := &cobra.Command{Use: "x"}
	register(cmd)
	if err := cmd.ParseFlags(args); err != nil {
		t.Fatal(err)
	}
	return cmd
}

// copyFlags declares on cmd a fresh flag for each of from's: cobra's
// AddFlagSet shares the flag values, and a test that set one on a copy
// would leak it into the real command.
func copyFlags(from *cobra.Command) func(*cobra.Command) {
	return func(cmd *cobra.Command) {
		from.Flags().VisitAll(func(f *pflag.Flag) {
			switch f.Value.Type() {
			case "bool":
				cmd.Flags().BoolP(f.Name, f.Shorthand, f.DefValue == "true", f.Usage)
			case "int":
				n, _ := strconv.Atoi(f.DefValue)
				cmd.Flags().IntP(f.Name, f.Shorthand, n, f.Usage)
			case "stringSlice":
				cmd.Flags().StringSliceP(f.Name, f.Shorthand, nil, f.Usage)
			case "stringArray":
				cmd.Flags().StringArrayP(f.Name, f.Shorthand, nil, f.Usage)
			default:
				cmd.Flags().StringP(f.Name, f.Shorthand, f.DefValue, f.Usage)
			}
		})
	}
}

// trialGroupedCount turns the grouped count's trial on for one test.
func trialGroupedCount(t *testing.T) {
	old := bdpCountGroupByOn
	t.Cleanup(func() { bdpCountGroupByOn = old })
	bdpCountGroupByOn = func() bool { return true }
}

var (
	searchFlags = copyFlags(searchCmd)
	staleFlags  = copyFlags(staleCmd)
)

func TestGenericCount(t *testing.T) {
	svc := newGenericService(t, readsCore, readsMembers)

	svc.answers(200, `{"outcome":{"kind":"success","value":7}}`)
	reqs, out, _, code := svc.run(false, func() (bool, error) {
		return bdpCount(ctxGeneric, freshFlags(t, registerCountFlags, "--status", "open", "--priority-max", "1"))
	})
	expectOne(t, "count", reqs, code, `POST /sys/packages/stdlib/count/-/call {"arguments":[{"name":"where","value":{"kind":"all","of":[`+readsFrame+
		`,{"condition":{"field":["body","priority"],"kind":"compare","op":"le","value":1},"kind":"cond"}`+
		`,{"condition":{"field":["body","status"],"kind":"compare","op":"eq","value":"open"},"kind":"cond"}]}}]}`, 0)
	if out != "7\n" {
		t.Errorf("count printed %q", out)
	}
	// With no filter it counts closed issues too, as natively: no test on
	// closedAt is sent.
	reqs, out, _, code = svc.run(true, func() (bool, error) { return bdpCount(ctxGeneric, freshFlags(t, registerCountFlags)) })
	expectOne(t, "count of everything", reqs, code, `POST /sys/packages/stdlib/count/-/call {"arguments":[{"name":"where","value":{"kind":"all","of":[`+readsFrame+`]}}]}`, 0)
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil || got["count"] != float64(7) {
		t.Errorf("count --json printed %s", out)
	}

	// A label is not a property of an issue yet: refused, nothing sent.
	reqs, _, errOut, code := svc.run(false, func() (bool, error) {
		return bdpCount(ctxGeneric, freshFlags(t, registerCountFlags, "--label", "x"))
	})
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "--label") {
		t.Errorf("count --label: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}
	// A grouped count is not in the standard library yet: refused unless
	// the trial is on.
	reqs, _, errOut, code = svc.run(false, func() (bool, error) {
		return bdpCount(ctxGeneric, freshFlags(t, registerCountFlags, "--by-status"))
	})
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "gap 1") {
		t.Errorf("count --by-status: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}
	trialGroupedCount(t)
	svc.answers(200, `{"outcome":{"kind":"success","value":{"total":5,"groups":[{"key":2,"count":3},{"key":0,"count":2}]}}}`)
	reqs, out, _, code = svc.run(false, func() (bool, error) {
		return bdpCount(ctxGeneric, freshFlags(t, registerCountFlags, "--by-priority"))
	})
	expectOne(t, "count --by-priority", reqs, code, `POST /sys/packages/stdlib/count/-/call {"arguments":[{"name":"where","value":{"kind":"all","of":[`+readsFrame+
		`]}},{"name":"groupBy","value":["body","priority"]}]}`, 0)
	if out != "Total: 5\n\nP0: 2\nP2: 3\n" {
		t.Errorf("count --by-priority printed %q", out)
	}
	// --by-label has no property to group by, trial or not.
	reqs, _, _, code = svc.run(false, func() (bool, error) {
		return bdpCount(ctxGeneric, freshFlags(t, registerCountFlags, "--by-label"))
	})
	if code != bdpExitNotSupported || len(reqs) != 0 {
		t.Errorf("count --by-label: exit %d, requests %q", code, reqs)
	}
}

// A service that does not reflect count is refused: no primitive counts in
// one request, and bd does not list and count.
func TestGenericCountNeedsTheOperation(t *testing.T) {
	svc := newGenericService(t, readsCore, []bdproute.Member{{Authority: stdlibAuthority, Name: "query"}})
	reqs, _, errOut, code := svc.run(false, func() (bool, error) { return bdpCount(ctxGeneric, freshFlags(t, registerCountFlags)) })
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "operation count") {
		t.Errorf("count without the operation: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}
}

const readsRow = `{"id":{"id":"bd-5q1","rev":"r1"},"type":"issue/bug","body":{"title":"Login fails","status":"open","priority":1,"assignee":"sam"},` +
	`"provenance":{"committedAt":"2026-01-02T03:04:05Z"},"createdAt":"2026-01-01T00:00:00Z"}`

func TestGenericSearch(t *testing.T) {
	svc := newGenericService(t, readsCore, readsMembers)
	svc.answers(200, `{"outcome":{"kind":"success","value":{"initial":[`+readsRow+`]}}}`)
	reqs, out, _, code := svc.run(false, func() (bool, error) {
		return bdpSearch(ctxGeneric, freshFlags(t, searchFlags, "--status", "open"), "bd-5q")
	})
	expectOne(t, "search", reqs, code, `POST /sys/packages/stdlib/query/-/call {"arguments":[{"name":"where","value":{"kind":"all","of":[`+readsAllTypes+
		`,{"condition":{"field":["body","status"],"kind":"compare","op":"eq","value":"open"},"kind":"cond"}`+
		`,{"kind":"any","of":[{"condition":{"field":["body","title"],"kind":"matches","pattern":"bd-5q","using":"substring"},"kind":"cond"}`+
		`,{"kind":"all","of":[{"condition":{"field":["id","id"],"kind":"compare","op":"ge","value":"bd-5q"},"kind":"cond"}`+
		`,{"condition":{"field":["id","id"],"kind":"compare","op":"lt","value":"bd-5r"},"kind":"cond"}]}]}]}}`+
		`,{"name":"sort","value":[{"direction":"asc","field":["body","priority"]},{"direction":"asc","field":["id","id"]}]},{"name":"limit","value":50}]}`, 0)
	if out != "Found 1 issues matching 'bd-5q':\nbd-5q1 [P1] [bug] open @sam - Login fails\n" {
		t.Errorf("search printed %q", out)
	}
	_, out, _, _ = svc.run(true, func() (bool, error) { return bdpSearch(ctxGeneric, freshFlags(t, searchFlags), "bd-5q") })
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 1 || rows[0]["id"] != "bd-5q1" || rows[0]["issue_type"] != "bug" ||
		rows[0]["updated_at"] != "2026-01-02T03:04:05Z" {
		t.Errorf("search --json printed %s", out)
	}

	// With no limit the whole result is read: the reply's rows, then the
	// channel it names, to its end.
	svc.answer = func(_, path, query string) (int, string) {
		switch {
		case strings.HasSuffix(path, "/-/call"):
			return 200, `{"outcome":{"kind":"success","value":{"initial":[` + readsRow + `],"channel":{"id":"sys/channels/c1"}}}}`
		case strings.Contains(query, "after=p2"):
			return 200, `{"items":[` + readsRow + `]}`
		}
		return 200, `{"items":[` + readsRow + `],"cursor":"p2"}`
	}
	reqs, out, _, code = svc.run(true, func() (bool, error) {
		return bdpSearch(ctxGeneric, freshFlags(t, searchFlags, "--limit", "0"), "login")
	})
	if code != 0 || len(reqs) != 3 || reqs[1] != "GET /sys/channels/c1/-/pull" || reqs[2] != "GET /sys/channels/c1/-/pull?after=p2" {
		t.Errorf("search --limit 0: exit %d, requests %q", code, reqs)
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 3 {
		t.Errorf("search --limit 0 printed %d rows: %s", len(rows), out)
	}

	// An OR is not a flat filter: without query, refused, nothing sent.
	bare := newGenericService(t, readsCore, []bdproute.Member{{Authority: stdlibAuthority, Name: "count"}})
	reqs, _, errOut, code := bare.run(false, func() (bool, error) { return bdpSearch(ctxGeneric, freshFlags(t, searchFlags), "x") })
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "operation query") {
		t.Errorf("search without query: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}
}

func TestGenericStale(t *testing.T) {
	// Where list does not sort, stale is one query, oldest first.
	svc := newGenericService(t, readsCore, readsMembers)
	svc.answers(200, `{"outcome":{"kind":"success","value":{"initial":[`+readsRow+`]}}}`)
	reqs, out, _, code := svc.run(true, func() (bool, error) {
		return bdpStale(ctxGeneric, freshFlags(t, staleFlags), 30, "in_progress", 5)
	})
	if code != 0 || len(reqs) != 1 {
		t.Fatalf("stale: exit %d, requests %q", code, reqs)
	}
	for _, want := range []string{
		`POST /sys/packages/stdlib/query/-/call `,
		readsFrame + `,{"condition":{"field":["body","status"],"kind":"compare","op":"eq","value":"in_progress"},"kind":"cond"}`,
		`{"condition":{"field":["provenance","committedAt"],"kind":"compare","op":"lt","value":"`,
		`{"name":"sort","value":[{"direction":"asc","field":["provenance","committedAt"]},{"direction":"asc","field":["id","id"]}]},{"name":"limit","value":5}`,
	} {
		if !strings.Contains(reqs[0], want) {
			t.Errorf("stale sent\n%s\nwhich lacks\n%s", reqs[0], want)
		}
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 1 || rows[0]["id"] != "bd-5q1" {
		t.Errorf("stale --json printed %s", out)
	}
	// With no --status the closed ones are left out.
	reqs, _, _, _ = svc.run(false, func() (bool, error) { return bdpStale(ctxGeneric, freshFlags(t, staleFlags), 30, "", 50) })
	if len(reqs) != 1 || !strings.Contains(reqs[0], `{"condition":{"field":["body","closedAt"],"kind":"missing"},"kind":"cond"}`) {
		t.Errorf("stale did not leave closed issues out: %q", reqs)
	}

	// Where list sorts and there is no query, it is the one list.
	sorting := newGenericService(t, `{"list":{"sort":true,"conditions":["compare","missing","isType"]}}`, nil)
	sorting.answers(200, `{"items":[`+readsRow+`],"head":true}`)
	reqs, out, _, code = sorting.run(false, func() (bool, error) { return bdpStale(ctxGeneric, freshFlags(t, staleFlags), 30, "", 50) })
	if code != 0 || len(reqs) != 1 || !strings.HasPrefix(reqs[0], "GET /-/list?") || !strings.Contains(reqs[0], `sort=[{"field":["provenance","committedAt"]},{"field":["id","id"]}]`) ||
		!strings.Contains(reqs[0], "limit=50") {
		t.Errorf("stale by list: exit %d, requests %q", code, reqs)
	}
	if !strings.Contains(out, "Stale issues (1 not updated in 30+ days)") || !strings.Contains(out, "Login fails") {
		t.Errorf("stale printed %q", out)
	}

	// With neither, refused; and a label filter is refused anywhere.
	neither := newGenericService(t, `{"list":{"conditions":["compare","missing","isType"]}}`, nil)
	reqs, _, errOut, code := neither.run(false, func() (bool, error) { return bdpStale(ctxGeneric, freshFlags(t, staleFlags), 30, "", 50) })
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "list.sort") {
		t.Errorf("stale with no order: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}
	svc2 := newGenericService(t, readsCore, readsMembers)
	reqs, _, errOut, code = svc2.run(false, func() (bool, error) {
		return bdpStale(ctxGeneric, freshFlags(t, staleFlags, "--label", "x"), 30, "", 50)
	})
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "--label") {
		t.Errorf("stale --label: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}
}

func TestGenericStatus(t *testing.T) {
	svc := newGenericService(t, readsCore, readsMembers)
	reqs, _, errOut, code := svc.run(false, func() (bool, error) { return bdpStatus(ctxGeneric, false) })
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "gap 1") {
		t.Errorf("status without the trial: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}
	trialGroupedCount(t)
	svc.answers(200, `{"outcome":{"kind":"success","value":{"total":6,"groups":[{"key":"open","count":3},{"key":"in_progress","count":1},{"key":"closed","count":2}]}}}`)
	reqs, out, _, code := svc.run(true, func() (bool, error) { return bdpStatus(ctxGeneric, false) })
	expectOne(t, "status", reqs, code, `POST /sys/packages/stdlib/count/-/call {"arguments":[{"name":"where","value":{"kind":"all","of":[`+readsAllTypes+
		`]}},{"name":"groupBy","value":["body","status"]}]}`, 0)
	var got struct {
		Summary map[string]any `json:"summary"`
		Skipped bool           `json:"blocked_count_skipped"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.Summary["total_issues"] != float64(6) || got.Summary["open_issues"] != float64(3) ||
		got.Summary["in_progress_issues"] != float64(1) || got.Summary["closed_issues"] != float64(2) || got.Summary["blocked_issues"] != nil || !got.Skipped {
		t.Errorf("status --json printed %s", out)
	}
}

func TestGenericEvents(t *testing.T) {
	svc := newGenericService(t, readsCore, readsMembers)
	// A page object, and the items alone: both are the feed.
	svc.answer = func(_, _, query string) (int, string) {
		if strings.Contains(query, "after=c2") {
			return 200, `{"items":[{"ordinal":3}],"head":true}`
		}
		return 200, `{"items":[{"ordinal":1},{"ordinal":2}],"cursor":"c2"}`
	}
	reqs, out, _, code := svc.run(false, func() (bool, error) { return bdpEvents(ctxGeneric, "events export", 0, 0, false) })
	if code != 0 || len(reqs) != 2 || reqs[0] != "GET /sys/changes/-/pull" || reqs[1] != "GET /sys/changes/-/pull?after=c2" {
		t.Errorf("events export: exit %d, requests %q", code, reqs)
	}
	if out != "{\"ordinal\":1}\n{\"ordinal\":2}\n{\"ordinal\":3}\n" {
		t.Errorf("events export printed %q", out)
	}
	// A limit is the request's own, and one request.
	reqs, out, _, code = svc.run(false, func() (bool, error) { return bdpEvents(ctxGeneric, "events tail", 0, 2, false) })
	expectOne(t, "events tail --limit 2", reqs, code, "GET /sys/changes/-/pull?limit=2", 0)
	if out != "{\"ordinal\":1}\n{\"ordinal\":2}\n" {
		t.Errorf("events tail printed %q", out)
	}
	// A sequence number is no cursor, and following needs pull.sse, which
	// this service does not offer.
	for name, tc := range map[string]struct {
		run  func() (bool, error)
		says string
	}{
		"--since":  {func() (bool, error) { return bdpEvents(ctxGeneric, "events tail", 5, 0, false) }, "--since"},
		"--follow": {func() (bool, error) { return bdpEvents(ctxGeneric, "events tail", 0, 0, true) }, "this service's pull offers page only"},
	} {
		reqs, _, errOut, code := svc.run(false, tc.run)
		if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, tc.says) {
			t.Errorf("events tail %s: exit %d, requests %q, stderr %q", name, code, reqs, errOut)
		}
	}
}

// bd events tail --follow on a service whose pull offers sse: the feed is
// read to its end, then read live from that page's cursor, each change
// printed as it arrives, as natively (gastownhall/bdp#813).
func TestGenericEventsFollow(t *testing.T) {
	svc := newGenericService(t, `{"pull":{"sse":true,"jsonl":false}}`, nil)
	svc.answer = func(_, _, query string) (int, string) {
		switch {
		case strings.Contains(query, "after=c3"):
			// The live read: two changes, then the service ends the stream.
			return 200, "data: {\"ordinal\":4}\n\n: heartbeat\n\ndata: {\"ordinal\":5}\n\n"
		case strings.Contains(query, "after=c2"):
			return 200, `{"items":[{"ordinal":3}],"cursor":"c3","head":true}`
		}
		return 200, `{"items":[{"ordinal":1},{"ordinal":2}],"cursor":"c2"}`
	}
	reqs, out, errOut, code := svc.run(false, func() (bool, error) { return bdpEvents(ctxGeneric, "events tail", 0, 0, true) })
	want := []string{"GET /sys/changes/-/pull", "GET /sys/changes/-/pull?after=c2", "GET /sys/changes/-/pull?after=c3 (sse)"}
	if code != 0 || !reflect.DeepEqual(reqs, want) {
		t.Errorf("events tail --follow: exit %d, stderr %q; requests\n got %q\nwant %q", code, errOut, reqs, want)
	}
	if want := "{\"ordinal\":1}\n{\"ordinal\":2}\n{\"ordinal\":3}\n{\"ordinal\":4}\n{\"ordinal\":5}\n"; out != want {
		t.Errorf("events tail --follow printed %q, want %q", out, want)
	}

	// A limit bounds the read before the stream, which goes on from the
	// cursor after the last change printed.
	svc.answer = func(_, _, query string) (int, string) {
		if strings.Contains(query, "after=c1") {
			return 200, "data: {\"ordinal\":2}\n\n"
		}
		return 200, `{"items":[{"ordinal":1}],"cursor":"c1"}`
	}
	reqs, out, _, code = svc.run(false, func() (bool, error) { return bdpEvents(ctxGeneric, "events tail", 0, 1, true) })
	want = []string{"GET /sys/changes/-/pull?limit=1", "GET /sys/changes/-/pull?after=c1 (sse)"}
	if code != 0 || !reflect.DeepEqual(reqs, want) || out != "{\"ordinal\":1}\n{\"ordinal\":2}\n" {
		t.Errorf("events tail --follow --limit 1: exit %d, printed %q; requests\n got %q\nwant %q", code, out, reqs, want)
	}

	// A stream the service refuses is the service's refusal.
	svc.answer = func(_, _, query string) (int, string) {
		if strings.Contains(query, "after=c1") {
			return 410, `{"type":"about:blank","code":"cursor-expired","title":"cursor expired","status":410}`
		}
		return 200, `{"items":[{"ordinal":1}],"cursor":"c1","head":true}`
	}
	_, _, errOut, code = svc.run(false, func() (bool, error) { return bdpEvents(ctxGeneric, "events tail", 0, 0, true) })
	if code != bdpExitClientError || !strings.Contains(errOut, "refused to stream sys/changes") {
		t.Errorf("events tail --follow refused: exit %d, stderr %q", code, errOut)
	}

	// The changes print as one object at the end under --output-mode
	// json, and a followed feed has no end.
	old := bdpOutputModeFlag
	bdpOutputModeFlag = "json"
	t.Cleanup(func() { bdpOutputModeFlag = old })
	reqs, _, errOut, code = svc.run(false, func() (bool, error) { return bdpEvents(ctxGeneric, "events tail", 0, 0, true) })
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "--output-mode json") {
		t.Errorf("events tail --follow --output-mode json: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}
}

// The native commands hand a BDP workspace to these.
func TestGenericReadsAreWired(t *testing.T) {
	svc := newGenericService(t, readsCore, readsMembers)
	oldCtx := rootCtx
	t.Cleanup(func() { rootCtx = oldCtx })
	rootCtx = ctxGeneric
	for _, tc := range []struct {
		cmd    *cobra.Command
		args   []string
		answer string
		want   string
	}{
		{countCmd, nil, `{"outcome":{"kind":"success","value":1}}`, "POST /sys/packages/stdlib/count/-/call"},
		{searchCmd, []string{"x"}, `{"outcome":{"kind":"success","value":{"initial":[]}}}`, "POST /sys/packages/stdlib/query/-/call"},
		{staleCmd, nil, `{"outcome":{"kind":"success","value":{"initial":[]}}}`, "POST /sys/packages/stdlib/query/-/call"},
		{eventsExportCmd, nil, `{"items":[]}`, "GET /sys/changes/-/pull"},
		{eventsTailCmd, nil, `{"items":[]}`, "GET /sys/changes/-/pull"},
	} {
		svc.answers(200, tc.answer)
		reqs, _, _, code := svc.run(false, func() (bool, error) { return true, tc.cmd.RunE(tc.cmd, tc.args) })
		if code != 0 || len(reqs) != 1 || !strings.HasPrefix(reqs[0], tc.want) {
			t.Errorf("bd %s: exit %d, requests %q, want one starting %q", tc.cmd.Name(), code, reqs, tc.want)
		}
	}
}

// routedOn runs a routed command against the stand-in with fresh flags.
func routedOn(t *testing.T, svc *genericService, from *cobra.Command, command string, args ...string) func() (bool, error) {
	t.Helper()
	return func() (bool, error) {
		cmd := freshFlags(t, copyFlags(from), args...)
		return true, routedRun(cmd, command, cmd.Flags().Args(), svc.target)
	}
}

// A sorted list on a service whose own list does not sort goes as the
// standard library's query, in one call: the same filter, the order, the
// limit. Its cursor resumes with a pull of the query's channel.
func TestRoutedListSortsThroughQuery(t *testing.T) {
	svc := newGenericService(t, readsCore, readsMembers)
	svc.answers(200, `{"outcome":{"kind":"success","value":{"initial":[`+readsRow+`],"channel":{"id":"sys/channels/c1"}}}}`)
	reqs, out, _, code := svc.run(false, routedOn(t, svc, listCmd, "list", "--sort", "title", "--limit", "1"))
	expectOne(t, "list --sort title", reqs, code, `POST /sys/packages/stdlib/query/-/call {"arguments":[{"name":"where","value":{"kind":"all","of":[`+readsFrame+
		`,{"condition":{"field":["body","closedAt"],"kind":"missing"},"kind":"cond"}]}}`+
		`,{"name":"sort","value":[{"direction":"asc","field":["body","title"]},{"direction":"asc","field":["id","id"]}]},{"name":"limit","value":1}]}`, 0)
	cursor := bdproute.EncodeResume("sys/channels/c1", "")
	if !strings.Contains(out, "bd-5q1") || !strings.Contains(out, "Login fails") || !strings.Contains(out, "--cursor "+cursor) {
		t.Errorf("list --sort title printed %q", out)
	}
	svc.answers(200, `{"items":[`+readsRow+`],"cursor":"p2"}`)
	reqs, out, _, code = svc.run(false, routedOn(t, svc, listCmd, "list", "--cursor", cursor, "--limit", "1"))
	expectOne(t, "list --cursor q1", reqs, code, "GET /sys/channels/c1/-/pull?limit=1", 0)
	if !strings.Contains(out, "--cursor "+bdproute.EncodeResume("sys/channels/c1", "p2")) {
		t.Errorf("the resumed page printed %q", out)
	}

	// Without query the sorted list is refused, and nothing is sent.
	bare := newGenericService(t, readsCore, nil)
	reqs, _, errOut, code := bare.run(false, routedOn(t, bare, listCmd, "list", "--sort", "title"))
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "--sort") {
		t.Errorf("list --sort without query: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}
}

// Several ids are one call of getMany. What it found prints in the order
// asked; an id it did not find is named on stderr, and the exit is 1 only
// when it found none.
func TestRoutedShowMany(t *testing.T) {
	svc := newGenericService(t, readsCore, readsMembers)
	const call = `POST /sys/packages/stdlib/getMany/-/call {"arguments":[{"name":"refs","value":[{"id":"bd-5q1"},{"id":"bd-x"},{"id":"bd-gone"}]}]}`
	svc.answers(200, `{"outcome":{"kind":"success","value":{"found":[{"ref":{"id":"bd-5q1"},"resource":`+readsRow+
		`}],"missing":[{"ref":{"id":"bd-x"}},{"ref":{"id":"bd-gone"},"retired":true}]}}}`)
	reqs, out, errOut, code := svc.run(false, routedOn(t, svc, showCmd, "show", "bd-5q1", "bd-x", "bd-gone"))
	expectOne(t, "show of three", reqs, code, call, 0)
	if !strings.Contains(out, "Login fails") || !strings.Contains(out, "relationships are not shown") {
		t.Errorf("show printed %q", out)
	}
	if !strings.Contains(errOut, "Issue bd-x not found\n") || !strings.Contains(errOut, "Issue bd-gone not found: it was removed\n") {
		t.Errorf("show said %q of the missing ids", errOut)
	}
	// --json is one array of what was found.
	_, out, _, _ = svc.run(true, routedOn(t, svc, showCmd, "show", "bd-5q1", "bd-x", "bd-gone"))
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 1 {
		t.Errorf("show --json printed %s", out)
	}

	svc.answers(200, `{"outcome":{"kind":"success","value":{"found":[],"missing":[{"ref":{"id":"a"}},{"ref":{"id":"b"}}]}}}`)
	reqs, out, errOut, code = svc.run(false, routedOn(t, svc, showCmd, "show", "a", "b"))
	if code != 1 || len(reqs) != 1 || out != "" || !strings.Contains(errOut, "Issue a not found\nIssue b not found\n") {
		t.Errorf("show of two missing ids: exit %d, requests %q, stdout %q, stderr %q", code, reqs, out, errOut)
	}

	// Without getMany several ids are refused, naming it: bd does not send
	// one get for each.
	bare := newGenericService(t, readsCore, nil)
	reqs, _, errOut, code = bare.run(false, routedOn(t, bare, showCmd, "show", "a", "b"))
	if code != bdpExitNotSupported || len(reqs) != 0 || !strings.Contains(errOut, "getMany") {
		t.Errorf("show of two without getMany: exit %d, requests %q, stderr %q", code, reqs, errOut)
	}
}
