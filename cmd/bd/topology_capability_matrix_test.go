//go:build cgo && unix

package main

// Front-door capability matrix across storage topologies.
//
// THIS IS A CHARACTERIZATION TEST. Every expectation below records what bd
// does TODAY, including the behavior that is wrong. It is green because it
// describes the present, not because the present is good. Rows carrying a
// knownBad string are tracked defects; the slice that fixes one must flip its
// expectation in the same diff, and that flip is the review artifact proving
// the fix landed.
//
// Do NOT "fix" a failing row by relaxing it. A red row means behavior moved;
// either the move was intended (flip the row) or it is a regression.
//
// Reading the output: each cell is classified by `matrixOutcome` (what
// happened) and `matrixReason` (why it is allowed to be that way).
// REFUSED_TYPED + design is a deliberate, permanent policy refusal.
// REFUSED_TYPED + unimplemented is a capability gap a later slice closes.
// WRONG_ANSWER and DEGRADED are bugs bd currently ships. The distinction is
// the whole point of this file: the refusal surface today mixes all three and
// a reader cannot otherwise tell them apart.
//
// The `reason` column is asserted against production: every typed refusal
// carries a `reason` field (capability_registry.go's ProxyRefusalReason), and a
// REFUSED_TYPED row fails unless the two agree. A refusal whose reason moves
// from unimplemented to design (or back) is a policy change and must flip here.

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
	"github.com/steveyegge/beads/internal/testutil"
)

// ---------------------------------------------------------------------------
// Outcome taxonomy
// ---------------------------------------------------------------------------

type matrixOutcome string

const (
	// outcomeHonored: the command ran and the topology did not stand in its way.
	outcomeHonored matrixOutcome = "HONORED"
	// outcomeRefusedTyped: front-door refusal carrying a stable proxy.* code.
	outcomeRefusedTyped matrixOutcome = "REFUSED_TYPED"
	// outcomeRefusedUntyped: refused with a bare string and no machine-readable
	// code. A downstream JSON consumer cannot classify these.
	outcomeRefusedUntyped matrixOutcome = "REFUSED_UNTYPED"
	// outcomeWrongAnswer: exited successfully and reported something false.
	outcomeWrongAnswer matrixOutcome = "WRONG_ANSWER"
	// outcomeDegraded: exited successfully having silently skipped the work.
	outcomeDegraded matrixOutcome = "DEGRADED"
	// outcomeError: reached the command, which then failed on its own merits.
	// Not a topology refusal — the front door let it through.
	outcomeError matrixOutcome = "ERROR"
)

type matrixReason string

const (
	reasonNA = matrixReason("-")
	// reasonDesign: refusing is correct and is expected to stay that way.
	reasonDesign = matrixReason("design")
	// reasonUnimplemented: refusing is a capability gap, not a policy.
	reasonUnimplemented = matrixReason("unimplemented")
)

// expectation is the observed contract for one command on one topology.
type expectation struct {
	outcome matrixOutcome
	// code is the proxy.* capability code, for outcomeRefusedTyped only.
	code string
	// substr must appear in the combined output.
	substr string
	// absent, when set, must NOT appear in the combined output. This is how a
	// silent omission (config show dropping database-backed settings) is
	// pinned down as a wrong answer rather than a formatting difference.
	absent string
	// stderrSubstr, when set, must appear on stderr and NOT on stdout. It pins
	// a warning to the stream a --json consumer does not parse.
	stderrSubstr string
	// stdoutOneJSON, when set, requires stdout to hold exactly one JSON object
	// and nothing else: the command's report, uncontaminated by a warning.
	stdoutOneJSON bool
	// knownBad names the defect this cell documents. Required for
	// WRONG_ANSWER and DEGRADED; a later slice deletes it when it flips.
	knownBad string
	reason   matrixReason
	// allowTextFallback lets a REFUSED_TYPED row pass on the substring alone
	// when the refusal arrives as text instead of JSON carrying `code`.
	//
	// No row sets it, and that is a measurement, not an oversight: all five
	// topologies were run and every REFUSED_TYPED cell — including the nested
	// `bd dolt *` and `bd backup *` doors — emitted JSON with a stable
	// `proxy.*` code. The field exists so that if a front door ever does
	// render its refusal as text, the exception is enumerated on that one row
	// with a note naming it, rather than reinstated as a blanket fallback that
	// would let a code silently vanish from every other typed row — which is
	// the regression a JSON consumer cannot classify and this column exists to
	// catch.
	allowTextFallback bool
	// reasonMissing records, on a REFUSED_TYPED row, that production emits
	// the typed code but no `reason` field — a refusal built outside the
	// capability registry. It is a tracked defect, so the row must also carry
	// a knownBad naming it, and the cell is marked ! in the report. The row
	// fails the moment production starts sending a reason, which is the
	// prompt to delete this flag and let the reason assertion pin it.
	reasonMissing bool
}

// probe is one command exercised across every topology.
//
// Adding a command to the matrix is a single row here. `direct` applies to
// every direct-class topology and `proxied` to every proxied-class one, which
// mirrors bd's own ProxyMode axis; `override` pins a single topology when the
// two-class default is not enough. When a later slice makes managed-local
// honor something external topologies still refuse, that lands as one
// override entry, not new plumbing.
//
// notProbedOn withholds a command from named topologies, mapping each to the
// reason. It is for a command that is unsafe to RUN there, which is a
// different statement from an expectation and must not be written as one:
// deliberatelyNotProbed already says this at whole-command granularity, and
// this is the same idea one cell down. The reason is printed in the report, so
// the gap stays visible instead of reading as coverage.
type probe struct {
	name        string
	args        []string
	direct      expectation
	proxied     expectation
	override    map[string]expectation
	notProbedOn map[string]string
}

func (p probe) want(topology string, class topologyClass) expectation {
	if e, ok := p.override[topology]; ok {
		return e
	}
	if class == classProxied {
		return p.proxied
	}
	return p.direct
}

// ---------------------------------------------------------------------------
// The matrix
// ---------------------------------------------------------------------------

const (
	topoEmbedded       = "embedded"
	topoDirectLocal    = "direct-local-server"
	topoDirectExternal = "direct-external-server"
	topoProxiedLocal   = "proxied-local"
	topoProxiedTCP     = "proxied-external-tcp"
)

