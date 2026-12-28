package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/steveyegge/beads/internal/httpclient"
)

var authTokenForce bool

var authTokenCmd = &cobra.Command{
	Use:   "token [<url>]",
	Short: "Print the bearer token bd would send to a server",
	Long: `Print the bearer token bd would send to a server, for scripts and debugging.

bd auth token walks the same credential ladder every http request does
(see bd auth --help), running BEADS_HTTP_TOKEN_COMMAND or a method if that
is the rung in use, and prints the token on stdout followed by a newline. It
always names the resolved server and the rung on stderr, never the token.
bd never logs the token.

Safety rules:
  - stdout is a terminal: refused unless --force, which prints it with a
    warning (a token on screen ends up in scrollback and screen shares).
  - no <url>: the server comes from the workspace's .beads/http_target.json,
    which a cloned repository can supply, so a script could be handed the
    token for a server it did not choose. Without <url> the token is printed
    only to a terminal (and so only with --force); scripts name the server.

--json prints {"origin", "source", "token"} instead.

Exit status: 0 on success; 1 when the server cannot be resolved, no
credential is configured for it, a rung fails, or a safety rule refuses.

Examples:
  curl -H "Authorization: Bearer $(bd auth token https://bd.example.com)" ...
  bd auth token --force                       # look at it, on a terminal`,
	Args:          cobra.MaximumNArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	Annotations:   map[string]string{skipStoreAnnotation: "1"},
	RunE: func(cmd *cobra.Command, args []string) error {
		opts := authTokenOptions{
			Force:            authTokenForce,
			JSON:             jsonOutput,
			StdoutIsTerminal: term.IsTerminal(int(os.Stdout.Fd())),
		}
		if len(args) == 1 {
			opts.URL = args[0]
		}
		if code := runAuthToken(getRootContext(), os.Stdout, os.Stderr, opts); code != authExitOK {
			return &exitError{Code: code}
		}
		return nil
	},
}

func init() {
	authTokenCmd.Flags().BoolVar(&authTokenForce, "force", false, "print the token even when stdout is a terminal")
	authCmd.AddCommand(authTokenCmd)
}

type authTokenOptions struct {
	URL              string
	BeadsDir         string // tests; "" finds the workspace from the working directory
	Force            bool
	JSON             bool
	StdoutIsTerminal bool
}

func runAuthToken(ctx context.Context, stdout, stderr io.Writer, opts authTokenOptions) int {
	if ctx == nil {
		ctx = context.Background()
	}
	fail := func(format string, args ...any) int {
		fmt.Fprintf(stderr, "Error: "+format+"\n", args...)
		return authExitError
	}
	target, from, err := authTarget(opts.URL, opts.BeadsDir)
	if err != nil {
		return fail("%v", err)
	}
	if opts.URL == "" && !opts.StdoutIsTerminal {
		return fail("without a <url>, bd auth token prints only to a terminal: the server comes from %s, which a cloned repository can supply; name the server: bd auth token <url>", from)
	}
	if opts.StdoutIsTerminal && !opts.Force {
		return fail("refusing to print a token to a terminal; pipe or redirect stdout, or pass --force")
	}
	p := httpclient.NewBearerProvider(target.BaseURL)
	origin := httpclient.Origin(target.BaseURL)
	token, err := p.Token(ctx)
	if err != nil {
		return fail("resolving the credential for %s: %v", origin, err)
	}
	if token == "" {
		return fail("no credential is configured for %s (bd auth status %s shows the ladder)", origin, target.String())
	}
	source := p.Source()
	fmt.Fprintf(stderr, "bd auth token: the credential for %s from %s\n", origin, source)
	if opts.StdoutIsTerminal {
		fmt.Fprintln(stderr, "Warning: printing a bearer token to a terminal; it stays in scrollback and is visible to anyone watching the screen.")
	}
	var werr error
	if opts.JSON {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		werr = enc.Encode(struct {
			Origin string `json:"origin"`
			Source string `json:"source"`
			Token  string `json:"token"`
		}{origin, source, token})
	} else {
		_, werr = io.WriteString(stdout, token+"\n")
	}
	if werr != nil {
		// A write error names the stream, never what was being written.
		return fail("writing the token to stdout failed: %v", werr)
	}
	return authExitOK
}
