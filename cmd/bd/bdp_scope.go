package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// bd bdp scope: the scope's two discovery reads (bdp-cli §7, ruled in
// gastownhall/bdp#735): the ServiceDescriptor, GET /, and the
// Capabilities, GET /sys/capabilities, both on the mandatory floor. It
// renders what they say and sends nothing else.

// bdpCapabilitiesID is the well-known /sys resource the capabilities are
// read from (core.lumen#Capabilities).
const bdpCapabilitiesID = "sys/capabilities"

var bdpScopeCmd = &cobra.Command{
	Use:   "scope",
	Short: "scope: the scope's service descriptor and capabilities",
	Long: `scope: what the scope says of itself, from its two discovery reads: the
service descriptor (GET /: the BDP version it speaks, and its revision) and
the capabilities (GET /sys/capabilities: the primitives it offers under
core, each with its limits, and what it says of the scope under scope).

Text shows the descriptor's members, then each capability with its limits.
json and raw print both answers as the service sent them, as
{"service": <descriptor>, "capabilities": <capabilities>}.

The operations, types and channels the scope's packages offer are listed
by bd reflect.

Examples:
  bd bdp scope
  bd bdp scope --output-mode json
  bd bdp scope --scope https://example.com/bdp`,
	Args:          cobra.NoArgs,
	SilenceUsage:  true,
	SilenceErrors: true,
	Annotations:   map[string]string{skipStoreAnnotation: "1"},
	RunE: func(cmd *cobra.Command, _ []string) error {
		mode, err := bdpOutputMode(cmd)
		if err != nil {
			return bdpLocalError("%v", err)
		}
		conn, serverURL, err := dialBDPScope(bdpScopeFlag)
		if err != nil {
			return err
		}
		ctx := context.Background()
		descriptor, err := conn.Descriptor(ctx)
		if err != nil {
			return bdpScopeReadError("the service descriptor (GET /)", serverURL, err)
		}
		res, err := conn.Get(ctx, bdpCapabilitiesID)
		if err != nil {
			return bdpScopeReadError("the capabilities (GET /"+bdpCapabilitiesID+")", serverURL, err)
		}
		if res.Representation == nil {
			return bdpReportProblem(os.Stdout, mode, "get "+bdpCapabilitiesID, serverURL, res.Status, res.Problem)
		}
		if mode == "text" {
			return bdpSanitized(os.Stdout, func(w io.Writer) error {
				return bdpPrintScope(w, serverURL, descriptor, res.Representation)
			})
		}
		both, err := json.Marshal(struct {
			Service      json.RawMessage `json:"service"`
			Capabilities json.RawMessage `json:"capabilities"`
		}{descriptor, res.Representation})
		if err != nil {
			return bdpLocalError("printing the answer: %v", err)
		}
		if err := bdpPrint(os.Stdout, mode, both, false); err != nil {
			return bdpLocalError("printing the answer: %v", err)
		}
		return nil
	},
}

func init() {
	bdpCmd.AddCommand(bdpScopeCmd)
}

// bdpScopeReadError reports a discovery read that did not answer. A
// refusal exits by bdp-cli §10 (3, 4 or 5); a read bd could not make, 5.
func bdpScopeReadError(what, serverURL string, err error) error {
	var pe *wire.ProblemError
	if !errors.As(err, &pe) {
		return bdpLocalError("reading %s from the BDP service at %s: %v", what, serverURL, err)
	}
	code := bdpExitOther
	switch {
	case pe.Code == "capability-not-supported":
		code = bdpExitNotSupported
	case pe.Status >= 400 && pe.Status < 500:
		code = bdpExitClientError
	}
	fmt.Fprintf(os.Stderr, "Error: the BDP service at %s refused %s: %v\n", serverURL, what, err) //nolint:gosec // G705: a terminal, not a browser context
	return &exitError{Code: code}
}

// bdpPrintScope writes the text view: the scope's URL and the descriptor's
// members as a property view, then the capabilities' body, one line per
// member of each of its objects (core: one per primitive, with its limits).
func bdpPrintScope(w io.Writer, serverURL string, descriptor, capabilities json.RawMessage) error {
	head, err := bdpObjectProperties(descriptor)
	if err != nil {
		return fmt.Errorf("the service descriptor is not an object: %v", err)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "scope:\t%s\n", serverURL)
	for _, p := range head {
		if string(bytes.TrimSpace(p.value)) == "null" {
			continue
		}
		fmt.Fprintf(tw, "%s:\t%s\n", p.key, bdpValueText(p.value))
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	// The capabilities are a representation (bdp-cli §7): what the scope
	// advertises is its body. A service that answers the bare object is
	// shown the same way.
	var rep struct {
		Body json.RawMessage `json:"body"`
	}
	body := capabilities
	if json.Unmarshal(capabilities, &rep) == nil && len(rep.Body) > 0 {
		body = rep.Body
	}
	members, err := bdpObjectProperties(body)
	if err != nil {
		return fmt.Errorf("the capabilities are not an object: %v", err)
	}
	fmt.Fprintf(w, "\ncapabilities:\n")
	for _, m := range members {
		if string(bytes.TrimSpace(m.value)) == "null" {
			continue
		}
		entries, err := bdpObjectProperties(m.value)
		if err != nil {
			// Not an object: one line, as a property view shows it.
			fmt.Fprintf(w, "  %s: %s\n", m.key, bdpValueText(m.value))
			continue
		}
		if len(entries) == 0 {
			fmt.Fprintf(w, "  %s: (none)\n", m.key)
			continue
		}
		fmt.Fprintf(w, "  %s:\n", m.key)
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		for _, e := range entries {
			fmt.Fprintf(tw, "    %s\t%s\n", e.key, bdpValueText(e.value))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	return nil
}