// capabilityProbes is the table. One row per command family from the 1.3.1
// priority order, plus control rows that must be honored everywhere.
var capabilityProbes = []probe{
	// --- control: plain CRUD must work on every topology -------------------
	{
		name:    "list",
		args:    []string{"list"},
		direct:  expectation{outcome: outcomeHonored, reason: reasonNA},
		proxied: expectation{outcome: outcomeHonored, reason: reasonNA},
	},
	{
		// `list` is the one command that carries --max-rows through the
		// proxied reader (proxy_capability.go:230).
		name:    "list --max-rows",
		args:    []string{"list", "--max-rows", "5"},
		direct:  expectation{outcome: outcomeHonored, reason: reasonNA},
		proxied: expectation{outcome: outcomeHonored, reason: reasonNA},
	},

	// --- the two verified wrong answers ------------------------------------
	{
		// Every topology reports the process it actually depends on. Proxied
		// used to be the outlier: status read the CLASSIC pidfile, which
		// proxied mode never writes, and answered "not running" while the
		// proxy was serving CRUD. It now reads the proxy's own records and
		// reports the proxy and its dolt backend separately. Direct-local and
		// direct-external both report a live server, one bd-owned and one not.
		name: "dolt status",
		args: []string{"dolt", "status"},
		direct: expectation{
			outcome: outcomeHonored, substr: `"running": true`, reason: reasonNA,
		},
		proxied: expectation{
			// `running` describes the PROXY — the endpoint every bd command
			// connects through — and the honored rows ahead of this one have
			// just started it. The rest of the payload (mode, proxy pid/port,
			// backend_managed on an external backend) is asserted field by
			// field by the dolt lifecycle tests; what this cell pins is the
			// cross-topology claim, that no topology's status lies about
			// whether the thing bd talks to is up.
			outcome: outcomeHonored, substr: `"running": true`, reason: reasonNA,
		},
		override: map[string]expectation{
			topoEmbedded: {
				outcome: outcomeHonored, substr: `"mode": "embedded"`, reason: reasonNA,
			},
		},
	},
	{
		// collectDatabaseEntries calls ensureDirectMode, which fails under
		// proxied, and the error is swallowed with `return nil`. Every
		// database-backed setting silently disappears with no marker.
		name: "config show",
		args: []string{"config", "show"},
		direct: expectation{
			outcome: outcomeHonored, substr: `"source": "database"`, reason: reasonNA,
		},
		proxied: expectation{
			outcome: outcomeWrongAnswer, substr: `"source": "default"`, absent: `"source": "database"`,
			knownBad: "config_show.go collectDatabaseEntries swallows the proxied error and omits every DB-stored setting (design 1.5 / slice S6)",
			reason:   reasonNA,
		},
	},

	// --- dolt start: probed only where it cannot start anything -------------
	{
		// The same command, three refusal surfaces. A proxied workspace's dolt
		// backend belongs to the proxy, which spawns it on demand and reaps it
		// when idle, so bd refuses with a code a JSON consumer can branch on.
		// Embedded refuses too — there is no server to start — but with a bare
		// string and no code. Direct-local is the one topology where bd owns
		// the server and the command is its own honored idempotent no-op.
		name: "dolt start",
		args: []string{"dolt", "start"},
		direct: expectation{
			// The fixture's `bd init --server` already started it, so this is
			// the adopt path: doltserver.Start finds the recorded server live
			// and returns it rather than launching a second one.
			outcome: outcomeHonored, substr: "Dolt server started", reason: reasonNA,
		},
		proxied: expectation{
			outcome: outcomeRefusedTyped, code: "proxy.dolt_start.conflict",
			substr: "dolt start is not supported in proxied-server mode",
			reason: reasonDesign,
			// dolt_proxied_lifecycle.go builds this refusal by hand rather
			// than through the capability registry, so its JSON has the code
			// but no `reason` — a consumer cannot tell design from gap here.
			reasonMissing: true,
			knownBad:      "proxied `dolt start` refusal (proxy.dolt_start.conflict) omits the `reason` field every registry refusal carries",
		},
		override: map[string]expectation{
			topoEmbedded: {
				outcome: outcomeRefusedUntyped,
				substr:  "'bd dolt start' is not supported in embedded mode",
				reason:  reasonDesign,
			},
		},
		notProbedOn: map[string]string{
			// The configured host is 127.0.0.1, so the remote-host ownership
			// guard does not fire and doltserver.Start goes on to put a
			// bd-owned sql-server over this workspace's own .beads/dolt — for
			// a workspace whose server bd does not own. That is worth
			// recording, but not by running it: the external-server fixture
			// tears down only its proxy, so whatever the start leaves behind
			// outlives the test, and this matrix must not leak a dolt server
			// onto a shared host. Probe it when the fixture can stop one.
			topoDirectExternal: "`bd dolt start` would launch a bd-owned sql-server over the workspace's .beads/dolt " +
				"(host is 127.0.0.1, so the remote-host guard does not fire) and the external-server fixture has no " +
				"`bd dolt stop` teardown for it, so the process would outlive the test",
		},
	},

	// --- doctor -------------------------------------------------------------
	{
		name: "doctor",
		args: []string{"doctor"},
		direct: expectation{
			outcome: outcomeHonored, substr: `"checks"`, reason: reasonNA,
		},
		proxied: expectation{
			outcome: outcomeRefusedTyped, code: "proxy.doctor.unsupported",
			substr: "doctor is not supported in proxied-server mode",
			reason: reasonUnimplemented,
		},
		override: map[string]expectation{
			// Embedded does not refuse: it prints guidance and exits 0, so a
			// CI gate running `bd doctor` scores a pass having checked nothing.
			topoEmbedded: {
				outcome: outcomeDegraded, substr: "not yet supported in embedded mode",
				knownBad: "doctor exits 0 on embedded without running checks; a CI gate cannot tell this from success (design 1.5 names the proxied twin; the embedded one is found by this matrix)",
				reason:   reasonNA,
			},
		},
	},

	// --- backup family (consumer priority #1, slice S3) ---------------------
	//
	// The first topology-differentiated rule: routed over the proxied
	// provider where bd owns the Dolt server (managed-local), refused BY
	// DESIGN against a server bd does not own, because the backup remote is
	// registered on the server and is global to every client of it
	// (capability_registry.go backupRefusal). Managed-local therefore behaves
	// exactly like the direct topologies, and that is what its override pins.
	{
		name: "backup status",
		args: []string{"backup", "status"},
		direct: expectation{
			outcome: outcomeHonored, substr: `"configured"`, reason: reasonNA,
		},
		proxied: expectation{
			outcome: outcomeRefusedTyped, code: "proxy.backup.unsupported",
			substr: "backup status is not supported in proxied-server mode against a Dolt server bd does not own",
			reason: reasonDesign,
		},
		override: map[string]expectation{
			topoProxiedLocal: {
				outcome: outcomeHonored, substr: `"configured"`, reason: reasonNA,
			},
		},
	},
	{
		name: "backup sync",
		args: []string{"backup", "sync"},
		direct: expectation{
			outcome: outcomeError, substr: "no backup destination configured", reason: reasonNA,
		},
		proxied: expectation{
			outcome: outcomeRefusedTyped, code: "proxy.backup.unsupported",
			substr: "backup sync is not supported in proxied-server mode against a Dolt server bd does not own",
			reason: reasonDesign,
		},
		override: map[string]expectation{
			topoProxiedLocal: {
				outcome: outcomeError, substr: "no backup destination configured", reason: reasonNA,
			},
		},
	},

	// --- version-control verbs (slice S4) -----------------------------------
	{
		// Routed over the proxied provider by runDoltCommitProxiedServer
		// (GH#4995), so it is honored on every topology. The workspace has no
		// uncommitted changes, so the honored answer is "Nothing to commit."
		// everywhere; the row pins that the topology no longer stands in the way.
		name: "dolt commit",
		args: []string{"dolt", "commit", "-m", "matrix probe"},
		direct: expectation{
			outcome: outcomeHonored, reason: reasonNA,
		},
		proxied: expectation{
			outcome: outcomeHonored, reason: reasonNA,
		},
	},
	//
	// push, remote list and sync are the backup family's shape (S4, S5;
	// capability_registry.go remoteSyncRefusal): routed over the proxied
	// provider on managed-local, refused BY DESIGN against a server bd does
	// not own, where the transfer runs with that server's credentials and the
	// remotes are global to every client of the database. So managed-local
	// answers like the direct topologies, which its overrides pin; the
	// workspace has no remote, so the honored answers are the no-remote ones.
	{
		name: "dolt push",
		args: []string{"dolt", "push"},
		direct: expectation{
			outcome: outcomeHonored, substr: "No remote is configured", reason: reasonNA,
		},
		proxied: expectation{
			outcome: outcomeRefusedTyped, code: "proxy.dolt_push.unsupported",
			substr: "dolt push is not supported in proxied-server mode against a Dolt server bd does not own",
			reason: reasonDesign,
		},
		override: map[string]expectation{
			topoProxiedLocal: {
				outcome: outcomeHonored, substr: "No remote is configured", reason: reasonNA,
			},
		},
	},
	{
		name: "dolt remote list",
		args: []string{"dolt", "remote", "list"},
		direct: expectation{
			// Renders an empty JSON array; there is no stable marker beyond
			// "exit 0 and no refusal", which is what this row asserts.
			outcome: outcomeHonored, reason: reasonNA,
		},
		proxied: expectation{
			outcome: outcomeRefusedTyped, code: "proxy.dolt_remote.unsupported",
			substr: "dolt remote list is not supported in proxied-server mode against a Dolt server bd does not own",
			reason: reasonDesign,
		},
		override: map[string]expectation{
			topoProxiedLocal: {
				outcome: outcomeHonored, substr: "[]", reason: reasonNA,
			},
		},
	},
	{
		name: "sync",
		args: []string{"sync"},
		direct: expectation{
			outcome: outcomeHonored, substr: `"status": "no-remote"`, reason: reasonNA,
		},
		proxied: expectation{
			outcome: outcomeRefusedTyped, code: "proxy.sync.unsupported",
			substr: "sync is not supported in proxied-server mode against a Dolt server bd does not own",
			reason: reasonDesign,
		},
		override: map[string]expectation{
			topoProxiedLocal: {
				outcome: outcomeHonored, substr: `"status": "no-remote"`, reason: reasonNA,
			},
		},
	},

	// --- refused by design: shared-history semantics are undefined ----------
	{
		name: "branch",
		args: []string{"branch"},
		direct: expectation{
			outcome: outcomeHonored, substr: `"branches"`, reason: reasonNA,
		},
		proxied: expectation{
			outcome: outcomeRefusedTyped, code: "proxy.branch.unsupported",
			substr: "branch is not supported in proxied-server mode",
			reason: reasonDesign,
		},
	},
	{
		name: "flatten",
		args: []string{"flatten"},
		direct: expectation{
			// Refuses without --force, which is its own safety interlock and
			// nothing to do with topology.
			outcome: outcomeError, substr: "irreversible", reason: reasonNA,
		},
		proxied: expectation{
			outcome: outcomeRefusedTyped, code: "proxy.flatten.unsupported",
			substr: "flatten is not supported in proxied-server mode",
			reason: reasonDesign,
		},
	},

	// --- transform family (slice S7) ----------------------------------------
	{
		name: "rename",
		args: []string{"rename", "zz-000000", "zz-111111"},
		direct: expectation{
			outcome: outcomeError, reason: reasonNA,
		},
		proxied: expectation{
			outcome: outcomeRefusedTyped, code: "proxy.transform.unsupported",
			substr: "rename is not supported in proxied-server mode",
			reason: reasonUnimplemented,
		},
	},

	// --- formula verbs (slice S7, demand-gated) ------------------------------
	{
		name: "cook",
		args: []string{"cook", "matrix-probe-no-such-formula.yaml"},
		direct: expectation{
			outcome: outcomeError, reason: reasonNA,
		},
		proxied: expectation{
			outcome: outcomeRefusedTyped, code: "proxy.formula.unsupported",
			substr: "cook is not supported in proxied-server mode",
			reason: reasonUnimplemented,
		},
	},

	// --- flag-level capability ------------------------------------------------
	{
		// The cap is refused rather than silently dropped, which is correct.
		// The fix is threading it through the UOW reader as `list` already
		// does, not lifting the refusal.
		name: "ready --max-rows",
		args: []string{"ready", "--max-rows", "5"},
		direct: expectation{
			outcome: outcomeHonored, reason: reasonNA,
		},
		proxied: expectation{
			outcome: outcomeRefusedTyped, code: "proxy.max_rows.unsupported",
			substr: "--max-rows / BEADS_MAX_ROWS is not supported in proxied-server mode",
			reason: reasonUnimplemented,
		},
	},

	// --- compact -------------------------------------------------------------
	{
		// HONORED proxied, which is NOT what proxyMaintenanceRefusals["compact"]
		// suggests on a quick read. validateProxyMaintenanceBeforeProvider
		// short-circuits to nil when the command has no --dolt flag
		// (proxy_capability.go:168-172), and root `bd compact` — the Dolt
		// history compaction command — has no such flag. So that table row is
		// unreachable from this command path. Recorded here because a reader
		// auditing the table would otherwise expect a refusal.
		name: "compact",
		args: []string{"compact"},
		direct: expectation{
			outcome: outcomeHonored, reason: reasonNA,
		},
		proxied: expectation{
			outcome: outcomeHonored, reason: reasonNA,
		},
	},

	// --- migrate schema: refused on proxied unless forced ---------------------
	{
		// The 1.3.0 release lifted this verb on proxied workspaces, and that
		// lift was the defect (gastownhall/beads#6656): the provider open IS
		// the migration, and it promotes the schema underneath every library
		// client of the proxy's backend, none of which the proxy tracks. So
		// the bare verb is now a typed design refusal that names the forced
		// route. It runs in the refusal partition, behind the
		// no-provider-side-effects invariants: refusing after the open would
		// be refusing after the migration.
		name: "migrate schema",
		args: []string{"migrate", "schema"},
		direct: expectation{
			// Under --json the direct path reports its schema state as a
			// payload; a freshly initialized workspace is already current.
			outcome: outcomeHonored, substr: `"status": "current"`, reason: reasonNA,
		},
		proxied: expectation{
			outcome: outcomeRefusedTyped, code: "proxy.migrate.unsupported",
			substr: "without --force", reason: reasonDesign,
		},
	},
	{
		// The sanctioned route past the refusal above: the operator stops the
		// co-resident clients, forces, restarts them. It keeps the 1.3.0
		// behaviour it was lifted with, defect included — it reports no
		// applied count — and that knownBad moved here from the bare row
		// with the behaviour. `absent` pins the key's absence so a consumer
		// knows it must not read a missing `applied` as zero. The front
		// door's client-stop warning goes to stderr, leaving stdout the one
		// report a --json caller parses.
		name: "migrate schema --force",
		args: []string{"migrate", "schema", "--force"},
		direct: expectation{
			outcome: outcomeHonored, substr: `"status": "current"`, reason: reasonNA,
			stdoutOneJSON: true, absent: "close co-resident library clients",
		},
		proxied: expectation{
			outcome: outcomeDegraded, substr: "reconciled during provider open", absent: `"applied"`,
			stderrSubstr: "close co-resident library clients", stdoutOneJSON: true,
			knownBad: "proxied migrate schema reports no applied count (design 1.5 / slice S6)",
			reason:   reasonNA,
		},
	},
}

