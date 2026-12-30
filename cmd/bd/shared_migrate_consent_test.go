package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/steveyegge/beads/internal/storage/schema"
)

// captureNoticeStderr runs fn with os.Stderr redirected and returns what it
// wrote.
func captureNoticeStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	fn()
	_ = w.Close()
	os.Stderr = orig

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	return buf.String()
}

// TestIsSchemaMigrateVerbScope pins which invocations count as consent to
// migrate a shared database (gastownhall/beads#5920). Only `bd migrate schema`
// does. Bare `bd migrate` reconciles version/repo-id metadata and never
// applies a schema migration itself, and its flag modes are further still from
// schema work — `bd migrate --update-repo-id` is repo-fingerprint surgery, and
// treating it as consent would let a repo-ID update promote the schema for
// every co-resident client as a side effect.
func TestIsSchemaMigrateVerbScope(t *testing.T) {
	for _, tt := range []struct {
		name string
		cmd  *cobra.Command
		want bool
	}{
		{name: "migrate schema consents", cmd: migrateSchemaCmd, want: true},
		{name: "bare migrate does not", cmd: migrateCmd, want: false},
		{name: "migrate sync does not", cmd: migrateSyncCmd, want: false},
		{name: "an unrelated command does not", cmd: rootCmd, want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := isSchemaMigrateVerb(tt.cmd); got != tt.want {
				t.Fatalf("isSchemaMigrateVerb(%q) = %t, want %t", tt.cmd.Name(), got, tt.want)
			}
		})
	}
}

