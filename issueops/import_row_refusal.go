// Contributed by gascity from bd-enterprise (issueops/import_row_refusal.go@b5794e35)
// to OSS beads under the MIT license.
package issueops

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/steveyegge/beads/internal/jsonnul"
	"github.com/steveyegge/beads/internal/types"
)

// The row validation POST /v0/beads/issues:import applies before the
// Importer role runs (E9-S5, bts-xpw.3.9.6). It is library code rather than
// handler code so the handler stays a decode, entry, encode adapter and any
// other front door that takes interchange rows can apply the same refusals.

// ImportFutureSkew is how far past the importing host's clock a row's own
// timestamps may sit. A future updated_at would make a row "newest" forever
// and block every later import of it, so the bound is tight; it is not zero,
// because the exporting host's clock is not this one.
const ImportFutureSkew = 5 * time.Minute

// maxImportTitleBytes is the stored title's bound (VARCHAR(500), measured
// the way types.ValidateIssueTitle measures it).
const maxImportTitleBytes = 500

// importRowControlChar is the control-character set every stored string on
// the served surface is refused (httpapi's isControlChar spells the same set).
func importRowControlChar(r rune) bool {
	return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
}

// importRowShortField is one short-text column a row carries: its member name,
// the value, and the column's width in characters.
type importRowShortField struct {
	member string
	value  string
	width  int
}

// importRowIntField is one integer member a row carries that lands in a 32-bit
// INTEGER column.
type importRowIntField struct {
	member string
	value  int
}