// deliberatelyNotProbed records commands this matrix will not run, and why.
// Leaving them undocumented would let a reader mistake absence for coverage.
var deliberatelyNotProbed = map[string]string{
	// `dolt start` is no longer here: it is a probe row with per-topology
	// notProbedOn reasons, which is strictly more informative than withholding
	// the whole command. Embedded and proxied modes are probed; the direct server modes carry
	// their measured reasons for withholding the unsafe start probe.
	"restore": "`bd restore` restores an ISSUE, not a backup; the backup verb is `bd backup restore`, which is already " +
		"covered by the backup rows. Probing it adds a row that says nothing about the backup family.",
	"backup restore": "would need a real backup destination to distinguish a topology refusal from a missing-backup error. " +
		"Covered indirectly by `backup status` / `backup sync`, which pin the family's per-topology policy " +
		"(routed on managed-local by S3, refused by design off-host).",
}

// ---------------------------------------------------------------------------
// Topologies
// ---------------------------------------------------------------------------

type topologyClass string

const (
	classDirect  topologyClass = "direct"
	classProxied topologyClass = "proxied"
)

// topologyWorkspace is one initialized bd workspace plus everything needed to
// run the real binary against it and to assert proxied side effects.
type topologyWorkspace struct {
	name      string
	class     topologyClass
	dir       string
	beadsDir  string
	proxyRoot string // empty for non-proxied topologies
	env       []string
}

