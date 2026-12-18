package issueops

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestWithJournalProvenanceCleansItsValues pins the promise that a label can
// never fail the write it describes. The journal row commits in the mutation's
// own transaction, so a value the server would refuse (wider than the column,
// or not valid UTF-8) would roll the user's write back.
func TestWithJournalProvenanceCleansItsValues(t *testing.T) {
	long := strings.Repeat("m", MaxJournalProvenanceLen+45)
	// Multi-byte characters: the column's width is in characters, so the cut
	// must count characters, and it must not split one.
	wide := strings.Repeat("é", MaxJournalProvenanceLen+3)

	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"as written", "vendor-model-9", "vendor-model-9"},
		{"surrounding space", "  vendor-model-9\n", "vendor-model-9"},
		{"only space", " \t ", ""},
		{"at the width", long[:MaxJournalProvenanceLen], long[:MaxJournalProvenanceLen]},
		{"over the width", long, long[:MaxJournalProvenanceLen]},
		{"over the width, multi-byte", wide, strings.Repeat("é", MaxJournalProvenanceLen)},
		{"invalid UTF-8", "model\xff-9", "model-9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithJournalProvenance(context.Background(), JournalProvenance{ModelID: tc.in, SessionID: tc.in})
			got := journalProvenanceFrom(ctx)
			if got.ModelID != tc.want || got.SessionID != tc.want {
				t.Fatalf("provenance = %+q, want both %q", got, tc.want)
			}
			if !utf8.ValidString(got.ModelID) {
				t.Errorf("ModelID %q is not valid UTF-8", got.ModelID)
			}
			if n := utf8.RuneCountInString(got.ModelID); n > MaxJournalProvenanceLen {
				t.Errorf("ModelID is %d characters, over the column's %d", n, MaxJournalProvenanceLen)
			}
		})
	}
}

// TestJournalProvenanceFromAnUnsetContext: nothing set means "" for both, the
// value every row written before the columns existed reads as.
func TestJournalProvenanceFromAnUnsetContext(t *testing.T) {
	if got := journalProvenanceFrom(context.Background()); got != (JournalProvenance{}) {
		t.Fatalf("provenance from a plain context = %+v, want the zero value", got)
	}
}

// TestJournalInsertNamesTheProvenanceColumnsTheShapeHas pins both halves of the
// adaptive writer for the two columns: on a table that has them the INSERT
// names them and binds the context's values beside actor, and on a table that
// lacks them it names neither, so the write still lands.
func TestJournalInsertNamesTheProvenanceColumnsTheShapeHas(t *testing.T) {
	provenance := JournalProvenance{ModelID: "vendor-model-9", SessionID: "session-abc"}

	query, args := journalInsert(canonicalJournalShape, 7, EventUpdate, "bd-1", "alice", provenance, "{}", nil, nil)
	const wantColumns = "(seq, ts, op, issue_id, actor, model_id, session_id, issue_json, dep_json, comment_json)"
	if !strings.Contains(query, wantColumns) {
		t.Fatalf("canonical INSERT = %q, want column list %s", query, wantColumns)
	}
	if len(args) != 10 {
		t.Fatalf("canonical INSERT binds %d arguments, want 10", len(args))
	}
	if args[4] != "alice" || args[5] != provenance.ModelID || args[6] != provenance.SessionID {
		t.Errorf("canonical INSERT binds actor, model_id, session_id = %v, %v, %v; want alice, %s, %s",
			args[4], args[5], args[6], provenance.ModelID, provenance.SessionID)
	}

	before := &JournalShape{HasActor: true, HasIssueJSON: true, HasDepJSON: true, HasCommentJSON: true}
	query, args = journalInsert(before, 7, EventUpdate, "bd-1", "alice", provenance, "{}", nil, nil)
	if strings.Contains(query, "model_id") || strings.Contains(query, "session_id") {
		t.Fatalf("INSERT on a table without the columns names one: %q", query)
	}
	if len(args) != 8 {
		t.Fatalf("INSERT on a table without the columns binds %d arguments, want 8", len(args))
	}
	if got := before.missingOptional(); strings.Join(got, ",") != "model_id,session_id" {
		t.Errorf("missingOptional = %v, want [model_id session_id]", got)
	}

	// Each column stands alone: a table with one of the two names only it.
	onlySession := &JournalShape{HasActor: true, HasSessionID: true, HasIssueJSON: true, HasDepJSON: true, HasCommentJSON: true}
	query, args = journalInsert(onlySession, 7, EventUpdate, "bd-1", "alice", provenance, "{}", nil, nil)
	if strings.Contains(query, "model_id") || !strings.Contains(query, "actor, session_id, issue_json") {
		t.Fatalf("INSERT on a table with session_id alone = %q", query)
	}
	if len(args) != 9 || args[5] != provenance.SessionID {
		t.Errorf("INSERT on a table with session_id alone binds %v", args)
	}
}

// TestOptionalJournalColumnsMatchTheShape keeps the documented column list and
// the shape's fields from drifting: every optional column the list names is
// one the canonical shape has and missingOptional can report.
func TestOptionalJournalColumnsMatchTheShape(t *testing.T) {
	none := &JournalShape{}
	if got, want := strings.Join(none.missingOptional(), ","), strings.Join(optionalJournalColumns, ","); got != want {
		t.Errorf("missingOptional on an empty shape = %q, want every optional column in order: %q", got, want)
	}
	if got := canonicalJournalShape.missingOptional(); len(got) != 0 {
		t.Errorf("the canonical shape reports missing columns: %v", got)
	}
}
