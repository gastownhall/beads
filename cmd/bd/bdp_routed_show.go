package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/steveyegge/beads/internal/bdpmd"
	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
)

// This file is bd show's answer on a native BDP service: the selector that
// asks for the resource's relationships with it, and how they print.
//
// The two selector clauses and the answer's `outbound` and `inbound`
// members are the sketch on gastownhall/bdp#770. They are not Core. bd
// sends them only to a service that advertises bdproute.CapRelationships.

// routedShowSelector is the selector of a show's get, or nil when the get
// carries none.
func routedShowSelector(req bdproute.Request) json.RawMessage {
	sel := map[string]any{}
	if len(req.Expand) > 0 {
		sel["expand"] = req.Expand
	}
	if req.Outbound != nil {
		sel["outbound"] = req.Outbound
	}
	if req.Inbound != nil {
		sel["inbound"] = req.Inbound
	}
	if len(sel) == 0 {
		return nil
	}
	raw, _ := json.Marshal(sel)
	return raw
}

// routedEdges is one direction of a resource's relationships, as the
// service returned it: the edges, and how many there are in all.
type routedEdges struct {
	Total int          `json:"total"`
	Items []routedEdge `json:"items"`
}

// routedEdge is one relationship: its type path, its own id, a reference
// to the resource at the far end and, where the service returned one, a
// summary of that resource.
type routedEdge struct {
	Type string `json:"type"`
	ID   struct {
		ID string `json:"id"`
	} `json:"id"`
	Far struct {
		ID string `json:"id"`
	} `json:"far"`
	Rep *struct {
		Type string `json:"type"`
		Body struct {
			Title    string `json:"title"`
			Status   string `json:"status"`
			Priority *int   `json:"priority"`
		} `json:"body"`
	} `json:"rep"`
}

// lastSegment is the last segment of a type path: rel/dependency/blocks is
// blocks, issue/bug is bug.
func lastSegment(typePath string) string {
	return typePath[strings.LastIndex(typePath, "/")+1:]
}