// TestNoticeSharedMigrateRefusalPerDecision covers the one-shot version-bump
// notice. It fires once per upgrade (.local_version is consumed in the same
// pre-run), so the remedy it names has to be right for THIS refusal — the gate
// returns one error type for several decisions whose correct actions differ,
// and the migrate verb does not unlock the remote-backed ones at all.
func TestNoticeSharedMigrateRefusalPerDecision(t *testing.T) {
	// The notice self-suppresses under --json, so if jsonOutput arrives here
	// already true, every case below reads as "the notice printed nothing" —
	// which is exactly how a leak from an earlier test in the package
	// presents, and is how this test failed in full-package runs while passing
	// under a narrow -run. Pin it, so a failure here can only ever be about
	// this code.
	pinJSONOutput(t, false)

	// dataBehindAbsent is what a data-behind notice must never print: any
	// forced migrate, the push that follows one, or the designated-migrator
	// framing that leads to both. On this stop that recipe IS the #6575
	// wedge — the forced migrate lands while the clone is still behind and the
	// push is then rejected as a non-fast-forward.
	dataBehindAbsent := []string{"--force", "bd dolt push", "designated migrator", "bd migrate"}

	for _, tt := range []struct {
		name     string
		decision string
		// pullFF, reason and shared shape the refusal: whether an adopt-ff
		// remote is at this binary's latest, why the smart gate fell back
		// (data-behind is the one empty-Decision stop with its own remedy),
		// and whether it came from a shared store.
		pullFF bool
		reason string
		shared bool
		want   []string
		absent []string
	}{
		{decision: "shared-no-remote", want: []string{"bd migrate schema"}},
		// The plain adopt stop: this bd could not confirm a fast-forward, so
		// its pull stops on the same refusal, and bd bootstrap never replaces
		// an existing database. The pull that adopts it is the older
		// release's, as the stop's own block says, and no release is named by
		// number.
		{decision: "adopt", want: []string{"'<older bd> dolt pull'", "the bd release this clone was upgraded from"}, absent: []string{"bd bootstrap", "bd migrate schema", "'bd dolt pull'", "dolt.local-only", "1.4.x"}},
		// gastownhall/beads#8974: where the pull fast-forwards to the remote
		// (the remote is at latest), it is the adopt; bd bootstrap never
		// replaces an existing database. Short of latest this bd's pull
		// stops on the same refusal, so the notice names the older release's
		// pull, which fast-forwards the clone.
		{name: "adopt-ff at latest", decision: "adopt-ff", pullFF: true, want: []string{"'bd dolt pull'"}, absent: []string{"bd migrate schema", "bd bootstrap"}},
		{decision: "adopt-ff", want: []string{"'<older bd> dolt pull'", "the bd release this clone was upgraded from"}, absent: []string{"bd migrate schema", "bd bootstrap", "'bd dolt pull'", "dolt.local-only"}},
		{decision: "fork-skew", want: []string{"bd doctor"}, absent: []string{"bd migrate schema"}},
		// gastownhall/beads#8975: the blunt stop names the designated
		// migrator's forced two-word verb and the push, with the condition
		// that picks it. Not the bare `bd migrate`, which only refuses here,
		// nor the bare two-word verb, whose consent is never read with a
		// remote configured. gastownhall/beads#8974: every other clone adopts
		// with the pull.
		{
			decision: "",
			want:     []string{"designated migrator", "'" + schema.SharedConsentCommandForced + "'", "'bd dolt push'", "'bd dolt pull'"},
			absent:   []string{"'bd migrate'", "'" + schema.SharedConsentCommand + "'", "bd migrate --force"},
		},
		// With the smart gate opted out the pull cannot adopt.
		{
			name:     "blunt stop, smart gate opted out",
			decision: "",
			reason:   "opted-out",
			want:     []string{"designated migrator", "'" + schema.SharedConsentCommandForced + "'"},
			absent:   []string{"bd dolt pull"},
		},
		// The #6575 data-behind stop also has an empty Decision, but its only
		// remedy is the pull. The read that prints this notice succeeds, so
		// the stop's own block (with its "Do NOT use ... --force") may never
		// be shown: the notice alone has to get it right, on a shared store
		// and off one.
		{
			name:   "data-behind",
			reason: "data-behind",
			want:   []string{"behind its remote", "'" + schema.DataBehindRemedyCommand + "'", "#6575"},
			absent: dataBehindAbsent,
		},
		{
			name:   "data-behind, shared store",
			reason: "data-behind",
			shared: true,
			want:   []string{"behind its remote", "'" + schema.DataBehindRemedyCommand + "'", "#6575"},
			absent: dataBehindAbsent,
		},
	} {
		name := tt.name
		if name == "" {
			name = tt.decision
		}
		if name == "" {
			name = "blunt stop"
		}
		t.Run(name, func(t *testing.T) {
			out := captureNoticeStderr(t, func() {
				noticeSharedMigrateRefusal(&schema.RemoteMigrateGateError{
					CurrentVersion: 65, LatestVersion: 66, Pending: 1,
					Decision: tt.decision, PullFastForwards: tt.pullFF, FallbackReason: tt.reason, Shared: tt.shared,
				})
			})
			for _, want := range tt.want {
				if !strings.Contains(out, want) {
					t.Errorf("notice for %q missing %q:\n%s", tt.decision, want, out)
				}
			}
			for _, absent := range tt.absent {
				if strings.Contains(out, absent) {
					t.Errorf("notice for %q must not prescribe %q (the verb does not unlock this arm):\n%s",
						tt.decision, absent, out)
				}
			}
			// Coming from bd 1.3.x every issue read needs arrival_seq
			// (0073), so no arm may promise reads keep working meanwhile.
			if strings.Contains(out, "keep working") {
				t.Errorf("notice for %q promises reads keep working:\n%s", tt.decision, out)
			}
		})
	}

	// --json puts a machine-readable gate block on this same stream a moment
	// later; prose prepended to it makes the documented contract unparseable.
	t.Run("suppressed in json mode", func(t *testing.T) {
		pinJSONOutput(t, true)
		out := captureNoticeStderr(t, func() {
			noticeSharedMigrateRefusal(&schema.RemoteMigrateGateError{
				CurrentVersion: 65, LatestVersion: 66, Pending: 1,
				Decision: "shared-no-remote",
			})
		})
		if out != "" {
			t.Errorf("notice must be silent in --json mode, got:\n%s", out)
		}
	})

	t.Run("global flag names the global remedy", func(t *testing.T) {
		orig := globalFlag
		globalFlag = true
		defer func() { globalFlag = orig }()
		out := captureNoticeStderr(t, func() {
			noticeSharedMigrateRefusal(&schema.RemoteMigrateGateError{
				CurrentVersion: 65, LatestVersion: 66, Pending: 1,
				Decision: "shared-no-remote",
			})
		})
		if !strings.Contains(out, schema.SharedConsentCommandGlobal) {
			t.Errorf("notice under --global must name %q:\n%s", schema.SharedConsentCommandGlobal, out)
		}
	})

	t.Run("global flag aims the data-behind pull at the global database", func(t *testing.T) {
		orig := globalFlag
		globalFlag = true
		defer func() { globalFlag = orig }()
		out := captureNoticeStderr(t, func() {
			noticeSharedMigrateRefusal(&schema.RemoteMigrateGateError{
				CurrentVersion: 65, LatestVersion: 66, Pending: 1,
				FallbackReason: "data-behind", Shared: true,
			})
		})
		if want := "'" + schema.DataBehindRemedyCommand + " --global'"; !strings.Contains(out, want) {
			t.Errorf("data-behind notice under --global must name %s:\n%s", want, out)
		}
		if strings.Contains(out, "--force") {
			t.Errorf("data-behind notice under --global names a forced migrate:\n%s", out)
		}
	})

	t.Run("global flag aims the adopting pull at the global database", func(t *testing.T) {
		orig := globalFlag
		globalFlag = true
		defer func() { globalFlag = orig }()
		for name, refusal := range map[string]*schema.RemoteMigrateGateError{
			"blunt":    {CurrentVersion: 65, LatestVersion: 66, Pending: 1},
			"adopt-ff": {CurrentVersion: 65, LatestVersion: 66, Pending: 1, Decision: "adopt-ff", PullFastForwards: true},
		} {
			out := captureNoticeStderr(t, func() { noticeSharedMigrateRefusal(refusal) })
			if want := "'" + globalPullCommand + "'"; !strings.Contains(out, want) {
				t.Errorf("%s notice under --global must name %s:\n%s", name, want, out)
			}
		}
	})

	// gastownhall/beads#8974: under dolt.local-only a plain pull fetches
	// nothing, so the adopting notice names the pull that syncs anyway, aimed
	// at the global database under --global. Not `bd config unset`: it opens
	// the store the refusal blocks.
	t.Run("local-only names the pull that syncs anyway", func(t *testing.T) {
		for _, global := range []bool{false, true} {
			orig := globalFlag
			globalFlag = global
			want := "'" + schema.LocalOnlyPullCommand + "'"
			if global {
				want = "'" + schema.LocalOnlyPullCommand + " --global'"
			}
			for name, refusal := range map[string]*schema.RemoteMigrateGateError{
				"blunt":    {CurrentVersion: 65, LatestVersion: 66, Pending: 1, RemoteSyncDisabled: true},
				"adopt-ff": {CurrentVersion: 65, LatestVersion: 66, Pending: 1, Decision: "adopt-ff", PullFastForwards: true, RemoteSyncDisabled: true},
			} {
				out := captureNoticeStderr(t, func() { noticeSharedMigrateRefusal(refusal) })
				for _, w := range []string{want, "dolt.local-only=true"} {
					if !strings.Contains(out, w) {
						t.Errorf("%s notice under dolt.local-only (--global=%v) is missing %q:\n%s", name, global, w, out)
					}
				}
				if strings.Contains(out, "bd config") {
					t.Errorf("%s notice prescribes a bd config command, which opens the store the refusal blocks:\n%s", name, out)
				}
			}
			globalFlag = orig
		}
		for name, refusal := range map[string]*schema.RemoteMigrateGateError{
			"remote sync on":       {CurrentVersion: 65, LatestVersion: 66, Pending: 1},
			"smart gate opted out": {CurrentVersion: 65, LatestVersion: 66, Pending: 1, FallbackReason: "opted-out", RemoteSyncDisabled: true},
		} {
			out := captureNoticeStderr(t, func() { noticeSharedMigrateRefusal(refusal) })
			if strings.Contains(out, "dolt.local-only") {
				t.Errorf("%s: the notice names dolt.local-only though it does not adopt by pulling:\n%s", name, out)
			}
		}
		// The adopt-ff stop short of latest adopts with the older release's
		// pull, which reads dolt.local-only too, so it carries the override.
		short := &schema.RemoteMigrateGateError{CurrentVersion: 65, LatestVersion: 66, Pending: 1, Decision: "adopt-ff", RemoteSyncDisabled: true}
		out := captureNoticeStderr(t, func() { noticeSharedMigrateRefusal(short) })
		for _, w := range []string{"'BD_DOLT_LOCAL_ONLY=false <older bd> dolt pull'", "dolt.local-only=true"} {
			if !strings.Contains(out, w) {
				t.Errorf("adopt-ff short of latest under dolt.local-only: the notice is missing %q:\n%s", w, out)
			}
		}
	})

	// The plain adopt stop's pull is the older release's: under
	// dolt.local-only it carries the override the stop's block names, under
	// --global the flag, and from a proxied-server workspace it runs on the
	// server host.
	t.Run("plain adopt names the older release's pull", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			global       bool
			refusal      *schema.RemoteMigrateGateError
			want, absent []string
		}{
			{
				name:    "local-only",
				refusal: &schema.RemoteMigrateGateError{CurrentVersion: 65, LatestVersion: 66, Pending: 1, Decision: "adopt", RemoteSyncDisabled: true},
				want:    []string{"'BD_DOLT_LOCAL_ONLY=false <older bd> dolt pull'", "dolt.local-only=true"},
				absent:  []string{"bd bootstrap", "bd config"},
			},
			{
				name:    "global",
				global:  true,
				refusal: &schema.RemoteMigrateGateError{CurrentVersion: 65, LatestVersion: 66, Pending: 1, Decision: "adopt"},
				want:    []string{"'<older bd> dolt pull --global'"},
				absent:  []string{"bd bootstrap"},
			},
			{
				name:    "proxied-server",
				refusal: &schema.RemoteMigrateGateError{CurrentVersion: 65, LatestVersion: 66, Pending: 1, Decision: "adopt", Proxied: true, RemoteSyncDisabled: true},
				want:    []string{"'<older bd> dolt pull'", "server host", "refuses it"},
				absent:  []string{"bd bootstrap", "BD_DOLT_LOCAL_ONLY"},
			},
			{
				// A managed-local workspace runs the pull, but no release's
				// pull adopts there: the notice gives the manual route.
				name:    "managed-local proxied-server",
				refusal: &schema.RemoteMigrateGateError{CurrentVersion: 65, LatestVersion: 66, Pending: 1, Decision: "adopt", Proxied: true, PullRunsHere: true, RemoteSyncDisabled: true},
				want:    []string{schema.ManagedLocalAdoptRoute, "does not take a schema migration", "`bd bootstrap` never replaces an existing database"},
				absent:  []string{"<older bd>", "server host", "refuses it", "BD_DOLT_LOCAL_ONLY"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				orig := globalFlag
				globalFlag = tc.global
				defer func() { globalFlag = orig }()
				out := captureNoticeStderr(t, func() { noticeSharedMigrateRefusal(tc.refusal) })
				for _, w := range tc.want {
					if !strings.Contains(out, w) {
						t.Errorf("notice is missing %q:\n%s", w, out)
					}
				}
				for _, a := range tc.absent {
					if strings.Contains(out, a) {
						t.Errorf("notice names %q:\n%s", a, out)
					}
				}
			})
		}
	})

	t.Run("global flag names the forced global verb on the blunt stop", func(t *testing.T) {
		orig := globalFlag
		globalFlag = true
		defer func() { globalFlag = orig }()
		out := captureNoticeStderr(t, func() {
			noticeSharedMigrateRefusal(&schema.RemoteMigrateGateError{
				CurrentVersion: 65, LatestVersion: 66, Pending: 1,
			})
		})
		if !strings.Contains(out, "'"+schema.SharedConsentCommandForcedGlobal+"'") {
			t.Errorf("blunt notice under --global must name %q:\n%s", schema.SharedConsentCommandForcedGlobal, out)
		}
	})

	t.Run("an untyped error prints nothing", func(t *testing.T) {
		out := captureNoticeStderr(t, func() { noticeSharedMigrateRefusal(io.EOF) })
		if out != "" {
			t.Errorf("only a gate refusal should produce a notice, got:\n%s", out)
		}
	})
}

