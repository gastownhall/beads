package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	bdhttp "github.com/steveyegge/beads/backend/http"
	"github.com/steveyegge/beads/cmd/bd/doctor"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/metrics"
)

// Written fresh for OSS beads S6 (no bd-enterprise source copied): richer
// connect flows (interactive login, server discovery, storage-profile
// prompts) are explicitly out of scope for this lift (see DESIGN.txt sec
// 3.1). This is the minimal OSS connect DESIGN.txt asks for: verify a
// server, then record it.

var (
	connectExpectProjectID string
	connectCAFile          string
	connectForce           bool
	connectAllowPlaintext  bool
	connectClear           bool
)

var connectCmd = &cobra.Command{
	Use:     "connect [url]",
	GroupID: "setup",
	Short:   "Attach this workspace to a remote bd serve over HTTP",
	Long: `Attach this workspace to a remote bd serve over HTTP.

bd connect verifies the server first (a handshake: api_version, wire
revision, and — when --expect-project-id is given — workspace identity) and
writes nothing until that succeeds. On success it writes the per-user
activation sidecar (.beads/http_target.json, never git-tracked) and sets this
workspace's metadata.json to backend "http".

A credential, if the server requires one, is never read from a flag or
recorded on disk by this command. It comes from the same ladder every http
request does: the BEADS_HTTP_TOKEN environment variable, then
BEADS_HTTP_TOKEN_COMMAND (a helper that prints a token), then the credentials
file's [host:port] section, then no credential at all — which the tip OSS
server's loopback-trust posture answers legitimately, not as a failure. Both
variables name the server they are for, host[:port]=value (for example
BEADS_HTTP_TOKEN=bd.example.com=<token>); a bare value is refused, since it
would be sent to whatever server the workspace's http_target.json names.

--allow-plaintext lets THIS command's handshake send a credential to a
non-loopback server over plain http. It is not recorded: the sidecar lives in
the workspace, where a repository can ship one, so nothing in it can waive
transport security. Every later command against that server needs
BEADS_HTTP_ALLOW_INSECURE from your shell environment, either scoped to the
server (BEADS_HTTP_ALLOW_INSECURE=bd.example.com:8080, or a bare host for any
port) or =1 for every server. Loopback means localhost, 127.0.0.0/8 and ::1;
0.0.0.0 and [::] are bind addresses, not loopback.

--ca-file must name a file you own outside this workspace and its
repository (and not under /proc or /dev); a CA that cannot meet that is
configured with BEADS_HTTP_CA_FILE instead.

Examples:
  bd connect http://127.0.0.1:8080                         # loopback, no TLS needed
  bd connect https://bd.example.com --expect-project-id p1 # pin workspace identity
  bd connect https://bd.example.com --ca-file ~/bd-ca.pem  # trust only this CA
  bd connect --clear                                       # forget the server, restoring the previous backend
`,
	Args:          cobra.MaximumNArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	// connect is how an http workspace gets its FIRST local state: there is
	// no local database to find yet (none ever exists for this backend), so
	// it opts out of PersistentPreRunE's store init the same way doctor,
	// schema and worktree do, via skipStoreAnnotation rather than editing
	// the central noDbCommands list (see that annotation's own doc comment).
	Annotations: map[string]string{skipStoreAnnotation: "1"},
	RunE: func(cmd *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("connect")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		// connect, like init, is how a workspace gets its FIRST local state:
		// there may be no .beads directory yet anywhere above the CWD, so
		// this resolves the same way init's own target does (BEADS_DIR, then
		// the worktree fallback, then CWD/.beads) rather than
		// beads.GetRepoContextAllowingNoGit(), which answers "no .beads
		// directory found" with a hard error because every OTHER caller of
		// it (bd context, the proxied context route) is read-only and has
		// nothing to create.
		beadsDir := resolveInitBeadsDir()
		if beadsDir == "" {
			return HandleError("cannot resolve a workspace directory for connect (set BEADS_DIR, or run from inside a writable directory)")
		}
		// Admission checked the workspace discovery found, which is not always
		// this one: in a linked worktree with no .beads of its own, discovery
		// passes over a main-checkout .beads that only a legacy config.json
		// declares, and connect still attaches it. Refuse here what admission
		// refuses from that workspace's own contents (a historical SQLite
		// workspace, a removed or unrecognized backend, a legacy Dolt
		// workspace; admitForeignWorkspace), with admission's text and the
		// .beads it refuses, before the handshake dials and before
		// configfile.Load migrates that config.json.
		//
		// --clear is refused too, even for an attach a bd without this check
		// made: it rewrites metadata.json, which this build does not do to a
		// workspace it refuses. Such an attach is undone by hand: delete
		// .beads/http_target.json and restore metadata.json's "backend".
		if _, err := admitForeignWorkspace(beadsDir); err != nil {
			return handleWorkspaceGuardError(fmt.Errorf("%s: %w", beadsDir, err))
		}

		if connectClear {
			if len(args) != 0 {
				return HandleError("connect --clear takes no url argument")
			}
			// Read the sidecar's PreviousBackend BEFORE removing it: it is
			// the backend metadata.json selected right before this
			// workspace connected (bee-ghosttrack CHANGES_REQUESTED on
			// #7288, should-fix 1). A missing sidecar (ErrNotConnected) or
			// any other read failure just means there is nothing to
			// restore, matching the "nothing was configured" case below.
			priorTarget, loadErr := httpclient.LoadTarget(beadsDir)
			removed, err := httpclient.RemoveTarget(beadsDir)
			if err != nil {
				return HandleError("clearing %s: %v", httpclient.TargetFileName, err)
			}
			restoredBackend := ""
			if removed && loadErr == nil && priorTarget.PreviousBackend != "" {
				if cfg, cfgErr := configfile.Load(beadsDir); cfgErr == nil && cfg != nil && cfg.GetBackend() == httpclient.Backend {
					cfg.Backend = priorTarget.PreviousBackend
					if saveErr := cfg.Save(beadsDir); saveErr == nil {
						restoredBackend = priorTarget.PreviousBackend
					}
					// A save failure is not fatal to --clear: the sidecar is
					// already gone (or never existed), which is the part
					// that actually detaches the workspace from the
					// server; metadata.json just keeps saying "http" and
					// the manual fallback message below still applies.
				}
			}
			if jsonOutput {
				return outputJSON(map[string]any{"cleared": removed, "restored_backend": restoredBackend})
			}
			switch {
			case restoredBackend != "":
				fmt.Printf("Removed %s and restored this workspace's backend selection in metadata.json to %q.\n", httpclient.TargetFileName, restoredBackend)
			case removed:
				// Not `bd config set backend ...`: that writes the database's
				// own config table, never metadata.json, and must first open
				// the very store this workspace can no longer reach.
				fmt.Printf("Removed %s. This workspace's backend selection in metadata.json is unchanged; run `bd connect <url>` to reconnect, or set \"backend\" in %s to pick a different backend.\n", httpclient.TargetFileName, filepath.Join(beadsDir, configfile.ConfigFileName))
			default:
				fmt.Println("No http target was configured; nothing to clear.")
			}
			return nil
		}

		if len(args) != 1 {
			return HandleError("connect requires a <url> argument (or --clear)")
		}
		rawURL := args[0]

		parsed, err := url.Parse(rawURL)
		if err != nil || parsed.Host == "" {
			// A parse failure has no *url.URL to redact, so there is nothing
			// safer to print than the raw argument; a parse that succeeded
			// but found no host (e.g. "http://user:pass@/path") does have
			// one, and .Redacted() strips its userinfo before this message
			// repeats it.
			if err != nil {
				return HandleError("invalid url %q", rawURL)
			}
			return HandleError("invalid url %q", parsed.Redacted())
		}
		// redactedURL is what every print/wrap of the connect target uses from
		// here on: rawURL is the user's literal argument, which — unlike
		// parsed.Redacted() — still carries a userinfo password verbatim
		// (http://user:pass@host/...) if one was pasted into the URL. Nothing
		// past this point should format rawURL again.
		redactedURL := parsed.Redacted()
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return HandleError("url %q must use http or https, got %q", redactedURL, parsed.Scheme)
		}
		// L1 (host safety, functional requirement 1): a bearer credential sent
		// in the clear to anything but loopback is a token leaked to every
		// network hop between here and the server. Refuse by default; require
		// an explicit opt-in rather than a warning nobody reads at connect
		// time, since connect time is the one moment a human is looking.
		plaintext := parsed.Scheme == "http" && !httpclient.IsStrictLoopbackHost(parsed.Hostname())
		if advice := httpclient.UnspecifiedHostAdvice(parsed.Hostname()); plaintext && !connectAllowPlaintext && advice != "" {
			return HandleError("refusing to connect to %s over plain http: %s", redactedURL, advice)
		}
		if plaintext && !connectAllowPlaintext {
			return HandleError(
				"refusing to connect to %s over plain http: %s is not loopback, and any bearer credential this workspace sends would cross the network unencrypted; use https://, or pass --allow-plaintext to connect anyway (later commands then need %s=%s in your shell environment)",
				redactedURL, parsed.Hostname(), httpclient.AllowInsecureCredentialEnv, parsed.Host)
		}

		existing, err := configfile.Load(beadsDir)
		if err != nil {
			return HandleError("reading %s: %v", configfile.ConfigFileName, err)
		}
		if existing != nil {
			if b := existing.GetBackend(); b != "" && b != httpclient.Backend && !connectForce {
				return HandleError("this workspace already selects backend %q; pass --force to switch it to %q (existing local data, if any, is left in place but will no longer be used)", b, httpclient.Backend)
			}
		}

		// effectiveExpectedProjectID carries the PRIOR sidecar's pin forward
		// into this run, so a bare re-connect (no --expect-project-id) to a
		// DIFFERENT server still gets caught: without this, every connect
		// built a brand-new Target starting from connectExpectProjectID alone
		// (almost always "" on a re-run), which the "nothing was pinned yet"
		// branch below would then adopt from whatever server just answered —
		// silently re-pinning the workspace to a different project with no
		// refusal at all. --force (regardless of --expect-project-id) drops
		// the prior pin entirely and lets the new server's answer win, which
		// is the explicit "I mean it" escape hatch this check otherwise has
		// none of.
		effectiveExpectedProjectID := connectExpectProjectID
		if !connectForce {
			priorTarget, loadErr := httpclient.LoadTarget(beadsDir)
			if loadErr != nil && !errors.Is(loadErr, httpclient.ErrNotConnected) {
				return HandleError("reading existing %s: %v", httpclient.TargetFileName, loadErr)
			}
			if loadErr == nil && priorTarget.ExpectProjectID != "" {
				switch {
				case effectiveExpectedProjectID == "":
					effectiveExpectedProjectID = priorTarget.ExpectProjectID
				case effectiveExpectedProjectID != priorTarget.ExpectProjectID:
					return HandleError(
						"this workspace is already connected to project %q; pass --force to re-pin it to %q, or pass --expect-project-id %q to confirm the existing pin",
						priorTarget.ExpectProjectID, effectiveExpectedProjectID, priorTarget.ExpectProjectID)
				}
			}
		}

		var caFile string
		dialOpts := httpclient.DialOptions{
			UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix,
			// The L1 refusal above already gated this exact combination
			// (plain http, non-loopback) on --allow-plaintext; carrying the
			// flag through here keeps this command's own Handshake probe
			// (which dials with the same ambient bearer ladder a credential
			// might come from) from re-refusing what the flag already
			// permitted. See DialOptions.AllowInsecureCredential.
			AllowInsecureCredential: connectAllowPlaintext,
		}
		if connectCAFile != "" {
			abs, err := filepath.Abs(connectCAFile)
			if err != nil {
				return HandleError("resolving --ca-file %q: %v", connectCAFile, err)
			}
			caFile = abs
			if err := httpclient.CheckSidecarCAFile(beadsDir, caFile); err != nil {
				return HandleError("--ca-file %q: %v", connectCAFile, err)
			}
			// Verify against EXACTLY this file, bypassing BEADS_HTTP_CA_FILE
			// entirely: a connect run with the env var set to a different CA
			// must not verify against the env's CA while writing the flag's
			// unverified one to the sidecar (see DialOptionsForFile's doc).
			dialOpts, err = httpclient.DialOptionsForFile(caFile, dialOpts)
			if err != nil {
				return HandleError("--ca-file %q: %v", connectCAFile, err)
			}
		}

		// No AllowInsecureCredential: --allow-plaintext reaches connect's own
		// probe through dialOpts and is never recorded in the sidecar.
		target := httpclient.Target{BaseURL: parsed, ExpectProjectID: effectiveExpectedProjectID, CAFile: caFile}

		ctx := context.Background()
		snapshot, err := httpclient.Handshake(ctx, target, dialOpts)
		if err != nil {
			return HandleError("connecting to %s: %v", redactedURL, err)
		}
		// The check at the top of RunE ran before the dial, and the workspace
		// can change while the handshake is in flight. Check
		// again before anything below writes the workspace: the .gitignore
		// would otherwise land in it before Attach's own check refused it.
		if _, err := admitForeignWorkspace(beadsDir); err != nil {
			return handleWorkspaceGuardError(fmt.Errorf("%s: %w", beadsDir, err))
		}
		if target.ExpectProjectID == "" {
			// Nothing was pinned (a genuine first connect, or --force
			// dropped the prior pin above): record what the server said so
			// this workspace is tied to THIS project from here on.
			target.ExpectProjectID = snapshot.ProjectId
		} else if target.ExpectProjectID != snapshot.ProjectId {
			// effectiveExpectedProjectID is either an explicit
			// --expect-project-id or the prior sidecar's pin carried
			// forward above; either way the server disagrees, and --force
			// was not given (the only way to reach this line with a
			// mismatched prior pin AND --force would have cleared
			// effectiveExpectedProjectID's carry-forward, not left it set).
			return HandleError("server at %s owns project %q, not the pinned %q", redactedURL, snapshot.ProjectId, target.ExpectProjectID)
		}

		// Record the project's issue prefix in .beads/config.yaml, where
		// tools that read a workspace's prefix from the file (gc's rig
		// adoption) look for it (gascity#10101 bd3). A local prefix that
		// disagrees with the server's is refused here, before anything below
		// writes the workspace, rather than silently overwritten.
		serverPrefix, prefixNote := connectServerPrefix(ctx, target, dialOpts)
		localPrefix := strings.TrimSpace(config.GetStringFromDir(beadsDir, "issue-prefix"))
		if serverPrefix != "" && localPrefix != "" && !connectPrefixesMatch(localPrefix, serverPrefix) {
			return HandleError("%s sets issue-prefix %q, but project %q at %s uses %q; edit or remove issue-prefix there, then connect again",
				filepath.Join(beadsDir, "config.yaml"), localPrefix, target.ExpectProjectID, redactedURL, serverPrefix)
		}

		if err := os.MkdirAll(beadsDir, 0o700); err != nil {
			return HandleError("creating %s: %v", beadsDir, err)
		}
		// A fresh .beads directory (the common case: this backend has no
		// local database to have created one earlier) has no .gitignore yet.
		// Ensure one before writing the sidecar, the same way bd init and
		// doctor --fix do, so http_target.json (which carries a bearer
		// credential's host and, soon, DialOptions) is never a candidate for
		// `git add .` in the first commit after connect. A permission-only
		// failure (patterns in place, tightening chmod failed) warns instead
		// of failing connect (#6225); anything else still aborts here,
		// before http_target.json is written.
		if err := ensureBeadsGitignore(beadsDir); err != nil {
			return HandleError("ensuring %s/.gitignore: %v", beadsDir, err)
		}
		// Every later command takes the workspace gate at
		// <project>/.beads.gate.lock, beside .beads and so out of reach of
		// .beads/.gitignore (#6493). Ignore it in the project root the way
		// bd init does. Non-fatal: a stray untracked lock is a nuisance, not
		// a reason to fail the attach.
		if err := ensureConnectProjectGitignore(beadsDir); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to update project .gitignore: %v\n", err)
		}
		// bdhttp.Attach writes both of this backend's files: the gitignored
		// identity sidecar (SaveTarget — which server, which project; see
		// NewFromConfig/NewReadOnlyFromConfig in internal/httpclient/store.go,
		// which read identity from the sidecar alone, never from
		// metadata.json) and metadata.json's backend SELECTION alone
		// (git-tracked, the same file every clone of this repo shares). It
		// leaves every other existing metadata.json field untouched — in
		// particular cfg.Database/cfg.ProjectID, which belong to whatever
		// backend this workspace selected before, and which a future
		// `bd connect --clear` switching back to that backend (dolt) still
		// needs intact.
		if err := bdhttp.Attach(beadsDir, target); err != nil {
			return HandleError("%v", err)
		}
		switch {
		case serverPrefix != "" && localPrefix == "":
			if err := recordConnectPrefix(beadsDir, serverPrefix); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: could not record issue-prefix %q in %s: %v\n", serverPrefix, filepath.Join(beadsDir, "config.yaml"), err)
			}
		case prefixNote != "":
			fmt.Fprintln(os.Stderr, prefixNote)
		}

		if jsonOutput {
			out := map[string]any{
				"url":           redactedURL,
				"project_id":    target.ExpectProjectID,
				"bd_version":    snapshot.BdVersion,
				"api_version":   snapshot.ApiVersion,
				"wire_revision": snapshot.WireRevision,
				"ca_file":       caFile,
				"capabilities":  snapshot.Capabilities,
			}
			if serverPrefix != "" {
				out["issue_prefix"] = serverPrefix
			}
			if plaintext && httpclient.UnspecifiedHostAdvice(parsed.Hostname()) == "" {
				out["plaintext_grant_env"] = httpclient.AllowInsecureCredentialEnv + "=" + parsed.Host
			}
			return outputJSON(out)
		}
		fmt.Printf("Connected %s to %s\n", beadsDir, redactedURL)
		fmt.Printf("  project:        %s\n", target.ExpectProjectID)
		if serverPrefix != "" {
			fmt.Printf("  issue prefix:   %s\n", serverPrefix)
		}
		fmt.Printf("  bd serve:       %s (api %s, wire revision %d)\n", snapshot.BdVersion, snapshot.ApiVersion, snapshot.WireRevision)
		if caFile != "" {
			fmt.Printf("  ca_file:        %s\n", caFile)
		}
		if plaintext {
			if advice := httpclient.UnspecifiedHostAdvice(parsed.Hostname()); advice != "" {
				fmt.Printf("  plain http:     --allow-plaintext covered this connect only; %s\n", advice)
			} else {
				fmt.Printf("  plain http:     --allow-plaintext covered this connect only; later commands send a credential here only with %s=%s (or =1) set in your shell environment\n", httpclient.AllowInsecureCredentialEnv, parsed.Host)
			}
		}
		return nil
	},
}