// run executes the real bd binary and returns stdout, stderr and the exit code.
func (w topologyWorkspace) run(t *testing.T, bd string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(bd, args...)
	cmd.Dir = w.dir
	cmd.Env = w.env
	stdout, stderr, err := runCommandBuffers(t, cmd)
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("[%s] bd %s could not run: %v\nstdout:\n%s\nstderr:\n%s",
				w.name, strings.Join(args, " "), err, stdout.String(), stderr.String())
		}
		code = ee.ExitCode()
	}
	return stdout.String(), stderr.String(), code
}

type topologySpec struct {
	name  string
	class topologyClass
	// make builds the workspace, or calls t.Skip with a reason. Construction
	// is lazy so one unavailable topology never hides the others.
	make func(t *testing.T, bd string) topologyWorkspace
}

// embeddedTopology is always available: no server, no docker, no dolt binary.
func embeddedTopology() topologySpec {
	return topologySpec{
		name: topoEmbedded, class: classDirect,
		make: func(t *testing.T, bd string) topologyWorkspace {
			dir, beadsDir, _ := bdInit(t, bd, "--prefix", "mtxe")
			return topologyWorkspace{
				name: topoEmbedded, class: classDirect,
				dir: dir, beadsDir: beadsDir, env: bdEnv(dir),
			}
		},
	}
}

