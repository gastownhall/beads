package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/ui"
)

// bd pull: BDP `pull` (core.lumen#pull) on a source channel of the connected
// BDP service, read live over the sse transport and printed one event per
// line until the stream ends or bd is interrupted.

var pullAfter string

// bd pull and bd bdp pull are one command: bd bdp pull is BDP's pull
// primitive (bdp-cli.md §3), and bd pull its top-level alias, with the same
// flags, output and exit status. bd bdp pull also takes bd bdp's --scope.
var (
	pullCmd    = newPullCommand(true)
	bdpPullCmd = newPullCommand(false)
)

const pullLong = `Experimental: read a channel of the BDP service this workspace is connected
to (bd connect <url> --protocol bdp) as a live stream, with BDP pull on
<channel>/-/pull and the sse transport. The channel defaults to sys/changes,
the scope's changefeed. Each event is printed as it arrives, until the stream
ends or you interrupt bd.

  --after <cursor>  resume after this cursor (exclusive); for bd serve's
                    changefeed the cursor is an event's sequence number

Output (--output-mode): text (the default: one line per event, its
ordinal, time, kind and subject), raw (each event as one line of compact
JSON, as sent; --json is raw) or json (each event pretty). The
bdp.output-mode setting changes the default (see bd bdp --help).

Exit status: 0 the stream ended or was interrupted; 3 the service has no such
channel or does not offer pull; 4 the service refused the request; 1 bd could
not open the stream.

Examples:
  bd pull
  bd pull --after 120
  bd pull sys/changes`

func newPullCommand(top bool) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pull [channel]",
		Short: "pull: stream a channel's events (default sys/changes)",
		Long:  pullLong,
		Args:  cobra.MaximumNArgs(1),
		// Like call, pull reaches only the http sidecar, never a local store.
		Annotations:   map[string]string{skipStoreAnnotation: "1"},
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE:          runPullCommand,
	}
	if top {
		cmd.GroupID = "advanced"
		cmd.Short = "Experimental: stream a channel's events from the connected BDP service (bd bdp pull)"
		addOutputModeFlag(cmd)
	}
	cmd.Flags().StringVar(&pullAfter, "after", "", "resume after this cursor (exclusive)")
	return cmd
}

func runPullCommand(cmd *cobra.Command, args []string) error {
	evt := metrics.NewCommandEvent("pull")
	defer func() {
		if c := metrics.Global(); c != nil {
			c.CloseEventAndAdd(evt)
		}
	}()
	mode, err := bdpOutputMode(cmd)
	if err != nil {
		return HandleError("%v", err)
	}
	channel := wire.BDPChangesPath
	if len(args) == 1 {
		ch, err := wire.ParsePathID(args[0])
		if err != nil {
			return HandleError("%v", err)
		}
		channel = ch
	}
	c, err := dialCallerFor(cmd)
	if err != nil {
		return err
	}
	c.mode = mode
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runPull(ctx, c, channel, pullAfter)
}

func init() {
	rootCmd.AddCommand(pullCmd)
	bdpCmd.AddCommand(bdpPullCmd)
}

// runPull opens the stream and prints each event's data as one line until
// the stream ends or ctx is canceled.
func runPull(ctx context.Context, c *caller, channel, after string) error {
	stream, err := c.conn.Pull(ctx, channel, after)
	if err != nil {
		var prob *wire.ProblemError
		if errors.As(err, &prob) {
			code := callExitFailed
			if prob.Status == 404 || prob.Status == 405 || prob.Status == 501 {
				code = callExitNotOffered
			}
			fmt.Fprintf(os.Stderr, "Error: the BDP service at %s refused pull on %s: %v\n", c.serverURL, channel, err)
			return &exitError{Code: code}
		}
		return HandleError("%v", err)
	}
	defer stream.Close()
	for {
		ev, err := stream.Next()
		if err != nil {
			// The service closing the stream, or the operator interrupting bd,
			// ends the pull cleanly.
			if ctx.Err() != nil || errors.Is(err, io.EOF) {
				return nil
			}
			return HandleError("pull on %s: %v", channel, err)
		}
		if err := printPullEvent(os.Stdout, c.mode, ev.Data); err != nil {
			return HandleError("printing the event: %v", err)
		}
	}
}

// printPullEvent prints one event in the output mode. raw (and an empty
// mode) is one line of compact JSON, anything not JSON as it came; json is
// the event pretty; text is one line: the event's ordinal, time, kind and
// subject, or its compact JSON when it has none of them.
func printPullEvent(w io.Writer, mode string, data []byte) error {
	var buf bytes.Buffer
	switch mode {
	case "json":
		if json.Indent(&buf, data, "", "  ") == nil {
			buf.WriteByte('\n')
			_, err := w.Write(buf.Bytes())
			return err
		}
	case "text", "markdown":
		// An event is one line in both: a stream has no document to lay
		// out.
		if line, ok := pullEventLine(data); ok {
			_, err := fmt.Fprintln(w, ui.SanitizeForTerminal(line))
			return err
		}
	}
	line := data
	if json.Compact(&buf, data) == nil {
		line = buf.Bytes()
	} else {
		// Not JSON, so not a value a program reads back: the service's
		// bytes, with nothing left in them that acts on the terminal.
		line = []byte(ui.SanitizeForTerminal(string(data)))
	}
	_, err := fmt.Fprintf(w, "%s\n", line)
	return err
}

// pullEventLine is a change event on one line, ordinal, time, kind and
// subject id@rev, tab-separated. ok is false for an event with none of them.
func pullEventLine(data []byte) (string, bool) {
	var e struct {
		Ordinal json.RawMessage `json:"ordinal"`
		At      string          `json:"at"`
		Kind    string          `json:"kind"`
		Subject struct {
			ID  string `json:"id"`
			Rev string `json:"rev"`
		} `json:"subject"`
	}
	if json.Unmarshal(data, &e) != nil || (len(e.Ordinal) == 0 && e.At == "" && e.Kind == "" && e.Subject.ID == "") {
		return "", false
	}
	subject := e.Subject.ID
	if e.Subject.Rev != "" {
		subject += "@" + e.Subject.Rev
	}
	cells := []string{string(e.Ordinal), e.At, e.Kind, subject}
	for i, c := range cells {
		if c == "" {
			cells[i] = "-"
		}
	}
	return strings.Join(cells, "\t"), true
}
