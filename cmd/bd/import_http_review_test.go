package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/memoryops"
)

// TestImportHTTPSendsAllowStaleAsAsked: every request carries --allow-stale as
// the user gave it, never forced on.
func TestImportHTTPSendsAllowStaleAsAsked(t *testing.T) {
	quietImportRetries(t)
	rows := []*types.Issue{{ID: "im-1", Title: "a"}}
	for _, allow := range []bool{false, true} {
		prev := importAllowStale
		importAllowStale = allow
		imp := &scriptedImporter{}
		s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
		_, err := s.send(context.Background(), "rows", "1", rows, false, false)
		importAllowStale = prev
		if err != nil {
			t.Fatalf("send: %v", err)
		}
		if got := imp.reqs[0].AllowStale; got != allow {
			t.Errorf("--allow-stale=%t: the request carried AllowStale=%t", allow, got)
		}
	}
}

// TestImportHTTPDryRunSendsTheContinuationFragments: a --dry-run of a row too
// large for one request has the server validate its continuation fragments
// too, not only the base row.
func TestImportHTTPDryRunSendsTheContinuationFragments(t *testing.T) {
	quietImportRetries(t)
	budget := testImportBudget(importHTTPChunkBytesMin, importHTTPChunkRowsMax)
	at := time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC)
	huge := plannerRow("bd-huge", 2000)
	for i := range 200 {
		huge.Comments = append(huge.Comments, &types.Comment{
			ID: fmt.Sprintf("c-%d", i), IssueID: "bd-huge", Author: "a", Text: strings.Repeat("x", 900), CreatedAt: at,
		})
	}
	imp := &scriptedImporter{}
	s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
	if _, err := dryRunImportChunksHTTP(context.Background(), s, []*types.Issue{huge}, budget); err != nil {
		t.Fatalf("dryRunImportChunksHTTP: %v", err)
	}
	fragments := 0
	for i, key := range imp.keys {
		if !imp.reqs[i].DryRun {
			t.Errorf("request %s was not a dry run", key)
		}
		if strings.Contains(key, ":dryrun-fragments:") {
			fragments++
			if !imp.reqs[i].ConflictSkip {
				t.Errorf("fragment request %s was not conflict_skip", key)
			}
		}
	}
	if fragments == 0 {
		t.Errorf("the dry run sent no continuation fragment (keys %v)", imp.keys)
	}
}

// TestImportHTTPMissingTokenIsARefusalNotResumeAdvice: a server that does not
// advertise issues.import is refused before the dial; the report says what
// was written and never says to re-run.
func TestImportHTTPMissingTokenIsARefusalNotResumeAdvice(t *testing.T) {
	quietImportRetries(t)
	capErr := &wire.CapabilityError{Op: wire.OpImportIssues, Capability: "issues.import", ServerURL: "https://x.test", BdVersion: "1.0.0"}
	rows := []*types.Issue{{ID: "im-1", Title: "a"}, {ID: "im-2", Title: "b"}}
	plan := importChunkPlan{Rows: rows, Chunks: [][]*types.Issue{rows}}
	imp := &scriptedImporter{answers: []error{capErr}}
	s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv"}
	_, err := s.sendPlan(context.Background(), plan, newImportChunkBudget("tester", "f.jsonl"))
	if err == nil {
		t.Fatal("sendPlan succeeded")
	}
	if !strings.Contains(err.Error(), "the server refused bd import (nothing was written)") || !strings.Contains(err.Error(), "issues.import") {
		t.Errorf("error %q, want the refusal naming issues.import", err)
	}
	if strings.Contains(err.Error(), "re-run") {
		t.Errorf("error %q gives re-run advice for a missing capability", err)
	}
	if !errors.As(err, new(*wire.CapabilityError)) {
		t.Errorf("error %q does not unwrap to the capability error", err)
	}
	if len(imp.reqs) != 1 {
		t.Errorf("%d attempts, want 1 (a refusal is not retried)", len(imp.reqs))
	}
}

