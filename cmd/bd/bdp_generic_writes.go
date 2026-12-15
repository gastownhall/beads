package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/validation"
)

// The writes that are not one issue's own fields, on a native BDP service
// (gastownhall/bdp#810): bd priority and bd q, which are another command's
// routed form; several ids in one bd delete or bd update; bd batch; bd
// label with several ids or labels; bd import; and bd edit. Each is one
// request. What changes several resources goes as one call of the standard
// library's delete or batch, never as one request for each.

// bdpBatchOp is the path of the standard library's batch.
const bdpBatchOp = wire.StdlibCallPrefix + bdproute.BatchOperation

// bdpBatchResult is one item's fate (stdlib.lumen#BatchResult).
type bdpBatchResult struct {
	ID      string `json:"id"`
	Outcome struct {
		Kind    string          `json:"kind"`
		Value   json.RawMessage `json:"value"`
		Problem json.RawMessage `json:"problem"`
		Error   json.RawMessage `json:"error"`
		Reason  string          `json:"reason"`
	} `json:"outcome"`
}

// bdpProblemReporter prints a service's Problem and picks the exit code.
type bdpProblemReporter func(what string, status int, problem json.RawMessage) error

// bdpSendBatch sends items as one batch and returns one result for each,
// in item order. atomic says all of them commit or none; without it each
// item stands alone. A refusal of the whole request is reported and
// returned as the error. value is the call's value as the service wrote it.
func bdpSendBatch(ctx context.Context, conn *httpclient.Conn, serverURL string, items []bdproute.BatchItem, atomic bool, report bdpProblemReporter) (results []bdpBatchResult, value json.RawMessage, err error) {
	args := []wire.CallArgument{{Name: "items", Value: items}}
	if atomic {
		args = append(args, wire.CallArgument{Name: "atomic", Value: true})
	}
	called, err := conn.Call(ctx, bdpBatchOp, args)
	if err != nil {
		return nil, nil, bdpLocalError("%v", err)
	}
	if called.Problem != nil {
		return nil, nil, report(bdpBatchOp, called.Status, called.Problem)
	}
	var outcome struct {
		Value json.RawMessage `json:"value"`
	}
	var answered []bdpBatchResult
	short := func() ([]bdpBatchResult, json.RawMessage, error) {
		return nil, nil, bdpLocalError("%s at %s did not answer with one result for each of the %d items: %s", bdpBatchOp, serverURL, len(items), bytes.TrimSpace(called.Outcome))
	}
	if called.Kind != "success" || json.Unmarshal(called.Outcome, &outcome) != nil || json.Unmarshal(outcome.Value, &answered) != nil || len(answered) != len(items) {
		return short()
	}
	// A result names its item by the id bd gave it, whatever the order.
	byID := map[string]bdpBatchResult{}
	for _, r := range answered {
		byID[r.ID] = r
	}
	results = make([]bdpBatchResult, 0, len(items))
	for _, it := range items {
		r, ok := byID[it.ID]
		if !ok {
			return short()
		}
		results = append(results, r)
	}
	return results, outcome.Value, nil
}

// bdpBatchFailed is the place of the item that made an atomic batch fail:
// the first fault or failure, else the first that is not a success. It is
// -1 when every item succeeded, which is the only way the batch committed.
func bdpBatchFailed(results []bdpBatchResult) int {
	other := -1
	for i, r := range results {
		switch r.Outcome.Kind {
		case "success":
		case "fault", "failure":
			return i
		default:
			if other < 0 {
				other = i
			}
		}
	}
	return other
}

// status is the HTTP status of the Problem an item faulted with, or 0.
func (r bdpBatchResult) status() int {
	var p struct {
		Status int `json:"status"`
	}
	_ = json.Unmarshal(r.Outcome.Problem, &p)
	return p.Status
}

// bdpReportBatchFailure says which item stopped an atomic batch, prints
// what the service said about it, and picks the exit code. what names the
// item.
func bdpReportBatchFailure(r bdpBatchResult, what string, report bdpProblemReporter) error {
	fmt.Fprintf(os.Stderr, "Error: nothing was changed. The batch is all or nothing, and %s failed.\n", what) //nolint:gosec // G705: a terminal, not a browser context
	return bdpReportItemFailure(r, report)
}

// bdpReportItemFailure prints what the service said about one item and
// picks the exit code.
func bdpReportItemFailure(r bdpBatchResult, report bdpProblemReporter) error {
	if len(r.Outcome.Problem) > 0 {
		status := r.status()
		if status == 0 {
			status = 400
		}
		return report("batch", status, r.Outcome.Problem)
	}
	detail := strings.TrimSpace(string(r.Outcome.Error))
	if detail == "" {
		detail = r.Outcome.Kind
		if r.Outcome.Reason != "" {
			detail += ": " + r.Outcome.Reason
		}
	}
	fmt.Fprintf(os.Stderr, "  %s\n", detail) //nolint:gosec // G705: a terminal, not a browser context
	return &exitError{Code: bdpExitClientError}
}

