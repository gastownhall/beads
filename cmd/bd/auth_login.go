package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/httpclient"
)

// authExitNothingToDo is bd auth login|logout's exit status when the
// credential in use is not one bd logs in to or out of (documented in their
// help).
const authExitNothingToDo = 3

// authSessionSchemaVersion is the bd auth login|logout --json schema's
// version. Adding a field is compatible; renaming or removing one, or
// changing a value's meaning, bumps it.
const authSessionSchemaVersion = 1

const authSessionExitHelp = `Exit status:
  0  done
  1  the server could not be resolved, the environment variable in use does
     not parse (bd refuses every request until it is fixed), the
     credentials file has no section for it (the error shows one to add),
     the section is broken or names a method this bd does not support, the
     method failed, or (logout) bd's token cache could not be fully cleared
  3  nothing to do: the credential in use comes from BEADS_HTTP_TOKEN,
     BEADS_HTTP_TOKEN_COMMAND or a static password, which bd cannot log in
     to or out of (the output says how it is configured), or the helper
     does not support the action`

const authSessionJSONHelp = `--json prints one object with a stable schema (schema_version 1): action,
url, origin, target_source, target_file, rung, variable, file, section,
method, outcome (logged_in, logged_out, nothing_to_do or error), helper,
subject, expires, removed, detail, snippet and error. It never holds a token
or a secret.`

var authLoginCmd = &cobra.Command{
	Use:   "login [<url>]",
	Short: "Log in to a server with the credentials file's method",
	Long: `Log in to a server with the method its credentials-file section selects.

bd auth login resolves the server (the workspace's .beads/http_target.json,
or <url>) and finds the rung of the credential ladder that would supply its
credential (see bd auth --help). For the credentials file's section:

  method = helper              runs the helper's login action. The helper
                               runs in bd's foreground process group with
                               your terminal, so it can prompt (a device
                               code, a browser) and receives Ctrl-C itself.
                               bd has no timeout for it. An interrupted bd
                               sends it SIGINT, kills it 0.5s later if it
                               is still running, and restores the terminal
                               settings it had before the helper started.
                               Because it shares bd's process group, bd
                               stops only the helper process, not what the
                               helper started (a browser, a poller): a
                               helper must stop its own children.
  method = client_credentials  mints one access token, whatever is cached,
                               to prove the client id and secret work now.
                               The token is kept for the next bd command
                               only when the disk token cache is in use
                               (token_cache = disk, the default, and a
                               cache directory bd can trust); with
                               token_cache = process it ends with this
                               command. It is not interactive.

A token in BEADS_HTTP_TOKEN or BEADS_HTTP_TOKEN_COMMAND, or a static password
in the section, has nothing to log in to: bd says how the credential is
configured and exits 3. With no section for the server, bd shows one to add
and exits 1.

bd never prints a token or a secret, and never takes one on its command line.

` + authSessionJSONHelp + `

` + authSessionExitHelp + `

Examples:
  bd auth login                               # the workspace's server
  bd auth login https://bd.example.com        # any server
  bd auth login --json`,
	Args:          cobra.MaximumNArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	Annotations:   map[string]string{skipStoreAnnotation: "1"},
	RunE: func(cmd *cobra.Command, args []string) error {
		return runAuthSessionCmd(true, args)
	},
}

var authLogoutCmd = &cobra.Command{
	Use:   "logout [<url>]",
	Short: "Log out of a server: end the method's session or drop its cached tokens",
	Long: `Log out of a server with the method its credentials-file section selects.

bd auth logout resolves the server (the workspace's .beads/http_target.json,
or <url>) like bd auth login. For the credentials file's section:

  method = helper              runs the helper's logout action, in a process
                               group of its own with no terminal, killed
                               after 30s or when bd is interrupted. What it
                               ends is up to the helper.
  method = client_credentials  drops this process's token and deletes every
                               entry of bd's token cache (auth/cc/ beside the
                               credentials file) made with the section's
                               configuration, including entries a secret
                               that has since been rotated left behind. It
                               reads no secret and contacts no server. If
                               bd cannot trust the cache directory or an
                               entry in it, it removes nothing it cannot
                               check, warns, and exits 1.

bd deletes only files it owns: never the credentials file, a client secret
file or anything a helper stores. A token in BEADS_HTTP_TOKEN or
BEADS_HTTP_TOKEN_COMMAND, or a static password, cannot be logged out of:
unset or edit it (bd says which, and exits 3). While such a variable hides
a credentials-file section, bd auth logout does not touch that section:
its cached tokens stay until the variable is unset and bd auth logout is
run again.

` + authSessionJSONHelp + `

` + authSessionExitHelp + `

Examples:
  bd auth logout                              # the workspace's server
  bd auth logout https://bd.example.com       # any server`,
	Args:          cobra.MaximumNArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	Annotations:   map[string]string{skipStoreAnnotation: "1"},
	RunE: func(cmd *cobra.Command, args []string) error {
		return runAuthSessionCmd(false, args)
	},
}

