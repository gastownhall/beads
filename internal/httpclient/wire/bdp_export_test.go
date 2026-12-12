package wire

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// The first request of an export carries what to export; a part that is
// not the last hands back its cursor in BDP-Cursor, and the lines come back
// as the service wrote them.
func TestBDPExportSendsItsSelectionAndReadsTheCursor(t *testing.T) {
	lines := `{"kind":"export-begin"}` + "\n" + `{"id":{"id":"a"}}` + "\n"
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/jsonl")
		w.Header().Set(BDPCursorHeader, "c2")
		_, _ = io.WriteString(w, lines)
	})
	res, err := c.Export(context.Background(), ExportParams{Where: json.RawMessage(`[]`), Revisions: true, Limit: 1})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if string(res.Lines) != lines || res.Cursor != "c2" || res.Problem != nil {
		t.Errorf("answer: lines %q, cursor %q, problem %s", res.Lines, res.Cursor, res.Problem)
	}
	got := rec.at(t, 0)
	if got.method != http.MethodGet || got.rawPath != "/-/export" || got.rawQuery != "limit=1&revisions=true&where=%5B%5D" {
		t.Errorf("sent %s %s?%s", got.method, got.rawPath, got.rawQuery)
	}
}

// A later part is asked for by its cursor alone, and the last part names
// no cursor.
func TestBDPExportResumesByTheCursorAlone(t *testing.T) {
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/jsonl")
		_, _ = io.WriteString(w, `{"kind":"export-end","count":1}`+"\n")
	})
	res, err := c.Export(context.Background(), ExportParams{After: "c2"})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if res.Cursor != "" {
		t.Errorf("the last part named the cursor %q", res.Cursor)
	}
	if got := rec.at(t, 0); got.rawQuery != "after=c2" {
		t.Errorf("a resumed export sent the query %q, want after=c2 and nothing else", got.rawQuery)
	}
}

// A refusal is the service's Problem, not lines.
func TestBDPExportReturnsAProblem(t *testing.T) {
	c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"status":400,"code":"invalid-parameter"}`)
	})
	res, err := c.Export(context.Background(), ExportParams{After: "stale"})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if res.Status != 400 || res.Lines != nil || string(res.Problem) != `{"status":400,"code":"invalid-parameter"}` {
		t.Errorf("status %d, lines %q, problem %s", res.Status, res.Lines, res.Problem)
	}
}

// A page of a finite channel: the channel's path, a position and a size.
func TestBDPPullPage(t *testing.T) {
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"items":[],"cursor":"p3"}`)
	})
	res, err := c.PullPage(context.Background(), "sys/channels/c1", "p2", 5)
	if err != nil {
		t.Fatalf("PullPage: %v", err)
	}
	if string(res.Page) != `{"items":[],"cursor":"p3"}` {
		t.Errorf("page %s", res.Page)
	}
	if got := rec.at(t, 0); got.method != http.MethodGet || got.rawPath != "/sys/channels/c1/-/pull" || got.rawQuery != "after=p2&limit=5" {
		t.Errorf("sent %s %s?%s", got.method, got.rawPath, got.rawQuery)
	}
	if _, err := c.PullPage(context.Background(), "/leading/slash", "", 0); err == nil {
		t.Error("a channel id with a leading slash was sent")
	}
}

// An id is a string, not an encoded path: its "%" reaches the service as a
// percent sign, so the id a%2Fb is not read there as a/b.
// A service may answer a pull with the items alone, and name the next page
// in the BDP-Cursor header. It reads as the same page.
func TestBDPPullPageReadsItemsAloneWithTheCursorHeader(t *testing.T) {
	c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(BDPCursorHeader, "MQ")
		w.Header().Set(BDPHeadHeader, "false")
		_, _ = io.WriteString(w, `[{"ordinal":1}]`)
	})
	res, err := c.PullPage(context.Background(), "sys/changes", "", 1)
	if err != nil {
		t.Fatalf("PullPage: %v", err)
	}
	var page struct {
		Items  []json.RawMessage `json:"items"`
		Cursor string            `json:"cursor"`
		Head   *bool             `json:"head"`
	}
	if err := json.Unmarshal(res.Page, &page); err != nil || len(page.Items) != 1 || page.Cursor != "MQ" || page.Head == nil || *page.Head {
		t.Errorf("page is %s (%v)", res.Page, err)
	}
	// A list is a page object or nothing: the items alone are not one.
	if _, err := c.List(context.Background(), ListParams{}); err == nil {
		t.Error("a list answered with a bare array was read as a page")
	}
}

