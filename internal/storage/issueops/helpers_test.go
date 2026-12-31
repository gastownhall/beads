package issueops

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

func TestNullString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		input  string
		isNil  bool
		expect string
	}{
		{name: "empty string returns nil", input: "", isNil: true},
		{name: "non-empty string returns value", input: "hello", isNil: false, expect: "hello"},
		{name: "whitespace is not empty", input: " ", isNil: false, expect: " "},
		{name: "tab is not empty", input: "\t", isNil: false, expect: "\t"},
		{name: "newline is not empty", input: "\n", isNil: false, expect: "\n"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := NullString(tc.input)
			if tc.isNil {
				if got != nil {
					t.Errorf("NullString(%q) = %v, want nil", tc.input, got)
				}
			} else {
				if got == nil {
					t.Fatalf("NullString(%q) = nil, want %q", tc.input, tc.expect)
				}
				if got.(string) != tc.expect {
					t.Errorf("NullString(%q) = %q, want %q", tc.input, got, tc.expect)
				}
			}
		})
	}
}

func TestNullStringPtr(t *testing.T) {
	t.Parallel()

	strVal := "hello"
	emptyStr := ""

	tests := []struct {
		name   string
		input  *string
		isNil  bool
		expect string
	}{
		{name: "nil pointer returns nil", input: nil, isNil: true},
		{name: "pointer to non-empty string returns value", input: &strVal, isNil: false, expect: "hello"},
		{name: "pointer to empty string returns empty string", input: &emptyStr, isNil: false, expect: ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := NullStringPtr(tc.input)
			if tc.isNil {
				if got != nil {
					t.Errorf("NullStringPtr() = %v, want nil", got)
				}
			} else {
				if got == nil {
					t.Fatalf("NullStringPtr() = nil, want %q", tc.expect)
				}
				if got.(string) != tc.expect {
					t.Errorf("NullStringPtr() = %q, want %q", got, tc.expect)
				}
			}
		})
	}
}

func TestNullInt(t *testing.T) {
	t.Parallel()

	zero := 0
	positive := 42
	negative := -1

	tests := []struct {
		name   string
		input  *int
		isNil  bool
		expect int
	}{
		{name: "nil pointer returns nil", input: nil, isNil: true},
		{name: "pointer to zero returns zero", input: &zero, isNil: false, expect: 0},
		{name: "pointer to positive returns value", input: &positive, isNil: false, expect: 42},
		{name: "pointer to negative returns value", input: &negative, isNil: false, expect: -1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := NullInt(tc.input)
			if tc.isNil {
				if got != nil {
					t.Errorf("NullInt() = %v, want nil", got)
				}
			} else {
				if got == nil {
					t.Fatalf("NullInt() = nil, want %d", tc.expect)
				}
				if got.(int) != tc.expect {
					t.Errorf("NullInt() = %d, want %d", got, tc.expect)
				}
			}
		})
	}
}

func TestNullIntVal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		input  int
		isNil  bool
		expect int
	}{
		{name: "zero returns nil", input: 0, isNil: true},
		{name: "positive returns value", input: 42, isNil: false, expect: 42},
		{name: "negative returns value", input: -1, isNil: false, expect: -1},
		{name: "one returns value", input: 1, isNil: false, expect: 1},
		{name: "large value returns value", input: 999999, isNil: false, expect: 999999},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := NullIntVal(tc.input)
			if tc.isNil {
				if got != nil {
					t.Errorf("NullIntVal(%d) = %v, want nil", tc.input, got)
				}
			} else {
				if got == nil {
					t.Fatalf("NullIntVal(%d) = nil, want %d", tc.input, tc.expect)
				}
				if got.(int) != tc.expect {
					t.Errorf("NullIntVal(%d) = %d, want %d", tc.input, got, tc.expect)
				}
			}
		})
	}
}

func TestJSONMetadata(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		input  []byte
		expect string
	}{
		{name: "nil returns empty object", input: nil, expect: "{}"},
		{name: "empty slice returns empty object", input: []byte{}, expect: "{}"},
		{name: "valid json object returned as-is", input: []byte(`{"key":"value"}`), expect: `{"key":"value"}`},
		{name: "valid empty json object", input: []byte(`{}`), expect: `{}`},
		{name: "valid json array", input: []byte(`[1,2,3]`), expect: `[1,2,3]`},
		{name: "invalid json returns empty object", input: []byte(`{bad json`), expect: "{}"},
		{name: "plain string is invalid json", input: []byte(`hello`), expect: "{}"},
		{name: "nested valid json", input: []byte(`{"a":{"b":1}}`), expect: `{"a":{"b":1}}`},
		{name: "valid json number", input: []byte(`42`), expect: `42`},
		{name: "valid json boolean", input: []byte(`true`), expect: `true`},
		{name: "valid json null", input: []byte(`null`), expect: `null`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := JSONMetadata(tc.input)
			if got != tc.expect {
				t.Errorf("JSONMetadata(%q) = %q, want %q", tc.input, got, tc.expect)
			}
		})
	}
}