func init() {
	authCmd.AddCommand(authLoginCmd, authLogoutCmd)
}

func runAuthSessionCmd(login bool, args []string) error {
	opts := authSessionOptions{Login: login, JSON: jsonOutput}
	if len(args) == 1 {
		opts.URL = args[0]
	}
	// The root context is canceled on SIGINT/SIGTERM/SIGHUP, after the
	// signal handler has killed every helper (credhelper.KillAll).
	if code := runAuthSession(getRootContext(), os.Stdout, os.Stderr, opts); code != authExitOK {
		return &exitError{Code: code}
	}
	return nil
}

type authSessionOptions struct {
	Login    bool
	URL      string
	BeadsDir string // tests; "" finds the workspace from the working directory
	JSON     bool
}

// authSessionReport is bd auth login|logout --json (schema
// authSessionSchemaVersion). It never holds a token or a secret.
type authSessionReport struct {
	SchemaVersion int        `json:"schema_version"`
	Action        string     `json:"action"`
	URL           string     `json:"url,omitempty"`
	Origin        string     `json:"origin,omitempty"`
	TargetSource  string     `json:"target_source,omitempty"` // "argument" or "workspace"
	TargetFile    string     `json:"target_file,omitempty"`
	Rung          string     `json:"rung,omitempty"`
	Variable      string     `json:"variable,omitempty"`
	File          string     `json:"file,omitempty"`
	Section       string     `json:"section,omitempty"`
	Method        string     `json:"method,omitempty"`
	Outcome       string     `json:"outcome"`
	Helper        string     `json:"helper,omitempty"`
	Subject       string     `json:"subject,omitempty"`
	Expires       *time.Time `json:"expires,omitempty"`
	// Removed is the number of cached token entries a logout deleted
	// (method = client_credentials).
	Removed *int   `json:"removed,omitempty"`
	Detail  string `json:"detail,omitempty"`
	// Snippet is a section to add when the credentials file has none.
	Snippet string `json:"snippet,omitempty"`
	Error   string `json:"error,omitempty"`
}

const authOutcomeError = "error"

func runAuthSession(ctx context.Context, stdout, stderr io.Writer, opts authSessionOptions) int {
	if ctx == nil {
		ctx = context.Background()
	}
	rep := authSessionReport{SchemaVersion: authSessionSchemaVersion, Action: "logout"}
	if opts.Login {
		rep.Action = "login"
	}
	target, from, err := authTarget(opts.URL, opts.BeadsDir)
	if err != nil {
		rep.Outcome, rep.Error = authOutcomeError, err.Error()
		return authSessionFinish(stdout, stderr, opts, rep, authExitError)
	}
	rep.URL, rep.TargetSource = target.String(), "argument"
	if opts.URL == "" {
		rep.TargetSource, rep.TargetFile = "workspace", from
	}
	verb := httpclient.AuthLogout
	if opts.Login {
		verb = httpclient.AuthLogin
	}
	res, err := verb(ctx, target.BaseURL)
	rep.Origin, rep.Rung, rep.Variable = res.Origin, res.Rung, res.Variable
	rep.File, rep.Section, rep.Method = res.File, res.Section, res.Method
	if err != nil {
		rep.Outcome, rep.Error, rep.Detail = authOutcomeError, err.Error(), res.Reason
		if errors.Is(err, httpclient.ErrCacheNotCleared) {
			n := res.Removed
			rep.Removed = &n
		}
		if errors.Is(err, httpclient.ErrNoCredentialSection) {
			rep.Snippet = authSectionSnippet(res.Spelling)
		}
		return authSessionFinish(stdout, stderr, opts, rep, authExitError)
	}
	rep.Outcome, rep.Detail = res.Outcome, res.Reason
	rep.Helper, rep.Subject = authSanitize(res.Helper), authSanitize(res.Subject)
	if !res.Expires.IsZero() {
		exp := res.Expires.UTC().Truncate(time.Second)
		rep.Expires = &exp
	}
	if res.Outcome == httpclient.OutcomeLoggedOut && res.Method != httpclient.MethodHelper {
		n := res.Removed
		rep.Removed = &n
	}
	code := authExitOK
	if res.Outcome == httpclient.OutcomeNothingToDo {
		code = authExitNothingToDo
	}
	return authSessionFinish(stdout, stderr, opts, rep, code)
}

