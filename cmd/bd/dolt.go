package main

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/debug"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/doltversion"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/dberrors"
	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
	"github.com/steveyegge/beads/internal/storage/doltutil"
	"github.com/steveyegge/beads/internal/storage/versioncontrolops"
	"github.com/steveyegge/beads/internal/ui"
	"golang.org/x/term"
)

var doltCmd = &cobra.Command{
	Use:     "dolt",
	GroupID: "setup",
	Short:   "Configure Dolt database settings",
	Long: `Configure and manage Dolt database settings and server lifecycle.

Beads runs Dolt embedded (in-process) by default: there is no sql-server and
nothing is auto-started. A database only uses a dolt sql-server when it is
configured for one: shared-server mode, an explicit server mode, or a
non-localhost dolt_server_host. The server-only commands below fail with
"not supported in embedded mode (no Dolt server)" on an embedded database.

Server lifecycle (server mode only):
  bd dolt start        Start the Dolt server for this project
  bd dolt stop         Stop the Dolt server for this project

Diagnostics (both modes):
  bd dolt status       Show Dolt engine status (embedded: in-process, data dir)
  bd dolt show         Show current Dolt configuration with connection test

Configuration (server mode only):
  bd dolt set <k> <v>  Set a configuration value
  bd dolt test         Test server connection

Version control:
  bd dolt commit       Commit pending changes
  bd dolt push         Push commits to Dolt remote
  bd dolt pull         Pull commits from Dolt remote

Remote management:
  bd dolt remote add <name> <url>   Add a Dolt remote
  bd dolt remote list                List configured remotes
  bd dolt remote remove <name>       Remove a Dolt remote

Configuration keys for 'bd dolt set':
  database  Database name (default: issue prefix or "beads")
  host      Server host (default: 127.0.0.1)
  port      Server port (auto-detected; override with bd dolt set port <N>)
  user      MySQL user (default: root)
  data-dir  Custom dolt data directory (absolute path; default: .beads/dolt)

Remote server authentication (password + TLS) is NOT stored via 'bd dolt set'
(keeps secrets out of metadata.json). Configure them with:

  BEADS_DOLT_PASSWORD       Server password (highest priority)
  BEADS_DOLT_SERVER_TLS     Enable TLS (set to "1" or "true")
  BEADS_DOLT_SERVER_USER    MySQL user override (else use 'bd dolt set user')
  BEADS_CREDENTIALS_FILE    Optional path to credentials file

  Default credentials file: ~/.config/beads/credentials (Linux/macOS)
                            %APPDATA%\beads\credentials (Windows)
  Format (INI, section = host:port of the resolved connection):
    [127.0.0.1:3307]
    password = secret

  Password resolution: BEADS_DOLT_PASSWORD → credentials [host:port] → empty.
  Full reference: docs/architecture/dolt.md (Environment Variables / Credentials).

Flags for 'bd dolt set':
  --update-config  Also write to config.yaml for team-wide defaults

Examples:
  bd dolt set database myproject
  bd dolt set host 192.168.1.100 --update-config
  bd dolt set data-dir /home/user/.beads-dolt/myproject
  export BEADS_DOLT_PASSWORD=... BEADS_DOLT_SERVER_TLS=1
  bd dolt test`,
}

var doltShowCmd = &cobra.Command{
	Use:           "show",
	SilenceUsage:  true,
	SilenceErrors: true,
	Short:         "Show current Dolt configuration with connection status",
	RunE: func(cmd *cobra.Command, args []string) error {
		return showDoltConfig(true)
	},
}

var doltSetCmd = &cobra.Command{
	Use:           "set <key> <value>",
	SilenceUsage:  true,
	SilenceErrors: true,
	Short:         "Set a Dolt configuration value",
	Long: `Set a Dolt configuration value in metadata.json.

Keys:
  database  Database name (default: issue prefix or "beads")
  host      Server host (default: 127.0.0.1)
  port      Server port (auto-detected; override with bd dolt set port <N>)
  user      MySQL user (default: root)
  data-dir  Custom dolt data directory (absolute path; default: .beads/dolt)

There is no 'password' or 'tls' key here on purpose — secrets and TLS must
not land in metadata.json. Use environment variables or the credentials file:

  BEADS_DOLT_PASSWORD     Server password (highest priority)
  BEADS_DOLT_SERVER_TLS   Enable TLS ("1" or "true")
  BEADS_CREDENTIALS_FILE  Optional override path for credentials

  Default credentials file: ~/.config/beads/credentials
  Format:
    [host:port]
    password = secret

  See: bd dolt --help and docs/architecture/dolt.md

Use --update-config to also write to config.yaml for team-wide defaults.

Examples:
  bd dolt set database myproject
  bd dolt set host 192.168.1.100
  bd dolt set port 3307 --update-config
  bd dolt set data-dir /home/user/.beads-dolt/myproject
  export BEADS_DOLT_PASSWORD=... BEADS_DOLT_SERVER_TLS=1`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		beadsDir := selectedDoltBeadsDir()
		if beadsDir == "" {
			return HandleErrorWithHint(activeWorkspaceNotFoundError(), diagHint())
		}
		if _, err := loadDoltBackendConfig(beadsDir); err != nil {
			return HandleError("%v", err)
		}
		if !usesSQLServer() {
			return HandleError("'bd dolt set' is not supported in embedded mode (no Dolt server)")
		}
		key := args[0]
		value := args[1]
		updateConfig, _ := cmd.Flags().GetBool("update-config")
		return setDoltConfig(key, value, updateConfig)
	},
}