// routedPrintShow prints a show's answer. In the JSON modes that is the
// answer as the service gave it, relationships included. In text it is the
// resource's property view, then its relationships in the sections native
// bd show prints; in markdown, the resource as markdown, then one table of
// its relationships, each row led by how it is related. When bd show left relationships out without being
// asked to, it says so: on out in text and markdown, on errw in the JSON
// modes, where out holds only the answer.
func routedPrintShow(out, errw io.Writer, mode string, req bdproute.Request, rep json.RawMessage) error {
	if mode != "text" && mode != "markdown" {
		if err := bdpPrint(out, mode, rep, false); err != nil {
			return err
		}
		if req.NotShown != "" {
			fmt.Fprintf(errw, "Note: relationships are not shown: %s.\n", req.NotShown)
		}
		return nil
	}

	// The relationships print as sections, not as two more properties.
	props, err := bdpObjectProperties(rep)
	if err != nil {
		return fmt.Errorf("the answer is not an object: %v", err)
	}
	returned := map[string]*routedEdges{}
	reps := map[string][]json.RawMessage{}
	var resource bytes.Buffer
	resource.WriteByte('{')
	for _, p := range props {
		if p.key == "outbound" || p.key == "inbound" {
			var edges routedEdges
			var raw struct {
				Items []struct {
					Rep json.RawMessage `json:"rep"`
				} `json:"items"`
			}
			if err := json.Unmarshal(p.value, &edges); err != nil {
				return fmt.Errorf("the answer's %s relationships are not in a form bd reads: %v", p.key, err)
			}
			_ = json.Unmarshal(p.value, &raw)
			returned[p.key] = &edges
			for _, it := range raw.Items {
				reps[p.key] = append(reps[p.key], it.Rep)
			}
			continue
		}
		if resource.Len() > 1 {
			resource.WriteByte(',')
		}
		key, _ := json.Marshal(p.key)
		resource.Write(key)
		resource.WriteByte(':')
		resource.Write(p.value)
	}
	resource.WriteByte('}')

	// bare holds the edges whose far end came back as a reference only.
	// plain holds those whose far end has a summary but is not an issue:
	// it has no status and no priority, so it prints without them. from is
	// the direction each came in, and far its far end as the service gave
	// it, or a bare reference to it.
	type dependency = types.IssueWithDependencyMetadata
	bare := map[*dependency]bool{}
	plain := map[*dependency]bool{}
	from := map[*dependency]string{}
	far := map[*dependency]json.RawMessage{}
	asked := map[string]*bdproute.EdgeSelect{"outbound": req.Outbound, "inbound": req.Inbound}
	deps := func(direction string) []*dependency {
		edges := returned[direction]
		if asked[direction] == nil || edges == nil {
			return nil
		}
		list := make([]*dependency, 0, len(edges.Items))
		for i, e := range edges.Items {
			dep := &dependency{DependencyType: types.DependencyType(lastSegment(e.Type))}
			dep.ID = e.Far.ID
			from[dep] = direction
			if e.Rep == nil {
				bare[dep] = true
				far[dep], _ = json.Marshal(map[string]any{"id": map[string]string{"id": e.Far.ID}})
			} else {
				dep.Title = e.Rep.Body.Title
				dep.Status = types.Status(e.Rep.Body.Status)
				dep.IssueType = types.IssueType(lastSegment(e.Rep.Type))
				if e.Rep.Body.Priority != nil {
					dep.Priority = *e.Rep.Body.Priority
				}
				plain[dep] = e.Rep.Body.Status == "" && e.Rep.Body.Priority == nil
				far[dep] = reps[direction][i]
			}
			list = append(list, dep)
		}
		return list
	}
	// unread reports a far end bd asked for a summary of and got none: it
	// is retired, or the service will not show it.
	unread := func(dep *dependency) bool {
		return bare[dep] && asked[from[dep]].Far != nil
	}

	// The sections, as native bd show has them, with one RELATED section
	// for both directions: the relationship reads the same from either end.
	type section struct {
		heading, glyph string
		deps           []*dependency
	}
	var sections []section
	related := map[string]*dependency{}
	for _, direction := range []string{"outbound", "inbound"} {
		for _, sec := range groupDepSections(deps(direction), direction == "outbound", related) {
			sections = append(sections, section{sec.Heading, sec.Glyph, sec.Deps})
		}
	}
	if len(related) > 0 {
		ids := make([]string, 0, len(related))
		for id := range related {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		sec := section{heading: "RELATED", glyph: "↔"}
		for _, id := range ids {
			sec.deps = append(sec.deps, related[id])
		}
		sections = append(sections, sec)
	}

	// What is not on the page is said, never left to be read as "none".
	var notes []string
	for _, direction := range []string{"outbound", "inbound"} {
		edges := returned[direction]
		switch {
		case asked[direction] == nil:
		case edges == nil:
			notes = append(notes, fmt.Sprintf("%s: not shown: the service did not return them", direction))
		case edges.Total > len(edges.Items):
			notes = append(notes, fmt.Sprintf("%s: %d of %d shown", direction, len(edges.Items), edges.Total))
		}
	}
	if req.NotShown != "" {
		notes = append(notes, "not shown: "+req.NotShown)
	}

	if mode == "markdown" {
		// One table for every relationship, each row led by how it is
		// related, in the order of the native sections.
		opts := bdpmd.Options{Scope: bdpAnswerScope}
		var relations []string
		var items []json.RawMessage
		for _, sec := range sections {
			for _, dep := range sec.deps {
				relations = append(relations, strings.ToLower(sec.heading))
				items = append(items, far[dep])
				if unread(dep) {
					notes = append(notes, dep.ID+": cannot be read")
				}
			}
		}
		body, err := bdpmd.LabeledResourceTable("relation", relations, items, opts)
		if err != nil {
			return err
		}
		if len(notes) > 0 {
			body = strings.TrimLeft(body+"\n\n"+bdpmd.Bullets(notes), "\n")
		}
		md, err := bdpmd.RenderWith(resource.Bytes(), opts, bdpmd.Section{Heading: "RELATIONSHIPS", Body: body})
		if err != nil {
			return err
		}
		return bdpWriteMarkdown(out, md)
	}

	if err := bdpPrintPropertyView(out, resource.Bytes()); err != nil {
		return err
	}
	for _, sec := range sections {
		fmt.Fprintf(out, "\n%s\n", ui.RenderBold(sec.heading))
		for _, dep := range sec.deps {
			switch {
			case plain[dep] && dep.Title != "":
				fmt.Fprintf(out, "  %s %s: %s\n", sec.glyph, dep.ID, dep.Title)
			case plain[dep]:
				fmt.Fprintf(out, "  %s %s\n", sec.glyph, dep.ID)
			case !bare[dep]:
				fmt.Fprintln(out, formatDependencyLine(sec.glyph, dep))
			case unread(dep):
				fmt.Fprintf(out, "  %s %s %s\n", sec.glyph, dep.ID, ui.RenderMuted("(cannot be read)"))
			default:
				fmt.Fprintf(out, "  %s %s\n", sec.glyph, dep.ID)
			}
		}
	}
	if len(notes) > 0 {
		fmt.Fprintf(out, "\n%s\n", ui.RenderBold("RELATIONSHIPS"))
		for _, n := range notes {
			fmt.Fprintf(out, "  %s\n", ui.RenderMuted(n))
		}
	}
	return nil
}

// routedSendGetMany is bd show with several ids: one call of the standard
// library's show, stdlib/show, or of an earlier name on a service that has
// not moved to it (req.Operation, qualified by its package, as the route
// picked it), with the ids
// under the argument that operation names them by. The
// resources it found print one after another in text and markdown, and as
// one JSON array in the JSON modes, in the order they were asked for. An
// id that did not resolve is named on stderr, as natively, and the exit
// is 1 only when none did.
func routedSendGetMany(ctx context.Context, conn *httpclient.Conn, mode, serverURL string, req bdproute.Request) error {
	showOp := wire.PackagesPath + req.Operation
	refs := make([]map[string]string, 0, len(req.Refs))
	for _, id := range req.Refs {
		refs = append(refs, map[string]string{"id": id})
	}
	called, err := conn.Call(ctx, showOp, []wire.CallArgument{{Name: bdproute.ManyArgument(req.Operation), Value: refs}})
	if err != nil {
		return bdpLocalError("%v", err)
	}
	if called.Problem != nil {
		return bdpReportProblem(os.Stdout, mode, showOp, serverURL, called.Status, called.Problem)
	}
	var outcome struct {
		Value struct {
			Found []struct {
				Resource json.RawMessage `json:"resource"`
			} `json:"found"`
			Missing []struct {
				Ref struct {
					ID string `json:"id"`
				} `json:"ref"`
				Retired bool `json:"retired"`
			} `json:"missing"`
		} `json:"value"`
	}
	if called.Kind != "success" || json.Unmarshal(called.Outcome, &outcome) != nil {
		return bdpLocalError("%s at %s did not answer with what it found: %s", showOp, serverURL, bytes.TrimSpace(called.Outcome))
	}
	for _, m := range outcome.Value.Missing {
		if m.Retired {
			fmt.Fprintf(os.Stderr, "Issue %s not found: it was removed\n", m.Ref.ID)
		} else {
			fmt.Fprintf(os.Stderr, "Issue %s not found\n", m.Ref.ID)
		}
	}
	found := outcome.Value.Found
	if len(found) == 0 {
		return &exitError{Code: 1}
	}
	if mode != "text" && mode != "markdown" {
		all := make([]json.RawMessage, 0, len(found))
		for _, hit := range found {
			all = append(all, hit.Resource)
		}
		raw, _ := json.Marshal(all)
		if err := bdpPrint(os.Stdout, mode, raw, false); err != nil {
			return bdpLocalError("printing the answer: %v", err)
		}
		fmt.Fprintf(os.Stderr, "Note: relationships are not shown: %s.\n", req.NotShown)
		return nil
	}
	one := req
	one.NotShown = ""
	for i, hit := range found {
		if i > 0 {
			fmt.Fprintln(os.Stdout)
		}
		if err := routedPrintShow(os.Stdout, os.Stderr, mode, one, hit.Resource); err != nil {
			return bdpLocalError("printing the answer: %v", err)
		}
	}
	fmt.Fprintf(os.Stdout, "\nNote: relationships are not shown: %s.\n", req.NotShown)
	return nil
}
