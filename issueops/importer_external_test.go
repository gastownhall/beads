// Contributed by gascity from bd-enterprise (issueops/importer_external_test.go@b5794e35)
// to OSS beads under the MIT license.
package issueops_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/steveyegge/beads/issueops"
)

// ImportRowError keeps the refusal's text verbatim and matches it, so a caller
// classifying with errors.Is(err, ErrValidation) needs no new arm, while one
// that wants the row reads Index and IssueID through errors.As.
func TestImportRowErrorIsTheRefusalItCarries(t *testing.T) {
	refusal := fmt.Errorf("%w: invalid status: bogus", issueops.ErrValidation)
	var err error = &issueops.ImportRowError{Index: 3, IssueID: "bd-1", Err: refusal}
	wrapped := fmt.Errorf("import: %w", err)

	if err.Error() != refusal.Error() {
		t.Errorf("Error() = %q, want %q verbatim", err.Error(), refusal.Error())
	}
	if !errors.Is(wrapped, issueops.ErrValidation) {
		t.Error("a wrapped ImportRowError does not match ErrValidation")
	}
	var rowErr *issueops.ImportRowError
	if !errors.As(wrapped, &rowErr) || rowErr.Index != 3 || rowErr.IssueID != "bd-1" {
		t.Errorf("errors.As = %+v, want row 3 (bd-1)", rowErr)
	}
}

// A row error that carries no refusal still names its row instead of
// panicking: a zero value, or a client that decoded an answer naming no cause,
// must stay printable.
func TestImportRowErrorWithoutARefusalStillNamesItsRow(t *testing.T) {
	err := &issueops.ImportRowError{Index: 7}
	if got, want := err.Error(), "import row 7 refused"; got != want {
		t.Errorf("Error() = %q, want %q", got, want)
	}
	if errors.Is(err, issueops.ErrValidation) {
		t.Error("a row error carrying no refusal matches ErrValidation; there is nothing for it to match")
	}
}
