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
	"syscall"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/metrics"
)

// bd pull: BDP `pull` (core.lumen#pull) on a source channel of the connected
// BDP service, read live over the sse transport and printed one event per
// line until the stream ends or bd is interrupted.

var pullAfter string

var pullCmd = &cobra.Command{
	Use:     "pull [channel]",
	GroupID: "advanced",
	Short:   "Experimental: stream a channel's events from the connected BDP service",
	Long: `Experimental: read a channel of the BDP service this workspace is connected
to (bd connect <url> --protocol bdp) as a live stream, with BDP pull on
<channel>/-/pull and the sse transport. The channel defaults to sys/changes,
the scope's changefeed. Each event is printed as one line of JSON, as the
service sent it, until the stream ends or you interrupt bd.

  --after <cursor>  resume after this cursor (exclusive); for bd serve's
                    changefeed the cursor is an event's sequence number

Exit status: 0 the stream ended or was interrupted; 3 the service has no such
channel or does not offer pull; 4 the service refused the request; 1 bd could
not open the stream.

Examples:
  bd pull
  bd pull --after 120
  bd pull sys/changes`,
	Args:          cobra.MaximumNArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	// Like call, pull reaches only the http sidecar, never a local store.
	Annotations: map[string]string{skipStoreAnnotation: "1"},
	RunE: func(cmd *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("pull")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()
		channel := wire.BDPChangesPath
		if len(args) == 1 {
			ch, err := wire.ParsePathID(args[0])
			if err != nil {
				return HandleError("%v", err)
			}
			channel = ch
		}
		c, err := dialCaller()
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runPull(ctx, c, channel, pullAfter)
	},
}

func init() {
	pullCmd.Flags().StringVar(&pullAfter, "after", "", "resume after this cursor (exclusive)")
	rootCmd.AddCommand(pullCmd)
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
		// One event per line: JSON compacted, anything else as it came.
		line := ev.Data
		var buf bytes.Buffer
		if json.Compact(&buf, ev.Data) == nil {
			line = buf.Bytes()
		}
		if _, err := fmt.Fprintf(os.Stdout, "%s\n", line); err != nil {
			return HandleError("printing the event: %v", err)
		}
	}
}