func TestFormatJSONStringArray(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		input  []string
		expect string
	}{
		{name: "nil returns empty string", input: nil, expect: ""},
		{name: "empty slice returns empty string", input: []string{}, expect: ""},
		{name: "single element", input: []string{"a"}, expect: `["a"]`},
		{name: "multiple elements", input: []string{"a", "b", "c"}, expect: `["a","b","c"]`},
		{name: "elements with special chars", input: []string{"hello world", "foo\"bar"}, expect: `["hello world","foo\"bar"]`},
		{name: "elements with unicode", input: []string{"\u00e9"}, expect: `["é"]`},
		{name: "empty strings in array", input: []string{""}, expect: `[""]`},
		{name: "mixed empty and non-empty", input: []string{"", "a", ""}, expect: `["","a",""]`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := FormatJSONStringArray(tc.input)
			if got != tc.expect {
				t.Errorf("FormatJSONStringArray(%v) = %q, want %q", tc.input, got, tc.expect)
			}
		})
	}
}

func TestGetCustomStatusesTxParsesTypedConfigNames(t *testing.T) {
	t.Parallel()

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT name, category FROM custom_statuses ORDER BY name").
		WillReturnRows(sqlmock.NewRows([]string{"name", "category"}))
	mock.ExpectQuery("SELECT value FROM config WHERE `key` = \\?").
		WithArgs("status.custom").
		WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow("review:wip,on_hold:frozen"))
	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("db.Begin: %v", err)
	}
	mock.ExpectRollback()

	got, err := GetCustomStatusesTx(context.Background(), tx)
	if err != nil {
		t.Fatalf("GetCustomStatusesTx returned error: %v", err)
	}
	want := []string{"review", "on_hold"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("GetCustomStatusesTx() = %#v, want %#v", got, want)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("tx.Rollback: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestReadConfigPrefix(t *testing.T) {
	t.Parallel()

	t.Run("returns trimmed prefix", func(t *testing.T) {
		t.Parallel()

		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })

		mock.ExpectBegin()
		mock.ExpectQuery("SELECT value FROM config WHERE `key` = \\?").
			WithArgs("issue_prefix").
			WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow("gt-"))
		tx, err := db.Begin()
		if err != nil {
			t.Fatalf("db.Begin: %v", err)
		}
		mock.ExpectRollback()
		defer func() { _ = tx.Rollback() }()

		got, err := ReadConfigPrefix(context.Background(), tx)
		if err != nil {
			t.Fatalf("ReadConfigPrefix returned error: %v", err)
		}
		if got != "gt" {
			t.Fatalf("ReadConfigPrefix() = %q, want %q", got, "gt")
		}
	})

	t.Run("missing config row names the commands that initialize the prefix", func(t *testing.T) {
		t.Parallel()

		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock.New: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })

		mock.ExpectBegin()
		mock.ExpectQuery("SELECT value FROM config WHERE `key` = \\?").
			WithArgs("issue_prefix").
			WillReturnRows(sqlmock.NewRows([]string{"value"}))
		tx, err := db.Begin()
		if err != nil {
			t.Fatalf("db.Begin: %v", err)
		}
		mock.ExpectRollback()
		defer func() { _ = tx.Rollback() }()

		_, err = ReadConfigPrefix(context.Background(), tx)
		if err == nil {
			t.Fatal("ReadConfigPrefix() returned nil error, want error")
		}
		if !errors.Is(err, storage.ErrNotInitialized) {
			t.Fatalf("ReadConfigPrefix error = %v, want ErrNotInitialized", err)
		}
		msg := err.Error()
		if !containsAll(msg,
			"issue_prefix config is missing",
			"bd init --prefix",
			"bd bootstrap",
		) {
			t.Fatalf("ReadConfigPrefix error missing actionable recovery commands: %s", msg)
		}
	})
}