// TestSharedRefusalPrescribesAWorkingVerb closes the loop the review flagged:
// the shared-store refusal names a command, and that command must actually run
// wherever the refusal can appear. Off the proxy that is the bare
// `bd migrate schema`. In proxied-server mode the front door refuses the bare
// verb unless --force (gastownhall/beads#6656), so there the refusal has to
// prescribe the forced verb, and that verb has to get past the front door.
//
// The pairing is checked structurally rather than by driving a proxied
// workspace: the command the gate prescribes IS SharedConsentCommand, and the
// verb that grants consent for it is migrateSchemaCmd.
func TestSharedRefusalPrescribesAWorkingVerb(t *testing.T) {
	refusal := &schema.RemoteMigrateGateError{
		CurrentVersion: 65, LatestVersion: 66, Pending: 1,
		Decision: "shared-no-remote", Shared: true,
	}

	if got := refusal.EscapeHint(); got != schema.SharedConsentCommand {
		t.Fatalf("EscapeHint = %q, want %q", got, schema.SharedConsentCommand)
	}
	opts := refusal.Options()
	if len(opts) != 1 || len(opts[0].Commands) != 1 || opts[0].Commands[0] != schema.SharedConsentCommand {
		t.Fatalf("Options = %+v, want the single %q remedy", opts, schema.SharedConsentCommand)
	}
	if !strings.Contains(refusal.UserMessage(), schema.SharedConsentCommand) {
		t.Errorf("UserMessage must name the remedy:\n%s", refusal.UserMessage())
	}

	// The prescribed command is `bd <path of migrateSchemaCmd>`, and that is
	// exactly the command isSchemaMigrateVerb grants consent for.
	wantPath := "bd " + strings.TrimPrefix(migrateSchemaCmd.CommandPath(), rootCmd.Name()+" ")
	if wantPath != schema.SharedConsentCommand {
		t.Fatalf("the gate prescribes %q but the consenting verb is %q", schema.SharedConsentCommand, wantPath)
	}
	if !isSchemaMigrateVerb(migrateSchemaCmd) {
		t.Fatal("the command the gate prescribes must be the one that grants consent")
	}

	t.Run("proxied", func(t *testing.T) {
		proxied := *refusal
		proxied.Proxied = true
		if got := proxied.EscapeHint(); got != schema.SharedConsentCommandForced {
			t.Fatalf("EscapeHint = %q, want %q", got, schema.SharedConsentCommandForced)
		}
		opts := proxied.Options()
		if len(opts) != 1 || len(opts[0].Commands) != 1 || opts[0].Commands[0] != schema.SharedConsentCommandForced {
			t.Fatalf("Options = %+v, want the single %q remedy", opts, schema.SharedConsentCommandForced)
		}

		// The prescribed command, parsed the way the CLI would, gets past the
		// proxied front door on every topology; the bare verb does not.
		for _, topology := range allProxiedTopologies {
			for _, tc := range []struct {
				command string
				passes  bool
			}{
				{schema.SharedConsentCommandForced, true},
				{schema.SharedConsentCommand, false},
			} {
				t.Run(string(topology)+"/"+tc.command, func(t *testing.T) {
					args := strings.Fields(strings.TrimPrefix(tc.command, "bd "))
					target, flagArgs, err := rootCmd.Find(args)
					if err != nil || target != migrateSchemaCmd {
						t.Fatalf("%q resolves to %v (%v), want migrate schema", tc.command, target, err)
					}
					setMigrateSchemaForce(t, "")
					if err := target.ParseFlags(flagArgs); err != nil {
						t.Fatalf("parse %q: %v", tc.command, err)
					}
					_, _, err = runProxyRegistryGate(t, target, topology)
					if passes := err == nil; passes != tc.passes {
						t.Errorf("%q on %s: front door err = %v, want passes=%v", tc.command, topology, err, tc.passes)
					}
				})
			}
		}

		// Under --global both channels name the forced global verb, not the
		// bare global one the front door would refuse.
		origGlobal := globalFlag
		globalFlag = true
		t.Cleanup(func() { globalFlag = origGlobal })

		var hint bytes.Buffer
		printGlobalDatabaseConsentHint(&hint, &proxied)
		if !strings.Contains(hint.String(), schema.SharedConsentCommandForcedGlobal) {
			t.Errorf("--global hint must name %q:\n%s", schema.SharedConsentCommandForcedGlobal, hint.String())
		}

		stdioMutex.Lock()
		_, stderr := captureStdio(t, func() { handleRemoteMigrateGateJSON(&proxied) })
		stdioMutex.Unlock()
		var parsed struct {
			Gate struct {
				Expected string `json:"expected"`
				Options  []struct {
					Commands []string `json:"commands"`
				} `json:"options"`
			} `json:"remote_migrate_gate"`
		}
		if err := json.Unmarshal([]byte(stderr), &parsed); err != nil {
			t.Fatalf("gate JSON: %v\n%s", err, stderr)
		}
		if !strings.Contains(parsed.Gate.Expected, schema.SharedConsentCommandForcedGlobal) {
			t.Errorf("expected = %q, want the forced --global verb %q", parsed.Gate.Expected, schema.SharedConsentCommandForcedGlobal)
		}
		if opts := parsed.Gate.Options; len(opts) != 1 || len(opts[0].Commands) != 1 ||
			opts[0].Commands[0] != schema.SharedConsentCommandForcedGlobal {
			t.Errorf("options = %+v, want the single %q command", opts, schema.SharedConsentCommandForcedGlobal)
		}
	})
}

