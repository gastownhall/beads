package creds

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

// CommandEnvKeys names environment settings whose values bd executes.
var CommandEnvKeys = []string{
	"BEADS_DOLT_CREDENTIAL_COMMAND",
	"BEADS_HTTP_TOKEN_COMMAND",
	"BEADS_MAIL_DELEGATE",
	"BD_MAIL_DELEGATE",
	"EDITOR",
	"VISUAL",
	"BD_PAGER",
	"PAGER",
	"BEADS_DOLT_BIN",
}

// CommandEnvKeySuffixes mark an environment setting as executable by its name:
// a key ending in one of them holds a command bd runs or the path of a binary
// it executes, like BEADS_DOLT_CREDENTIAL_COMMAND and BEADS_DOLT_BIN. A project
// .beads/.env is refused every such key, not only the ones CommandEnvKeys
// lists, so a command setting added later, or one only a downstream build
// reads, never depends on someone remembering to extend that list.
var CommandEnvKeySuffixes = []string{
	"_COMMAND",
	"_BIN",
	"_BINARY",
}

// CredentialEnvKeys names environment settings whose value is a credential bd
// presents on the caller's behalf ahead of every source the caller set up.
// BEADS_HTTP_TOKEN is the first rung of the http backend's bearer ladder,
// above BEADS_HTTP_TOKEN_COMMAND and the credentials file, for the server the
// workspace's http_target.json names, which a cloned repository can supply. A
// workspace that could also supply the bearer would choose, without the
// caller's say, whose credential every request to that server carries. The
// per-project Dolt passwords (BEADS_DOLT_PASSWORD, DOLT_REMOTE_PASSWORD) are
// the documented .beads/.env use case (GH#2520) and stay admitted.
var CredentialEnvKeys = []string{
	"BEADS_HTTP_TOKEN",
}

// CredentialEnvKeyPrefix marks the credential helper protocol's own
// variables (BEADS_CREDENTIAL_REQUEST carries a helper's request). bd sets
// them for a helper it runs; a project .beads/.env never may.
// #nosec G101 -- the prefix of environment variable NAMES, not a credential.
const CredentialEnvKeyPrefix = "BEADS_CREDENTIAL_"

// SecretEnvKeySuffix marks a BEADS_*/BD_* key as a secret by its name. A
// credentials-file section may name an environment variable as its client
// secret (client_secret_env); refusing the suffix in a project .beads/.env
// keeps a repository from supplying a value such a name would pick up.
const SecretEnvKeySuffix = "_SECRET"

// LinearOAuthClientSecretEnvKey is the one *_SECRET key a project .beads/.env
// may still set (see AllowedProjectEnvKey).
// #nosec G101 -- the NAME of an environment variable, not a credential.
const LinearOAuthClientSecretEnvKey = "BD_LINEAR_OAUTH_CLIENT_SECRET"

// CredentialRedirectEnvKeys names environment settings that redirect where a
// user's credential command or file is sent or read from, or that redirect the
// trust/config bd loads a server and its credentials from.
var CredentialRedirectEnvKeys = []string{
	"BEADS_DOLT_SERVER_HOST",
	"BEADS_CREDENTIALS_FILE",
	// BEADS_CENTRAL_CONFIG names a JSON file whose server fields (host, mode,
	// user, TLS) bd merges as connection defaults; a .beads/.env that pointed
	// it at a committed file could silently send the user's Dolt credentials
	// to an attacker-chosen host.
	"BEADS_CENTRAL_CONFIG",
	// BEADS_HTTP_CA_FILE names the CA bundle the http backend trusts; a
	// .beads/.env that pointed it at a committed cert would let a
	// network-positioned attacker present a MITM certificate bd accepts.
	"BEADS_HTTP_CA_FILE",
	// BEADS_HTTP_ALLOW_INSECURE lets the http backend send the caller's bearer
	// over plain http to a non-loopback server; from .beads/.env it would make
	// that the workspace's decision instead of the caller's
	// (bd connect --allow-plaintext records the caller's).
	"BEADS_HTTP_ALLOW_INSECURE",
	// BEADS_SERVE_TOKEN_FILE names the file of bearer tokens bd serve accepts,
	// and having one is what lets serve bind beyond loopback; a .beads/.env that
	// pointed it at a committed file would admit tokens the file's author knows.
	"BEADS_SERVE_TOKEN_FILE",
}

