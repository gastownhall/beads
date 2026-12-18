package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// Exit codes of bd auth status (documented in its help).
const (
	authExitOK      = 0
	authExitError   = 1
	authExitRefused = 2
)

// authStatusSchemaVersion is the --json schema's version. Adding a field is
// compatible; renaming or removing one, or changing a value's meaning, bumps
// it.
const authStatusSchemaVersion = 1

// authCheckTimeout bounds the --check request.
const authCheckTimeout = 30 * time.Second

var authStatusCheck bool

var authStatusCmd = &cobra.Command{
	Use:   "status [<url>]",
	Short: "Show which credential bd would send to a server, without sending it",
	Long: `Show which credential bd would send to a server, without sending it.

bd auth status resolves the server (the workspace's .beads/http_target.json,
or <url>) and walks the credential ladder: BEADS_HTTP_TOKEN, then
BEADS_HTTP_TOKEN_COMMAND, then the credentials file's [host:port] section. It
reports the rung that would be used, and for every rung whether it is unset,
scoped to another server, configured, or broken. For the credentials file it
names the file, the section spelling that matched, and the method (a
password, or a method key); a password that a method makes this bd ignore,
or an unsupported method, is reported as a warning. What is known about a
cached token is shown too.

It never prints a token or a secret, never runs BEADS_HTTP_TOKEN_COMMAND or a
method, and sends nothing, unless --check is given.

--check makes one authenticated request (the server's context handshake,
GET /v0/beads/context) with the credential the ladder resolves, which runs
the token command or method if that is the rung in use, and reports whether
the server accepted it or, if it refused it, which credential was refused
and the server's challenge.

--json prints one object with a stable schema (schema_version 1): url,
origin, target_source, active, rungs[] (rung, state, shadowed, variable,
host_pattern, file, cache, error, warnings), error, and with --check a check
object (accepted, status, detail, challenge).

Exit status:
  0  the ladder resolves (a credential, or none), and with --check the server
     accepted the request
  1  the server could not be resolved, a configured rung is broken (bd would
     fail every request), or --check could not complete
  2  --check: the server refused the credential (401)

Examples:
  bd auth status                              # the workspace's server
  bd auth status https://bd.example.com       # any server
  bd auth status --check                      # and ask the server
  bd auth status --json`,
	Args:          cobra.MaximumNArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	Annotations:   map[string]string{skipStoreAnnotation: "1"},
	RunE: func(cmd *cobra.Command, args []string) error {
		opts := authStatusOptions{Check: authStatusCheck, JSON: jsonOutput}
		if len(args) == 1 {
			opts.URL = args[0]
		}
		if code := runAuthStatus(cmd.Context(), os.Stdout, os.Stderr, opts); code != authExitOK {
			return &exitError{Code: code}
		}
		return nil
	},
}

func init() {
	authStatusCmd.Flags().BoolVar(&authStatusCheck, "check", false, "make one authenticated request and report whether the server accepts the credential")
	authCmd.AddCommand(authStatusCmd)
}

type authStatusOptions struct {
	URL      string
	BeadsDir string // tests; "" finds the workspace from the working directory
	Check    bool
	JSON     bool
}

// authStatusReport is bd auth status --json (schema authStatusSchemaVersion).
type authStatusReport struct {
	SchemaVersion int    `json:"schema_version"`
	URL           string `json:"url"`
	TargetSource  string `json:"target_source"` // "argument" or "workspace"
	TargetFile    string `json:"target_file,omitempty"`
	httpclient.LadderStatus
	Error string           `json:"error,omitempty"`
	Check *authCheckResult `json:"check,omitempty"`
}

type authCheckResult struct {
	Accepted bool `json:"accepted"`
	// Status is the HTTP status of a refusal.
	Status int `json:"status,omitempty"`
	// Detail is the refusal or failure, as bd reports it on any command.
	Detail    string         `json:"detail,omitempty"`
	Challenge *authChallenge `json:"challenge,omitempty"`
}