func init() {
	connectCmd.Flags().StringVar(&connectExpectProjectID, "expect-project-id", "", "pin the workspace identity the server must present at every handshake")
	connectCmd.Flags().StringVar(&connectCAFile, "ca-file", "", "trust ONLY this PEM file for this server (resolved and recorded as an absolute path)")
	connectCmd.Flags().BoolVar(&connectForce, "force", false, "allow switching a workspace that already selects a different backend")
	connectCmd.Flags().BoolVar(&connectAllowPlaintext, "allow-plaintext", false, "allow this connect's handshake over plain http to a non-loopback host; not recorded — later commands need BEADS_HTTP_ALLOW_INSECURE")
	connectCmd.Flags().BoolVar(&connectClear, "clear", false, "remove this workspace's http activation sidecar and restore its previous backend selection in metadata.json")
	rootCmd.AddCommand(connectCmd)
}

// connectServerPrefix reads the connected project's issue_prefix setting, the
// same config.get every later command's prefix probe makes. It answers ""
// with a one-line note when the read fails or the server holds no prefix:
// connect still succeeds, it just has nothing to record.
func connectServerPrefix(ctx context.Context, target httpclient.Target, opts httpclient.DialOptions) (string, string) {
	const skipped = "Note: issue-prefix not recorded in .beads/config.yaml"
	conn, err := httpclient.Dial(target, opts)
	if err != nil {
		return "", fmt.Sprintf("%s: %v", skipped, err)
	}
	prefix, err := httpclient.New(target, conn, nil).GetConfig(ctx, "issue_prefix")
	if err != nil {
		return "", fmt.Sprintf("%s: reading the project's issue_prefix: %v", skipped, err)
	}
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return "", skipped + ": the project has no issue_prefix"
	}
	return prefix, ""
}