// ImportRowRefusal applies the refusals that need no database to one decoded
// row, and returns the offending `param` and the detail ("" when the row
// passes). The vocabulary questions — is this status or type known here, is
// the priority in range, is the metadata well-formed — are the role's, which
// answers them against the workspace's own configuration and names the row.
//
// prefix is the row's path on the wire (`issues[3].issue`); every `param` it
// returns is a member path below it. A U+0000 anywhere in the row is refused
// first (importRowNUL), as the HTTP edge refuses it before any other check.
func ImportRowRefusal(prefix string, issue *types.Issue, now time.Time) (string, string) {
	at := func(member string) string { return prefix + "." + member }

	if param := importRowNUL(prefix, issue); param != "" {
		return param, jsonnul.Detail(param)
	}

	switch {
	case issue.ID == "":
		return at("id"), "every row carries its explicit `id`: a row without one would mint a fresh id on every retry, so a resumed import would duplicate it"
	case strings.Contains(issue.ID, ","):
		return at("id"), "`id` must not contain a comma"
	case strings.TrimSpace(issue.ID) != issue.ID:
		// listIssues' `id` filter refuses this shape, and it is how a client
		// reads rows back by id (import classification, export): an id that
		// lands with surrounding whitespace could never be addressed again.
		return at("id"), "`id` has leading or trailing whitespace; send the canonical id"
	case importRowShortText("id", issue.ID, types.MaxFieldLen) != "":
		return at("id"), importRowShortText("id", issue.ID, types.MaxFieldLen)
	case strings.TrimSpace(issue.Title) == "":
		return at("title"), "`title` must not be blank"
	case len(issue.Title) > maxImportTitleBytes:
		return at("title"), fmt.Sprintf("`title` is %d bytes; storage holds at most %d", len(issue.Title), maxImportTitleBytes)
	case strings.ContainsFunc(issue.Title, importRowControlChar):
		return at("title"), "`title` must not contain control characters"
	case issue.Status == "tombstone":
		return at("status"), "a `tombstone` row is a deletion marker from an older export, not an issue; drop it before importing"
	}

	fields := []importRowShortField{
		{"status", string(issue.Status), 32},
		{"issue_type", string(issue.IssueType), 32},
		{"assignee", issue.Assignee, types.MaxFieldLen},
		{"owner", issue.Owner, types.MaxFieldLen},
		{"created_by", issue.CreatedBy, types.MaxFieldLen},
		{"closed_by_session", issue.ClosedBySession, types.MaxFieldLen},
		{"lease_granted_node", issue.LeaseGrantedNode, types.MaxFieldLen},
		{"source_system", issue.SourceSystem, types.MaxFieldLen},
		{"spec_id", issue.SpecID, 1024},
		{"sender", issue.Sender, types.MaxFieldLen},
		{"wisp_type", string(issue.WispType), 32},
		{"storage_class", string(issue.StorageClass), 16},
		{"await_type", issue.AwaitType, 32},
		{"await_id", issue.AwaitID, types.MaxFieldLen},
		{"mol_type", string(issue.MolType), 32},
		{"work_type", string(issue.WorkType), 32},
		{"event_kind", issue.EventKind, 32},
		{"actor", issue.Actor, types.MaxFieldLen},
		{"target", issue.Target, types.MaxFieldLen},
	}
	if issue.ExternalRef != nil {
		fields = append(fields, importRowShortField{"external_ref", *issue.ExternalRef, types.MaxFieldLen})
	}
	if issue.CompactedAtCommit != nil {
		fields = append(fields, importRowShortField{"compacted_at_commit", *issue.CompactedAtCommit, 64})
	}
	for _, f := range fields {
		if detail := importRowShortText(f.member, f.value, f.width); detail != "" {
			return at(f.member), detail
		}
	}
	for i, label := range issue.Labels {
		if detail := importRowShortText(fmt.Sprintf("labels[%d]", i), label, types.MaxFieldLen); detail != "" {
			return at("labels"), detail
		}
	}
	// The integer members that land in 32-bit INTEGER columns on every
	// backend. A wider value is a driver error in the middle of the
	// transaction — a 500 for the caller's own input — so it is refused here.
	// priority is not listed: the role refuses anything outside 0-4 by name.
	ints := []importRowIntField{
		{"compaction_level", issue.CompactionLevel},
		{"original_size", issue.OriginalSize},
	}
	if issue.EstimatedMinutes != nil {
		ints = append(ints, importRowIntField{"estimated_minutes", *issue.EstimatedMinutes})
	}
	for _, n := range ints {
		if n.value < math.MinInt32 || n.value > math.MaxInt32 {
			return at(n.member), fmt.Sprintf("`%s` is %d; storage holds a 32-bit integer", n.member, n.value)
		}
	}

	// A row's own timestamps may not sit in the future. due_at, defer_until and
	// the lease times are exempt: they are legitimately ahead of now.
	horizon := now.Add(ImportFutureSkew)
	for _, ts := range []struct {
		member string
		value  *time.Time
	}{
		{"created_at", &issue.CreatedAt},
		{"updated_at", &issue.UpdatedAt},
		{"started_at", issue.StartedAt},
		{"closed_at", issue.ClosedAt},
	} {
		if ts.value != nil && ts.value.After(horizon) {
			return at(ts.member), importRowFutureDetail(ts.member)
		}
	}

	for j, dep := range issue.Dependencies {
		depAt := func(member string) string { return fmt.Sprintf("%s[%d].%s", at("dependencies"), j, member) }
		if dep == nil {
			return fmt.Sprintf("%s[%d]", at("dependencies"), j), "each entry of `dependencies` must be a JSON object"
		}
		// A row's dependencies are edges FROM that row, which is how
		// `bd export` writes them. The engine writes an edge from whatever
		// `issue_id` names, so another id would let one row wire edges onto a
		// different issue — or fail the whole request on a foreign key when it
		// names nothing.
		if dep.IssueID != "" && dep.IssueID != issue.ID {
			return depAt("issue_id"), "a row's `dependencies` are edges from that row: `issue_id` must be absent or equal to the row's own `id`"
		}
		for _, f := range []importRowShortField{
			{"id", dep.ID, types.MaxFieldLen},
			{"issue_id", dep.IssueID, types.MaxFieldLen},
			{"depends_on_id", dep.DependsOnID, types.MaxFieldLen},
			{"created_by", dep.CreatedBy, types.MaxFieldLen},
			{"thread_id", dep.ThreadID, types.MaxFieldLen},
		} {
			if detail := importRowShortText(f.member, f.value, f.width); detail != "" {
				return depAt(f.member), detail
			}
		}
		if dep.Type != "" && !dep.Type.IsValid() {
			return depAt("type"), fmt.Sprintf("`type` must be 1 to %d characters", types.MaxDependencyTypeLen)
		}
		if strings.ContainsFunc(string(dep.Type), importRowControlChar) {
			return depAt("type"), "`type` must not contain control characters"
		}
		// The edge's metadata is a JSON document carried as a string, and it
		// lands in a JSON column: anything else is a driver error mid-write.
		if dep.Metadata != "" && !json.Valid([]byte(dep.Metadata)) {
			return depAt("metadata"), "`metadata` must be a string holding a JSON document"
		}
		if dep.CreatedAt.After(horizon) {
			return depAt("created_at"), importRowFutureDetail("created_at")
		}
	}
	for j, comment := range issue.Comments {
		commentAt := func(member string) string { return fmt.Sprintf("%s[%d].%s", at("comments"), j, member) }
		if comment == nil {
			return fmt.Sprintf("%s[%d]", at("comments"), j), "each entry of `comments` must be a JSON object"
		}
		for _, f := range []importRowShortField{
			{"id", comment.ID, types.MaxFieldLen},
			{"issue_id", comment.IssueID, types.MaxFieldLen},
			{"author", comment.Author, types.MaxFieldLen},
		} {
			if detail := importRowShortText(f.member, f.value, f.width); detail != "" {
				return commentAt(f.member), detail
			}
		}
		if comment.CreatedAt.After(horizon) {
			return commentAt("created_at"), importRowFutureDetail("created_at")
		}
	}
	return "", ""
}