// TestPrintGlobalDatabaseConsentHint pins the one fact the gate's own block
// cannot know: which database the invocation targeted. Under --global the open
// hits `beads_global`, so the block's unflagged `bd migrate schema` would
// migrate the project database and leave the refusal in place.
func TestPrintGlobalDatabaseConsentHint(t *testing.T) {
	orig := globalFlag
	defer func() { globalFlag = orig }()

	sharedNoRemote := &schema.RemoteMigrateGateError{
		CurrentVersion: 65, LatestVersion: 66, Pending: 1,
		Decision: "shared-no-remote", Shared: true,
	}

	globalFlag = false
	var off bytes.Buffer
	printGlobalDatabaseConsentHint(&off, sharedNoRemote)
	if off.Len() != 0 {
		t.Errorf("no hint without --global, got:\n%s", off.String())
	}

	globalFlag = true
	var on bytes.Buffer
	printGlobalDatabaseConsentHint(&on, sharedNoRemote)
	if !strings.Contains(on.String(), schema.SharedConsentCommandGlobal) {
		t.Errorf("hint must name %q:\n%s", schema.SharedConsentCommandGlobal, on.String())
	}

	// The data-behind stop on a shared store is the arm where "the same verb
	// with the same flag" is not enough: it is remote-backed by construction,
	// so the bare verb's consent is never read and a --global rewrite of it is
	// still a command that cannot succeed. Mirrors the JSON retarget.
	var behind bytes.Buffer
	printGlobalDatabaseConsentHint(&behind, &schema.RemoteMigrateGateError{
		CurrentVersion: 66, LatestVersion: 67, Pending: 1,
		FallbackReason: "data-behind", Shared: true,
	})
	if !strings.Contains(behind.String(), schema.SharedConsentCommandForcedGlobal) {
		t.Errorf("the shared data-behind hint must name %q:\n%s",
			schema.SharedConsentCommandForcedGlobal, behind.String())
	}

	// The blunt remote-backed stop's migrate step is the designated
	// migrator's forced verb (gastownhall/beads#8975), for the same reason.
	var blunt bytes.Buffer
	printGlobalDatabaseConsentHint(&blunt, &schema.RemoteMigrateGateError{
		CurrentVersion: 66, LatestVersion: 67, Pending: 1,
		FallbackReason: "shared-store", Shared: true,
	})
	if !strings.Contains(blunt.String(), schema.SharedConsentCommandForcedGlobal) {
		t.Errorf("the blunt remote-backed hint must name %q:\n%s",
			schema.SharedConsentCommandForcedGlobal, blunt.String())
	}

	// A remedy that includes a pull — the data-behind stop, and the adopt
	// routes (gastownhall/beads#8974) — needs the pull aimed at the global
	// database too: --global points the pull's open there.
	for name, refusal := range map[string]*schema.RemoteMigrateGateError{
		"data-behind": {CurrentVersion: 66, LatestVersion: 67, Pending: 1, FallbackReason: "data-behind", Shared: true},
		"blunt":       {CurrentVersion: 66, LatestVersion: 67, Pending: 1, FallbackReason: "shared-store", Shared: true},
		"adopt-ff":    {CurrentVersion: 66, LatestVersion: 67, Pending: 1, Decision: "adopt-ff", PullFastForwards: true, Shared: true},
	} {
		var hint bytes.Buffer
		printGlobalDatabaseConsentHint(&hint, refusal)
		if !strings.Contains(hint.String(), globalPullCommand) {
			t.Errorf("%s: the --global hint must name %q:\n%s", name, globalPullCommand, hint.String())
		}
	}
	// Under dolt.local-only the adopting pull is the one that syncs anyway.
	for name, refusal := range map[string]*schema.RemoteMigrateGateError{
		"blunt":    {CurrentVersion: 66, LatestVersion: 67, Pending: 1, FallbackReason: "shared-store", Shared: true, RemoteSyncDisabled: true},
		"adopt-ff": {CurrentVersion: 66, LatestVersion: 67, Pending: 1, Decision: "adopt-ff", PullFastForwards: true, Shared: true, RemoteSyncDisabled: true},
	} {
		var hint bytes.Buffer
		printGlobalDatabaseConsentHint(&hint, refusal)
		if !strings.Contains(hint.String(), globalLocalOnlyPullCommand) {
			t.Errorf("%s under dolt.local-only: the --global hint must name %q:\n%s", name, globalLocalOnlyPullCommand, hint.String())
		}
	}
	// The plain adopt stop, and the adopt-ff stop short of latest, adopt with
	// the older release's pull, so under --global the hint names that pull
	// with the flag, never the migrate step their blocks forbid.
	for name, refusal := range map[string]*schema.RemoteMigrateGateError{
		"plain adopt":                     {CurrentVersion: 66, LatestVersion: 67, Pending: 1, Decision: "adopt", Shared: true},
		"plain adopt, proxied-server":     {CurrentVersion: 66, LatestVersion: 67, Pending: 1, Decision: "adopt", Shared: true, Proxied: true},
		"adopt-ff short of latest":        {CurrentVersion: 66, LatestVersion: 67, Pending: 1, Decision: "adopt-ff", Shared: true},
		"plain adopt, dolt.local-only":    {CurrentVersion: 66, LatestVersion: 67, Pending: 1, Decision: "adopt", RemoteSyncDisabled: true},
		"adopt-ff short, dolt.local-only": {CurrentVersion: 66, LatestVersion: 67, Pending: 1, Decision: "adopt-ff", RemoteSyncDisabled: true},
	} {
		var hint bytes.Buffer
		printGlobalDatabaseConsentHint(&hint, refusal)
		want := "\n        " + refusal.OlderReleasePull() + " --global\n"
		if !strings.Contains(hint.String(), want) || strings.Contains(hint.String(), "bd migrate schema") {
			t.Errorf("%s: the --global hint must name %q and no migrate step:\n%s", name, want, hint.String())
		}
	}
	// A managed-local proxied workspace runs the pull here, so its
	// data-behind stop gets the pull hint; its adopt stops name no release's
	// pull, so the hint points the manual route at the global database.
	var managedBehind bytes.Buffer
	printGlobalDatabaseConsentHint(&managedBehind, &schema.RemoteMigrateGateError{
		CurrentVersion: 66, LatestVersion: 67, Pending: 1, FallbackReason: "data-behind", Shared: true, Proxied: true, PullRunsHere: true,
	})
	if !strings.Contains(managedBehind.String(), globalPullCommand) || !strings.Contains(managedBehind.String(), schema.SharedConsentCommandForcedGlobal) {
		t.Errorf("managed-local data-behind: the --global hint must name %q and %q:\n%s", globalPullCommand, schema.SharedConsentCommandForcedGlobal, managedBehind.String())
	}
	var externalBehind bytes.Buffer
	printGlobalDatabaseConsentHint(&externalBehind, &schema.RemoteMigrateGateError{
		CurrentVersion: 66, LatestVersion: 67, Pending: 1, FallbackReason: "data-behind", Shared: true, Proxied: true,
	})
	if strings.Contains(externalBehind.String(), globalPullCommand) {
		t.Errorf("external proxied data-behind: the --global hint names the pull its front door refuses:\n%s", externalBehind.String())
	}
	for _, decision := range []string{"adopt", "adopt-ff"} {
		var hint bytes.Buffer
		printGlobalDatabaseConsentHint(&hint, &schema.RemoteMigrateGateError{
			CurrentVersion: 66, LatestVersion: 67, Pending: 1, Decision: decision, Shared: true, Proxied: true, PullRunsHere: true,
		})
		out := hint.String()
		if !strings.Contains(out, "manual\n  adopt route above") || !strings.Contains(out, "beads_global") {
			t.Errorf("managed-local %s: the --global hint must point the manual route at the global database:\n%s", decision, out)
		}
		for _, absent := range []string{"<older bd>", "bd migrate schema", "bd dolt pull"} {
			if strings.Contains(out, absent) {
				t.Errorf("managed-local %s: the --global hint names %q:\n%s", decision, absent, out)
			}
		}
	}
}

