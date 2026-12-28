package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/schema"
)

// TestHandleRemoteMigrateGateJSON_Shape verifies the JSON written to stderr has
// the expected shape: error one-liner, a non-runnable directive hint (NOT the
// escape-hatch command), and a remote_migrate_gate subobject carrying the
// current/latest/pending versions plus the agent-decision fields and options.
func TestHandleRemoteMigrateGateJSON_Shape(t *testing.T) {
	gate := &schema.RemoteMigrateGateError{CurrentVersion: 48, LatestVersion: 50, Pending: 2}

	origStderr := os.Stderr
	r, w, pipeErr := os.Pipe()
	if pipeErr != nil {
		t.Fatal(pipeErr)
	}
	os.Stderr = w
	defer func() { os.Stderr = origStderr }()

	handleRemoteMigrateGateJSON(gate)

	_ = w.Close()

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatal(err)
	}
	_ = r.Close()

	var parsed map[string]interface{}
	if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
		t.Fatalf("json.Unmarshal stderr: %v\nstderr was: %s", err, buf.String())
	}

	if got, ok := parsed["error"].(string); !ok || got != gate.Error() {
		t.Errorf("error = %v, want %q", parsed["error"], gate.Error())
	}
	// hint is the non-runnable directive, and must NOT be the runnable escape
	// command — that swap is the whole point of this change (the agent footgun).
	if got, ok := parsed["hint"].(string); !ok || got != gate.AgentDirective() {
		t.Errorf("hint = %v, want directive %q", parsed["hint"], gate.AgentDirective())
	}
	if parsed["hint"] == gate.EscapeHint() {
		t.Errorf("hint must not be the runnable escape command %q (agent footgun)", gate.EscapeHint())
	}

	obj, ok := parsed["remote_migrate_gate"].(map[string]interface{})
	if !ok {
		t.Fatalf("remote_migrate_gate key missing or wrong type: %T", parsed["remote_migrate_gate"])
	}
	if got, ok := obj["current_version"].(float64); !ok || int(got) != 48 {
		t.Errorf("current_version = %v, want 48", obj["current_version"])
	}
	if got, ok := obj["latest_version"].(float64); !ok || int(got) != 50 {
		t.Errorf("latest_version = %v, want 50", obj["latest_version"])
	}
	if got, ok := obj["pending"].(float64); !ok || int(got) != 2 {
		t.Errorf("pending = %v, want 2", obj["pending"])
	}
	if got, ok := obj["human_decision_required"].(bool); !ok || !got {
		t.Errorf("human_decision_required = %v, want true", obj["human_decision_required"])
	}
	if got, ok := obj["severity"].(string); !ok || got != "blocking" {
		t.Errorf("severity = %v, want \"blocking\"", obj["severity"])
	}

	// options must carry both paths, and the runnable migrate command must live
	// ONLY inside the conditional migrate option, never surfaced unconditionally.
	rawOpts, ok := obj["options"].([]interface{})
	if !ok || len(rawOpts) != 2 {
		t.Fatalf("options = %v, want 2 entries", obj["options"])
	}
	ids := map[string]bool{}
	migrateCmdFound := false
	for _, ro := range rawOpts {
		o, ok := ro.(map[string]interface{})
		if !ok {
			t.Fatalf("option wrong type: %T", ro)
		}
		id, _ := o["id"].(string)
		ids[id] = true
		if o["when"] == nil || o["risk"] == nil {
			t.Errorf("option %q missing when/risk: %v", id, o)
		}
		cmds, _ := o["commands"].([]interface{})
		for _, c := range cmds {
			if c == gate.EscapeHint() {
				migrateCmdFound = true
				if id != "migrate" {
					t.Errorf("escape command appears under option %q, want only \"migrate\"", id)
				}
			}
		}
	}
	if !ids["migrate"] || !ids["adopt"] {
		t.Errorf("options ids = %v, want migrate+adopt", ids)
	}
	if !migrateCmdFound {
		t.Errorf("migrate option must contain the escape command %q", gate.EscapeHint())
	}
}