// directLocalServerTopology is `bd init --server` with no port: bd spawns and
// owns a dolt sql-server under .beads on an OS-allocated ephemeral port.
//
// It needs an env that does NOT carry the package TestMain's BEADS_TEST_MODE
// (which disables auto-start and pins the port to 1) and does NOT carry
// bdEnv's BEADS_DOLT_AUTO_START=0. Teardown is `bd dolt stop`, which reads
// .beads/dolt-server.pid — the only PID this test is entitled to stop.
func directLocalServerTopology() topologySpec {
	return topologySpec{
		name: topoDirectLocal, class: classDirect,
		make: func(t *testing.T, bd string) topologyWorkspace {
			testutil.RequireDoltBinary(t)
			dir := t.TempDir()
			initGitRepoAt(t, dir)
			beadsDir := filepath.Join(dir, ".beads")
			env := directLocalServerEnv(dir)

			t.Cleanup(func() { stopDirectLocalServer(t, bd, dir, beadsDir, env) })

			cmd := exec.Command(bd, "init", "--quiet", "--backend", "dolt", "--server",
				"--prefix", "mtxdl", "--non-interactive", "--skip-agents", "--skip-hooks")
			cmd.Dir = dir
			cmd.Env = env
			stdout, stderr, err := runCommandBuffers(t, cmd)
			if err != nil {
				t.Fatalf("bd init --server (direct local) failed: %v\nstdout:\n%s\nstderr:\n%s",
					err, stdout.String(), stderr.String())
			}
			return topologyWorkspace{
				name: topoDirectLocal, class: classDirect,
				dir: dir, beadsDir: beadsDir, env: env,
			}
		},
	}
}

// directExternalServerTopology reuses newServerModeProject: `bd init --server`
// pointed at the shared test Dolt container, which bd did not start.
func directExternalServerTopology() topologySpec {
	return topologySpec{
		name: topoDirectExternal, class: classDirect,
		make: func(t *testing.T, bd string) topologyWorkspace {
			p := newServerModeProject(t, bd, "mtxdx")
			return topologyWorkspace{
				name: topoDirectExternal, class: classDirect,
				dir: p.dir, beadsDir: p.beadsDir, env: p.env,
			}
		},
	}
}

// proxiedLocalTopology is the managed-local proxy plus its child dolt server.
func proxiedLocalTopology() topologySpec {
	return topologySpec{
		name: topoProxiedLocal, class: classProxied,
		make: func(t *testing.T, bd string) topologyWorkspace {
			requireManagedLocalProxiedEnv(t)
			p := bdManagedLocalInit(t, bd, "mtxpl", 5*time.Minute)
			return topologyWorkspace{
				name: topoProxiedLocal, class: classProxied,
				dir: p.dir, beadsDir: p.beadsDir, proxyRoot: p.proxyRoot, env: bdProxiedEnv(p.dir),
			}
		},
	}
}

// proxiedExternalTCPTopology fronts the shared Dolt container with a proxy.
func proxiedExternalTCPTopology() topologySpec {
	return topologySpec{
		name: topoProxiedTCP, class: classProxied,
		make: func(t *testing.T, bd string) topologyWorkspace {
			requireProxiedServerEnv(t)
			p := newSharedProxiedProject(t, bd, "mtxpx")
			return topologyWorkspace{
				name: topoProxiedTCP, class: classProxied,
				dir: p.dir, beadsDir: p.beadsDir, proxyRoot: p.proxyRoot, env: bdProxiedEnv(p.dir),
			}
		},
	}
}

// ---------------------------------------------------------------------------
// Entry points
// ---------------------------------------------------------------------------

// TestProxiedServerTopologyCapabilityMatrix is the primary entry point.
//
// Named TestProxiedServer* so scripts/ci/gen_proxied_shard_manifest.py
// discovers it and .github/scripts/proxied-cmd-test-shards.txt assigns it a
// shard of //cmd/bd:bd_proxied_test — bazel.yml's proxied-server tier, which
// runs on every pull_request and merge group, not only on push-to-main.
//
// It covers four of the five topologies. managed-local is gated on
// BEADS_TEST_PROXIED_LOCAL, which that lane does not set; it is covered by
// TestManagedLocalProxiedCapabilityMatrix in //cmd/bd:bd_managed_local_test
// instead. Both entry points share this table.
func TestProxiedServerTopologyCapabilityMatrix(t *testing.T) {
	runCapabilityMatrix(t, []topologySpec{
		embeddedTopology(),
		directLocalServerTopology(),
		directExternalServerTopology(),
		proxiedLocalTopology(),
		proxiedExternalTCPTopology(),
	})
}

// ---------------------------------------------------------------------------
// Runner
// ---------------------------------------------------------------------------

type cellResult struct {
	topology string
	probe    string
	outcome  matrixOutcome
	reason   matrixReason
	knownBad bool
}

func runCapabilityMatrix(t *testing.T, topologies []topologySpec) {
	bd := buildEmbeddedBD(t)

	var results []cellResult
	exercised := map[string]bool{}
	skipped := map[string]string{}

	for _, spec := range topologies {
		t.Run(spec.name, func(t *testing.T) {
			// A topology that cannot be built here must say so out loud. A
			// silently skipped topology is the main way this matrix could
			// look green while proving nothing.
			defer func() {
				if skipped[spec.name] != "" {
					return
				}
				switch {
				case t.Skipped():
					skipped[spec.name] = "gated off in this environment"
				case t.Failed() && !exercised[spec.name]:
					// `make` died on t.Fatalf. Without this the report prints
					// "[NOT EXERCISED] <name> — " with a blank reason, which
					// reads like a gating decision rather than a build failure.
					skipped[spec.name] = "failed to build (see subtest output)"
				}
			}()

			w := spec.make(t, bd)
			exercised[spec.name] = true

			// Refusal rows run first, behind the no-side-effect invariants:
			// the provider must never have been constructed. Ordering matters
			// because a later honored probe legitimately starts the proxy.
			refusals, others := partitionProbes(capabilityProbes, spec.name, spec.class)

			if w.class == classProxied && len(refusals) > 0 {
				if err := proxy.Shutdown(w.proxyRoot); err != nil {
					t.Logf("pre-refusal proxy.Shutdown(%s): %v", w.proxyRoot, err)
				}
			}
			before := w.snapshotArtifacts(t)

			for _, p := range refusals {
				p := p
				t.Run(p.name, func(t *testing.T) {
					want := p.want(spec.name, spec.class)
					results = append(results, assertCell(t, w, bd, p, want))
					w.assertNoProviderSideEffects(t, p, before)
				})
			}
			for _, p := range others {
				p := p
				t.Run(p.name, func(t *testing.T) {
					want := p.want(spec.name, spec.class)
					results = append(results, assertCell(t, w, bd, p, want))
				})
			}

			assertCRUDControl(t, w, bd)
		})
	}

	reportMatrix(t, topologies, results, exercised, skipped)
}

