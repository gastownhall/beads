package schema

import (
	"strings"
	"testing"
)

// bluntRemoteBody is the blunt #4515 body server and embedded mode print,
// pinned byte for byte: bd-5hl9dg rewords it for proxied-server workspaces
// only, and the other topologies must keep reading exactly this. Its
// designated-migrator route names `bd migrate schema --force`, the forced verb
// every topology accepts (gastownhall/beads#8975), and its adopt route is the
// pull, which adopts an existing clone where `bd bootstrap` never replaces one
// (gastownhall/beads#8974; with the smart gate opted out it names the older
// release's pull instead, see TestAdoptsByPull).
const bluntRemoteBody = "\n" +
	"  This database syncs with a remote. Applying schema migrations on more than\n" +
	"  one clone independently forks the schema so `bd dolt pull` can no longer\n" +
	"  merge — the break is silent and unrecoverable.\n" +
	"\n" +
	"  Choose one:\n" +
	"    • You are the designated migrator (only ONE machine should be): migrate,\n" +
	"      then publish the migrated database to the remote:\n" +
	"        bd migrate schema --force\n" +
	"        (or BD_ALLOW_REMOTE_MIGRATE=1 bd migrate schema in scripted/CI use)\n" +
	"        bd dolt push\n" +
	"    • Another machine has already migrated and pushed: adopt its database\n" +
	"      instead of migrating here, by pulling it:\n" +
	"        bd dolt pull\n" +
	"      When this clone has no unpushed commits and no uncommitted changes, the\n" +
	"      pull fast-forwards it to the migrated database and nothing local is lost;\n" +
	"      otherwise it stops without merging and says why.\n" +
	"\n" +
	"  Several machines on one remote? Only ONE migrates. Get every other clone\n" +
	"  fully in sync on its current binary, then after the migrator pushes run\n" +
	"  `bd dolt pull` on each before upgrading it — its upgrade then has nothing\n" +
	"  to migrate and needs no re-clone.\n"

func bluntRemoteRefusal(shared, proxied bool, reason string) *RemoteMigrateGateError {
	return &RemoteMigrateGateError{
		CurrentVersion: 66,
		LatestVersion:  74,
		Pending:        8,
		Shared:         shared,
		Proxied:        proxied,
		FallbackReason: reason,
	}
}

