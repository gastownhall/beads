// Contributed by gascity from bd-enterprise (cmd/bd/import_http_test.go@b5794e35)
// to OSS beads under the MIT license.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// The http import's pure halves (bts-xpw.3.9.8): the whole-file pre-flight,
// the narrowed classification lookup, and the chunk retry policy. The
// end-to-end journeys against a real bd serve are in
// backend/http/e2e_import_test.go.

// scriptedImporter answers ImportBatch from a script, recording the
// Idempotency-Key every attempt carried.
type scriptedImporter struct {
	answers []error
	keys    []string
	reqs    []issueops.ImportBatchRequest
}

func (s *scriptedImporter) ImportBatch(ctx context.Context, req issueops.ImportBatchRequest) (issueops.ImportBatchResult, error) {
	s.keys = append(s.keys, wire.IdempotencyKeyFrom(ctx))
	s.reqs = append(s.reqs, req)
	if len(s.answers) == 0 {
		return issueops.ImportBatchResult{Created: len(req.Issues)}, nil
	}
	err := s.answers[0]
	s.answers = s.answers[1:]
	if err != nil {
		return issueops.ImportBatchResult{}, err
	}
	return issueops.ImportBatchResult{Created: len(req.Issues)}, nil
}

func problem(status int, code string) error {
	return &wire.ProblemError{Op: "importIssues", Status: status, Code: code}
}

// quietImportRetries silences the progress lines and the waits, recording the
// waits asked for.
func quietImportRetries(t *testing.T) *[]time.Duration {
	t.Helper()
	var waits []time.Duration
	prevSleep, prevProgress := importHTTPSleep, importProgress
	importHTTPSleep = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}
	importProgress = io.Discard
	t.Cleanup(func() { importHTTPSleep, importProgress = prevSleep, prevProgress })
	return &waits
}

func TestImportHTTPChunkRetryPolicy(t *testing.T) {
	rows := []*types.Issue{{ID: "im-1", Title: "one"}}
	connErr := &wire.ConnectError{Op: "importIssues", ServerURL: "https://x", Err: errors.New("connection reset")}
	withRetryAfter := &wire.ProblemError{Op: "importIssues", Status: http.StatusServiceUnavailable, Code: "busy", RetryAfter: 7 * time.Second}

	for _, tc := range []struct {
		name     string
		answers  []error
		wantErr  bool
		wantKeys []string
	}{
		{"success first time", nil, false, []string{"inv:rows:1"}},
		{"503 then success keeps the key", []error{problem(503, "busy"), nil}, false, []string{"inv:rows:1", "inv:rows:1"}},
		{"429, 502, 504 retried", []error{problem(429, ""), problem(502, "outcome_unknown"), problem(504, ""), nil}, false,
			[]string{"inv:rows:1", "inv:rows:1", "inv:rows:1", "inv:rows:1"}},
		{"transport failure retried", []error{connErr, nil}, false, []string{"inv:rows:1", "inv:rows:1"}},
		{"in flight waits under the same key", []error{problem(409, importCodeKeyInFlight), nil}, false, []string{"inv:rows:1", "inv:rows:1"}},
		{"sealed key re-sent under a fresh one", []error{problem(502, "outcome_unknown"), problem(409, importCodeKeyExpired), nil}, false,
			[]string{"inv:rows:1", "inv:rows:1", "inv:rows:1:r1"}},
		{"fresh keys are bounded", []error{problem(409, importCodeKeyExpired), problem(409, importCodeKeyExpired), problem(409, importCodeKeyExpired)}, true,
			[]string{"inv:rows:1", "inv:rows:1:r1", "inv:rows:1:r2"}},
		{"400 is not retried", []error{problem(400, "invalid_argument")}, true, []string{"inv:rows:1"}},
		{"409 conflict is not retried", []error{problem(409, "idempotency_conflict")}, true, []string{"inv:rows:1"}},
		{"500 is not retried", []error{problem(500, "internal")}, true, []string{"inv:rows:1"}},
		{"retries are bounded", []error{problem(503, ""), problem(503, ""), problem(503, ""), problem(503, ""), problem(503, ""), problem(503, ""), problem(503, "")}, true,
			[]string{"inv:rows:1", "inv:rows:1", "inv:rows:1", "inv:rows:1", "inv:rows:1", "inv:rows:1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quietImportRetries(t)
			imp := &scriptedImporter{answers: tc.answers}
			s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
			_, err := s.send(context.Background(), "rows", "1", rows, false, false)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %t", err, tc.wantErr)
			}
			if strings.Join(imp.keys, " ") != strings.Join(tc.wantKeys, " ") {
				t.Fatalf("keys = %v, want %v", imp.keys, tc.wantKeys)
			}
		})
	}

	t.Run("Retry-After is honored", func(t *testing.T) {
		waits := quietImportRetries(t)
		imp := &scriptedImporter{answers: []error{withRetryAfter, nil}}
		s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
		if _, err := s.send(context.Background(), "rows", "1", rows, false, false); err != nil {
			t.Fatal(err)
		}
		if len(*waits) != 1 || (*waits)[0] != 7*time.Second {
			t.Fatalf("waits = %v, want [7s]", *waits)
		}
	})

	// The /v0 gateway answers a retry that meets its still-running first
	// attempt with 409 idempotency_key_in_flight and Retry-After = the lease
	// left (bts-xpw.3.9.22; wire bounds it). The import waits that long, not
	// its own backoff, and re-sends under the same key so the stored answer
	// replays.
	t.Run("in flight honors Retry-After under the same key", func(t *testing.T) {
		waits := quietImportRetries(t)
		inFlight := &wire.ProblemError{Op: "importIssues", Status: http.StatusConflict, Code: importCodeKeyInFlight, RetryAfter: 23 * time.Second}
		imp := &scriptedImporter{answers: []error{inFlight, nil}}
		s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
		if _, err := s.send(context.Background(), "rows", "1", rows, false, false); err != nil {
			t.Fatal(err)
		}
		if len(*waits) != 1 || (*waits)[0] != 23*time.Second {
			t.Fatalf("waits = %v, want [23s]", *waits)
		}
		if strings.Join(imp.keys, " ") != "inv:rows:1 inv:rows:1" {
			t.Fatalf("keys = %v, want the same key twice", imp.keys)
		}
	})

	t.Run("a cancelled context stops", func(t *testing.T) {
		quietImportRetries(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		imp := &scriptedImporter{answers: []error{connErr, nil}}
		s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
		if _, err := s.send(ctx, "rows", "1", rows, false, false); err == nil {
			t.Fatal("a cancelled import was retried to success")
		}
		if len(imp.keys) != 1 {
			t.Fatalf("%d attempts after cancellation, want 1", len(imp.keys))
		}
	})
}

