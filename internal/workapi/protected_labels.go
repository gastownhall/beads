package workapi

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/steveyegge/beads/internal/types"
)

// ProtectedLabels is the set of labels the workspace's labels.protected
// setting (issueops.SettingKeyLabelsProtected) names. A row carrying any of
// them is never deleted by a bulk cleanup that honors the setting.
//
// The zero value protects nothing, so a door that does not read the setting
// still compiles; the doors that must read it are listed on the setting.
type ProtectedLabels map[string]struct{}

// ProtectedLabelsFromSetting is THE ONE READ of labels.protected: the stored
// value parsed leniently, in the JSON-array or comma-separated form
// ParseTypeList takes, each entry trimmed. An unset or blank value protects
// nothing. What may be stored is decided at write time by
// ValidateProtectedLabelsValue.
//
// THE READ ALSO SPLITS A NAME THE WRITE CHECK WOULD REFUSE, as
// RetainedTypesFromSetting does. A route that skips
// ValidateProtectedLabelsValue (an older bd, `bd sql`, a Dolt pull) can store
// `[gt:merge-request]`, `"gt:merge-request"` or `['gt:merge-request']`, which
// ParseTypeList reads as one name no row carries. So each name also protects
// every trimmed fragment of it between the characters no protected label may
// hold (labelNameForbiddenRunes): such a value protects gt:merge-request
// rather than nothing. Matching can only over-protect, never protect nothing
// in silence. A name the check accepts has no such character, so the split
// adds nothing to it.
func ProtectedLabelsFromSetting(value string) ProtectedLabels {
	names := ParseTypeList(value)
	if len(names) == 0 {
		return nil
	}
	protected := make(ProtectedLabels, len(names))
	for _, name := range names {
		protected[name] = struct{}{}
		for _, fragment := range strings.FieldsFunc(name, isLabelNameForbiddenRune) {
			if fragment = strings.TrimSpace(fragment); fragment != "" {
				protected[fragment] = struct{}{}
			}
		}
	}
	return protected
}

// labelNameForbiddenRunes are the characters a labels.protected entry may not
// hold: a stored entry carrying one is a mis-written list, which the write
// check refuses and the read splits on. Whitespace is allowed, because a label
// may contain it.
const labelNameForbiddenRunes = "\"'`[],"

// isLabelNameForbiddenRune reports whether r is one of labelNameForbiddenRunes.
func isLabelNameForbiddenRune(r rune) bool {
	return strings.ContainsRune(labelNameForbiddenRunes, r)
}

// Holds reports whether issue carries a protected label. It is nil-safe: a
// nil issue, a nil or empty set and a row with no labels all report false.
//
// IT READS issue.Labels AS GIVEN, so the caller must hand it rows whose labels
// were hydrated: no selection feeding a delete path may set SkipLabels or
// Lite, or a protected row reads as unlabelled and is deleted.
func (p ProtectedLabels) Holds(issue *types.Issue) bool {
	if len(p) == 0 || issue == nil {
		return false
	}
	for _, label := range issue.Labels {
		if _, ok := p[label]; ok {
			return true
		}
	}
	return false
}

// ValidateProtectedLabelsValue is the write-time check of a labels.protected
// value. It refuses a value that opens with '[' but is not a JSON array of
// strings, and a non-blank value that names no label (`null`, `,`, `[""]`),
// because either would read as protecting nothing while the operator meant
// something. An empty value unsets the key and `[]` protects nothing; both are
// allowed. A label name containing a comma, a quote or a bracket is refused:
// it is a mis-written list that would match no stored label.
func ValidateProtectedLabelsValue(value string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var names []string
		if err := json.Unmarshal([]byte(trimmed), &names); err != nil {
			return fmt.Errorf("%q is not a JSON array of labels (write [\"a\",\"b\"] or a,b): %v", value, err)
		}
		if len(names) == 0 {
			return nil
		}
	}
	names := ParseTypeList(trimmed)
	if len(names) == 0 {
		return fmt.Errorf("%q names no label (write [\"a\",\"b\"] or a,b; [] protects nothing, and an empty value unsets the key)", value)
	}
	for _, name := range names {
		if strings.ContainsAny(name, labelNameForbiddenRunes) {
			return fmt.Errorf("label %q contains a quote, a bracket or a comma: name each label once, as [\"a\",\"b\"] or a,b", name)
		}
	}
	return nil
}