// TestBluntRemoteRefusalUnchangedOffProxied pins the blunt refusal server and
// embedded mode print. It passes before and after bd-5hl9dg: that change
// must not move a byte of it.
func TestBluntRemoteRefusalUnchangedOffProxied(t *testing.T) {
	for _, tc := range []struct {
		name   string
		shared bool
		reason string
	}{
		{name: "server mode (shared store)", shared: true, reason: fallbackReasonSharedStore},
		{name: "embedded (unreadable remote state)", reason: fallbackReasonUnreadableState},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := bluntRemoteRefusal(tc.shared, false, tc.reason)
			want := "refusing to auto-apply 8 pending schema migrations to a remote-backed database (v66 -> v74): migrating clones independently forks the schema (#4259)\n" +
				bluntRemoteBody + e.fallbackReasonNote()
			if got := e.UserMessage(); got != want {
				t.Errorf("UserMessage changed off proxied-server mode.\n got:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

// TestBluntRemoteRefusalProxied covers bd-5hl9dg: on a proxied-server
// workspace whose database has a Dolt remote (the `bd init --proxied-server`
// default in a repository with a git origin), the blunt refusal used to offer
// `bd migrate --force`, `BD_ALLOW_REMOTE_MIGRATE=1 bd migrate`,
// `bd dolt push` and `bd dolt pull`, which the proxied front door refuses,
// and `bd bootstrap`, which creates a stray local database there. It has to
// name what that workspace can run instead.
func TestBluntRemoteRefusalProxied(t *testing.T) {
	msg := bluntRemoteRefusal(true, true, fallbackReasonSharedStore).UserMessage()

	for _, want := range []string{
		"proxied-server mode",
		"\n        " + SharedConsentCommandForced + "\n",
		"ONE clone of that remote",
		"library client",
		"server host",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("proxied blunt refusal missing %q:\n%s", want, msg)
		}
	}
	// None of these may appear as a command to run. Each is a line the
	// ordinary body prints on its own; the proxied body only names them in
	// prose, as refused or as run on the server host.
	for _, refused := range []string{
		"\n        bd migrate --force\n",
		"=1 bd migrate in scripted/CI use",
		// Refused without --force by the proxied front door (#6656).
		AllowRemoteMigrateEnv + "=1 " + SharedConsentCommand,
		"\n        bd dolt push\n",
		"\n        bd bootstrap\n",
		"Push first (`bd dolt push`)",
		"run\n  `bd dolt pull` on each",
	} {
		if strings.Contains(msg, refused) {
			t.Errorf("proxied blunt refusal still prescribes %q, which this workspace cannot run:\n%s", refused, msg)
		}
	}
	// The decision and its one-line summary are unchanged: only the guidance
	// is reworded.
	if !strings.HasPrefix(msg, bluntRemoteRefusal(true, false, fallbackReasonSharedStore).Error()+"\n") {
		t.Errorf("proxied refusal changed its summary line:\n%s", msg)
	}
	if !strings.HasSuffix(msg, bluntRemoteRefusal(true, true, fallbackReasonSharedStore).fallbackReasonNote()) {
		t.Errorf("proxied refusal dropped the smart gate note:\n%s", msg)
	}
}

// bluntRemoteBodyManagedLocal is the blunt body on a managed-local
// proxied-server workspace, which runs `bd dolt push` and `bd dolt pull`
// itself (PullRunsHere): the designated migrator pushes from here, with the
// library clients stopped around the forced migrate, and the adopt route is
// the manual one, since the pull does not take a schema migration.
const bluntRemoteBodyManagedLocal = "\n" +
	"  This database syncs with a remote. Applying schema migrations on more than\n" +
	"  one clone independently forks the schema so `bd dolt pull` can no longer\n" +
	"  merge — the break is silent and unrecoverable.\n" +
	"\n" +
	"  This workspace is in proxied-server mode. Its front door refuses the bare\n" +
	"  `bd migrate`.\n" +
	"\n" +
	"  Choose one:\n" +
	"    • You are the designated migrator (migrate on ONE clone of that remote\n" +
	"      only): stop every library client connected to this proxy's backend,\n" +
	"      then run, once, from this workspace:\n" +
	"        bd migrate schema --force\n" +
	"      Restart those clients once it completes, then publish the migrated\n" +
	"      database:\n" +
	"        bd dolt push\n" +
	"    • Another clone has already migrated: do NOT migrate here.\n" +
	"      This proxied-server workspace's `bd dolt pull` does not take a schema\n" +
	"      migration from the remote: it would change the schema underneath the\n" +
	"      library clients connected to this proxy (#6656). `bd bootstrap` never\n" +
	"      replaces an existing database. If this clone has nothing unpushed, adopt\n" +
	"      the remote by hand:\n" +
	"        1. Stop every client of this workspace: anything that runs bd here,\n" +
	"           and the library clients connected to this proxy.\n" +
	"        2. Run `bd dolt stop`.\n" +
	"        3. In the database's directory under the root `bd dolt status` prints\n" +
	"           (by default `.beads/dolt/<database>`), run:\n" +
	"            dolt pull origin main\n" +
	"        4. Run a bd command: it restarts the proxy.\n" +
	"      If this clone has unpushed work, follow\n" +
	"      https://beads.gascity.com/recovery/upgrade#another-clone-already-migrated\n" +
	"\n" +
	"  Several machines on one remote? Only ONE migrates; every other clone\n" +
	"  adopts its result instead of migrating too.\n"

// TestBluntRemoteRefusalManagedLocal pins the blunt refusal on a managed-local
// proxied-server workspace byte for byte, and that an external one keeps the
// refusal wording TestBluntRemoteRefusalProxied pins.
func TestBluntRemoteRefusalManagedLocal(t *testing.T) {
	e := bluntRemoteRefusal(true, true, fallbackReasonSharedStore)
	e.PullRunsHere = true
	msg := e.UserMessage()
	want := "refusing to auto-apply 8 pending schema migrations to a remote-backed database (v66 -> v74): migrating clones independently forks the schema (#4259)\n" +
		bluntRemoteBodyManagedLocal + e.fallbackReasonNote()
	if msg != want {
		t.Errorf("managed-local blunt refusal changed.\n got:\n%s\nwant:\n%s", msg, want)
	}
	// Gas City classifies the blunt stop by these fragments, and reads a
	// line that is only `bd bootstrap` as advice to re-clone.
	for _, marker := range []string{"refusing to auto-apply ", " to a remote-backed database"} {
		if !strings.Contains(msg, marker) {
			t.Errorf("managed-local blunt refusal lost the marker %q", marker)
		}
	}
	assertBootstrapOnlyInline(t, msg)
	for _, refused := range []string{"proxy.dolt_pull.unsupported", "proxy.dolt_push.unsupported", "server host", "direct access", AllowRemoteMigrateEnv + "=1 " + SharedConsentCommand} {
		if strings.Contains(msg, refused) {
			t.Errorf("managed-local blunt refusal names %q:\n%s", refused, msg)
		}
	}
	for _, line := range strings.Split(bluntRemoteBodyManagedLocal, "\n") {
		if n := len([]rune(line)); n > 80 && !strings.Contains(line, "https://") {
			t.Errorf("line is %d columns wide, want at most 80: %q", n, line)
		}
	}

	// The external proxied body is unchanged by the managed-local one.
	if ext := bluntRemoteRefusal(true, true, fallbackReasonSharedStore).UserMessage(); !strings.Contains(ext, "server host") || ext == msg {
		t.Errorf("external proxied blunt refusal lost its refusal wording:\n%s", ext)
	}
}

// TestRemoteRefusalEscapeHint pins the escape command on every remote-backed
// arm: the forced two-word verb, on and off proxied-server mode. The proxied
// front door refuses the bare `bd migrate` on every arm (bd-5hl9dg), and
// gastownhall/beads#8975 standardized server and embedded mode on the same
// verb, so a hint copied from any topology runs on every other one;
// shared-no-remote already did this.
func TestRemoteRefusalEscapeHint(t *testing.T) {
	arms := []struct {
		name string
		e    RemoteMigrateGateError
	}{
		{name: "blunt (shared store)", e: RemoteMigrateGateError{Shared: true, FallbackReason: fallbackReasonSharedStore}},
		{name: "blunt (embedded)", e: RemoteMigrateGateError{FallbackReason: fallbackReasonUnreadableState}},
		{name: "adopt", e: RemoteMigrateGateError{Shared: true, Decision: gateDecisionAdopt}},
		{name: "adopt-ff", e: RemoteMigrateGateError{Shared: true, Decision: gateDecisionAdoptFastForward}},
		{name: "fork-skew", e: RemoteMigrateGateError{Shared: true, Decision: gateDecisionForkSkew, SkewVersions: []int{70}}},
		{name: "data-behind", e: RemoteMigrateGateError{Shared: true, FallbackReason: fallbackReasonDataBehind}},
	}
	for _, arm := range arms {
		t.Run(arm.name+"/off proxied", func(t *testing.T) {
			e := arm.e
			if got := e.EscapeHint(); got != SharedConsentCommandForced {
				t.Errorf("EscapeHint = %q, want %q", got, SharedConsentCommandForced)
			}
		})
		t.Run(arm.name+"/proxied", func(t *testing.T) {
			e := arm.e
			e.Proxied = true
			if got := e.EscapeHint(); got != SharedConsentCommandForced {
				t.Errorf("EscapeHint = %q, want %q", got, SharedConsentCommandForced)
			}
		})
	}
}

// TestRemoteBackedConsentWarningByFront pins the warning forced consent prints
// per front door: a managed-local proxied workspace runs `bd dolt push`
// itself, so only an external one sends the push elsewhere.
func TestRemoteBackedConsentWarningByFront(t *testing.T) {
	consent := migrateConsent{allowed: true, how: "--force"}
	direct := remoteBackedConsentWarning(8, consent, frontDirect)
	external := remoteBackedConsentWarning(8, consent, frontProxied)
	managed := remoteBackedConsentWarning(8, consent, frontProxiedPushRunsHere)
	if want := "Warning: applying 8 pending schema migration(s) to a remote-backed database (--force); only one clone should migrate, then `bd dolt push`\n"; direct != want {
		t.Errorf("direct warning = %q, want %q", direct, want)
	}
	if !strings.Contains(external, "this proxied-server workspace refuses it") {
		t.Errorf("external proxied warning lost the refusal: %q", external)
	}
	if want := "Warning: applying 8 pending schema migration(s) to a remote-backed database (--force); only one clone of that remote should migrate. Publish the result with `bd dolt push`\n"; managed != want {
		t.Errorf("managed-local warning = %q, want %q", managed, want)
	}
}

// TestRemoteSyncOpenWarning pins the warning a remote-sync open prints when it
// continues past the data-behind stop. The server store and the proxied
// provider both print this one text.
func TestRemoteSyncOpenWarning(t *testing.T) {
	e := &RemoteMigrateGateError{CurrentVersion: 66, LatestVersion: 74, Pending: 8, FallbackReason: fallbackReasonDataBehind, Shared: true}
	want := "Warning: " + e.UserMessage() +
		"  Remote-sync command: continuing on schema v66 without migrating, so this\n" +
		"  pull can bring in the commits this clone is behind on. Re-run the command\n" +
		"  you were blocked on once it completes.\n"
	if got := e.RemoteSyncOpenWarning(); got != want {
		t.Errorf("RemoteSyncOpenWarning() =\n%s\nwant:\n%s", got, want)
	}
}