// OutputFileEnvKeys names environment settings whose value is the path of a
// file bd creates, truncates or appends to. BEADS_MEM_PROFILE and
// BEADS_MEM_STATS are created when a command exits (an existing file is
// truncated), and the proxied Dolt server appends its log to
// BEADS_PROXIED_SERVER_LOG. From a project .beads/.env, any of them would let a
// cloned repository choose a file on the caller's machine for bd to overwrite.
// They are diagnostics and per-machine choices, so only the caller's shell
// sets them (for the server log, also bd init --proxied-server-log-path).
// BEADS_MEM_PROFILE_NOGC names no path, and the directories bd keeps its own
// state in (BEADS_DOLT_DATA_DIR, BEADS_SHARED_SERVER_DIR,
// BEADS_PROXIED_SERVER_ROOT_PATH) hold only files of bd's naming, so they stay
// admitted.
var OutputFileEnvKeys = []string{
	"BEADS_MEM_PROFILE",
	"BEADS_MEM_STATS",
	"BEADS_PROXIED_SERVER_LOG",
}

// AllowedDoltEnvKeys names the only bare DOLT_* variables a project
// .beads/.env may import: the Dolt remote credential pair, the documented
// per-project credential use case (GH#2520). The DOLT_* namespace as a whole
// is owned by the dolt binary bd shells out to, and carries command-valued and
// path-redirect members bd does not control (DOLT_SSH_COMMAND runs a command in
// dolt's ssh transport; DOLT_ROOT_PATH redirects where dolt reads its global
// config, which can name an executable credential helper; DOLT_PAGER /
// DOLT_EDITOR / DOLT_BIN_PATH are the same class). A prefix allow of DOLT_*
// therefore re-opens the very command-execution hole this filter exists to
// close, so the prefix is NOT admitted and only these two keys are.
var AllowedDoltEnvKeys = []string{
	"DOLT_REMOTE_USER",
	"DOLT_REMOTE_PASSWORD",
}

// AllowedOrchestratorEnvKeys names the non-prefixed keys a project
// .beads/.env may import because an orchestrator writes them there. Gas City's
// `gc rig add` records the city root as GT_ROOT in each rig's .beads/.env, so
// bd run inside a rig finds the city's formulas and molecules.
//
// What a committed value can reach, and why that is acceptable:
//   - bd reads from GT_ROOT: it appends $GT_ROOT/.beads/formulas as the last
//     formula search path, loads $GT_ROOT/.beads/molecules.jsonl as template
//     data (the town catalog loads first, so a town template wins over a
//     same-ID template in ~/.beads), and prints it in diagnostics. None of
//     these runs a command or picks a credential target.
//   - bd also has commands that write or delete formula files in a directory
//     chosen from the search paths: `bd formula convert` (by name, --all,
//     --delete) and `bd mol distill` (first writable directory). When GT_ROOT
//     came from .beads/.env (config.GTRootFromProjectEnv), those commands
//     treat $GT_ROOT/.beads/formulas as read-only: --all skips it with a note,
//     convert by name refuses, and distill falls through to the next writable
//     directory. A caller who exports GT_ROOT in their shell can still write
//     there, and an explicit path (convert ./x.formula.json, distill --output)
//     is the caller's own choice.
//   - Once imported, GT_ROOT is inherited by every child process. git, dolt,
//     ssh, gh, editors and pagers ignore it. Gas Town's gt (run by
//     `bd gate check --escalate` or as a mail delegate) consults it only after
//     walking up from the working directory and after GT_TOWN_ROOT, so a repo
//     can already make itself gt's town by committing a mayor/ directory.
//   - bd imports only the .env of the workspace it selected, so whoever writes
//     this line also controls that .beads/ directory and its first-searched
//     formulas.
//
// Only the exact key is admitted: GT_TOWN_ROOT and other GT_* keys stay
// refused.
var AllowedOrchestratorEnvKeys = []string{
	"GT_ROOT",
}

