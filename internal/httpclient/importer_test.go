// Contributed by gascity from bd-enterprise (internal/httpclient/ent_importer_test.go@b5794e35)
// to OSS beads under the MIT license.
package httpclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpapi/spec"
	"github.com/steveyegge/beads/internal/httpclient/encode"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

func importRole(t *testing.T, w *stubWire) issueops.Importer {
	t.Helper()
	importer, err := stubStore(t, w).Importer()
	if err != nil {
		t.Fatalf("Importer(): %v", err)
	}
	return importer
}

func importRow(id string) *types.Issue {
	return &types.Issue{ID: id, Title: "row " + id, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask}
}

// importRequest is the request shape `bd import` over HTTPS sends: prefix
// validation off (the only mode the operation has), no memories, no prefix
// sync.
func importRequest(rows ...*types.Issue) issueops.ImportBatchRequest {
	return issueops.ImportBatchRequest{Actor: "importer", Issues: rows, SkipPrefixValidation: true, Source: "file.jsonl"}
}

// TestImportBatchRefusesEveryMemberTheWireExcludes pins the three W- rows: each
// member the operation does not publish fails the call WITHOUT dialing.
func TestImportBatchRefusesEveryMemberTheWireExcludes(t *testing.T) {
	for row, mutate := range map[string]func(*issueops.ImportBatchRequest){
		"W-ImportBatchRequest.Memories": func(r *issueops.ImportBatchRequest) {
			r.Memories = []issueops.ImportMemory{{Key: "kv.memory.a", Value: "v"}}
		},
		"W-ImportBatchRequest.SyncIssuePrefix": func(r *issueops.ImportBatchRequest) {
			r.SyncIssuePrefix = "acme"
		},
		"W-ImportBatchRequest.SkipPrefixValidation": func(r *issueops.ImportBatchRequest) {
			r.SkipPrefixValidation = false
		},
	} {
		t.Run(row, func(t *testing.T) {
			w := &stubWire{}
			req := importRequest(importRow("bd-1"))
			mutate(&req)
			_, err := importRole(t, w).ImportBatch(t.Context(), req)
			assertRefusedBy(t, err, row)
			if !errors.Is(err, encode.ErrRefused) {
				t.Errorf("refusal %v does not match encode.ErrRefused", err)
			}
			if len(w.calls) != 0 {
				t.Errorf("the refused member reached the wire: %v", w.calls)
			}
		})
	}
}

// TestImportRefusesAnIDLessRowBeforeTheDial pins L-import-explicit-id, and the
// two nil-record refusals beside it: each is attributed to its row as the role
// contract's *issueops.ImportRowError, and nothing is dialed.
func TestImportRefusesAnIDLessRowBeforeTheDial(t *testing.T) {
	t.Run("an id-less row", func(t *testing.T) {
		w := &stubWire{}
		idless := importRow("")
		_, err := importRole(t, w).ImportBatch(t.Context(), importRequest(importRow("bd-1"), idless))
		assertImportRowError(t, err, 1, "")
		assertRefusedBy(t, err, "L-import-explicit-id")
		if len(w.calls) != 0 {
			t.Errorf("an id-less row reached the wire: %v", w.calls)
		}
	})

	nilDep := importRow("bd-dep")
	nilDep.Dependencies = []*types.Dependency{nil}
	nilComment := importRow("bd-comment")
	nilComment.Comments = []*types.Comment{nil}
	for name, test := range map[string]struct {
		row *types.Issue
		id  string
	}{
		"a nil row":                   {nil, ""},
		"a row with a nil dependency": {nilDep, "bd-dep"},
		"a row with a nil comment":    {nilComment, "bd-comment"},
	} {
		t.Run(name, func(t *testing.T) {
			w := &stubWire{}
			_, err := importRole(t, w).ImportBatch(t.Context(), importRequest(importRow("bd-1"), importRow("bd-2"), test.row))
			assertImportRowError(t, err, 2, test.id)
			if !errors.Is(err, issueops.ErrValidation) {
				t.Errorf("refusal %v does not match ErrValidation", err)
			}
			if len(w.calls) != 0 {
				t.Errorf("the refused row reached the wire: %v", w.calls)
			}
		})
	}
}