// TestHandleRemoteMigrateGateJSON_FallbackReason verifies the blunt-block JSON
// carries the machine-readable fallback_reason field (gastownhall/beads#4551
// follow-up), and that the smart-tailored adopt/fork-skew decisions never gain
// it — those already explain themselves via "decision".
func TestHandleRemoteMigrateGateJSON_FallbackReason(t *testing.T) {
	captureJSON := func(gate *schema.RemoteMigrateGateError) map[string]interface{} {
		origStderr := os.Stderr
		r, w, pipeErr := os.Pipe()
		if pipeErr != nil {
			t.Fatal(pipeErr)
		}
		os.Stderr = w
		defer func() { os.Stderr = origStderr }()
		handleRemoteMigrateGateJSON(gate)
		_ = w.Close()

		var buf bytes.Buffer
		if _, err := io.Copy(&buf, r); err != nil {
			t.Fatal(err)
		}
		_ = r.Close()

		var parsed map[string]interface{}
		if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
			t.Fatalf("json.Unmarshal stderr: %v\nstderr was: %s", err, buf.String())
		}
		obj, ok := parsed["remote_migrate_gate"].(map[string]interface{})
		if !ok {
			t.Fatalf("remote_migrate_gate key missing or wrong type: %T", parsed["remote_migrate_gate"])
		}
		return obj
	}

	t.Run("blunt block carries fallback_reason", func(t *testing.T) {
		gate := &schema.RemoteMigrateGateError{
			CurrentVersion: 48, LatestVersion: 50, Pending: 2,
			FallbackReason: "below-convergence-floor",
		}
		obj := captureJSON(gate)
		if got, ok := obj["fallback_reason"].(string); !ok || got != "below-convergence-floor" {
			t.Errorf("fallback_reason = %v, want %q", obj["fallback_reason"], "below-convergence-floor")
		}
		if _, ok := obj["decision"]; ok {
			t.Errorf("blunt block must not carry a decision key, got %v", obj["decision"])
		}
	})

	t.Run("adopt decision never carries fallback_reason", func(t *testing.T) {
		gate := &schema.RemoteMigrateGateError{
			CurrentVersion: 48, LatestVersion: 50, Pending: 2,
			Decision: "adopt",
		}
		obj := captureJSON(gate)
		if _, ok := obj["fallback_reason"]; ok {
			t.Errorf("adopt decision must not carry fallback_reason, got %v", obj["fallback_reason"])
		}
	})
}

// TestHandleRemoteMigrateGateJSON_SharedNoRemote covers the shared-store
// refusal's agent-facing block (gastownhall/beads#5920). It is deliberately
// NOT the migrate-or-adopt shape: with no remote there is nothing to adopt
// from, so the only option is "migrate once the fleet is upgraded", and the
// runnable command stays inside that conditional option.
func TestHandleRemoteMigrateGateJSON_SharedNoRemote(t *testing.T) {
	gate := &schema.RemoteMigrateGateError{
		CurrentVersion: 53, LatestVersion: 66, Pending: 13,
		Decision: "shared-no-remote",
	}

	origStderr := os.Stderr
	r, w, pipeErr := os.Pipe()
	if pipeErr != nil {
		t.Fatal(pipeErr)
	}
	os.Stderr = w
	defer func() { os.Stderr = origStderr }()
	handleRemoteMigrateGateJSON(gate)
	_ = w.Close()

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatal(err)
	}
	_ = r.Close()

	var parsed map[string]interface{}
	if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
		t.Fatalf("json.Unmarshal stderr: %v\nstderr was: %s", err, buf.String())
	}
	if parsed["hint"] == gate.EscapeHint() {
		t.Errorf("hint must not be the runnable escape command %q (agent footgun)", gate.EscapeHint())
	}

	obj, ok := parsed["remote_migrate_gate"].(map[string]interface{})
	if !ok {
		t.Fatalf("remote_migrate_gate key missing or wrong type: %T", parsed["remote_migrate_gate"])
	}
	if got, _ := obj["decision"].(string); got != "shared-no-remote" {
		t.Errorf("decision = %v, want \"shared-no-remote\"", obj["decision"])
	}
	if got, _ := obj["observed"].(string); !strings.Contains(got, "shared server database") {
		t.Errorf("observed = %q, want the shared-server framing", got)
	}
	if got, _ := obj["expected"].(string); !strings.Contains(got, "bd migrate schema") {
		t.Errorf("expected = %q, want the consent verb", got)
	}
	if _, ok := obj["fallback_reason"]; ok {
		t.Errorf("a tailored decision must not carry fallback_reason, got %v", obj["fallback_reason"])
	}

	rawOpts, ok := obj["options"].([]interface{})
	if !ok || len(rawOpts) != 1 {
		t.Fatalf("options = %v, want exactly one (no adopt path without a remote)", obj["options"])
	}
	o, _ := rawOpts[0].(map[string]interface{})
	if id, _ := o["id"].(string); id != "migrate-shared" {
		t.Errorf("option id = %v, want \"migrate-shared\"", o["id"])
	}
	if o["when"] == nil || o["risk"] == nil {
		t.Errorf("migrate-shared option missing when/risk: %v", o)
	}
	cmds, _ := o["commands"].([]interface{})
	if len(cmds) != 1 || cmds[0] != "bd migrate schema" {
		t.Errorf("commands = %v, want [\"bd migrate schema\"]", cmds)
	}
}