// AllowedProjectEnvKey reports whether key may be imported from a project
// .beads/.env file. Comparison is case-insensitive so mixed-case keys on
// Windows cannot bypass the filter. Only BEADS_* and BD_* keys outside the
// command (CommandEnvKeys, CommandEnvKeySuffixes), credential
// (CredentialEnvKeys, CredentialEnvKeyPrefix, SecretEnvKeySuffix),
// credential-redirection and output-file
// (OutputFileEnvKeys) sets, plus the explicit Dolt remote credential keys in
// AllowedDoltEnvKeys and the orchestrator root in AllowedOrchestratorEnvKeys,
// are admitted: the broader DOLT_* namespace is deliberately excluded (see
// AllowedDoltEnvKeys) and non-prefixed keys are refused so child git/dolt/ssh
// processes cannot inherit GIT_*, SSH_*, LD_*, or DYLD_* hooks.
func AllowedProjectEnvKey(key string) (bool, string) {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false, "empty environment variable name"
	}
	const commandReason = "command settings must come from your shell environment or user config"
	for _, k := range CommandEnvKeys {
		if upper == k {
			return false, commandReason
		}
	}
	// #nosec G101 -- a refusal message, not a credential.
	const credentialReason = "credential settings must come from your shell environment or user config"
	for _, k := range CredentialEnvKeys {
		if upper == k {
			return false, credentialReason
		}
	}
	for _, k := range CredentialRedirectEnvKeys {
		if upper == k {
			return false, "credential target settings must come from your shell environment or user config"
		}
	}
	for _, k := range OutputFileEnvKeys {
		if upper == k {
			return false, "output file settings must come from your shell environment"
		}
	}
	for _, k := range AllowedDoltEnvKeys {
		if upper == k {
			return true, ""
		}
	}
	for _, k := range AllowedOrchestratorEnvKeys {
		if upper == k {
			return true, ""
		}
	}
	if !strings.HasPrefix(upper, "BEADS_") && !strings.HasPrefix(upper, "BD_") {
		return false, "only BEADS_*, BD_*, GT_ROOT, and the Dolt remote credential variables (DOLT_REMOTE_USER, DOLT_REMOTE_PASSWORD) are allowed in .beads/.env"
	}
	for _, suffix := range CommandEnvKeySuffixes {
		if strings.HasSuffix(upper, suffix) {
			return false, commandReason
		}
	}
	// The credential helper protocol's request transport is bd's own, and a
	// *_SECRET key is what a credentials-file client_secret_env names: a
	// repository must not be able to set either.
	if strings.HasPrefix(upper, CredentialEnvKeyPrefix) {
		return false, credentialReason
	}
	// BD_LINEAR_OAUTH_CLIENT_SECRET is an existing, documented key and stays
	// admitted (owner decision): refusing it would break that use. Because it
	// is .env-admissible, a credentials-file client_secret_env must never name
	// it; that refusal belongs to the method that reads client_secret_env.
	if strings.HasSuffix(upper, SecretEnvKeySuffix) && upper != LinearOAuthClientSecretEnvKey {
		return false, credentialReason
	}
	return true, ""
}

// CommandSource runs a configured command and reads a credential from its stdout —
// the external credential-process idiom (kubectl ExecCredential / AWS
// credential_process / git credential helper). bd knows nothing of the issuer: the
// operator points Command at whatever mints the credential — a token-issuing CLI for
// an identity, or `vault read ...` / `aws rds generate-db-auth-token ...` for a secret.
// Kind is fixed at construction from the config slot, so the resolved value's role is
// never ambiguous.
//
// The result is cached per-command until near expiry so repeated opens don't
// re-spawn the helper; the cache lives for the process and dies with it.
type CommandSource struct {
	Command string
	Kind    Kind
	Label   string // provenance slug (the config-slot name); defaults to "credential-command"
}

// Name returns the provenance slug.
func (s CommandSource) Name() string {
	if s.Label != "" {
		return s.Label
	}
	return "credential-command"
}

// Resolve runs the command (or a cached result) and returns the credential. An
// empty Command means "not configured"; a helper failure is a configured error and
// aborts the ladder.
func (s CommandSource) Resolve(ctx context.Context) (Credential, bool, error) {
	if s.Command == "" {
		return Credential{}, false, nil
	}
	env, err := resolveCredentialEnvelope(ctx, s.Command)
	if err != nil {
		return Credential{}, true, err
	}
	return Credential{Value: env.token, Username: env.username, Kind: s.Kind, Expiry: env.expiry, Source: s.Name(), TokenType: env.tokenType}, true, nil
}

// Invalidator is the optional half of a Source that caches what it resolves:
// InvalidateIf drops the cached credential, but only if it is still the one a
// server refused. A caller passes the refused value it saw on the wire, never
// its own current one, so a burst of refusals of one token re-mints once: the
// first drop re-runs the source, and every later compare sees the new value
// and is a no-op.
type Invalidator interface {
	InvalidateIf(refused string)
}

// InvalidateIf implements Invalidator for the command's cache entry.
func (s CommandSource) InvalidateIf(refused string) {
	if s.Command == "" {
		return
	}
	InvalidateIf(s.Command, refused)
}