type authChallenge struct {
	Scheme string `json:"scheme"`
	Realm  string `json:"realm,omitempty"`
	Error  string `json:"error,omitempty"`
}

// authCheck performs the --check request. A variable so the wiring stays
// one line; tests drive it through an httptest server.
var authCheck = func(ctx context.Context, target httpclient.Target) error {
	conn, err := httpclient.Dial(target, httpclient.DialOptions{
		UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix,
	})
	if err != nil {
		return err
	}
	_, err = conn.ServerContext(ctx)
	return err
}

func runAuthStatus(ctx context.Context, stdout, stderr io.Writer, opts authStatusOptions) int {
	if ctx == nil {
		ctx = context.Background()
	}
	target, from, err := authTarget(opts.URL, opts.BeadsDir)
	if err != nil {
		return authFail(stdout, stderr, opts.JSON, err.Error())
	}
	rep := authStatusReport{
		SchemaVersion: authStatusSchemaVersion,
		URL:           target.String(),
		TargetSource:  "argument",
		LadderStatus:  httpclient.LadderStatusFor(target.BaseURL),
	}
	if opts.URL == "" {
		rep.TargetSource, rep.TargetFile = "workspace", from
	}
	code := authExitOK
	if rep.Err != nil {
		rep.Error = rep.Err.Error()
		code = authExitError
	}
	if opts.Check && rep.Err == nil {
		cctx, cancel := context.WithTimeout(ctx, authCheckTimeout)
		rep.Check = authCheckResultFor(authCheck(cctx, target))
		cancel()
		switch {
		case rep.Check.Accepted:
		case rep.Check.Status == 401:
			code = authExitRefused
		default:
			code = authExitError
		}
	}
	if opts.JSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
		return code
	}
	printAuthStatus(stdout, rep)
	return code
}

func authCheckResultFor(err error) *authCheckResult {
	if err == nil {
		return &authCheckResult{Accepted: true}
	}
	res := &authCheckResult{Detail: err.Error()}
	var prob *wire.ProblemError
	if errors.As(err, &prob) {
		res.Status = prob.Status
		if c := prob.Challenge; c != nil {
			res.Challenge = &authChallenge{Scheme: authSanitize(c.Scheme), Realm: authSanitize(c.Realm), Error: authSanitize(c.Error)}
		}
	}
	if res.Status == 0 && errors.Is(err, wire.ErrUnauthenticated) {
		res.Status = 401
	}
	return res
}

func authFail(stdout, stderr io.Writer, asJSON bool, msg string) int {
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{"schema_version": authStatusSchemaVersion, "error": msg})
		return authExitError
	}
	fmt.Fprintf(stderr, "Error: %s\n", msg)
	return authExitError
}

func printAuthStatus(w io.Writer, rep authStatusReport) {
	if rep.TargetFile != "" {
		fmt.Fprintf(w, "Server:      %s (from %s)\n", rep.Origin, rep.TargetFile)
	} else {
		fmt.Fprintf(w, "Server:      %s\n", rep.Origin)
	}
	fmt.Fprintf(w, "Credential:  %s\n", authActiveLine(rep.LadderStatus))
	fmt.Fprintln(w, "Ladder (the first configured rung is used):")
	var warnings []string
	for i, r := range rep.Rungs {
		mark := ""
		switch {
		case r.Rung == rep.Active:
			mark = "  <- used"
		case r.Shadowed:
			mark = "  (not reached)"
		}
		fmt.Fprintf(w, "  %d. %-26s %s%s\n", i+1, authRungName(r), authRungLine(r), mark)
		if r.File != nil {
			for _, d := range r.File.Details {
				fmt.Fprintf(w, "       %s: %s\n", d.Name, d.Value)
			}
		}
		if r.Cache != nil && (r.Rung == rep.Active || r.Cache.Mode == httpclient.CacheDisk) {
			fmt.Fprintf(w, "       cache: %s\n", authCacheLine(r.Cache))
		}
		warnings = append(warnings, r.Warnings...)
	}
	for _, warn := range warnings {
		fmt.Fprintf(w, "Warning: %s\n", warn)
	}
	if rep.Error != "" {
		fmt.Fprintf(w, "Error: bd fails every request to this server until the %s rung is fixed.\n", authRungName(authActiveRung(rep.LadderStatus)))
	}
	if c := rep.Check; c != nil {
		switch {
		case c.Accepted:
			fmt.Fprintf(w, "Check:       accepted (GET %s)\n", wire.PathContext)
		case c.Status == 401:
			fmt.Fprintf(w, "Check:       refused: %s\n", c.Detail)
		default:
			fmt.Fprintf(w, "Check:       failed: %s\n", c.Detail)
		}
	}
}