var doltTestCmd = &cobra.Command{
	Use:           "test",
	SilenceUsage:  true,
	SilenceErrors: true,
	Short:         "Test connection to Dolt server",
	Long: `Test the connection to the configured Dolt server.

This verifies that:
  1. The server is reachable at the configured host:port
  2. The connection can be established

Use this before switching to server mode to ensure the server is running.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		beadsDir := selectedDoltBeadsDir()
		if beadsDir == "" {
			return HandleErrorWithHint(activeWorkspaceNotFoundError(), diagHint())
		}
		if _, err := loadDoltBackendConfig(beadsDir); err != nil {
			return HandleError("%v", err)
		}
		if !usesSQLServer() {
			return HandleError("'bd dolt test' is not supported in embedded mode (no Dolt server)")
		}
		return testDoltConnection()
	},
}

// isRemoteNotFoundErr checks whether the error is a Dolt "remote not found"
// error. This typically happens when the remote was added via `dolt remote add`
// (filesystem config) but not via `bd dolt remote add` (which also registers it
// in the SQL server's dolt_remotes table).
//
// The fetch+merge pull route (bd-e2q8zs) also surfaces dolt's
// ErrUnknownRemote — "unknown remote; '<name>' does not appear to be a dolt
// database. ..." — because DOLT_FETCH/DOLT_MERGE reject an unconfigured remote
// in that wording, and `dolt fetch <remote> <branch>` likewise fails there.
// Without accepting it, the "Remote <name> is not configured" hint never
// fired and the benign no-remote case looked like an opaque sync failure.
func isRemoteNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return (strings.Contains(msg, "remote") && strings.Contains(msg, "not found")) ||
		strings.Contains(msg, "unknown remote")
}

// remoteLister is the narrow store surface needed to confirm the structured
// no-remote-configured state.
type remoteLister interface {
	ListRemotes(ctx context.Context) ([]storage.RemoteInfo, error)
}

// persistedRemoteProber is implemented by stores that can check on-disk
// remote persistence (.dolt/repo_state.json) independently of the SQL
// server's dolt_remotes table (server-mode DoltStore).
type persistedRemoteProber interface {
	HasPersistedRemote() bool
}

// isConfirmedNoRemote reports whether a push/pull failure is the benign
// "no remote configured" case that may exit 0. isNoRemoteConfiguredErr (the
// sync classifier, itself a superset of isRemoteNotFoundErr) is only a loose
// string match that also fires on
// deleted/renamed remote-side repos, missing remote branches, and typoed
// remote names — real sync failures that must keep a non-zero exit so agents
// and CI notice (bd-6dnrw.7). Only an actually-empty dolt_remotes table makes
// the skip safe; if the remotes can't be listed, treat the failure as real.
// An empty table alone is still not proof in server mode: a freshly
// auto-started sql-server can report empty dolt_remotes at cold start even
// though remotes are persisted on disk (GH#2118) — the same reason the
// remote-migrate gate reads repo_state.json directly — so the on-disk probe
// must agree before the skip fires (bd-578h9.10). Using the wider classifier
// (bd-e2q8zs) keeps the `bd dolt pull` exit-0 gate in step with the
// fetch+merge route's error wordings, including the bare `no remote` error
// DOLT_FETCH produces for a default remote that was never configured.
// Embedded mode's pull has always fetched first and failed with that bare
// error, so an embedded `bd dolt pull` with no remote now exits 0 as well,
// where it used to exit 1.
func isConfirmedNoRemote(ctx context.Context, st remoteLister, err error) bool {
	if !isNoRemoteConfiguredErr(err) {
		return false
	}
	return hasNoRemoteConfigured(ctx, st)
}

// hasNoRemoteConfigured is the structural half of isConfirmedNoRemote: the
// positive proof that this rig really has no remote, independent of how the
// failure worded itself. It is what actually makes an exit-0 skip safe, so a
// caller with a different (broader) error classification — `bd sync`, which
// runs on a timer and must not fail every tick on a solo rig — can reuse the
// proof without loosening it.
func hasNoRemoteConfigured(ctx context.Context, st remoteLister) bool {
	configured, listErr := hasConfiguredRemote(ctx, st)
	return listErr == nil && !configured
}

// hasConfiguredRemote decides, from evidence, whether a rig has a Dolt remote
// at all. It is the one decider for the push/sync no-remote question: both
// hasNoRemoteConfigured (the `bd sync` / `bd dolt push|pull` exit-0 gate) and
// adoptGitOriginRemoteForPush go through it. The MUTATING siblings —
// `bd config apply`, ensureDoltRemote, and the git-protocol CLI push route —
// consult the same persisted evidence via PersistedRemoteInfos (wy-6k7f7);
// the read-only doctor/drift diagnostics still judge from len(ListRemotes)
// alone and can report a false "no origin remote" during the cold-start
// window. Do not assume a new remote-related decision is covered by this
// function: route it here.
//
// Two sources of evidence, because dolt_remotes alone is not enough: a
// server-mode rig whose sql-server has just cold-started can report an EMPTY
// dolt_remotes while the remote IS persisted on disk in .dolt/repo_state.json
// (GH#2118), so the on-disk probe gets a veto. The probe has to be reached
// through the storage decorator chain, since HasPersistedRemote is not part of
// storage.DoltStorage and the store bd holds is all but always decorated —
// that is wy-xtv17.
//
// A failed listing is neither evidence: it returns the error, and callers must
// not read it as "no remote". Having two sibling functions decide this from
// different evidence is what left `bd dolt push` still trusting an empty
// dolt_remotes after wy-xtv17 hardened the no-remote gate (wy-82hc5), so the
// rule lives here once.
//
// Nor is a remote recorded only in a Dolt database bd cannot prove the server
// serves (leftoverRemotesFor), such as the clone `bd init --server --remote`
// leaves for a gateway, or a copy at 127.0.0.1 that no live server on the
// dialed port holds. bd cannot count it as the server's, so the rig is not
// configured: push and pull run on the server, which lacks it. But it is the
// remote the operator set up, so the rig is not remote-less either: exiting 0
// would report a sync that never reached that remote, and adopting the git
// origin would publish somewhere the operator never chose. That answer is a
// remoteOnlyInLeftoverDatabaseError, which names the remote and the command
// that adds it on the server.
func hasConfiguredRemote(ctx context.Context, st remoteLister) (bool, error) {
	remotes, listErr := st.ListRemotes(ctx)
	if listErr != nil {
		return false, listErr
	}
	if len(remotes) > 0 {
		return true, nil
	}
	if prober, ok := persistedRemoteProberFor(st); ok && prober.HasPersistedRemote() {
		return true, nil
	}
	if dir, leftover := leftoverRemotesFor(st); len(leftover) > 0 {
		return false, &remoteOnlyInLeftoverDatabaseError{dir: dir, remotes: leftover}
	}
	return false, nil
}

// persistedRemoteProberFor finds the on-disk remote probe behind any chain of
// storage decorators.
//
// HasPersistedRemote is not part of storage.DoltStorage — only the concrete
// *dolt.DoltStore implements it — while the store bd actually holds is the
// composed chain caller → HookFiringStore → InstrumentedStorage → DoltStore
// (wireStorageDecorators). The hook layer is present on essentially every rig:
// main.go builds a hook runner whenever there is a dbPath, whether or not any
// hook scripts exist, so only no-hooks:true / BD_NO_HOOKS=1 leaves it off.
// Asserting straight on the passed store therefore all but always failed,
// silently skipping the GH#2118 cold-start probe and letting `bd sync` /
// `bd dolt push|pull` report "no remote configured" and exit 0 forever on a rig
// whose remote is persisted in .dolt/repo_state.json (wy-xtv17).
//
// It peels via storage.Unwrapper, the same contract storage.UnwrapStore uses,
// rather than calling UnwrapStore itself: this helper takes the narrow
// remoteLister, not a storage.DoltStorage. A store that implements the probe
// directly is honored before any peeling, so test doubles and any future
// decorator that forwards HasPersistedRemote keep working.
func persistedRemoteProberFor(st remoteLister) (persistedRemoteProber, bool) {
	for {
		if prober, ok := st.(persistedRemoteProber); ok {
			return prober, true
		}
		u, ok := st.(storage.Unwrapper)
		if !ok {
			return nil, false
		}
		inner := u.Unwrap()
		if inner == nil {
			return nil, false
		}
		st = inner
	}
}

// persistedRemoteInfoLister is the recovery-grade sibling of
// persistedRemoteProber: stores that can enumerate the on-disk remotes
// (name AND url) rather than only report their existence (server-mode
// DoltStore). Callers use it in the GH#2118 cold-start window to act on the
// invisible remote's actual URL instead of merely refusing (wy-6k7f7).
type persistedRemoteInfoLister interface {
	PersistedRemoteInfos() []storage.RemoteInfo
}

// persistedRemoteInfosFor finds the on-disk remote enumeration behind any
// chain of storage decorators, peeling exactly like persistedRemoteProberFor
// (a direct implementer is honored before any peeling, so test doubles work).
// Returns nil when no store in the chain can enumerate persisted remotes —
// embedded rigs, where GH#2118 cannot occur.
func persistedRemoteInfosFor(st any) []storage.RemoteInfo {
	for {
		if lister, ok := st.(persistedRemoteInfoLister); ok {
			return lister.PersistedRemoteInfos()
		}
		u, ok := st.(storage.Unwrapper)
		if !ok {
			return nil
		}
		inner := u.Unwrap()
		if inner == nil {
			return nil
		}
		st = inner
	}
}

// leftoverRemoteLister is implemented by stores that can list the remotes
// recorded in a Dolt database bd cannot prove their server serves, with the
// directory that records them (server-mode DoltStore): a copy in the
// workspace's Dolt root, whose remotes persistedRemoteInfoLister leaves out.
type leftoverRemoteLister interface {
	LeftoverRemotes() (string, []storage.RemoteInfo)
}

// leftoverRemotesFor finds that listing behind any chain of storage
// decorators, peeling exactly like persistedRemoteProberFor. Returns nothing
// when no store in the chain can list them, as for embedded rigs.
func leftoverRemotesFor(st any) (string, []storage.RemoteInfo) {
	for {
		if lister, ok := st.(leftoverRemoteLister); ok {
			return lister.LeftoverRemotes()
		}
		u, ok := st.(storage.Unwrapper)
		if !ok {
			return "", nil
		}
		inner := u.Unwrap()
		if inner == nil {
			return "", nil
		}
		st = inner
	}
}

// remoteOnlyInLeftoverDatabaseError is hasConfiguredRemote's answer for a
// server that lists no remote while a Dolt database in dir, which bd cannot
// prove the server serves, records remotes. The server may still serve it (a
// server the user runs over .beads/dolt on a socket, ::1 or TLS), so the
// error does not say it is not the server's data. bd pushes and pulls on the
// server, so each has to be added there; the error names the command that
// does it.
type remoteOnlyInLeftoverDatabaseError struct {
	dir     string
	remotes []storage.RemoteInfo
}

func (e *remoteOnlyInLeftoverDatabaseError) Error() string {
	named := make([]string, len(e.remotes))
	for i, r := range e.remotes {
		named[i] = remedy.PrintedValue(r.Name) + " (" + remedy.PrintedValue(r.URL) + ")"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "the Dolt server lists no remote, but the Dolt database in %s records %s, and bd cannot confirm that the server serves that directory.\n",
		remedy.PrintedValue(e.dir), strings.Join(named, ", "))
	b.WriteString("Push and pull run on the server, so add the remote there:\n")
	for _, r := range e.remotes {
		b.WriteString("\n  " + serverRemoteAddCommand(runtime.GOOS, r))
	}
	return b.String()
}

// serverRemoteAddCommand is the command that adds r on the workspace's
// server, for a user to paste into a shell on goos: bd dolt remote add, or,
// for a remote that keeps its Dolt data on a git ref of its own, which that
// command cannot name, its CALL DOLT_REMOTE statement through bd sql.
func serverRemoteAddCommand(goos string, r storage.RemoteInfo) string {
	if r.Ref == "" {
		name, nameNote := remedy.CommandArg(goos, r.Name, "<name>")
		url, urlNote := remedy.CommandArg(goos, r.URL, "<url>")
		return "bd dolt remote add " + name + " " + url + nameNote + urlNote
	}
	stmt := fmt.Sprintf("CALL DOLT_REMOTE(%s, %s, %s, %s, %s)",
		doltutil.SQLDoubleQuoted("add"), doltutil.SQLDoubleQuoted("--ref"),
		doltutil.SQLDoubleQuoted(r.Ref), doltutil.SQLDoubleQuoted(r.Name), doltutil.SQLDoubleQuoted(r.URL))
	arg, note := remedy.CommandArg(goos, stmt, "<statement>")
	return "bd sql " + arg + note
}

// isDivergedHistoryErr checks whether the error indicates that local and remote
// Dolt histories have diverged. This happens when independent pushes create
// separate commit histories with no common merge base (e.g., two agents
// bootstrapping from scratch and pushing to the same remote, or a local
// database being re-initialized while the remote retains the old history).
func isDivergedHistoryErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no common ancestor") ||
		strings.Contains(msg, "can't find common ancestor") ||
		strings.Contains(msg, "cannot find common ancestor")
}

// isAncestorPKMismatchErr reports Dolt's hard refusal to merge a table whose
// primary key set differs across the merging histories or in their common
// ancestor. The classification lives in dberrors so the cross-upgrade merge
// test (internal/storage/dolt) can pin it against a real Dolt refusal; see
// dberrors.IsAncestorPKMismatch for the full background (#4259).
func isAncestorPKMismatchErr(err error) bool {
	return dberrors.IsAncestorPKMismatch(err)
}

// ancestorPKMismatchTable extracts the table name from a Dolt
// different-primary-keys merge refusal, or "" if it cannot be determined.
func ancestorPKMismatchTable(err error) string {
	return dberrors.AncestorPKMismatchTable(err)
}

// printAncestorPKMismatchGuidance prints recovery guidance when a Dolt merge
// is refused because a table's primary key set differs across the merging
// histories or in their common ancestor. Unlike row conflicts, this cannot be
// auto-resolved and does not converge on retry; the clones must be
// re-converged through one canonical clone.
func printAncestorPKMismatchGuidance(err error) {
	w := os.Stderr
	table := ancestorPKMismatchTable(err)
	fmt.Fprintln(w, "")
	if table != "" {
		fmt.Fprintf(w, "Dolt refused to merge: table %q has different primary keys across\n", table)
	} else {
		fmt.Fprintln(w, "Dolt refused to merge: a table has different primary keys across")
	}
	fmt.Fprintln(w, "the local and remote histories (or in their common ancestor).")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "This is a schema fork: two clones reshaped the table's primary key")
	fmt.Fprintln(w, "independently, usually by upgrading bd (and so running schema migrations)")
	fmt.Fprintln(w, "separately on each clone while un-synced changes existed on both sides.")
	fmt.Fprintln(w, "Retrying will not help — these histories can no longer be merged.")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Recovery (bootstrap from one canonical clone):")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "  1. Pick ONE clone as canonical (usually the most complete/up-to-date),")
	fmt.Fprintln(w, "     upgrade bd there, and make the remote authoritative:")
	fmt.Fprintln(w, "       bd dolt push --force")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "  2. On EVERY other clone, save local-only work, re-clone, re-apply:")
	fmt.Fprintln(w, "       bd export --all -o /tmp/beads-local.jsonl")
	fmt.Fprintln(w, "       rm -rf .beads/dolt")
	fmt.Fprintln(w, "       bd bootstrap")
	fmt.Fprintln(w, "       bd import /tmp/beads-local.jsonl")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Full playbook (and how to prevent this during upgrades):")
	fmt.Fprintln(w, "  https://github.com/gastownhall/beads/blob/main/docs/recovery/init-safety.md#pk-fork-refused")
}

// isRemoteDanglingReferenceErr reports Dolt's refusal to update a remote that
// denies having a chunk the push points to ("Found dangling references");
// see dberrors.IsRemoteDanglingReference for where Dolt raises it (GH#3358).
func isRemoteDanglingReferenceErr(err error) bool {
	return dberrors.IsRemoteDanglingReference(err)
}

// printRemoteDanglingReferenceGuidance prints recovery guidance when a push
// to remote ("" for the default remote) is refused because the remote reports
// a chunk the push points to as missing. Dolt checks this before it moves the
// remote branch, so the attempt did not move it and nothing locally is at
// risk. bd dolt push, bd sync and dolt auto-push all print it. Its rule for
// when to reseed the remote is the playbook's: only after the same hash fails
// twice and matches neither HEAD value. bd reads those two values through st
// itself, because bd sql, the way to read them by hand, does not run in
// embedded mode.
func printRemoteDanglingReferenceGuidance(ctx context.Context, st storage.DoltStorage, remote string) {
	w := os.Stderr
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Dolt refused to update the remote: the remote reported that a chunk this")
	fmt.Fprintln(w, "push points to is missing (\"Found dangling references\").")
	fmt.Fprintln(w, "Dolt checks this before it moves the remote branch, so this attempt")
	fmt.Fprintln(w, "did not move the remote branch. The check is about the remote; it is")
	fmt.Fprintln(w, "not a sign that your local database is damaged.")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "What to do:")
	fmt.Fprintln(w, "")
	printDanglingHeadStep(ctx, w, st)
	fmt.Fprintln(w, "     A hash that equals either value is a transient race: the remote")
	fmt.Fprintln(w, "     had not yet registered a chunk this push uploaded, often because")
	fmt.Fprintln(w, "     another push to the same remote was running.")
	fmt.Fprintln(w, "     Re-run the push in every case.")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "  2. Seed a fresh remote only when the push fails again with the same")
	fmt.Fprintln(w, "     hash and that hash equals neither value: the remote is then")
	fmt.Fprintln(w, "     missing a chunk it already had. Create an empty database at your")
	printDanglingSeedStep(w, remote)
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "  3. If it keeps failing, report it to Dolt with the hash, the remote")
	fmt.Fprintln(w, "     type, and the output of 'bd version' (and of 'dolt version' in")
	fmt.Fprintln(w, "     server mode):")
	fmt.Fprintln(w, "       https://github.com/dolthub/dolt/issues")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Full playbook:")
	fmt.Fprintln(w, "  https://github.com/gastownhall/beads/blob/main/docs/recovery/sync-failures.md#push-fails-with-found-dangling-references")
}

// printDanglingHeadStep prints step 1 of the dangling-reference guidance:
// this clone's HEAD commit and root hashes, read through st right after the
// failure. When bd cannot read them it says why, and in server mode prints
// the bd sql query that reads them.
func printDanglingHeadStep(ctx context.Context, w io.Writer, st storage.DoltStorage) {
	commit, root, err := readHeadHashes(ctx, st)
	if err == nil {
		fmt.Fprintln(w, "  1. Compare the hash in the error with this clone's HEAD:")
		fmt.Fprintf(w, "       HEAD commit: %s\n", commit)
		fmt.Fprintf(w, "       HEAD root:   %s\n", root)
		return
	}
	fmt.Fprintln(w, "  1. Compare the hash in the error with this clone's HEAD commit and")
	fmt.Fprintf(w, "     root hashes. bd could not read them: %v\n", remedy.PrintedError(err))
	if usesSQLServer() {
		fmt.Fprintln(w, "     Read them with:")
		fmt.Fprintln(w, "       bd sql \"SELECT dolt_hashof('HEAD'), dolt_hashof_db('HEAD')\"")
	}
}

// readHeadHashes reads this clone's HEAD commit and root hashes through st.
func readHeadHashes(ctx context.Context, st storage.DoltStorage) (commit, root string, err error) {
	hasher, ok := storage.UnwrapStore(st).(storage.HeadHasher)
	if !ok {
		return "", "", errors.New("this store does not report them")
	}
	return hasher.GetHeadHashes(ctx)
}

// printDanglingSeedStep finishes step 2 of the dangling-reference guidance
// with the commands that seed a fresh database for the remote the push named,
// so they re-point the remote that failed: origin for the default remote,
// otherwise that remote. In server mode bd sends Hosted Dolt credentials only
// to origin (DoltStore.credentialsForRemote); the playbook covers seeding a
// Hosted Dolt database for another remote.
func printDanglingSeedStep(w io.Writer, remote string) {
	if remote == "" || remote == "origin" {
		fmt.Fprintln(w, "     provider, point origin at it, and push:")
		fmt.Fprintln(w, "       bd dolt remote remove origin")
		fmt.Fprintln(w, "       bd dolt remote add origin <url>")
		fmt.Fprintln(w, "       bd dolt push")
		fmt.Fprintln(w, "     The playbook covers moving the other clones.")
		return
	}
	name, note := remedy.CommandArg(runtime.GOOS, remote, "<remote>")
	fmt.Fprintln(w, "     provider, point this remote at it, and push:")
	fmt.Fprintf(w, "       bd dolt remote remove %s\n", name)
	fmt.Fprintf(w, "       bd dolt remote add %s <url>\n", name)
	fmt.Fprintf(w, "       bd dolt push --remote %s%s\n", name, note)
	fmt.Fprintln(w, "     In server mode bd sends Hosted Dolt credentials only to origin;")
	fmt.Fprintln(w, "     the playbook covers that case and moving the other clones.")
}

// printNoRemoteGuidance prints an informational message (to stdout) when
// push or pull is attempted but no Dolt remote is configured. Exits 0 because
// the absence of a remote is a valid configuration — not an error.
func printNoRemoteGuidance() {
	fmt.Println("No remote is configured — skipping.")
	fmt.Println("")
	fmt.Println("For solo use, pushing is optional — your issues are stored locally")
	fmt.Println("in .beads/ and versioned by Dolt automatically.")
	fmt.Println("")
	fmt.Println("To set up remote sync (for backup or team sharing):")
	fmt.Println("  bd dolt remote add origin <url>")
	fmt.Println("  bd dolt push")
	fmt.Println("")
	fmt.Println("Supported remote URLs:")
	fmt.Println("  • GitHub (via git):   git+ssh://git@github.com/org/repo.git")
	fmt.Println("  • DoltHub:            https://doltremoteapi.dolthub.com/org/repo")
	fmt.Println("  • Azure Blob Storage: az://account.blob.core.windows.net/container/path")
}

// adoptGitOriginRemoteForPush gives a rig with no Dolt remote the one its git
// origin implies, so `bd dolt push` works out of the box.
//
// It asks hasConfiguredRemote rather than reading len(ListRemotes) itself: an
// empty dolt_remotes is not proof of a remote-less rig during the GH#2118
// cold-start window, and adopting there re-derives the remote from git.
// Usually that is the same URL and the AddRemote is a harmless re-add, but
// when the persisted remote and the git origin disagree — a Dolt remote
// deliberately pointed elsewhere, or a renamed/redirected origin — the rig
// starts pushing somewhere else on the strength of a stale listing (wy-82hc5).
//
// Adoption requires consent (#5068). The policy is decided by
// decideRemoteAdoption in dolt_remote_adopt.go and applied here, after the URL
// is known and before anything is written: nothing below this point is
// reachable without either --yes or an interactive confirmation.
func adoptGitOriginRemoteForPush(ctx context.Context, st storage.DoltStorage, policy adoptPolicy, optIn adoptOptIn) (bool, error) {
	configured, err := hasConfiguredRemote(ctx, st)
	if err != nil || configured {
		return false, err
	}
	// Deriving the URL comes first and is read-only (`git remote get-url`).
	// Workspace resolution is deliberately NOT done yet: selectedDoltBeadsDir
	// calls prepareSelectedNoDBContext, which mutates process and on-disk
	// workspace state, and nothing may mutate before consent is established.
	originURL, err := gitOriginGetURLForActiveRepo(ctx)
	if err != nil || originURL == "" {
		return false, nil
	}
	// The origin is spelled the way bd init and bd bootstrap spell it, so the
	// one shape dolt does not read as a git repository (a local path without
	// .git) carries the key's ref here too.
	remoteURL := gitOriginDoltURL(originURL, resolveSyncRemoteRef())

	if proceed, err := applyAdoptionConsent(remoteURL, policy, optIn); err != nil || !proceed {
		return false, err
	}

	beadsDir := selectedDoltBeadsDir()
	if beadsDir == "" {
		return false, fmt.Errorf("no active beads workspace")
	}

	// The adopted origin goes on the configured git data ref, the same one
	// bd init and bd bootstrap use, so a CI push cannot land on
	// refs/dolt/data while the committed key names another ref.
	ref, applies := refForAdoptedRemote(remoteURL, resolveSyncRemoteRefIn(beadsDir))
	if canceled, err := guardGitDataRefTarget(remoteURL, ref, policy.AssumeYes, confirmGitDataRefTarget); err != nil {
		return false, err
	} else if canceled {
		return false, nil
	}
	if err := st.AddRemoteWithRef(ctx, "origin", remoteURL, ref); err != nil {
		return false, err
	}
	switch {
	case ref != "":
		fmt.Fprintf(os.Stderr, "Dolt remote origin uses the git data ref %s (%s).\n", ref, syncRemoteRefKey)
	case !applies:
		fmt.Fprintf(os.Stderr, "Warning: %s is set but %s is not a git-backed remote; origin is on the default ref.\n", syncRemoteRefKey, redactRemoteURL(remoteURL))
	}

	if err := config.SetYamlConfigInDir(beadsDir, "sync.remote", remoteURL); err != nil {
		return false, fmt.Errorf("failed to persist sync.remote to config.yaml: %w", err)
	}
	fmt.Fprintln(os.Stderr, "Committing .beads/config.yaml (sync.remote) under your git identity.")
	commitBeadsConfigForActiveRepo(ctx, "bd: update sync.remote")
	return true, nil
}

// printDivergedHistoryGuidance prints recovery guidance when push/pull fails
// due to diverged local and remote histories.
func printDivergedHistoryGuidance(operation string) {
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "Local and remote Dolt histories have diverged.")
	fmt.Fprintln(os.Stderr, "This means the local database and the remote have independent commit")
	fmt.Fprintln(os.Stderr, "histories with no common merge base.")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "Recovery options:")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "  1. Keep remote, discard local (recommended if remote is authoritative):")
	fmt.Fprintln(os.Stderr, "       bd bootstrap              # re-clone from remote")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "  2. Keep local, overwrite remote (if local is authoritative):")
	fmt.Fprintln(os.Stderr, "       bd dolt push --force       # force-push local history to remote")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "  3. Manual recovery (re-initialize local database):")
	fmt.Fprintln(os.Stderr, "       rm -rf .beads/dolt         # delete local Dolt database")
	fmt.Fprintln(os.Stderr, "       bd bootstrap              # re-clone from remote")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "Tip: This usually happens when multiple agents independently initialize")
	fmt.Fprintln(os.Stderr, "databases and push to the same remote. Use 'bd bootstrap' to clone an")
	fmt.Fprintln(os.Stderr, "existing remote instead of 'bd init' to avoid divergent histories.")
}

// remoteFromArgs resolves the remote `bd dolt push|pull` targets: the
// optional positional name, else --remote. "" means the default remote.
// Cobra's default ArbitraryArgs used to accept `bd dolt push 1st` and RunE
// dropped the name, so the push went to the default remote (GH#3720).
func remoteFromArgs(cmd *cobra.Command, args []string) (string, error) {
	flagRemote, _ := cmd.Flags().GetString("remote")
	if len(args) == 0 {
		return flagRemote, nil
	}
	remote := args[0]
	// An empty name (`bd dolt push "$R"` with R unset) must not fall back to
	// the default remote: that is the same silent misdirection.
	if strings.TrimSpace(remote) == "" {
		return "", HandleError("remote name is empty: name a remote (see 'bd dolt remote list') or omit the argument to use the default")
	}
	// Letting either spelling win would silently discard a selector the
	// user typed, the bug class this resolves.
	if flagRemote != "" && flagRemote != remote {
		return "", HandleError("remote named twice: %q as an argument and %q with --remote; name it once", remote, flagRemote)
	}
	return remote, nil
}

// validateRemoteArg runs remoteFromArgs as cobra's Args validation, which
// executes before PersistentPreRunE opens the store, so a bad remote argument
// fails before any server start or migration (as validateCreateArgs does).
func validateRemoteArg(cmd *cobra.Command, args []string) error {
	_, err := remoteFromArgs(cmd, args)
	return err
}

var doltPushCmd = &cobra.Command{
	Use:           "push [remote]",
	Args:          cobra.MatchAll(cobra.MaximumNArgs(1), validateRemoteArg),
	SilenceUsage:  true,
	SilenceErrors: true,
	Short:         "Push commits to Dolt remote",
	Long: `Push local Dolt commits to the configured remote.

Requires a Dolt remote to be configured in the database directory. With no
remote configured, bd can adopt one derived from git origin — only with
consent: interactively, or via --yes; --no-adopt or BD_NO_REMOTE_ADOPT=1
disables adoption entirely.
For Hosted Dolt, set DOLT_REMOTE_USER and DOLT_REMOTE_PASSWORD environment
variables for authentication. In server mode the push runs in the Dolt server's
process, which reads DOLT_REMOTE_PASSWORD and cloud credentials (AWS_*,
GOOGLE_*, ...) from its own environment, not bd's: set them where the server
starts and restart it.

Use --force to overwrite remote changes (e.g., when the remote has
uncommitted changes in its working set).

Name a remote to push to it instead of the default: 'bd dolt push <remote>'
or 'bd dolt push --remote <remote>'. The remote must already exist (see
'bd dolt remote add').`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if config.GetBool("no-push") {
			fmt.Println("skipping push: rig is local-only (no-push: true)")
			return nil
		}
		if isDoltLocalOnly() {
			if jsonOutput {
				if err := outputJSONRaw(map[string]string{"status": "disabled", "reason": "dolt.local-only=true"}); err != nil {
					fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				}
				return nil
			}
			fmt.Println("Remote sync is disabled for this project (dolt.local-only=true).")
			fmt.Println("Your issues are stored locally in .beads/.")
			fmt.Println("To re-enable remote sync: bd config unset dolt.local-only")
			return nil
		}
		ctx := context.Background()
		st := getStore()
		if st == nil {
			return HandleError("no store available")
		}
		force, _ := cmd.Flags().GetBool("force")
		remote, err := remoteFromArgs(cmd, args)
		if err != nil {
			return err
		}
		if remote != "" {
			fmt.Printf("Pushing to Dolt remote %q...\n", remote)
			if err := st.PushRemote(ctx, remote, force); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				if isRemoteNotFoundErr(err) {
					fmt.Fprintf(os.Stderr, "\nRemote %q is not configured.\n", remote)
					fmt.Fprintln(os.Stderr, "Use 'bd dolt remote add <name> <url>' to add it.")
					fmt.Fprintln(os.Stderr, "Use 'bd dolt remote list' to see configured remotes.")
				} else if isAncestorPKMismatchErr(err) {
					printAncestorPKMismatchGuidance(err)
				} else if isDivergedHistoryErr(err) {
					printDivergedHistoryGuidance("push --force")
				} else if isRemoteDanglingReferenceErr(err) {
					printRemoteDanglingReferenceGuidance(ctx, st, remote)
				}
				return SilentExit()
			}
			fmt.Println("Push complete.")
			return nil
		}
		assumeYes, _ := cmd.Flags().GetBool("yes")
		noAdopt, _ := cmd.Flags().GetBool("no-adopt")
		policy := currentAdoptPolicy(assumeYes, noAdopt, stdinIsTerminal(), jsonOutput)
		if adopted, err := adoptGitOriginRemoteForPush(ctx, st, policy, pushAdoptOptIn); err != nil {
			return HandleError("%v", err)
		} else if adopted {
			fmt.Println("Configured Dolt remote origin from git origin.")
		}
		fmt.Println("Pushing to Dolt remote...")

		var pushErr error
		if force {
			pushErr = st.ForcePush(ctx)
		} else {
			pushErr = st.Push(ctx)
		}
		if pushErr != nil {
			if isConfirmedNoRemote(ctx, st, pushErr) {
				printNoRemoteGuidance()
				return nil
			}
			fmt.Fprintf(os.Stderr, "Error: %v\n", pushErr)
			if isAncestorPKMismatchErr(pushErr) {
				printAncestorPKMismatchGuidance(pushErr)
			} else if isDivergedHistoryErr(pushErr) {
				op := "push"
				if force {
					op = "push --force"
				}
				printDivergedHistoryGuidance(op)
			} else if isRemoteDanglingReferenceErr(pushErr) {
				printRemoteDanglingReferenceGuidance(ctx, st, "")
			}
			return SilentExit()
		}
		fmt.Println("Push complete.")
		return nil
	},
}

var doltPullCmd = &cobra.Command{
	Use:           "pull [remote]",
	Args:          cobra.MatchAll(cobra.MaximumNArgs(1), validateRemoteArg),
	SilenceUsage:  true,
	SilenceErrors: true,
	Short:         "Pull commits from Dolt remote",
	Long: `Pull commits from the configured Dolt remote into the local database.

Requires a Dolt remote to be configured in the database directory.
For Hosted Dolt, set DOLT_REMOTE_USER and DOLT_REMOTE_PASSWORD environment
variables for authentication. In server mode the pull runs in the Dolt server's
process, which reads DOLT_REMOTE_PASSWORD and cloud credentials (AWS_*,
GOOGLE_*, ...) from its own environment, not bd's: set them where the server
starts and restart it.

Name a remote to pull from it instead of the default: 'bd dolt pull <remote>'
or 'bd dolt pull --remote <remote>'. The remote must already exist (see
'bd dolt remote add').

Use --strategy ours|theirs to resolve conflicts the auto-resolver declines
(e.g. both sides edited the same issue since the last sync) instead of
aborting the pull for manual resolution. Embedded storage only (#4992); on
server-mode/sql-server storage use 'bd conflicts resolve' after a pull that
reports conflicts.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if isDoltLocalOnly() {
			if jsonOutput {
				if err := outputJSONRaw(map[string]string{"status": "disabled", "reason": "dolt.local-only=true"}); err != nil {
					fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				}
				return nil
			}
			fmt.Println("Remote sync is disabled for this project (dolt.local-only=true).")
			fmt.Println("Nothing to pull.")
			fmt.Println("To re-enable remote sync: bd config unset dolt.local-only")
			return nil
		}
		ctx := context.Background()
		st := getStore()
		if st == nil {
			return HandleError("no store available")
		}
		remote, err := remoteFromArgs(cmd, args)
		if err != nil {
			return err
		}
		strategy, _ := cmd.Flags().GetString("strategy")
		if strategy != "" {
			if err := versioncontrolops.ValidateConflictStrategy(strategy); err != nil {
				return HandleError("%v", err)
			}
		}
		var puller storage.StrategicPuller
		if strategy != "" {
			var ok bool
			puller, ok = storage.UnwrapStore(st).(storage.StrategicPuller)
			if !ok {
				return HandleError("storage backend %T does not support --strategy pulls (#4992): only embedded storage does; on server-mode/sql-server storage, resolve conflicts with 'bd conflicts resolve' or the raw dolt CLI", storage.UnwrapStore(st))
			}
		}
		if remote != "" {
			fmt.Printf("Pulling from Dolt remote %q...\n", remote)
			var err error
			if strategy != "" {
				err = puller.PullRemoteWithStrategy(ctx, remote, strategy)
			} else {
				err = st.PullRemote(ctx, remote)
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				if isRemoteNotFoundErr(err) {
					fmt.Fprintf(os.Stderr, "\nRemote %q is not configured.\n", remote)
					fmt.Fprintln(os.Stderr, "Use 'bd dolt remote add <name> <url>' to add it.")
					fmt.Fprintln(os.Stderr, "Use 'bd dolt remote list' to see configured remotes.")
				} else if isAncestorPKMismatchErr(err) {
					printAncestorPKMismatchGuidance(err)
				} else if isDivergedHistoryErr(err) {
					printDivergedHistoryGuidance("pull")
				}
				return SilentExit()
			}
			fmt.Println("Pull complete.")
			return nil
		}
		// The check `bd dolt push` and `bd sync` make through
		// adoptGitOriginRemoteForPush: a remote recorded only in a database the
		// server does not serve is one this pull cannot reach, and the
		// no-remote skip below must not report it as none.
		var leftover *remoteOnlyInLeftoverDatabaseError
		if _, err := hasConfiguredRemote(ctx, st); errors.As(err, &leftover) {
			return HandleError("%v", err)
		}
		fmt.Println("Pulling from Dolt remote...")
		if strategy != "" {
			err = puller.PullWithStrategy(ctx, strategy)
		} else {
			err = st.Pull(ctx)
		}
		if err != nil {
			if isConfirmedNoRemote(ctx, st, err) {
				printNoRemoteGuidance()
				return nil
			}
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			if isAncestorPKMismatchErr(err) {
				printAncestorPKMismatchGuidance(err)
			} else if isDivergedHistoryErr(err) {
				printDivergedHistoryGuidance("pull")
			}
			return SilentExit()
		}
		fmt.Println("Pull complete.")
		return nil
	},
}

