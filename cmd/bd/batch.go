package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/timeparsing"
	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// Scope note:
// `bd batch` is intentionally a narrow, write-oriented command runner. It does
// NOT re-use the top-level cobra handlers (close/update/create/dep) because
// those handlers read the global `store` and perform a full connection-
// per-operation workflow. Instead, batch parses a simple line-oriented grammar
// and dispatches directly against a shared storage.Transaction so the entire
// batch executes as a single dolt transaction (one DOLT_COMMIT).
//
// The supported grammar is a documented subset that matches what a downstream
// consumer's shell-script "orders" (gate-sweep.sh, spawn-storm-detect.sh,
// cross-rig-deps.sh) actually call in loops. See the Long help below for the
// exact list. Unsupported commands error out loudly.

var batchCmd = &cobra.Command{
	Use:     "batch",
	GroupID: "maint",
	Short:   "Run multiple write operations in a single database transaction",
	Long: `Run multiple write operations in a single database transaction.

Commands are read from stdin (one per line) or from a file via -f/--file.
All operations execute inside a single dolt transaction: on any error the
whole batch is rolled back, otherwise it is committed with one DOLT_COMMIT.

This is intended for shell scripts that currently invoke 'bd' many times in
a loop, which causes severe write amplification on a dolt sql-server backed
by btrfs+compression. Batching collapses N invocations into one transaction
and one dolt commit.

Grammar (one command per line):
  close <id> [reason...]
  update <id> <key>=<value> [<key>=<value> ...]
  create <type> <priority> <title...>
  dep add <from-id> <to-id> [type]
  dep remove <from-id> <to-id>
  #comment  (blank lines and '# ...' comments are ignored)

Supported 'update' keys: status, priority, title, assignee, defer, due,
  external_ref, metadata, set_metadata, unset_metadata, force
'assignee=', 'assignee=-' and a whitespace-only assignee clear the assignee.
'defer=<expr>' sets defer_until (and status=deferred for future dates unless
  status= is also given); 'defer=' or 'defer=-' clears defer_until (and
  restores status=open when the issue is deferred, unless status= is given).
'due=<expr>' sets due_at; 'due=' or 'due=-' clears due_at.
'external_ref=<val>' sets external_ref; 'external_ref=' or 'external_ref=-'
  clears external_ref.
'metadata=<json>' merges a JSON object (or @file.json) into metadata; quote
  inline JSON with escaped quotes (metadata="{\"k\":\"v\"}").
'set_metadata=<key>=<val>' and 'unset_metadata=<key>' are repeatable and
  cannot be combined with 'metadata=' on the same line.
Supported dependency types: see 'bd dep add --help' (default: blocks)

'force' is not a field. An update whose status moves the issue into closed
(or a configured done status) is refused when it still has open children or
a live blocker, the same as 'bd close'; 'force=true' overrides that refusal.
Because the batch is one transaction, an unforced refusal rolls back EVERY
operation in the batch, not just the offending line. Note the asymmetry with
'close <id>', which does not apply that policy at all.

Tokens are whitespace-separated. Double-quoted strings ("like this") may
contain spaces; use \" to embed a quote and \\ for a backslash.

Examples:
  # From a pipe
  bd list --status stale -q | awk '{print "close",$1," stale"}' | bd batch

  # From a file
  bd batch -f operations.txt

  # Inline
  printf 'close bd-1 done\nupdate bd-2 status=in_progress\n' | bd batch

On success, exits 0 and prints a summary (or JSON with --json). On any error,
rolls back the entire transaction and exits non-zero with the failing line.

NOTE: This is a narrow subset. Commands like 'show', 'list', 'ready', 'sync',
complex create flows, or any flag not listed above are NOT accepted. Use
normal 'bd' subcommands for interactive/read operations.`,
	Args:          cobra.NoArgs,
	SilenceUsage:  true,
	SilenceErrors: false,
	RunE: func(cmd *cobra.Command, args []string) error {
		CheckReadonly("batch")

		evt := metrics.NewCommandEvent("batch")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		proxied := usesProxiedServer()
		if !proxied && store == nil {
			return fmt.Errorf("no database connection available (%s)", diagHint())
		}

		filePath, _ := cmd.Flags().GetString("file")
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		commitMsg, _ := cmd.Flags().GetString("message")

		var reader io.Reader
		if filePath != "" {
			f, err := os.Open(filePath) // #nosec G304 -- user-supplied batch file
			if err != nil {
				return fmt.Errorf("open batch file: %w", err)
			}
			defer f.Close()
			reader = f
		} else {
			reader = cmd.InOrStdin()
		}

		ops, err := parseBatchScript(reader)
		if err != nil {
			return fmt.Errorf("parsing batch input: %w", err)
		}

		if dryRun {
			// In dry-run mode, just echo what would run. This is helpful for
			// shell script authors verifying their scripts before running.
			for _, op := range ops {
				fmt.Fprintf(cmd.OutOrStdout(), "line %d: %s\n", op.line, op.raw)
			}
			if jsonOutput {
				if err := outputJSON(map[string]interface{}{
					"dry_run":    true,
					"operations": len(ops),
				}); err != nil {
					return err
				}
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "%d operations parsed (dry-run, nothing executed)\n", len(ops))
			}
			return nil
		}

		if len(ops) == 0 {
			// Empty input is a no-op success, matching 'bd list | bd batch' on
			// an empty list.
			if jsonOutput {
				if err := outputJSON(map[string]interface{}{
					"operations": 0,
					"status":     "ok",
				}); err != nil {
					return err
				}
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "batch: 0 operations (no-op)")
			}
			return nil
		}

		if strings.TrimSpace(commitMsg) == "" {
			commitMsg = fmt.Sprintf("bd: batch %d ops by %s", len(ops), getActor())
		}

		ctx := rootCtx
		if ctx == nil {
			ctx = context.Background()
		}

		// One transaction, one commit message, whole-batch rollback on the first
		// failing line — the contract is the same on both backends; only the
		// transaction primitive differs (uow.RunTx there, transact here), and
		// both wrap a per-op dispatch that shares this file's parser.
		//
		// Resolve relative timestamps and @file metadata payloads once before
		// opening the transaction (and after --dry-run) so retries on
		// serialization conflicts commit stable inputs without holding a
		// transaction open across file I/O.
		var results []batchOpResult
		ops, err = prepareBatchOps(ops, time.Now())
		if err == nil {
			if proxied {
				results, err = runBatchProxiedServer(ctx, ops, commitMsg)
			} else {
				err = transact(ctx, store, commitMsg, func(tx storage.Transaction) error {
					attemptResults := make([]batchOpResult, 0, len(ops))
					for _, op := range ops {
						res, rerr := runBatchOp(ctx, tx, op)
						if rerr != nil {
							return fmt.Errorf("line %d (%s): %w", op.line, op.raw, rerr)
						}
						attemptResults = append(attemptResults, res)
					}
					results = attemptResults
					return nil
				})
			}
		}
		if err != nil {
			if jsonOutput {
				if jerr := outputJSONError(err, "batch_error"); jerr != nil {
					return errors.Join(err, jerr)
				}
			}
			return err
		}

		commandDidWrite.Store(true)

		if jsonOutput {
			if err := outputJSON(map[string]interface{}{
				"operations": len(results),
				"status":     "ok",
				"results":    results,
			}); err != nil {
				return err
			}
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "batch: %d operations committed\n", len(results))
			for _, r := range results {
				fmt.Fprintf(cmd.OutOrStdout(), "  line %d: %s %s\n", r.Line, r.Op, r.Target)
			}
		}
		return nil
	},
}