// partitionProbes puts the refusal rows for this topology first, preserving
// table order within each group.
func partitionProbes(all []probe, topology string, class topologyClass) (refusals, others []probe) {
	for _, p := range all {
		if _, withheld := p.notProbedOn[topology]; withheld {
			continue
		}
		switch p.want(topology, class).outcome {
		case outcomeRefusedTyped, outcomeRefusedUntyped:
			refusals = append(refusals, p)
		default:
			others = append(others, p)
		}
	}
	return refusals, others
}

// refusalPayload is the typed refusal envelope a front door emits under --json.
type refusalPayload struct {
	Code    string `json:"code"`
	Error   string `json:"error"`
	Mutates bool   `json:"mutates"`
	Reason  string `json:"reason"`
}

// findRefusalJSON looks for a typed refusal payload across the streams in the
// order given. It returns the first object carrying a non-empty "code", else
// the first decodable object, plus whether any object was found at all.
//
// Both streams are searched because the repo encodes coded errors through two
// helpers: HandleProxyCapabilityError writes to stdout (errors.go:99-102) while
// jsonStderrError writes to stderr (errors.go:109-112). A stdout-only scan
// reports "no typed code" for a door that used the latter -- naming the wrong
// defect, and inviting an allowTextFallback opt-in that would reinstate the
// blanket leniency this table deliberately dropped. The REFUSED_UNTYPED arm
// scans `combined` on the same premise; the two arms must agree on which
// streams can carry a code.
//
// Decoding starts at each '{' instead of unmarshalling the whole buffer so a
// line printed before or after the payload cannot hide it.
func findRefusalJSON(streams ...string) (payload refusalPayload, coded bool, found bool) {
	for _, s := range streams {
		for i := strings.IndexByte(s, '{'); i >= 0; {
			var got refusalPayload
			if err := json.NewDecoder(strings.NewReader(s[i:])).Decode(&got); err == nil {
				if got.Code != "" {
					return got, true, true
				}
				if !found {
					payload, found = got, true
				}
			}
			next := strings.IndexByte(s[i+1:], '{')
			if next < 0 {
				break
			}
			i += 1 + next
		}
	}
	return payload, false, found
}

// TestFindRefusalJSON pins the stream-agnostic search the REFUSED_TYPED arm
// relies on. The stderr cases are the ones no topology exercises today: every
// current typed cell encodes to stdout, so without this test the stderr half of
// the premise would be asserted only by a comment.
func TestFindRefusalJSON(t *testing.T) {
	const coded = `{"code":"E_PROXY_UNSUPPORTED","error":"nope","mutates":false}`

	for _, tc := range []struct {
		name      string
		stdout    string
		stderr    string
		wantCode  string
		wantCoded bool
		wantFound bool
	}{
		{name: "coded on stdout", stdout: coded, wantCode: "E_PROXY_UNSUPPORTED", wantCoded: true, wantFound: true},
		{name: "coded on stderr", stderr: coded, wantCode: "E_PROXY_UNSUPPORTED", wantCoded: true, wantFound: true},
		{
			name:      "coded on stderr while stdout carries an uncoded object",
			stdout:    `{"error":"nope"}`,
			stderr:    coded,
			wantCode:  "E_PROXY_UNSUPPORTED",
			wantCoded: true,
			wantFound: true,
		},
		{
			name:      "framed by plain text",
			stderr:    "Warning: stale lock\n" + coded + "\ntrailing noise\n",
			wantCode:  "E_PROXY_UNSUPPORTED",
			wantCoded: true,
			wantFound: true,
		},
		{name: "JSON but no code", stdout: `{"error":"nope"}`, wantFound: true},
		{name: "no JSON at all", stderr: "Error: nope\n"},
		{name: "a brace that is not JSON", stderr: "Error: bad thing {oops}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, gotCoded, gotFound := findRefusalJSON(tc.stdout, tc.stderr)
			if gotCoded != tc.wantCoded || gotFound != tc.wantFound {
				t.Fatalf("findRefusalJSON() coded=%v found=%v, want coded=%v found=%v",
					gotCoded, gotFound, tc.wantCoded, tc.wantFound)
			}
			if got.Code != tc.wantCode {
				t.Errorf("code = %q, want %q", got.Code, tc.wantCode)
			}
		})
	}
}

