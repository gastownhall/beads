package schema

import (
	"io/fs"
	"reflect"
	"strings"
	"testing"
)

// TestSplitMigrationBodyGrammar pins the scanner's statement boundaries on
// the constructs the grammar allows. Every case feeds a body and asserts the
// exact statements produced; the wrong splits that matter most are a ';'
// inside a string or comment treated as a boundary (executes garbage) and a
// comment hiding a quote mark (the classic mis-parse).
func TestSplitMigrationBodyGrammar(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		want []string
	}{
		{
			name: "two plain statements",
			sql:  "CREATE TABLE a (id INT PRIMARY KEY);\nCREATE TABLE b (id INT PRIMARY KEY);\n",
			want: []string{"CREATE TABLE a (id INT PRIMARY KEY);", "\nCREATE TABLE b (id INT PRIMARY KEY);"},
		},
		{
			name: "semicolon inside a single-quoted string is not a boundary",
			sql:  "SET @sql = 'RENAME TABLE t1 TO t2; SELECT 1';\nSELECT 2;\n",
			want: []string{"SET @sql = 'RENAME TABLE t1 TO t2; SELECT 1';", "\nSELECT 2;"},
		},
		{
			name: "doubled quote inside a string",
			sql:  "INSERT INTO t VALUES ('it''s; fine');\n",
			want: []string{"INSERT INTO t VALUES ('it''s; fine');"},
		},
		{
			name: "backslash-escaped quote inside a string",
			sql:  "INSERT INTO t VALUES ('escaped \\' quote; still inside');\n",
			want: []string{"INSERT INTO t VALUES ('escaped \\' quote; still inside');"},
		},
		{
			name: "semicolon inside a double-quoted string",
			sql:  `INSERT INTO t VALUES ("a; b");` + "\n",
			want: []string{`INSERT INTO t VALUES ("a; b");`},
		},
		{
			name: "line comment with an apostrophe does not open a string",
			sql:  "-- don't split on this; comment\nSELECT 1;\n",
			want: []string{"-- don't split on this; comment\nSELECT 1;"},
		},
		{
			name: "block comment with a semicolon inside",
			sql:  "/* a; b */ SELECT 1;\n",
			want: []string{"/* a; b */ SELECT 1;"},
		},
		{
			name: "dashes without a trailing space are content, not a comment",
			sql:  "SELECT 5--3;\nSELECT 4;\n",
			want: []string{"SELECT 5--3;", "\nSELECT 4;"},
		},
		{
			name: "hash line comment is honored",
			sql:  "# not a; statement\nSELECT 1;\n",
			want: []string{"# not a; statement\nSELECT 1;"},
		},
		{
			name: "backtick identifier with a doubled backtick",
			sql:  "SELECT * FROM `we``;ird`;\n",
			want: []string{"SELECT * FROM `we``;ird`;"},
		},
		{
			name: "a comment-only tail after the last statement is dropped",
			sql:  "SELECT 1;\n-- trailing note ; no statement follows\n",
			want: []string{"SELECT 1;"},
		},
		{
			name: "a comment-only chunk before a bare semicolon is dropped",
			sql:  "SELECT 1;\n-- orphan comment\n;\nSELECT 2;\n",
			want: []string{"SELECT 1;", "\nSELECT 2;"},
		},
		{
			name: "a final statement without a trailing semicolon still runs",
			sql:  "SELECT 1;\nSELECT 2",
			want: []string{"SELECT 1;", "\nSELECT 2"},
		},
		{
			name: "leading comments ride with their statement",
			sql:  "-- setup\n-- more setup\nSET @x = 1;\n",
			want: []string{"-- setup\n-- more setup\nSET @x = 1;"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := splitMigrationBody(tc.sql)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("splitMigrationBody(%q)\n = %q\nwant %q", tc.sql, got, tc.want)
			}
			for _, stmt := range got {
				if rest := splitMigrationBody(stmt); len(rest) != 1 || rest[0] != stmt {
					t.Errorf("statement %q is not split-stable: %q", stmt, rest)
				}
			}
		})
	}
}

// TestSplitMigrationBodyCoversEveryFrozenBody runs the splitter over every
// frozen migration body (main and ignored series, shipped bytes and planned
// bodies) and asserts the invariants that make a mis-split fail loudly rather
// than silently: every statement is a byte-exact substring of its body at a
// monotonically advancing offset, no statement disappears (each body yields
// at least one), and each statement is split-stable (re-scanning it yields
// exactly itself), so no statement carries an interior top-level boundary.
func TestSplitMigrationBodyCoversEveryFrozenBody(t *testing.T) {
	for _, src := range []migrationSource{mainSource, ignoredSource} {
		for _, mf := range src.list() {
			data, err := fs.ReadFile(src.files, src.dir+"/"+mf.name)
			if err != nil {
				t.Fatalf("reading migration %s: %v", mf.name, err)
			}
			bodies := map[string]string{
				"shipped": string(data),
				"planned": plannedMigrationBodyForTest(t, src, mf, data),
			}
			for kind, body := range bodies {
				stmts := splitMigrationBody(body)
				if len(stmts) == 0 {
					t.Errorf("%s %s (%s): splitter produced no statements", src.cursorTable, mf.name, kind)
					continue
				}
				pos := 0
				for _, stmt := range stmts {
					idx := strings.Index(body[pos:], stmt)
					if idx < 0 {
						t.Errorf("%s %s (%s): statement %q is not a substring at or after offset %d",
							src.cursorTable, mf.name, kind, stmt, pos)
						break
					}
					pos += idx + len(stmt)
					if rest := splitMigrationBody(stmt); len(rest) != 1 || rest[0] != stmt {
						t.Errorf("%s %s (%s): statement not split-stable: %q", src.cursorTable, mf.name, kind, stmt)
					}
				}
			}
		}
	}
}

// plannedMigrationBodyForTest resolves a migration file's executed body —
// the shipped bytes, or those bytes with their registered execution plan
// applied — the way runMigrations does.
func plannedMigrationBodyForTest(t *testing.T, src migrationSource, mf migrationFile, data []byte) string {
	t.Helper()
	body, err := src.plannedMigrationBody(mf.version, mf.name, data)
	if err != nil {
		t.Fatalf("planning %s: %v", mf.name, err)
	}
	return body
}