// recordConnectPrefix writes issue-prefix into beadsDir's config.yaml,
// creating the file from bd init's template when the workspace has none.
// metadata.json, not config.yaml, selects the backend, so the new file does
// not make the workspace a local store.
func recordConnectPrefix(beadsDir, prefix string) error {
	if err := createConfigYaml(beadsDir, false, ""); err != nil {
		return err
	}
	return config.SetYamlConfigInDir(beadsDir, "issue-prefix", prefix)
}

// connectPrefixesMatch reports whether a local issue-prefix and the server's
// name the same prefix. bd mints ids as <prefix>-<hash> and accepts a prefix
// written with or without its trailing hyphen ("bd" and "bd-" are one
// prefix), so the comparison ignores one trailing "-" on either side.
func connectPrefixesMatch(local, server string) bool {
	return strings.TrimSuffix(local, "-") == strings.TrimSuffix(server, "-")
}

// ensureConnectProjectGitignore adds bd's project-root ignore patterns, the
// workspace gate's *.gate.lock* among them, to the .gitignore of the
// directory that holds beadsDir: that is where the workspace gate file lives
// (internal/workspacegate: <dir>/.beads.gate.lock, beside .beads, never
// inside it, so a rename of .beads cannot split the lock). It uses the same
// helper and patterns as bd init and bd doctor --fix.
//
// It writes only inside a git work tree, where an untracked lock file is what
// a `git add .` picks up, and leaves an untracked home directory alone, as
// bd init does (GH#4635). A stealth workspace (bd init --stealth) gets the
// patterns in .git/info/exclude instead, so connect never touches a tracked
// file there either.
func ensureConnectProjectGitignore(beadsDir string) error {
	root := filepath.Dir(beadsDir)
	if initArtifactGitCommand(root, "rev-parse", "--is-inside-work-tree").Run() != nil {
		return nil
	}
	if isUserHomeDir(root) && !isGitWorkTreeRoot(root) {
		return nil
	}
	if isStealthRepo(root) {
		return addProjectPatternsToGitExclude(root, doctor.ProjectGitignorePatterns, false)
	}
	return doctor.EnsureProjectGitignore(root)
}
