package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// The pins for the two workspace-wide label writes. What is asserted here is
// the WIRE EDGE: that the handlers decode the document's members into the
// role's request faithfully, refuse what the document refuses before the role
// is reached, take the one-wide large-write slot, and map the role's answers
// and refusals onto the frozen shapes and codes. What the transaction did —
// one transaction, events in the table — is the label editor conformance
// contract's and the served contract's job.

const (
	renameLabelPath    = "/v0/beads/labels:rename"
	propagateLabelPath = "/v0/beads/labels:propagate"
)

// roleLabelEditor is the store-shaped source's label-plane write role. It
// records every request and answers what the test set.
type roleLabelEditor struct {
	renameResult    issueops.RenameLabelResult
	renameErr       error
	propagateResult issueops.PropagateLabelResult
	propagateErr    error
	// sawDeadline records, per call, whether the context the role ran under
	// carried a deadline further out than the ordinary request deadline: the
	// fingerprint of the large-write slot's extended budget.
	sawExtended []bool

	mu         sync.Mutex
	renames    []issueops.RenameLabelRequest
	propagates []issueops.PropagateLabelRequest
}

func (e *roleLabelEditor) RenameLabel(ctx context.Context, req issueops.RenameLabelRequest) (issueops.RenameLabelResult, error) {
	e.mu.Lock()
	e.renames = append(e.renames, req)
	e.sawExtended = append(e.sawExtended, extendedDeadline(ctx))
	e.mu.Unlock()
	return e.renameResult, e.renameErr
}

func (e *roleLabelEditor) PropagateLabel(ctx context.Context, req issueops.PropagateLabelRequest) (issueops.PropagateLabelResult, error) {
	e.mu.Lock()
	e.propagates = append(e.propagates, req)
	e.sawExtended = append(e.sawExtended, extendedDeadline(ctx))
	e.mu.Unlock()
	return e.propagateResult, e.propagateErr
}

func (e *roleLabelEditor) renameRequests() []issueops.RenameLabelRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]issueops.RenameLabelRequest(nil), e.renames...)
}

func (e *roleLabelEditor) propagateRequests() []issueops.PropagateLabelRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]issueops.PropagateLabelRequest(nil), e.propagates...)
}

func (e *roleLabelEditor) extended() []bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]bool(nil), e.sawExtended...)
}

// extendedDeadline reports whether ctx runs under the large-write slot's
// budget: a deadline further out than the ordinary per-request one.
func extendedDeadline(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ok && time.Until(deadline) > requestDeadline
}

func newLabelServer(t *testing.T, editor *roleLabelEditor, tune ...func(*Server)) *testServer {
	t.Helper()
	return newTestServer(t, rolesConfig(Config{LabelEditor: editor}), tune...)
}

func TestRenameLabelForwardsTrimmedLabelsAndAnswersTheRoleResult(t *testing.T) {
	editor := &roleLabelEditor{renameResult: issueops.RenameLabelResult{Renamed: 3, Merged: 1, IDs: []string{"bd-1", "bd-2", "bd-w1"}}}
	ts := newLabelServer(t, editor)

	resp := ts.claim(t, renameLabelPath, `{"actor":"  alice ","old_label":" area:old ","new_label":"area:new"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, readAll(t, resp))
	}
	calls := editor.renameRequests()
	if len(calls) != 1 {
		t.Fatalf("%d renames, want 1", len(calls))
	}
	want := issueops.RenameLabelRequest{OldLabel: "area:old", NewLabel: "area:new", Actor: "alice"}
	if calls[0] != want {
		t.Errorf("request = %+v, want %+v", calls[0], want)
	}
	body := decodeBody(t, resp)
	if body["renamed"] != float64(3) || body["merged"] != float64(1) {
		t.Errorf("renamed/merged = %v/%v, want 3/1", body["renamed"], body["merged"])
	}
	if got, want := body["ids"], []any{"bd-1", "bd-2", "bd-w1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("ids = %v, want %v", got, want)
	}
}

// No carriers is a 200 with zeros and an EMPTY ids array, never null: the
// document requires the member, and a client iterating it must not trip.
func TestRenameLabelNoCarriersIsZerosWithAnEmptyIDsArray(t *testing.T) {
	editor := &roleLabelEditor{}
	ts := newLabelServer(t, editor)

	resp := ts.claim(t, renameLabelPath, `{"actor":"alice","old_label":"a","new_label":"b"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, readAll(t, resp))
	}
	raw := readAll(t, resp)
	if !strings.Contains(raw, `"ids":[]`) {
		t.Errorf("body = %s, want an empty ids array", raw)
	}
	if !strings.Contains(raw, `"renamed":0`) || !strings.Contains(raw, `"merged":0`) {
		t.Errorf("body = %s, want renamed and merged zero", raw)
	}
}

