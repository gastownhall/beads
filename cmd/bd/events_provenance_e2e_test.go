//go:build cgo && unix

package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// TestEmbeddedJournalRecordsTheModelAndTheSession runs the whole route, from
// the environment a harness sets to the journal column, for every kind of
// mutating command a session ordinarily runs.
//
// It is end to end because the two strings cross four seams (the environment,
// the root context, the storage call, the journal insert) and nothing fails
// when one of them drops the pair: the command succeeds, and only a later read
// of the journal shows a row that names no model and no session. A command
// that journals under a context other than the root one fails here.
func TestEmbeddedJournalRecordsTheModelAndTheSession(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()
	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "jp", "--skip-hooks", "--skip-agents")
	// bdEnv drops every BEADS_ and BD_ variable, and the session variables
	// are dropped here, so the only provenance a command sees is the one a
	// step below gives it.
	bare := envWithout(bdEnv(dir), "BD_EVENTS_JOURNAL")
	for _, name := range sessionEnvVars {
		bare = envWithout(bare, name)
	}
	bare = append(bare, "BD_EVENTS_JOURNAL=1")
	const model, session = "vendor-model-9", "harness-session"
	named := append(append([]string{}, bare...), modelEnvVar+"="+model, "CLAUDE_CODE_SESSION_ID="+session)

	run := func(env []string, args ...string) string {
		t.Helper()
		stdout, _ := runBDOut(t, bd, dir, env, args...)
		return stdout
	}

	// Before anything names a model or a session.
	run(bare, "create", "--silent", "--id", "jp-before", "written with nothing set")

	run(named, "create", "--silent", "--id", "jp-blocker", "the blocker")
	run(named, "create", "--silent", "--id", "jp-dependent", "the dependent")
	run(named, "create", "--silent", "--ephemeral", "--id", "jp-wisp-w", "a wisp")
	run(named, "update", "jp-blocker", "--title", "the blocker, retitled")
	run(named, "label", "add", "jp-blocker", "urgent")
	run(named, "comments", "add", "jp-blocker", "a note")
	run(named, "dep", "add", "jp-dependent", "jp-blocker")
	// --session is the close's own flag, and it wins over the environment for
	// closed_by_session. The journal row of the same close must agree with it.
	run(named, "close", "jp-blocker", "--session", "flag-session")
	run(named, "delete", "jp-wisp-w", "--force")

	records := decodeEventRecords(t, run(bare, "events", "export"))
	seen := map[string]bool{}
	for _, rec := range records {
		seen[rec.Op+" "+rec.IssueID] = true
		wantModel, wantSession := model, session
		switch {
		case rec.IssueID == "jp-before":
			wantModel, wantSession = "", ""
		case rec.Op == "close" && rec.IssueID == "jp-blocker":
			wantSession = "flag-session"
		// The dependent's only update is the derived one: closing the blocker
		// unblocks it, and that row belongs to the close that caused it.
		case rec.Op == "update" && rec.IssueID == "jp-dependent":
			wantSession = "flag-session"
		}
		if rec.ModelID != wantModel || rec.SessionID != wantSession {
			t.Errorf("record seq=%d %s %s: model_id = %q, session_id = %q, want %q and %q",
				rec.Seq, rec.Op, rec.IssueID, rec.ModelID, rec.SessionID, wantModel, wantSession)
		}
	}
	for _, want := range []string{
		"create jp-before", "create jp-blocker", "create jp-wisp-w", "update jp-blocker",
		"comment jp-blocker", "dep_add jp-dependent", "close jp-blocker", "update jp-dependent",
		"delete jp-wisp-w",
	} {
		if !seen[want] {
			t.Errorf("no %q record, so the run does not cover it: %+v", want, records)
		}
	}

	// The close recorded one session in both places.
	var shown []struct {
		ClosedBySession string `json:"closed_by_session"`
	}
	if err := json.Unmarshal([]byte(run(bare, "show", "jp-blocker", "--json")), &shown); err != nil || len(shown) != 1 {
		t.Fatalf("decode bd show --json: %v (%d entries)", err, len(shown))
	}
	if shown[0].ClosedBySession != "flag-session" {
		t.Errorf("closed_by_session = %q, want %q", shown[0].ClosedBySession, "flag-session")
	}

	// A row that names neither omits both members; it does not emit them empty.
	for _, line := range strings.Split(strings.TrimSpace(run(bare, "events", "export")), "\n") {
		if !strings.Contains(line, `"issue_id":"jp-before"`) {
			continue
		}
		if strings.Contains(line, `"model_id"`) || strings.Contains(line, `"session_id"`) {
			t.Errorf("a record with no model and no session carries the members: %s", line)
		}
	}
}