// TestImportHTTPPartialFailureNamesTheCommittedRows: a failure after some rows
// landed names them (from the caller's own file) and says the order they land
// in and that a re-run converges; saved memories are mentioned too.
func TestImportHTTPPartialFailureNamesTheCommittedRows(t *testing.T) {
	quietImportRetries(t)
	rows := []*types.Issue{{ID: "im-1", Title: "a"}, {ID: "im-2", Title: "b"}, {ID: "im-3", Title: "c"}}
	plan := importChunkPlan{Rows: rows, Chunks: [][]*types.Issue{rows[:2], rows[2:]}}
	imp := &scriptedImporter{answers: []error{nil, problem(500, "internal")}}
	s := &importHTTPSender{importer: imp, actor: "tester", source: "f.jsonl", invocation: "inv", memoriesSaved: 2}
	_, err := s.sendPlan(context.Background(), plan, newImportChunkBudget("tester", "f.jsonl"))
	if err == nil {
		t.Fatal("sendPlan succeeded")
	}
	for _, want := range []string{"2 issues already committed (im-1, im-2)", "dependency order", "it converges", "2 memory records were saved"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not say %q", err, want)
		}
	}
	if strings.HasPrefix(err.Error(), "import failed:") {
		t.Errorf("error %q carries the doubled prefix", err)
	}

	ids := make([]string, 12)
	for i := range ids {
		ids[i] = fmt.Sprintf("x-%d", i)
	}
	if got := describeLandedImportIDs(ids); !strings.Contains(got, "x-9 and 2 more") || strings.Contains(got, "x-10") {
		t.Errorf("describeLandedImportIDs(12 ids) = %q, want the first 10 and a count", got)
	}
}

// flakyMemories fails Remember with the scripted errors, then succeeds.
type flakyMemories struct {
	memoryops.Memories
	answers []error
	calls   int
}

func (m *flakyMemories) Remember(context.Context, memoryops.RememberRequest) (memoryops.RememberResult, error) {
	m.calls++
	if len(m.answers) > 0 {
		err := m.answers[0]
		m.answers = m.answers[1:]
		if err != nil {
			return memoryops.RememberResult{}, err
		}
	}
	return memoryops.RememberResult{}, nil
}

// TestImportHTTPMemoryWritesRetryLikeChunks: a memory write gets the bounded
// retry a chunk gets, and a refusal is not retried.
func TestImportHTTPMemoryWritesRetryLikeChunks(t *testing.T) {
	quietImportRetries(t)
	m := &flakyMemories{answers: []error{problem(503, "busy"), &wire.ConnectError{Op: "rememberMemory", Err: errors.New("reset")}}}
	if err := rememberImportMemoryHTTP(context.Background(), m, memoryRecord{Key: "k", Value: "v"}); err != nil {
		t.Fatalf("rememberImportMemoryHTTP after two transient failures: %v", err)
	}
	if m.calls != 3 {
		t.Errorf("%d attempts, want 3", m.calls)
	}
	refused := &flakyMemories{answers: []error{problem(http.StatusForbidden, "forbidden")}}
	if err := rememberImportMemoryHTTP(context.Background(), refused, memoryRecord{Key: "k", Value: "v"}); err == nil || refused.calls != 1 {
		t.Errorf("a 403 memory write: err=%v after %d attempts, want the refusal after 1", err, refused.calls)
	}
	var busy []error
	for range importHTTPMaxRetries + 2 {
		busy = append(busy, problem(503, "busy"))
	}
	bounded := &flakyMemories{answers: busy}
	if err := rememberImportMemoryHTTP(context.Background(), bounded, memoryRecord{Key: "k", Value: "v"}); err == nil || bounded.calls != importHTTPMaxRetries+1 {
		t.Errorf("an always-busy memory write: err=%v after %d attempts, want a failure after %d", err, bounded.calls, importHTTPMaxRetries+1)
	}
}

// TestRefuseImportRowsHTTPRefusesABlankMemoryKey: a whitespace-only key is
// refused before anything is written.
func TestRefuseImportRowsHTTPRefusesABlankMemoryKey(t *testing.T) {
	err := refuseImportRowsHTTP(nil, []memoryRecord{{Key: "ok", Value: "v"}, {Key: "  \t", Value: "v"}}, time.Now())
	if err == nil || !strings.Contains(err.Error(), "blank key") || !strings.Contains(err.Error(), "nothing was written") {
		t.Errorf("refuseImportRowsHTTP with a blank key = %v, want the blank-key refusal", err)
	}
}

// TestImportRowTooLargeAdviceStopsAtTheCeiling: raising the hidden budget is
// suggested only when it could help; a row over the 1 MiB ceiling is told to
// shrink.
func TestImportRowTooLargeAdviceStopsAtTheCeiling(t *testing.T) {
	t.Setenv(importHTTPChunkBytesEnv, "")
	fits := &importRowTooLargeError{ID: "a", What: "the row", Bytes: 900 << 10, Limit: 700 << 10}
	if !strings.Contains(fits.Error(), importHTTPChunkBytesEnv) {
		t.Errorf("a row that would fit under the ceiling: %q, want the override advice", fits.Error())
	}
	over := &importRowTooLargeError{ID: "b", What: "the row", Bytes: 2 << 20, Limit: 700 << 10}
	if strings.Contains(over.Error(), importHTTPChunkBytesEnv) || !strings.Contains(over.Error(), "shorten it") {
		t.Errorf("a row over the 1 MiB ceiling: %q, want no override advice", over.Error())
	}
}