func TestRenameLabelRefusesBeforeTheRole(t *testing.T) {
	long := strings.Repeat("x", 256)
	for _, test := range []struct {
		name, body, wantParam, wantReason string
	}{
		{"unknown member", `{"actor":"a","old_label":"x","new_label":"y","force":true}`, "force", string(ReasonUnknownParameter)},
		{"missing actor", `{"old_label":"x","new_label":"y"}`, "actor", string(ReasonInvalidValue)},
		{"blank actor", `{"actor":"  ","old_label":"x","new_label":"y"}`, "actor", string(ReasonInvalidValue)},
		{"missing old", `{"actor":"a","new_label":"y"}`, "old_label", string(ReasonInvalidValue)},
		{"blank old", `{"actor":"a","old_label":"  ","new_label":"y"}`, "old_label", string(ReasonInvalidValue)},
		{"non-string new", `{"actor":"a","old_label":"x","new_label":7}`, "new_label", string(ReasonInvalidValue)},
		{"null new", `{"actor":"a","old_label":"x","new_label":null}`, "new_label", string(ReasonInvalidValue)},
		{"over-long new", fmt.Sprintf(`{"actor":"a","old_label":"x","new_label":%q}`, long), "new_label", string(ReasonInvalidValue)},
		{"same label", `{"actor":"a","old_label":"x","new_label":" x "}`, "new_label", string(ReasonSameLabel)},
		{"reserved old", `{"actor":"a","old_label":"provides:cap","new_label":"y"}`, "old_label", string(ReasonReservedLabel)},
		{"reserved new", `{"actor":"a","old_label":"x","new_label":"provides:cap"}`, "new_label", string(ReasonReservedLabel)},
	} {
		t.Run(test.name, func(t *testing.T) {
			editor := &roleLabelEditor{}
			ts := newLabelServer(t, editor)
			resp := ts.claim(t, renameLabelPath, test.body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", resp.StatusCode, readAll(t, resp))
			}
			body := decodeBody(t, resp)
			if body["code"] != string(CodeInvalidArgument) || body["param"] != test.wantParam || body["reason"] != test.wantReason {
				t.Errorf("code/param/reason = %v/%v/%v, want invalid_argument/%s/%s", body["code"], body["param"], body["reason"], test.wantParam, test.wantReason)
			}
			if n := len(editor.renameRequests()); n != 0 {
				t.Errorf("the role was called %d times; a refused request must not reach it", n)
			}
		})
	}
}

