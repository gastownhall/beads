package main

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/httpclient"
)

var authCmd = &cobra.Command{
	Use:     "auth",
	GroupID: "setup",
	Short:   "Inspect and manage the credential bd sends to an HTTP server",
	Long: `Inspect and manage the credential bd sends to an HTTP server (bd serve, or a
hosted beads service).

Every http request takes its bearer from one ladder, highest rung first,
and the first rung that is configured for the server wins:

  1. BEADS_HTTP_TOKEN=host[:port]=<token>
  2. BEADS_HTTP_TOKEN_COMMAND=host[:port]=<command that prints a token>
  3. the credentials file's [host:port] section (BEADS_CREDENTIALS_FILE,
     else ~/.config/beads/credentials): a password key, or a method key
  4. nothing: no Authorization header is sent

bd auth status shows which rung would be used, and why the others are not.
bd auth token prints the token itself, for scripts and debugging.
bd auth login and bd auth logout run the credentials-file method's login
and logout (a credential helper's, or a client_credentials mint and cache).

All four act on the server this workspace is connected to (.beads/http_target.json,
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
		// shown is how a rejection names the argument. An "@" may introduce
		// a credential (userinfo, or the opaque "https:alice:pw@host" that
		// parses with no userinfo at all), so such an argument is never
		// repeated, in any part, by any rejection.
		shown := strconv.Quote(rawURL)
		if strings.Contains(rawURL, "@") {
			shown = "(not shown: it contains \"@\", which may carry a credential)"
		}
		parsed, perr := url.Parse(rawURL)
		if perr != nil {
			// The parse error is not wrapped: url.Error repeats the input.
			if strings.Contains(rawURL, "@") {
				return httpclient.Target{}, "", errors.New("invalid url " + shown)
			}
			return httpclient.Target{}, "", fmt.Errorf("invalid url %q", rawURL)
		}
		if parsed.User != nil {
			return httpclient.Target{}, "", fmt.Errorf("url %s carries userinfo; a credential does not belong in the url", shown)
		}
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return httpclient.Target{}, "", fmt.Errorf("url %s must use http or https", shown)
		}
		if parsed.Host == "" || parsed.Hostname() == "" {
			return httpclient.Target{}, "", fmt.Errorf("url %s names no host (write it as scheme://host)", shown)
		}
		target := httpclient.Target{BaseURL: parsed}
		// The workspace's own server, named by url, is dialed as the
		// workspace dials it: from the workspace's own Target, with only the
		// url replaced. What belongs to the origin travels with it: the
		// sidecar's ca_file together with where it came from, so it is held
		// to the sidecar's rules (outside the checkout, never under /proc or
		// /dev) rather than trusted as an embedder's own CA, and the
		// plaintext grant, which a sidecar never gives. What belongs to the
		// mount the workspace connected to (the expected project and the
		// wire) travels only when url names that mount: another path on the
		// same server is another project.
		if dir := authBeadsDir(beadsDir); dir != "" {
			if ws, err := httpclient.LoadTarget(dir); err == nil && httpclient.Origin(ws.BaseURL) == httpclient.Origin(parsed) {
				sameMount := strings.TrimSuffix(ws.BaseURL.EscapedPath(), "/") == strings.TrimSuffix(parsed.EscapedPath(), "/")
				ws.BaseURL = parsed
				if !sameMount {
					ws.ExpectProjectID, ws.Protocol, ws.V0NotOffered = "", "", false
				}
				target = ws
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

// authStripControl drops control runes (C0, DEL, C1) and invalid UTF-8
// from a server-controlled value.
func authStripControl(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == utf8.RuneError {
			return -1
		}
		return r
	}, s)
}

// authSanitize renders a server-controlled value for output: control runes
// dropped, bounded.
func authSanitize(s string) string {
	const maxLen = 128
	s = authStripControl(s)
	if len(s) > maxLen {
		s = strings.ToValidUTF8(s[:maxLen], "") + "..."
	}
	return s
}