// importRowShortText bounds one short text to its column and refuses
// control characters, for the reason every stored string on this surface is
// refused them: these values land in columns renderers print.
func importRowShortText(member, value string, width int) string {
	if n := utf8.RuneCountInString(value); n > width {
		return fmt.Sprintf("`%s` is %d characters; storage holds at most %d", member, n, width)
	}
	if strings.ContainsFunc(value, importRowControlChar) {
		return "`" + member + "` must not contain control characters"
	}
	return ""
}

func importRowFutureDetail(member string) string {
	return fmt.Sprintf("`%s` is more than %s in the importing host's future; a future timestamp would make the row newest forever", member, ImportFutureSkew)
}

// importRowNUL reports the path of the first U+0000 the row carries, anywhere
// — a long text (description, notes, ...), a comment's text, the metadata
// document (a value or a key), a dependency's metadata document — or "".
//
// The HTTP edge refuses a NUL over the whole request body before it decodes a
// row (internal/httpapi's nul_refusal.go), so on the server this check never
// fires first. It is here for the OTHER caller: `bd import` over HTTPS runs
// this function over every row of the parsed file before it sends chunk 1
// (bts-xpw.3.9.24). Without it, a NUL in row k of chunk N would be refused only
// when chunk N was sent, after chunks 1..N-1 had landed. The row is walked in
// its interchange encoding with the same walk the edge uses (internal/jsonnul),
// so the `param` is the path the edge would name.
func importRowNUL(prefix string, issue *types.Issue) string {
	row := *issue
	if len(row.Metadata) > 0 && !json.Valid(row.Metadata) {
		// Metadata that is not a document cannot be re-encoded; the role
		// refuses it by name. Walk the rest of the row without it.
		row.Metadata = nil
	}
	encoded, err := json.Marshal(&row)
	if err != nil {
		return ""
	}
	path, _ := jsonnul.InValue(encoded, prefix, true, func(path string) bool {
		return importRowDependencyMetadata(prefix, path)
	})
	return path
}

// importRowDependencyMetadata reports whether path is
// `<prefix>.dependencies[<n>].metadata`: the one string member of a row that
// is a JSON DOCUMENT rather than text, so a `\u0000` escape inside it is a NUL
// the jsonb column cannot hold (httpapi's importDependencyMetadata).
func importRowDependencyMetadata(prefix, path string) bool {
	rest, ok := strings.CutPrefix(path, prefix+".dependencies[")
	if !ok {
		return false
	}
	index, ok := strings.CutSuffix(rest, "].metadata")
	if !ok {
		return false
	}
	_, err := strconv.ParseUint(index, 10, 64)
	return err == nil
}