func TestRenameLabelRefusesAQueryParameter(t *testing.T) {
	editor := &roleLabelEditor{}
	ts := newLabelServer(t, editor)
	resp := ts.claim(t, renameLabelPath+"?dry_run=1", `{"actor":"a","old_label":"x","new_label":"y"}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", resp.StatusCode, readAll(t, resp))
	}
	if body := decodeBody(t, resp); body["param"] != "dry_run" || body["reason"] != string(ReasonUnknownParameter) {
		t.Errorf("param/reason = %v/%v, want dry_run/unknown_parameter", body["param"], body["reason"])
	}
}

// The role's own refusals map through the shared classifier: its validation
// sentinels are 400s carrying the same reasons the handler would have given,
// so the two checks cannot disagree about the status.
func TestRenameLabelMapsRoleRefusals(t *testing.T) {
	for _, test := range []struct {
		name       string
		err        error
		wantStatus int
		wantCode   Code
		// wantParam is the member a 400 names: always one of the rename's
		// own members, never propagate's `label`.
		wantParam string
	}{
		{"same name", fmt.Errorf("%w: %w", storage.ErrValidation, issueops.ErrRenameLabelSameName), http.StatusBadRequest, CodeInvalidArgument, "new_label"},
		{"validation", fmt.Errorf("%w: label too long", storage.ErrValidation), http.StatusBadRequest, CodeInvalidArgument, "new_label"},
		{"reserved", fmt.Errorf("%w: %w", storage.ErrValidation, issueops.ErrReservedLabel), http.StatusBadRequest, CodeInvalidArgument, "new_label"},
		{"busy", ErrBusy, http.StatusServiceUnavailable, CodeBusy, ""},
		{"internal", fmt.Errorf("disk on fire"), http.StatusInternalServerError, CodeInternal, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			editor := &roleLabelEditor{renameErr: test.err}
			ts := newLabelServer(t, editor)
			resp := ts.claim(t, renameLabelPath, `{"actor":"a","old_label":"x","new_label":"y"}`)
			if resp.StatusCode != test.wantStatus {
				t.Fatalf("status = %d, want %d: %s", resp.StatusCode, test.wantStatus, readAll(t, resp))
			}
			body := decodeBody(t, resp)
			if body["code"] != string(test.wantCode) {
				t.Errorf("code = %v, want %s", body["code"], test.wantCode)
			}
			if test.wantParam != "" && body["param"] != test.wantParam {
				t.Errorf("param = %v, want %s", body["param"], test.wantParam)
			}
		})
	}
}

func TestPropagateLabelForwardsAndAnswersEveryChild(t *testing.T) {
	editor := &roleLabelEditor{propagateResult: issueops.PropagateLabelResult{
		ParentID: "bd-1", Label: "area:x",
		Children: []issueops.PropagatedChild{{ID: "bd-1.1", Added: true}, {ID: "bd-1.2", Added: false}},
	}}
	ts := newLabelServer(t, editor)

	resp := ts.claim(t, propagateLabelPath, `{"actor":" bob ","parent_id":"bd-1","label":" area:x "}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, readAll(t, resp))
	}
	calls := editor.propagateRequests()
	if len(calls) != 1 {
		t.Fatalf("%d propagations, want 1", len(calls))
	}
	want := issueops.PropagateLabelRequest{ParentID: "bd-1", Label: "area:x", Actor: "bob"}
	if calls[0] != want {
		t.Errorf("request = %+v, want %+v", calls[0], want)
	}
	body := decodeBody(t, resp)
	if body["parent_id"] != "bd-1" || body["label"] != "area:x" {
		t.Errorf("parent_id/label = %v/%v, want bd-1/area:x", body["parent_id"], body["label"])
	}
	wantChildren := []any{
		map[string]any{"id": "bd-1.1", "added": true},
		map[string]any{"id": "bd-1.2", "added": false},
	}
	if !reflect.DeepEqual(body["children"], wantChildren) {
		t.Errorf("children = %v, want %v", body["children"], wantChildren)
	}
}