// A phase-1 failure that outlasts the retries says how much landed and to
// re-run; a server row refusal names the file's row, not the chunk's index.
func TestImportHTTPSendPlanReportsTheCommittedPrefix(t *testing.T) {
	quietImportRetries(t)
	var buf bytes.Buffer
	importProgress = &buf
	rows := []*types.Issue{{ID: "im-1", Title: "a"}, {ID: "im-2", Title: "b"}, {ID: "im-3", Title: "c"}}
	plan := importChunkPlan{Rows: rows, Chunks: [][]*types.Issue{rows[:2], rows[2:]}}
	rowErr := &issueops.ImportRowError{Index: 0, IssueID: "im-3", Err: problem(400, "invalid_argument")}
	imp := &scriptedImporter{answers: []error{nil, rowErr}}
	s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
	_, err := s.sendPlan(context.Background(), plan, newImportChunkBudget("tester", "f.jsonl"))
	if err == nil {
		t.Fatal("sendPlan succeeded past a refused chunk")
	}
	for _, want := range []string{"import chunk 2/2 failed, 2 issues already committed", "re-run the import to resume", "row im-3 refused"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %q", err, want)
		}
	}
	if !strings.Contains(buf.String(), "bd import: 2/3 issues committed") {
		t.Errorf("progress = %q, want the committed prefix", buf.String())
	}
}

// A refusal of the import OPERATION — 403 without beads:issues.import, 401,
// or a gateway that does not route it — is not resumed by a re-run, so it does
// not say to re-run, and it does not name the wire operationId (design D7);
// it still unwraps to the problem, for the gateway hint (bts-xpw.3.9.57). Rows
// that landed before it are reported durable, with a re-run for once the
// refusal is resolved, and memories saved before chunk 1 are not "nothing was
// written". A transient failure that outlasts the retries keeps the resume
// advice.
func TestImportHTTPSendPlanRefusedOpIsNotResumeAdvice(t *testing.T) {
	quietImportRetries(t)
	rows := []*types.Issue{{ID: "im-1", Title: "a"}, {ID: "im-2", Title: "b"}, {ID: "im-3", Title: "c"}}
	plan := importChunkPlan{Rows: rows, Chunks: [][]*types.Issue{rows[:2], rows[2:]}}
	refusal := func(status int, code string) error {
		return &wire.ProblemError{Op: wire.OpImportIssues, ServerURL: "https://api.example.invalid/v0/projects/prj_1", Status: status, Code: code, Detail: "your role does not grant beads:issues.import"}
	}
	noRerun := []string{"re-run", "resume"}
	for _, tc := range []struct {
		name     string
		memories int
		answers  []error
		want     []string
		banned   []string
		reqs     int
	}{
		{"403 at chunk 1", 0, []error{refusal(http.StatusForbidden, "forbidden")},
			[]string{"the server refused bd import (nothing was written): bd serve at https://api.example.invalid/v0/projects/prj_1 answered 403 forbidden"}, noRerun, 1},
		{"401 at chunk 1", 0, []error{refusal(http.StatusUnauthorized, "unauthenticated")},
			[]string{"the server refused bd import (nothing was written)", "answered 401"}, noRerun, 1},
		{"op not routed", 0, []error{refusal(http.StatusNotFound, "not_found")},
			[]string{"the server refused bd import (nothing was written)", "answered 404"}, noRerun, 1},
		{"403 at chunk 1 after the file's memories were saved", 2, []error{refusal(http.StatusForbidden, "forbidden")},
			[]string{"the server refused bd import (no issue was written, but the file's memory records were saved)"},
			append([]string{"nothing was written"}, noRerun...), 1},
		{"403 after a committed chunk", 0, []error{nil, refusal(http.StatusForbidden, "forbidden")},
			[]string{"the server refused bd import (2 issues already committed before the refusal; committed rows are durable, and once the refusal is resolved, re-running the import finishes the rest"},
			[]string{"nothing was written", "re-run the import to resume"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imp := &scriptedImporter{answers: tc.answers}
			s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv", memoriesSaved: tc.memories}
			_, err := s.sendPlan(context.Background(), plan, newImportChunkBudget("tester", "f.jsonl"))
			if err == nil {
				t.Fatal("sendPlan succeeded past a refused import")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not say %q", err, want)
				}
			}
			for _, banned := range append([]string{wire.OpImportIssues}, tc.banned...) {
				if strings.Contains(err.Error(), banned) {
					t.Errorf("error %q says %q", err, banned)
				}
			}
			var prob *wire.ProblemError
			if !errors.As(err, &prob) {
				t.Errorf("error %q does not unwrap to the problem", err)
			}
			if len(imp.reqs) != tc.reqs {
				t.Errorf("%d requests, want %d (a refusal is not retried)", len(imp.reqs), tc.reqs)
			}
		})
	}

	// A transient failure that outlasts the retries keeps the resume advice,
	// still without the operationId.
	busy := []error{}
	for range importHTTPMaxRetries + 1 {
		busy = append(busy, refusal(http.StatusServiceUnavailable, "unavailable"))
	}
	imp := &scriptedImporter{answers: busy}
	s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
	_, err := s.sendPlan(context.Background(), plan, newImportChunkBudget("tester", "f.jsonl"))
	if err == nil || !strings.Contains(err.Error(), "re-run the import to resume") || strings.Contains(err.Error(), wire.OpImportIssues) {
		t.Errorf("after exhausted retries: err = %v, want the resume advice and no operationId", err)
	}

	// A refusal that names a row is about the row, not the operation.
	idx := 0
	rowRefusal := &wire.ProblemError{Op: wire.OpImportIssues, Status: http.StatusNotFound, Code: "not_found", ItemIndex: &idx}
	if _, refused := importOperationRefusal(rowRefusal); refused {
		t.Errorf("a row's refusal was read as the operation's")
	}
}

// The admission probe (bts-xpw.3.9.23) is ONE dry_run request carrying the
// first planned row, and a refusal of it is reported as nothing written —
// the caller writes the file's memories only after it returns nil.
func TestImportHTTPAdmissionProbe(t *testing.T) {
	quietImportRetries(t)
	rows := []*types.Issue{{ID: "im-1", Title: "a"}, {ID: "im-2", Title: "b"}, {ID: "im-3", Title: "c"}}
	plan := importChunkPlan{Rows: rows, Chunks: [][]*types.Issue{rows[:2], rows[2:]}}
	budget := newImportChunkBudget("tester", "f.jsonl")

	imp := &scriptedImporter{}
	s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
	if err := admitImportHTTP(context.Background(), s, plan, budget); err != nil {
		t.Fatalf("admitImportHTTP: %v", err)
	}
	if len(imp.reqs) != 1 {
		t.Fatalf("the probe sent %d requests, want 1", len(imp.reqs))
	}
	if r := imp.reqs[0]; !r.DryRun || r.ConflictSkip || len(r.Issues) != 1 || r.Issues[0].ID != "im-1" {
		t.Errorf("the probe sent dry_run=%v conflict_skip=%v %d rows; want one dry_run row, im-1", r.DryRun, r.ConflictSkip, len(r.Issues))
	}
	if imp.keys[0] != "inv:admit:1" {
		t.Errorf("the probe's Idempotency-Key = %q, want inv:admit:1", imp.keys[0])
	}

	// A 403 (no beads:issues.import) stops the import, saying nothing landed.
	imp = &scriptedImporter{answers: []error{problem(http.StatusForbidden, "forbidden")}}
	s = &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
	err := admitImportHTTP(context.Background(), s, plan, budget)
	var prob *wire.ProblemError
	if err == nil || !errors.As(err, &prob) || prob.Status != http.StatusForbidden {
		t.Fatalf("err = %v, want the 403 surfaced", err)
	}
	if !strings.Contains(err.Error(), "nothing was written, memories included") {
		t.Errorf("err = %q, want it to say nothing (memories included) was written", err)
	}
	if strings.Contains(err.Error(), wire.OpImportIssues) {
		t.Errorf("err = %q names the wire operationId", err)
	}
	if len(imp.reqs) != 1 {
		t.Errorf("a refused probe was sent %d times, want 1 (a 403 is not retried)", len(imp.reqs))
	}

	// A transient failure is retried like any chunk.
	imp = &scriptedImporter{answers: []error{problem(http.StatusServiceUnavailable, "busy"), nil}}
	s = &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
	if err := admitImportHTTP(context.Background(), s, plan, budget); err != nil || len(imp.reqs) != 2 {
		t.Errorf("after a 503: err = %v, %d requests; want the probe retried and admitted", err, len(imp.reqs))
	}

	// No issue rows to send: nothing to admit, nothing sent.
	imp = &scriptedImporter{}
	s = &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
	if err := admitImportHTTP(context.Background(), s, importChunkPlan{}, budget); err != nil || len(imp.reqs) != 0 {
		t.Errorf("an empty plan: err = %v, %d requests; want no probe", err, len(imp.reqs))
	}
}

