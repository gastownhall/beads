package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"

	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/remedy"
)

// bd show <path id> (gastownhall/beads#8715). A positional selector holding
// `/` is a BDP path id, such as `issues/team-a/bd-42`. It is never resolved as
// a bd ID: bd reads it exactly as given with BDP `get` from the BDP service
// the workspace is connected to (`bd connect <url> --protocol bdp`), and
// prints the representation the service answers. A workspace that is not
// connected over BDP refuses, since nothing else can address a path id.
// `--id <literal>` stays literal, as it always was.
//
// A path id may pin a revision, `issues/team-a/bd-42@REV` (#8714): bd splits
// it with wire.ParseRef, the parser every ref<T> argument shares, and reads
// that revision (`?revision=REV`). The service must answer the pinned
// revision; one that answers another (or will not say which) is an error,
// never shown as if it were the revision asked for.

// showExitNotFound is a path id the service has no resource at (404) or
// whose resource is retired (410).
const showExitNotFound = 3

// pathIDSelectors reports whether args (the positional selectors) name path
// ids. Mixing path ids with bd IDs, or with --id, is refused: the two are
// read from different places.
func pathIDSelectors(args, idFlags []string) (bool, error) {
	n := 0
	for _, a := range args {
		if wire.IsPathID(a) {
			n++
		}
	}
	switch {
	case n == 0:
		return false, nil
	case n != len(args) || len(idFlags) > 0:
		return true, errors.New("path ids (with \"/\") cannot be mixed with bd IDs or --id in one bd show")
	}
	return true, nil
}

// unpinnedBDIDs returns the bd-ID selectors in args with any `@current` or
// `@unpinned` suffix removed, and refuses one that pins a revision: bd's own
// backends (embedded, Dolt server, v0 HTTP) keep no revision a read can
// select, so a pinned read could only be answered with the current state.
// An ID that really contains `@` stays reachable through --id, which is
// literal.
func unpinnedBDIDs(args []string) ([]string, error) {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if !strings.Contains(a, wire.RefRevisionSeparator) {
			out = append(out, a)
			continue
		}
		ref, err := wire.ParseRef(a)
		if err != nil {
			return nil, fmt.Errorf("%v (an ID that contains %q is read with --id)", err, wire.RefRevisionSeparator)
		}
		if ref.Pinned() {
			// The ID came from the command line, so it is pasted into the
			// suggested command only as a word the shell reads back unchanged.
			id, note := remedy.CommandArg(runtime.GOOS, ref.ID, "<id>")
			return nil, fmt.Errorf("%s pins revision %q, but bd IDs have no pinned reads: only a BDP path id (with \"/\") on a workspace connected over BDP takes @REV. Read the current revision with 'bd show %s'%s, or use --id for an ID that contains %q", remedy.PrintedValue(a), ref.Rev, id, note, wire.RefRevisionSeparator)
		}
		out = append(out, ref.ID)
	}
	return out, nil
}

// runShowPathIDs reads each path id with BDP `get` and prints the
// representations: indented one after another, or under --json a JSON array
// in selector order.
func runShowPathIDs(ids []string) error {
	refs := make([]wire.Ref, 0, len(ids))
	for _, id := range ids {
		ref, err := wire.ParseRef(id)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		refs = append(refs, ref)
	}
	beadsDir := resolveInitBeadsDir()
	if beadsDir == "" {
		return HandleErrorRespectJSON("cannot resolve a workspace directory (set BEADS_DIR, or run from inside a workspace)")
	}
	target, err := httpclient.LoadTarget(beadsDir)
	if errors.Is(err, httpclient.ErrNotConnected) {
		return HandleErrorRespectJSON("%s is a path id, which names a resource of a BDP service; %s is not connected to one (run `bd connect <url> --protocol bdp`)", ids[0], beadsDir)
	}
	if err != nil {
		return HandleErrorRespectJSON("reading %s: %v", httpclient.TargetFileName, err)
	}
	if target.Protocol != string(wire.ProtocolBDP) {
		return HandleErrorRespectJSON("%s is a path id, which names a resource of a BDP service; %s is connected over v0, which has none (reconnect with `bd connect <url> --protocol bdp`)", ids[0], beadsDir)
	}
	// get is BDP's own read, not a v0 operation: no project pin (a v0
	// handshake check) applies, and it is offered whether or not the
	// service carries bd's v0 operations.
	target.ExpectProjectID = ""
	target.V0NotOffered = false
	conn, err := httpclient.Dial(target, httpclient.DialOptions{
		UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix,
	})
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}

	reps := make([]json.RawMessage, 0, len(ids))
	for _, ref := range refs {
		id := ref.String()
		res, err := conn.GetRef(context.Background(), ref)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if res.Representation == nil {
			msg := fmt.Sprintf("the BDP service at %s has no resource %s (%d%s)", target.String(), id, res.Status, problemSummary(res.Problem))
			if res.Status != 404 && res.Status != 410 {
				msg = fmt.Sprintf("the BDP service at %s refused get %s (%d%s)", target.String(), id, res.Status, problemSummary(res.Problem))
			}
			if jsonOutput {
				_ = printCallJSON(json.RawMessage(`{"problem":` + string(res.Problem) + `}`))
			} else {
				fmt.Fprintf(os.Stderr, "Error: %s\n", msg)
			}
			if res.Status == 404 || res.Status == 410 {
				return &exitError{Code: showExitNotFound}
			}
			return &exitError{Code: 1}
		}
		reps = append(reps, res.Representation)
	}
	if jsonOutput {
		raw, err := json.Marshal(reps)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		return printCallJSON(raw)
	}
	for _, rep := range reps {
		if err := printCallJSON(rep); err != nil {
			return HandleError("printing the answer: %v", err)
		}
	}
	return nil
}