func init() {
	batchCmd.Flags().StringP("file", "f", "", "Read commands from file instead of stdin")
	batchCmd.Flags().Bool("dry-run", false, "Parse input and echo commands without executing")
	batchCmd.Flags().StringP("message", "m", "", "DOLT_COMMIT message (default: 'bd: batch N ops by <actor>')")
	rootCmd.AddCommand(batchCmd)
}

// batchOp is one parsed command line.
type batchOp struct {
	line int      // 1-based source line number
	raw  string   // original source line (for error messages)
	cmd  string   // canonical command name, e.g. "close", "update", "dep.add"
	args []string // remaining tokens

	preparedUpdate   map[string]interface{}
	clearDeferStatus bool
}

func prepareBatchOps(ops []batchOp, now time.Time) ([]batchOp, error) {
	prepared := make([]batchOp, len(ops))
	for i, op := range ops {
		if op.cmd == "update" && op.preparedUpdate == nil {
			if len(op.args) < 2 {
				return nil, fmt.Errorf("line %d (%s): update requires <id> and at least one key=value", op.line, op.raw)
			}
			updates, clearDeferStatus, err := parseBatchUpdateKVs(op.args[1:], now)
			if err != nil {
				return nil, fmt.Errorf("line %d (%s): %w", op.line, op.raw, err)
			}
			op.preparedUpdate = updates
			op.clearDeferStatus = clearDeferStatus
		}
		prepared[i] = op
	}
	return prepared, nil
}

