// Contributed by gascity from bd-enterprise (internal/storage/issueops/import_batch_test.go@b5794e35)
// to OSS beads under the MIT license.
package issueops

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// One attempt normalizes its own copy of the rows: everything the engine
// writes through a row — the minted id, the defaulted timestamps, the content
// hash, a nested edge or comment — must stay off the caller's row, or a
// replay after a rolled-back attempt starts from that attempt's leftovers.
func TestCloneImportBatchRequestKeepsAnAttemptOffTheCallersRows(t *testing.T) {
	closedAt := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	row := &publicops.Issue{
		Title:        "id-less",
		ClosedAt:     &closedAt,
		Labels:       []string{"label"},
		Dependencies: []*types.Dependency{{DependsOnID: "bd-target", Type: types.DepBlocks}},
		Comments:     []*types.Comment{{Author: "a", Text: "comment"}},
	}
	request := publicops.ImportBatchRequest{
		Actor:    "importer",
		Issues:   []*publicops.Issue{row, nil},
		Memories: []publicops.ImportMemory{{Key: "kv.memory.k", Value: "v"}},
	}

	attempt := CloneImportBatchRequest(request)
	attempt.Issues[0].ID = "bd-minted"
	attempt.Issues[0].CreatedAt = time.Now()
	attempt.Issues[0].ContentHash = "hash"
	*attempt.Issues[0].ClosedAt = closedAt.Add(time.Hour)
	attempt.Issues[0].Labels[0] = "changed"
	attempt.Issues[0].Dependencies[0].IssueID = "bd-minted"
	attempt.Issues[0].Comments[0].IssueID = "bd-minted"
	attempt.Memories[0].Value = "changed"

	if row.ID != "" || !row.CreatedAt.IsZero() || row.ContentHash != "" || !row.ClosedAt.Equal(closedAt) ||
		row.Labels[0] != "label" || row.Dependencies[0].IssueID != "" || row.Comments[0].IssueID != "" ||
		request.Memories[0].Value != "v" {
		t.Fatalf("an attempt's normalization reached the caller's request: row=%+v memories=%+v", row, request.Memories)
	}
	if attempt.Issues[1] != nil {
		t.Fatalf("a nil row cloned to %+v, want nil", attempt.Issues[1])
	}
}

// Only the attempt that landed is handed back, position by position, and a
// row the caller sent as nil stays nil.
func TestAdoptImportedRowsHandsTheLandedAttemptBack(t *testing.T) {
	first := &publicops.Issue{Title: "first"}
	second := &publicops.Issue{Title: "second", ID: "bd-explicit"}
	callerRows := []*publicops.Issue{first, nil, second}

	attempt := CloneImportBatchRequest(publicops.ImportBatchRequest{Issues: callerRows})
	attempt.Issues[0].ID = "bd-minted"
	attempt.Issues[2].ContentHash = "hash"
	AdoptImportedRows(callerRows, attempt.Issues)

	if callerRows[0] != first || first.ID != "bd-minted" {
		t.Errorf("first row = %+v (same pointer %v), want the landed id handed back on the caller's own row", first, callerRows[0] == first)
	}
	if callerRows[1] != nil {
		t.Errorf("nil row became %+v", callerRows[1])
	}
	if second.ID != "bd-explicit" || second.ContentHash != "hash" {
		t.Errorf("second row = %+v, want its explicit id and the landed content hash", second)
	}
}