var doltCommitCmd = &cobra.Command{
	Use:   "commit",
	Short: "Create a Dolt commit from pending changes",
	Long: `Create a Dolt commit from any uncommitted changes in the working set.

This is the primary commit point for batch mode. When auto-commit is set to
"batch", changes accumulate in the working set across multiple bd commands and
are committed together here with a descriptive summary message.

Also useful before push operations that require a clean working set, or when
auto-commit was off or changes were made externally.

For more options (--stdin, custom messages), see: bd vc commit`,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		msg, _ := cmd.Flags().GetString("message")
		if msg == "" {
			msg = fmt.Sprintf("bd: dolt commit (auto-commit) by %s", getActor())
		}

		var (
			committed bool
			err       error
		)
		if usesProxiedServer() {
			// Proxied mode never opens a store — the root pre-run returns
			// before newDoltStore — so getStore() is nil here and the UOW
			// provider is the only handle on the server. This is the flush
			// point dolt.auto-commit=batch/off defers to on that route
			// (GH#4995). The message is built above so both routes name the
			// same default.
			committed, err = runDoltCommitProxiedServer(ctx, msg)
		} else {
			st := getStore()
			if st == nil {
				return HandleError("no store available")
			}
			// CommitAll, not Commit: this command's contract is "any uncommitted
			// changes in the working set", including changes made externally and
			// the config table — which server-mode Commit excludes (GH#2455), so
			// out-of-band config dirt used to survive this command forever. Its
			// committed bool also replaces the HEAD-before/HEAD-after comparison
			// this command used to detect tolerated no-ops with, which cost two
			// extra HEAD reads and raced against concurrent writers.
			committed, err = st.CommitAll(ctx, msg)
		}
		if err != nil {
			switch {
			case isDoltNothingToCommit(err):
				committed = false
			case isReportedExit(err):
				// The proxied route reports provider failures itself, through
				// HandleErrorRespectJSON, so the JSON envelope is already on
				// stdout; re-wrapping would print a second, plain Error line.
				return err
			default:
				return HandleError("%v", err)
			}
		}
		if !committed {
			fmt.Println("Nothing to commit.")
			return nil
		}
		commandDidExplicitDoltCommit = true

		fmt.Println("Committed.")
		return nil
	},
}

var doltStartCmd = &cobra.Command{
	Use:           "start",
	SilenceUsage:  true,
	SilenceErrors: true,
	Short:         "Start the Dolt SQL server for this project",
	Long: `Start a dolt sql-server for the current beads project.

The server runs in the background; PID and logs are stored in .beads/. With
no port configured, it listens on a free port the OS assigns and records it in
.beads/dolt-server.port. 'bd dolt stop' removes that file, so the next start
can get a different port (shared-server mode defaults to port 3308 instead).
To keep one port across restarts, set dolt.port in .beads/config.yaml, or in
.beads/config.local.yaml for a machine-local value; 'bd dolt show' lists the
port sources in priority order.

The server auto-starts transparently when needed, so manual start is rarely
required. Use this command for explicit control or diagnostics.

Not available in proxied-server mode: there the proxy owns its dolt backend's
lifecycle and starts it on demand, so a server started here would be a second,
unsupervised one over the same data directory. Use 'bd dolt status' to see what
is running and 'bd dolt stop' to shut it down.

With dolt.auto-start: false the server is expected to be managed outside bd, so
a start that would create a new, empty Dolt database (the data directory is
missing, empty, or holds no database) is refused before anything is written:
it would publish its port and shadow the managed server's database. Starting
over existing data, or adopting a server bd already tracks, is unaffected. Use
--force to create the new database anyway.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		beadsDir := selectedDoltBeadsDir()
		if beadsDir == "" {
			return HandleErrorWithHint(activeWorkspaceNotFoundError(), diagHint())
		}
		fileCfg, err := loadDoltBackendConfig(beadsDir)
		if err != nil {
			return HandleError("%v", err)
		}
		// A proxied workspace already has a server manager. The proxy spawns
		// its dolt child on demand and reaps the whole tree when idle, so
		// there is no state for bd to add here — only a second one to
		// collide with. With the tree down, doltserver.Start resolves the
		// proxied root's own configured port and launches an unsupervised
		// sql-server directly over .beads/dolt, and the next ordinary bd
		// command then fails because the relaunched proxy finds a foreign
		// server on its port; with the tree up, Start instead adopts the
		// proxy's child into bd's classic PID/port records, leaving two
		// managers for one process. Refused rather than routed: the proxy
		// owns its child's lifecycle, and an idle reaper means a "started"
		// postcondition bd cannot honor for more than the idle window.
		//
		// Both the process-wide mode and the selected workspace's own
		// metadata are consulted, and this runs before the embedded guard:
		// over-refusing costs an operator one error message, under-refusing
		// costs them the datastore.
		if usesProxiedServer() || fileCfg.IsDoltProxiedServerMode() {
			return HandleProxyCapabilityError(proxiedDoltStartRefusal())
		}
		if !usesSQLServer() {
			return HandleError("'bd dolt start' is not supported in embedded mode (no Dolt server)")
		}
		// bd owns the server lifecycle only at the host its own server
		// binds (configfile.BdRunsServerAt; GH#3545/GH#3518). On another
		// machine, starting a repo-local server would write local PID/port
		// state that shadows the configured endpoint; at the IPv6 loopback
		// or another loopback address, bd's server, which listens on
		// 127.0.0.1 only, would never answer at host:port, and bd dolt
		// status, which probes that address over SQL, would never show it.
		if desc, listenAddr, remote, notBd := hostBdDoesNotRun(fileCfg.GetDoltServerHost()); notBd {
			if remote {
				return HandleError("the configured Dolt server host %s; 'bd dolt start' only manages a local server.\nStart the server on that host, or clear dolt_server_host / dolt.host / BEADS_DOLT_SERVER_HOST to run one locally", desc)
			}
			return HandleError("the configured Dolt server host %s; 'bd dolt start' starts bd's own server, which listens on 127.0.0.1 only.\nStart the server that listens on %s, or clear dolt_server_host / dolt.host / BEADS_DOLT_SERVER_HOST to run bd's own", desc, listenAddr)
		}
		serverDir := doltserver.ResolveServerDir(beadsDir)
		force, _ := cmd.Flags().GetBool("force")
		if err := externallyManagedFreshStartRefusal(serverDir, doltserver.IsAutoStartDisabled(), force); err != nil {
			return HandleError("%v", err)
		}

		state, err := doltserver.Start(serverDir)
		if err != nil {
			if strings.Contains(err.Error(), "already running") {
				fmt.Println(err)
				return nil
			}
			return HandleError("%v", err)
		}

		fmt.Printf("Dolt server started (PID %d, port %d)\n", state.PID, state.Port)
		fmt.Printf("  Data: %s\n", state.DataDir)
		fmt.Printf("  Logs: %s\n", doltserver.LogPath(serverDir))
		if doltserver.IsSharedServerMode() {
			fmt.Println("  Mode: shared server")
		}
		if doltserver.IsDebugMode() {
			fmt.Println("  Debug: on (loglevel=debug, --prof cpu)")
			fmt.Printf("  Profile dir: %s\n", doltserver.DebugProfileDir(beadsDir))
			fmt.Println("  Note: cpu.pprof is written when the server exits cleanly (bd dolt stop).")
		}
		return nil
	},
}

// externallyManagedFreshStartRefusal refuses a `bd dolt start` that would mint
// a phantom database (bd-7pkvvd). With auto-start off the workspace's server
// is managed outside bd and reached through its published port; when that
// port is lost, starting here would `dolt init` an empty data dir and publish
// a new port, so later commands silently resolve to the empty database
// instead of the real one. A data dir that already holds a database, or a
// running dolt sql-server bd already tracks, is a start or adopt bd can do
// safely.
//
// Read-only: it resolves the data dir with DoltDirPath (ResolveDoltDir
// creates the shared-server tree) and checks the tracked server with
// IsTrackedServerRunning (IsRunning deletes state files and can stop a
// server). A tracked PID that is alive but not a dolt sql-server, such as a
// PID recycled after a reboot, is refused: Start would delete both state
// files and init the data dir.
func externallyManagedFreshStartRefusal(serverDir string, autoStartDisabled, force bool) error {
	if force || !autoStartDisabled {
		return nil
	}
	doltDir := doltserver.DoltDirPath(serverDir)
	if doltserver.HasDoltDatabase(doltDir) {
		return nil
	}
	if doltserver.IsTrackedServerRunning(serverDir) {
		return nil
	}
	portFile := filepath.Join(serverDir, doltserver.PortFileName)
	return fmt.Errorf("refusing to start a Dolt server: %s holds no Dolt database\n\n"+
		"dolt.auto-start is off, so this workspace's server is expected to be managed outside bd. "+
		"Starting one here would run 'dolt init' to create a new, empty database and publish its port in %s; "+
		"later bd commands would then use that empty database instead of the managed one.\n\n"+
		"If the managed server is running, publish its port again (normally by writing %s), "+
		"or pin it with BEADS_DOLT_SERVER_PORT or dolt.port in .beads/config.yaml.\n"+
		"To create a new, empty database here anyway: bd dolt start --force",
		doltDir, portFile, portFile)
}

var doltStopCmd = &cobra.Command{
	Use:           "stop",
	SilenceUsage:  true,
	SilenceErrors: true,
	Short:         "Stop the Dolt SQL server for this project",
	Long: `Stop the dolt sql-server managed by beads for the current project.

This sends a graceful shutdown signal. The server will restart automatically
on the next bd command unless auto-start is disabled.

For a managed proxied server, --force can recover unverifiable or legacy
process records (both the proxy and its backend) only after each live process
executable is matched to bd or dolt and its command line ties it to this
workspace. In that recovery path, force still refuses to signal a process
whose executable identity cannot be matched to bd or dolt, or whose workspace
scope cannot be established.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		beadsDir := selectedDoltBeadsDir()
		if beadsDir == "" {
			return HandleErrorWithHint(activeWorkspaceNotFoundError(), diagHint())
		}
		fileCfg, err := loadDoltBackendConfig(beadsDir)
		if err != nil {
			return HandleError("%v", err)
		}
		if !usesSQLServer() {
			return HandleError("'bd dolt stop' is not supported in embedded mode (no Dolt server)")
		}
		// Same ownership guard as 'bd dolt start' (configfile.BdRunsServerAt):
		// at a host bd does not run its server at, the repo-local PID state
		// (if any) names some other server, a leftover, and stopping it
		// would report success while the configured server keeps running
		// (GH#3545/GH#3518).
		if desc, listenAddr, remote, notBd := hostBdDoesNotRun(fileCfg.GetDoltServerHost()); notBd && !usesProxiedServer() {
			if remote {
				return HandleError("the configured Dolt server host %s; 'bd dolt stop' only manages a local server.\nStop the server on that host, or clear dolt_server_host / dolt.host / BEADS_DOLT_SERVER_HOST to manage one locally", desc)
			}
			return HandleError("the configured Dolt server host %s; 'bd dolt stop' stops bd's own server, which listens on 127.0.0.1 only.\nStop the server that listens on %s. To stop a server bd started here earlier, run: BEADS_DOLT_SERVER_HOST=127.0.0.1 bd dolt stop", desc, listenAddr)
		}
		force, _ := cmd.Flags().GetBool("force")

		if usesProxiedServer() {
			rootDir, err := resolveProxiedServerRootPath(beadsDir)
			if err != nil {
				return HandleError("%v", err)
			}
			shutdownErr := proxy.Shutdown(rootDir)
			if shutdownErr == nil {
				return renderDoltStopResult(doltStopResult{
					Stopped:  true,
					Force:    force,
					Verified: boolPointer(true),
				})
			}
			if !force || !proxy.CanForceStopUnverified(shutdownErr) {
				return HandleErrorRespectJSON("%v", shutdownErr)
			}

			report, forceErr := proxy.ForceStopUnverified(rootDir)
			return renderDoltStopResult(newForcedDoltStopResult(shutdownErr, report, forceErr))
		}

		serverDir := doltserver.ResolveServerDir(beadsDir)

		if err := doltserver.StopWithForce(serverDir, force); err != nil {
			return HandleError("%v", err)
		}
		return renderDoltStopResult(doltStopResult{
			Stopped: true,
			Force:   force,
		})
	},
}

