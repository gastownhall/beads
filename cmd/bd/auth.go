package main

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/httpclient"
)

var authCmd = &cobra.Command{
	Use:     "auth",
	GroupID: "setup",
	Short:   "Inspect the credential bd sends to an HTTP server",
	Long: `Inspect the credential bd sends to an HTTP server (bd serve, or a hosted
beads service).

Every http request takes its bearer from one ladder, highest rung first,
and the first rung that is configured for the server wins:

  1. BEADS_HTTP_TOKEN=host[:port]=<token>
  2. BEADS_HTTP_TOKEN_COMMAND=host[:port]=<command that prints a token>
  3. the credentials file's [host:port] section (BEADS_CREDENTIALS_FILE,
     else ~/.config/beads/credentials): a password key, or a method key
  4. nothing: no Authorization header is sent

bd auth status shows which rung would be used, and why the others are not.
bd auth token prints the token itself, for scripts and debugging.

Both act on the server this workspace is connected to (.beads/http_target.json,
written by bd connect), or on the <url> given.`,
	SilenceUsage:  true,
	SilenceErrors: true,
	Annotations:   map[string]string{skipStoreAnnotation: "1"},
}

func init() {
	rootCmd.AddCommand(authCmd)
}

// authTarget resolves the server a bd auth verb acts on: rawURL when given,
// else the workspace's http_target.json under beadsDir (found from the
// working directory when beadsDir is ""). from describes where it came from,
// for the user.
func authTarget(rawURL, beadsDir string) (target httpclient.Target, from string, err error) {
	if rawURL != "" {
		parsed, perr := url.Parse(rawURL)
		if perr != nil {
			// The parse error is not wrapped: url.Error repeats the input,
			// userinfo and all. An "@" may introduce a credential, so such
			// an argument is not repeated at all.
			if strings.Contains(rawURL, "@") {
				return httpclient.Target{}, "", errors.New("invalid url (not shown: it contains \"@\", which may carry a credential)")
			}
			return httpclient.Target{}, "", fmt.Errorf("invalid url %q", rawURL)
		}
		if parsed.User != nil {
			// The userinfo may be a credential: never repeat it.
			parsed.User = nil
			return httpclient.Target{}, "", fmt.Errorf("url %s carries userinfo; a credential does not belong in the url", parsed.Redacted())
		}
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return httpclient.Target{}, "", fmt.Errorf("url %q must use http or https", parsed.Redacted())
		}
		if parsed.Host == "" || parsed.Hostname() == "" {
			return httpclient.Target{}, "", fmt.Errorf("url %q names no host", parsed.Redacted())
		}
		target := httpclient.Target{BaseURL: parsed}
		// The workspace's own server, named by url, keeps the CA the
		// workspace trusts it with.
		if dir := authBeadsDir(beadsDir); dir != "" {
			if ws, err := httpclient.LoadTarget(dir); err == nil && httpclient.Origin(ws.BaseURL) == httpclient.Origin(parsed) {
				target.CAFile = ws.CAFile
			}
		}
		return target, "the argument", nil
	}
	beadsDir = authBeadsDir(beadsDir)
	if beadsDir == "" {
		return httpclient.Target{}, "", errors.New("no beads workspace found here; pass the server's <url>")
	}
	target, err = httpclient.LoadTarget(beadsDir)
	if errors.Is(err, httpclient.ErrNotConnected) {
		return httpclient.Target{}, "", fmt.Errorf("%s is not connected to an HTTP server (bd connect <url>); pass the server's <url>", beadsDir)
	}
	if err != nil {
		return httpclient.Target{}, "", err
	}
	return target, httpclient.TargetPath(beadsDir), nil
}

// authBeadsDir is beadsDir, or the workspace found from the working
// directory when it is "".
func authBeadsDir(beadsDir string) string {
	if beadsDir != "" {
		return beadsDir
	}
	return beads.FindBeadsDir()
}

// authSanitize renders a server-controlled value for output: control runes
// dropped, bounded.
func authSanitize(s string) string {
	const maxLen = 128
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == utf8.RuneError {
			return -1
		}
		return r
	}, s)
	if len(s) > maxLen {
		s = strings.ToValidUTF8(s[:maxLen], "") + "..."
	}
	return s
}