// TestReadConfigPrefixDoesNotRecommendInertYAMLKey pins GH#5916: the message
// used to tell an operator to "use key 'issue-prefix', not 'issue_prefix'" in
// config.yaml, but this gate only ever reads the database's config table. The
// YAML key is SET here and the gate still fails, so the recommendation sent
// operators to commit a tracked field that changes nothing and misleads the
// next reader.
//
// Not parallel: it initializes and mutates the process-global viper config.
// BEADS_TEST_IGNORE_REPO_CONFIG keeps the checkout's own tracked config.yaml
// out of the picture, so only the value injected below is in effect.
func TestReadConfigPrefixDoesNotRecommendInertYAMLKey(t *testing.T) {
	t.Setenv("BEADS_TEST_IGNORE_REPO_CONFIG", "1")
	if err := config.Initialize(); err != nil {
		t.Fatalf("config.Initialize: %v", err)
	}
	defer config.ResetForTesting()
	config.Set("issue-prefix", "skills")

	if got := config.GetString("issue-prefix"); got != "skills" {
		t.Fatalf("precondition: config.GetString(issue-prefix) = %q, want %q — the assertions below would be vacuous", got, "skills")
	}

	_, mock, tx := beginMockTx(t)
	mock.ExpectQuery("SELECT value FROM config WHERE `key` = \\?").
		WithArgs("issue_prefix").
		WillReturnRows(sqlmock.NewRows([]string{"value"}))

	_, err := ReadConfigPrefix(context.Background(), tx)
	if err == nil {
		t.Fatal("ReadConfigPrefix() returned nil error, want error: the YAML key must not satisfy this gate")
	}
	if !errors.Is(err, storage.ErrNotInitialized) {
		t.Fatalf("ReadConfigPrefix error = %v, want ErrNotInitialized", err)
	}

	msg := err.Error()
	if strings.Contains(msg, "use key 'issue-prefix'") {
		t.Fatalf("ReadConfigPrefix recommends a config.yaml key that does not satisfy it: %s", msg)
	}
	if !containsAll(msg, "bd init --prefix", "bd bootstrap") {
		t.Fatalf("ReadConfigPrefix error missing actionable recovery commands: %s", msg)
	}
}

func containsAll(s string, parts ...string) bool {
	for _, part := range parts {
		if !strings.Contains(s, part) {
			return false
		}
	}
	return true
}

func TestIsWisp(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		issue     *types.Issue
		expectVal bool
	}{
		{
			name:      "neither ephemeral nor no_history",
			issue:     &types.Issue{Ephemeral: false, NoHistory: false},
			expectVal: false,
		},
		{
			name:      "ephemeral only",
			issue:     &types.Issue{Ephemeral: true, NoHistory: false},
			expectVal: true,
		},
		{
			name:      "no_history only",
			issue:     &types.Issue{Ephemeral: false, NoHistory: true},
			expectVal: true,
		},
		{
			name:      "both ephemeral and no_history",
			issue:     &types.Issue{Ephemeral: true, NoHistory: true},
			expectVal: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := IsWisp(tc.issue)
			if got != tc.expectVal {
				t.Errorf("IsWisp() = %v, want %v", got, tc.expectVal)
			}
		})
	}
}

func TestTableRouting(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		issue     *types.Issue
		wantIssue string
		wantEvent string
	}{
		{
			name:      "regular issue routes to issues/events",
			issue:     &types.Issue{Ephemeral: false, NoHistory: false},
			wantIssue: "issues",
			wantEvent: "events",
		},
		{
			name:      "ephemeral routes to wisps/wisp_events",
			issue:     &types.Issue{Ephemeral: true},
			wantIssue: "wisps",
			wantEvent: "wisp_events",
		},
		{
			name:      "no_history routes to wisps/wisp_events",
			issue:     &types.Issue{NoHistory: true},
			wantIssue: "wisps",
			wantEvent: "wisp_events",
		},
		{
			name:      "both flags routes to wisps/wisp_events",
			issue:     &types.Issue{Ephemeral: true, NoHistory: true},
			wantIssue: "wisps",
			wantEvent: "wisp_events",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotIssue, gotEvent := TableRouting(tc.issue)
			if gotIssue != tc.wantIssue {
				t.Errorf("TableRouting() issueTable = %q, want %q", gotIssue, tc.wantIssue)
			}
			if gotEvent != tc.wantEvent {
				t.Errorf("TableRouting() eventTable = %q, want %q", gotEvent, tc.wantEvent)
			}
		})
	}
}

// GH#8891: an import upsert that advances updated_at must carry these columns
// with it, and updated_at must stay last so the stale guard compares the stored
// value. Every other upsert keeps them, and source_system is written once.
func TestIssueUpsertAssignmentsSchedulingFields(t *testing.T) {
	for _, stale := range []bool{false, true} {
		for _, imp := range []bool{false, true} {
			sql := issueUpsertAssignments("issues", storage.BatchCreateOptions{RejectStaleUpserts: stale, RewriteSchedulingFields: imp})
			updatedAt := strings.Index(sql, "updated_at = ")
			for _, col := range []string{"due_at", "defer_until", "spec_id", "pinned"} {
				at := strings.Index(sql, col+" = ")
				if imp && (at < 0 || at > updatedAt) {
					t.Errorf("stale=%t import: %s assignment at %d, want present before updated_at at %d", stale, col, at, updatedAt)
				}
				if !imp && at >= 0 {
					t.Errorf("stale=%t: %s must not be rewritten outside an import: %s", stale, col, sql)
				}
			}
			if strings.Contains(sql, "source_system = ") {
				t.Errorf("stale=%t import=%t: source_system must not be rewritten by an upsert: %s", stale, imp, sql)
			}
		}
	}
}