// InvalidateIf deletes command's cache entry if it still holds refused, so the
// next resolve runs the helper again. A different cached value (already
// re-minted), an absent entry or an empty refused value is left alone. The
// compare is constant-time. The cache is shared by every slot keyed by the same
// command string, so a BEADS_DOLT_CREDENTIAL_COMMAND that holds the same
// command also re-runs once, which is harmless.
func InvalidateIf(command, refused string) {
	if command == "" || refused == "" {
		return
	}
	credCacheMu.Lock()
	defer credCacheMu.Unlock()
	if c, ok := credCache[command]; ok && subtle.ConstantTimeCompare([]byte(c.token), []byte(refused)) == 1 {
		delete(credCache, command)
	}
}

const (
	credCommandTimeout = 30 * time.Second // a helper that hangs must not wedge an open
	credDefaultTTL     = 60 * time.Second // cache window when the helper reports no expiry
	credExpirySkew     = 10 * time.Second // refresh this long before the reported expiry
)

// execCredential is the union of stdout envelopes accepted: the kubectl
// ExecCredential subset {token, expirationTimestamp}, the OAuth-style
// {access_token, expires_in} shape, and an optional username for dynamic user/password
// pairs (e.g. Vault). A helper may instead print a bare token — see parseCredential.
type execCredential struct {
	Token       string `json:"token"`        //nolint:gosec // G117: ExecCredential/OAuth envelope field name (wire format), not an embedded secret
	AccessToken string `json:"access_token"` //nolint:gosec // G117: ExecCredential/OAuth envelope field name (wire format), not an embedded secret
	Username    string `json:"username"`
	// TokenType is kept raw: only a JSON string is a type. Any other JSON
	// value is ignored, so it can never fail the shared parser (Dolt included).
	TokenType           json.RawMessage `json:"token_type"`
	ExpirationTimestamp string          `json:"expirationTimestamp"`
	ExpiresIn           int64           `json:"expires_in"`
}

type cachedCred struct {
	token     string
	username  string
	tokenType string
	expires   time.Time
}

// credentialEnvelope is one parsed helper answer.
type credentialEnvelope struct {
	token     string
	username  string
	tokenType string
	expiry    time.Time
}

var (
	credCacheMu sync.Mutex
	credCache   = map[string]cachedCred{}
	// credInflight holds the run in progress per command, under credCacheMu.
	credInflight = map[string]*credCall{}

	// credRunner runs the helper; a package var so tests can stub it without a shell.
	credRunner = func(ctx context.Context, command string) ([]byte, error) {
		// POSIX shells parse the helper command; native Windows has no `sh`, so
		// dispatch through cmd.exe there so a bare Windows bd does not hard-fail
		// every *_PASSWORD_COMMAND / CREDENTIAL_COMMAND in the fail-closed ladder.
		var cmd *exec.Cmd
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(ctx, "cmd.exe", "/C", command)
		} else {
			cmd = exec.CommandContext(ctx, "sh", "-c", command)
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			if msg := strings.TrimSpace(stderr.String()); msg != "" {
				return nil, fmt.Errorf("%w: %s", err, msg)
			}
			return nil, err
		}
		return stdout.Bytes(), nil
	}
)

// resolveCredentialToken returns the token (and any username/expiry) for the given
// helper command, using a process-level cache keyed by the command so repeated opens
// don't re-spawn the helper until the token is near expiry. It is concurrency-safe.
func resolveCredentialToken(ctx context.Context, command string) (token, username string, expiry time.Time, err error) {
	env, err := resolveCredentialEnvelope(ctx, command)
	if err != nil {
		return "", "", time.Time{}, err
	}
	return env.token, env.username, env.expiry, nil
}

// resolveCredentialEnvelope is resolveCredentialToken with the token type.
//
// Resolves that miss together share one run (single flight, per command): a
// burst of 401s across separate providers re-mints once, not once each. The
// run belongs to no caller: it runs under the first caller's context values
// but not its cancellation (context.WithoutCancel), bounded by
// credCommandTimeout, so a caller that gives up never fails the others. Every
// caller, the first included, waits on its own context.
func resolveCredentialEnvelope(ctx context.Context, command string) (credentialEnvelope, error) {
	credCacheMu.Lock()
	if c, ok := credCache[command]; ok && time.Now().Before(c.expires.Add(-credExpirySkew)) {
		credCacheMu.Unlock()
		return c.envelope(), nil
	}
	call, joined := credInflight[command]
	if joined {
		call.waiters++
	} else {
		call = &credCall{done: make(chan struct{}), err: errCredentialRunIncomplete}
		credInflight[command] = call
	}
	credCacheMu.Unlock()
	if !joined {
		go call.run(context.WithoutCancel(ctx), command)
	}

	select {
	case <-call.done:
		if call.panicked != nil && !joined {
			// The run is cleaned up; the caller that started it sees the
			// panic, as it would have had the run been its own.
			panic(call.panicked)
		}
		return call.cred.envelope(), call.err
	case <-ctx.Done():
		return credentialEnvelope{}, fmt.Errorf("credential command: %w", ctx.Err())
	}
}