func TestRefuseImportRowsHTTPChecksTheWholeFileFirst(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Hour)
	good := &types.Issue{ID: "im-1", Title: "fine", Status: types.StatusOpen, IssueType: types.TypeTask}
	open := func(issue types.Issue) *types.Issue {
		if issue.Status == "" {
			issue.Status = types.StatusOpen
		}
		if issue.IssueType == "" {
			issue.IssueType = types.TypeTask
		}
		return &issue
	}
	negative := -1
	for _, tc := range []struct {
		name string
		row  *types.Issue
		want string
	}{
		{"id-less", &types.Issue{Title: "no id"}, "has no id"},
		{"blank title", &types.Issue{ID: "im-9", Title: " "}, "issues[1].issue.title"},
		{"future timestamp", &types.Issue{ID: "im-9", Title: "x", UpdatedAt: now.Add(time.Hour)}, "issues[1].issue.updated_at"},
		{"label too long", &types.Issue{ID: "im-9", Title: "x", Labels: []string{strings.Repeat("l", 256)}}, "issues[1].issue.labels"},
		{"null comment", &types.Issue{ID: "im-9", Title: "x", Comments: []*types.Comment{nil}}, "null comment"},
		// A comment the server would stamp on write: a resent chunk or a
		// re-run would add it again, so it is refused like an id-less row.
		{"comment without created_at", open(types.Issue{ID: "im-9", Title: "x", Comments: []*types.Comment{
			{Author: "a", Text: "dated", CreatedAt: past}, {Author: "a", Text: "undated"},
		}}), "comment 1 has no created_at"},
		// The Importer role's content checks that need no workspace data.
		{"priority out of range", open(types.Issue{ID: "im-9", Title: "x", Priority: 7}), "priority must be between 0 and 4"},
		{"closed_at on an open row", open(types.Issue{ID: "im-9", Title: "x", ClosedAt: &past}), "non-closed issues cannot have closed_at"},
		{"closed_at on a custom-status row", open(types.Issue{ID: "im-9", Title: "x", Status: "review", ClosedAt: &past}), "non-closed issues cannot have closed_at"},
		{"metadata not JSON", open(types.Issue{ID: "im-9", Title: "x", Metadata: []byte(`{"a":`)}), "metadata must be valid JSON"},
		{"negative estimate", open(types.Issue{ID: "im-9", Title: "x", EstimatedMinutes: &negative}), "estimated_minutes cannot be negative"},
		// A U+0000 the edge refuses, by the member path it names
		// (bts-xpw.3.9.24): PostgreSQL text and jsonb cannot hold it, and
		// converted Jira/Linear data is where a stray one turns up.
		{"NUL in description", open(types.Issue{ID: "im-9", Title: "x", Description: "a\x00b"}), "issues[1].issue.description: `description` must not contain the NUL character"},
		{"NUL in comment text", open(types.Issue{ID: "im-9", Title: "x", Comments: []*types.Comment{
			{Author: "a", Text: "x\x00", CreatedAt: past},
		}}), "issues[1].issue.comments[0].text"},
		{"NUL in metadata", open(types.Issue{ID: "im-9", Title: "x", Metadata: []byte(`{"k":"a\u0000b"}`)}), "issues[1].issue.metadata.k"},
		{"NUL in dependency metadata", open(types.Issue{ID: "im-9", Title: "x", Dependencies: []*types.Dependency{
			{DependsOnID: "im-1", Type: types.DepBlocks, Metadata: `{"k":"\u0000"}`},
		}}), "issues[1].issue.dependencies[0].metadata"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := refuseImportRowsHTTP([]*types.Issue{good, tc.row}, nil, now)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "nothing was written") {
				t.Fatalf("err = %v, want one naming %q and saying nothing was written", err, tc.want)
			}
		})
	}

	// What only the workspace can judge is left to the server: a status or
	// type outside the built-in vocabulary may be one of its custom ones. A
	// closed row with no closed_at is given one by the role, so it passes too.
	passes := []*types.Issue{
		good,
		open(types.Issue{ID: "im-2", Title: "custom vocabulary", Status: "review", IssueType: "story"}),
		open(types.Issue{ID: "im-3", Title: "closed, no closed_at", Status: types.StatusClosed, UpdatedAt: past}),
		open(types.Issue{ID: "im-4", Title: "dated comment", Comments: []*types.Comment{{Author: "a", Text: "t", CreatedAt: past}}}),
	}
	if err := refuseImportRowsHTTP(passes, []memoryRecord{{Key: "k", Value: "v"}}, now); err != nil {
		t.Fatalf("a valid file was refused: %v", err)
	}

	// memories.remember stores no blank memory, and memories are written
	// before the first chunk: one is refused before anything is sent.
	err := refuseImportRowsHTTP([]*types.Issue{good}, []memoryRecord{{Key: "ok", Value: "v"}, {Key: "blank", Value: "  "}}, now)
	if err == nil || !strings.Contains(err.Error(), `memory "blank" has blank content`) || !strings.Contains(err.Error(), "nothing was written") {
		t.Fatalf("err = %v, want the blank memory refused before anything is written", err)
	}

	// memories.remember refuses a U+0000 in a memory as the import edge does
	// in a row: found before the first memory is written.
	for _, m := range []memoryRecord{{Key: "k\x00", Value: "v"}, {Key: "nul", Value: "a\x00b"}} {
		err := refuseImportRowsHTTP([]*types.Issue{good}, []memoryRecord{{Key: "ok", Value: "v"}, m}, now)
		if err == nil || !strings.Contains(err.Error(), "NUL character (U+0000)") || !strings.Contains(err.Error(), "nothing was written") {
			t.Fatalf("memory %q: err = %v, want the NUL refused before anything is written", m.Key, err)
		}
	}
}