func assertImportRowError(t *testing.T, err error, index int, id string) {
	t.Helper()
	var rowErr *issueops.ImportRowError
	if !errors.As(err, &rowErr) {
		t.Fatalf("error = %v (%T), want an *issueops.ImportRowError", err, err)
	}
	if rowErr.Index != index || rowErr.IssueID != id {
		t.Errorf("ImportRowError names row %d (%q), want row %d (%q)", rowErr.Index, rowErr.IssueID, index, id)
	}
}

// TestImportBatchSendsOneRequestCarryingTheRowsAsTheyMarshal is the round trip:
// one ImportBatch is ONE request, each row is the issue exactly as types.Issue
// marshals plus its plane marker, the modes travel only when set, and the
// answer maps onto the role's result.
func TestImportBatchSendsOneRequestCarryingTheRowsAsTheyMarshal(t *testing.T) {
	created := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	durable := importRow("bd-1")
	durable.CreatedAt, durable.UpdatedAt = created, created
	durable.Labels = []string{"imported"}
	durable.Comments = []*types.Comment{{Author: "jira:dana", Text: "hello", CreatedAt: created}}
	durable.Dependencies = []*types.Dependency{{IssueID: "bd-1", DependsOnID: "bd-2", Type: types.DepBlocks}}
	wisp := importRow("bd-2")
	plane := true
	wisp.WispPlaneOverride = &plane

	w := &stubWire{imported: &apigen.ImportIssuesResponse{
		Applied: 1, Ids: []string{"bd-1", "bd-2"}, StaleRejectedIds: []string{"bd-2"},
		SkippedDependencies: []apigen.ImportSkippedDependency{{IssueId: "bd-1", DependsOnId: "bd-9", Reason: "missing"}},
		DryRun:              true,
	}}
	req := importRequest(durable, wisp)
	req.AllowStale, req.ConflictSkip, req.DryRun = true, true, true
	result, err := importRole(t, w).ImportBatch(t.Context(), req)
	if err != nil {
		t.Fatalf("ImportBatch: %v", err)
	}
	if len(w.lastImports) != 1 {
		t.Fatalf("ImportBatch sent %d requests, want exactly one", len(w.lastImports))
	}
	body := w.lastImports[0]
	if body.Actor != "importer" || body.Source == nil || *body.Source != "file.jsonl" {
		t.Errorf("actor/source = %q/%v, want importer/file.jsonl", body.Actor, body.Source)
	}
	for name, got := range map[string]*bool{"allow_stale": body.AllowStale, "conflict_skip": body.ConflictSkip, "dry_run": body.DryRun} {
		if got == nil || !*got {
			t.Errorf("%s = %v, want true", name, got)
		}
	}
	if len(body.Issues) != 2 {
		t.Fatalf("body carries %d rows, want 2", len(body.Issues))
	}
	want, _ := json.Marshal(durable)
	got, _ := json.Marshal(body.Issues[0].Issue)
	if !bytes.Equal(got, want) {
		t.Errorf("row 0 encodes as\n  %s\nwant the issue exactly as types.Issue marshals\n  %s", got, want)
	}
	if body.Issues[0].WispPlane != nil {
		t.Errorf("row 0 carries wisp_plane %v; a row with no override routes by its flags and sends none", *body.Issues[0].WispPlane)
	}
	if body.Issues[1].WispPlane == nil || !*body.Issues[1].WispPlane {
		t.Errorf("row 1's plane override did not travel as wisp_plane: %v", body.Issues[1].WispPlane)
	}

	if result.Created != 1 {
		t.Errorf("Created = %d, want applied (1)", result.Created)
	}
	if len(result.StaleRejectedIDs) != 1 || result.StaleRejectedIDs[0] != "bd-2" {
		t.Errorf("StaleRejectedIDs = %v, want [bd-2]", result.StaleRejectedIDs)
	}
	if want := (issueops.SkippedDependency{IssueID: "bd-1", DependsOnID: "bd-9", Reason: "missing"}); len(result.SkippedDependencies) != 1 || result.SkippedDependencies[0] != want {
		t.Errorf("SkippedDependencies = %v, want [%v]", result.SkippedDependencies, want)
	}

	t.Run("the default modes are absent members", func(t *testing.T) {
		w := &stubWire{}
		req := importRequest(importRow("bd-1"))
		req.Source = ""
		if _, err := importRole(t, w).ImportBatch(t.Context(), req); err != nil {
			t.Fatalf("ImportBatch: %v", err)
		}
		body := w.lastImports[0]
		if body.AllowStale != nil || body.ConflictSkip != nil || body.DryRun != nil || body.Source != nil {
			t.Errorf("a default request sent allow_stale=%v conflict_skip=%v dry_run=%v source=%v; each is sent only when set",
				body.AllowStale, body.ConflictSkip, body.DryRun, body.Source)
		}
	})
}

