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