func TestBDPIDPercentIsLiteral(t *testing.T) {
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"x","rev":"r1"}`)
	})
	ctx := context.Background()
	if _, err := c.Put(ctx, "labels/a%2Fb/c", json.RawMessage(`{}`), WriteGuards{}); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, err := c.Delete(ctx, "labels/a%2Fb/50%25", WriteGuards{}, DeleteOptions{}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := c.Get(ctx, "plain/id with space"); err != nil {
		t.Fatalf("Get: %v", err)
	}
	for i, want := range []string{"/labels/a%252Fb/c", "/labels/a%252Fb/50%2525", "/plain/id%20with%20space"} {
		if got := rec.at(t, i); got.rawPath != want {
			t.Errorf("request %d went to %s, want %s", i, got.rawPath, want)
		}
	}
}

// An import is one POST of the stream as JSON lines, with Core's strategy
// as query parameters; a false member is not sent.
func TestBDPImportSendsTheStreamAndItsStrategy(t *testing.T) {
	const stream = `{"kind":"export-begin"}` + "\n" + `{"id":{"id":"a"}}` + "\n" + `{"kind":"export-end","count":1}` + "\n"
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"acceptedThrough":1,"complete":true}`)
	})
	res, err := c.Import(context.Background(), []byte(stream), ImportOptions{Dedup: true, DryRun: true})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if string(res.Answer) != `{"acceptedThrough":1,"complete":true}` || res.Problem != nil {
		t.Errorf("answer %s, problem %s", res.Answer, res.Problem)
	}
	got := rec.at(t, 0)
	if got.method != http.MethodPost || got.rawPath != "/-/import" || got.rawQuery != "dedup=true&dryRun=true" ||
		got.header.Get("Content-Type") != "application/jsonl" || string(got.body) != stream {
		t.Errorf("sent %s %s?%s as %s: %q", got.method, got.rawPath, got.rawQuery, got.header.Get("Content-Type"), got.body)
	}
	if _, err := c.Import(context.Background(), []byte(stream), ImportOptions{AllowStale: true}); err != nil {
		t.Fatalf("Import: %v", err)
	}
	if got := rec.at(t, 1); got.rawQuery != "allowStale=true" {
		t.Errorf("an import that admits stale records sent the query %q", got.rawQuery)
	}
}

// An export read as a stream is not capped (gastownhall/bdp#809): a body
// larger than the client's response cap comes through whole, and the
// cursor is read from the headers before the body.
func TestBDPExportStreamIsNotCapped(t *testing.T) {
	line := `{"id":{"id":"a"},"body":{"title":"` + strings.Repeat("x", 100) + `"}}` + "\n"
	big := `{"kind":"export-begin"}` + "\n" + strings.Repeat(line, 50)
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP, MaxResponseBytes: 256}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/jsonl")
		w.Header().Set(BDPCursorHeader, "c2")
		_, _ = io.WriteString(w, big)
	})
	res, err := c.ExportStream(context.Background(), ExportParams{Limit: 50})
	if err != nil {
		t.Fatalf("ExportStream: %v", err)
	}
	if res.Cursor != "c2" || res.Problem != nil || res.Lines == nil {
		t.Fatalf("answer: cursor %q, problem %s, lines %v", res.Cursor, res.Problem, res.Lines)
	}
	got, err := io.ReadAll(res.Lines)
	_ = res.Lines.Close()
	if err != nil || string(got) != big {
		t.Errorf("read %d bytes (err %v), want the whole %d-byte stream past a 256-byte cap", len(got), err, len(big))
	}
	if sent := rec.at(t, 0); sent.rawPath != "/-/export" || sent.rawQuery != "limit=50" {
		t.Errorf("sent %s?%s", sent.rawPath, sent.rawQuery)
	}
	// The whole-body read keeps its cap: the same answer is refused there.
	if _, err := c.Export(context.Background(), ExportParams{Limit: 50}); err == nil {
		t.Error("Export read a body past the cap; want ResponseTooLargeError")
	}
}

// A refusal read through the stream is still the service's Problem, and
// no lines.
func TestBDPExportStreamReturnsAProblem(t *testing.T) {
	c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"status":400,"code":"invalid-parameter"}`)
	})
	res, err := c.ExportStream(context.Background(), ExportParams{After: "stale"})
	if err != nil {
		t.Fatalf("ExportStream: %v", err)
	}
	if res.Status != http.StatusBadRequest || res.Lines != nil || string(res.Problem) != `{"status":400,"code":"invalid-parameter"}` {
		t.Errorf("answer: status %d, lines %v, problem %s", res.Status, res.Lines, res.Problem)
	}
}