// TestImportBatchNeverSendsArrivalSeq pins that a row's arrival_seq stays home:
// it is assigned by the receiving store and local to the workspace that
// assigned it, so a row read from one server and imported into another must
// not carry it — and a server older than issues.arrivalSeq would refuse it as
// an unknown member. The caller's row keeps its value.
func TestImportBatchNeverSendsArrivalSeq(t *testing.T) {
	stamped := importRow("bd-1")
	stamped.ArrivalSeq = 999
	w := &stubWire{}
	if _, err := importRole(t, w).ImportBatch(t.Context(), importRequest(stamped)); err != nil {
		t.Fatalf("ImportBatch: %v", err)
	}
	raw, err := json.Marshal(w.lastImports[0].Issues[0])
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("arrival_seq")) {
		t.Errorf("the import row carries arrival_seq: %s", raw)
	}
	if stamped.ArrivalSeq != 999 {
		t.Errorf("ImportBatch cleared the caller's own row (arrival_seq = %d)", stamped.ArrivalSeq)
	}
}

// TestImportBatchBoundsAndEmptyBatches: an empty batch is answered without a
// round trip, and one over the operation's cap refuses before the dial rather
// than being split (a split is several transactions where the caller asked for
// one).
func TestImportBatchBoundsAndEmptyBatches(t *testing.T) {
	w := &stubWire{}
	result, err := importRole(t, w).ImportBatch(t.Context(), importRequest())
	if err != nil || result.Created != 0 || len(w.calls) != 0 {
		t.Errorf("empty batch = (%+v, %v) after calls %v, want an empty result and no dial", result, err, w.calls)
	}

	rows := make([]*types.Issue, MaxImportRows+1)
	for i := range rows {
		rows[i] = importRow("bd-x")
	}
	_, err = importRole(t, w).ImportBatch(t.Context(), importRequest(rows...))
	if !errors.Is(err, issueops.ErrValidation) || len(w.calls) != 0 {
		t.Errorf("an over-cap batch = %v after calls %v, want ErrValidation and no dial", err, w.calls)
	}

	_, err = importRole(t, w).ImportBatch(t.Context(), issueops.ImportBatchRequest{Issues: []*types.Issue{importRow("bd-1")}, SkipPrefixValidation: true})
	if !errors.Is(err, issueops.ErrValidation) {
		t.Errorf("an actor-less batch = %v, want ErrValidation", err)
	}
}