// GH#8891: when an import row wins, an empty scheduling field clears the stored
// one only if the row carried its key, and content_hash describes the result.
func TestResolveImportRow(t *testing.T) {
	due := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	later := due.Add(time.Hour)
	stored := types.Issue{ID: "bd-1", Title: "old", DueAt: &due, DeferUntil: &due, SpecID: "spec-a", Pinned: true}
	stored.ContentHash = stored.ComputeContentHash()
	incoming := func(mutate func(*types.Issue)) types.Issue {
		row := types.Issue{ID: "bd-1", Title: "new"}
		mutate(&row)
		row.ContentHash = row.ComputeContentHash()
		return row
	}
	for _, tc := range []struct {
		name       string
		row        types.Issue
		due, until *time.Time
		spec       string
		pinned     bool
	}{
		{"no keys keeps all", incoming(func(*types.Issue) {}), &due, &due, "spec-a", true},
		{"all keys clears all", incoming(func(i *types.Issue) {
			i.ImportKeys = types.ImportKeys{DueAt: true, DeferUntil: true, SpecID: true, Pinned: true}
		}), nil, nil, "", false},
		{"one key clears one", incoming(func(i *types.Issue) { i.ImportKeys.SpecID = true }), &due, &due, "", true},
		{"values need no key", incoming(func(i *types.Issue) { i.DueAt, i.SpecID = &later, "spec-b" }), &later, &due, "spec-b", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, storedBefore := tc.row, stored
			got := ResolveImportRow(&stored, &tc.row)
			if got.DueAt != tc.due || got.DeferUntil != tc.until || got.SpecID != tc.spec || got.Pinned != tc.pinned {
				t.Errorf("got due %v defer %v spec %q pinned %t", got.DueAt, got.DeferUntil, got.SpecID, got.Pinned)
			}
			if got.Title != "new" {
				t.Errorf("title = %q, want the incoming one", got.Title)
			}
			if want := got.ComputeContentHash(); got.ContentHash != want {
				t.Errorf("content hash = %s, want %s", got.ContentHash, want)
			}
			if tc.row.SpecID != before.SpecID || tc.row.Pinned != before.Pinned || tc.row.DueAt != before.DueAt ||
				tc.row.ContentHash != before.ContentHash || stored.ContentHash != storedBefore.ContentHash {
				t.Error("an argument was modified; a retried transaction would see the change")
			}
		})
	}
}

// GH#8891: an equal-timestamp row only fills what the stored row has empty. A
// stored false or empty value may be a deliberate clear; the fill still
// happens, and is named, because the stored row cannot tell the two apart.
func TestFillTiedImportRow(t *testing.T) {
	due := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	later := due.Add(time.Hour)
	full := types.Issue{ID: "bd-1", Title: "theirs", DueAt: &later, DeferUntil: &later, SpecID: "spec-b", Pinned: true}
	explicitEmpty := types.Issue{ID: "bd-1", ImportKeys: types.ImportKeys{DueAt: true, DeferUntil: true, SpecID: true, Pinned: true}}
	for _, tc := range []struct {
		name             string
		stored, incoming types.Issue
		filled           []string
		due              *time.Time
		spec             string
	}{
		{"empty row is filled", types.Issue{ID: "bd-1", Title: "ours"}, full, []string{"due_at", "defer_until", "spec_id", "pinned"}, &later, "spec-b"},
		{"set fields are kept", types.Issue{ID: "bd-1", Title: "ours", DueAt: &due, SpecID: "spec-a"}, full, []string{"defer_until", "pinned"}, &due, "spec-a"},
		{"nothing is cleared", types.Issue{ID: "bd-1", Title: "ours", DueAt: &due, SpecID: "spec-a"}, explicitEmpty, nil, &due, "spec-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.stored.ContentHash = tc.stored.ComputeContentHash()
			got, filled := FillTiedImportRow(&tc.stored, &tc.incoming)
			if !slices.Equal(filled, tc.filled) {
				t.Errorf("filled = %v, want %v", filled, tc.filled)
			}
			if got.DueAt != tc.due || got.SpecID != tc.spec || got.Title != "ours" {
				t.Errorf("got due %v spec %q title %q", got.DueAt, got.SpecID, got.Title)
			}
			if want := got.ComputeContentHash(); got.ContentHash != want {
				t.Errorf("content hash = %s, want %s", got.ContentHash, want)
			}
			if _, again := FillTiedImportRow(got, &tc.incoming); len(again) != 0 {
				t.Errorf("a second fill filled %v, want nothing", again)
			}
		})
	}
}
