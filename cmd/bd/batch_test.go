package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

func TestTokenizeBatchLine(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    []string
		wantErr bool
	}{
		{
			name: "simple",
			in:   "close bd-1 done",
			want: []string{"close", "bd-1", "done"},
		},
		{
			name: "tabs and spaces",
			in:   "close\tbd-1  done",
			want: []string{"close", "bd-1", "done"},
		},
		{
			name: "quoted with spaces",
			in:   `update bd-2 title="hello world"`,
			want: []string{"update", "bd-2", "title=hello world"},
		},
		{
			name: "escaped quote",
			in:   `create bug 1 "say \"hi\""`,
			want: []string{"create", "bug", "1", `say "hi"`},
		},
		{
			name: "escaped backslash",
			in:   `create bug 1 "back\\slash"`,
			want: []string{"create", "bug", "1", `back\slash`},
		},
		{
			name:    "unterminated quote",
			in:      `close bd-1 "oops`,
			wantErr: true,
		},
		{
			name: "empty string",
			in:   "",
			want: nil,
		},
		{
			name: "empty quoted",
			in:   `update bd-1 title=""`,
			want: []string{"update", "bd-1", "title="},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tokenizeBatchLine(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("tokenizeBatchLine(%q) err = %v, wantErr %v", tt.in, err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("tokenizeBatchLine(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestParseBatchScript(t *testing.T) {
	script := `# leading comment
# another
close bd-1 stale

update bd-2 status=in_progress priority=1
create task 2 "triage the backlog"
dep add bd-3 bd-4
dep add bd-3 bd-5 related
dep remove bd-6 bd-7
dep rm bd-8 bd-9
`
	ops, err := parseBatchScript(strings.NewReader(script))
	if err != nil {
		t.Fatalf("parseBatchScript: %v", err)
	}
	wantCmds := []string{
		"close",
		"update",
		"create",
		"dep.add",
		"dep.add",
		"dep.remove",
		"dep.remove",
	}
	if len(ops) != len(wantCmds) {
		t.Fatalf("got %d ops, want %d: %+v", len(ops), len(wantCmds), ops)
	}
	for i, op := range ops {
		if op.cmd != wantCmds[i] {
			t.Errorf("op %d: cmd = %q, want %q", i, op.cmd, wantCmds[i])
		}
		if op.line == 0 {
			t.Errorf("op %d: line number not set", i)
		}
	}

	// Spot check: create title is one token via quoting
	create := ops[2]
	if create.cmd != "create" {
		t.Fatalf("expected create, got %q", create.cmd)
	}
	if len(create.args) != 3 {
		t.Fatalf("create args = %v, want 3 tokens", create.args)
	}
	if create.args[2] != "triage the backlog" {
		t.Errorf("create title = %q, want %q", create.args[2], "triage the backlog")
	}

	// dep.add with type
	depWithType := ops[4]
	if depWithType.cmd != "dep.add" || len(depWithType.args) != 3 || depWithType.args[2] != "related" {
		t.Errorf("dep.add with type mismatch: %+v", depWithType)
	}
}

func TestParseBatchScript_Empty(t *testing.T) {
	ops, err := parseBatchScript(strings.NewReader(""))
	if err != nil {
		t.Fatalf("parseBatchScript empty: %v", err)
	}
	if len(ops) != 0 {
		t.Errorf("expected 0 ops, got %d", len(ops))
	}
}

func TestParseBatchScript_OnlyCommentsAndBlank(t *testing.T) {
	ops, err := parseBatchScript(strings.NewReader("# comment\n\n  \n# another\n"))
	if err != nil {
		t.Fatalf("parseBatchScript: %v", err)
	}
	if len(ops) != 0 {
		t.Errorf("expected 0 ops, got %d", len(ops))
	}
}

func TestParseBatchScript_UnsupportedCommand(t *testing.T) {
	_, err := parseBatchScript(strings.NewReader("show bd-1\n"))
	if err == nil {
		t.Fatal("expected error for unsupported command")
	}
	if !strings.Contains(err.Error(), "unsupported batch command") {
		t.Errorf("error should mention unsupported command, got: %v", err)
	}
	if !strings.Contains(err.Error(), "line 1") {
		t.Errorf("error should include line number, got: %v", err)
	}
}

func TestParseBatchScript_UnsupportedCommandOnLaterLine(t *testing.T) {
	script := "close bd-1\nshow bd-2\n"
	_, err := parseBatchScript(strings.NewReader(script))
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "line 2") {
		t.Errorf("error should include line 2, got: %v", err)
	}
}

func TestParseBatchScript_DepRequiresSubcommand(t *testing.T) {
	_, err := parseBatchScript(strings.NewReader("dep\n"))
	if err == nil {
		t.Fatal("expected error for bare 'dep'")
	}
	if !strings.Contains(err.Error(), "subcommand") {
		t.Errorf("error should mention subcommand, got: %v", err)
	}
}

func TestParseBatchScript_DepUnknownSubcommand(t *testing.T) {
	_, err := parseBatchScript(strings.NewReader("dep list bd-1\n"))
	if err == nil {
		t.Fatal("expected error for unknown dep subcommand")
	}
	if !strings.Contains(err.Error(), "dep subcommand") {
		t.Errorf("error should mention dep subcommand, got: %v", err)
	}
}

func TestParseBatchScript_UnterminatedQuote(t *testing.T) {
	_, err := parseBatchScript(strings.NewReader(`create task 1 "oops`))
	if err == nil {
		t.Fatal("expected error for unterminated quote")
	}
}

func TestParseUpdateKVs(t *testing.T) {
	tests := []struct {
		name    string
		in      []string
		want    map[string]interface{}
		wantErr bool
	}{
		{
			name: "status and priority",
			in:   []string{"status=in_progress", "priority=1"},
			want: map[string]interface{}{"status": "in_progress", "priority": 1},
		},
		{
			name: "title",
			in:   []string{"title=new title"},
			want: map[string]interface{}{"title": "new title"},
		},
		{
			name: "assignee blank allowed (unassign)",
			in:   []string{"assignee="},
			want: map[string]interface{}{"assignee": ""},
		},
		{
			name: "assignee bare dash clears (bd-wkcfuz)",
			in:   []string{"assignee=-"},
			want: map[string]interface{}{"assignee": ""},
		},
		{
			name: "assignee whitespace-only clears (bd-wkcfuz)",
			in:   []string{"assignee= \t "},
			want: map[string]interface{}{"assignee": ""},
		},
		{
			name: "assignee spaced dash clears (#8203)",
			in:   []string{"assignee= - "},
			want: map[string]interface{}{"assignee": ""},
		},
		{
			name: "assignee names kept verbatim",
			in:   []string{"assignee=a-b", "title=t"},
			want: map[string]interface{}{"assignee": "a-b", "title": "t"},
		},
		{
			name: "assignee double dash kept verbatim",
			in:   []string{"assignee=--"},
			want: map[string]interface{}{"assignee": "--"},
		},
		{
			name: "assignee spaced name kept verbatim",
			in:   []string{"assignee= alice "},
			want: map[string]interface{}{"assignee": " alice "},
		},
		{
			name:    "unsupported key",
			in:      []string{"description=foo"},
			wantErr: true,
		},
		{
			name:    "missing equals",
			in:      []string{"status"},
			wantErr: true,
		},
		{
			name:    "invalid priority",
			in:      []string{"priority=high"},
			wantErr: true,
		},
		{
			name:    "empty status",
			in:      []string{"status="},
			wantErr: true,
		},
		{
			name:    "empty title",
			in:      []string{"title="},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseUpdateKVs(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseUpdateKVs err = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseUpdateKVs = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestBatchDepAddEdge pins the edge a `dep add` line builds on both backends,
// and that the line asks the dotted-id hierarchy rule before either backend
// writes: the refusal is the role's own typed error, so a batch prints the
// sentence `bd dep add` prints and rolls back on it.
func TestBatchDepAddEdge(t *testing.T) {
	tooLong := strings.Repeat("x", types.MaxDependencyTypeLen+1)
	tests := []struct {
		name       string
		args       []string
		want       *types.Dependency
		wantErr    string
		wantDotted bool
	}{
		{
			name: "default type is blocks",
			args: []string{"bd-1", "bd-2"},
			want: &types.Dependency{IssueID: "bd-1", DependsOnID: "bd-2", Type: types.DepBlocks},
		},
		{
			name: "explicit type",
			args: []string{"bd-1", "bd-2", "related"},
			want: &types.Dependency{IssueID: "bd-1", DependsOnID: "bd-2", Type: types.DepRelated},
		},
		{
			name:    "missing to-id",
			args:    []string{"bd-1"},
			wantErr: "dep add requires <from-id> <to-id>",
		},
		{
			name:    "invalid type",
			args:    []string{"bd-1", "bd-2", tooLong},
			wantErr: `dep add: invalid dependency type "` + tooLong + `"`,
		},
		{
			name:       "dotted child gated on its own parent",
			args:       []string{"bd-abc.1", "bd-abc"},
			wantDotted: true,
		},
		{
			name:       "any explicit type up the tree, not only blocking ones",
			args:       []string{"bd-abc.1", "bd-abc", "related"},
			wantDotted: true,
		},
		{
			name:       "parent-child past the immediate parent",
			args:       []string{"bd-abc.1.2", "bd-abc", "parent-child"},
			wantDotted: true,
		},
		{
			name: "parent-child to the immediate parent is the hierarchy itself",
			args: []string{"bd-abc.1", "bd-abc", "parent-child"},
			want: &types.Dependency{IssueID: "bd-abc.1", DependsOnID: "bd-abc", Type: types.DepParentChild},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := batchDepAddEdge(tt.args)
			switch {
			case tt.wantDotted:
				var dotted *publicops.DottedChildDependencyError
				if !errors.As(err, &dotted) {
					t.Fatalf("batchDepAddEdge(%q) = %+v, %v; want *DottedChildDependencyError", tt.args, got, err)
				}
				if !errors.Is(err, publicops.ErrValidation) {
					t.Errorf("refusal %v does not match ErrValidation", err)
				}
				if dotted.IssueID != tt.args[0] || dotted.DependsOnID != tt.args[1] {
					t.Errorf("refusal names %s -> %s, want %s -> %s", dotted.IssueID, dotted.DependsOnID, tt.args[0], tt.args[1])
				}
			case tt.wantErr != "":
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("batchDepAddEdge(%q) err = %v, want %q", tt.args, err, tt.wantErr)
				}
			default:
				if err != nil {
					t.Fatalf("batchDepAddEdge(%q): %v", tt.args, err)
				}
				if !reflect.DeepEqual(got, tt.want) {
					t.Errorf("batchDepAddEdge(%q) = %+v, want %+v", tt.args, got, tt.want)
				}
			}
		})
	}
}

func TestBatchCmd_Registered(t *testing.T) {
	// Ensure 'bd batch' is wired into rootCmd with the correct group.
	cmd, _, err := rootCmd.Find([]string{"batch"})
	if err != nil {
		t.Fatalf("rootCmd.Find batch: %v", err)
	}
	if cmd == nil || cmd.Name() != "batch" {
		t.Fatalf("expected batch command, got %+v", cmd)
	}
	if cmd.GroupID != "maint" {
		t.Errorf("batch GroupID = %q, want %q", cmd.GroupID, "maint")
	}
	if cmd.Flags().Lookup("file") == nil {
		t.Error("batch missing --file flag")
	}
	if cmd.Flags().Lookup("dry-run") == nil {
		t.Error("batch missing --dry-run flag")
	}
	if cmd.Flags().Lookup("message") == nil {
		t.Error("batch missing --message flag")
	}
}

func TestBatchParseUpdateKVs(t *testing.T) {
	fixedNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)

	metaFile := filepath.Join(t.TempDir(), "meta.json")
	if err := os.WriteFile(metaFile, []byte(`{"from_file":true}`), 0o600); err != nil {
		t.Fatalf("write meta.json: %v", err)
	}

	tests := []struct {
		name           string
		in             []string
		want           map[string]interface{}
		wantClearDefer bool
		wantErrSubstr  string
	}{
		{
			name: "future defer sets defer_until and status=deferred",
			in:   []string{"defer=+2h"},
			want: map[string]interface{}{
				"defer_until": time.Date(2026, 6, 15, 14, 0, 0, 0, time.UTC),
				"status":      "deferred",
			},
		},
		{
			name: "future absolute defer date",
			in:   []string{"defer=2026-07-01"},
			want: map[string]interface{}{
				"defer_until": time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
				"status":      "deferred",
			},
		},
		{
			name: "past defer sets defer_until without status=deferred",
			in:   []string{"defer=-2h"},
			want: map[string]interface{}{
				"defer_until": time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC),
			},
		},
		{
			name: "zero compact hour delay sets defer_until without status=deferred",
			in:   []string{"defer=+0h"},
			want: map[string]interface{}{
				"defer_until": fixedNow,
			},
		},
		{
			name: "zero compact minute delay sets defer_until without status=deferred",
			in:   []string{"defer=0min"},
			want: map[string]interface{}{
				"defer_until": fixedNow,
			},
		},
		{
			name: "exact current timestamp sets defer_until without status=deferred",
			in:   []string{"defer=2026-06-15T12:00:00Z"},
			want: map[string]interface{}{
				"defer_until": fixedNow,
			},
		},
		{
			name: "zero delay with explicit status keeps explicit status",
			in:   []string{"defer=+0h", "status=deferred"},
			want: map[string]interface{}{
				"defer_until": fixedNow,
				"status":      "deferred",
			},
		},
		{
			name: "later zero delay overrides earlier future defer without status=deferred",
			in:   []string{"defer=+2h", "defer=+0h"},
			want: map[string]interface{}{
				"defer_until": fixedNow,
			},
		},
		{
			name: "explicit status after future defer wins",
			in:   []string{"defer=+2h", "status=in_progress"},
			want: map[string]interface{}{
				"defer_until": time.Date(2026, 6, 15, 14, 0, 0, 0, time.UTC),
				"status":      "in_progress",
			},
		},
		{
			name: "explicit status before future defer wins",
			in:   []string{"status=in_progress", "defer=+2h"},
			want: map[string]interface{}{
				"defer_until": time.Date(2026, 6, 15, 14, 0, 0, 0, time.UTC),
				"status":      "in_progress",
			},
		},
		{
			name:           "empty defer clears defer_until and flags status restore",
			in:             []string{"defer="},
			want:           map[string]interface{}{"defer_until": nil},
			wantClearDefer: true,
		},
		{
			name:           "dash defer clears defer_until and flags status restore",
			in:             []string{"defer=-"},
			want:           map[string]interface{}{"defer_until": nil},
			wantClearDefer: true,
		},
		{
			name:           "padded dash defer clears defer_until and flags status restore",
			in:             []string{"defer= - "},
			want:           map[string]interface{}{"defer_until": nil},
			wantClearDefer: true,
		},
		{
			name: "clear defer with explicit status after keeps explicit status",
			in:   []string{"defer=", "status=blocked"},
			want: map[string]interface{}{
				"defer_until": nil,
				"status":      "blocked",
			},
			wantClearDefer: false,
		},
		{
			name: "clear defer with explicit status before keeps explicit status",
			in:   []string{"status=blocked", "defer=-"},
			want: map[string]interface{}{
				"defer_until": nil,
				"status":      "blocked",
			},
			wantClearDefer: false,
		},
		{
			name:           "later clear defer overrides earlier future defer on same line",
			in:             []string{"defer=+2h", "defer="},
			want:           map[string]interface{}{"defer_until": nil},
			wantClearDefer: true,
		},
		{
			name: "due relative and absolute",
			in:   []string{"due=+3d"},
			want: map[string]interface{}{
				"due_at": time.Date(2026, 6, 18, 12, 0, 0, 0, time.UTC),
			},
		},
		{
			name: "due empty clears",
			in:   []string{"due="},
			want: map[string]interface{}{"due_at": nil},
		},
		{
			name: "due dash clears",
			in:   []string{"due=-"},
			want: map[string]interface{}{"due_at": nil},
		},
		{
			name: "external_ref set",
			in:   []string{"external_ref=gh-42"},
			want: map[string]interface{}{"external_ref": "gh-42"},
		},
		{
			name: "external_ref with equals sign in URL",
			in:   []string{"external_ref=https://example.com/issue?id=42&p=1"},
			want: map[string]interface{}{"external_ref": "https://example.com/issue?id=42&p=1"},
		},
		{
			name: "external_ref double dash kept verbatim",
			in:   []string{"external_ref=--"},
			want: map[string]interface{}{"external_ref": "--"},
		},
		{
			name: "external_ref empty clears to nil",
			in:   []string{"external_ref="},
			want: map[string]interface{}{"external_ref": nil},
		},
		{
			name: "external_ref dash clears to nil",
			in:   []string{"external_ref=-"},
			want: map[string]interface{}{"external_ref": nil},
		},
		{
			name: "metadata inline JSON object",
			in:   []string{`metadata={"team":"core","n":3}`},
			want: map[string]interface{}{
				issueops.OpMergeMetadata: json.RawMessage(`{"team":"core","n":3}`),
			},
		},
		{
			name: "metadata @file JSON object",
			in:   []string{"metadata=@" + metaFile},
			want: map[string]interface{}{
				issueops.OpMergeMetadata: json.RawMessage(`{"from_file":true}`),
			},
		},
		{
			name: "repeated metadata tokens merge in order",
			in:   []string{`metadata={"a":1,"b":1}`, `metadata={"b":2,"c":3}`},
			want: map[string]interface{}{
				issueops.OpMergeMetadata: json.RawMessage(`{"a":1,"b":2,"c":3}`),
			},
		},
		{
			name: "repeatable set_metadata and unset_metadata",
			in: []string{
				"set_metadata=team=core",
				"set_metadata=jira.sprint=4",
				"set_metadata=org/area=infra",
				"set_metadata=expr=a=b",
				"set_metadata=empty=",
				"unset_metadata=old_key",
				"unset_metadata=jira.legacy",
			},
			want: map[string]interface{}{
				issueops.OpSetMetadata: []string{
					"team=core",
					"jira.sprint=4",
					"org/area=infra",
					"expr=a=b",
					"empty=",
				},
				issueops.OpUnsetMetadata: []string{"old_key", "jira.legacy"},
			},
		},
		{
			name:          "invalid defer format names unit hint",
			in:            []string{"defer=+3mo"},
			wantErrSubstr: "min=minutes",
		},
		{
			name:          "invalid due format names unit hint",
			in:            []string{"due=not-a-date"},
			wantErrSubstr: "min=minutes",
		},
		{
			name:          "metadata malformed JSON",
			in:            []string{`metadata={"a":`},
			wantErrSubstr: "invalid JSON",
		},
		{
			name:          "metadata non-object array rejected",
			in:            []string{`metadata=[1,2]`},
			wantErrSubstr: "must be a JSON object",
		},
		{
			name:          "metadata null rejected",
			in:            []string{`metadata=null`},
			wantErrSubstr: "must be a JSON object",
		},
		{
			name:          "set_metadata missing equals",
			in:            []string{"set_metadata=noequals"},
			wantErrSubstr: "expected key=value",
		},
		{
			name:          "set_metadata empty key",
			in:            []string{"set_metadata==val"},
			wantErrSubstr: "expected key=value",
		},
		{
			name:          "set_metadata invalid key hyphen",
			in:            []string{"set_metadata=bad-key=1"},
			wantErrSubstr: "invalid metadata key",
		},
		{
			name:          "unset_metadata empty key",
			in:            []string{"unset_metadata="},
			wantErrSubstr: "invalid metadata key",
		},
		{
			name:          "unset_metadata invalid key space",
			in:            []string{"unset_metadata=bad key"},
			wantErrSubstr: "invalid metadata key",
		},
		{
			name:          "mixing metadata then set_metadata refused",
			in:            []string{`metadata={"a":1}`, "set_metadata=b=2"},
			wantErrSubstr: "cannot combine metadata with set_metadata or unset_metadata",
		},
		{
			name:          "mixing set_metadata then metadata refused",
			in:            []string{"set_metadata=b=2", `metadata={"a":1}`},
			wantErrSubstr: "cannot combine metadata with set_metadata or unset_metadata",
		},
		{
			name:          "mixing metadata then unset_metadata refused",
			in:            []string{`metadata={"a":1}`, "unset_metadata=a"},
			wantErrSubstr: "cannot combine metadata with set_metadata or unset_metadata",
		},
		{
			name:          "mixing unset_metadata then metadata refused",
			in:            []string{"unset_metadata=a", `metadata={"a":1}`},
			wantErrSubstr: "cannot combine metadata with set_metadata or unset_metadata",
		},
		{
			name:          "internal column defer_until rejected",
			in:            []string{"defer_until=2026-07-01"},
			wantErrSubstr: "unsupported key",
		},
		{
			name:          "internal column due_at rejected",
			in:            []string{"due_at=2026-07-01"},
			wantErrSubstr: "unsupported key",
		},
		{
			name:          "reserved _merge_metadata rejected",
			in:            []string{`_merge_metadata={"a":1}`},
			wantErrSubstr: "unsupported key",
		},
		{
			name:          "reserved _set_metadata rejected",
			in:            []string{"_set_metadata=a=1"},
			wantErrSubstr: "unsupported key",
		},
		{
			name:          "reserved _unset_metadata rejected",
			in:            []string{"_unset_metadata=a"},
			wantErrSubstr: "unsupported key",
		},
		{
			name:          "labels remains out of scope",
			in:            []string{"labels=bug"},
			wantErrSubstr: "unsupported key",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, clearDefer, err := parseBatchUpdateKVs(tt.in, fixedNow)
			if tt.wantErrSubstr != "" {
				if err == nil {
					t.Fatalf("parseBatchUpdateKVs(%q) succeeded with %v, want error containing %q", tt.in, got, tt.wantErrSubstr)
				}
				if !strings.Contains(err.Error(), tt.wantErrSubstr) {
					t.Fatalf("parseBatchUpdateKVs(%q) err = %q, want substring %q", tt.in, err.Error(), tt.wantErrSubstr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseBatchUpdateKVs(%q) unexpected err: %v", tt.in, err)
			}
			if clearDefer != tt.wantClearDefer {
				t.Errorf("clearDeferStatus = %v, want %v", clearDefer, tt.wantClearDefer)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseBatchUpdateKVs(%q) = %#v, want %#v", tt.in, got, tt.want)
			}
		})
	}
}

func TestBatchScriptQuotedMetadataAndClearTokens(t *testing.T) {
	fixedNow := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	script := `update bd-1 metadata="{\"team\":\"core\",\"count\":2}" external_ref="gh-101"
update bd-2 set_metadata=note="hello world" unset_metadata=legacy defer="-" due=""
`
	ops, err := parseBatchScript(strings.NewReader(script))
	if err != nil {
		t.Fatalf("parseBatchScript: %v", err)
	}
	if len(ops) != 2 {
		t.Fatalf("len(ops) = %d, want 2", len(ops))
	}

	u1, clear1, err := parseBatchUpdateKVs(ops[0].args[1:], fixedNow)
	if err != nil {
		t.Fatalf("line 1 parseBatchUpdateKVs: %v", err)
	}
	if clear1 {
		t.Error("line 1 clearDeferStatus = true, want false")
	}
	want1 := map[string]interface{}{
		issueops.OpMergeMetadata: json.RawMessage(`{"team":"core","count":2}`),
		"external_ref":           "gh-101",
	}
	if !reflect.DeepEqual(u1, want1) {
		t.Errorf("line 1 updates = %#v, want %#v", u1, want1)
	}

	u2, clear2, err := parseBatchUpdateKVs(ops[1].args[1:], fixedNow)
	if err != nil {
		t.Fatalf("line 2 parseBatchUpdateKVs: %v", err)
	}
	if !clear2 {
		t.Error("line 2 clearDeferStatus = false, want true")
	}
	want2 := map[string]interface{}{
		issueops.OpSetMetadata:   []string{"note=hello world"},
		issueops.OpUnsetMetadata: []string{"legacy"},
		"defer_until":            nil,
		"due_at":                 nil,
	}
	if !reflect.DeepEqual(u2, want2) {
		t.Errorf("line 2 updates = %#v, want %#v", u2, want2)
	}
}

func TestPrepareBatchOps_FreezesFileAndClockAndClonesPerAttempt(t *testing.T) {
	preMidnight := time.Date(2026, 6, 15, 23, 59, 59, 0, time.UTC)
	metaFile := filepath.Join(t.TempDir(), "meta.json")
	if err := os.WriteFile(metaFile, []byte(`{"from_file":"v1"}`), 0o600); err != nil {
		t.Fatalf("write meta.json: %v", err)
	}

	script := "" +
		"update bd-1 defer=+1d metadata=@" + metaFile + "\n" +
		"update bd-2 defer=- set_metadata=k=1\n" +
		"update bd-3 status=closed force=true\n"
	ops, err := parseBatchScript(strings.NewReader(script))
	if err != nil {
		t.Fatalf("parseBatchScript: %v", err)
	}

	prepared, err := prepareBatchOps(ops, preMidnight)
	if err != nil {
		t.Fatalf("prepareBatchOps: %v", err)
	}

	// Replace and then delete the external metadata file after preparation:
	// retries must use the snapshot read once before the transaction opened.
	if err := os.WriteFile(metaFile, []byte(`{"from_file":"v2_changed"}`), 0o600); err != nil {
		t.Fatalf("overwrite meta.json: %v", err)
	}
	if err := os.Remove(metaFile); err != nil {
		t.Fatalf("remove meta.json: %v", err)
	}

	// Attempt 1 mutates maps and slices the way status restoration and
	// popForceClosePolicy do inside a transaction attempt.
	u1a, _, err := prepared[0].updateForAttempt()
	if err != nil {
		t.Fatalf("attempt 1 op 0: %v", err)
	}
	u1a[issueops.OpMergeMetadata].(json.RawMessage)[0] = 'X'

	u2a, clear2, err := prepared[1].updateForAttempt()
	if err != nil {
		t.Fatalf("attempt 1 op 1: %v", err)
	}
	if !clear2 {
		t.Fatal("expected clearDeferStatus=true on op 1")
	}
	u2a["status"] = string(types.StatusOpen)
	u2a[issueops.OpSetMetadata].([]string)[0] = "corrupted=1"

	u3a, _, err := prepared[2].updateForAttempt()
	if err != nil {
		t.Fatalf("attempt 1 op 2: %v", err)
	}
	delete(u3a, issueops.OpForceClosePolicy)

	// Attempt 2 must observe the original resolved values untouched.
	u1b, _, err := prepared[0].updateForAttempt()
	if err != nil {
		t.Fatalf("attempt 2 op 0: %v", err)
	}
	wantDefer := time.Date(2026, 6, 16, 23, 59, 59, 0, time.UTC)
	if gotDefer, _ := u1b["defer_until"].(time.Time); !gotDefer.Equal(wantDefer) {
		t.Errorf("attempt 2 defer_until = %v, want %v", gotDefer, wantDefer)
	}
	if gotMeta := string(u1b[issueops.OpMergeMetadata].(json.RawMessage)); gotMeta != `{"from_file":"v1"}` {
		t.Errorf("attempt 2 merged metadata = %s, want {\"from_file\":\"v1\"}", gotMeta)
	}

	u2b, _, err := prepared[1].updateForAttempt()
	if err != nil {
		t.Fatalf("attempt 2 op 1: %v", err)
	}
	if _, leaked := u2b["status"]; leaked {
		t.Errorf("attempt 1 status mutation leaked into attempt 2: %v", u2b)
	}
	if gotSet := u2b[issueops.OpSetMetadata].([]string); !reflect.DeepEqual(gotSet, []string{"k=1"}) {
		t.Errorf("attempt 2 set_metadata = %v, want [k=1]", gotSet)
	}

	u3b, _, err := prepared[2].updateForAttempt()
	if err != nil {
		t.Fatalf("attempt 2 op 2: %v", err)
	}
	if force, ok := u3b[issueops.OpForceClosePolicy].(bool); !ok || !force {
		t.Errorf("attempt 2 lost %s after attempt 1 delete: %v", issueops.OpForceClosePolicy, u3b)
	}
}

func TestBatchDryRunSkipsMetadataFileRead(t *testing.T) {
	saveAndRestoreGlobals(t)
	ensureCleanGlobalState(t)

	savedProxied, savedJSON := proxiedServerMode, jsonOutput
	dryFlag := batchCmd.Flags().Lookup("dry-run")
	t.Cleanup(func() {
		proxiedServerMode, jsonOutput = savedProxied, savedJSON
		readonlyMode = false
		_ = dryFlag.Value.Set("false")
		dryFlag.Changed = false
		batchCmd.SetIn(nil)
		batchCmd.SetOut(nil)
	})

	proxiedServerMode = true
	jsonOutput = false
	readonlyMode = false
	if err := batchCmd.Flags().Set("dry-run", "true"); err != nil {
		t.Fatalf("set --dry-run: %v", err)
	}

	missingFile := filepath.Join(t.TempDir(), "does-not-exist.json")
	var out bytes.Buffer
	batchCmd.SetIn(strings.NewReader("update bd-1 metadata=@" + missingFile + "\n"))
	batchCmd.SetOut(&out)

	if err := batchCmd.RunE(batchCmd, nil); err != nil {
		t.Fatalf("dry-run should not read @metadata file before returning: %v", err)
	}
	if !strings.Contains(out.String(), "1 operations parsed (dry-run, nothing executed)") {
		t.Errorf("unexpected dry-run output: %q", out.String())
	}
}