// assertCell runs one probe and asserts the observed outcome class.
func assertCell(t *testing.T, w topologyWorkspace, bd string, p probe, want expectation) cellResult {
	t.Helper()

	// --json goes BEFORE the subcommand: a few nested front doors do not
	// inherit a persistent flag placed after their args. That alone is enough
	// for every row here — measured across all five topologies — so this
	// deliberately does NOT also set BEADS_JSON=1 the way the sibling
	// lifecycle suites do (bdProxiedRunBuffersWithEnv). Reaching the doors
	// through the flag is what keeps a door that stops honoring it visible as
	// a red row instead of papered over by the env var.
	args := append([]string{"--json"}, p.args...)
	stdout, stderr, code := w.run(t, bd, args...)
	combined := stdout + stderr

	fail := func(format string, a ...interface{}) {
		t.Fatalf("[%s] bd %s\n  want %s (reason=%s)%s\n  %s\n  exit=%d\n  stdout:\n%s\n  stderr:\n%s",
			w.name, strings.Join(p.args, " "), want.outcome, want.reason,
			knownBadSuffix(want), fmt.Sprintf(format, a...), code, stdout, stderr)
	}

	switch want.outcome {
	case outcomeRefusedTyped:
		if code == 0 {
			fail("expected a typed refusal, but the command succeeded")
		}
		got, coded, found := findRefusalJSON(stdout, stderr)
		switch {
		case coded:
			if got.Code != want.code {
				fail("refusal code = %q, want %q", got.Code, want.code)
			}
			if got.Mutates {
				fail("refusal reported mutates=true; refusals must never mutate")
			}
			switch {
			case want.reasonMissing:
				if want.knownBad == "" {
					t.Fatalf("[%s] probe %q sets reasonMissing but carries no knownBad; every bug this matrix records must name itself",
						w.name, p.name)
				}
				if got.Reason != "" {
					fail("refusal now carries reason %q; delete reasonMissing/knownBad so the reason is asserted", got.Reason)
				}
			case got.Reason != string(want.reason):
				fail("refusal reason = %q, want %q; production and this table must agree on why it refuses",
					got.Reason, want.reason)
			}
			if want.substr != "" && !strings.Contains(got.Error, want.substr) {
				fail("refusal message %q does not contain %q", got.Error, want.substr)
			}
		case want.allowTextFallback:
			// Enumerated exception: this front door renders the typed refusal
			// through the text path before config-backed JSON is applied. The
			// row opted in, so the substring is all there is to check.
			if want.substr != "" && !strings.Contains(combined, want.substr) {
				fail("no typed refusal JSON and output lacks %q", want.substr)
			}
		case found:
			fail("refusal JSON carried no %q field (want %q); a REFUSED_TYPED row "+
				"without allowTextFallback must emit a code a consumer can branch on",
				"code", want.code)
		default:
			fail("no refusal JSON on either stream (want code %q); a REFUSED_TYPED row "+
				"without allowTextFallback must emit JSON a consumer can branch on", want.code)
		}

	case outcomeRefusedUntyped:
		if code == 0 {
			fail("expected an untyped refusal, but the command succeeded")
		}
		// Both streams: the repo's error-JSON contract (docs/JSON_SCHEMA.md,
		// quoted at doctor.go:452) puts the coded payload on stderr, so a
		// stdout-only scan would let a row that GAINED a typed code keep
		// passing as untyped and skip the same-diff flip this file demands.
		if strings.Contains(combined, `"code"`) {
			fail("refusal carried a typed code; this row should be REFUSED_TYPED")
		}
		if want.substr != "" && !strings.Contains(combined, want.substr) {
			fail("output lacks %q", want.substr)
		}

	case outcomeHonored:
		if code != 0 {
			fail("expected success")
		}
		if strings.Contains(combined, "is not supported in proxied-server mode") {
			fail("exit 0 but the output carries a proxied refusal")
		}
		if want.substr != "" && !strings.Contains(combined, want.substr) {
			fail("output lacks %q", want.substr)
		}

	case outcomeWrongAnswer, outcomeDegraded:
		if want.knownBad == "" {
			t.Fatalf("[%s] probe %q is %s but carries no knownBad; every bug this matrix records must name itself",
				w.name, p.name, want.outcome)
		}
		if code != 0 {
			fail("expected exit 0 (that is what makes it a silent wrong answer)")
		}
		if want.substr != "" && !strings.Contains(combined, want.substr) {
			fail("output lacks the marker %q", want.substr)
		}

	case outcomeError:
		if code == 0 {
			fail("expected a non-zero exit from the command itself")
		}
		if strings.Contains(combined, "is not supported in proxied-server mode") {
			fail("this row expects the command's own error, but it was refused by topology policy")
		}
		if want.substr != "" && !strings.Contains(combined, want.substr) {
			fail("output lacks %q", want.substr)
		}

	default:
		t.Fatalf("unhandled outcome %q", want.outcome)
	}

	if want.stderrSubstr != "" {
		if !strings.Contains(stderr, want.stderrSubstr) {
			fail("stderr lacks %q", want.stderrSubstr)
		}
		if strings.Contains(stdout, want.stderrSubstr) {
			fail("stdout carries %q, which belongs on stderr", want.stderrSubstr)
		}
	}
	if want.stdoutOneJSON {
		dec := json.NewDecoder(strings.NewReader(stdout))
		var report map[string]interface{}
		if err := dec.Decode(&report); err != nil {
			fail("stdout is not a JSON object: %v", err)
		}
		if _, err := dec.Token(); err == nil {
			fail("stdout carries more than the one JSON report")
		}
	}
	if want.absent != "" && strings.Contains(combined, want.absent) {
		fail("output unexpectedly contains %q", want.absent)
	}

	return cellResult{
		topology: w.name, probe: p.name,
		outcome: want.outcome, reason: want.reason, knownBad: want.knownBad != "",
	}
}

// assertCRUDControl proves the workspace is genuinely functional. Without it
// a topology whose store was broken would report a tidy column of refusals
// and look like a successful characterization.
func assertCRUDControl(t *testing.T, w topologyWorkspace, bd string) {
	t.Helper()
	t.Run("control create+show", func(t *testing.T) {
		stdout, stderr, code := w.run(t, bd, "--json", "create", "matrix control probe", "-p", "2")
		if code != 0 {
			t.Fatalf("[%s] control create failed (exit %d)\nstdout:\n%s\nstderr:\n%s", w.name, code, stdout, stderr)
		}
		var created struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &created); err != nil || created.ID == "" {
			t.Fatalf("[%s] control create did not return an id: %v\nstdout:\n%s", w.name, err, stdout)
		}
		showOut, showErr, showCode := w.run(t, bd, "--json", "show", created.ID)
		if showCode != 0 {
			t.Fatalf("[%s] control show %s failed (exit %d)\nstdout:\n%s\nstderr:\n%s",
				w.name, created.ID, showCode, showOut, showErr)
		}
		if !strings.Contains(showOut, created.ID) {
			t.Fatalf("[%s] control show did not round-trip %s\nstdout:\n%s", w.name, created.ID, showOut)
		}
	})
}

// ---------------------------------------------------------------------------
// Side-effect invariants
// ---------------------------------------------------------------------------

// snapshotArtifacts reuses the existing history-matrix snapshot so both tests
// agree on what "durable artifacts" means.
func (w topologyWorkspace) snapshotArtifacts(t *testing.T) []byte {
	t.Helper()
	if w.class != classProxied {
		return nil
	}
	return snapshotHistoryArtifacts(t, proxiedProject{beadsDir: w.beadsDir, proxyRoot: w.proxyRoot})
}