// A request no transaction should open for is refused before one opens, and
// every row-shaped refusal names its row. The nil dependency and comment cases
// are the ones the engine would otherwise reach and dereference mid-
// transaction (a decoded `[null]` is exactly that row), so they must come back
// as the row's ErrValidation, never as a panic.
func TestValidateImportBatchRequestRefusesWhatNoTransactionShouldOpenFor(t *testing.T) {
	valid := func(id string) *publicops.Issue {
		return &publicops.Issue{ID: id, Title: id, Status: types.StatusOpen, Priority: 2, IssueType: types.TypeTask}
	}
	withNilDependency := valid("bd-nil-dep")
	withNilDependency.Dependencies = []*types.Dependency{{DependsOnID: "bd-a", Type: types.DepBlocks}, nil}
	withNilComment := valid("bd-nil-comment")
	withNilComment.Comments = []*types.Comment{nil}

	if err := ValidateImportBatchRequest(publicops.ImportBatchRequest{Issues: []*publicops.Issue{valid("bd-a")}}); !errors.Is(err, publicops.ErrValidation) {
		t.Errorf("empty actor: err = %v, want ErrValidation", err)
	}
	for _, tc := range []struct {
		name   string
		issues []*publicops.Issue
		index  int
		id     string
	}{
		{"nil row", []*publicops.Issue{valid("bd-a"), nil}, 1, ""},
		{"nil dependency", []*publicops.Issue{valid("bd-a"), withNilDependency}, 1, "bd-nil-dep"},
		{"nil comment", []*publicops.Issue{valid("bd-a"), valid("bd-b"), withNilComment}, 2, "bd-nil-comment"},
	} {
		err := ValidateImportBatchRequest(publicops.ImportBatchRequest{Actor: "importer", Issues: tc.issues})
		var rowErr *publicops.ImportRowError
		if !errors.As(err, &rowErr) || rowErr.Index != tc.index || rowErr.IssueID != tc.id || !errors.Is(err, publicops.ErrValidation) {
			t.Errorf("%s: err = %v (%+v), want an ImportRowError for row %d (%q) matching ErrValidation", tc.name, err, rowErr, tc.index, tc.id)
		}
	}
	if err := ValidateImportBatchRequest(publicops.ImportBatchRequest{Actor: "importer", Issues: []*publicops.Issue{valid("bd-a")}}); err != nil {
		t.Errorf("valid request: err = %v, want nil", err)
	}
}

// A value wider than the backend's column is refused naming the member and
// the bound — never the value — and matching ErrValidation; zero bounds (the
// PostgreSQL arm) refuse nothing.
func TestCheckImportStorageBounds(t *testing.T) {
	wide := strings.Repeat("v", types.MaxTextBytes+1)
	for _, test := range []struct {
		name   string
		issue  *types.Issue
		member string
	}{
		{"payload", &types.Issue{Payload: wide}, "payload"},
		{"waiters", &types.Issue{Waiters: []string{wide}}, "waiters"},
		{"comment id", &types.Issue{Comments: []*types.Comment{{ID: "ok"}, {ID: strings.Repeat("c", 37)}}}, "comments[1].id"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := checkImportStorageBounds(test.issue, DoltImportStorageBounds)
			if err == nil || !errors.Is(err, publicops.ErrValidation) || !strings.Contains(err.Error(), test.member) {
				t.Fatalf("Dolt bounds: err = %v, want an ErrValidation naming %s", err, test.member)
			}
			if strings.Contains(err.Error(), "vvvv") || strings.Contains(err.Error(), "cccc") {
				t.Errorf("the refusal quotes the value: %.120s", err)
			}
			if err := checkImportStorageBounds(test.issue, PostgresImportStorageBounds); err != nil {
				t.Errorf("Postgres bounds refused %s: %v", test.name, err)
			}
		})
	}
	atBound := &types.Issue{
		Payload:  strings.Repeat("p", types.MaxTextBytes),
		Comments: []*types.Comment{{ID: strings.Repeat("c", 36)}},
	}
	if err := checkImportStorageBounds(atBound, DoltImportStorageBounds); err != nil {
		t.Errorf("a row exactly at the bounds was refused: %v", err)
	}
}