// doltStopResult is the shared JSON object for successful and refused stop
// operations. Force-stop recovery deliberately exposes each irreversible
// action so automation can distinguish a matched executable from a signaled
// process and a quarantined record from one left in place.
type doltStopResult struct {
	Stopped               bool                  `json:"stopped"`
	Force                 bool                  `json:"force"`
	ForcedRecovery        bool                  `json:"forced_recovery,omitempty"`
	Verified              *bool                 `json:"verified,omitempty"`
	VerifiedShutdownError string                `json:"verified_shutdown_error,omitempty"`
	RecordFound           bool                  `json:"record_found,omitempty"`
	RecordPath            string                `json:"record_path,omitempty"`
	RecordLeftAlone       bool                  `json:"record_left_alone,omitempty"`
	LockWasHeld           bool                  `json:"lock_was_held,omitempty"`
	PID                   int                   `json:"pid,omitempty"`
	Executable            string                `json:"executable,omitempty"`
	ExecutableVerified    *bool                 `json:"executable_verified,omitempty"`
	ProcessWasGone        bool                  `json:"process_was_gone,omitempty"`
	SignalSent            bool                  `json:"signal_sent,omitempty"`
	ProcessLeftAlone      bool                  `json:"process_left_alone,omitempty"`
	QuarantinedPath       string                `json:"quarantined_path,omitempty"`
	Backend               *doltStopRecordResult `json:"backend,omitempty"`
	Error                 string                `json:"error,omitempty"`
}

// doltStopRecordResult mirrors the per-record force-stop fields for the
// backend (proxy-child) record.
type doltStopRecordResult struct {
	RecordFound     bool   `json:"record_found,omitempty"`
	RecordPath      string `json:"record_path,omitempty"`
	LockWasHeld     bool   `json:"lock_was_held,omitempty"`
	PID             int    `json:"pid,omitempty"`
	Executable      string `json:"executable,omitempty"`
	ProcessWasGone  bool   `json:"process_was_gone,omitempty"`
	SignalSent      bool   `json:"signal_sent,omitempty"`
	QuarantinedPath string `json:"quarantined_path,omitempty"`
}

func newForcedDoltStopResult(
	shutdownErr error,
	report proxy.ForceStopReport,
	forceErr error,
) doltStopResult {
	result := doltStopResult{
		Stopped:               forceErr == nil,
		Force:                 true,
		ForcedRecovery:        true,
		Verified:              boolPointer(false),
		VerifiedShutdownError: shutdownErr.Error(),
		RecordFound:           report.RecordFound,
		RecordPath:            report.RecordPath,
		LockWasHeld:           report.LockWasHeld,
		PID:                   report.PID,
		Executable:            report.Executable,
		ProcessWasGone:        report.ProcessWasGone,
		SignalSent:            report.SignalSent,
		QuarantinedPath:       report.QuarantinedPath,
	}
	if report.Executable != "" {
		result.ExecutableVerified = boolPointer(
			report.Executable == "bd" || report.Executable == "dolt",
		)
	}
	result.ProcessLeftAlone = report.RecordFound &&
		!report.ProcessWasGone &&
		!report.SignalSent
	result.RecordLeftAlone = report.RecordFound && report.QuarantinedPath == ""
	if report.Backend != nil {
		result.Backend = &doltStopRecordResult{
			RecordFound:     report.Backend.RecordFound,
			RecordPath:      report.Backend.RecordPath,
			LockWasHeld:     report.Backend.LockWasHeld,
			PID:             report.Backend.PID,
			Executable:      report.Backend.Executable,
			ProcessWasGone:  report.Backend.ProcessWasGone,
			SignalSent:      report.Backend.SignalSent,
			QuarantinedPath: report.Backend.QuarantinedPath,
		}
	}
	if forceErr != nil {
		result.Error = forceErr.Error()
	}
	return result
}

func boolPointer(value bool) *bool {
	return &value
}

func renderDoltStopResult(result doltStopResult) error {
	if jsonOutput {
		if err := outputJSON(result); err != nil {
			return HandleError("encode dolt stop result: %v", err)
		}
		if result.Error != "" {
			return SilentExit()
		}
		return nil
	}

	if !result.ForcedRecovery {
		fmt.Println("Dolt server stopped.")
		return nil
	}

	fmt.Printf("Verified shutdown refused: %s\n", result.VerifiedShutdownError)
	if result.Error == "" {
		fmt.Println("Dolt server stopped with --force.")
	} else if result.ProcessLeftAlone {
		fmt.Println("Force stop refused; the recorded process was left alone.")
	} else {
		fmt.Println("Force stop incomplete; completed actions are reported below.")
	}
	if result.RecordFound {
		fmt.Printf("  Record: %s\n", result.RecordPath)
	}
	if result.PID != 0 {
		fmt.Printf("  PID: %d\n", result.PID)
	}
	if result.Executable != "" {
		if result.ExecutableVerified != nil && *result.ExecutableVerified {
			fmt.Printf("  Executable: %s (matched bd/dolt)\n", result.Executable)
		} else {
			fmt.Printf("  Executable: %s (not bd/dolt)\n", result.Executable)
		}
	}
	switch {
	case result.SignalSent:
		fmt.Println("  Process: signal sent")
	case result.ProcessWasGone:
		fmt.Println("  Process: already gone; no signal sent")
	case result.ProcessLeftAlone:
		fmt.Println("  Process: left alone; no signal sent")
	}
	switch {
	case result.QuarantinedPath != "":
		fmt.Printf("  Record quarantined: %s\n", result.QuarantinedPath)
	case result.RecordLeftAlone:
		fmt.Println("  Record: left unchanged")
	}
	if backend := result.Backend; backend != nil {
		fmt.Printf("  Backend record: %s\n", backend.RecordPath)
		if backend.PID != 0 {
			fmt.Printf("  Backend PID: %d\n", backend.PID)
		}
		switch {
		case backend.SignalSent:
			fmt.Println("  Backend process: signal sent")
		case backend.ProcessWasGone:
			fmt.Println("  Backend process: already gone; no signal sent")
		default:
			fmt.Println("  Backend process: left alone; no signal sent")
		}
		if backend.QuarantinedPath != "" {
			fmt.Printf("  Backend record quarantined: %s\n", backend.QuarantinedPath)
		} else {
			fmt.Println("  Backend record: left unchanged")
		}
	}
	if result.Error != "" {
		return HandleError("%s", result.Error)
	}
	return nil
}