func authSessionFinish(stdout, stderr io.Writer, opts authSessionOptions, rep authSessionReport, code int) int {
	if opts.JSON {
		authEncodeJSON(stdout, rep)
		return code
	}
	if rep.Error != "" {
		fmt.Fprintf(stderr, "Error: %s\n", rep.Error)
		if rep.Detail != "" {
			fmt.Fprintf(stderr, "Warning: %s.\n", rep.Detail)
		}
		if rep.Snippet != "" {
			fmt.Fprintf(stderr, "\n%s", rep.Snippet)
		}
		return code
	}
	printAuthSession(stdout, rep)
	return code
}

func printAuthSession(w io.Writer, rep authSessionReport) {
	if rep.Outcome == httpclient.OutcomeNothingToDo {
		fmt.Fprintf(w, "bd auth %s: nothing to do: %s.\n", rep.Action, rep.Detail)
		return
	}
	where := ""
	if rep.Section != "" {
		where = fmt.Sprintf(" (section [%s] of %s)", rep.Section, rep.File)
	}
	var b strings.Builder
	if rep.Outcome == httpclient.OutcomeLoggedIn {
		fmt.Fprintf(&b, "Logged in to %s", rep.Origin)
	} else {
		fmt.Fprintf(&b, "Logged out of %s", rep.Origin)
	}
	switch rep.Method {
	case httpclient.MethodHelper:
		fmt.Fprintf(&b, " with helper %s%s", rep.Helper, where)
		if rep.Subject != "" {
			fmt.Fprintf(&b, " as %s", rep.Subject)
		}
		b.WriteString(".")
		if rep.Expires != nil {
			fmt.Fprintf(&b, " The session ends %s.", rep.Expires.Format(time.RFC3339))
		}
	default:
		fmt.Fprintf(&b, " with method %s%s.", rep.Method, where)
		if rep.Outcome == httpclient.OutcomeLoggedIn {
			b.WriteString(" Minted an access token")
			if rep.Expires != nil {
				fmt.Fprintf(&b, "; it expires %s", rep.Expires.Format(time.RFC3339))
			}
			b.WriteString(".")
		} else if rep.Removed != nil {
			fmt.Fprintf(&b, " Removed %d cached token %s.", *rep.Removed, authEntries(*rep.Removed))
		}
	}
	fmt.Fprintln(w, b.String())
}

func authEntries(n int) string {
	if n == 1 {
		return "entry"
	}
	return "entries"
}

// authSectionSnippet is a credentials-file section to add for spelling
// (host:port), with placeholders only.
func authSectionSnippet(spelling string) string {
	if spelling == "" {
		return ""
	}
	return fmt.Sprintf(`Add a section for the server to the credentials file, one of:

  [%[1]s]
  method = helper
  helper = <name>

  (runs bd-credential-<name> from PATH, or helper = /absolute/path)

  [%[1]s]
  method             = client_credentials
  token_endpoint     = https://auth.example.com/oauth2/token
  client_id          = <client id>
  client_secret_file = /absolute/path/to/an/owner-only/file

Then run bd auth login again. A secret never goes in the credentials file.
`, spelling)
}