// TestHandleRemoteMigrateGateJSON_SharedNoRemoteGlobal covers the shared-store
// refusal's agent-facing block when the refused open targeted the global
// database (--global). The consent verb is target-scoped: the project-scoped
// `bd migrate schema` would consent the WRONG database and leave the refusal in
// place, so both the top-level "expected" directive and the runnable
// migrate-shared option command must name `bd migrate schema --global`
// (gastownhall/beads#5920), at parity with the human/text path
// (TestPrintGlobalDatabaseConsentHint). The --json notice self-suppresses, so
// this block is the sole channel for a --json consumer.
func TestHandleRemoteMigrateGateJSON_SharedNoRemoteGlobal(t *testing.T) {
	origGlobal := globalFlag
	globalFlag = true
	defer func() { globalFlag = origGlobal }()

	gate := &schema.RemoteMigrateGateError{
		CurrentVersion: 53, LatestVersion: 66, Pending: 13,
		Decision: "shared-no-remote",
	}

	origStderr := os.Stderr
	r, w, pipeErr := os.Pipe()
	if pipeErr != nil {
		t.Fatal(pipeErr)
	}
	os.Stderr = w
	defer func() { os.Stderr = origStderr }()
	handleRemoteMigrateGateJSON(gate)
	_ = w.Close()

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatal(err)
	}
	_ = r.Close()

	var parsed map[string]interface{}
	if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
		t.Fatalf("json.Unmarshal stderr: %v\nstderr was: %s", err, buf.String())
	}

	obj, ok := parsed["remote_migrate_gate"].(map[string]interface{})
	if !ok {
		t.Fatalf("remote_migrate_gate key missing or wrong type: %T", parsed["remote_migrate_gate"])
	}
	if got, _ := obj["decision"].(string); got != "shared-no-remote" {
		t.Errorf("decision = %v, want \"shared-no-remote\"", obj["decision"])
	}
	// Under --global the top-level directive must name the --global consent verb.
	if got, _ := obj["expected"].(string); !strings.Contains(got, schema.SharedConsentCommandGlobal) {
		t.Errorf("expected = %q, want the --global consent verb %q", got, schema.SharedConsentCommandGlobal)
	}

	rawOpts, ok := obj["options"].([]interface{})
	if !ok || len(rawOpts) != 1 {
		t.Fatalf("options = %v, want exactly one (no adopt path without a remote)", obj["options"])
	}
	o, _ := rawOpts[0].(map[string]interface{})
	if id, _ := o["id"].(string); id != "migrate-shared" {
		t.Errorf("option id = %v, want \"migrate-shared\"", o["id"])
	}
	// The runnable command inside the option must be the --global verb too: an
	// agent extracts the command from here, not from the prose directive.
	cmds, _ := o["commands"].([]interface{})
	if len(cmds) != 1 || cmds[0] != schema.SharedConsentCommandGlobal {
		t.Errorf("commands = %v, want [%q]", cmds, schema.SharedConsentCommandGlobal)
	}
}