var doltStatusCmd = &cobra.Command{
	Use:           "status",
	SilenceUsage:  true,
	SilenceErrors: true,
	Short:         "Show Dolt engine status",
	Long: `Show the status of the Dolt engine for the current project.

In embedded mode, reports that the Dolt engine runs in-process and shows
the on-disk data directory. For beads-managed (local) servers, displays
PID, port, and data directory from the local PID file. For externally-
managed servers — a shared server (dolt.shared-server: true), a remote
dolt_server_host, a server at the IPv6 loopback (::1, where bd's own
server never listens), or a local server managed outside bd
(dolt.auto-start: false, e.g. an orchestrator-shared sql-server) — pings
the configured endpoint via SQL and reports reachability, server version,
and database. While no server of bd's own is running, it does the same for
a local server bd does not start: one on a unix socket or behind a
credential command, or one that BEADS_DOLT_SERVER_PORT, BEADS_DOLT_PORT,
dolt_server_port or BEADS_DOLT_SERVER_MODE=1 declares externally managed.
The probe logs in as the configured user; it does not present a credential
command's token.

In proxied-server mode, reports the proxy (the endpoint every bd command
connects through) and the dolt backend behind it separately, read from the
proxy's own process records. Reporting starts nothing: a quiesced workspace
is shown as not running, and the next bd command launches it.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		beadsDir := selectedDoltBeadsDir()
		if beadsDir == "" {
			return HandleErrorWithHint(activeWorkspaceNotFoundError(), diagHint())
		}
		// A historical SQLite workspace is refused before configfile.Load,
		// which would first migrate a legacy config.json.
		if err := checkDiscoveredForOpen(beadsDir); err != nil {
			return handleWorkspaceGuardError(err)
		}
		cfg, cfgErr := configfile.Load(beadsDir)
		if cfgErr != nil {
			return HandleError("loading config: %v", cfgErr)
		}
		if cfg == nil {
			cfg = configfile.DefaultConfig()
		}
		if err := validateConfiguredBackend(cfg, beadsDir); err != nil {
			return HandleError("%v", err)
		}
		// A non-Dolt backend (SQLite or a removed-backend tombstone) has no Dolt engine;
		// report the backend rather than misdescribing an embedded Dolt server
		// (parity with `bd dolt show`, which already special-cases this).
		if cfg.GetBackend() != configfile.BackendDolt {
			fmt.Printf("Backend: %s (no Dolt engine)\n", cfg.GetBackend())
			return nil
		}
		// Neither branch below describes a proxied workspace. It writes no
		// classic PID file, so the bd-managed path reports "not running"
		// while the proxy is serving CRUD, and shouldUseExternalDoltStatus
		// deliberately excludes proxied so the SQL-probe path never sees it
		// either. Keyed on the loaded config rather than the process-wide
		// mode so `bd --db <proxied workspace> dolt status` describes the
		// workspace it was pointed at.
		if cfg.IsDoltProxiedServerMode() {
			status, err := collectProxiedDoltStatus(beadsDir)
			if err != nil {
				return HandleError("%v", err)
			}
			renderProxiedDoltStatus(status)
			return nil
		}
		if !usesSQLServer() {
			showEmbeddedDoltStatus(beadsDir)
			return nil
		}

		// For externally-managed Dolt servers, the local PID file is
		// meaningless or absent — ping the configured endpoint via SQL
		// instead. Two flavors qualify:
		//   - non-local host (Hosted Dolt, remote shared sql-server, bd-q35w)
		//   - local host with auto-start disabled (an orchestrator or
		//     systemd manages the server lifecycle, be-0eyj)
		//
		// IsAutoStartDisabled reads the active (globally-bound) config and
		// BEADS_DOLT_AUTO_START env, not the per-beadsDir cfg loaded above.
		// That coupling is intentional and consistent with every
		// other call site of IsAutoStartDisabled in this package — both
		// resolve against the same active workspace at command time.
		if cfg != nil && shouldUseExternalDoltStatus(cfg, doltserver.IsAutoStartDisabled(), doltserver.IsSharedServerMode()) {
			runExternalDoltStatus(beadsDir, cfg)
			return nil
		}

		serverDir := doltserver.ResolveServerDir(beadsDir)

		state, err := doltserver.IsRunning(serverDir)
		if err != nil {
			return HandleError("%v", err)
		}
		// bd's PID file shows no server of its own. When the endpoint the
		// store dials is one bd does not serve, no bd command starts a server
		// there and the PID file says nothing about it: probe that endpoint,
		// as auto-start off does.
		if !state.Running && cfg.IsDoltServerMode() {
			if ep := doltserver.ResolveEndpoint(beadsDir, cfg); statusProbesEndpointBDDoesNotServe(cfg, state, ep) {
				runExternalDoltStatusAt(ep, cfg)
				return nil
			}
		}
		renderLocalDoltStatus(state, serverDir)
		return nil
	},
}

// statusProbesEndpointBDDoesNotServe reports whether bd dolt status, having
// found no server of bd's own running (state, from bd's PID file), probes ep,
// the endpoint the store dials, instead of reporting bd's PID file: the
// workspace is in server mode and bd does not serve ep
// (doltserver.Endpoint.ServedByBD). That is a server on a unix socket or
// behind a gateway, or one a setting declares externally managed:
// BEADS_DOLT_SERVER_PORT or the legacy BEADS_DOLT_PORT, dolt_server_port, or
// BEADS_DOLT_SERVER_MODE=1. bd list reaches such a server while no bd PID
// file exists for it, so the PID-file path reported it not running. When bd's
// own server is running, status reports it from the PID file, as before.
func statusProbesEndpointBDDoesNotServe(cfg *configfile.Config, state *doltserver.State, ep doltserver.Endpoint) bool {
	if cfg == nil || !cfg.IsDoltServerMode() || (state != nil && state.Running) {
		return false
	}
	return !ep.ServedByBD()
}

// renderLocalDoltStatus writes the bd-managed (local PID-file) status of
// the Dolt server to stdout, honoring jsonOutput. Extracted from the
// doltStatusCmd Run closure so the bd-managed output path is unit-testable
// without requiring a live dolt sql-server (the externally-managed path
// is exercised by TestRunExternalDoltStatus_Unreachable).
func renderLocalDoltStatus(state *doltserver.State, serverDir string) {
	if jsonOutput {
		if err := outputJSON(state); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		return
	}
	if state == nil || !state.Running {
		cfg := doltserver.DefaultConfig(serverDir)
		fmt.Println("Dolt server: not running")
		fmt.Printf("  Expected port: %d\n", cfg.Port)
		return
	}
	fmt.Println("Dolt server: running")
	fmt.Printf("  PID:  %d\n", state.PID)
	fmt.Printf("  Port: %d\n", state.Port)
	fmt.Printf("  Data: %s\n", state.DataDir)
	fmt.Printf("  Logs: %s\n", doltserver.LogPath(serverDir))
	if doltserver.IsSharedServerMode() {
		fmt.Println("  Mode: shared server")
	}
	if doltserver.IsDebugMode() {
		fmt.Println("  Debug: on (loglevel=debug, --prof cpu)")
		fmt.Printf("  Profile dir: %s\n", doltserver.DebugProfileDir(serverDir))
	}
	if isDoltLocalOnly() {
		fmt.Println("  Remote sync: disabled (dolt.local-only=true)")
	}
}

// shouldUseExternalDoltStatus reports whether bd dolt status should treat
// the server as externally-managed and probe via SQL instead of consulting
// the local PID file. Returns true when:
//   - shared-server mode is enabled (and not proxied) — a shared server's
//     lifecycle is owned by something other than bd (a Homebrew service,
//     systemd/launchd unit, or a sibling clone), so bd has no PID file for
//     it even when the host is local and auto-start is enabled. Without this
//     branch, status reports "not running" while bd CRUD commands, bd dolt
//     test, and bd dolt show all connect to the server fine (GH#3218). This
//     is checked BEFORE the server-mode guard because shared-server mode
//     wins over a stale metadata.json that still pins dolt_mode="embedded"
//     — mirroring the loadServerMode override in main.go (GH#2946). That
//     stale-metadata case (dolt.shared-server: true in config.yaml, which
//     IsDoltServerMode does not consult) is exactly where the residual
//     GH#3218 bug lived.
//   - dolt_mode=server with a non-local host (Hosted Dolt, remote shared
//     sql-server) — the PID file is on a different machine.
//   - dolt_mode=server with any other host bd does not run its server at
//     (configfile.BdRunsServerAt), such as the IPv6 loopback in any
//     spelling or 127.0.0.2 — bd's own server listens on 127.0.0.1 only, so
//     a server there is never one bd started, and the PID file, if any, is
//     for a different server.
//   - dolt_mode=server with a local host but bd auto-start is disabled —
//     the server lifecycle is owned by something outside bd (e.g. an
//     orchestrator or systemd unit), so no bd PID file exists. Without
//     this branch, status reports "not running" even when bd CRUD
//     commands successfully connect to the server (be-0eyj).
//
// When false, the caller falls back to the PID-file path that reports
// PID, port, log path, and data directory for bd-managed servers.
//
// autoStartDisabled and sharedServerMode are passed in (rather than read
// here) so the predicate is pure and unit-testable without manipulating
// package-level config or process env.
func shouldUseExternalDoltStatus(cfg *configfile.Config, autoStartDisabled, sharedServerMode bool) bool {
	if cfg == nil {
		return false
	}
	// Shared-server mode wins even over an explicit metadata.json
	// dolt_mode="embedded" (loadServerMode override, main.go, GH#2946), so
	// this must precede the IsDoltServerMode guard — otherwise a workspace
	// with dolt.shared-server: true in config.yaml and stale embedded
	// metadata still falls through to the PID-file "not running" path.
	// Proxied-server mode is excluded, matching that override's !psm guard.
	if sharedServerMode && !cfg.IsDoltProxiedServerMode() {
		return true
	}
	if !cfg.IsDoltServerMode() {
		return false
	}
	if !configfile.BdRunsServerAt(cfg.GetDoltServerHost()) {
		return true
	}
	return autoStartDisabled
}

// runExternalDoltStatus queries an externally-hosted Dolt server and prints
// (or returns, for --json) status. Unlike the local path, there is no PID or
// log file — reachability, version, host/port/database, and TLS mode are the
// user-relevant signals.
func runExternalDoltStatus(beadsDir string, cfg *configfile.Config) {
	// The port the store dials (doltserver.ResolveEndpoint): its rule,
	// the legacy BEADS_DOLT_PORT included, not DefaultConfig's, which leaves
	// that variable out. The password is the one keyed to that port.
	runExternalDoltStatusAt(doltserver.ResolveEndpoint(beadsDir, cfg), cfg)
}

// endpointTrustErrForCredential reports a workspace-pin violation when password
// is non-empty, so a caller that builds its own authenticated DSN (rather than
// going through the store's gated open) refuses to send BEADS_DOLT_PASSWORD or a
// credentials-file password to a shared-config endpoint it never pinned
// (GH#7886). It is nil when nothing authenticates (no password) and a no-op for
// bd's own local server and the vendor default.
func endpointTrustErrForCredential(ep doltserver.Endpoint, cfg *configfile.Config, password string) error {
	if password == "" {
		return nil
	}
	return ep.EnsureTrustedForCredential(cfg)
}

// runExternalDoltStatusAt is runExternalDoltStatus for ep, an endpoint the
// caller already resolved for cfg's workspace (doltserver.ResolveEndpoint).
// It names the server it dialed: the unix socket when it dialed one (Socket,
// and socket in --json, in place of host and port, which that dial does not
// use), else host and port.
func runExternalDoltStatusAt(ep doltserver.Endpoint, cfg *configfile.Config) {
	host := cfg.GetDoltServerHost()
	port := ep.Port
	user := cfg.GetDoltServerUser()
	database := cfg.GetDoltDatabase()
	tls := cfg.GetDoltServerTLS()
	password := ep.Password()

	var running bool
	var version string
	var connErr error
	// socket is the unix socket the probe dialed, or "" when it dialed TCP at
	// host:port or did not dial.
	var socket string

	if unresolved := ep.UnresolvedError(); unresolved != nil {
		// No port resolved and no socket: nothing to dial. Give the store's
		// advice for this server, not a dial of 127.0.0.1:0.
		connErr = unresolved
	} else if trustErr := endpointTrustErrForCredential(ep, cfg, password); trustErr != nil {
		// The password would be sent to a shared-config host (metadata.json
		// dolt_server_host / config.yaml dolt.host) the workspace never pinned:
		// refuse the authenticated probe rather than hand BEADS_DOLT_PASSWORD to
		// it (the store's open refuses the same change — GH#7886).
		connErr = trustErr
	} else {
		// The connection the store makes, over its transport: a live unix
		// socket first, else TCP (doltserver.Endpoint.Transport). Resolved
		// only for the dial, since it probes the socket. The store dials a
		// socket-only server at any host, so status does too: at a host bd
		// does not run, it advised pinning a port instead (#7874 review).
		socket = ep.Transport()
		running, version, connErr = pingExternalDoltServer(doltutil.ServerDSN{
			Socket:   socket,
			Host:     host,
			Port:     port,
			User:     user,
			Password: password,
			TLS:      tls,
			Timeout:  5 * time.Second,
		}.String())
	}

	if jsonOutput {
		result := map[string]interface{}{
			"mode":     "external",
			"user":     user,
			"database": database,
			"tls":      tls,
			"running":  running,
		}
		if socket != "" {
			result["socket"] = socket
		} else {
			result["host"] = host
			result["port"] = port
		}
		if version != "" {
			result["version"] = version
		}
		if connErr != nil {
			result["error"] = connErr.Error()
		}
		if err := outputJSON(result); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		return
	}

	if running {
		fmt.Println("Dolt server: running (external)")
	} else {
		fmt.Println("Dolt server: not reachable (external)")
	}
	if socket != "" {
		fmt.Printf("  Socket:   %s\n", remedy.PrintedValue("unix:"+socket))
	} else {
		fmt.Printf("  Host:     %s\n", remedy.PrintedValue(host))
		fmt.Printf("  Port:     %d\n", port)
	}
	fmt.Printf("  Database: %s\n", remedy.PrintedValue(database))
	fmt.Printf("  User:     %s\n", remedy.PrintedValue(user))
	fmt.Printf("  TLS:      %t\n", tls)
	if version != "" {
		fmt.Printf("  Version:  %s\n", version)
	}
	switch {
	case errors.Is(connErr, doltserver.ErrUnresolvedPort):
		// bd's own refusal, its values spelled where they are formatted in:
		// its advice keeps its lines, under the field.
		fmt.Printf("  Error:    %s\n", strings.ReplaceAll(remedy.PrintedMessage(connErr), "\n", "\n            "))
	case connErr != nil:
		// The connection error repeats the host, or the socket it dialed.
		fmt.Printf("  Error:    %v\n", remedy.PrintedError(connErr))
	}
}

// pingExternalDoltServer logs in to the Dolt server dsn names: whether it
// answered, its version (best effort), and why it did not answer.
func pingExternalDoltServer(dsn string) (running bool, version string, err error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return false, "", err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		return false, "", err
	}
	// Best-effort version lookup; don't treat errors as fatal.
	_ = db.QueryRowContext(ctx, "SELECT @@version").Scan(&version)
	return true, version, nil
}

// showEmbeddedDoltStatus reports Dolt engine status when running in
// embedded mode. There is no separate server process; the engine runs
// in-process and data lives at .beads/embeddeddolt/.
func showEmbeddedDoltStatus(beadsDir string) {
	dataDir := filepath.Join(beadsDir, "embeddeddolt")
	dataDirExists := false
	if info, err := os.Stat(dataDir); err == nil && info.IsDir() {
		dataDirExists = true
	}

	if jsonOutput {
		if err := outputJSON(map[string]interface{}{
			"mode": "embedded",
			// Embedded mode has an active in-process engine, but no
			// separate server process. Use a server-specific field so
			// clients do not read running=false as "Dolt is unavailable".
			"server_running":  false,
			"data_dir":        dataDir,
			"data_dir_exists": dataDirExists,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		return
	}

	fmt.Println("Dolt engine: embedded (in-process, no server)")
	fmt.Printf("  Data: %s\n", dataDir)
	if !dataDirExists {
		fmt.Printf("  %s\n", ui.RenderWarn("Data directory does not exist — run 'bd init' to create it"))
	}
	if isDoltLocalOnly() {
		fmt.Println("  Remote sync: disabled (dolt.local-only=true)")
	}
}

var doltKillallCmd = &cobra.Command{
	Use:   "killall",
	Short: "Kill all orphan Dolt server processes",
	Long: `Find and kill orphan dolt sql-server processes not tracked by the
canonical PID file for the current repo's Dolt data directory.

Under an orchestrator, the canonical server lives at $GT_ROOT/.beads/. Any other
dolt sql-server processes using that shared data directory are considered
orphans and will be killed.

In standalone mode, only dolt sql-server processes using the current
project's Dolt data directory are eligible for cleanup. Other projects'
servers are preserved.`,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		beadsDir := selectedDoltBeadsDir()
		if beadsDir != "" {
			if _, err := loadDoltBackendConfig(beadsDir); err != nil {
				return HandleError("%v", err)
			}
		}
		if !usesSQLServer() {
			return HandleError("'bd dolt killall' is not supported in embedded mode (no Dolt server)")
		}
		if beadsDir == "" {
			beadsDir = "." // best effort
		}

		killed, err := doltserver.KillStaleServers(beadsDir)
		if err != nil {
			return HandleError("%v", err)
		}

		if len(killed) == 0 {
			fmt.Println("No orphan dolt servers found.")
		} else {
			fmt.Printf("Killed %d orphan dolt server(s): %v\n", len(killed), killed)
		}
		return nil
	},
}

// staleDatabasePrefixes lists database name prefixes that
// `bd dolt clean-databases` will drop. This is the cleanup side of the
// test/prod split. Two sibling lists must converge with it (be-avn):
//   - internal/storage/dolt/store.go:testDatabasePrefixes (firewall side)
//   - .gc/system/packs/dolt/formulas/mol-dog-stale-db.toml (city formula)
//
// The firewall list, this cleanup list, and the formula list MUST
// converge — operators rely on consistent semantics across `bd dolt
// clean-databases`, the SQL-side firewall, and `gc dolt cleanup`.
//
// Origin of each prefix:
//   - testdb_     : applyConfigDefaults derives this for BEADS_TEST_MODE=1
//     without an explicit Database (FNV hash of cfg.Path).
//   - beads_test  : convention for hand-written integration tests.
//   - beads_pt    : property-test fixtures.
//   - beads_vr    : version-roundtrip / migration fixtures.
//   - doctest_    : `bd doctor` self-check fixtures.
//   - doctortest_ : older `bd doctor` fixture name (kept for back-compat).
//   - benchdb_    : per-bench scratch DBs (cmd/bd/template_test.go
//     newTemplateBenchmarkStore, format `benchdb_<unixnano>`).
var staleDatabasePrefixes = []string{
	"testdb_",
	"beads_test",
	"beads_pt",
	"beads_vr",
	"doctest_",
	"doctortest_",
	"benchdb_",
}

var doltCleanDatabasesCmd = &cobra.Command{
	Use:           "clean-databases",
	SilenceUsage:  true,
	SilenceErrors: true,
	Short:         "Drop stale test databases from the Dolt server",
	Long: `Identify and drop leftover test and agent databases that accumulate
on the shared Dolt server from interrupted test runs and terminated agents.

Stale database prefixes: testdb_*, beads_test*, beads_pt*, beads_vr*, doctest_*, doctortest_*, benchdb_*

These waste server memory and can degrade performance under concurrent load.
Use --dry-run to see what would be dropped without actually dropping.

DROP DATABASE only marks a database as dropped; Dolt keeps its directory
under .dolt_dropped_databases/ so it can be restored with
CALL DOLT_UNDROP(name) until an explicit purge — disk is not reclaimed
until then. Pass --purge-dropped to run CALL DOLT_PURGE_DROPPED_DATABASES()
after cleanup.

--purge-dropped is SERVER-GLOBAL and IRREVERSIBLE. Dolt has no way to scope
the purge to only the databases this run dropped: it permanently deletes
every dropped-but-not-yet-purged database on the server, including ones
dropped by something else entirely (e.g. an operator's accidental
DROP DATABASE on an unrelated database that was still recoverable via
DOLT_UNDROP). It also purges pre-existing residue from earlier
clean-databases runs even if this run finds no stale databases to drop.
Only pass it when nothing else on the server may be relying on DOLT_UNDROP
recovery.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		beadsDir := selectedDoltBeadsDir()
		if beadsDir == "" {
			return HandleErrorWithHint(activeWorkspaceNotFoundError(), diagHint())
		}
		if _, err := loadDoltBackendConfig(beadsDir); err != nil {
			return HandleError("%v", err)
		}
		if !usesSQLServer() {
			return HandleError("'bd dolt clean-databases' is not supported in embedded mode (no Dolt server)")
		}
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		purgeDropped, _ := cmd.Flags().GetBool("purge-dropped")
		opts := cleanDatabasesOptions{dryRun: dryRun, purgeDropped: purgeDropped}

		if usesProxiedServer() {
			return runDoltCleanDatabasesProxied(rootCtx, beadsDir, opts)
		}

		// Connect directly to the Dolt server via config instead of getStore(),
		// which isn't initialized for dolt subcommands (beads-9vt).
		db, cleanup, err := openDoltServerConnection()
		if err != nil {
			return err
		}
		defer cleanup()

		return cleanDatabases(rootCtx, db, opts)
	},
}

// shouldPurgeDroppedDatabases reports whether clean-databases should invoke
// the (server-global, irreversible) purge. It gates purely on the
// --purge-dropped flag and deliberately ignores droppedCount: a prior
// clean-databases run may have left dropped-but-unpurged residue that this
// run's SHOW DATABASES scan never sees (the residue is already gone from
// SHOW DATABASES the moment it was dropped), so --purge-dropped must still
// fire the purge even when this run drops nothing. Extracted as a pure
// function so the gating contract itself — not just the SQL-level purge
// mechanism — has direct unit coverage.
func shouldPurgeDroppedDatabases(purgeDropped bool, droppedCount int) bool {
	_ = droppedCount // deliberately unused — see doc comment above
	return purgeDropped
}

// purgeDroppedDatabases issues Dolt's DOLT_PURGE_DROPPED_DATABASES() stored
// procedure, which permanently deletes database directories that DROP
// DATABASE only moved into .dolt_dropped_databases/. This is server-global:
// Dolt has no way to scope it to a particular set of databases, so it
// purges every dropped-but-not-yet-purged database on the server, not just
// ones this process dropped. Extracted so tests can drive it directly
// against a live test server without going through the full
// clean-databases command wiring (config loading, SHOW DATABASES scan,
// batching/backoff).
func purgeDroppedDatabases(ctx context.Context, conn versioncontrolops.DBConn) error {
	purgeCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	_, err := conn.ExecContext(purgeCtx, "CALL DOLT_PURGE_DROPPED_DATABASES()")
	return err
}

// --- Dolt remote management commands ---

type doltRemoteAddStore interface {
	ListRemotes(ctx context.Context) ([]storage.RemoteInfo, error)
	AddRemote(ctx context.Context, name, url string) error
	// AddRemoteWithRef is AddRemote for a git-backed remote whose Dolt data
	// lives on the git ref ref; an empty ref is AddRemote.
	AddRemoteWithRef(ctx context.Context, name, url, ref string) error
	RemoveRemote(ctx context.Context, name string) error
}

// remoteAddStdinIsTerminal is stdinIsTerminal behind a variable, so tests can
// exercise the non-interactive refusal of a ref change.
var remoteAddStdinIsTerminal = stdinIsTerminal

type doltRemoteAddResult struct {
	Canceled bool
	// Ref is the git data ref the remote is on when the call returns, in
	// canonical form ("" = refs/dolt/data): the caller's when the remote was
	// added or replaced, the existing record's when a re-add that named no
	// ref kept it.
	Ref string
}

type doltRemoteOverwriteConfirmer func(surface, name, existingURL, newURL string) bool

func confirmDoltRemoteOverwrite(surface, name, existingURL, newURL string) bool {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return true
	}
	fmt.Printf("  Remote %q already exists on %s: %s\n", name, surface, existingURL)
	fmt.Printf("  Overwrite with: %s\n", newURL)
	fmt.Print("  Overwrite? (y/N): ")
	reader := bufio.NewReader(os.Stdin)
	response, err := reader.ReadString('\n')
	if err != nil {
		return false
	}
	response = strings.TrimSpace(strings.ToLower(response))
	return response == "y" || response == "yes"
}

// findDoltRemote returns the named remote's whole record — URL and git ref —
// so a caller re-registering it can carry what it recorded; the zero
// storage.RemoteInfo when absent.
func findDoltRemote(remotes []storage.RemoteInfo, name string) storage.RemoteInfo {
	for _, remote := range remotes {
		if remote.Name == name {
			return remote
		}
	}
	return storage.RemoteInfo{}
}

func findDoltRemoteURL(remotes []storage.RemoteInfo, name string) string {
	return findDoltRemote(remotes, name).URL
}

// registerPersistedDoltRemote registers on the server a remote that the
// server does not list but the served database records on disk at a URL
// matching url. The server resolves push, pull and fetch through that
// listing and reads repo_state.json only when it loads the database, so
// the recorded remote is added, its URL (the spelling a restart would load)
// and git ref, and the server ends where a listed match leaves it.
func registerPersistedDoltRemote(ctx context.Context, st doltRemoteAddStore, persisted storage.RemoteInfo, url string) error {
	if len(persisted.CLIOnlyParams) > 0 {
		// The server rewrites the remote's record from the add, which
		// carries only the URL and git ref: it would erase these for good,
		// where a restart loads them.
		return fmt.Errorf("its recorded parameters %s cannot be set over SQL, and the add would erase them; restart the Dolt server so it loads the remote as recorded", remedy.PrintedList(persisted.CLIOnlyParams, ", "))
	}
	addErr := st.AddRemoteWithRef(ctx, persisted.Name, persisted.URL, persisted.Ref)
	if addErr == nil || !strings.Contains(strings.ToLower(addErr.Error()), "already exists") {
		return addErr
	}
	// The server checks the add against the set it lists, which lacked the
	// remote, so a concurrent add registered it in between. That is the
	// state this add wanted, as the push path's re-add takes it
	// (prepareCLIRouteForGitProtocol), once the server lists the remote at
	// a matching URL.
	remotes, err := st.ListRemotes(ctx)
	if err != nil {
		return fmt.Errorf("%w (listing remotes again: %v)", addErr, err)
	}
	if !doltutil.RemoteURLsMatch(findDoltRemoteURL(remotes, persisted.Name), url) {
		return addErr
	}
	return nil
}

// refForAdoptedRemote returns the ref an adopted origin is added on: the
// configured one when the derived URL is git-backed, else none. The second
// result is false when a configured ref had to be dropped, so the caller
// can say so.
func refForAdoptedRemote(remoteURL, configured string) (string, bool) {
	if configured == "" {
		return "", true
	}
	if isGitBackedDoltRemoteURL(remoteURL) {
		return configured, true
	}
	return "", false
}

// describeDoltRemote renders a remote for a prompt as its URL and the git
// data ref it lives on.
func describeDoltRemote(url, ref string) string {
	return url + " (ref " + storage.EffectiveGitDataRef(ref) + ")"
}

func ensureDoltRemote(ctx context.Context, st doltRemoteAddStore, name, url string, confirm doltRemoteOverwriteConfirmer) (doltRemoteAddResult, error) {
	return ensureDoltRemoteWithRef(ctx, st, name, url, "", false, false, confirm)
}

// ensureDoltRemoteWithRef makes the named remote point at url on the git data
// ref ref ("" = refs/dolt/data). refExplicit says the caller named the ref
// (--ref, or sync.remote-ref for origin); without it the add has no opinion
// on the ref, and a remote already at url stays on the ref it is on, the one
// its record carries. A remote already on that URL and ref is left alone. A
// different URL is replaced after the usual confirmation. An explicit ref
// that differs moves where the remote's data is pushed, so it is replaced
// only after an explicit answer: yes, or a confirmed prompt; without a
// terminal and without yes it is refused, naming both refs.
func ensureDoltRemoteWithRef(ctx context.Context, st doltRemoteAddStore, name, url, ref string, refExplicit, yes bool, confirm doltRemoteOverwriteConfirmer) (doltRemoteAddResult, error) {
	return ensureDoltRemoteGuarded(ctx, st, name, url, ref, refExplicit, yes, confirm, nil)
}

// ensureDoltRemoteGuarded is ensureDoltRemoteWithRef with a guard that runs
// only when a remote is about to be created or replaced, never for a re-add
// that changes nothing (see guardGitDataRefTarget).
func ensureDoltRemoteGuarded(ctx context.Context, st doltRemoteAddStore, name, url, ref string, refExplicit, yes bool, confirm doltRemoteOverwriteConfirmer, guard gitDataRefTargetGuard) (doltRemoteAddResult, error) {
	runGuard := func() (doltRemoteAddResult, bool, error) {
		if guard == nil {
			return doltRemoteAddResult{}, false, nil
		}
		canceled, err := guard()
		if err != nil {
			return doltRemoteAddResult{}, true, err
		}
		if canceled {
			return doltRemoteAddResult{Canceled: true}, true, nil
		}
		return doltRemoteAddResult{}, false, nil
	}
	remotes, err := st.ListRemotes(ctx)
	if err != nil {
		return doltRemoteAddResult{}, fmt.Errorf("list existing remotes: %w", err)
	}

	existing := findDoltRemote(remotes, name)
	found := existing.URL != ""
	existingFromDiskOnly := false
	if !found {
		// An empty listing is not proof the remote is absent: a freshly
		// (auto-)started sql-server can report empty dolt_remotes while the
		// remote is persisted on disk (GH#2118, wy-6k7f7). Recover the
		// persisted record — URL and git ref — so a match below can register
		// it on the server and a URL or ref disagreement still gets the
		// confirm treatment it would after the window, instead of silently
		// writing over an invisible remote.
		existing = findDoltRemote(persistedRemoteInfosFor(st), name)
		found = existing.URL != ""
		existingFromDiskOnly = found
	}
	if !found {
		if res, stop, err := runGuard(); stop {
			return res, err
		}
		if err := st.AddRemoteWithRef(ctx, name, url, ref); err != nil {
			return doltRemoteAddResult{}, fmt.Errorf("add remote %s: %w", name, err)
		}
		return doltRemoteAddResult{Ref: ref}, nil
	}

	urlsMatch := doltutil.RemoteURLsMatch(existing.URL, url)
	// With no ref named, a re-add at the same URL keeps the ref the remote is
	// on (a disk-only record, the ref it was recorded with); only an explicit
	// ref, refs/dolt/data included, moves it.
	refsMatch := storage.RemoteRefsMatch(existing.Ref, ref) || (urlsMatch && !refExplicit)
	if urlsMatch && refsMatch {
		if existingFromDiskOnly {
			if err := registerPersistedDoltRemote(ctx, st, existing, url); err != nil {
				return doltRemoteAddResult{}, fmt.Errorf("add remote %s: %w", name, err)
			}
		}
		return doltRemoteAddResult{Ref: canonicalGitDataRef(existing.Ref)}, nil
	}

	if !yes {
		if refsMatch {
			if !confirm("SQL server", name, existing.URL, url) {
				return doltRemoteAddResult{Canceled: true}, nil
			}
		} else {
			if !remoteAddStdinIsTerminal() {
				return doltRemoteAddResult{}, fmt.Errorf("remote %q is on %s; re-adding it on %s replaces the remote and moves where its data is pushed. Re-run with --yes to confirm",
					name, storage.EffectiveGitDataRef(existing.Ref), storage.EffectiveGitDataRef(ref))
			}
			if !confirm("SQL server", name, describeDoltRemote(existing.URL, existing.Ref), describeDoltRemote(url, ref)) {
				return doltRemoteAddResult{Canceled: true}, nil
			}
		}
	}
	if res, stop, err := runGuard(); stop {
		return res, err
	}
	if err := st.RemoveRemote(ctx, name); err != nil {
		// A remote known only from disk may not be removable through a
		// cold-started server that doesn't see it yet; the confirmed add
		// below is what establishes the new URL either way.
		if !existingFromDiskOnly {
			return doltRemoteAddResult{}, fmt.Errorf("remove existing remote %s: %w", name, err)
		}
	}
	if err := st.AddRemoteWithRef(ctx, name, url, ref); err != nil {
		return doltRemoteAddResult{}, fmt.Errorf("add remote %s: %w", name, err)
	}
	return doltRemoteAddResult{Ref: ref}, nil
}

var doltRemoteCmd = &cobra.Command{
	Use:   "remote",
	Short: "Manage Dolt remotes",
	Long: `Manage Dolt remotes for push/pull replication.

Subcommands:
  add <name> <url>     Add a new remote
  list                 List all configured remotes
  remove <name>        Remove a remote
  reset-data <name>    Replace a remote's data plane after a history squash`,
}

var doltRemoteAddCmd = &cobra.Command{
	Use:           "add <name> <url>",
	SilenceUsage:  true,
	SilenceErrors: true,
	Short:         "Add a Dolt remote",
	Long: `Add a Dolt remote for push/pull replication.

A git-backed remote (a git+https://, git+ssh://, git+file://, or git+http://
URL, or a URL ending in .git that dolt rewrites to one of those: https://,
http://, ssh://, file://, user@host:path, host/path, or a local path) keeps
the issue data on one git ref of that repository, refs/dolt/data by default.
--ref names another full ref for it: a branch such as refs/heads/beads-data
for a host that only accepts pushes under refs/heads/, or a ref of your own
such as refs/dolt/units/team-a when one repository holds several Dolt
databases. Only a full ref starting with refs/ is accepted. The first push
replaces the ref's tip with Dolt storage, so a branch or tag that already
exists is taken only after confirmation (--yes without a terminal), and the
repository's default branch is refused.

For the remote named origin the ref is also written to .beads/config.yaml as
sync.remote-ref, next to sync.remote, and read back when origin is re-added
without --ref; bd bootstrap and bd init read it too. --ref refs/dolt/data
clears the key. Re-adding a remote on a different ref replaces the remote
after confirmation (--yes skips the prompt; without a terminal it is
required).

Examples:
  bd dolt remote add origin git+ssh://git@github.com/org/repo.git
  bd dolt remote add origin git+https://github.com/org/repo.git --ref refs/heads/beads-data
  bd dolt remote add origin git+file:///srv/ledgers.git --ref refs/dolt/units/team-a`,
	Args: func(cmd *cobra.Command, args []string) error {
		if err := cobra.ExactArgs(2)(cmd, args); err != nil {
			return err
		}
		return validateRefFlagArg(cmd)
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		if isDoltLocalOnly() {
			fmt.Fprintln(os.Stderr, "Error: cannot add Dolt remote: remote sync is disabled (dolt.local-only=true).")
			fmt.Fprintln(os.Stderr, "To re-enable remote sync: bd config unset dolt.local-only")
			return SilentExit()
		}
		allowGitOrigin, _ := cmd.Flags().GetBool("allow-git-origin")
		if doltRemoteMatchesGitOrigin(args[1]) {
			if !allowGitOrigin {
				fmt.Fprintf(os.Stderr, "Error: refusing to add %q as a Dolt remote — this URL matches the git origin.\n", args[1])
				fmt.Fprintln(os.Stderr, "  Hint: use --allow-git-origin to proceed anyway (e.g. monorepo layout).")
				fmt.Fprintln(os.Stderr, "  Hint: or set dolt.local-only=true to disable remote sync entirely.")
				return SilentExit()
			}
			fmt.Fprintf(os.Stderr, "Warning: %q matches the git origin — proceeding because --allow-git-origin is set.\n", args[1])
		}
		name, url := args[0], args[1]
		yes, _ := cmd.Flags().GetBool("yes")
		ref := ""
		refSource := "--ref"
		if cmd.Flags().Changed("ref") {
			refFlag, _ := cmd.Flags().GetString("ref")
			validated, err := validateGitDataRef(refFlag)
			if err != nil {
				return HandleError("%v", err)
			}
			ref = validated
		} else if name == "origin" {
			ref = resolveSyncRemoteRef()
			refSource = syncRemoteRefKey
		}
		if ref != "" && !isGitBackedDoltRemoteURL(url) {
			msg := fmt.Sprintf("%s %s applies to git-backed remotes only (%s); %q is not one", refSource, ref, gitBackedRemoteShapes, url)
			if refSource == syncRemoteRefKey {
				msg += ". Re-run with --ref refs/dolt/data to put origin on the default ref and clear the key"
			}
			return HandleError("%s", msg)
		}

		ctx := context.Background()
		st := getStore()
		if st == nil {
			return HandleError("no store available")
		}

		guard := func() (bool, error) { return guardGitDataRefTarget(url, ref, yes, confirmGitDataRefTarget) }
		// A ref is explicit when --ref was given or, for origin, when any
		// layer configures sync.remote-ref, a pin to the default included;
		// otherwise the add has no opinion and a remote already at url keeps
		// its ref.
		refExplicit := cmd.Flags().Changed("ref") || (name == "origin" && syncRemoteRefConfigured())
		result, err := ensureDoltRemoteGuarded(ctx, st, name, url, ref, refExplicit, yes, confirmDoltRemoteOverwrite, guard)
		if err != nil {
			if jsonOutput {
				_ = outputJSONError(err, "remote_add_failed")
			} else {
				fmt.Fprintf(os.Stderr, "Error adding remote: %v\n", err)
			}
			return SilentExit()
		}
		if result.Canceled {
			fmt.Println("Canceled.")
			return nil
		}
		// The ref the remote is on now: a re-add that named none keeps the
		// existing one, which the config and the message below then carry.
		ref = result.Ref

		if name == "origin" {
			if err := config.SetYamlConfig("sync.remote", url); err != nil {
				return HandleError("failed to persist sync.remote to config.yaml: %v", err)
			}
			// The ref rides beside the URL so other clones bootstrap from the
			// same ref; the default ref means no key.
			if ref != "" {
				if err := config.SetYamlConfig(syncRemoteRefKey, ref); err != nil {
					return HandleError("failed to persist %s to config.yaml: %v", syncRemoteRefKey, err)
				}
			} else if resolveSyncRemoteRef() != "" {
				// A ref applies from some layer (this file, or the user-global
				// one): the explicit default pins the default here by writing
				// the empty value, which every clone of the file then reads.
				if err := config.SetYamlConfig(syncRemoteRefKey, ""); err != nil {
					return HandleError("failed to clear %s in config.yaml: %v", syncRemoteRefKey, err)
				}
			}
			if isGitRepo() {
				commitBeadsConfig("bd: update sync.remote")
			}
		}

		if jsonOutput {
			out := map[string]interface{}{
				"name": name,
				"url":  url,
			}
			if ref != "" {
				out["ref"] = ref
			}
			if err := outputJSON(out); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			}
		} else if ref != "" {
			fmt.Printf("Added remote %q → %s (ref %s)\n", name, url, ref)
		} else {
			fmt.Printf("Added remote %q → %s\n", name, url)
		}
		return nil
	},
}