// The cross-plane refusal keeps the engine's text verbatim and matches both
// ErrAlreadyExists (the id is occupied) and, once attributed, ErrValidation.
func TestCrossPlaneCollisionErrorIsTheEnginesRefusal(t *testing.T) {
	err := importRowValidationError(2, "bd-1", crossPlaneCollisionError("bd-1", "wisps"))
	want := `cannot create "bd-1": ID already exists in the wisps table (issues and wisps share one ID space)`
	if err.Error() != want {
		t.Errorf("text = %q, want the engine's %q", err.Error(), want)
	}
	if !errors.Is(err, publicops.ErrValidation) || !errors.Is(err, publicops.ErrAlreadyExists) {
		t.Errorf("%v must match ErrValidation and ErrAlreadyExists", err)
	}
	var rowErr *publicops.ImportRowError
	if !errors.As(err, &rowErr) || rowErr.Index != 2 || rowErr.IssueID != "bd-1" {
		t.Errorf("%v is not attributed to row 2 (bd-1)", err)
	}
}

// A column overflow that reaches the engine is typed as ErrValidation and its
// driver text — which quotes the value — is dropped; anything else passes.
func TestTypeImportEngineError(t *testing.T) {
	overflow := fmt.Errorf("failed to insert issue bd-1: %w", errors.New("Error 1105: string 'secret-row-content' is too large for column 'rig'"))
	err := typeImportEngineError(overflow, nil)
	if !errors.Is(err, publicops.ErrValidation) {
		t.Errorf("%v does not match ErrValidation", err)
	}
	if strings.Contains(err.Error(), "secret-row-content") || !strings.Contains(err.Error(), `"rig"`) {
		t.Errorf("typed error = %q, want the column named and the value dropped", err)
	}
	other := errors.New("connection reset")
	if got := typeImportEngineError(other, nil); got != other {
		t.Errorf("an unrelated engine error was rewritten: %v", got)
	}
}

// A comment id a different comment already holds is raised by the engine as
// commentIDConflictError, keeping the text the untyped failure always had,
// and the import role attributes it to the row the engine was writing — found
// by the pointer the engine was handed, so two rows carrying the same issue id
// are told apart.
func TestTypeImportEngineErrorAttributesACommentIDClashToItsRow(t *testing.T) {
	duplicate := errors.New("Error 1062 (23000): Duplicate entry 'c-1' for key 'comments.PRIMARY'")
	rows := []*types.Issue{{ID: "bd-1"}, {ID: "bd-2"}, {ID: "bd-2"}}
	clash := &commentIDConflictError{issue: rows[2], index: 1, commentID: "c-1", err: duplicate}
	if got, want := clash.Error(), "failed to insert comment for bd-2: "+duplicate.Error(); got != want {
		t.Errorf("engine text = %q, want the untyped failure's %q", got, want)
	}
	if !errors.Is(clash, duplicate) {
		t.Errorf("%v does not unwrap to the driver error", clash)
	}

	err := typeImportEngineError(fmt.Errorf("wrapped: %w", clash), rows)
	var rowErr *publicops.ImportRowError
	if !errors.As(err, &rowErr) || rowErr.Index != 2 || rowErr.IssueID != "bd-2" {
		t.Fatalf("typed error %v (%T) is not an *ImportRowError naming row 2 (bd-2)", err, err)
	}
	if !errors.Is(err, publicops.ErrValidation) || !errors.Is(err, publicops.ErrAlreadyExists) {
		t.Errorf("%v must match ErrValidation and ErrAlreadyExists", err)
	}
	if !strings.Contains(err.Error(), `comments[1].id "c-1"`) {
		t.Errorf("typed error = %q, want it to name comments[1].id and the id", err)
	}

	// A row the engine was not handed (no pointer match) is still the
	// request's own refusal, never an internal failure.
	stray := &commentIDConflictError{issue: &types.Issue{ID: "bd-9"}, commentID: "c-9", err: duplicate}
	err = typeImportEngineError(stray, rows)
	if errors.As(err, &rowErr) || !errors.Is(err, publicops.ErrValidation) {
		t.Errorf("unattributable clash = %v (%T), want a request-level ErrValidation", err, err)
	}
}