// TestHandleRemoteMigrateGateJSON_BluntGlobal is the blunt remote-backed
// stop's twin of the test above (gastownhall/beads#8975). Its
// designated-migrator option carries the forced two-word verb, which is
// target-scoped like the consent verb, so under --global the runnable command
// must aim at the global database. So must the adopt option's pull
// (gastownhall/beads#8974): --global points the pull's open at the global
// database, and the bare pull would move the project's.
func TestHandleRemoteMigrateGateJSON_BluntGlobal(t *testing.T) {
	origGlobal := globalFlag
	globalFlag = true
	defer func() { globalFlag = origGlobal }()

	gate := &schema.RemoteMigrateGateError{
		CurrentVersion: 66, LatestVersion: 67, Pending: 1,
		FallbackReason: "shared-store", Shared: true,
	}

	origStderr := os.Stderr
	r, w, pipeErr := os.Pipe()
	if pipeErr != nil {
		t.Fatal(pipeErr)
	}
	os.Stderr = w
	defer func() { os.Stderr = origStderr }()
	handleRemoteMigrateGateJSON(gate)
	_ = w.Close()

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatal(err)
	}
	_ = r.Close()

	var parsed struct {
		Gate struct {
			Options []struct {
				ID       string   `json:"id"`
				Commands []string `json:"commands"`
			} `json:"options"`
		} `json:"remote_migrate_gate"`
	}
	if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
		t.Fatalf("json.Unmarshal stderr: %v\nstderr was: %s", err, buf.String())
	}
	got := map[string][]string{}
	for _, o := range parsed.Gate.Options {
		got[o.ID] = o.Commands
	}
	if cmds := got["migrate"]; len(cmds) != 2 || cmds[0] != schema.SharedConsentCommandForcedGlobal || cmds[1] != "bd dolt push" {
		t.Errorf("migrate commands = %v, want [%q \"bd dolt push\"]", cmds, schema.SharedConsentCommandForcedGlobal)
	}
	if cmds := got["adopt"]; len(cmds) != 1 || cmds[0] != globalPullCommand {
		t.Errorf("adopt commands = %v, want [%q]", cmds, globalPullCommand)
	}
}

// TestHandleRemoteMigrateGateJSON_LocalOnlyAdopt: under dolt.local-only the
// adopt option runs the pull that syncs anyway (schema.LocalOnlyPullCommand,
// gastownhall/beads#8974), and under --global that pull aims at the global
// database like the plain one does.
func TestHandleRemoteMigrateGateJSON_LocalOnlyAdopt(t *testing.T) {
	origGlobal := globalFlag
	defer func() { globalFlag = origGlobal }()
	for global, want := range map[bool]string{false: schema.LocalOnlyPullCommand, true: globalLocalOnlyPullCommand} {
		globalFlag = global
		gate := &schema.RemoteMigrateGateError{
			CurrentVersion: 66, LatestVersion: 67, Pending: 1,
			FallbackReason: "shared-store", Shared: true, RemoteSyncDisabled: true,
		}

		origStderr := os.Stderr
		r, w, pipeErr := os.Pipe()
		if pipeErr != nil {
			t.Fatal(pipeErr)
		}
		os.Stderr = w
		handleRemoteMigrateGateJSON(gate)
		_ = w.Close()
		os.Stderr = origStderr
		var buf bytes.Buffer
		if _, err := io.Copy(&buf, r); err != nil {
			t.Fatal(err)
		}
		_ = r.Close()

		var parsed struct {
			Gate struct {
				Options []struct {
					ID       string   `json:"id"`
					Commands []string `json:"commands"`
				} `json:"options"`
			} `json:"remote_migrate_gate"`
		}
		if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
			t.Fatalf("json.Unmarshal stderr: %v\nstderr was: %s", err, buf.String())
		}
		var adopt []string
		for _, o := range parsed.Gate.Options {
			if o.ID == "adopt" {
				adopt = o.Commands
			}
		}
		if len(adopt) != 1 || adopt[0] != want {
			t.Errorf("--global=%v: adopt commands = %v, want [%q]", global, adopt, want)
		}
	}
}

// TestHandleRemoteMigrateGateJSON_RefreshError covers a `bd dolt pull` whose
// own open could not fetch the remote (gastownhall/beads#8974): the refusal
// reflects the last successful fetch, and the --json block says so in a field
// rather than in a line printed ahead of it, so stderr stays one JSON document.
func TestHandleRemoteMigrateGateJSON_RefreshError(t *testing.T) {
	pinJSONOutput(t, true)
	gate := &schema.RemoteMigrateGateError{
		CurrentVersion: 66, LatestVersion: 67, Pending: 1,
		FallbackReason: "shared-store", Shared: true,
		RefreshError: "could not fetch origin: dial tcp: i/o timeout",
	}
	stdioMutex.Lock()
	_, stderr := captureStdio(t, func() { handleRemoteMigrateGateJSON(gate) })
	stdioMutex.Unlock()
	var parsed struct {
		Gate map[string]interface{} `json:"remote_migrate_gate"`
	}
	if err := json.Unmarshal([]byte(stderr), &parsed); err != nil {
		t.Fatalf("stderr is not one JSON document: %v\n%s", err, stderr)
	}
	if got, _ := parsed.Gate["refresh_error"].(string); got != gate.RefreshError {
		t.Errorf("refresh_error = %q, want %q", got, gate.RefreshError)
	}

	gate.RefreshError = ""
	stdioMutex.Lock()
	_, stderr = captureStdio(t, func() { handleRemoteMigrateGateJSON(gate) })
	stdioMutex.Unlock()
	parsed.Gate = nil
	if err := json.Unmarshal([]byte(stderr), &parsed); err != nil {
		t.Fatalf("stderr is not one JSON document: %v\n%s", err, stderr)
	}
	if _, ok := parsed.Gate["refresh_error"]; ok {
		t.Error("refresh_error is present on a refusal whose open did not fail to fetch")
	}
}