func authRungName(r httpclient.RungStatus) string {
	switch r.Rung {
	case httpclient.RungCredentialsFile:
		return "credentials file"
	default:
		return r.Variable
	}
}

func authActiveRung(st httpclient.LadderStatus) httpclient.RungStatus {
	for _, r := range st.Rungs {
		if r.Rung == st.Active {
			return r
		}
	}
	return httpclient.RungStatus{Rung: st.Active}
}

func authActiveLine(st httpclient.LadderStatus) string {
	if st.Active == httpclient.RungNone {
		return "none: no Authorization header is sent"
	}
	for _, r := range st.Rungs {
		if r.Rung != st.Active {
			continue
		}
		if r.State == httpclient.StateError {
			return "error in " + authRungName(r)
		}
		switch r.Rung {
		case httpclient.RungEnvToken:
			return fmt.Sprintf("%s (scoped to %s)", r.Variable, r.HostPattern)
		case httpclient.RungEnvCommand:
			return fmt.Sprintf("%s (scoped to %s; the command is not run by status)", r.Variable, r.HostPattern)
		case httpclient.RungCredentialsFile:
			return fmt.Sprintf("the credentials file %s [%s], %s", r.File.Path, r.File.Section, authMechanism(r.File))
		}
	}
	return st.Active
}

func authMechanism(f *httpclient.FileSectionStatus) string {
	if f.Mechanism == httpclient.MechanismPassword {
		return "password (a static bearer)"
	}
	return "method " + f.Mechanism
}

func authRungLine(r httpclient.RungStatus) string {
	switch r.State {
	case httpclient.StateUnset:
		return "unset"
	case httpclient.StateOtherServer:
		return fmt.Sprintf("scoped to %s, not this server", r.HostPattern)
	case httpclient.StateError:
		return "error: " + r.Error
	}
	if r.Rung != httpclient.RungCredentialsFile {
		return "set for " + r.HostPattern
	}
	f := r.File
	switch {
	case f == nil || f.Path == "":
		return "no credentials file path (no home directory and BEADS_CREDENTIALS_FILE unset)"
	case r.State == httpclient.StateNotFound:
		return fmt.Sprintf("no [%s] section in %s", strings.Join(f.Spellings, "] or ["), f.Path)
	case r.State == httpclient.StateNoCredential:
		return fmt.Sprintf("[%s] in %s has an empty password and no method", f.Section, f.Path)
	}
	return fmt.Sprintf("[%s] in %s: %s", f.Section, f.Path, authMechanism(f))
}

func authCacheLine(c *httpclient.CacheStatus) string {
	parts := []string{c.Mode}
	if c.State != "" {
		parts = append(parts, c.State)
	}
	if c.Expires != nil {
		parts = append(parts, "expires "+c.Expires.UTC().Format(time.RFC3339))
	}
	line := strings.Join(parts, ", ")
	if c.Detail != "" {
		line += " (" + c.Detail + ")"
	}
	return line
}