// TestImportBoundsMatchTheSpec pins MaxImportRows, which this package copies
// from the server, to the document that publishes it (ImportIssuesRequest's
// `issues` maxItems), so a server that tightens the cap fails here rather than
// answering every full chunk with a 400.
func TestImportBoundsMatchTheSpec(t *testing.T) {
	// The embedded document (internal/httpapi/spec), which is the one the
	// server serves; the retired package read the same file off disk.
	raw := spec.OpenAPIV0()
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					MinItems int `yaml:"minItems"`
					MaxItems int `yaml:"maxItems"`
				} `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse the wire contract: %v", err)
	}
	issues, ok := doc.Components.Schemas["ImportIssuesRequest"].Properties["issues"]
	if !ok {
		t.Fatal("the document publishes no ImportIssuesRequest.issues")
	}
	if issues.MaxItems != MaxImportRows {
		t.Errorf("ImportIssuesRequest.issues maxItems = %d, but the Importer role admits %d rows per request", issues.MaxItems, MaxImportRows)
	}
	if issues.MinItems != 1 {
		t.Errorf("ImportIssuesRequest.issues minItems = %d; the role answers an empty batch without a dial on the premise that the operation refuses one (minItems 1)", issues.MinItems)
	}
}

// TestImportBatchRebuildsTheServersRowRefusal: a 400 naming a row in its
// item_* members comes back as the *issueops.ImportRowError the role contract
// names, with its sentinel intact; a refusal naming no row travels unwrapped.
func TestImportBatchRebuildsTheServersRowRefusal(t *testing.T) {
	index, kind, id := 1, "import", "bd-2"
	w := &stubWire{errs: []error{&wire.ProblemError{
		Status: 400, Code: "invalid_argument", Err: issueops.ErrValidation,
		ItemIndex: &index, ItemKind: &kind, ItemIssueID: &id,
	}}}
	_, err := importRole(t, w).ImportBatch(t.Context(), importRequest(importRow("bd-1"), importRow("bd-2")))
	assertImportRowError(t, err, 1, "bd-2")
	if !errors.Is(err, issueops.ErrValidation) {
		t.Errorf("the sentinel did not survive the wrapper: %v", err)
	}
	var rowErr *issueops.ImportRowError
	if errors.As(err, &rowErr) && rowErr.Error() != rowErr.Err.Error() {
		t.Errorf("ImportRowError.Error() = %q, want the wrapped refusal verbatim", rowErr.Error())
	}

	// A row the server refused BEFORE decoding it (a member it does not know,
	// say, from a newer client) carries its index and no id. The id is the
	// one the caller sent, which this client holds, so the row error still
	// names it.
	undecoded := 0
	w = &stubWire{errs: []error{&wire.ProblemError{
		Status: 400, Code: "invalid_argument", Err: issueops.ErrValidation,
		ItemIndex: &undecoded, ItemKind: &kind,
	}}}
	_, err = importRole(t, w).ImportBatch(t.Context(), importRequest(importRow("bd-1"), importRow("bd-2")))
	assertImportRowError(t, err, 0, "bd-1")

	// An index outside the request names no row the caller sent: it travels
	// unwrapped, with its sentinel, rather than as a row position the caller
	// would index its own rows with.
	for _, outside := range []int{2, -1} {
		w = &stubWire{errs: []error{&wire.ProblemError{
			Status: 400, Code: "invalid_argument", Err: issueops.ErrValidation,
			ItemIndex: &outside, ItemKind: &kind, ItemIssueID: &id,
		}}}
		_, err = importRole(t, w).ImportBatch(t.Context(), importRequest(importRow("bd-1"), importRow("bd-2")))
		if errors.As(err, &rowErr) {
			t.Errorf("a refusal naming index %d of a 2-row request was attributed to row %d", outside, rowErr.Index)
		}
		if !errors.Is(err, issueops.ErrValidation) {
			t.Errorf("an out-of-range row refusal = %v, want its ErrValidation kept", err)
		}
	}

	whole := &wire.ProblemError{Status: 503, Code: "busy", Err: wire.ErrBusy}
	w = &stubWire{errs: []error{whole}}
	_, err = importRole(t, w).ImportBatch(t.Context(), importRequest(importRow("bd-1")))
	if errors.As(err, &rowErr) {
		t.Errorf("a request-level refusal was attributed to row %d", rowErr.Index)
	}
	if !errors.Is(err, wire.ErrBusy) {
		t.Errorf("a busy refusal = %v, want ErrBusy", err)
	}
}

// TestImportBatchRefusesABrokenAnswer: `ids` is positional, so a count or an id
// that disagrees with the request is refused whole; so is an `applied` outside
// the request's row count and a stale rejection of a row it did not carry.
func TestImportBatchRefusesABrokenAnswer(t *testing.T) {
	for name, resp := range map[string]*apigen.ImportIssuesResponse{
		"short":            {Applied: 1, Ids: []string{"bd-1"}},
		"transposed":       {Applied: 2, Ids: []string{"bd-2", "bd-1"}},
		"dry run":          {Applied: 2, Ids: []string{"bd-1", "bd-2"}, DryRun: true},
		"applied too many": {Applied: 3, Ids: []string{"bd-1", "bd-2"}},
		"applied negative": {Applied: -1, Ids: []string{"bd-1", "bd-2"}},
		"stale stranger":   {Applied: 1, Ids: []string{"bd-1", "bd-2"}, StaleRejectedIds: []string{"bd-9"}},
		"retired stranger": {Applied: 1, Ids: []string{"bd-1", "bd-2"}, RetiredIds: &[]string{"bd-9"}},
		"skipped stranger": {Applied: 2, Ids: []string{"bd-1", "bd-2"}, SkippedDependencies: []apigen.ImportSkippedDependency{{IssueId: "bd-9\x1b[2J", DependsOnId: "x", Reason: "r"}}},
	} {
		t.Run(name, func(t *testing.T) {
			w := &stubWire{imported: resp}
			if _, err := importRole(t, w).ImportBatch(t.Context(), importRequest(importRow("bd-1"), importRow("bd-2"))); err == nil {
				t.Errorf("a %s answer was accepted", name)
			}
		})
	}
}

// TestImporterRefusesLocallyWithoutTheImportToken drives the store's own
// Importer through the production transport against a server whose context
// withholds issues.import: the batch is refused with the typed capability
// error naming the token, and the only request made is the context
// handshake — the import itself is never dialed.
func TestImporterRefusesLocallyWithoutTheImportToken(t *testing.T) {
	v0WireIsolate(t)
	answers := map[string]string{"getContext": v0WireContext(t, []string{"issues.import"})}
	for op, body := range v0WireAnswers {
		answers[op] = body
	}
	rec := &v0WireRecorder{routes: v0WireRoutes(t), answers: answers}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	target := Target{BaseURL: mustParseURL(t, srv.URL), ExpectProjectID: v0WireProjectID}
	conn, err := Dial(target, DialOptions{})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	im, err := New(target, conn, nil).Importer()
	if err != nil {
		t.Fatalf("Importer(): %v", err)
	}
	_, err = im.ImportBatch(t.Context(), issueops.ImportBatchRequest{
		Actor: "importer", SkipPrefixValidation: true,
		Issues: []*types.Issue{{ID: "bd-1", Title: "t", Status: types.StatusOpen, IssueType: types.TypeTask, Priority: 2}},
	})
	var capErr *wire.CapabilityError
	if !errors.As(err, &capErr) || capErr.Capability != "issues.import" {
		t.Fatalf("ImportBatch error = %v, want a *wire.CapabilityError naming issues.import", err)
	}
	var unsupported *storage.ErrUnsupported
	if !errors.As(err, &unsupported) {
		t.Errorf("the refusal %v does not classify as storage.ErrUnsupported", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for _, e := range rec.got {
		if e.Op != "getContext" {
			t.Errorf("dialed %s; the refusal must come before any import request", e.Op)
		}
	}
}

// TestImportBatchStripsTheServersSkippedDependencyText: skipped_dependencies
// is text the server chose and bd prints; control, separator and bidi runes
// never survive into the result.
func TestImportBatchStripsTheServersSkippedDependencyText(t *testing.T) {
	w := &stubWire{imported: &apigen.ImportIssuesResponse{
		Applied: 2, Ids: []string{"bd-1", "bd-2"}, StaleRejectedIds: []string{},
		SkippedDependencies: []apigen.ImportSkippedDependency{{
			IssueId: "bd-1", DependsOnId: "x\x1b]0;owned\x07y", Reason: "gone \x1b[31mRED\x1b[0m\u009b2J\u2028\u202eevil",
		}},
	}}
	res, err := importRole(t, w).ImportBatch(t.Context(), importRequest(importRow("bd-1"), importRow("bd-2")))
	if err != nil {
		t.Fatalf("ImportBatch: %v", err)
	}
	if len(res.SkippedDependencies) != 1 {
		t.Fatalf("skipped dependencies = %+v", res.SkippedDependencies)
	}
	dep := res.SkippedDependencies[0]
	for _, s := range []string{dep.IssueID, dep.DependsOnID, dep.Reason} {
		for _, bad := range []string{"\x1b", "\x07", "\u009b", "\u2028", "\u202e"} {
			if strings.Contains(s, bad) {
				t.Errorf("%q still carries %q", s, bad)
			}
		}
	}
	if dep.IssueID != "bd-1" || dep.DependsOnID != "x]0;ownedy" || !strings.HasPrefix(dep.Reason, "gone [31mRED[0m") {
		t.Errorf("stripped dependency = %+v", dep)
	}
}