var doltRemoteListCmd = &cobra.Command{
	Use:           "list",
	SilenceUsage:  true,
	SilenceErrors: true,
	Short:         "List configured Dolt remotes",
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		st := getStore()
		if st == nil {
			return HandleError("no store available")
		}

		remotes, err := st.ListRemotes(ctx)
		if err != nil {
			if jsonOutput {
				_ = outputJSONError(err, "remote_list_failed")
			} else {
				fmt.Fprintf(os.Stderr, "Error listing remotes: %v\n", err)
			}
			return SilentExit()
		}

		if jsonOutput {
			if err := outputJSON(formatDoltRemoteListJSON(remotes)); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			}
			return nil
		}

		if len(remotes) == 0 {
			fmt.Println("No remotes configured.")
			return nil
		}

		for _, r := range remotes {
			if r.Ref != "" {
				fmt.Printf("%-20s %s (ref %s)\n", r.Name, r.URL, r.Ref)
				continue
			}
			fmt.Printf("%-20s %s\n", r.Name, r.URL)
		}
		return nil
	},
}

type doltRemoteListJSON struct {
	Name   string `json:"name"`
	URL    string `json:"url"`
	Ref    string `json:"ref,omitempty"`
	SQLURL string `json:"sql_url,omitempty"`
	CLIURL string `json:"cli_url,omitempty"`
	Status string `json:"status"`
}

