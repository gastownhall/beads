//go:build cgo && integration

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// TestCLI_CompactAutoForce_E2E pins GH#8648: `bd admin compact --auto --id X
// --force` compacts a recently closed issue, and still refuses an issue that
// is already compacted or not closed.
func TestCLI_CompactAutoForce_E2E(t *testing.T) {
	skipIfNoDolt(t)

	const summary = "gh8648 summary"
	ai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-haiku","content":[{"type":"text","text":%q}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`, summary)
	}))
	defer ai.Close()

	tmpDir := t.TempDir()
	home := t.TempDir()
	env := append(os.Environ(),
		"HOME="+home,
		"XDG_CONFIG_HOME="+home+"/.config",
		"ANTHROPIC_API_KEY=test-api-key",
		"MINIMAX_API_KEY=",
		"BD_AI_BASE_URL="+ai.URL,
	)
	database := uniqueTestDBName(t)
	t.Cleanup(func() {
		dropTestDatabase(database, testDoltServerPort)
	})

	bd := func(args ...string) (string, error) {
		return runBDExecAllowErrorWithEnv(t, tmpDir, env, args...)
	}
	mustBD := func(args ...string) string {
		t.Helper()
		out, err := bd(args...)
		if err != nil {
			t.Fatalf("bd %v failed: %v\n%s", args, err, out)
		}
		return out
	}
	create := func(title string) string {
		t.Helper()
		out := mustBD("create", title, "-d", strings.Repeat("A description worth summarising. ", 10), "--json")
		var issue struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(out[strings.Index(out, "{"):]), &issue); err != nil || issue.ID == "" {
			t.Fatalf("bd create: no id in output (%v):\n%s", err, out)
		}
		return issue.ID
	}
	description := func(id string) string {
		t.Helper()
		out := mustBD("show", id, "--json")
		var issues []struct {
			Description string `json:"description"`
		}
		if err := json.Unmarshal([]byte(out[strings.Index(out, "["):]), &issues); err != nil || len(issues) != 1 {
			t.Fatalf("bd show %s: unexpected output (%v):\n%s", id, err, out)
		}
		return issues[0].Description
	}

	mustBD("init", "--backend", "dolt", "--server", "--external",
		"--server-host", "127.0.0.1",
		"--server-port", fmt.Sprintf("%d", testDoltServerPort),
		"--database", database,
		"--prefix", "cmpf", "--quiet")

	closedID := create("Recently closed")
	mustBD("close", closedID, "--reason", "done")
	openID := create("Still open")

	if out, err := bd("admin", "compact", "--auto", "--id", closedID); err == nil || !strings.Contains(out, "closed only") {
		t.Fatalf("compact without --force: err=%v, want the age refusal:\n%s", err, out)
	}

	mustBD("admin", "compact", "--auto", "--id", closedID, "--force")
	if got := description(closedID); got != summary {
		t.Fatalf("description after forced compact = %q, want %q", got, summary)
	}

	if out, err := bd("admin", "compact", "--auto", "--id", closedID, "--force"); err == nil || !strings.Contains(out, "already compacted") {
		t.Fatalf("forced compact of a compacted issue: err=%v, want a refusal:\n%s", err, out)
	}
	if got := description(closedID); got != summary {
		t.Fatalf("description after refused re-compact = %q, want %q", got, summary)
	}

	openBefore := description(openID)
	if out, err := bd("admin", "compact", "--auto", "--id", openID, "--force"); err == nil || !strings.Contains(out, "not closed") {
		t.Fatalf("forced compact of an open issue: err=%v, want a refusal:\n%s", err, out)
	}
	if got := description(openID); got != openBefore {
		t.Fatalf("open issue description changed to %q", got)
	}
}