// assertNoProviderSideEffects is the regression net the design calls for: a
// refusal must be decided before any workspace side effect, so the provider
// must never have been constructed and nothing durable may have changed.
func (w topologyWorkspace) assertNoProviderSideEffects(t *testing.T, p probe, before []byte) {
	t.Helper()
	if w.class != classProxied {
		return
	}
	if _, err := os.Stat(filepath.Join(w.proxyRoot, proxy.PIDFileName)); err == nil {
		t.Fatalf("[%s] %s: proxy started for a refused command; the refusal must precede provider construction",
			w.name, p.name)
	}
	if after := w.snapshotArtifacts(t); string(before) != string(after) {
		t.Fatalf("[%s] %s: durable artifacts changed during a refusal", w.name, p.name)
	}
}

// ---------------------------------------------------------------------------
// Reporting
// ---------------------------------------------------------------------------

// reportMatrix prints the matrix so a reader can tell the classes apart
// without reading the source. This is the completion signal every later slice
// checks itself against.
func reportMatrix(t *testing.T, topologies []topologySpec, results []cellResult, exercised map[string]bool, skipped map[string]string) {
	t.Helper()

	var b strings.Builder
	b.WriteString("\n=== front-door capability matrix (observed behavior, not desired) ===\n\n")

	byProbe := map[string]map[string]cellResult{}
	for _, r := range results {
		if byProbe[r.probe] == nil {
			byProbe[r.probe] = map[string]cellResult{}
		}
		byProbe[r.probe][r.topology] = r
	}

	var names []string
	for _, spec := range topologies {
		names = append(names, spec.name)
	}

	// Wide enough for the longest label, "REFUSED_TYPED/unimplemented !".
	const cellWidth = 29

	fmt.Fprintf(&b, "%-22s", "COMMAND")
	for _, n := range names {
		fmt.Fprintf(&b, " | %-*s", cellWidth, n)
	}
	b.WriteString("\n")
	b.WriteString(strings.Repeat("-", 22+len(names)*(cellWidth+3)) + "\n")

	for _, p := range capabilityProbes {
		fmt.Fprintf(&b, "%-22s", p.name)
		for _, n := range names {
			cell, ok := byProbe[p.name][n]
			if !ok {
				// "not probed" and "not exercised" are different claims: the
				// first is a decision recorded in the table, the second is a
				// topology this run could not build.
				label := "(not exercised)"
				if _, withheld := p.notProbedOn[n]; withheld {
					label = "(not probed)"
				}
				fmt.Fprintf(&b, " | %-*s", cellWidth, label)
				continue
			}
			label := string(cell.outcome)
			if cell.reason != reasonNA && cell.reason != "" {
				label += "/" + string(cell.reason)
			}
			if cell.knownBad {
				label += " !"
			}
			fmt.Fprintf(&b, " | %-*s", cellWidth, label)
		}
		b.WriteString("\n")
	}

	counts := map[matrixOutcome]int{}
	designRefusals, unimplementedRefusals, knownBads := 0, 0, 0
	for _, r := range results {
		counts[r.outcome]++
		if r.outcome == outcomeRefusedTyped || r.outcome == outcomeRefusedUntyped {
			switch r.reason {
			case reasonDesign:
				designRefusals++
			case reasonUnimplemented:
				unimplementedRefusals++
			}
		}
		if r.knownBad {
			knownBads++
		}
	}

	fmt.Fprintf(&b, "\ncells: %d over %d commands x %d exercised topologies\n",
		len(results), len(capabilityProbes), len(exercised))
	var outcomes []string
	for o, c := range counts {
		outcomes = append(outcomes, fmt.Sprintf("%s=%d", o, c))
	}
	sort.Strings(outcomes)
	fmt.Fprintf(&b, "outcomes: %s\n", strings.Join(outcomes, "  "))
	fmt.Fprintf(&b, "refusals: %d refused-by-design, %d not-yet-implemented\n", designRefusals, unimplementedRefusals)
	fmt.Fprintf(&b, "tracked defects (knownBad, marked !): %d cells\n", knownBads)

	b.WriteString("\ntopologies exercised:\n")
	for _, spec := range topologies {
		if exercised[spec.name] {
			fmt.Fprintf(&b, "  [exercised]     %s\n", spec.name)
		} else {
			fmt.Fprintf(&b, "  [NOT EXERCISED] %s — %s\n", spec.name, skipped[spec.name])
		}
	}
	b.WriteString("\ndeliberately not probed:\n")
	var notProbed []string
	for k := range deliberatelyNotProbed {
		notProbed = append(notProbed, k)
	}
	sort.Strings(notProbed)
	for _, k := range notProbed {
		fmt.Fprintf(&b, "  %s — %s\n", k, deliberatelyNotProbed[k])
	}
	// The per-cell half of the same statement, so a "(not probed)" cell in the
	// table above always has its reason printed underneath it.
	for _, p := range capabilityProbes {
		var withheld []string
		for topology := range p.notProbedOn {
			withheld = append(withheld, topology)
		}
		sort.Strings(withheld)
		for _, topology := range withheld {
			fmt.Fprintf(&b, "  %s on %s — %s\n", p.name, topology, p.notProbedOn[topology])
		}
	}

	t.Log(b.String())

	// A run that built no topology at all proves nothing, and `go test` would
	// otherwise print "ok". The embedded topology needs no server, no docker
	// and no dolt binary, so an empty run means something is broken rather
	// than gated — unless the operator narrowed the run themselves.
	if len(exercised) == 0 && !subtestFilterActive() {
		t.Fatal("no topology could be built; this run proves nothing. See the report above.")
	}
}

// subtestFilterActive reports whether -run narrows below the top-level test,
// in which case topologies are absent by operator request rather than by
// breakage.
func subtestFilterActive() bool {
	f := flag.Lookup("test.run")
	return f != nil && strings.Contains(f.Value.String(), "/")
}

func knownBadSuffix(want expectation) string {
	if want.knownBad == "" {
		return ""
	}
	return "\n  knownBad: " + want.knownBad
}