func cloneBatchUpdateMap(src map[string]interface{}) map[string]interface{} {
	dst := make(map[string]interface{}, len(src)+1)
	for k, v := range src {
		switch val := v.(type) {
		case json.RawMessage:
			dst[k] = append(json.RawMessage(nil), val...)
		case []string:
			dst[k] = append([]string(nil), val...)
		default:
			dst[k] = v
		}
	}
	return dst
}

func (op batchOp) updateForAttempt() (map[string]interface{}, bool, error) {
	if op.preparedUpdate != nil {
		return cloneBatchUpdateMap(op.preparedUpdate), op.clearDeferStatus, nil
	}
	return parseBatchUpdateKVs(op.args[1:], time.Now())
}

// batchOpResult is emitted per executed op for JSON reporting.
type batchOpResult struct {
	Line   int    `json:"line"`
	Op     string `json:"op"`
	Target string `json:"target,omitempty"`
}

// parseBatchScript reads the whole input and tokenizes each non-empty,
// non-comment line. It rejects unknown commands immediately so a bad script
// fails before any writes.
func parseBatchScript(r io.Reader) ([]batchOp, error) {
	scanner := bufio.NewScanner(r)
	// Allow long lines (descriptions, multi-token updates).
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	var ops []batchOp
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		raw := scanner.Text()
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		tokens, err := tokenizeBatchLine(trimmed)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNo, err)
		}
		if len(tokens) == 0 {
			continue
		}
		op := batchOp{line: lineNo, raw: trimmed}
		switch tokens[0] {
		case "close":
			op.cmd = "close"
			op.args = tokens[1:]
		case "update":
			op.cmd = "update"
			op.args = tokens[1:]
		case "create":
			op.cmd = "create"
			op.args = tokens[1:]
		case "dep":
			if len(tokens) < 2 {
				return nil, fmt.Errorf("line %d: 'dep' requires a subcommand (add|remove)", lineNo)
			}
			switch tokens[1] {
			case "add":
				op.cmd = "dep.add"
			case "remove", "rm":
				op.cmd = "dep.remove"
			default:
				return nil, fmt.Errorf("line %d: unknown dep subcommand %q (want add|remove)", lineNo, tokens[1])
			}
			op.args = tokens[2:]
		default:
			return nil, fmt.Errorf("line %d: unsupported batch command %q (supported: close, update, create, dep add, dep remove)", lineNo, tokens[0])
		}
		ops = append(ops, op)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return ops, nil
}

// tokenizeBatchLine splits a line into whitespace-separated tokens with
// support for double-quoted strings. Escape sequences inside quotes: \" and
// \\. Anything else after a backslash inside quotes is treated literally.
func tokenizeBatchLine(s string) ([]string, error) {
	var tokens []string
	var cur strings.Builder
	inQuote := false
	hasToken := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote {
			if c == '\\' && i+1 < len(s) {
				next := s[i+1]
				if next == '"' || next == '\\' {
					cur.WriteByte(next)
					i++
					continue
				}
				cur.WriteByte(c)
				continue
			}
			if c == '"' {
				inQuote = false
				continue
			}
			cur.WriteByte(c)
			continue
		}
		if c == '"' {
			inQuote = true
			hasToken = true
			continue
		}
		if c == ' ' || c == '\t' {
			if hasToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				hasToken = false
			}
			continue
		}
		hasToken = true
		cur.WriteByte(c)
	}
	if inQuote {
		return nil, fmt.Errorf("unterminated quoted string")
	}
	if hasToken {
		tokens = append(tokens, cur.String())
	}
	return tokens, nil
}