// TestRenderTypedOpenError pins the rendering every store-open path depends
// on: the Dolt store open, the proxied unit-of-work provider open, and
// `bd serve`'s startup all call it, and all three must produce the whole
// actionable block rather than a one-line `%v`. A gate refusal at `bd serve`
// startup is the case with no operator watching, so the daemon's log is the
// only place the remediation can appear.
func TestRenderTypedOpenError(t *testing.T) {
	capture := func(fn func() bool) (string, bool) {
		origStderr := os.Stderr
		r, w, pipeErr := os.Pipe()
		if pipeErr != nil {
			t.Fatal(pipeErr)
		}
		os.Stderr = w
		handled := fn()
		_ = w.Close()
		os.Stderr = origStderr

		var buf bytes.Buffer
		if _, err := io.Copy(&buf, r); err != nil {
			t.Fatal(err)
		}
		_ = r.Close()
		return buf.String(), handled
	}

	t.Run("shared-store gate refusal renders the full block", func(t *testing.T) {
		gate := &schema.RemoteMigrateGateError{
			CurrentVersion: 53, LatestVersion: 66, Pending: 13,
			Decision: "shared-no-remote",
		}
		out, handled := capture(func() bool {
			return renderTypedOpenError(fmt.Errorf("uow: init schema: %w", gate))
		})
		if !handled {
			t.Fatal("renderTypedOpenError = false, want true for a wrapped gate refusal")
		}
		if out != gate.UserMessage() {
			t.Errorf("rendered output is not the full UserMessage:\n%s", out)
		}
		for _, want := range []string{"co-resident", "bd migrate schema", "so are reads that"} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
		if strings.Contains(strings.ToLower(out), "keep working") {
			t.Errorf("output promises reads keep working:\n%s", out)
		}
	})

	t.Run("a proxied read the drift stopped renders the gate's stop, not the drift", func(t *testing.T) {
		// uow's readThroughRefusedMigration joins a shaped stop to the
		// SchemaBehindError when this binary's reads cannot query the old
		// schema. A proxied read is where the forced verb's caveat sends the
		// operator to see that stop (gastownhall/beads#6656), and the drift's
		// own remedy names the bare `bd migrate schema` the front door
		// refuses, so the stop is what renders.
		pinJSONOutput(t, false)
		gate := &schema.RemoteMigrateGateError{
			CurrentVersion: 66, LatestVersion: 74, Pending: 8,
			Decision: "adopt", Shared: true, Proxied: true,
		}
		drift := &schema.SchemaBehindError{DBVersion: 66, BinaryVersion: 74}
		out, handled := capture(func() bool {
			return renderTypedOpenError(fmt.Errorf("uow: init schema: %w", errors.Join(gate, drift)))
		})
		if !handled {
			t.Fatal("renderTypedOpenError = false, want true for a gate refusal joined to the drift")
		}
		if out != gate.UserMessage() {
			t.Errorf("rendered output is not the stop's full UserMessage:\n%s", out)
		}
		if !strings.Contains(out, "adopt the remote's migrated database instead") {
			t.Errorf("output missing the adopt stop:\n%s", out)
		}
		if strings.Contains(out, "schema version mismatch") {
			t.Errorf("output carries the drift error instead of only the stop:\n%s", out)
		}
	})

	t.Run("an ordinary error is left to the caller", func(t *testing.T) {
		out, handled := capture(func() bool {
			return renderTypedOpenError(errors.New("connection refused"))
		})
		if handled {
			t.Error("renderTypedOpenError = true, want false for an untyped error")
		}
		if out != "" {
			t.Errorf("nothing should be printed for an untyped error, got:\n%s", out)
		}
	})
}
