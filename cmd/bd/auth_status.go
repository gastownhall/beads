package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/configfile"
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

// authCheckTimeout bounds the --check request. A variable for a test.
var authCheckTimeout = 30 * time.Second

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
method, and sends nothing, unless --check is given. A bearer bound for a
plain-http server that is not loopback, which bd refuses to send unless
BEADS_HTTP_ALLOW_INSECURE (=<host[:port]> or =1) is set in your shell
environment, is reported as an error.

--check makes one authenticated request with the credential the ladder
resolves (running the token command or method if that is the rung in use),
retried at most once after a 401 if the ladder then yields a different
credential (a read whose response headers stall is also replayed once, as on
every command), and reports whether the server accepted it or, if it refused
it, which credential was refused and the server's challenge. The request is
the workspace's handshake: GET /v0/beads/context over v0; over bdp, the
getContext call, or BDP discovery (GET of the service url) for a BDP
service that offers no v0 operations. Text the server sends back is shown
with any credential bd sent removed.

--json prints one object with a stable schema (schema_version 1): url,
origin, target_source, target_file, active, rungs[] (rung, state, shadowed,
variable, host_pattern, file, cache, error, warnings), plaintext_refused,
error, and with --check a check object (request, accepted, status, detail,
challenge). An env rung scoped to another server does not show its pattern.

Exit status:
  0  the ladder resolves (a credential, or none), and with --check the server
     accepted the request
  1  the server could not be resolved, a configured rung is broken or the
     credential would be refused as plaintext (bd would fail every
     request), --check could not complete, or the server accepted the
     credential but refused the request (403)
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
		if code := runAuthStatus(getRootContext(), os.Stdout, os.Stderr, opts); code != authExitOK {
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
	// PlaintextRefused: the credential would be refused before it is sent
	// (plain http, not loopback, no grant).
	PlaintextRefused bool             `json:"plaintext_refused,omitempty"`
	Error            string           `json:"error,omitempty"`
	Check            *authCheckResult `json:"check,omitempty"`
}

type authCheckResult struct {
	// Request names what --check sent.
	Request  string `json:"request"`
	Accepted bool   `json:"accepted"`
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

// authCheckRequest names the request --check sends for target.
func authCheckRequest(target httpclient.Target) string {
	switch {
	case wire.Protocol(target.Protocol) != wire.ProtocolBDP:
		return "GET " + wire.PathContext
	case target.V0NotOffered:
		return "BDP discovery (GET " + target.String() + ")"
	default:
		return "BDP call " + wire.OpGetContext
	}
}

// authCheck performs the --check request through the default ladder, the
// same dial every command makes. It returns the bearer values it sent, so
// the caller can remove them from anything the server echoes.
func authCheck(ctx context.Context, target httpclient.Target) (sent []string, err error) {
	rec := &recordingProvider{inner: httpclient.NewBearerProvider(target.BaseURL)}
	conn, err := httpclient.DialWith(target, rec, httpclient.DialOptions{
		UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix,
	})
	if err != nil {
		return rec.values(), err
	}
	if wire.Protocol(target.Protocol) == wire.ProtocolBDP && target.V0NotOffered {
		_, err = conn.Discover(ctx)
	} else {
		_, err = conn.ServerContext(ctx)
	}
	return rec.values(), err
}

// recordingProvider is the default ladder, recording each bearer it sets.
// It forwards the ladder's refresh and source reporting, but not its
// UnauthenticatedHint: inside --check that hint would point at --check.
type recordingProvider struct {
	inner *httpclient.BearerProvider
	mu    sync.Mutex
	sent  []string
}

func (r *recordingProvider) Authorize(ctx context.Context, req *http.Request) error {
	err := r.inner.Authorize(ctx, req)
	if v := req.Header.Get("Authorization"); v != "" {
		r.mu.Lock()
		r.sent = append(r.sent, strings.TrimPrefix(v, "Bearer "))
		r.mu.Unlock()
	}
	return err
}

func (r *recordingProvider) Refresh(ctx context.Context) (bool, error) {
	return r.inner.Refresh(ctx)
}

func (r *recordingProvider) RefreshChallenge(ctx context.Context, info wire.RefreshInfo) (bool, error) {
	return r.inner.RefreshChallenge(ctx, info)
}

func (r *recordingProvider) Source() string { return r.inner.Source() }

func (r *recordingProvider) values() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.sent...)
}