func formatDoltRemoteListJSON(remotes []storage.RemoteInfo) []doltRemoteListJSON {
	out := make([]doltRemoteListJSON, 0, len(remotes))
	for _, r := range remotes {
		out = append(out, doltRemoteListJSON{
			Name:   r.Name,
			URL:    r.URL,
			Ref:    r.Ref,
			SQLURL: r.URL,
			Status: "ok",
		})
	}
	return out
}

var doltRemoteRemoveCmd = &cobra.Command{
	Use:           "remove <name>",
	Short:         "Remove a Dolt remote",
	SilenceUsage:  true,
	SilenceErrors: true,
	Args:          cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := context.Background()
		name := args[0]

		if usesProxiedServer() {
			return runDoltRemoteRemoveProxied(ctx, name)
		}

		st := getStore()
		if st == nil {
			return HandleError("no store available")
		}

		if err := st.RemoveRemote(ctx, name); err != nil {
			if jsonOutput {
				_ = outputJSONError(err, "remote_remove_failed")
			} else {
				fmt.Fprintf(os.Stderr, "Error removing remote: %v\n", err)
			}
			return SilentExit()
		}

		if name == "origin" {
			clearOriginSyncConfig()
		}

		if jsonOutput {
			if err := outputJSON(map[string]interface{}{
				"name":    name,
				"removed": true,
			}); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			}
		} else {
			fmt.Printf("Removed remote %q\n", name)
		}
		return nil
	},
}

// isTimeoutError checks if an error is a context deadline exceeded or timeout.
func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if err == context.DeadlineExceeded {
		return true
	}
	// Check for net.Error timeout (covers TCP and MySQL driver timeouts)
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	// Also catch wrapped context.DeadlineExceeded
	return errors.Is(err, context.DeadlineExceeded)
}

func init() {
	doltSetCmd.Flags().Bool("update-config", false, "Also write to config.yaml for team-wide defaults")
	doltStartCmd.Flags().Bool("force", false, "Start even when dolt.auto-start is off and this would create a new, empty Dolt database")
	doltStopCmd.Flags().Bool("force", false, "Force stop (proxied recovery still requires a bd/dolt executable match)")
	doltPushCmd.Flags().Bool("force", false, "Force push (overwrite remote changes)")
	doltPushCmd.Flags().String("remote", "", "Push to a specific named remote instead of the default")
	doltPushCmd.Flags().BoolP("yes", "y", false, "Consent to adopting a Dolt remote derived from git origin when none is configured")
	doltPushCmd.Flags().Bool("no-adopt", false, "Never derive a Dolt remote from git origin (also BD_NO_REMOTE_ADOPT=1)")
	doltPullCmd.Flags().String("remote", "", "Pull from a specific named remote instead of the default")
	doltPullCmd.Flags().String("strategy", "", "Conflict resolution strategy for conflicts the auto-resolver declines: 'ours' or 'theirs' (embedded storage only, #4992)")
	doltCommitCmd.Flags().StringP("message", "m", "", "Commit message (default: auto-generated)")
	doltCleanDatabasesCmd.Flags().Bool("dry-run", false, "Show what would be dropped without dropping")
	doltCleanDatabasesCmd.Flags().Bool("purge-dropped", false, "After dropping, also run CALL DOLT_PURGE_DROPPED_DATABASES() — server-global and irreversible, see --help")
	doltRemoteAddCmd.Flags().Bool("allow-git-origin", false, "Allow adding a Dolt remote whose URL matches the git origin (proceed with a warning instead of aborting)")
	doltRemoteAddCmd.Flags().String("ref", "", "Full git ref (refs/...) that holds the Dolt data on a git-backed remote; default refs/dolt/data. Saved as sync.remote-ref for origin")
	doltRemoteAddCmd.Flags().BoolP("yes", "y", false, "Replace an existing remote without prompting (required without a terminal when the ref changes)")
	doltRemoteResetDataCmd.Flags().BoolVarP(&doltRemoteResetDataYes, "yes", "y", false, "Skip the confirmation prompt (required in non-interactive use)")
	doltRemoteCmd.AddCommand(doltRemoteAddCmd)
	doltRemoteCmd.AddCommand(doltRemoteListCmd)
	doltRemoteCmd.AddCommand(doltRemoteRemoveCmd)
	doltRemoteCmd.AddCommand(doltRemoteResetDataCmd)
	doltCmd.AddCommand(doltShowCmd)
	doltCmd.AddCommand(doltSetCmd)
	doltCmd.AddCommand(doltTestCmd)
	doltCmd.AddCommand(doltCommitCmd)
	doltCmd.AddCommand(doltPushCmd)
	doltCmd.AddCommand(doltPullCmd)
	doltCmd.AddCommand(doltStartCmd)
	doltCmd.AddCommand(doltStopCmd)
	doltCmd.AddCommand(doltStatusCmd)
	doltCmd.AddCommand(doltKillallCmd)
	doltCmd.AddCommand(doltCleanDatabasesCmd)
	doltCmd.AddCommand(doltRemoteCmd)
	rootCmd.AddCommand(doltCmd)
}

func selectedDoltBeadsDir() string {
	beadsDir := ""
	if os.Getenv("BEADS_DIR") != "" {
		beadsDir = beads.FindBeadsDir()
	}
	if beadsDir == "" {
		beadsDir = selectedNoDBBeadsDir(nil)
	}
	if beadsDir == "" {
		return ""
	}
	prepareSelectedNoDBContext(beadsDir)
	return beadsDir
}

// resolveDoltShowRemotes returns remotes for `bd dolt show`.
// `show` is a no-store diagnostic command, so getStore() is usually nil and
// ListRemotes is unavailable. Fall back to on-disk repo_state.json (same
// source as the remote-migrate gate) so remotes match `bd dolt remote list`
// (GH#4619).
//
// The physical root is resolved through the same mode-aware path selection
// used by store opening; a repo in one mode must not surface stale remotes
// persisted under another mode's data directory. Within that root, the active
// database directory is checked before the root-level cold-start layout. The
// first repo_state.json found on disk is authoritative: an empty
// remotes list there means "no remotes", not "keep looking" — this stops
// an authoritative-but-empty active database from falling through to a
// stale candidate. A corrupt or unreadable repo_state.json is surfaced as a
// warning rather than silently rendered as "(none)".
//
// Two known limits of that delegation, both narrower than the stale-mode leak
// it removes:
//
//   - show/open parity does NOT hold for a workspace with no metadata.json.
//     ResolvePhysicalRoots' discovery fallback picks the mode from what is on
//     disk (embeddeddolt/, else dolt/), while the CLI open path additionally
//     promotes a nil config to server mode via the
//     `cfg == nil && configfile.DefaultConfig().IsDoltServerMode()` rescue in
//     main.go (BEADS_DOLT_SERVER_MODE=1 / config.yaml dolt.mode). So a
//     workspace with no metadata.json, that env set, and a leftover
//     embeddeddolt/ tree reports the embedded root's remotes under a
//     server-mode header. Mirroring the rescue inside the resolver is the real
//     fix but changes every ResolvePhysicalRoots caller, so it is a follow-up
//     rather than part of this command's fix.
//   - a remote-host server workspace has no local root to read, so this
//     returns nil and `bd dolt show` renders "(none)". Read that as "not
//     locally knowable" rather than "no remotes configured"; `bd dolt remote
//     list` against the server is the authoritative answer.
func resolveDoltShowRemotes(beadsDir string, cfg *configfile.Config) []storage.RemoteInfo {
	ctx := context.Background()
	if st := getStore(); st != nil {
		if remotes, err := st.ListRemotes(ctx); err == nil && len(remotes) > 0 {
			return remotes
		}
	}
	dbName := ""
	if cfg != nil {
		dbName = cfg.GetDoltDatabase()
	}
	physical, err := doltserver.ResolvePhysicalRoots(beadsDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s\n", ui.RenderWarn(fmt.Sprintf("could not resolve Dolt data directory: %v", err)))
		return nil
	}
	if physical.RemoteBackend || len(physical.Roots) == 0 {
		return nil
	}

	// Every ResolvePhysicalRoots branch appends exactly one root today; Roots
	// is a slice because other callers (beads.OpenGated) union several.
	// Revisit this if the resolver ever does that here, or the extra
	// candidates would vanish without a trace.
	root := physical.Roots[0]
	var candidates []string
	if dbName != "" {
		candidates = append(candidates, filepath.Join(root, dbName))
	}
	candidates = append(candidates, root)
	for _, dir := range candidates {
		if dir == "" {
			continue
		}
		statePath := filepath.Join(dir, ".dolt", "repo_state.json")
		if _, err := os.Stat(statePath); err != nil {
			// No dolt repo state at this candidate; try the next
			// mode-appropriate candidate.
			continue
		}
		remotes, err := doltutil.PersistedRemotes(dir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s\n", ui.RenderWarn(fmt.Sprintf("could not read remotes from %s: %v", statePath, err)))
			return nil
		}
		// repo_state.json exists at this candidate: its remotes (even if
		// empty) are authoritative for the active mode.
		return remotes
	}
	return nil
}

func showDoltConfig(testConnection bool) error {
	beadsDir := selectedDoltBeadsDir()
	if beadsDir == "" {
		return HandleErrorWithHint(activeWorkspaceNotFoundError(), diagHint())
	}

	// A historical SQLite workspace is refused before configfile.Load, which
	// would first migrate a legacy config.json.
	if err := checkDiscoveredForOpen(beadsDir); err != nil {
		return handleWorkspaceGuardError(err)
	}
	cfg, err := configfile.Load(beadsDir)
	if err != nil {
		return HandleError("loading config: %v", err)
	}
	if cfg == nil {
		cfg = configfile.DefaultConfig()
	}
	if err := validateConfiguredBackend(cfg, beadsDir); err != nil {
		return HandleError("%v", err)
	}

	backend := cfg.GetBackend()
	embedded := !usesSQLServer()

	// The endpoint the store dials (doltserver.ResolveEndpoint): its port
	// rule, the legacy BEADS_DOLT_PORT included, which DefaultConfig leaves
	// out, and its socket. They are shown, and the connection test probes
	// the server over the store's transport (doltserver.Endpoint.Probe).
	showEP := doltserver.ResolveEndpoint(beadsDir, cfg)
	showHost := cfg.GetDoltServerHost()
	showPort := showEP.Port
	embeddedDataDir := filepath.Join(beadsDir, "embeddeddolt")

	if jsonOutput {
		result := map[string]interface{}{
			"backend": backend,
		}
		if backend == configfile.BackendDolt {
			result["database"] = cfg.GetDoltDatabase()
			result["embedded"] = embedded
			if embedded {
				result["data_dir"] = embeddedDataDir
			} else {
				result["host"] = showHost
				result["port"] = showPort
				if showEP.Socket != "" {
					result["socket"] = showEP.Socket
				}
				result["user"] = cfg.GetDoltServerUser()
				result["tls"] = cfg.GetDoltServerTLS()
				result["shared_server"] = doltserver.IsSharedServerMode()
				if testConnection {
					result["connection_ok"] = showEP.Probe(serverDialTimeout) == nil
				}
			}
		}
		if err := outputJSON(result); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		return nil
	}

	if backend != configfile.BackendDolt {
		fmt.Printf("Backend: %s\n", backend)
		return nil
	}

	fmt.Println("Dolt Configuration")
	fmt.Println("==================")
	fmt.Printf("  Database: %s\n", remedy.PrintedValue(cfg.GetDoltDatabase()))
	if embedded {
		fmt.Println("  Mode:     embedded (in-process Dolt engine)")
		fmt.Printf("  Data:     %s\n", remedy.PrintedValue(embeddedDataDir))
	} else {
		fmt.Printf("  Host:     %s\n", remedy.PrintedValue(showHost))
		fmt.Printf("  Port:     %d\n", showPort)
		if showEP.Socket != "" {
			fmt.Printf("  Socket:   %s\n", remedy.PrintedValue("unix:"+showEP.Socket))
		}
		fmt.Printf("  User:     %s\n", remedy.PrintedValue(cfg.GetDoltServerUser()))
		fmt.Printf("  TLS:      %t\n", cfg.GetDoltServerTLS())
		if doltserver.IsSharedServerMode() {
			fmt.Println("  Mode:     shared server")
			if sharedDir, err := doltserver.SharedServerDir(); err == nil {
				fmt.Printf("  Server:   %s\n", sharedDir)
			}
		} else {
			fmt.Println("  Mode:     per-project")
		}

		if testConnection {
			fmt.Println()
			printDoltShowConnection(showEP)
		}
	}

	fmt.Println("\nRemotes:")
	remotes := resolveDoltShowRemotes(beadsDir, cfg)
	if len(remotes) == 0 {
		fmt.Println("  (none)")
	} else {
		for _, r := range remotes {
			fmt.Printf("  %-16s %s\n", r.Name, r.URL)
		}
	}

	printDoltShowConfigSources(os.Stdout)
	return nil
}

// printDoltShowConnection prints bd dolt show's check of ep, the server the
// store dials: for a server bd does not run with no port resolved and no
// socket, the advice to pin the port, with no dial of port 0; else whether
// the server answered over the store's transport, a live unix socket first,
// else TCP (doltserver.Endpoint.Probe). Over TCP alone a socket-only server
// was probed at host:0 and reported not reachable.
func printDoltShowConnection(ep doltserver.Endpoint) {
	switch advice := unresolvedServerPortAdvice(ep.Host, ep.Port); {
	case advice != "" && !ep.Dialable():
		fmt.Printf("  %s\n  %s\n", ui.RenderWarn("✗ No Dolt server port configured"), advice)
	case ep.Probe(serverDialTimeout) == nil:
		fmt.Printf("  %s\n", ui.RenderPass("✓ Server connection OK"))
	default:
		fmt.Printf("  %s\n", ui.RenderWarn("✗ Server not reachable"))
	}
}

// printDoltShowConfigSources renders doltserver.PortSourceLabels(), the same
// slice DefaultConfig resolves against, then doltserver.LegacyPortEnvLabel,
// the rule the port shown (the store's, DialConfig's) adds to it, so this list
// can't drift from actual resolution behavior (GH#4511).
func printDoltShowConfigSources(w io.Writer) {
	fmt.Fprintln(w, "\nConfig sources for server port (priority order):")
	for i, label := range doltserver.PortSourceLabels() {
		fmt.Fprintf(w, "  %d. %s\n", i+1, label)
	}
	fmt.Fprintf(w, "  Also: %s\n", doltserver.LegacyPortEnvLabel)
}