// The classification lookup offers GetIssuesByIDs and nothing else: the
// unchanged-row fast path's bulk loaders are not served over HTTPS, and
// offering them would fail the import inside proveUnchangedImportRows.
func TestHTTPImportLookupHidesTheRelationLoaders(t *testing.T) {
	var lookup importIssueLookup = httpImportLookup{}
	if _, ok := lookup.(importRelationLookup); ok {
		t.Fatal("httpImportLookup satisfies importRelationLookup; the fast path is not served over HTTPS")
	}
}

// The `source` every request carries is the file's base name, cleaned into a
// value the operation admits (at most 255 characters, no control characters):
// an unusual file name must not refuse every chunk of an otherwise valid
// import, and the name is provenance only.
func TestImportHTTPSourceNameIsAValueTheServerAdmits(t *testing.T) {
	for _, tc := range []struct{ source, want string }{
		{"/tmp/backlog.jsonl", "backlog.jsonl"},
		{"stdin", "stdin"},
		{"/tmp/back\tlog\u2028.jsonl\n", "backlog.jsonl"},
		{"/tmp/" + strings.Repeat("\u00e9", 300), strings.Repeat("\u00e9", 255)},
	} {
		if got := importHTTPSourceName(tc.source); got != tc.want {
			t.Errorf("importHTTPSourceName(%q) = %q, want %q", tc.source, got, tc.want)
		}
	}
}

func TestImportInvocationIDsAreUnique(t *testing.T) {
	a, b := newImportInvocationID(), newImportInvocationID()
	if a == b || len(a) != 32 {
		t.Fatalf("invocation ids %q and %q: want two distinct 32-hex-digit ids", a, b)
	}
}

