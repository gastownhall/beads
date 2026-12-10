package workapi

import (
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

// TestProtectedLabelsFromSettingParsesBothForms pins the two spellings the
// labels.protected setting takes — the JSON array `bd config set` writes for
// list keys and the legacy comma-separated form — and that an unset value
// protects nothing. The read is EXACT: unlike the retained-type read it
// canonicalizes nothing, because a label is an arbitrary string its owner
// spells deliberately and an over-matching read protects rows the workspace
// never named.
func TestProtectedLabelsFromSettingParsesBothForms(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
		probe string
		want  bool
	}{
		{"unset protects nothing", "", "gt:merge-request", false},
		{"blank protects nothing", "   ", "gt:merge-request", false},
		{"csv", "gt:merge-request, ops", "gt:merge-request", true},
		{"csv names the second label too", "gt:merge-request, ops", "ops", true},
		{"json", `["gt:merge-request"]`, "gt:merge-request", true},
		{"json with padding and an empty entry", `["gt:merge-request",""]`, "gt:merge-request", true},
		{"an unknown name is kept, not dropped", "some-orchestrators-label", "some-orchestrators-label", true},
		{"matching is case-sensitive", "Chore", "chore", false},
		{"no alias table: feature does not match feat", "feat", "feature", false},
		{"a case variant does not match its lower-case row", "Ops", "ops", false},
		{"null unmarshals to nothing", "null", "null", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := ProtectedLabelsFromSetting(test.value)
			if test.want && got.IsEmpty() {
				t.Fatalf("ProtectedLabelsFromSetting(%q).IsEmpty() = true; the probe case needs the set to name %q",
					test.value, test.probe)
			}
			if holds := got.Holds(&types.Issue{ID: "bd-x", Labels: []string{"unrelated", test.probe}}); holds != test.want {
				t.Errorf("ProtectedLabelsFromSetting(%q).Holds(<labeled %q>) = %v, want %v",
					test.value, test.probe, holds, test.want)
			}
		})
	}
}

// TestProtectedLabelsHolds pins the hold-back predicate itself: a label the
// setting does not name holds nothing, a labeled row is held by any one of
// its labels, and the nil shapes — an empty set, a nil issue (the unreadable
// row the sweep recheck counts separately) — hold nothing.
func TestProtectedLabelsHolds(t *testing.T) {
	protected := ProtectedLabelsFromSetting(`["gt:merge-request","ops secrets"]`)

	for _, test := range []struct {
		name   string
		labels []string
		want   bool
	}{
		{"held by the first label", []string{"gt:merge-request"}, true},
		{"held by one label among many", []string{"needs-triage", "ops secrets", "docs"}, true},
		{"a label with a space matches exactly", []string{"ops secrets"}, true},
		{"not held by an unlabeled_tmp row", nil, false},
		{"not held by labels the setting does not name", []string{"docs", "needs-triage"}, false},
		{"not held by a case variant", []string{"Ops Secrets"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			issue := &types.Issue{ID: "bd-gc", Labels: test.labels}
			if got := protected.Holds(issue); got != test.want {
				t.Errorf("Holds(%v) = %v, want %v", test.labels, got, test.want)
			}
		})
	}

	if ProtectedLabelsFromSetting("").Holds(&types.Issue{ID: "bd-gc", Labels: []string{"gt:merge-request"}}) {
		t.Error(`ProtectedLabelsFromSetting("").Holds(<labeled row>) = true; the empty set must hold nothing`)
	}
	if protected.Holds(nil) {
		t.Error("Holds(nil) = true; a nil row is not held")
	}
}

// TestProtectedLabelsIsEmpty distinguishes the unset setting from one that
// names a label: doors print the skip line and JSON member only when the
// count is non-zero, so the empty set must report IsEmpty.
func TestProtectedLabelsIsEmpty(t *testing.T) {
	if !ProtectedLabelsFromSetting("").IsEmpty() {
		t.Error(`ProtectedLabelsFromSetting("").IsEmpty() = false`)
	}
	if !ProtectedLabelsFromSetting("null").IsEmpty() {
		t.Error(`ProtectedLabelsFromSetting("null").IsEmpty() = false; null unmarshals to no name`)
	}
	if !ProtectedLabelsFromSetting(`[]`).IsEmpty() {
		t.Error(`ProtectedLabelsFromSetting("[]").IsEmpty() = false; [] protects nothing`)
	}
	if ProtectedLabelsFromSetting("gt:merge-request").IsEmpty() {
		t.Error(`ProtectedLabelsFromSetting("gt:merge-request").IsEmpty() = true`)
	}
}

// TestValidateProtectedLabelsValue is the write-time syntax check of
// labels.protected: both spellings parse, a blank value unsets the key, `[]`
// protects nothing, and the forms whose lenient read would disagree about
// where a name ends (a non-array bracket value, a value naming no label, a
// name carrying a quote or a bracket) are refused. A space inside a name is
// allowed — labels may carry spaces.
func TestValidateProtectedLabelsValue(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
		want  bool // wantErr
	}{
		{"unset", "", false},
		{"blank", "   ", false},
		{"csv", "gt:merge-request,ops", false},
		{"csv with padding", " gt:merge-request , ops ", false},
		{"json", `["gt:merge-request","ops"]`, false},
		{"json protecting nothing", `[]`, false},
		{"a name with a space", `["ops secrets"]`, false},
		{"a name with a comma rides the JSON form", `["ops,secrets"]`, false},
		{"an unknown name is allowed", "some-orchestrators-label", false},

		{"a bracket value that is not a JSON array", "[gt:merge-request]", true},
		{"a truncated JSON array", `["gt:merge-request"`, true},
		{"a JSON array of non-strings", `["gt:merge-request",5]`, true},
		{"null names no label", "null", true},
		{"only separators name no label", ",", true},
		{"a name carrying a double quote", `"ops`, true},
		{"a JSON name carrying a single quote", `["op's"]`, true},
		{"a name carrying a backtick", "op`", true},
		{"a name carrying an opening bracket", "op[", true},
		{"a name carrying a closing bracket", "op]", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateProtectedLabelsValue(test.value)
			if (err != nil) != test.want {
				t.Fatalf("ValidateProtectedLabelsValue(%q) error = %v, want error = %v", test.value, err, test.want)
			}
		})
	}
}

// TestValidateSettingWriteChecksProtectedLabels pins that the settings-role
// write check routes a labels.protected value through the syntax check, with
// the role's typed refusal — the same terms types.retained is checked on.
func TestValidateSettingWriteChecksProtectedLabels(t *testing.T) {
	if _, err := ValidateSettingWrite("labels.protected", `["gt:merge-request"]`); err != nil {
		t.Fatalf("ValidateSettingWrite(labels.protected, [\"gt:merge-request\"]) = %v, want accepted", err)
	}
	if _, err := ValidateSettingWrite("labels.protected", "op["); err == nil {
		t.Fatal(`ValidateSettingWrite(labels.protected, "op[") = nil, want the typed refusal`)
	}
}
