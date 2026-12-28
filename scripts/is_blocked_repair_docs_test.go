package scripts_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Keep the manual repair for released clients in the upgrade guide and
// the automatic repair for source builds in the compatibility notes.
func TestIsBlockedRepairIsDocumented(t *testing.T) {
	read := func(rel string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(sourceRepoRoot(t), filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	const heading = "\n#### Repair blocked flags after migrating\n"
	upgrading := read("docs/getting-started/upgrading.md")
	start := strings.Index(upgrading, heading)
	if start < 0 {
		t.Fatalf("docs/getting-started/upgrading.md has no %q section", strings.TrimSpace(heading))
	}
	section := upgrading[start+len(heading):]
	if end := strings.Index(section, "\n#"); end >= 0 {
		section = section[:end]
	}
	if strings.Count(upgrading, "#7037") != strings.Count(section, "#7037") {
		t.Error("upgrading guide covers #7037 outside its one is_blocked repair section")
	}
	check := func(where, body string, phrases ...string) {
		t.Helper()
		flat := strings.Join(strings.Fields(body), " ")
		for _, want := range phrases {
			if !strings.Contains(flat, want) {
				t.Errorf("%s does not contain %q", where, want)
			}
		}
	}
	check("upgrading guide's is_blocked section", section,
		"#7037", "1.4.0", "v1.3.4 or earlier", "bd recompute-blocked", "each clone with wisps")
	_, repair, ok := strings.Cut(read("engdocs/cli-compatibility.md"), "\n### Blocked flag repair on main\n")
	if !ok {
		t.Fatal("missing blocked flag repair section in engdocs/cli-compatibility.md")
	}
	repair, _, _ = strings.Cut(repair, "\n#")
	check("automatic repair notes", repair,
		"repair them automatically",              // the consented migration
		"including a read",                       // continuation on an ordinary open
		"without a prompt or `BD_ALLOW_MIGRATE`", // ...with no fresh consent
		"in server mode a read does not migrate", // ...which a server-mode read never runs
		"killed during the recompute",            // its own uncommitted flags need one bd dolt commit
		"Wisps are clone-local",                  // the local-wisp limitation
		"mutation journal",                       // the journal exemption
		"refresh their readiness snapshot",
		"not a count of rows 0059 broke", // fixpoint flips, not attribution
	)

	normalized := strings.Join(strings.Fields(upgrading), " ")
	for _, stale := range []string{
		"means the database was hit",             // a count is not attribution to 0059
		"Once a database has migrated, run this", // the manual-only guidance
	} {
		if strings.Contains(normalized, stale) {
			t.Errorf("upgrading guide still says %q", stale)
		}
	}

	if !changelogFixedMentions(read("CHANGELOG.md"), "#7037") {
		t.Error("CHANGELOG.md has no ### Fixed entry for #7037 (is_blocked repair after 0059)")
	}
}