// The git-hook sync lane (importJSONLForSync, run after a pull, merge or branch
// checkout) never imports into an HTTPS workspace. The server is the source of
// truth there, as a configured sync.remote is, and now that `bd import` writes
// to it the lane would push the git-tracked export into the hosted rows on
// every pull: re-creating what was deleted on the server, re-sending the whole
// file each time. A local workspace given the same file still imports, which is
// what proves the stand-in bd records a call the lane makes.
func TestImportJSONLForSyncSkipsAnHTTPWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in bd is a POSIX shell script")
	}
	initConfigForTest(t)

	calls := filepath.Join(t.TempDir(), "calls")
	stub := filepath.Join(t.TempDir(), "bd")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho \"$@\" >> '"+calls+"'\n"), 0o755); err != nil { //nolint:gosec // G306: an executable test stand-in
		t.Fatal(err)
	}
	prevBinary := hookSubprocessBinary
	hookSubprocessBinary = func() string { return stub }
	t.Cleanup(func() { hookSubprocessBinary = prevBinary })

	for _, tc := range []struct {
		name       string
		backend    string
		wantImport bool
		noSidecar  bool
	}{
		{"a local workspace imports", configfile.BackendDolt, true, false},
		{"an http workspace does not", httpclient.Backend, false, false},
		{"an http workspace whose connection sidecar is unreadable does not either", httpclient.Backend, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(calls)
			root := t.TempDir()
			beadsDir := filepath.Join(root, ".beads")
			if err := os.MkdirAll(beadsDir, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := (&configfile.Config{Backend: tc.backend}).Save(beadsDir); err != nil {
				t.Fatalf("save metadata.json: %v", err)
			}
			if tc.backend == httpclient.Backend && !tc.noSidecar {
				base, err := url.Parse("https://api.example.test")
				if err != nil {
					t.Fatal(err)
				}
				if err := httpclient.SaveTarget(beadsDir, httpclient.Target{BaseURL: base}); err != nil {
					t.Fatalf("SaveTarget: %v", err)
				}
			}
			if err := os.WriteFile(filepath.Join(beadsDir, "issues.jsonl"), []byte(`{"id":"im-1","title":"from git"}`+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("BEADS_DIR", beadsDir)
			t.Chdir(root)

			stderr := captureHookStderr(t, func() { importJSONLForSync("post-merge") })

			_, err := os.Stat(calls)
			if ran := err == nil; ran != tc.wantImport {
				t.Fatalf("the sync lane ran bd import = %t, want %t (stderr: %s)", ran, tc.wantImport, stderr)
			}
			if !tc.wantImport && strings.Contains(stderr, "warning") {
				t.Errorf("an http workspace's skip printed %q; it is silent, like the sync.remote skip", stderr)
			}
		})
	}
}

// slowImporter times out every request carrying more than maxRows rows, the
// way a chunk slower than a bound on the path does, and records every request.
type slowImporter struct {
	maxRows int
	timeout error
	keys    []string
	reqs    []issueops.ImportBatchRequest
	refuse  map[string]error // by Idempotency-Key
	stale   map[string]bool  // row ids a phase-1 (not conflict_skip) request stale-rejects
	// retired are row ids a retaining sweep retired: a phase-1 request lists
	// them in RetiredIDs, a conflict_skip one skips them silently, and
	// neither writes them.
	retired map[string]bool
}

func (s *slowImporter) ImportBatch(ctx context.Context, req issueops.ImportBatchRequest) (issueops.ImportBatchResult, error) {
	key := wire.IdempotencyKeyFrom(ctx)
	s.keys = append(s.keys, key)
	s.reqs = append(s.reqs, req)
	if err := s.refuse[key]; err != nil {
		return issueops.ImportBatchResult{}, err
	}
	if len(req.Issues) > s.maxRows {
		return issueops.ImportBatchResult{}, s.timeout
	}
	var res issueops.ImportBatchResult
	for _, row := range req.Issues {
		if s.retired[row.ID] {
			if !req.ConflictSkip {
				res.RetiredIDs = append(res.RetiredIDs, row.ID)
			}
			continue
		}
		if s.stale[row.ID] && !req.ConflictSkip {
			res.StaleRejectedIDs = append(res.StaleRejectedIDs, row.ID)
			continue
		}
		res.Created++
	}
	return res, nil
}

// A row the server reports retired (a retaining sweep retired its id, so the
// import body skipped it) reaches the outcome the result is assembled from,
// through a chunk a timeout split into pieces too, so the run reports it
// retired and counts it out of Created, as the classic and proxied routes do.
func TestImportHTTPSendPlanReportsRetiredRows(t *testing.T) {
	quietImportRetries(t)
	rows := importRowsN(3)
	plan := importChunkPlan{Rows: rows, Chunks: [][]*types.Issue{rows}}
	imp := &slowImporter{maxRows: 1, timeout: clientTimeout(), retired: map[string]bool{"im-2": true}}
	s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
	out, err := s.sendPlan(context.Background(), plan, newImportChunkBudget("tester", "f.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := out.retired["im-2"]; !ok || len(out.retired) != 1 {
		t.Fatalf("retired = %v, want exactly im-2", out.retired)
	}
	result := assembleImportResult(rows, nil, importChangePlan{}, out.staleRejected, out.retired, out.skippedDependencies)
	if result.Created != 2 || strings.Join(result.RetiredIDs, " ") != "im-2" || strings.Join(result.ImportedIDs, " ") != "im-1 im-3" {
		t.Fatalf("result = created %d, imported %v, retired %v; want 2, [im-1 im-3], [im-2]", result.Created, result.ImportedIDs, result.RetiredIDs)
	}
}

// emptyImportReader answers every GetIssuesByIDs with no rows: every id the
// file names would be a create.
type emptyImportReader struct{}

func (emptyImportReader) GetIssuesByIDs(context.Context, []string) ([]*types.Issue, error) {
	return nil, nil
}

// The dry run previews a retired row as the run it previews treats it: the
// server's dry run lists it in retired_ids (the wire serves no tombstone read),
// and the classification takes that answer through its optional seam, so the
// row is reported retired instead of counted as a create.
func TestImportHTTPDryRunPreviewsRetiredRows(t *testing.T) {
	quietImportRetries(t)
	rows := importRowsN(3)
	imp := &slowImporter{maxRows: 10, retired: map[string]bool{"im-2": true}}
	s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
	retired, err := dryRunImportChunksHTTP(context.Background(), s, rows, newImportChunkBudget("tester", "f.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range imp.reqs {
		if !req.DryRun {
			t.Fatalf("the dry run sent a request without dry_run: %+v", req)
		}
	}
	lookup := httpDryRunLookup{httpImportLookup: httpImportLookup{reader: emptyImportReader{}}, retired: retired}
	for _, allowStale := range []bool{false, true} {
		classification, err := classifyDryRunImport(context.Background(), lookup, rows, allowStale)
		if err != nil {
			t.Fatal(err)
		}
		if classification.Created != 2 || strings.Join(classification.RetiredIDs, " ") != "im-2" {
			t.Fatalf("allowStale=%v: classification = created %d, retired %v; want 2 and [im-2]", allowStale, classification.Created, classification.RetiredIDs)
		}
	}
	// The dry-run lookup still hides the relation loaders httpImportLookup hides.
	var asLookup importIssueLookup = lookup
	if _, ok := asLookup.(importRelationLookup); ok {
		t.Fatal("httpDryRunLookup satisfies importRelationLookup; the fast path is not served over HTTPS")
	}
}

// importEdgeNames names each dependency the rows carry, "<from>-><to>", in
// order.
func importEdgeNames(rows []*types.Issue) []string {
	var out []string
	for _, row := range rows {
		for _, d := range row.Dependencies {
			out = append(out, row.ID+"->"+d.DependsOnID)
		}
	}
	return out
}

// clientTimeout is the error the wire client returns when its own
// http.Client.Timeout fires: a *wire.ConnectError over a net.Error timeout.
func clientTimeout() error {
	return &wire.ConnectError{Op: "importIssues", ServerURL: "https://x", Err: &url.Error{
		Op: "Post", URL: "https://x/v0/beads/issues:import", Err: timeoutNetErr{},
	}}
}

type timeoutNetErr struct{}

func (timeoutNetErr) Error() string {
	return "context deadline exceeded (Client.Timeout exceeded while awaiting headers)"
}
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return true }

// transportTimeout is a *wire.ConnectError over the transport's own
// *net.OpError timeout in the named phase ("dial", "proxyconnect", "read"), as
// the dialer or a connection reports it before the client's overall timeout
// fires (once that one fires, net/http replaces the chain with its own
// Client.Timeout error, which clientTimeout models).
func transportTimeout(op string) error {
	return &wire.ConnectError{Op: "importIssues", ServerURL: "https://x", Err: &url.Error{
		Op: "Post", URL: "https://x/v0/beads/issues:import", Err: &net.OpError{Op: op, Net: "tcp", Err: timeoutNetErr{}},
	}}
}

func importRowsN(n int) []*types.Issue {
	rows := make([]*types.Issue, n)
	for i := range rows {
		rows[i] = &types.Issue{ID: fmt.Sprintf("im-%d", i+1), Title: fmt.Sprintf("row %d", i+1)}
	}
	return rows
}

func TestImportRequestTimedOut(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"client timeout", context.Background(), clientTimeout(), true},
		{"deadline exceeded under the transport", context.Background(),
			&wire.ConnectError{Op: "importIssues", Err: fmt.Errorf("read body: %w", context.DeadlineExceeded)}, true},
		{"a proxy's 504", context.Background(), problem(504, ""), true},
		{"gateway 502 outcome_unknown (its upstream bound, or a lost answer)", context.Background(), problem(502, "outcome_unknown"), true},
		{"other 502", context.Background(), problem(502, "bad_gateway"), false},
		{"503", context.Background(), problem(503, "unavailable"), false},
		{"409 in flight", context.Background(), problem(409, importCodeKeyInFlight), false},
		{"connection reset", context.Background(), &wire.ConnectError{Op: "importIssues", Err: errors.New("connection reset by peer")}, false},
		{"the caller's own context ended", cancelled, clientTimeout(), false},
		{"a dial timeout: the request was never sent", context.Background(), transportTimeout("dial"), false},
		{"a timeout dialing a proxy: the request was never sent", context.Background(), transportTimeout("proxyconnect"), false},
		{"a read timeout after the request went out", context.Background(), transportTimeout("read"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := importRequestTimedOut(tc.ctx, tc.err); got != tc.want {
				t.Fatalf("importRequestTimedOut = %t, want %t", got, tc.want)
			}
		})
	}
}