// routedReporter reports a Problem as the routed commands do.
func routedReporter(mode, serverURL string) bdpProblemReporter {
	return func(what string, status int, problem json.RawMessage) error {
		return bdpReportProblem(os.Stdout, mode, what, serverURL, status, problem)
	}
}

// batchItemResource is the id an item names as its resource, or "".
func batchItemResource(it bdproute.BatchItem) string {
	for _, a := range it.Arguments {
		if ref, ok := a.Value.(map[string]string); ok && a.Name == "resource" {
			return ref["id"]
		}
	}
	return ""
}

// routedSendUpdateMany is bd update with several ids: one atomic batch of
// one patch each. Every id changes or none does.
func routedSendUpdateMany(ctx context.Context, conn *httpclient.Conn, mode, serverURL string, req bdproute.Request) error {
	report := routedReporter(mode, serverURL)
	results, _, err := bdpSendBatch(ctx, conn, serverURL, req.Items, true, report)
	if err != nil {
		return err
	}
	if i := bdpBatchFailed(results); i >= 0 {
		return bdpReportBatchFailure(results[i], "the update of "+batchItemResource(req.Items[i]), report)
	}
	if mode != "text" && mode != "markdown" {
		values := make([]json.RawMessage, 0, len(results))
		for _, r := range results {
			values = append(values, r.Outcome.Value)
		}
		raw, _ := json.Marshal(values)
		if err := bdpPrint(os.Stdout, mode, raw, false); err != nil {
			return bdpLocalError("printing the answer: %v", err)
		}
		return nil
	}
	for _, it := range req.Items {
		fmt.Fprintf(os.Stdout, "%s Updated issue: %s\n", ui.RenderPass("✓"), batchItemResource(it))
	}
	return nil
}

