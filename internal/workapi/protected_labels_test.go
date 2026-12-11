package workapi

import (
	"errors"
	"testing"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

func TestProtectedLabelsHolds(t *testing.T) {
	mr := &types.Issue{ID: "x-1", Labels: []string{"other", "gt:merge-request"}}
	plain := &types.Issue{ID: "x-2", Labels: []string{"other"}}
	bare := &types.Issue{ID: "x-3"}

	for _, value := range []string{"gt:merge-request", `["gt:merge-request"]`, " gt:keep , gt:merge-request "} {
		p := ProtectedLabelsFromSetting(value)
		if !p.Holds(mr) {
			t.Errorf("%q: the gt:merge-request row is not held", value)
		}
		if p.Holds(plain) || p.Holds(bare) || p.Holds(nil) {
			t.Errorf("%q: an unprotected row is held", value)
		}
	}
	for _, value := range []string{"", "  ", "[]"} {
		if p := ProtectedLabelsFromSetting(value); p.Holds(mr) {
			t.Errorf("%q protects %v; an unset setting protects nothing", value, mr.Labels)
		}
	}
	var none ProtectedLabels
	if none.Holds(mr) {
		t.Error("a nil set holds a row")
	}
	// Matching is exact: no prefix or case folding.
	if ProtectedLabelsFromSetting("gt:merge").Holds(mr) || ProtectedLabelsFromSetting("GT:MERGE-REQUEST").Holds(mr) {
		t.Error("a near-miss label name holds the row")
	}
}

// TestProtectedLabelsFromSettingSplitsAMalformedValue pins the read's
// over-protecting direction: a value a route without the write check stored
// (an older bd, `bd sql`, a Dolt pull) still protects the labels its writer
// meant, never nothing, and a well-formed value gains no extra name.
func TestProtectedLabelsFromSettingSplitsAMalformedValue(t *testing.T) {
	mr := &types.Issue{ID: "x-1", Labels: []string{"gt:merge-request"}}
	mail := &types.Issue{ID: "x-2", Labels: []string{"keep mail"}}
	plain := &types.Issue{ID: "x-3", Labels: []string{"other"}}

	for _, value := range []string{
		"[gt:merge-request]", `"gt:merge-request"`, "['gt:merge-request']",
		"`gt:merge-request`", "[ gt:merge-request ]", `"gt:merge-request", "keep mail"`,
		"[gt:merge-request, keep mail]",
	} {
		p := ProtectedLabelsFromSetting(value)
		if !p.Holds(mr) {
			t.Errorf("%q: the gt:merge-request row is not held; a malformed value must over-protect, not protect nothing", value)
		}
		if p.Holds(plain) {
			t.Errorf("%q: an unprotected row is held", value)
		}
		if err := ValidateProtectedLabelsValue(value); err == nil {
			t.Errorf("ValidateProtectedLabelsValue(%q) = nil: the write check must refuse what the read splits", value)
		}
	}
	if p := ProtectedLabelsFromSetting("[gt:merge-request, keep mail]"); !p.Holds(mail) {
		t.Error("a label with a space inside a malformed list is not held: the split must not break on whitespace")
	}
	if got := ProtectedLabelsFromSetting(`["gt:merge-request","keep mail"]`); len(got) != 2 {
		t.Errorf("a well-formed value read as %v, want exactly its two labels", got)
	}
}

func TestValidateProtectedLabelsValue(t *testing.T) {
	for _, ok := range []string{"", "[]", "gt:merge-request", "a,b", `["a","b"]`, " a , b "} {
		if err := ValidateProtectedLabelsValue(ok); err != nil {
			t.Errorf("ValidateProtectedLabelsValue(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"[gt:merge-request", `["a",1]`, "null", ",", `[""]`, `"a"`, "a]"} {
		if err := ValidateProtectedLabelsValue(bad); err == nil {
			t.Errorf("ValidateProtectedLabelsValue(%q) = nil, want a refusal", bad)
		}
	}
}

func TestValidateSettingWriteRefusesAMalformedProtectedLabelsValue(t *testing.T) {
	if _, err := ValidateSettingWrite(issueops.SettingKeyLabelsProtected, "[gt:merge-request"); !errors.Is(err, issueops.ErrValidation) {
		t.Fatalf("ValidateSettingWrite(labels.protected, malformed) = %v, want ErrValidation", err)
	}
	if _, err := ValidateSettingWrite(issueops.SettingKeyLabelsProtected, `["gt:merge-request"]`); err != nil {
		t.Fatalf("ValidateSettingWrite(labels.protected, valid) = %v", err)
	}
}