// runBatchOp dispatches a single parsed op against the shared transaction.
// It intentionally does NOT call any of the non-tx cobra handlers; it talks
// straight to storage.Transaction so everything joins the same SQL tx.
func runBatchOp(ctx context.Context, tx storage.Transaction, op batchOp) (batchOpResult, error) {
	actorName := getActor()
	result := batchOpResult{Line: op.line, Op: op.cmd}
	switch op.cmd {
	case "close":
		if len(op.args) < 1 {
			return result, fmt.Errorf("close requires <id>")
		}
		id := op.args[0]
		reason := "Closed"
		if len(op.args) > 1 {
			reason = strings.Join(op.args[1:], " ")
		}
		if err := tx.CloseIssue(ctx, id, reason, actorName, ""); err != nil {
			return result, err
		}
		result.Target = id
		return result, nil

	case "update":
		if len(op.args) < 2 {
			return result, fmt.Errorf("update requires <id> and at least one key=value")
		}
		id := op.args[0]
		updates, clearDeferStatus, err := op.updateForAttempt()
		if err != nil {
			return result, err
		}
		if clearDeferStatus {
			cur, err := tx.GetIssue(ctx, id)
			if err != nil {
				return result, err
			}
			if cur != nil && cur.Status == types.StatusDeferred {
				updates["status"] = string(types.StatusOpen)
			}
		}
		if err := tx.UpdateIssue(ctx, id, updates, actorName); err != nil {
			return result, err
		}
		result.Target = id
		return result, nil

	case "create":
		if len(op.args) < 3 {
			return result, fmt.Errorf("create requires <type> <priority> <title>")
		}
		issueType := types.IssueType(op.args[0])
		// Accept common custom types too; fall back to type validation by the
		// storage layer which knows about configured custom types. We only
		// reject obviously-empty input here.
		if strings.TrimSpace(op.args[0]) == "" {
			return result, fmt.Errorf("create: type cannot be empty")
		}
		priority, err := strconv.Atoi(op.args[1])
		if err != nil {
			return result, fmt.Errorf("create: invalid priority %q: %w", op.args[1], err)
		}
		title := strings.Join(op.args[2:], " ")
		if strings.TrimSpace(title) == "" {
			return result, fmt.Errorf("create: title cannot be empty")
		}
		issue := &types.Issue{
			Title:     title,
			IssueType: issueType,
			Status:    types.StatusOpen,
			Priority:  priority,
		}
		if err := tx.CreateIssue(ctx, issue, actorName); err != nil {
			return result, err
		}
		result.Target = issue.ID
		return result, nil

	case "dep.add":
		dep, err := batchDepAddEdge(op.args)
		if err != nil {
			return result, err
		}
		if err := tx.AddDependency(ctx, dep, actorName); err != nil {
			return result, err
		}
		result.Target = fmt.Sprintf("%s->%s", dep.IssueID, dep.DependsOnID)
		return result, nil

	case "dep.remove":
		if len(op.args) < 2 {
			return result, fmt.Errorf("dep remove requires <from-id> <to-id>")
		}
		from, to := op.args[0], op.args[1]
		if err := tx.RemoveDependency(ctx, from, to, actorName); err != nil {
			return result, err
		}
		result.Target = fmt.Sprintf("%s->%s", from, to)
		return result, nil
	}
	return result, fmt.Errorf("internal: unhandled batch op %q", op.cmd)
}

// batchDepAddEdge builds the edge a `dep add <from-id> <to-id> [type]` line
// asks for. Both backends' dispatch switches call it, so the default type, the
// arity and type errors, and the dotted-id hierarchy rule cannot drift between
// them.
// Neither backend writes the edge through the DependencyEditor role that
// enforces that rule (storage.Transaction.AddDependency and the unit of work's
// AddDependencies verb do not), so batch asks the role's rule directly, the
// way bd link does: a script line `dep add bd-abc.1 bd-abc` is refused, and
// rolls the batch back, exactly as `bd dep add bd-abc.1 bd-abc` is.
func batchDepAddEdge(args []string) (*types.Dependency, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("dep add requires <from-id> <to-id>")
	}
	from, to := args[0], args[1]
	depType := "blocks"
	if len(args) >= 3 {
		depType = args[2]
	}
	dt := types.DependencyType(depType)
	if !dt.IsValid() {
		return nil, fmt.Errorf("dep add: invalid dependency type %q", depType)
	}
	if err := publicops.CheckDottedChildDependency(from, to, dt); err != nil {
		return nil, err
	}
	return &types.Dependency{
		IssueID:     from,
		DependsOnID: to,
		Type:        dt,
	}, nil
}

func isBatchClearValue(v string) bool {
	t := strings.TrimSpace(v)
	return t == "" || t == "-"
}

// parseUpdateKVs walks a slice of "key=value" tokens and builds the updates
// map accepted by storage.Transaction.UpdateIssue. Only a small, documented
// subset of fields is allowed — anything else is a hard error so typos in
// scripts never silently drop updates.
func parseUpdateKVs(kvs []string) (map[string]interface{}, error) {
	updates, _, err := parseBatchUpdateKVs(kvs, time.Now())
	return updates, err
}

type batchDeferMode int

const (
	batchDeferUnchanged batchDeferMode = iota
	batchDeferClear
	batchDeferNonFuture
	batchDeferFuture
)