// expectRemoteBackedSharedProbe mocks the probe sequence a shared,
// remote-backed store makes before the gate decides: CurrentVersion, then
// PendingVersions (both a cursor probe plus a max-version read), then the
// remote count. With the smart router pinned off, no further query follows
// either outcome, so an unmet expectation means the gate took a path this test
// does not describe.
func expectRemoteBackedSharedProbe(mock sqlmock.Sqlmock) {
	for range 2 {
		mock.ExpectQuery(regexp.QuoteMeta("SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = DATABASE()")).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		mock.ExpectQuery("^SHOW TABLES$").
			WillReturnRows(sqlmock.NewRows([]string{"Tables_in_beads"}).AddRow("schema_migrations"))
		mock.ExpectQuery(`SELECT COALESCE\(MAX\(version\), 0\) FROM schema_migrations`).
			WillReturnRows(sqlmock.NewRows([]string{"version"}).AddRow(1))
	}
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM dolt_remotes`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
}

// runPrescribedConsent replays the root PersistentPreRunE for one command line
// and reports what the real shared gate does afterwards on a remote-backed
// store. It resolves the command through the same cobra lookup the pre-run
// uses and feeds it to the same two predicates, so a command string that is
// not actually the consenting verb cannot pass by looking like one.
func runPrescribedConsent(t *testing.T, cmdline string) error {
	t.Helper()
	t.Setenv(schema.SmartGateEnv, "0")
	t.Setenv(schema.AllowRemoteMigrateEnv, "0")

	args := strings.Fields(strings.TrimPrefix(cmdline, "bd "))
	target, rest, err := rootCmd.Find(args)
	if err != nil {
		t.Fatalf("the gate prescribes %q, which does not resolve to a command: %v", cmdline, err)
	}
	if target == rootCmd {
		t.Fatalf("the gate prescribes %q, which resolves to bare bd", cmdline)
	}
	if err := target.ParseFlags(rest); err != nil {
		t.Fatalf("the gate prescribes %q, whose flags do not parse: %v", cmdline, err)
	}
	t.Cleanup(func() {
		// These cobra commands are package-level singletons, so a parsed flag
		// outlives the test that parsed it and would silently consent for the
		// next one.
		target.Flags().VisitAll(func(f *pflag.Flag) {
			if !f.Changed {
				return
			}
			_ = f.Value.Set(f.DefValue)
			f.Changed = false
		})
		schema.SetForceAllowRemoteMigrate(false)
		schema.SetSharedMigrateConsent(false)
	})

	// The two lines the root pre-run runs, verbatim in effect.
	schema.SetForceAllowRemoteMigrate(isForcedMigrate(target))
	schema.SetSharedMigrateConsent(isSchemaMigrateVerb(target) && !isPreviewCommand(target))

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	expectRemoteBackedSharedProbe(mock)

	var gateErr error
	_ = captureNoticeStderr(t, func() {
		gateErr = schema.CheckSharedStoreMigrateGate(context.Background(), db, "", nil, nil)
	})
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations for %q: %v", cmdline, err)
	}
	return gateErr
}

// TestDataBehindSharedConsentCommandUnlocks is the executing twin of
// TestSharedRefusalPrescribesAWorkingVerb, for the #6575 data-behind stop on a
// shared store — the one arm where the structural pairing that test checks is
// not enough.
//
// That stop always has a remote configured (behind-ness is read from the
// remote-tracking ref), and on the remote-backed arm the bare verb's consent
// is never read: schema.sharedMigrateConsent has a single reader, inside
// sharedNoRemoteGate, which is reachable only when no remote is configured.
// So the option this refusal carries has to be checked by RUNNING its consent
// path. Asserting its wording is exactly what let a dead command ship: the
// pre-existing tests pinned the option's text and passed throughout.
//
// The command under test is taken from Options() rather than written out here,
// so this stays a test of whatever the gate actually prescribes.
func TestDataBehindSharedConsentCommandUnlocks(t *testing.T) {
	behindShared := &schema.RemoteMigrateGateError{
		CurrentVersion: 66, LatestVersion: 67, Pending: 1,
		FallbackReason: "data-behind", Shared: true,
	}

	opts := behindShared.Options()
	if len(opts) != 2 || opts[1].ID != "migrate-shared-after-pulling" || len(opts[1].Commands) != 1 {
		t.Fatalf("Options() = %+v, want pull-first then a single-command consent step", opts)
	}
	prescribed := opts[1].Commands[0]

	t.Run("the prescribed command unlocks the post-pull retry", func(t *testing.T) {
		if err := runPrescribedConsent(t, prescribed); err != nil {
			t.Fatalf("the gate prescribes %q for this state, but running its consent path still refuses: %v",
				prescribed, err)
		}
	})

	// The counterfactual, and the regression pin: the command that shipped.
	// If this ever passes, the consent read has moved and the option above can
	// go back to the bare verb.
	t.Run("the bare verb does not, which is why the option carries --force", func(t *testing.T) {
		err := runPrescribedConsent(t, schema.SharedConsentCommand)
		if err == nil {
			t.Fatal("the bare verb now unlocks a remote-backed shared store; revisit SharedConsentCommandForced")
		}
		if !schema.IsRemoteMigrateGateError(err) {
			t.Fatalf("want the gate refusal, got %T: %v", err, err)
		}
	})

	// Every surface that names a consent command for this stop must name the
	// one just executed — the finding was four surfaces agreeing on a dead
	// command, so agreement alone is not the property worth pinning.
	t.Run("the prose surfaces name the executed command", func(t *testing.T) {
		for name, surface := range map[string]string{
			"UserMessage":    behindShared.UserMessage(),
			"AgentDirective": behindShared.AgentDirective(),
		} {
			if !strings.Contains(surface, prescribed) {
				t.Errorf("%s does not name the prescribed consent command %q:\n%s", name, prescribed, surface)
			}
		}
	})
}

// TestBluntRemoteRefusalMigrateCommandUnlocks is the executing twin for the
// blunt remote-backed stop's designated-migrator option
// (gastownhall/beads#8975). That option used to name `bd migrate --force`,
// which runs in server and embedded mode but which the proxied front door
// refuses; it now names the two-word forced verb. The prescribed command is
// taken from Options() and run through the same consent path the root
// pre-run takes, so the option cannot name a command that leaves the
// remote-backed shared store refused.
func TestBluntRemoteRefusalMigrateCommandUnlocks(t *testing.T) {
	blunt := &schema.RemoteMigrateGateError{
		CurrentVersion: 66, LatestVersion: 67, Pending: 1,
		FallbackReason: "shared-store", Shared: true,
	}
	opts := blunt.Options()
	if len(opts) != 2 || opts[0].ID != "migrate" || len(opts[0].Commands) != 2 {
		t.Fatalf("Options() = %+v, want the migrate option (migrate, push) first", opts)
	}
	prescribed := opts[0].Commands[0]
	if prescribed != schema.SharedConsentCommandForced {
		t.Fatalf("the designated-migrator option names %q, want %q", prescribed, schema.SharedConsentCommandForced)
	}
	if err := runPrescribedConsent(t, prescribed); err != nil {
		t.Fatalf("the gate prescribes %q to the designated migrator, but running its consent path still refuses: %v",
			prescribed, err)
	}
	if !strings.Contains(blunt.UserMessage(), "\n        "+prescribed+"\n") {
		t.Errorf("UserMessage does not name the prescribed command %q:\n%s", prescribed, blunt.UserMessage())
	}
}

// pinProxiedServerGlobals makes usesProxiedServer() answer `on` from the
// package globals for the rest of the test, so a leak from an earlier test
// cannot decide which verb a renderer prescribes.
func pinProxiedServerGlobals(t *testing.T, on bool) {
	t.Helper()
	origGlobals, origProxied := testModeUseGlobals, proxiedServerMode
	testModeUseGlobals, proxiedServerMode = true, on
	t.Cleanup(func() { testModeUseGlobals, proxiedServerMode = origGlobals, origProxied })
}

// TestNoticeSharedMigrateRefusalProxiedPrescribesTheForcedVerb pins the
// version-bump notice's shared-no-remote remedy on proxied workspaces
// (gastownhall/beads#6656): the bare `bd migrate schema` is refused there
// unless --force, so the notice names the forced verb and the co-resident
// client-stop precondition. The branch is defensive: the notice's only
// caller, autoMigrateOnVersionBump, returns before any open on a
// proxied-server workspace, so this calls the notice directly. The
// dolt.NewFromConfig open that caller uses never sets the gate's Proxied
// marker, so the workspace's own proxied mode counts too. Off the proxy the
// bare verb stays.
func TestNoticeSharedMigrateRefusalProxiedPrescribesTheForcedVerb(t *testing.T) {
	pinJSONOutput(t, false)
	for _, tt := range []struct {
		name          string
		gateProxied   bool
		workspaceProx bool
		global        bool
		want          string
		proxied       bool
	}{
		{name: "direct keeps the bare verb", want: schema.SharedConsentCommand},
		{name: "direct global keeps the bare global verb", global: true, want: schema.SharedConsentCommandGlobal},
		{name: "gate marks proxied", gateProxied: true, want: schema.SharedConsentCommandForced, proxied: true},
		{name: "workspace is proxied", workspaceProx: true, want: schema.SharedConsentCommandForced, proxied: true},
		{name: "proxied global", gateProxied: true, global: true, want: schema.SharedConsentCommandForcedGlobal, proxied: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pinProxiedServerGlobals(t, tt.workspaceProx)
			origGlobal := globalFlag
			globalFlag = tt.global
			t.Cleanup(func() { globalFlag = origGlobal })

			out := captureNoticeStderr(t, func() {
				noticeSharedMigrateRefusal(&schema.RemoteMigrateGateError{
					CurrentVersion: 65, LatestVersion: 66, Pending: 1,
					Decision: "shared-no-remote", Proxied: tt.gateProxied,
				})
			})
			if !strings.Contains(out, "'"+tt.want+"'") {
				t.Errorf("notice must prescribe '%s':\n%s", tt.want, out)
			}
			if got := strings.Contains(out, "--force"); got != tt.proxied {
				t.Errorf("notice names --force = %t, want %t:\n%s", got, tt.proxied, out)
			}
			if got := strings.Contains(out, "co-resident library clients are stopped"); got != tt.proxied {
				t.Errorf("notice names the client-stop precondition = %t, want %t:\n%s", got, tt.proxied, out)
			}
			if strings.Contains(out, "keep working") {
				t.Errorf("notice promises reads keep working:\n%s", out)
			}
		})
	}
}

// TestNoticeDataBehindProxiedSendsThePullToTheServerHost pins the version-bump
// notice's data-behind remedy on a proxied workspace. The front door refuses
// `bd dolt pull` there (proxy.dolt_pull.unsupported), so the notice says where
// to run it instead, and, as everywhere else on this stop, never names a forced
// migrate: the proxied front door lets `bd migrate schema --force` through, so
// naming it would hand the wedge to the one topology that can still take it.
// TestNoticeDataBehindManagedLocalNamesThePullHere pins the version-bump
// notice's data-behind remedy on a managed-local proxied workspace, whose
// `bd dolt pull` runs here: the plain pull, with no server host, and still no
// forced migrate.
func TestNoticeDataBehindManagedLocalNamesThePullHere(t *testing.T) {
	pinJSONOutput(t, false)
	pinProxiedServerGlobals(t, true)
	out := captureNoticeStderr(t, func() {
		noticeSharedMigrateRefusal(&schema.RemoteMigrateGateError{
			CurrentVersion: 65, LatestVersion: 66, Pending: 1,
			FallbackReason: "data-behind", Shared: true, Proxied: true, PullRunsHere: true,
		})
	})
	if want := "run '" + schema.DataBehindRemedyCommand + "' first."; !strings.Contains(out, want) {
		t.Errorf("managed-local data-behind notice is missing %q:\n%s", want, out)
	}
	for _, absent := range []string{"server host", "refuses it", "--force", "bd dolt push", "designated migrator"} {
		if strings.Contains(out, absent) {
			t.Errorf("managed-local data-behind notice names %q:\n%s", absent, out)
		}
	}
}

func TestNoticeDataBehindProxiedSendsThePullToTheServerHost(t *testing.T) {
	pinJSONOutput(t, false)
	for _, tt := range []struct {
		name          string
		gateProxied   bool
		workspaceProx bool
	}{
		{name: "gate marks proxied", gateProxied: true},
		{name: "workspace is proxied", workspaceProx: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pinProxiedServerGlobals(t, tt.workspaceProx)
			out := captureNoticeStderr(t, func() {
				noticeSharedMigrateRefusal(&schema.RemoteMigrateGateError{
					CurrentVersion: 65, LatestVersion: 66, Pending: 1,
					FallbackReason: "data-behind", Shared: true, Proxied: tt.gateProxied,
				})
			})
			for _, want := range []string{"'" + schema.DataBehindRemedyCommand + "'", "server host", "#6575"} {
				if !strings.Contains(out, want) {
					t.Errorf("proxied data-behind notice is missing %q:\n%s", want, out)
				}
			}
			for _, absent := range []string{"--force", "bd dolt push", "designated migrator"} {
				if strings.Contains(out, absent) {
					t.Errorf("proxied data-behind notice names %q:\n%s", absent, out)
				}
			}
		})
	}
}

// TestInitJoinGuidanceProxiedPrescribesTheForcedVerb pins the bd init join
// guidance (gastownhall/beads#6656): when the refusing gate is marked proxied,
// the guidance names the forced verb, which a proxied front door lets
// through; off the proxy it keeps the bare verb. The branch is defensive: the
// guidance's only caller is init's non-proxied open, which never returns a
// refusal marked proxied, so this calls the guidance directly.
func TestInitJoinGuidanceProxiedPrescribesTheForcedVerb(t *testing.T) {
	for _, tt := range []struct {
		proxied bool
		want    string
	}{
		{proxied: false, want: schema.SharedConsentCommand},
		{proxied: true, want: schema.SharedConsentCommandForced},
	} {
		name := "direct"
		if tt.proxied {
			name = "proxied"
		}
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			printInitJoinGuidance(&buf, &schema.RemoteMigrateGateError{
				CurrentVersion: 65, LatestVersion: 66, Pending: 1,
				Decision: "shared-no-remote", Proxied: tt.proxied,
			})
			out := buf.String()
			if !strings.Contains(out, "`"+tt.want+"`") {
				t.Errorf("init join guidance must name `%s`:\n%s", tt.want, out)
			}
			if got := strings.Contains(out, "--force"); got != tt.proxied {
				t.Errorf("init join guidance names --force = %t, want %t:\n%s", got, tt.proxied, out)
			}
		})
	}
}
