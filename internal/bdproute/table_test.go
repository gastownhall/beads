package bdproute

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// flagTable is the routing table as a document: for each routed command,
// each flag, what kind of thing it is, what the service must offer for bd
// to send it, and why. The specification of the commands carries this text
// (gastownhall/bdp, docs/cli-design/bd-crud-revisions.md), so the two
// cannot drift without this test failing.
func flagTable() string {
	var b strings.Builder
	b.WriteString("<!-- Generated from internal/bdproute (donnabox/beads). Do not edit by hand. -->\n")
	for _, command := range []string{"show", "list", "create", "update", "delete", "history", "query", "export"} {
		c := Commands[command]
		fmt.Fprintf(&b, "\n### `bd %s`: one `%s`\n\n", command, c.Primitive)
		counts := map[Class]int{}
		var flags []string
		for flag, r := range Rules[command] {
			if _, isAlias := Aliases[command][flag]; isAlias {
				continue
			}
			flags = append(flags, flag)
			counts[r.Class]++
		}
		var parts []string
		for _, class := range []Class{Primitive, ClientOnly, Projection, Generic, Issue, NotPortable} {
			if counts[class] > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", counts[class], class.Label()))
			}
		}
		fmt.Fprintf(&b, "%d flags: %s.\n\n", len(flags), strings.Join(parts, ", "))
		b.WriteString("| Flag | Kind | Needs | What it is |\n|---|---|---|---|\n")
		// By kind, in the order above, then by name.
		order := map[Class]int{Primitive: 0, ClientOnly: 1, Projection: 2, Generic: 3, Issue: 4, NotPortable: 5}
		sort.Slice(flags, func(i, j int) bool {
			ci, cj := order[Rules[command][flags[i]].Class], order[Rules[command][flags[j]].Class]
			if ci != cj {
				return ci < cj
			}
			return flags[i] < flags[j]
		})
		for _, flag := range flags {
			r := Rules[command][flag]
			var needs []string
			for _, n := range r.Needs {
				needs = append(needs, "`"+n+"`")
			}
			switch r.Carrier {
			case "":
			case CarrierRoutine:
				needs = append(needs, "`"+c.Routine+"`")
			case CarrierUndeclared:
				needs = append(needs, "an operation no package declares yet")
			default:
				needs = append(needs, "`"+r.Carrier+"`")
			}
			why := r.Why
			if spelled := Spelling(flag); command == "list" && spelled != "" {
				why = "`--where '" + spelled + "'`"
			}
			fmt.Fprintf(&b, "| `--%s` | %s | %s | %s |\n", flag, r.Class.Label(), strings.Join(needs, ", "), strings.ReplaceAll(why, "|", "\\|"))
		}
	}
	return b.String()
}

// TestFlagTableGolden pins the table. After a change to the rules, run it
// with BD_UPDATE_GOLDEN=1 and review the diff: it is the commands'
// documented surface.
func TestFlagTableGolden(t *testing.T) {
	path := filepath.Join("testdata", "flag-table.md")
	got := flagTable()
	if os.Getenv("BD_UPDATE_GOLDEN") == "1" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with BD_UPDATE_GOLDEN=1 to write it)", err)
	}
	if got != string(want) {
		t.Errorf("the flag table changed; run with BD_UPDATE_GOLDEN=1 and review testdata/flag-table.md")
	}
}