func setDoltConfig(key, value string, updateConfig bool) error {
	beadsDir := selectedDoltBeadsDir()
	if beadsDir == "" {
		return HandleErrorWithHint(activeWorkspaceNotFoundError(), diagHint())
	}

	cfg, err := loadDoltBackendConfig(beadsDir)
	if err != nil {
		return HandleError("%v", err)
	}

	var yamlKey string

	switch key {
	case "mode":
		// Mode will be configurable again when embedded Dolt support returns.
		// For now, server mode is required (embedded driver not yet re-integrated).
		return HandleError("mode is not yet configurable; embedded mode is coming soon")

	case "database":
		if value == "" {
			return HandleError("database name cannot be empty")
		}
		cfg.DoltDatabase = value
		yamlKey = "dolt.database"

	case "host":
		if value == "" {
			return HandleError("host cannot be empty")
		}
		cfg.DoltServerHost = value
		yamlKey = "dolt.host"

	case "port":
		port, err := strconv.Atoi(value)
		if err != nil || port <= 0 || port > 65535 {
			return HandleError("port must be a valid port number (1-65535)")
		}
		cfg.DoltServerPort = port
		yamlKey = "dolt.port"

	case "socket":
		// Empty value clears the socket (reverts to TCP host/port).
		cfg.DoltServerSocket = value
		yamlKey = "dolt.socket"

	case "user":
		if value == "" {
			return HandleError("user cannot be empty")
		}
		cfg.DoltServerUser = value
		yamlKey = "dolt.user"

	case "data-dir":
		// GH#2438: In server mode, data-dir has no effect on which database
		// the server connects to. Setting it silently switches the local
		// resolution path without affecting the running server, causing
		// commands to operate on the wrong (often empty) database.
		if value != "" && cfg.IsDoltServerMode() {
			fmt.Fprintf(os.Stderr, "Error: setting data-dir in server mode is not supported (GH#2438).\n")
			fmt.Fprintf(os.Stderr, "In server mode, the database is determined by the 'database' config key,\n")
			fmt.Fprintf(os.Stderr, "not the local data directory. Setting data-dir would silently disconnect\n")
			fmt.Fprintf(os.Stderr, "from the configured database '%s'.\n", remedy.PrintedValue(cfg.GetDoltDatabase()))
			fmt.Fprintf(os.Stderr, "\nTo change which database to use:\n")
			fmt.Fprintf(os.Stderr, "  bd dolt set database <name>\n")
			return SilentExit()
		}
		if value == "" {
			// Allow clearing the custom data dir (revert to default .beads/dolt)
			cfg.DoltDataDir = ""
		} else {
			if !filepath.IsAbs(value) {
				return HandleError("data-dir must be an absolute path")
			}
			cfg.DoltDataDir = value
			// Absolute paths are machine-specific and won't be persisted to
			// metadata.json (which is committed to git). Use the env var for
			// persistence across sessions. (GH#2251)
			fmt.Fprintf(os.Stderr, "Note: absolute paths are not saved to metadata.json (it propagates via git).\n")
			fmt.Fprintf(os.Stderr, "For persistence, add to your shell profile:\n")
			fmt.Fprintf(os.Stderr, "  export BEADS_DOLT_DATA_DIR=%s\n", value)
		}
		yamlKey = "dolt.data-dir"

	case "shared-server":
		lower := strings.ToLower(value)
		if lower != "true" && lower != "false" {
			return HandleError("shared-server must be 'true' or 'false'")
		}
		// shared-server is yaml-only (not stored in metadata.json)
		if err := config.SetYamlConfig("dolt.shared-server", lower); err != nil {
			return HandleError("setting shared-server: %v", err)
		}
		if jsonOutput {
			if err := outputJSON(map[string]interface{}{
				"key":      "shared-server",
				"value":    lower,
				"location": "config.yaml",
			}); err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			}
			return nil
		}
		if lower == "true" {
			fmt.Println("Shared server mode enabled.")
			fmt.Println("All projects will use a single Dolt server at ~/.beads/shared-server/.")
			fmt.Println("Each project's data remains isolated in its own database.")
		} else {
			fmt.Println("Shared server mode disabled. Each project will use its own Dolt server.")
		}
		return nil

	default:
		fmt.Fprintf(os.Stderr, "Error: unknown key '%s'\n", key)
		fmt.Fprintf(os.Stderr, "Valid keys: database, host, port, socket, user, data-dir, shared-server\n")
		return SilentExit()
	}

	// Audit log: record who changed what
	logDoltConfigChange(beadsDir, key, value)

	// Save to metadata.json
	if err := cfg.Save(beadsDir); err != nil {
		return HandleError("saving config: %v", err)
	}

	if jsonOutput {
		result := map[string]interface{}{
			"key":      key,
			"value":    value,
			"location": "metadata.json",
		}
		if updateConfig {
			result["config_yaml_updated"] = true
		}
		if err := outputJSON(result); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		return nil
	}

	fmt.Printf("Set %s = %s (in metadata.json)\n", key, value)

	// Also update config.yaml if requested
	if updateConfig && yamlKey != "" {
		if err := config.SetYamlConfig(yamlKey, value); err != nil {
			fmt.Printf("%s\n", ui.RenderWarn(fmt.Sprintf("Warning: failed to update config.yaml: %v", err)))
		} else {
			fmt.Printf("Set %s = %s (in config.yaml)\n", yamlKey, value)
		}
	}
	return nil
}

func testDoltConnection() error {
	beadsDir := selectedDoltBeadsDir()
	if beadsDir == "" {
		return HandleErrorWithHint(activeWorkspaceNotFoundError(), diagHint())
	}

	cfg, err := loadDoltBackendConfig(beadsDir)
	if err != nil {
		return HandleError("%v", err)
	}

	host := cfg.GetDoltServerHost()
	dc := doltserver.DialConfig(beadsDir)
	port := dc.Port
	addr := doltutil.ServerAddr(host, port)
	unresolvedAdvice := unresolvedServerPortAdvice(host, port)

	if jsonOutput {
		ok := unresolvedAdvice == "" && testServerConnection(host, port)
		if err := outputJSON(map[string]interface{}{
			"host":          host,
			"port":          port,
			"connection_ok": ok,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		if !ok {
			return SilentExit()
		}
		return nil
	}

	if unresolvedAdvice != "" {
		fmt.Printf("%s\n", ui.RenderWarn("✗ No Dolt server port configured"))
		fmt.Println("\n" + unresolvedAdvice)
		return SilentExit()
	}

	fmt.Printf("Testing connection to %s...\n", remedy.PrintedValue(addr))

	if testServerConnection(host, port) {
		fmt.Printf("%s\n", ui.RenderPass("✓ Connection successful"))
	} else {
		fmt.Printf("%s\n", ui.RenderWarn("✗ Connection failed"))
		fmt.Println("\n" + unreachableServerAdvice(beadsDir, host, dc))
		return SilentExit()
	}

	// Test remote connectivity
	st := getStore()
	if st == nil {
		return nil
	}
	ctx := context.Background()
	remotes, err := st.ListRemotes(ctx)
	if err != nil || len(remotes) == 0 {
		return nil
	}
	fmt.Println("\nRemote connectivity:")
	for _, r := range remotes {
		if doltutil.IsSSHURL(r.URL) {
			// Test SSH connectivity by parsing host from URL
			sshHost := extractSSHHost(r.URL)
			if sshHost != "" {
				fmt.Printf("  %s (%s)... ", r.Name, r.URL)
				if testSSHConnectivity(sshHost) {
					fmt.Printf("%s\n", ui.RenderPass("✓ reachable"))
				} else {
					fmt.Printf("%s\n", ui.RenderWarn("✗ unreachable"))
				}
			}
		} else if strings.HasPrefix(r.URL, "https://") || strings.HasPrefix(r.URL, "http://") {
			fmt.Printf("  %s (%s)... ", r.Name, r.URL)
			if testHTTPConnectivity(r.URL) {
				fmt.Printf("%s\n", ui.RenderPass("✓ reachable"))
			} else {
				fmt.Printf("%s\n", ui.RenderWarn("✗ unreachable"))
			}
		} else {
			fmt.Printf("  %s (%s)... skipped (no connectivity test for this scheme)\n", r.Name, r.URL)
		}
	}
	return nil
}

// serverDialTimeout controls the TCP dial timeout for server connection tests.
// Tests may reduce this to avoid slow unreachable-host hangs in CI.
var serverDialTimeout = 3 * time.Second

func testServerConnection(host string, port int) bool {
	addr := doltutil.ServerAddr(host, port)

	_, err := doltserver.ProbeSQLServer("tcp", addr, serverDialTimeout)
	return err == nil
}

// extractSSHHost extracts the hostname from an SSH URL for connectivity testing.
func extractSSHHost(url string) string {
	// git+ssh://git@github.com/org/repo.git → github.com
	// ssh://git@github.com/org/repo.git → github.com
	// git@github.com:org/repo.git → github.com
	url = strings.TrimPrefix(url, "git+ssh://")
	url = strings.TrimPrefix(url, "ssh://")
	if idx := strings.Index(url, "@"); idx >= 0 {
		url = url[idx+1:]
	}
	// Handle colon-separated (git@host:path) or slash-separated (ssh://host/path)
	if idx := strings.Index(url, ":"); idx >= 0 && !strings.Contains(url[:idx], "/") {
		return url[:idx]
	}
	if idx := strings.Index(url, "/"); idx >= 0 {
		return url[:idx]
	}
	return url
}

// testSSHConnectivity tests if an SSH host is reachable on port 22.
// Bare dial+close (no doltserver.ProbeSQLServer): SSH, not MySQL — there is
// no handshake greeting to drain here.
func testSSHConnectivity(host string) bool {
	// #nosec G704 -- host is extractSSHHost(r.URL) over the remotes this repo's
	// own store returns, i.e. operator-configured local state, not request data.
	// The probe dials and immediately closes: nothing is sent and no response is
	// read, so there is no forgeable request. gosec only reaches this call after
	// this PR routed config discovery through env-derived paths; its taint
	// analysis is not field-sensitive, so one env-derived path marks the whole
	// store value tainted and every URL read back off it inherits that.
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, "22"), 5*time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// httpURLToTCPAddr extracts a TCP dial address (host:port) from an HTTP(S) URL.
// Handles IPv6 addresses correctly (e.g., https://[::1]:8080/path).
func httpURLToTCPAddr(url string) string {
	host := url
	host = strings.TrimPrefix(host, "https://")
	host = strings.TrimPrefix(host, "http://")
	if idx := strings.Index(host, "/"); idx >= 0 {
		host = host[:idx]
	}
	defaultPort := "443"
	if strings.HasPrefix(url, "http://") {
		defaultPort = "80"
	}
	// Use net.SplitHostPort to correctly handle IPv6 addresses (which
	// contain colons that would otherwise be confused with host:port).
	if h, p, err := net.SplitHostPort(host); err == nil {
		return net.JoinHostPort(h, p)
	}
	// No port in host string. Strip IPv6 brackets if present so
	// JoinHostPort can re-add them correctly.
	h := strings.TrimPrefix(host, "[")
	h = strings.TrimSuffix(h, "]")
	return net.JoinHostPort(h, defaultPort)
}

// testHTTPConnectivity tests if an HTTP(S) URL is reachable via TCP.
// Bare dial+close (no doltserver.ProbeSQLServer): HTTP(S), not MySQL — there
// is no handshake greeting to drain here.
func testHTTPConnectivity(url string) bool {
	addr := httpURLToTCPAddr(url)
	// #nosec G704 -- same probe shape and same taint path as testSSHConnectivity
	// above: url is a remote URL from this repo's own store, and the dial is
	// closed without sending or reading anything.
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// openDoltServerConnection opens a direct MySQL connection to the Dolt server
// using config from the beads directory. This bypasses getStore() which isn't
// initialized for dolt subcommands (beads-9vt). Connects without selecting a
// database so callers can operate on all databases (SHOW DATABASES, DROP DATABASE).
//
// It refuses a server older than doltversion.RequiredMin before returning
// the connection, so bd dolt clean-databases drops and purges nothing on it,
// as every store open refuses one before it reads or writes. bd doctor --fix
// does not connect through here: it stays usable against such a server so
// it can still diagnose and repair (see doctor/fix.openFixDB).
func openDoltServerConnection() (*sql.DB, func(), error) {
	db, _, cleanup, err := openDoltServerConnectionAt()
	return db, cleanup, err
}

// openDoltServerConnectionAt is openDoltServerConnection, and also names the
// server it reached for a message: unix:<socket> when it dialed the
// workspace's socket, else host:port, through the remedy printer.
//
// It dials over the store's transport: a live unix socket first, else TCP at
// host:port (doltserver.SocketTransport). Beside a live socket, TCP alone
// would reach whatever listens at the port, which can be another server
// holding a database of the same name: a drop there removes the wrong
// project's data. A socket is an address of its own, so a workspace whose
// server only a socket names is dialed there rather than refused for want of
// a port.
func openDoltServerConnectionAt() (*sql.DB, string, func(), error) {
	beadsDir := selectedDoltBeadsDir()
	if beadsDir == "" {
		return nil, "", nil, HandleErrorWithHint(activeWorkspaceNotFoundError(), diagHint())
	}

	cfg, err := loadDoltBackendConfig(beadsDir)
	if err != nil {
		return nil, "", nil, HandleError("%v", err)
	}

	host := cfg.GetDoltServerHost()
	dc := doltserver.DialConfig(beadsDir)
	port := dc.Port
	configuredSocket := cfg.GetDoltServerSocket()
	if configuredSocket == "" {
		if advice := unresolvedServerPortAdvice(host, port); advice != "" {
			fmt.Fprintf(os.Stderr, "Error: no Dolt server port configured; %s\n", advice)
			return nil, "", nil, SilentExit()
		}
	}
	user := cfg.GetDoltServerUser()
	password := os.Getenv("BEADS_DOLT_PASSWORD")
	if password != "" {
		// Refuse to send BEADS_DOLT_PASSWORD to a shared-config host the
		// workspace never pinned, as the store's open does (GH#7886).
		if err := doltserver.CheckEndpointTrust(beadsDir, cfg, host, port, configuredSocket); err != nil {
			return nil, "", nil, HandleError("%v", err)
		}
	}

	socket := doltserver.SocketTransport(configuredSocket, host, port, 500*time.Millisecond)
	location := doltutil.PrintedServerAddr(host, port)
	if socket != "" {
		location = remedy.PrintedValue("unix:" + socket)
	}
	connStr := doltutil.ServerDSN{
		Socket:   socket,
		Host:     host,
		Port:     port,
		User:     user,
		Password: password,
		TLS:      cfg.GetDoltServerTLS(),
	}.String()

	db, err := sql.Open("mysql", connStr)
	if err != nil {
		return nil, "", nil, HandleError("connecting to Dolt server: %v", err)
	}

	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(30 * time.Second)

	// Verify connectivity
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		fmt.Fprintf(os.Stderr, "Error: cannot reach Dolt server at %s: %v\n", location, remedy.PrintedError(err))
		if socket != "" {
			fmt.Fprintln(os.Stderr, "Verify the Dolt server is running and listening on that unix socket.")
		} else {
			fmt.Fprintln(os.Stderr, unreachableServerAdvice(beadsDir, host, dc))
		}
		return nil, "", nil, SilentExit()
	}

	subject := "dolt sql-server at " + location
	if err := doltversion.CheckServer(ctx, db, subject, func(err error) {
		debug.Logf("dolt: could not determine the version of %s; not checking it against the required minimum %s: %v\n",
			subject, doltversion.RequiredMin, remedy.PrintedError(err))
	}); err != nil {
		_ = db.Close()
		return nil, "", nil, HandleError("%s", err.Error())
	}

	return db, location, func() { _ = db.Close() }, nil
}

// unreachableServerAdvice is what to do about a Dolt server at host and dc's
// port that did not answer: the remote-host advice for a host on another
// machine or at the IPv6 loopback (`bd dolt start` refuses both), the
// externally managed advice when a setting naming the port declares the
// server so (bd starts no server there, and `bd dolt start` would start its
// own on that port), else `bd dolt start`.
func unreachableServerAdvice(beadsDir, host string, dc *doltserver.Config) string {
	if advice := doltserver.UnreachableEndpointAdvice(beadsDir, host, dc.Port, dc.PortSource); advice != "" {
		return advice
	}
	return "Start the server with: bd dolt start"
}

// unresolvedServerPortAdvice is the advice for a Dolt server at host that bd
// does not run, at the IPv6 loopback or on another machine, when no port
// source resolved a port for it (port 0), or "" otherwise. No bd command
// starts, and so resolves a port for, such a server, so there is no address
// to dial until the port is pinned. Callers print this advice instead of
// dialing port 0; the store refuses to open with the same advice. A unix
// socket is an address the store dials at any host, so a caller that dials
// the store's transport (bd dolt status, bd dolt show) probes a configured
// socket instead.
func unresolvedServerPortAdvice(host string, port int) string {
	if port != 0 {
		return ""
	}
	return doltserver.UnresolvedPortAdvice(host)
}

// doltServerPidFile returns the path to the PID file for the managed dolt server.
// logDoltConfigChange appends an audit entry to .beads/dolt-config.log.
// Includes the beadsDir path for debugging worktree config pollution (bd-la2cl).
func logDoltConfigChange(beadsDir, key, value string) {
	logPath := filepath.Join(beadsDir, "dolt-config.log")
	actor := os.Getenv("BEADS_ACTOR")
	if actor == "" {
		actor = os.Getenv("BD_ACTOR") // deprecated fallback
	}
	if actor == "" {
		actor = "unknown"
	}
	entry := fmt.Sprintf("%s actor=%s key=%s value=%s beads_dir=%s\n",
		time.Now().UTC().Format(time.RFC3339), actor, key, value, beadsDir)
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return // best effort
	}
	defer f.Close()
	_, _ = f.WriteString(entry)
}