// bdpDeleteOutcome is one target's fate (stdlib.lumen#DeleteOutcome).
type bdpDeleteOutcome struct {
	Ref struct {
		ID string `json:"id"`
	} `json:"ref"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// routedSendDeleteMany is bd delete with several ids: one call of the
// standard library's delete, stdlib/delete, or of an earlier name on a
// service that has not moved to it (req.Operation, qualified by its
// package, as the route picked it), with the ids under the argument that
// operation names them by. Each id has its own outcome, and one that was
// blocked or never existed does not stop the others. The exit is 1
// when any id was not deleted for such a reason, as natively.
func routedSendDeleteMany(ctx context.Context, conn *httpclient.Conn, mode, serverURL string, req bdproute.Request) error {
	refs := make([]map[string]string, 0, len(req.Refs))
	for _, id := range req.Refs {
		refs = append(refs, map[string]string{"id": id})
	}
	deleteOp := wire.PackagesPath + req.Operation
	args := []wire.CallArgument{{Name: bdproute.ManyArgument(req.Operation), Value: refs}}
	if req.Cascade {
		args = append(args, wire.CallArgument{Name: "cascade", Value: true})
	}
	if req.DryRun {
		args = append(args, wire.CallArgument{Name: "dryRun", Value: true})
	}
	called, err := conn.Call(ctx, deleteOp, args)
	if err != nil {
		return bdpLocalError("%v", err)
	}
	if called.Problem != nil {
		return bdpReportProblem(os.Stdout, mode, deleteOp, serverURL, called.Status, called.Problem)
	}
	var outcome struct {
		Value json.RawMessage `json:"value"`
	}
	var outcomes []bdpDeleteOutcome
	if called.Kind != "success" || json.Unmarshal(called.Outcome, &outcome) != nil || json.Unmarshal(outcome.Value, &outcomes) != nil {
		return bdpLocalError("%s at %s did not answer with an outcome for each id: %s", deleteOp, serverURL, bytes.TrimSpace(called.Outcome))
	}
	var done, failed []string
	for _, o := range outcomes {
		switch o.Status {
		case "deleted", "would-delete", "skipped":
			done = append(done, o.Ref.ID)
		default:
			failed = append(failed, o.Ref.ID)
		}
	}
	if mode != "text" && mode != "markdown" {
		if err := bdpPrint(os.Stdout, mode, outcome.Value, false); err != nil {
			return bdpLocalError("printing the answer: %v", err)
		}
	} else {
		if req.DryRun {
			fmt.Fprintf(os.Stdout, "Would delete: %d issues\n", len(done))
		} else {
			fmt.Fprintf(os.Stdout, "%s Deleted %d issue(s)\n", ui.RenderPass("✓"), len(done))
		}
		for _, o := range outcomes {
			switch o.Status {
			case "deleted", "would-delete":
				fmt.Fprintf(os.Stdout, "  %s\n", o.Ref.ID)
			case "skipped":
				fmt.Fprintf(os.Stdout, "  %s (already removed)\n", o.Ref.ID)
			}
		}
		if req.DryRun {
			fmt.Fprintf(os.Stdout, "Preview only: nothing was deleted. Pass --force to delete them.\n")
		}
	}
	for _, o := range outcomes {
		switch o.Status {
		case "not-found":
			fmt.Fprintf(os.Stderr, "Issue %s not found\n", o.Ref.ID)
		case "blocked":
			fmt.Fprintf(os.Stderr, "Issue %s was not deleted: %s\n", o.Ref.ID, o.Reason)
		}
	}
	if len(failed) > 0 {
		return &exitError{Code: 1}
	}
	return nil
}

// bdpRouterMode is the output mode of a command that is another command's
// routed form (bd priority, bd q, bd create-form): --output-mode when it is
// given, else underJSON under --json, else the bdp.output-mode setting when
// it asks for the service's answer, else text.
func bdpRouterMode(underJSON string) (string, error) {
	out, err := bdpGenericOutputMode()
	switch {
	case err != nil:
		return "", err
	case out != "":
		return out, nil
	case jsonOutput:
		return underJSON, nil
	}
	return "text", nil
}

// bdpPriority is bd priority ID N: bd update ID --priority N, through the
// same router and as the same one patch. The text line is the native one,
// without the issue's title, which is another read.
func bdpPriority(args []string) (handled bool, err error) {
	target, ok := bdpNativeTarget()
	if !ok {
		err = bdpOutputModeElsewhere()
		return err != nil, err
	}
	mode, err := bdpRouterMode("raw")
	if err != nil {
		return true, bdpLocalError("%v", err)
	}
	priority, err := validation.ValidatePriority(args[1])
	if err != nil {
		return true, bdpLocalError("%v", err)
	}
	in := bdproute.Input{Command: "update", IDs: []string{args[0]}, Now: time.Now(),
		Flags: map[string][]string{"priority": {strconv.Itoa(priority)}}}
	send := func(ctx context.Context, conn *httpclient.Conn, mode, serverURL string, req bdproute.Request) error {
		raw, _ := json.Marshal(req.Patch)
		res, err := conn.Patch(ctx, req.ID, raw, wire.WriteGuards{})
		if err != nil || res.Problem != nil || mode != "text" {
			return bdpReportWrite(mode, "patch", serverURL, res, err)
		}
		fmt.Printf("%s Set priority of %s to P%d\n", ui.RenderPass("✓"), formatFeedbackID(req.ID, ""), priority)
		return nil
	}
	return true, routedRunInput(mode, "update", in, []string{"priority"}, target, send)
}

// bdpQuick is bd q TITLE: bd create, through the same router and as the
// same one create, printing only the new id. --labels and --parent are
// refused for the reason bd create gives.
func bdpQuick(cmd *cobra.Command, args []string) (handled bool, err error) {
	target, ok := bdpNativeTarget()
	if !ok {
		err = bdpOutputModeElsewhere()
		return err != nil, err
	}
	// --json has never changed what bd q prints: the new id.
	mode, err := bdpRouterMode("text")
	if err != nil {
		return true, bdpLocalError("%v", err)
	}
	priorityStr, _ := cmd.Flags().GetString("priority")
	priority, err := validation.ValidatePriority(priorityStr)
	if err != nil {
		return true, bdpLocalError("%v", err)
	}
	issueType, _ := cmd.Flags().GetString("type")
	in := bdproute.Input{Command: "create", Title: strings.Join(args, " "), Now: time.Now(),
		Flags: map[string][]string{"priority": {strconv.Itoa(priority)}, "type": {issueType}}}
	planFlags := []string{"title", "priority", "type"}
	if cmd.Flags().Changed("labels") {
		in.Flags["labels"], _ = cmd.Flags().GetStringSlice("labels")
		planFlags = append(planFlags, "labels")
	}
	if cmd.Flags().Changed("parent") {
		parent, _ := cmd.Flags().GetString("parent")
		in.Flags["parent"] = []string{parent}
		planFlags = append(planFlags, "parent")
	}
	send := func(ctx context.Context, conn *httpclient.Conn, mode, serverURL string, req bdproute.Request) error {
		res, err := conn.Create(ctx, routedCreateDoc(req), "")
		if err != nil || res.Problem != nil || mode != "text" {
			return bdpReportWrite(mode, "create", serverURL, res, err)
		}
		id := writtenID(res.Answer)
		if id == "" {
			return bdpLocalError("create at %s did not answer with the new id: %s", serverURL, bytes.TrimSpace(res.Answer))
		}
		fmt.Println(id)
		return nil
	}
	return true, routedRunInput(mode, "create", in, planFlags, target, send)
}

// needBatch refuses unless the service reflects the standard library's
// batch, reading an old record again first. why says what needs it.
func (ws *bdpWorkspace) needBatch(ctx context.Context, why string) error {
	if !ws.profile.ReflectsStdlib(bdproute.BatchOperation) {
		ws.refresh(ctx)
	}
	if !ws.profile.ReflectsStdlib(bdproute.BatchOperation) {
		return ws.refuse(why + " need the standard library's operation batch, which this service does not offer")
	}
	return nil
}

// labelEditMany is bd label add and bd label remove for several issues or
// several labels: one batch of one put, or one delete, for each pair. An
// add is atomic: every label lands or none does. A remove is not, as it
// is not natively: a label that is not there is no reason to keep the
// others, so each delete stands alone and one that finds nothing is
// reported as unchanged.
func (ws *bdpWorkspace) labelEditMany(ctx context.Context, issueIDs, labels []string, operation string) error {
	if err := ws.needBatch(ctx, "several issues or several labels are several writes, which"); err != nil {
		return err
	}
	remove := operation == labelOperationRemoved
	var live []bdproute.Condition
	if remove && ws.profile.Advertises("delete.precondition") {
		// As for one label: where the service takes a guard, the delete
		// applies only to a live label.
		live = ws.liveGuard("name")
	}
	var items []bdproute.BatchItem
	var pairs []string
	for _, issueID := range issueIDs {
		for _, label := range labels {
			id, err := bdproute.LabelID(issueID, label)
			if err != nil {
				return bdpLocalError("%v", err)
			}
			n := strconv.Itoa(len(items) + 1)
			if remove {
				items = append(items, bdproute.DeleteItem(n, id, live))
			} else {
				items = append(items, bdproute.PutItem(n, id, bdproute.TypeLabel, map[string]any{"target": map[string]any{"id": issueID}, "name": label}))
			}
			pairs = append(pairs, fmt.Sprintf("the label %q on %s", label, issueID))
		}
	}
	results, value, err := bdpSendBatch(ctx, ws.conn, ws.serverURL, items, !remove, ws.problem)
	if err != nil {
		return err
	}
	ws.took(value)
	if i := bdpBatchFailed(results); i >= 0 && !remove {
		return bdpReportBatchFailure(results[i], pairs[i], ws.problem)
	}
	// A put answers the same whether the label was there or not, so an
	// add is reported as added. A delete that found no live label (404,
	// 410, or 412 from the guard) changed nothing.
	outcomes := make([]labelEditOutcome, 0, len(issueIDs))
	var failed error
	for i, issueID := range issueIDs {
		changed := make([]bool, len(labels))
		for j := range labels {
			r := results[i*len(labels)+j]
			switch status := r.status(); {
			case r.Outcome.Kind == "success":
				changed[j] = true
			case status == 404 || status == 410 || status == 412:
			case failed == nil:
				fmt.Fprintf(os.Stderr, "Error: %s was not removed. The other labels were.\n", pairs[i*len(labels)+j]) //nolint:gosec // G705: a terminal, not a browser context
				failed = bdpReportItemFailure(r, ws.problem)
			}
		}
		outcomes = append(outcomes, labelEditOutcome{issueID: issueID, labels: labels, changed: changed})
	}
	if failed != nil {
		return failed
	}
	return ws.print(func() error { return reportLabelEdit(outcomes, operation, jsonOutput) })
}

// bdpBatchLower turns bd batch's parsed lines into batch items: an update
// line is the patch bd update sends, and a create line the create bd
// create sends. A line that is issue behavior, or a key that is, refuses
// the whole batch before anything is sent, naming the line.
func (ws *bdpWorkspace) batchLower(ops []batchOp) (items []bdproute.BatchItem, refusal string, err error) {
	// lower is the one request the command line is on this service, which
	// must be its own primitive: anything else is not one batch item.
	lower := func(op batchOp, command string, in bdproute.Input, planFlags []string) (bdproute.Request, string, error) {
		plan, err := bdproute.BuildPlan(command, planFlags, len(in.IDs))
		if err != nil {
			return bdproute.Request{}, "", err
		}
		rt := bdproute.Choose(plan, ws.profile)
		if len(rt.Refused) > 0 {
			return bdproute.Request{}, fmt.Sprintf("line %d (%s): %s", op.line, op.raw, strings.Join(rt.Refused, "; ")), nil
		}
		if rt.Carrier != bdproute.Commands[command].Primitive {
			return bdproute.Request{}, fmt.Sprintf("line %d (%s): it would be sent as %s, which is not one item of a batch", op.line, op.raw, rt.Carrier), nil
		}
		req, err := bdproute.Lower(in, ws.profile)
		var needs *bdproute.NeedsError
		var refused *bdproute.RefusalError
		switch {
		case errors.As(err, &needs):
			return req, fmt.Sprintf("line %d (%s): %s", op.line, op.raw, needs.Error()), nil
		case errors.As(err, &refused):
			return req, fmt.Sprintf("line %d (%s): %s", op.line, op.raw, refused.Reason), nil
		}
		return req, "", err
	}
	now := time.Now()
	for _, op := range ops {
		label := strconv.Itoa(op.line)
		switch op.cmd {
		case "update":
			if len(op.args) < 2 {
				return nil, "", fmt.Errorf("line %d (%s): update requires <id> and at least one key=value", op.line, op.raw)
			}
			updates, perr := parseUpdateKVs(op.args[1:])
			if perr != nil {
				return nil, "", fmt.Errorf("line %d (%s): %w", op.line, op.raw, perr)
			}
			in := bdproute.Input{Command: "update", IDs: []string{op.args[0]}, Now: now, Flags: map[string][]string{}}
			var planFlags []string
			for _, key := range []string{"status", "priority", "title"} {
				if v, ok := updates[key]; ok {
					in.Flags[key] = []string{fmt.Sprint(v)}
					planFlags = append(planFlags, key)
					delete(updates, key)
				}
			}
			for key := range updates {
				// What is left is assignee or force.
				name := key
				if name != "assignee" {
					name = "force"
				}
				return nil, fmt.Sprintf("line %d (%s): %s= is issue behavior (a lease, or the close policy), which a batch of plain writes does not carry", op.line, op.raw, name), nil
			}
			req, refusal, err := lower(op, "update", in, planFlags)
			if err != nil || refusal != "" {
				return nil, refusal, err
			}
			items = append(items, bdproute.PatchItem(label, req))
		case "create":
			if len(op.args) < 3 {
				return nil, "", fmt.Errorf("line %d (%s): create requires <type> <priority> <title>", op.line, op.raw)
			}
			if _, perr := strconv.Atoi(op.args[1]); perr != nil {
				return nil, "", fmt.Errorf("line %d (%s): create: invalid priority %q: %w", op.line, op.raw, op.args[1], perr)
			}
			in := bdproute.Input{Command: "create", Title: strings.Join(op.args[2:], " "), Now: now,
				Flags: map[string][]string{"type": {op.args[0]}, "priority": {op.args[1]}}}
			req, refusal, err := lower(op, "create", in, []string{"title", "type", "priority"})
			if err != nil || refusal != "" {
				return nil, refusal, err
			}
			items = append(items, bdproute.CreateItem(label, req))
		default:
			return nil, fmt.Sprintf("line %d (%s): %s is an issue operation, and a batch of plain writes does not carry one. Run it as its own command", op.line, op.raw, strings.ReplaceAll(op.cmd, ".", " ")), nil
		}
	}
	return items, "", nil
}

// bdpBatch is bd batch: its lines as one atomic batch, in order. The
// answer is the native one: the count, and each line with what it wrote.
func bdpBatch(ctx context.Context, ops []batchOp, messageGiven bool) (handled bool, err error) {
	ws, err := openBDPWorkspace("batch")
	if ws == nil {
		return err != nil, err
	}
	if messageGiven {
		return true, ws.refuse("--message is the commit message of a local database, and a BDP request has no place for one")
	}
	items, refusal, err := ws.batchLower(ops)
	if err == nil && refusal != "" && ws.refresh(ctx) {
		items, refusal, err = ws.batchLower(ops)
	}
	if err != nil {
		return true, bdpLocalError("%v", err)
	}
	if refusal != "" {
		return true, ws.refuse(refusal)
	}
	if err := ws.needBatch(ctx, "its lines are several writes in one commit, which"); err != nil {
		return true, err
	}
	results, value, err := bdpSendBatch(ctx, ws.conn, ws.serverURL, items, true, ws.problem)
	if err != nil {
		return true, err
	}
	ws.took(value)
	if i := bdpBatchFailed(results); i >= 0 {
		return true, bdpReportBatchFailure(results[i], fmt.Sprintf("line %d (%s)", ops[i].line, ops[i].raw), ws.problem)
	}
	out := make([]batchOpResult, 0, len(ops))
	for i, op := range ops {
		target := batchItemResource(items[i])
		if target == "" {
			target = writtenID(results[i].Outcome.Value)
		}
		out = append(out, batchOpResult{Line: op.line, Op: op.cmd, Target: target})
	}
	return true, ws.print(func() error {
		if jsonOutput {
			return outputJSON(map[string]interface{}{"operations": len(out), "status": "ok", "results": out})
		}
		fmt.Printf("batch: %d operations committed\n", len(out))
		for _, r := range out {
			fmt.Printf("  line %d: %s %s\n", r.Line, r.Op, r.Target)
		}
		return nil
	})
}

// bdpImportAck is what import answers (core.lumen#ImportAck), as far as bd
// reads it.
type bdpImportAck struct {
	Complete bool `json:"complete"`
	Tallies  struct {
		Imported  int `json:"imported"`
		Skipped   int `json:"skipped"`
		Conflicts []struct {
			Ordinal int             `json:"ordinal"`
			ID      json.RawMessage `json:"id"`
			Reason  string          `json:"reason"`
		} `json:"conflicts"`
	} `json:"tallies"`
}

// bdpImportStream checks that r opens as a BDP export stream, the one bd
// export writes on a BDP service, and returns all of it. bd's own JSONL is
// converted before it gets here (runImportFromReader, bdp_format.go).
// projected says the stream calls itself a projected export: one whose
// records were cut down by a selector.
func bdpImportStream(r io.Reader) (stream []byte, projected bool, refusal string, err error) {
	br := bufio.NewReaderSize(r, 64*1024)
	var first []byte
	for len(bytes.TrimSpace(first)) == 0 {
		line, rerr := br.ReadBytes('\n')
		first = append(first, line...)
		if rerr != nil {
			if rerr != io.EOF {
				return nil, false, "", rerr
			}
			break
		}
	}
	var begin struct {
		Kind      string `json:"kind"`
		Projected bool   `json:"projected"`
	}
	if json.Unmarshal(bytes.TrimSpace(first), &begin) != nil || begin.Kind != "export-begin" {
		return nil, false, "the input is not a BDP export stream: its first line is not an export-begin record. A service's import takes only that stream; bd import converts bd's own JSONL into one before it gets here", nil
	}
	rest, err := io.ReadAll(br)
	if err != nil {
		return nil, false, "", err
	}
	return append(first, rest...), begin.Projected, "", nil
}

// bdpImportResultJSON is what bd import --json prints on a BDP service. It
// is the native answer with one key renamed: a service counts the records
// it applied (imported), and cannot say which of them made a new resource
// and which rewrote one that was there, so bd does not call them created.
type bdpImportResultJSON struct {
	Source   string `json:"source"`
	Imported int    `json:"imported"`
	Skipped  int    `json:"skipped"`
	DryRun   bool   `json:"dry_run,omitempty"`
}

// bdpImport is bd import: one POST of a BDP export stream to the service's
// import. dedup, allowStale and dryRun are Core's ImportStrategy.
func bdpImport(ctx context.Context, r io.Reader, source string, dedup, allowStale, dryRun bool) (handled bool, err error) {
	ws, err := openBDPWorkspace("import")
	if ws == nil {
		return err != nil, err
	}
	if !ws.profile.Offers("import") {
		ws.refresh(ctx)
	}
	if !ws.profile.Offers("import") {
		return true, ws.refuse("it needs the primitive import, which this service does not offer")
	}
	stream, projected, refusal, err := bdpImportStream(r)
	if err != nil {
		return true, bdpLocalError("reading %s: %v", source, err)
	}
	if refusal != "" {
		return true, ws.refuse(refusal)
	}
	res, err := ws.conn.Import(ctx, stream, wire.ImportOptions{Dedup: dedup, AllowStale: allowStale, DryRun: dryRun})
	if err == nil && res.Problem != nil && projected {
		// Whether a projected stream is a source is the service's to say:
		// Core's import refuses one, since a cut-down record would
		// overwrite the whole resource. bd sends it and explains a
		// refusal. A filtered stream holds whole resources and imports.
		fmt.Fprintf(os.Stderr, "Hint: %s is a projected export (its records were cut down by a selector), and Core's import refuses a projected stream: a cut-down record would overwrite the whole resource. Export it again without a selector.\n", source) //nolint:gosec // G705: a terminal, not a browser context
	}
	if err := ws.wrote("import", res, err); err != nil {
		return true, err
	}
	var ack bdpImportAck
	if err := json.Unmarshal(res.Answer, &ack); err != nil {
		return true, bdpLocalError("import at %s did not answer with an acknowledgement: %s", ws.serverURL, bytes.TrimSpace(res.Answer))
	}
	result := bdpImportResultJSON{Source: source, Imported: ack.Tallies.Imported, Skipped: ack.Tallies.Skipped + len(ack.Tallies.Conflicts), DryRun: dryRun}
	switch {
	case ws.out != "":
		// The acknowledgement is the answer. What bd says about rejected
		// records and a stream cut short still goes to stderr, below.
		if err := ws.printAnswer(); err != nil {
			return true, err
		}
	case jsonOutput:
		if err := outputJSON(result); err != nil {
			return true, err
		}
	default:
		verb := "Imported"
		if dryRun {
			verb = "Would import"
		}
		fmt.Fprintf(os.Stderr, "%s %d resources from %s", verb, ack.Tallies.Imported, source)
		if ack.Tallies.Skipped > 0 {
			fmt.Fprintf(os.Stderr, " (%d already present, skipped)", ack.Tallies.Skipped)
		}
		fmt.Fprintln(os.Stderr)
	}
	for _, c := range ack.Tallies.Conflicts {
		fmt.Fprintf(os.Stderr, "Rejected record %d%s: %s\n", c.Ordinal, bdpConflictID(c.ID), c.Reason)
	}
	switch {
	case len(ack.Tallies.Conflicts) > 0:
		return true, &exitError{Code: bdpExitClientError}
	case !ack.Complete && !dryRun:
		// The service took part of the stream and wants the rest offered
		// again. bd sends one request, so it says so and stops.
		fmt.Fprintf(os.Stderr, "Error: the BDP service at %s did not take the whole stream in one request, and bd import does not resume one yet\n", ws.serverURL)
		return true, &exitError{Code: bdpExitOther}
	}
	return true, nil
}

// bdpConflictID is " (ID)" for a conflict that names its resource.
func bdpConflictID(raw json.RawMessage) string {
	var id string
	if json.Unmarshal(raw, &id) != nil {
		var ref struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(raw, &ref)
		id = ref.ID
	}
	if id == "" {
		return ""
	}
	return " (" + id + ")"
}

// bdpEditKey is the setting that lets bd edit run on a BDP service. It
// reads the resource, opens the editor, and writes: two requests, which is
// decision 7 of gastownhall/bdp#810 and not ruled. Off unless "on". It is
// read as BD_BDP_EDIT too.
const bdpEditKey = "bdp.edit"

// bdpEditOn and bdpEditText are variables so a test can turn the trial on
// and stand in for the editor.
var (
	bdpEditOn = func() bool {
		return strings.TrimSpace(config.GetString(bdpEditKey)) == "on"
	}
	bdpEditText = bdpRunEditor
)

// bdpRunEditor opens the user's editor on current and returns what was
// saved, trimmed, and the file it was saved in. The file is the caller's
// to remove.
func bdpRunEditor(field, current string) (edited, path string, err error) {
	editor := os.Getenv("EDITOR")
	if editor == "" {
		editor = os.Getenv("VISUAL")
	}
	if editor == "" {
		for _, name := range []string{"vim", "vi", "nano", "emacs"} {
			if _, lerr := exec.LookPath(name); lerr == nil {
				editor = name
				break
			}
		}
	}
	if editor == "" {
		return "", "", fmt.Errorf("no editor found. Set $EDITOR or $VISUAL environment variable")
	}
	tmp, err := os.CreateTemp("", fmt.Sprintf("bd-edit-%s-*.txt", field))
	if err != nil {
		return "", "", fmt.Errorf("creating temp file: %v", err)
	}
	path = tmp.Name()
	if _, err := tmp.WriteString(current); err != nil {
		_ = tmp.Close()
		return "", path, fmt.Errorf("writing to temp file: %v", err)
	}
	_ = tmp.Close()
	parts := strings.Fields(editor)
	run := exec.Command(parts[0], append(parts[1:], path)...) //nolint:gosec // G204: editor from trusted $EDITOR/$VISUAL env or known defaults
	run.Env = envWithoutSharedHoldMarker()
	run.Stdin, run.Stdout, run.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := run.Run(); err != nil {
		return "", path, fmt.Errorf("running editor: %v", err)
	}
	// #nosec G304 -- path was created earlier in this function
	saved, err := os.ReadFile(path)
	if err != nil {
		return "", path, fmt.Errorf("reading edited file: %v", err)
	}
	return strings.TrimSpace(string(saved)), path, nil
}

// bdpEdit is bd edit ID: read the resource, edit one text member, and
// write it back only if the resource is still the revision that was read.
// field is the native field name (description, title, design, notes,
// acceptance_criteria).
func bdpEdit(ctx context.Context, id, field string) (handled bool, err error) {
	ws, err := openBDPWorkspace("edit")
	if ws == nil {
		return err != nil, err
	}
	if !bdpEditOn() {
		return true, ws.refuse("it reads the issue, opens an editor, and then writes: two requests, which is not ruled yet (gastownhall/bdp#810, decision 7). The setting " + bdpEditKey + "=on runs it as a trial. bd update " + id + " --" + strings.ReplaceAll(strings.TrimSuffix(field, "_criteria"), "_", "-") + " TEXT is the one-request form")
	}
	if !ws.profile.Advertises("patch.ifRevision") {
		ws.refresh(ctx)
	}
	switch {
	case !ws.profile.Offers("get") || !ws.profile.Offers("patch"):
		return true, ws.refuse("it needs the primitives get and patch, and this service does not offer both")
	case !ws.profile.Advertises("patch.ifRevision"):
		return true, ws.refuse("it writes only if the issue is still the revision it read, which needs patch.ifRevision, and this service does not advertise it")
	}
	member := field
	if field == "acceptance_criteria" {
		member = "acceptanceCriteria"
	}
	r, found, err := ws.get(ctx, id)
	if err != nil {
		return true, err
	}
	if !found {
		fmt.Fprintf(os.Stderr, "Error: issue %s not found\n", id)
		return true, &exitError{Code: 1}
	}
	current := r.text(member)
	edited, path, err := bdpEditText(field, current)
	if err != nil {
		return true, bdpLocalError("%v", err)
	}
	if edited == current {
		_ = os.Remove(path)
		return true, ws.print(func() error {
			fmt.Println("No changes made")
			return nil
		})
	}
	if field == "title" && edited == "" {
		return true, bdpLocalError("title cannot be empty")
	}
	patch, _ := json.Marshal([]bdproute.PatchOp{{"op": "add", "path": "/body/" + member, "value": edited}})
	res, perr := ws.conn.Patch(ctx, id, patch, wire.WriteGuards{IfRevision: r.ID.Rev})
	if perr == nil && res.Status == 412 {
		fmt.Fprintf(os.Stderr, "Hint: %s changed while it was being edited, so nothing was written.\n", id)
	}
	if err := ws.wrote("patch", res, perr); err != nil {
		if path != "" {
			fmt.Fprintf(os.Stderr, "Your edits are preserved in: %s\n", path)
		}
		return true, err
	}
	_ = os.Remove(path)
	title := r.text("title")
	if field == "title" {
		title = edited
	}
	return true, ws.print(func() error {
		fmt.Printf("%s Updated %s for issue: %s\n", ui.RenderPass("✓"), strings.ReplaceAll(field, "_", " "), formatFeedbackID(id, title))
		return nil
	})
}

// bdpNoteRefused is bd note on a native BDP service: refused, saying what
// it waits on. Appending to a text member is a read and then a write, or
// an operation that appends, and the standard library declares none yet.
func bdpNoteRefused(id string) (handled bool, err error) {
	ws, err := openBDPWorkspace("note")
	if ws == nil {
		return err != nil, err
	}
	return true, ws.refuse("it appends to the issue's notes, and no single request does that: JSON Patch cannot append, and reading the notes first is a second request. It waits on the standard library's update (stdlib/update). bd update " + id + " --notes TEXT replaces the notes in one request")
}

// bdpCreateForm is bd create-form once the form is filled in: its values
// are bd create's flags, sent through the same router as its one create.
// A value bd create cannot send in one request (labels, dependencies, a
// parent) is refused for the reason bd create gives.
func bdpCreateForm(fv *createFormValues) (handled bool, err error) {
	target, ok := bdpNativeTarget()
	if !ok {
		err = bdpOutputModeElsewhere()
		return err != nil, err
	}
	mode, err := bdpRouterMode("raw")
	if err != nil {
		return true, bdpLocalError("%v", err)
	}
	in := bdproute.Input{Command: "create", Title: fv.Title, Now: time.Now(),
		Flags: map[string][]string{"type": {fv.IssueType}, "priority": {strconv.Itoa(fv.Priority)}}}
	planFlags := []string{"title", "type", "priority"}
	for _, f := range []struct {
		flag   string
		values []string
	}{
		{"description", []string{fv.Description}}, {"assignee", []string{fv.Assignee}}, {"design", []string{fv.Design}},
		{"acceptance", []string{fv.AcceptanceCriteria}}, {"external-ref", []string{fv.ExternalRef}},
		{"labels", fv.Labels}, {"deps", fv.Dependencies}, {"parent", []string{fv.ParentID}},
	} {
		if len(f.values) == 0 || (len(f.values) == 1 && f.values[0] == "") {
			continue
		}
		in.Flags[f.flag] = f.values
		planFlags = append(planFlags, f.flag)
	}
	send := func(ctx context.Context, conn *httpclient.Conn, mode, serverURL string, req bdproute.Request) error {
		res, err := conn.Create(ctx, routedCreateDoc(req), "")
		if err != nil || res.Problem != nil || mode != "text" {
			return bdpReportWrite(mode, "create", serverURL, res, err)
		}
		printCreatedIssue(&types.Issue{ID: writtenID(res.Answer), Title: fv.Title, IssueType: types.IssueType(fv.IssueType),
			Priority: fv.Priority, Status: types.StatusOpen, Assignee: fv.Assignee, Description: fv.Description})
		return nil
	}
	return true, routedRunInput(mode, "create", in, planFlags, target, send)
}