func TestPropagateLabelNoChildrenIsAnEmptyArray(t *testing.T) {
	editor := &roleLabelEditor{propagateResult: issueops.PropagateLabelResult{ParentID: "bd-1", Label: "x"}}
	ts := newLabelServer(t, editor)
	resp := ts.claim(t, propagateLabelPath, `{"actor":"a","parent_id":"bd-1","label":"x"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, readAll(t, resp))
	}
	if raw := readAll(t, resp); !strings.Contains(raw, `"children":[]`) {
		t.Errorf("body = %s, want an empty children array", raw)
	}
}

func TestPropagateLabelRefusesBeforeTheRole(t *testing.T) {
	for _, test := range []struct {
		name, body, wantParam, wantReason string
	}{
		{"unknown member", `{"actor":"a","parent_id":"bd-1","label":"x","recursive":true}`, "recursive", string(ReasonUnknownParameter)},
		{"missing parent", `{"actor":"a","label":"x"}`, "parent_id", string(ReasonInvalidValue)},
		{"empty parent", `{"actor":"a","parent_id":"","label":"x"}`, "parent_id", string(ReasonInvalidValue)},
		{"over-long parent", fmt.Sprintf(`{"actor":"a","parent_id":%q,"label":"x"}`, strings.Repeat("p", 256)), "parent_id", string(ReasonInvalidValue)},
		{"blank label", `{"actor":"a","parent_id":"bd-1","label":" "}`, "label", string(ReasonInvalidValue)},
		{"reserved label", `{"actor":"a","parent_id":"bd-1","label":"provides:cap"}`, "label", string(ReasonReservedLabel)},
		{"missing actor", `{"parent_id":"bd-1","label":"x"}`, "actor", string(ReasonInvalidValue)},
	} {
		t.Run(test.name, func(t *testing.T) {
			editor := &roleLabelEditor{}
			ts := newLabelServer(t, editor)
			resp := ts.claim(t, propagateLabelPath, test.body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", resp.StatusCode, readAll(t, resp))
			}
			body := decodeBody(t, resp)
			if body["code"] != string(CodeInvalidArgument) || body["param"] != test.wantParam || body["reason"] != test.wantReason {
				t.Errorf("code/param/reason = %v/%v/%v, want invalid_argument/%s/%s", body["code"], body["param"], body["reason"], test.wantParam, test.wantReason)
			}
			if n := len(editor.propagateRequests()); n != 0 {
				t.Errorf("the role was called %d times; a refused request must not reach it", n)
			}
		})
	}
}

func TestPropagateLabelMissingParentIs404(t *testing.T) {
	editor := &roleLabelEditor{propagateErr: fmt.Errorf("parent bd-9: %w", storage.ErrNotFound)}
	ts := newLabelServer(t, editor)
	resp := ts.claim(t, propagateLabelPath, `{"actor":"a","parent_id":"bd-9","label":"x"}`)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", resp.StatusCode, readAll(t, resp))
	}
	if body := decodeBody(t, resp); body["code"] != string(CodeNotFound) {
		t.Errorf("code = %v, want not_found", body["code"])
	}
}

// Both operations ALWAYS take the one-wide large-write slot, whatever the
// size of the work: the role runs under the slot's extended budget, and a
// request that finds the slot held is a 503 busy with Retry-After, never a
// second workspace-wide write racing the first.
func TestLabelOpsAlwaysTakeTheLargeWriteSlot(t *testing.T) {
	for _, test := range []struct{ path, body string }{
		{renameLabelPath, `{"actor":"a","old_label":"x","new_label":"y"}`},
		{propagateLabelPath, `{"actor":"a","parent_id":"bd-1","label":"x"}`},
	} {
		t.Run(test.path, func(t *testing.T) {
			editor := &roleLabelEditor{}
			ts := newLabelServer(t, editor)
			resp := ts.claim(t, test.path, test.body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", resp.StatusCode, readAll(t, resp))
			}
			if got := editor.extended(); len(got) != 1 || !got[0] {
				t.Errorf("role ran under extended budget = %v, want [true]: the request did not take the large-write slot", got)
			}

			var held *Server
			busy := newLabelServer(t, editor, func(s *Server) {
				s.semTimeout = 50 * time.Millisecond
				s.largeApplySem <- struct{}{}
				held = s
			})
			t.Cleanup(func() { <-held.largeApplySem })
			resp = busy.claim(t, test.path, test.body)
			if resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503 busy: %s", resp.StatusCode, readAll(t, resp))
			}
			if body := decodeBody(t, resp); body["code"] != string(CodeBusy) {
				t.Errorf("code = %v, want busy", body["code"])
			}
			if resp.Header.Get("Retry-After") == "" {
				t.Error("missing Retry-After on a busy refusal")
			}
			if got := editor.extended(); len(got) != 1 {
				t.Errorf("the role ran %d times; a busy refusal must not reach it", len(got))
			}
		})
	}
}

// A label is bounded in CHARACTERS, as add_labels and the local label
// commands bound it (types.CheckFieldLen): a multibyte label the store
// accepted must be one both operations accept, or a stored label could not
// be renamed over the wire while local `bd label rename` renames it.
func TestMultibyteLabelBoundMatchesAddLabels(t *testing.T) {
	label := strings.Repeat("日", 100) // 100 characters, 300 bytes
	if err := types.CheckFieldLen("label", label); err != nil {
		t.Fatalf("add_labels' own bound refuses the label: %v", err)
	}
	editor := &roleLabelEditor{}
	ts := newLabelServer(t, editor)
	resp := ts.claim(t, renameLabelPath, fmt.Sprintf(`{"actor":"a","old_label":%q,"new_label":"plain"}`, label))
	if body := readAll(t, resp); resp.StatusCode != http.StatusOK {
		t.Errorf("labels:rename of a %d-character (%d-byte) label = %d %s, want 200",
			utf8.RuneCountInString(label), len(label), resp.StatusCode, body)
	}
	resp = ts.claim(t, propagateLabelPath, fmt.Sprintf(`{"actor":"a","parent_id":"bd-1","label":%q}`, label))
	if body := readAll(t, resp); resp.StatusCode != http.StatusOK {
		t.Errorf("labels:propagate of a %d-character (%d-byte) label = %d %s, want 200",
			utf8.RuneCountInString(label), len(label), resp.StatusCode, body)
	}

	// 256 characters is one over, whatever its byte count.
	over := strings.Repeat("日", 256)
	resp = ts.claim(t, renameLabelPath, fmt.Sprintf(`{"actor":"a","old_label":%q,"new_label":"plain"}`, over))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("labels:rename of a 256-character label = %d, want 400: %s", resp.StatusCode, readAll(t, resp))
	}
	if body := decodeBody(t, resp); body["param"] != "old_label" {
		t.Errorf("param = %v, want old_label", body["param"])
	}
}

// A malformed request is a 400 even while the large-write slot is held: the
// body is decoded and validated BEFORE the slot is taken, so a caller fixing
// its payload is never told to retry later.
func TestLabelOpsRefuseABadRequestBeforeTheSlot(t *testing.T) {
	for _, test := range []struct{ path, body string }{
		{renameLabelPath, `{"actor":"a","old_label":"x","new_label":"x"}`},
		{propagateLabelPath, `{"actor":"a","parent_id":"bd-1","label":"provides:x"}`},
		{renameLabelPath, `{"actor":"a","old_label":"x","new_label":"y","bogus":1}`},
	} {
		t.Run(test.path, func(t *testing.T) {
			editor := &roleLabelEditor{}
			var held *Server
			ts := newLabelServer(t, editor, func(s *Server) {
				s.semTimeout = 50 * time.Millisecond
				s.largeApplySem <- struct{}{}
				held = s
			})
			t.Cleanup(func() { <-held.largeApplySem })
			resp := ts.claim(t, test.path, test.body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 with the slot held: %s", resp.StatusCode, readAll(t, resp))
			}
		})
	}
}

// parent_id is an EXACT canonical id: it reaches the role untrimmed, as an
// edge endpoint does, so a padded id addresses nothing rather than a row the
// caller did not name.
func TestPropagateLabelDoesNotTrimTheParentID(t *testing.T) {
	editor := &roleLabelEditor{propagateResult: issueops.PropagateLabelResult{ParentID: " bd-1", Label: "x"}}
	ts := newLabelServer(t, editor)
	resp := ts.claim(t, propagateLabelPath, `{"actor":"a","parent_id":" bd-1","label":"x"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", resp.StatusCode, readAll(t, resp))
	}
	if calls := editor.propagateRequests(); len(calls) != 1 || calls[0].ParentID != " bd-1" {
		t.Errorf("role saw %+v, want ParentID \" bd-1\" exactly as sent", calls)
	}
}

func TestPropagateLabelRefusesAQueryParameter(t *testing.T) {
	editor := &roleLabelEditor{}
	ts := newLabelServer(t, editor)
	resp := ts.claim(t, propagateLabelPath+"?recursive=1", `{"actor":"a","parent_id":"bd-1","label":"x"}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", resp.StatusCode, readAll(t, resp))
	}
	if body := decodeBody(t, resp); body["param"] != "recursive" || body["reason"] != string(ReasonUnknownParameter) {
		t.Errorf("param/reason = %v/%v, want recursive/unknown_parameter", body["param"], body["reason"])
	}
	if n := len(editor.propagateRequests()); n != 0 {
		t.Errorf("the role ran %d times; a refused request must not reach it", n)
	}
}
