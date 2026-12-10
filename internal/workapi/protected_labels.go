package workapi

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/steveyegge/beads/internal/types"
)

// ProtectedLabels is the set of stored labels the workspace's
// labels.protected setting (issueops.SettingKeyLabelsProtected) holds beads
// back from every bulk cleanup door. It is the label-shaped sibling of the
// retained-type set (RetainedTypesFromSetting): beads owns the mechanism and
// each workspace names the labels its orchestration still needs, so no
// product's label is hard-coded here.
//
// It is a database-free value: a caller reads the setting on the snapshot
// that selects the rows (or the transaction that deletes them) and hands the
// parsed set to the hold-back, so the rows, their labels and the rule that
// protects them all come from one read. ProtectedLabelsFromSetting is the one
// lenient read; an unset or empty value yields the empty set, which holds
// nothing back.
type ProtectedLabels struct {
	labels map[string]bool
}

// ProtectedLabelsFromSetting parses the workspace's labels.protected setting
// (issueops.SettingKeyLabelsProtected) into the set of labels it protects,
// through ParseTypeList — the parse types.custom and types.retained take, so
// one parser reads every list-valued setting. An unset or blank value
// protects nothing. Matching is EXACT: no alias table and no case folding,
// because a label is an arbitrary string its owner spells deliberately, and
// over-matching here is not the safe direction it is for a typed vocabulary
// (a canonicalized `Chore` would protect a bead labeled `chore` that the
// workspace never named).
func ProtectedLabelsFromSetting(value string) ProtectedLabels {
	names := ParseTypeList(value)
	if len(names) == 0 {
		return ProtectedLabels{}
	}
	labels := make(map[string]bool, len(names))
	for _, name := range names {
		labels[name] = true
	}
	return ProtectedLabels{labels: labels}
}

// IsEmpty reports whether the set names no label — an unset setting — and so
// holds nothing back anywhere.
func (p ProtectedLabels) IsEmpty() bool {
	return len(p.labels) == 0
}

// Holds reports whether issue carries one of the protected labels. It is
// nil-safe on both sides: an empty set holds nothing, and a nil issue — the
// unreadable-row shape the sweep recheck counts separately — is not held.
//
// CALLERS MUST HYDRATE LABELS. Labels ride the issue row on every default
// search (SearchIssues and its tx/uow/wire bodies hydrate them unless the
// filter sets SkipLabels, and the lite projection drops them), so a filter
// feeding a delete path may set neither SkipLabels nor Lite: a row whose
// labels failed to load looks unlabeled_tmp, and an unlabeled_tmp row is deleted.
// The wisp gc cascade hydrates its children through GetIssuesByIDs, whose
// port returns label read errors rather than dropping them for exactly this
// reason.
func (p ProtectedLabels) Holds(issue *types.Issue) bool {
	if len(p.labels) == 0 || issue == nil {
		return false
	}
	for _, label := range issue.Labels {
		if p.labels[label] {
			return true
		}
	}
	return false
}

// labelListForbiddenRunes are the characters a protected-label entry may not
// carry: the quotes and brackets whose presence makes the JSON-array and
// comma-separated forms of the setting disagree about where a name ends. A
// space is allowed — labels may carry spaces — and a comma is the
// comma-form separator, so neither is forbidden.
const labelListForbiddenRunes = "\"'`[]"

// ValidateProtectedLabelsValue is the write-time check of a labels.protected
// value (issueops.SettingKeyLabelsProtected). It checks SYNTAX ONLY, exactly
// as ValidateRetainedTypesValue does for types.retained: that the value is a
// list ParseTypeList reads the way the operator wrote it. Spelling is the
// reader's job, and the reader matches exactly, so a name bd does not know is
// allowed — it protects nothing until a bead carries it.
//
// It refuses a value that opens with '[' but is not a JSON array of strings,
// a non-blank value that names no label (`null`, `,`), and a name containing
// a quote or a bracket. An empty or blank value unsets the key and `[]`
// protects nothing; both are allowed.
func ValidateProtectedLabelsValue(value string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var names []string
		if err := json.Unmarshal([]byte(trimmed), &names); err != nil {
			return fmt.Errorf("%q is not a JSON array of label names (write [\"ops\",\"secrets\"] or ops,secrets): %v", value, err)
		}
		if len(names) == 0 {
			return nil
		}
	}
	names := ParseTypeList(trimmed)
	if len(names) == 0 {
		return fmt.Errorf("%q names no label (write [\"ops\",\"secrets\"] or ops,secrets; [] protects nothing, and an empty value unsets the key)", value)
	}
	for _, name := range names {
		if strings.ContainsAny(name, labelListForbiddenRunes) {
			return fmt.Errorf("label name %q contains a quote or a bracket: name each label once, as [\"ops\",\"secrets\"] or ops,secrets", name)
		}
	}
	return nil
}