// authScrub removes every sent credential from server-provided text. Control
// runes are dropped first, so a credential the server splits with them is
// still found.
func authScrub(s string, sent []string) string {
	s = authStripControl(s)
	for _, v := range sent {
		if v != "" {
			s = strings.ReplaceAll(s, v, "[credential removed]")
		}
	}
	return s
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
	} else if rep.Active != httpclient.RungNone && httpclient.PlaintextRefused(target) {
		rep.PlaintextRefused = true
		if advice := httpclient.UnspecifiedHostAdvice(target.BaseURL.Hostname()); advice != "" {
			// 0.0.0.0 or [::]: the fix is the loopback address, as the
			// guard itself says, not a grant for a bind address.
			rep.Error = fmt.Sprintf("%s is plain http and not loopback, so bd refuses to send this credential to it: %s", rep.Origin, advice)
		} else {
			rep.Error = fmt.Sprintf("%s is plain http and not loopback, so bd refuses to send this credential to it: use https://, or grant it knowingly with %s=%s (this server only) or %s=1 in your shell environment; a workspace's %s cannot grant it", rep.Origin, httpclient.AllowInsecureCredentialEnv, target.BaseURL.Host, httpclient.AllowInsecureCredentialEnv, httpclient.TargetFileName)
		}
		code = authExitError
	}
	if opts.Check && rep.Error == "" {
		cctx, cancel := context.WithTimeout(ctx, authCheckTimeout)
		sent, err := authCheck(cctx, target)
		cancel()
		rep.Check = authCheckResultFor(err, sent)
		rep.Check.Request = authCheckRequest(target)
		switch {
		case rep.Check.Accepted:
		case rep.Check.Status == 401:
			code = authExitRefused
		default:
			code = authExitError
		}
	}
	if opts.JSON {
		authEncodeJSON(stdout, rep)
		return code
	}
	printAuthStatus(stdout, rep)
	return code
}

func authCheckResultFor(err error, sent []string) *authCheckResult {
	if err == nil {
		return &authCheckResult{Accepted: true}
	}
	res := &authCheckResult{Detail: authScrub(err.Error(), sent)}
	var prob *wire.ProblemError
	if errors.As(err, &prob) {
		res.Status = prob.Status
		if c := prob.Challenge; c != nil {
			res.Challenge = &authChallenge{
				Scheme: authSanitize(authScrub(c.Scheme, sent)),
				Realm:  authSanitize(authScrub(c.Realm, sent)),
				Error:  authSanitize(authScrub(c.Error, sent)),
			}
		}
	}
	if res.Status == 0 && errors.Is(err, wire.ErrUnauthenticated) {
		res.Status = 401
	}
	return res
}

// authEncodeJSON writes v indented, without HTML escaping (the output is
// for terminals and programs, and "<url>" should read as itself).
func authEncodeJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func authFail(stdout, stderr io.Writer, asJSON bool, msg string) int {
	if asJSON {
		authEncodeJSON(stdout, map[string]any{"schema_version": authStatusSchemaVersion, "error": msg})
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
		for _, warn := range r.Warnings {
			// Reading the credentials file already printed its permission
			// warning on stderr; --json carries it, the text does not repeat it.
			if r.File != nil && warn == configfile.CredentialsFilePermissionWarning(r.File.Path) {
				continue
			}
			warnings = append(warnings, warn)
		}
	}
	for _, warn := range warnings {
		fmt.Fprintf(w, "Warning: %s\n", warn)
	}
	switch {
	case rep.PlaintextRefused:
		fmt.Fprintf(w, "Error: %s\n", rep.Error)
	case rep.Error != "":
		fmt.Fprintf(w, "Error: bd fails every request to this server until the %s rung is fixed.\n", authRungName(authActiveRung(rep.LadderStatus)))
	}
	if c := rep.Check; c != nil {
		switch {
		case c.Accepted:
			fmt.Fprintf(w, "Check:       accepted (%s)\n", c.Request)
		case c.Status == 401:
			fmt.Fprintf(w, "Check:       refused: %s\n", c.Detail)
		case c.Status == 403:
			// Authenticated, not authorized: the credential is the right
			// one for the server, the scope or role is not.
			fmt.Fprintf(w, "Check:       accepted but not allowed (403): %s\n", c.Detail)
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
		return "scoped to another server (pattern not shown)"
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
	case r.State == httpclient.StateNoCredential && f.AfterBOM:
		return fmt.Sprintf("[%s] in %s is not read: it follows a UTF-8 byte-order mark", f.Section, f.Path)
	case r.State == httpclient.StateNoCredential:
		return fmt.Sprintf("[%s] in %s has no password and no method", f.Section, f.Path)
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