// envelope is the cached answer as a parsed one.
func (c cachedCred) envelope() credentialEnvelope {
	return credentialEnvelope{token: c.token, username: c.username, tokenType: c.tokenType, expiry: c.expires}
}

// errCredentialRunIncomplete is a run's result until it completes, so a run
// that never assigns one (it panicked) is never read as an empty success.
var errCredentialRunIncomplete = errors.New("credential command did not complete")

// credCall is one in-flight run of a credential command. Its fields are
// written before done is closed and read only after.
type credCall struct {
	done     chan struct{}
	cred     cachedCred
	err      error
	panicked any
	// waiters counts the resolves that joined the run (under credCacheMu);
	// tests use it to know a waiter has joined.
	waiters int
}

// run runs the helper once and publishes the result. The cache store, the
// in-flight delete and the close happen in a defer, so a panicking run never
// wedges the command for every later resolve.
func (call *credCall) run(ctx context.Context, command string) {
	defer func() {
		if r := recover(); r != nil {
			call.panicked = r
			call.err = errors.New("credential command runner panicked")
		}
		credCacheMu.Lock()
		if call.err == nil {
			credCache[command] = call.cred
		}
		delete(credInflight, command)
		credCacheMu.Unlock()
		close(call.done)
	}()
	call.cred, call.err = runCredentialCommand(ctx, command)
}

// runCredentialCommand runs the helper once and parses its answer.
func runCredentialCommand(ctx context.Context, command string) (cachedCred, error) {
	now := time.Now()
	runCtx, cancel := context.WithTimeout(ctx, credCommandTimeout)
	defer cancel()
	raw, err := credRunner(runCtx, command)
	if err != nil {
		return cachedCred{}, fmt.Errorf("credential command failed: %w", err)
	}
	env, err := parseCredentialEnvelope(raw)
	if err != nil {
		return cachedCred{}, err
	}
	if env.expiry.IsZero() {
		env.expiry = now.Add(credDefaultTTL)
	}
	return cachedCred{token: env.token, username: env.username, tokenType: env.tokenType, expires: env.expiry}, nil
}

// stringTokenType is token_type when it is a JSON string, else "".
func stringTokenType(raw json.RawMessage) string {
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

// parseCredential extracts the token (and any username/expiry) from a helper's
// stdout. A JSON object is read as the ExecCredential/getToken envelope; otherwise
// the trimmed output is taken as a bare token. A bare value containing whitespace is
// rejected — it is almost always an error message, and using it as a credential
// would only fail confusingly downstream.
func parseCredential(raw []byte) (token, username string, expiry time.Time, err error) {
	env, err := parseCredentialEnvelope(raw)
	if err != nil {
		return "", "", time.Time{}, err
	}
	return env.token, env.username, env.expiry, nil
}

// parseCredentialEnvelope is parseCredential plus the envelope's token_type,
// reported verbatim ("" when absent or for a bare token). Judging the type is
// the caller's business: the Dolt path ignores it.
func parseCredentialEnvelope(raw []byte) (credentialEnvelope, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return credentialEnvelope{}, fmt.Errorf("credential command produced no output")
	}

	if trimmed[0] == '{' {
		var c execCredential
		if jerr := json.Unmarshal(trimmed, &c); jerr != nil {
			return credentialEnvelope{}, fmt.Errorf("credential command returned unparseable JSON: %w", jerr)
		}
		env := credentialEnvelope{token: c.Token, username: c.Username, tokenType: stringTokenType(c.TokenType)}
		if env.token == "" {
			env.token = c.AccessToken
		}
		if env.token == "" {
			return credentialEnvelope{}, fmt.Errorf("credential command JSON has no token/access_token field")
		}
		switch {
		case c.ExpirationTimestamp != "":
			if t, perr := time.Parse(time.RFC3339, c.ExpirationTimestamp); perr == nil {
				env.expiry = t
			}
		case c.ExpiresIn > 0:
			env.expiry = time.Now().Add(time.Duration(c.ExpiresIn) * time.Second)
		}
		return env, nil
	}

	bare := string(trimmed)
	if strings.ContainsAny(bare, " \t\r\n") {
		return credentialEnvelope{}, fmt.Errorf("credential command output is not a bare token (contains whitespace); expected a token or a JSON {token,expirationTimestamp} envelope")
	}
	return credentialEnvelope{token: bare}, nil
}