// The wire client's own timeout, over a real socket, is the error
// importRequestTimedOut recognizes.
func TestImportRequestTimedOutRecognizesTheWireClientTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer srv.Close()
	defer close(release)
	base, _ := url.Parse(srv.URL)
	c, err := wire.New(base, nil, wire.Options{HTTPClient: &http.Client{Timeout: 50 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	err = c.Do(context.Background(), wire.Request{Op: "importIssues", Method: http.MethodPost, Path: "/v0/beads/issues:import", Body: map[string]any{}}, nil)
	if err == nil {
		t.Fatal("a request past the client timeout succeeded")
	}
	if !importRequestTimedOut(context.Background(), err) {
		t.Fatalf("importRequestTimedOut(%v) = false, want the client timeout recognized", err)
	}
}

// A timeout CONNECTING, through the real wire client (which reports a write's
// transport timeout as one awaiting headers): the request was never sent, so
// its size is not why it failed. A multi-row request keeps the bounded retry
// at its size, under its own key — splitting it would shrink the rest of the
// run's budget because the network blinked.
func TestImportHTTPDialTimeoutIsRetriedNotSplit(t *testing.T) {
	quietImportRetries(t)
	transport := &http.Transport{DialContext: func(_ context.Context, network, _ string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: network, Err: timeoutNetErr{}}
	}}
	base, _ := url.Parse("https://beads.invalid")
	c, err := wire.New(base, nil, wire.Options{HTTPClient: &http.Client{Timeout: time.Minute, Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	dialErr := c.Do(context.Background(), wire.Request{Op: "importIssues", Method: http.MethodPost, Path: "/v0/beads/issues:import", Body: map[string]any{}}, nil)
	var connErr *wire.ConnectError
	var netErr net.Error
	if !errors.As(dialErr, &connErr) || !errors.As(dialErr, &netErr) || !netErr.Timeout() {
		t.Fatalf("a dial that timed out = %v; want a *wire.ConnectError reporting a timeout", dialErr)
	}
	if importRequestTimedOut(context.Background(), dialErr) {
		t.Fatalf("importRequestTimedOut(%v) = true; a request that was never sent is not a slow chunk", dialErr)
	}

	imp := &scriptedImporter{answers: []error{dialErr, nil}}
	s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
	if _, err := s.send(context.Background(), "rows", "1", importRowsN(2), false, false); err != nil {
		t.Fatalf("a two-row request whose dial timed out was not retried: %v", err)
	}
	if got := strings.Join(imp.keys, " "); got != "inv:rows:1 inv:rows:1" {
		t.Fatalf("keys = %s; want the same request re-sent under its own key, not split", got)
	}
}

// A multi-row request that times out is handed back for splitting at once,
// never re-sent whole; a one-row request cannot shrink and keeps the retries.
func TestImportHTTPSendDoesNotResendATimedOutChunkWhole(t *testing.T) {
	for _, timeout := range []error{clientTimeout(), problem(504, ""), problem(502, "outcome_unknown")} {
		quietImportRetries(t)
		imp := &scriptedImporter{answers: []error{timeout, nil}}
		s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
		_, err := s.send(context.Background(), "rows", "1", importRowsN(2), false, false)
		var slow *importChunkTimeoutError
		if !errors.As(err, &slow) || len(imp.keys) != 1 {
			t.Fatalf("%v: err = %v after %d attempts; want one attempt and an importChunkTimeoutError", timeout, err, len(imp.keys))
		}

		imp = &scriptedImporter{answers: []error{timeout, nil}}
		s = &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
		if _, err := s.send(context.Background(), "rows", "1", importRowsN(1), false, false); err != nil {
			t.Fatalf("%v: a one-row request was not retried: %v", timeout, err)
		}
		if len(imp.keys) != 2 {
			t.Fatalf("%v: %d attempts for a one-row request, want 2", timeout, len(imp.keys))
		}
	}
}

// bts-xpw.3.9.21: a chunk slower than a bound on the path is split in halves,
// recursively, until it lands; the smaller budget sticks, so later chunks are
// cut up front instead of each timing out once.
func TestImportHTTPSendChunkSplitsATimedOutChunk(t *testing.T) {
	quietImportRetries(t)
	imp := &slowImporter{maxRows: 2, timeout: clientTimeout()}
	s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
	s.adoptBudget(newImportChunkBudget("tester", "f.jsonl"))

	rows := importRowsN(8)
	res, landed, err := s.sendChunk(context.Background(), "rows", "1", rows, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Created != 8 || landed != 8 {
		t.Fatalf("created %d, landed %d; want 8 and 8", res.Created, landed)
	}
	// 8 rows time out, then their first 4; every piece of 2 fits, and the
	// rest of the chunk is cut to the shrunk budget before it is sent.
	want := "inv:rows:1 inv:rows:1.1 inv:rows:1.1.1 inv:rows:1.1.2 inv:rows:1.2 inv:rows:1.3"
	if got := strings.Join(imp.keys, " "); got != want {
		t.Fatalf("keys =\n  %s\nwant\n  %s", got, want)
	}
	if s.cur.Rows != 2 {
		t.Fatalf("budget rows after two splits = %d, want 2", s.cur.Rows)
	}

	// The next chunk is cut to the shrunk budget before it is sent.
	imp.keys = nil
	if _, _, err := s.sendChunk(context.Background(), "rows", "2", importRowsN(4), false, false); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(imp.keys, " "); got != "inv:rows:2.1 inv:rows:2.2" {
		t.Fatalf("keys after the shrink = %s, want the next chunk cut up front", got)
	}
}

// The byte half of the shrink: a chunk under the row cap but slow for its
// bytes is re-cut by bytes, and every piece is under half the timed-out
// request's row bytes.
func TestImportHTTPShrinkBudgetHalvesRowsAndBytes(t *testing.T) {
	budget := newImportChunkBudget("tester", "f.jsonl")
	s := &importHTTPSender{cur: budget}
	piece := importRowsN(10)
	for _, row := range piece {
		row.Description = strings.Repeat("d", 10_000)
	}
	sizes, err := importRowSizes(piece)
	if err != nil {
		t.Fatal(err)
	}
	rowBytes := 0
	for _, size := range sizes {
		rowBytes += size + 1
	}
	s.shrinkBudget(piece)
	if s.cur.Rows != 5 || s.cur.Bytes != budget.Envelope+rowBytes/2 {
		t.Fatalf("shrunk budget = %+v; want 5 rows and %d bytes", s.cur, budget.Envelope+rowBytes/2)
	}
	if s.cur.Envelope != budget.Envelope {
		t.Fatalf("the envelope changed: %d, want %d", s.cur.Envelope, budget.Envelope)
	}
	// Shrinking never grows the budget back.
	s.shrinkBudget(importRowsN(400))
	if s.cur.Rows != 5 {
		t.Fatalf("a later shrink over a larger piece raised the row budget to %d", s.cur.Rows)
	}
}

// Splitting a phase-1 chunk moves an edge into a later piece to the
// deferred-edge pass — it would otherwise reach a row that is not written yet
// and be dropped — and leaves the plan's rows untouched.
func TestImportHTTPSplitDefersEdgesIntoALaterPiece(t *testing.T) {
	quietImportRetries(t)
	rows := importRowsN(4)
	// im-1 relates to im-4 (a later piece once split) and to im-2 (the same
	// piece), and to a row outside the import.
	rows[0].Dependencies = []*types.Dependency{
		{IssueID: "im-1", DependsOnID: "im-4", Type: types.DepRelated},
		{IssueID: "im-1", DependsOnID: "im-2", Type: types.DepRelated},
		{IssueID: "im-1", DependsOnID: "other-9", Type: types.DepRelated},
	}
	plan := importChunkPlan{Rows: rows, Chunks: [][]*types.Issue{rows}}
	imp := &slowImporter{maxRows: 2, timeout: problem(502, "outcome_unknown")}
	s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
	if _, err := s.sendPlan(context.Background(), plan, newImportChunkBudget("tester", "f.jsonl")); err != nil {
		t.Fatal(err)
	}
	depsOf := func(issue *types.Issue) string {
		var out []string
		for _, d := range issue.Dependencies {
			out = append(out, d.DependsOnID)
		}
		return strings.Join(out, ",")
	}
	inImport := map[string]bool{"im-1": true, "im-2": true, "im-3": true, "im-4": true}
	written := map[string]bool{}
	wired := map[string]bool{}
	sawEdgesPass := false
	for i, req := range imp.reqs {
		key := imp.keys[i]
		switch {
		case strings.HasPrefix(key, "inv:edges:"):
			sawEdgesPass = true
			if !req.ConflictSkip {
				t.Fatalf("%s: the deferred pass was sent without conflict_skip", key)
			}
		case len(req.Issues) > 2:
			continue // the request that timed out
		}
		for _, row := range req.Issues {
			written[row.ID] = true
		}
		for _, row := range req.Issues {
			for _, d := range row.Dependencies {
				if inImport[d.DependsOnID] && !written[d.DependsOnID] {
					t.Fatalf("%s carries %s -> %s before %s is written", key, row.ID, d.DependsOnID, d.DependsOnID)
				}
				wired[row.ID+"->"+d.DependsOnID] = true
			}
		}
	}
	if !sawEdgesPass {
		t.Fatalf("keys = %v: no deferred-edge pass", imp.keys)
	}
	for _, edge := range []string{"im-1->im-4", "im-1->im-2", "im-1->other-9"} {
		if !wired[edge] {
			t.Errorf("edge %s was never sent (sent: %v)", edge, wired)
		}
	}
	if depsOf(rows[0]) != "im-4,im-2,other-9" {
		t.Fatalf("the plan's row was modified: [%s]", depsOf(rows[0]))
	}
}

// A split's deferred edges fold into the plan's own, one edges-only row per
// id, without modifying either.
func TestMergeDeferredImportEdges(t *testing.T) {
	a := &types.Issue{ID: "im-1"}
	b := &types.Issue{ID: "im-2"}
	d := func(to string) *types.Dependency { return &types.Dependency{DependsOnID: to, Type: types.DepRelated} }
	planned := []deferredImportEdges{{issue: a, deps: []*types.Dependency{d("x")}}, {issue: b, deps: []*types.Dependency{d("y")}}}
	split := []deferredImportEdges{{issue: &types.Issue{ID: "im-1"}, deps: []*types.Dependency{d("z")}}, {issue: &types.Issue{ID: "im-3"}, deps: []*types.Dependency{d("w")}}}
	merged := mergeDeferredImportEdges(planned, split)
	if len(merged) != 3 || merged[0].issue != a || len(merged[0].deps) != 2 || merged[0].deps[1].DependsOnID != "z" || merged[2].issue.ID != "im-3" {
		t.Fatalf("merged = %+v", merged)
	}
	if len(planned[0].deps) != 1 {
		t.Fatal("the plan's deferred edges were modified")
	}
	if got := mergeDeferredImportEdges(planned, nil); len(got) != 2 {
		t.Fatalf("no split: %d entries, want the plan's 2", len(got))
	}
}

// A refusal from a piece names the piece's row, and the committed count
// includes the pieces that landed before it.
func TestImportHTTPSplitAttributesARefusalToItsRow(t *testing.T) {
	quietImportRetries(t)
	rows := importRowsN(4)
	plan := importChunkPlan{Rows: rows, Chunks: [][]*types.Issue{rows}}
	imp := &slowImporter{maxRows: 2, timeout: problem(504, ""), refuse: map[string]error{
		"inv:rows:1.2": &issueops.ImportRowError{Index: 1, IssueID: "im-4", Err: problem(400, "invalid_argument")},
	}}
	s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
	_, err := s.sendPlan(context.Background(), plan, newImportChunkBudget("tester", "f.jsonl"))
	if err == nil {
		t.Fatal("sendPlan succeeded past a refused piece")
	}
	for _, want := range []string{"import chunk 1/1 failed, 2 issues already committed", "row im-4 refused"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %q", err, want)
		}
	}
}

// A row phase 1 stale-rejected keeps its edges out (bd-578h9.8), the ones a
// split deferred from it included; another row's split-deferred edges land.
func TestImportHTTPSplitKeepsAStaleRowsDeferredEdgesOut(t *testing.T) {
	quietImportRetries(t)
	rows := importRowsN(4)
	rows[0].Dependencies = []*types.Dependency{{IssueID: "im-1", DependsOnID: "im-4", Type: types.DepRelated}}
	rows[1].Dependencies = []*types.Dependency{{IssueID: "im-2", DependsOnID: "im-3", Type: types.DepRelated}}
	plan := importChunkPlan{Rows: rows, Chunks: [][]*types.Issue{rows}}
	imp := &slowImporter{maxRows: 1, timeout: clientTimeout(), stale: map[string]bool{"im-1": true}}
	s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
	out, err := s.sendPlan(context.Background(), plan, newImportChunkBudget("tester", "f.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := out.staleRejected["im-1"]; !ok {
		t.Fatalf("stale-rejected = %v, want im-1", out.staleRejected)
	}
	var deferred []string
	for i, req := range imp.reqs {
		if strings.HasPrefix(imp.keys[i], "inv:edges:") {
			deferred = append(deferred, importEdgeNames(req.Issues)...)
		}
	}
	if got := strings.Join(deferred, " "); got != "im-2->im-3" {
		t.Fatalf("the deferred-edge pass sent [%s], want only im-2->im-3 (keys %v)", got, imp.keys)
	}
}

// Once a timeout shrank the budget, the conflict_skip passes are cut to it up
// front too — and only cut: every row exists by then, so nothing is deferred
// and no row is copied or narrowed.
func TestImportHTTPShrunkBudgetRecutsTheConflictSkipPasses(t *testing.T) {
	quietImportRetries(t)
	rows := importRowsN(4)
	fragments := importRowsN(4)
	for _, f := range fragments {
		f.Labels = []string{"continued"}
		f.Dependencies = []*types.Dependency{{IssueID: f.ID, DependsOnID: "im-4", Type: types.DepRelated}}
	}
	plan := importChunkPlan{Rows: rows, Chunks: [][]*types.Issue{rows}, Continuations: fragments}
	imp := &slowImporter{maxRows: 2, timeout: problem(504, "")}
	s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
	if _, err := s.sendPlan(context.Background(), plan, newImportChunkBudget("tester", "f.jsonl")); err != nil {
		t.Fatal(err)
	}
	// The pass was planned as ONE request under the plan's budget; under the
	// shrunk one it is sent as pieces, none of which times out.
	var fragmentKeys []string
	sentFragments := 0
	for i, req := range imp.reqs {
		key := imp.keys[i]
		if !strings.HasPrefix(key, "inv:fragments:") {
			continue
		}
		fragmentKeys = append(fragmentKeys, key)
		if !req.ConflictSkip {
			t.Fatalf("%s was sent without conflict_skip", key)
		}
		if !strings.HasPrefix(key, "inv:fragments:1.") || len(req.Issues) > s.cur.Rows || len(req.Issues) > imp.maxRows {
			t.Fatalf("fragment request %s carries %d rows; want a piece cut to the shrunk budget (%d rows) up front", key, len(req.Issues), s.cur.Rows)
		}
		sentFragments += len(req.Issues)
	}
	if len(fragmentKeys) < 2 || sentFragments != len(fragments) {
		t.Fatalf("fragment requests %v carried %d of %d fragments", fragmentKeys, sentFragments, len(fragments))
	}
	if len(s.splitDeferred) != 0 {
		t.Fatalf("a conflict_skip pass deferred %d edge sets", len(s.splitDeferred))
	}
	for _, f := range fragments {
		if len(f.Dependencies) != 1 {
			t.Fatalf("fragment %s was narrowed to %d dependencies", f.ID, len(f.Dependencies))
		}
	}
}

// Splitting a PLANNED chunk keeps the planner's placement rule: a readiness
// edge of a non-cycle row rides inline with its row (the pieces are a monotone
// cut of the planner's order), no edge reaches a row before that row is
// written, every edge lands once, and a key always names the same rows.
func TestImportHTTPSplitOfAPlannedChunkKeepsReadinessEdgesInline(t *testing.T) {
	quietImportRetries(t)
	const n = 40
	var issues []*types.Issue
	for i := 1; i <= n; i++ {
		issue := &types.Issue{ID: fmt.Sprintf("im-%d", i), Title: fmt.Sprintf("row %d", i)}
		// Acyclic readiness edges, all onto LATER file rows, so the planner
		// reorders; a related edge back onto an earlier file row, which a cut
		// may defer.
		dep := func(to int, typ types.DependencyType) {
			issue.Dependencies = append(issue.Dependencies, &types.Dependency{IssueID: issue.ID, DependsOnID: fmt.Sprintf("im-%d", to), Type: typ})
		}
		if i+7 <= n {
			dep(i+7, types.DepBlocks)
		}
		if i+11 <= n {
			dep(i+11, types.DepParentChild)
		}
		if i > 4 {
			dep(i-4, types.DepRelated)
		}
		issues = append(issues, issue)
	}
	budget := newImportChunkBudget("tester", "f.jsonl")
	plan, err := planImportChunks(issues, budget)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Chunks) != 1 || len(plan.Deferred) != 0 {
		t.Fatalf("plan: %d chunks, %d deferred; want one chunk and nothing deferred", len(plan.Chunks), len(plan.Deferred))
	}
	imp := &slowImporter{maxRows: 3, timeout: clientTimeout()}
	s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
	if _, err := s.sendPlan(context.Background(), plan, budget); err != nil {
		t.Fatal(err)
	}
	written := map[string]bool{}
	sent := map[string]int{}
	rowsOf := map[string]string{}
	for i, req := range imp.reqs {
		key := imp.keys[i]
		var ids []string
		for _, row := range req.Issues {
			ids = append(ids, row.ID)
		}
		if prev, seen := rowsOf[key]; seen && prev != strings.Join(ids, ",") {
			t.Fatalf("key %s named rows %s, then %s", key, prev, strings.Join(ids, ","))
		}
		rowsOf[key] = strings.Join(ids, ",")
		if len(req.Issues) > imp.maxRows {
			continue // timed out: nothing landed
		}
		for _, row := range req.Issues {
			written[row.ID] = true
		}
		for _, row := range req.Issues {
			for _, d := range row.Dependencies {
				if !written[d.DependsOnID] {
					t.Fatalf("%s carries %s -> %s before %s is written", key, row.ID, d.DependsOnID, d.DependsOnID)
				}
				if d.Type.AffectsReadyWork() && strings.HasPrefix(key, "inv:edges:") {
					t.Errorf("%s: readiness edge %s -> %s (%s) was deferred", key, row.ID, d.DependsOnID, d.Type)
				}
				sent[row.ID+"->"+d.DependsOnID]++
			}
		}
	}
	for _, edge := range importEdgeNames(issues) {
		if sent[edge] != 1 {
			t.Errorf("edge %s landed %d times, want once", edge, sent[edge])
		}
	}
	if s.cur.Rows > imp.maxRows {
		t.Fatalf("budget rows = %d after the splits, want at most %d", s.cur.Rows, imp.maxRows)
	}
}

// The worst case — every request of more than one row times out — still
// lands, one row per request, in fewer than two requests per row, and every
// key stays one the gateway admits (at most 255 visible ASCII bytes).
func TestImportHTTPSplitDownToOneRowPerRequestLands(t *testing.T) {
	quietImportRetries(t)
	const n = 1000
	imp := &slowImporter{maxRows: 1, timeout: clientTimeout()}
	s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: newImportInvocationID()}
	s.adoptBudget(newImportChunkBudget("tester", "f.jsonl"))
	res, landed, err := s.sendChunk(context.Background(), "dryrun-fragments", "999", importRowsN(n), true, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Created != n || landed != n {
		t.Fatalf("created %d, landed %d; want %d and %d", res.Created, landed, n, n)
	}
	if len(imp.keys) >= 2*n {
		t.Fatalf("%d requests for %d rows", len(imp.keys), n)
	}
	for _, key := range imp.keys {
		if len(key) > 255 || strings.IndexFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e }) >= 0 {
			t.Fatalf("key %q is not 1 to 255 visible ASCII bytes", key)
		}
	}
}

// TestImportHTTPPrintsTheGateways403Verbatim: the hosted gateway refuses a key
// without beads:issues.import with a 403 whose detail is "your role does not
// allow importIssues". Every phase that can meet it — the dry run, the
// admission probe before any memory is written, and a phase-1 chunk — reports
// that detail exactly as the gateway wrote it (the operationId is stripped
// only from the client's own "importIssues: bd serve at" prefix), says what
// was written, and is not retried.
func TestImportHTTPPrintsTheGateways403Verbatim(t *testing.T) {
	quietImportRetries(t)
	const detail = "your role does not allow importIssues"
	refusal := func() error {
		return &wire.ProblemError{Op: wire.OpImportIssues, ServerURL: "https://works.example.test/v0/projects/prj_1", Status: http.StatusForbidden, Code: "forbidden", Detail: detail}
	}
	rows := []*types.Issue{{ID: "im-1", Title: "a"}, {ID: "im-2", Title: "b"}}
	budget := newImportChunkBudget("tester", "f.jsonl")
	plan := importChunkPlan{Rows: rows, Chunks: [][]*types.Issue{rows}}

	for _, tc := range []struct {
		name    string
		run     func(s *importHTTPSender) error
		written string
	}{
		{"dry run", func(s *importHTTPSender) error {
			_, err := dryRunImportChunksHTTP(context.Background(), s, rows, budget)
			return err
		}, "nothing was written"},
		{"admission probe", func(s *importHTTPSender) error {
			return admitImportHTTP(context.Background(), s, plan, budget)
		}, "nothing was written, memories included"},
		{"phase-1 chunk", func(s *importHTTPSender) error {
			_, err := s.sendPlan(context.Background(), plan, budget)
			return err
		}, "nothing was written"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imp := &scriptedImporter{answers: []error{refusal()}}
			s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
			err := tc.run(s)
			if err == nil {
				t.Fatal("the refused import succeeded")
			}
			want := "the server refused bd import (" + tc.written + "): bd serve at https://works.example.test/v0/projects/prj_1 answered 403 forbidden: " + detail
			if err.Error() != want {
				t.Errorf("error =\n  %q\nwant\n  %q", err, want)
			}
			if len(imp.reqs) != 1 {
				t.Errorf("%d requests, want 1: a 403 is not retried", len(imp.reqs))
			}
		})
	}
}