func parseBatchUpdateKVs(kvs []string, now time.Time) (map[string]interface{}, bool, error) {
	updates := make(map[string]interface{}, len(kvs))
	var (
		explicitStatus bool
		deferMode      batchDeferMode
		hasMetadata    bool
		mergedMetadata json.RawMessage
		setMetadata    []string
		unsetMetadata  []string
	)
	for _, kv := range kvs {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			return nil, false, fmt.Errorf("update: expected key=value, got %q", kv)
		}
		key := strings.TrimSpace(kv[:eq])
		value := kv[eq+1:]
		switch key {
		case "status":
			if !types.Status(value).IsValid() {
				// IsValid excludes custom statuses; the transaction layer will
				// re-validate. Still reject blatantly empty values here.
				if strings.TrimSpace(value) == "" {
					return nil, false, fmt.Errorf("update: status cannot be empty")
				}
			}
			updates["status"] = value
			explicitStatus = true
		case "priority":
			p, err := strconv.Atoi(value)
			if err != nil {
				return nil, false, fmt.Errorf("update: invalid priority %q: %w", value, err)
			}
			updates["priority"] = p
		case "title":
			if strings.TrimSpace(value) == "" {
				return nil, false, fmt.Errorf("update: title cannot be empty")
			}
			updates["title"] = value
		case "assignee":
			updates["assignee"] = normalizeAssigneeInput(value)
		case "defer":
			if isBatchClearValue(value) {
				updates["defer_until"] = nil
				deferMode = batchDeferClear
			} else {
				t, err := timeparsing.ParseRelativeTime(value, now)
				if err != nil {
					return nil, false, fmt.Errorf("update: invalid defer format %q. %s", value, deferUntilFormatHint)
				}
				updates["defer_until"] = t
				if t.After(now) {
					deferMode = batchDeferFuture
				} else {
					deferMode = batchDeferNonFuture
				}
			}
		case "due":
			if isBatchClearValue(value) {
				updates["due_at"] = nil
			} else {
				t, err := timeparsing.ParseRelativeTime(value, now)
				if err != nil {
					return nil, false, fmt.Errorf("update: invalid due format %q. %s", value, deferUntilFormatHint)
				}
				updates["due_at"] = t
			}
		case "external_ref":
			if isBatchClearValue(value) {
				updates["external_ref"] = nil
			} else {
				updates["external_ref"] = value
			}
		case "metadata":
			meta, err := readMetadataFlag(value)
			if err != nil {
				return nil, false, fmt.Errorf("update: %w", err)
			}
			if hasMetadata {
				meta, err = storage.MergeMetadataJSON(mergedMetadata, meta)
				if err != nil {
					return nil, false, fmt.Errorf("update: %w", err)
				}
			}
			hasMetadata = true
			mergedMetadata = meta
		case "set_metadata":
			metaKey, _, ok := strings.Cut(value, "=")
			if !ok || metaKey == "" {
				return nil, false, fmt.Errorf("update: invalid set_metadata %q: expected key=value", value)
			}
			if err := storage.ValidateMetadataKey(metaKey); err != nil {
				return nil, false, fmt.Errorf("update: %w", err)
			}
			setMetadata = append(setMetadata, value)
		case "unset_metadata":
			if err := storage.ValidateMetadataKey(value); err != nil {
				return nil, false, fmt.Errorf("update: %w", err)
			}
			unsetMetadata = append(unsetMetadata, value)
		case "force":
			// Not a field: the override for close policy on a status that
			// crosses into done, spelled as a token because a batch script has
			// no flags. The write funnel pops it before validating fields.
			force, err := strconv.ParseBool(value)
			if err != nil {
				return nil, false, fmt.Errorf("update: invalid force %q: %w", value, err)
			}
			updates[issueops.OpForceClosePolicy] = force
		default:
			return nil, false, fmt.Errorf("update: unsupported key %q (allowed: status, priority, title, assignee, defer, due, external_ref, metadata, set_metadata, unset_metadata, force)", key)
		}
	}
	if hasMetadata && (len(setMetadata) > 0 || len(unsetMetadata) > 0) {
		return nil, false, fmt.Errorf("update: cannot combine metadata with set_metadata or unset_metadata")
	}
	if hasMetadata {
		updates[issueops.OpMergeMetadata] = mergedMetadata
	}
	if len(setMetadata) > 0 {
		updates[issueops.OpSetMetadata] = setMetadata
	}
	if len(unsetMetadata) > 0 {
		updates[issueops.OpUnsetMetadata] = unsetMetadata
	}
	var clearDeferStatus bool
	if !explicitStatus {
		switch deferMode {
		case batchDeferClear:
			clearDeferStatus = true
		case batchDeferFuture:
			updates["status"] = string(types.StatusDeferred)
		}
	}
	return updates, clearDeferStatus, nil
}
