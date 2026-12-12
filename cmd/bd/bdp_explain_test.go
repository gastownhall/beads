package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/pflag"

	"github.com/steveyegge/beads/internal/bdproute"
)

// The routing table is static, so it can drift from the commands. Every
// flag of the routed commands has a rule, and every rule names a real flag.
func TestExplainRulesCoverEveryFlag(t *testing.T) {
	for name, cmd := range explainCommands() {
		real := map[string]bool{}
		cmd.LocalFlags().VisitAll(func(f *pflag.Flag) {
			if f.Name != "help" {
				real[f.Name] = true
			}
		})
		var missing, stale []string
		for f := range real {
			if _, ok := bdproute.Rules[name][f]; !ok {
				missing = append(missing, "--"+f)
			}
		}
		for f := range bdproute.Rules[name] {
			if !real[f] {
				stale = append(stale, "--"+f)
			}
		}
		sort.Strings(missing)
		sort.Strings(stale)
		if len(missing) > 0 {
			t.Errorf("bd %s: no routing rule for %s (add one in internal/bdproute/rules.go)", name, strings.Join(missing, ", "))
		}
		if len(stale) > 0 {
			t.Errorf("bd %s: routing rules for flags the command does not have: %s", name, strings.Join(stale, ", "))
		}
	}
}

func TestExplainCommandLine(t *testing.T) {
	ids := filepath.Join(t.TempDir(), "ids.txt")
	if err := os.WriteFile(ids, []byte("# a comment\nbd-1\n\nbd-2\nbd-3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		command   string
		args      string
		wantFlags string
		wantIDs   int
	}{
		{"one id", "show", "bd-1", "", 1},
		{"two ids and a flag between", "show", "bd-1 --long bd-2", "long", 2},
		{"--id counts as an id", "show", "--id=bd--x bd-2", "id", 2},
		{"no id is still one resource", "show", "--current", "current", 1},
		{"a global flag is not the command's", "show", "bd-1 --json", "", 1},
		{"a value is not an id", "update", "bd-1 --title x --status closed", "status title", 1},
		{"a shorthand is its flag", "update", "bd-1 -p 2", "priority", 1},
		{"several ids", "update", "bd-1 bd-2 bd-3 --claim", "claim", 3},
		{"the positional is the title", "create", "A-title --labels bug", "labels title", 0},
		{"--title given once is one title", "create", "--title x", "title", 0},
		{"list names no ids", "list", "--status open --sort priority", "sort status", 0},
		{"ids from a file count", "delete", "bd-9 --force --from-file " + ids, "force from-file", 4},
	} {
		flags, n, err := explainCommandLine(tc.command, strings.Fields(tc.args))
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		sort.Strings(flags)
		if got := strings.Join(flags, " "); got != tc.wantFlags || n != tc.wantIDs {
			t.Errorf("%s: flags %q and %d ids, want %q and %d", tc.name, got, n, tc.wantFlags, tc.wantIDs)
		}
	}

	// Reading a command line sets nothing on the real command.
	if _, _, err := explainCommandLine("update", []string{"bd-1", "--title", "x"}); err != nil {
		t.Fatal(err)
	}
	if f := updateCmd.Flags().Lookup("title"); f.Changed || f.Value.String() != "" {
		t.Errorf("explain set bd update's own --title (changed %v, value %q)", f.Changed, f.Value.String())
	}

	for _, tc := range []struct{ command, args, want string }{
		{"close", "bd-1", "explain takes one of"},
		{"update", "bd-1 --no-such-flag", "unknown flag"},
		{"delete", "--from-file " + filepath.Join(t.TempDir(), "absent"), "--from-file"},
	} {
		if _, _, err := explainCommandLine(tc.command, strings.Fields(tc.args)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("bd %s %s: error %v, want one naming %q", tc.command, tc.args, err, tc.want)
		}
	}
}

func TestExplainLineQuotesWhatNeedsIt(t *testing.T) {
	got := explainLine([]string{"update", "bd-1", "--title", "New title", "--notes", ""})
	if want := `bd update bd-1 --title "New title" --notes ""`; got != want {
		t.Errorf("explainLine = %s, want %s", got, want)
	}
}

func TestExplainPrint(t *testing.T) {
	core := map[string]json.RawMessage{
		"get":   json.RawMessage(`{"selector":false}`),
		"patch": json.RawMessage(`{"ifRevision":false}`),
		"call":  json.RawMessage(`{}`),
	}
	profile := bdproute.NewProfile("http://store.example", core, true, []bdproute.Member{{Authority: bdproute.AuthorityStdlib, Name: "reflect"}})

	routed, err := bdproute.BuildPlan("update", []string{"title", "status"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := explainPrint(&out, "text", "bd update bd-1 --title x --status closed", profile, routed, bdproute.Choose(routed, profile)); err != nil {
		t.Fatal(err)
	}
	want := `bd update bd-1 --title x --status closed

Service  http://store.example
  primitives         call, get, patch
  reflect            yes
  issue model        none
  stdlib operations  reflect
  issue operations   (none)

Plan
  write fields            primitive  the command itself: one patch
  write fields  --status  issue      entering or leaving a done status is a close or a reopen
  write fields  --title   primitive  one JSON Patch operation on the body or the metadata

Route
  patch
    --status as a plain field (this service hosts no issue package, so nothing manages it)
`
	if out.String() != want {
		t.Errorf("text explanation:\n%s\nwant:\n%s", out.String(), want)
	}

	refused, err := bdproute.BuildPlan("update", []string{"title"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := explainPrint(&out, "text", "bd update a b --title x", profile, refused, bdproute.Choose(refused, profile)); err != nil {
		t.Fatal(err)
	}
	if want := "Route\n  refused (bd would exit 3)\n    for 2 ids bd needs the operation batch, one patch for each id, or updateResource, and this service offers neither\n"; !strings.HasSuffix(out.String(), want) {
		t.Errorf("refused explanation ends:\n%s\nwant it to end:\n%s", out.String(), want)
	}

	out.Reset()
	if err := explainPrint(&out, "raw", "bd update a b --title x", profile, refused, bdproute.Choose(refused, profile)); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Command string `json:"command"`
		Service struct {
			IssueModel string `json:"issueModel"`
		} `json:"service"`
		Plan struct {
			IDs   int `json:"ids"`
			Steps []struct {
				Needs string `json:"needs"`
			} `json:"steps"`
		} `json:"plan"`
		Route struct {
			Carrier string   `json:"carrier"`
			Refused []string `json:"refused"`
		} `json:"route"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("raw explanation is not JSON: %v\n%s", err, out.String())
	}
	if doc.Command != "bd update a b --title x" || doc.Service.IssueModel != "none" || doc.Plan.IDs != 2 ||
		len(doc.Plan.Steps) != 2 || doc.Plan.Steps[0].Needs != "G" || doc.Route.Carrier != "" || len(doc.Route.Refused) != 1 {
		t.Errorf("raw explanation: %s", out.String())
	}
}
