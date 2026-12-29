package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/metrics"
)

// initSafetyHelpCmd documents the init flag surface and the destroy-token
// format. Its contents are the authoritative runtime reference for the
// error-message-no-echo invariant: refusal texts point here rather than
// constructing copy-pasteable destructive invocations. See
// engdocs/adr/0002-init-safety-invariants.md.
var initSafetyHelpCmd = &cobra.Command{
	Use:   "init-safety",
	Short: "Explain bd init flag semantics and the destroy-token format",
	Long: `bd init flag safety contract.

Every bd init invocation resolves project_id from exactly one explicitly
named source (local reinit, remote adoption, or a fresh mint). When the
source is ambiguous, bd init refuses.

FLAG SURFACE

  bd init                       Mint a new identity. Bootstraps from
                                --remote or sync.remote if it has
                                refs/dolt/data (or sync.remote-ref, when
                                set). A remote derived from git origin
                                with Dolt data on that ref is adopted
                                only with consent: bd init asks once, and
                                refuses (exit 1) when it cannot ask.

  bd init --yes                 Consent to adopting git origin's Dolt
                                history. --non-interactive and --json are
                                never consent.

  bd init --no-adopt            Never derive a remote from git origin: no
                                probe, no clone, no remote wiring. Also
                                BD_NO_REMOTE_ADOPT=1. Wins over --yes.

  bd init --reinit-local        Re-initialize local .beads/ over existing
                                local data. Does NOT authorize discarding
                                remote history. If origin has Dolt data
                                this will refuse — pair with
                                --discard-remote to override. Nor does it
                                authorize recreating a missing server-mode
                                database; that takes --recreate-missing.

  bd init --reinit-local \      Discard the remote's Dolt history and
      --discard-remote          replace it with the local reinit. First
                                bd dolt push after this will be a
                                history-replacing force-push.

  bd init --force               Deprecated alias for --reinit-local, with
                                the same limits. Kept working for ≥2
                                releases.

  bd init --recreate-missing    Authorize creating a fresh, empty database
                                when this project's configured server-mode
                                database is missing or unreachable. Opt-in
                                per invocation only: never implied by
                                --force/--reinit-local, config, or env.
                                Without it, bd init REFUSES rather than
                                silently recreating a lost database as
                                empty (be-5up5). First rule out a stopped
                                server or a wrong port or data dir, and
                                restore if you can; the playbook is
                                init-missing-server-db in
                                docs/recovery/init-safety.md. Only when
                                nothing is recoverable:

                                  bd init --recreate-missing --prefix <prefix>

  bd init --reinit-local \      Repoint the workspace to another
      --database <name>         database (or --server-host/--server-port
                                naming another server). The destroy
                                confirmation counts the issues in the
                                database the workspace is configured for:
                                its recorded name, not the target or an
                                exported BEADS_DOLT_SERVER_DATABASE, at
                                the endpoint its commands dial. A
                                configured database that exists but
                                cannot be read refuses the repoint
                                outright. See init-repoint in
                                docs/recovery/init-safety.md.

  bd init --from-jsonl          Import from configured import.path. If
                                origin has Dolt data, this refuses unless
                                --discard-remote authorizes replacing that
                                remote history.

ADOPTING A REMOTE

  If you want to use the remote's existing history, use:

      bd bootstrap

  or, for git origin, bd init --yes. bd init will automatically suggest
  these when a remote is detected.

DESTROY-TOKEN (non-interactive only)

  When running with no TTY (CI, agents, piped input), a destructive
  re-init requires an explicit --destroy-token value. That covers both
  --discard-remote and --reinit-local over existing issues. The token
  format is:

      DESTROY-<issue-prefix>

  For example, if your issue prefix is "bd", the token is "DESTROY-bd":

      bd init --reinit-local --discard-remote --destroy-token=DESTROY-bd

  In interactive (TTY) mode you confirm via a typed prompt instead. The
  token is not echoed by bd's runtime error messages — this is a
  deliberate guard against pattern-matched one-liners (see
  engdocs/adr/0002-init-safety-invariants.md).

EXIT CODES

  1     refused: git origin has Dolt history and adoption was declined,
        or not consented to with --yes where bd init cannot ask
  10    refused: remote has Dolt history and you selected local history
        without --discard-remote
  11    refused: existing local data and you declined the destroy confirm
        (interactive mode only)
  12    refused: destructive re-init (--discard-remote, or --reinit-local
        over existing issues) without a valid --destroy-token
        (non-interactive mode); also returned when the interactive
        --discard-remote typed-token confirmation is declined
  15    refused: run directly in your home directory, which is not itself
        a git repository, with no BEADS_DIR named by the caller

RECOVERY

  If you hit a refusal, see docs/recovery/init-safety.md for step-by-step recovery
  playbooks for each exit code.

RE-CLONE GOTCHAS

  Setting a damaged or superseded database directory aside by hand, or
  relying on a fresh clone right away? Two gotchas from live recovery:

  Crash-loop: a set-aside store left INSIDE data_dir makes the sql-server
  treat it as a database and crash-loop with "root hash doesn't exist:
  <hash>". Move it OUTSIDE data_dir instead.

  Missing tables: a fresh clone lacks clone-local tables (leases, wisps,
  events, ...) until you run "bd migrate schema" (no --force). You'll see
  "table not found: leases" until then; "Schema already at v<N>" after
  running it is expected, not an error.

  See docs/recovery/init-safety.md#re-clone-gotchas for full detail.
`,
	Run: func(cmd *cobra.Command, _ []string) {
		evt := metrics.NewCommandEvent("init-safety")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		fmt.Print(cmd.Long)
	},
}

func init() {
	rootCmd.AddCommand(initSafetyHelpCmd)
}
