package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/uimd"
	"github.com/steveyegge/beads/internal/utils"
	"github.com/steveyegge/beads/issueops"
)

// showNotFoundHintIn is the hint the direct route prints for an id that
// resolved to no issue. When no routed store was searched for the id
// (routedSearched, from resolveAndGetIssueWithRoutingSearchScope), its prefix
// is not one this workspace's store issues (issue_prefix or allowed_prefixes)
// and no routes.jsonl route in beadsDir names it, the miss says nothing about
// whether the issue exists: no route sent the lookup to the store that issues
// that prefix, so the hint says so instead of suggesting the id never existed
// (GH#5259). Any other miss gets showNotFoundHint.
func showNotFoundHintIn(ctx context.Context, s prefixConfigReader, beadsDir, id string, routedSearched bool) string {
	if hint, ok := foreignPrefixMissHintIn(ctx, s, beadsDir, id, routedSearched); ok {
		return hint
	}
	return showNotFoundHint(id)
}

// foreignPrefixMissHintIn returns foreignPrefixMissHint for a miss on id when
// showNotFoundHintIn would print it, and ok false for any other miss.
func foreignPrefixMissHintIn(ctx context.Context, s prefixConfigReader, beadsDir, id string, routedSearched bool) (string, bool) {
	if routedSearched {
		return "", false
	}
	storePrefix, idPrefix, ok := unroutedForeignPrefix(ctx, s, beadsDir, id)
	if !ok {
		return "", false
	}
	return foreignPrefixMissHint(storePrefix, idPrefix, beadsDir), true
}

// printForeignPrefixMissHint follows bd show --refs and --children's line for
// a miss on id with the direct route's foreign-prefix hint, when that hint
// applies; any other miss keeps its line alone.
func printForeignPrefixMissHint(ctx context.Context, id string, routedSearched bool) {
	if hint, ok := foreignPrefixMissHintIn(ctx, missHintConfigReader(store), resolveCommandBeadsDir(dbPath), id, routedSearched); ok {
		fmt.Fprintf(os.Stderr, "Hint: %s\n", hint)
	}
}

// foreignPrefixMissHint states what a miss on an unrouted foreign prefix
// shows: only this workspace's store was searched. It names the requested and
// configured prefixes and the two remedies, without claiming a store named
// after the prefix exists or that the issue is absent anywhere.
func foreignPrefixMissHint(storePrefix, idPrefix, beadsDir string) string {
	route := "no workspace is resolved here, so no routes.jsonl route is available"
	if beadsDir != "" {
		route = "or add a matching prefix route to " + remedy.PrintedValue(filepath.Join(beadsDir, "routes.jsonl"))
	}
	return fmt.Sprintf("the prefix %q is not among this store's configured prefixes (its issue prefix is %s) and no configured route searched another store for this ID, so this miss does not mean the issue is absent elsewhere — run the command from a workspace attached to the store that issues %q IDs, %s", idPrefix, remedy.PrintedValue(storePrefix), idPrefix, route)
}

// prefixConfigReader is the one store read showNotFoundHintIn needs.
type prefixConfigReader interface {
	GetConfig(ctx context.Context, key string) (string, error)
}

// missHintConfigReader is the reader bd show chooses a miss's hint with: s,
// or nil when choosing it must read nothing. A remote backend pays a round
// trip for every config read, and a miss on a served store is one issue
// lookup and nothing else (S6b), so its misses keep showNotFoundHint, as the
// not-found fallback keeps its routing settings local (routingSettingsStore).
func missHintConfigReader(s storage.DoltStorage) prefixConfigReader {
	if s == nil || storeIsRemoteBackend(s) {
		return nil
	}
	return s
}

// unroutedForeignPrefix reports the store's issue_prefix and the id's prefix
// when id carries a prefix the store does not issue and no route names it. It
// answers false whenever it cannot tell: no store, no prefix in id, an
// issue_prefix or allowed_prefixes it cannot read, no configured
// issue_prefix, or a routes.jsonl it cannot read. It reads config and
// routes.jsonl and nothing else: it never looks the id up or opens a store.
//
// An id with no prefix (a bare hash) cannot be foreign, so it answers before
// any read. For any other id both config keys are read before anything is
// matched, so an own-prefix and a foreign-prefix miss make the same store
// reads. Known prefixes are matched as a leading "<prefix>-" of the whole id,
// not against its extracted prefix, so a multi-hyphen allowed prefix
// ("claude-os" for "claude-os-abcd", extracted as "claude") is never mistaken
// for a foreign one.
func unroutedForeignPrefix(ctx context.Context, s prefixConfigReader, beadsDir, id string) (storePrefix, idPrefix string, ok bool) {
	idPrefix = utils.ExtractIssuePrefix(id)
	if s == nil || idPrefix == "" {
		return "", "", false
	}
	issuePrefix, err := s.GetConfig(ctx, "issue_prefix")
	if err != nil {
		return "", "", false
	}
	allowed, err := s.GetConfig(ctx, "allowed_prefixes")
	if err != nil {
		return "", "", false
	}
	storePrefix = strings.TrimSuffix(strings.TrimSpace(issuePrefix), "-")
	if storePrefix == "" {
		return "", "", false
	}
	for _, p := range append([]string{storePrefix}, strings.Split(allowed, ",")...) {
		if p = strings.TrimSuffix(strings.TrimSpace(p), "-"); p != "" && strings.HasPrefix(id, p+"-") {
			return "", "", false
		}
	}
	if beadsDir != "" {
		routes, err := loadPrefixRoutes(beadsDir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", "", false
		}
		if matchPrefixRoute(routes, id) != nil {
			return "", "", false
		}
	}
	return storePrefix, idPrefix, true
}

// showNotFoundHint explains that an unresolved issue ID is not proof the ID
// never existed: bd delete and wisp purge both remove a row (and its
// events) from the live tables with no trace left behind, so a deleted or
// purged ID looks identical to one that was never created. bd history can
// sometimes tell the two apart via Dolt's commit history, but that scan is
// real, sometimes-slow work (and wisps are never committed to history at
// all), so it's offered as a pointer rather than run automatically here
// (ga-m6inyb).
func showNotFoundHint(id string) string {
	return fmt.Sprintf("this ID may have never existed, or may reference a deleted/purged record with no trace left in the live database — try 'bd history %s'", id)
}

// commentsOmittedHint tells a stderr reader that a JSON show withheld comment
// bodies. The payload already says it via comment_count + comments_omitted
// (ga-clgh), but a consumer that does not know the schema sees neither and
// reads absent comments as no comments (#5078). Returns "" for anything not
// withheld, so hydrated rows and zero-count rows keep stderr silent.
func commentsOmittedHint(v interface{}) string {
	d, ok := v.(*issueops.IssueDetails)
	if !ok || d == nil || d.CommentsOmitted == nil || !*d.CommentsOmitted ||
		d.CommentCount == nil || *d.CommentCount <= 0 {
		return ""
	}
	n := *d.CommentCount
	return fmt.Sprintf("Hint: %s has %d comment%s not shown; add --include-comments\n",
		d.ID, n, pluralize(int(n)))
}

// writeCommentsOmittedHints emits commentsOmittedHint for every withheld
// detail, one line per issue, on stderr. Gated on !quietFlag: --quiet is
// documented as "Suppress non-essential output (errors only)" (main.go), and
// the package's other non-error stderr notices honor it the same way
// (printContributorRoutingNotice, tips.go, metrics.go). A consumer that
// merges streams (2>&1, CombinedOutput()) gets these lines ahead of the
// JSON, so --quiet is the documented escape hatch and it has to work.
// Shared by both show routes — embedded here and proxied-server in
// show_proxied_server.go — so neither mode keeps the #5078 blind spot.
func writeCommentsOmittedHints(allDetails []interface{}) {
	if quietFlag {
		return
	}
	for _, d := range allDetails {
		if h := commentsOmittedHint(d); h != "" {
			fmt.Fprint(os.Stderr, h)
		}
	}
}

var showCmd = &cobra.Command{
	Use:           "show [id...] [--id=<id>...] [--current]",
	Aliases:       []string{"view"},
	GroupID:       "issues",
	Short:         "Show issue details",
	Args:          cobra.ArbitraryArgs, // Allow zero positional args when --id is used
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("show")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		// A selector holding "/" is a BDP path id (gastownhall/beads#8715),
		// read with BDP get and never resolved as a bd ID.
		if qualifiedReads != nil {
			return runQualifiedShow()
		}
		pathIDFlags, _ := cmd.Flags().GetStringArray("id")
		if isPath, err := pathIDSelectors(args, pathIDFlags); err != nil {
			return HandleErrorRespectJSON("%v", err)
		} else if isPath {
			return runShowPathIDs(args)
		}
		// A bd ID may not pin a revision (gastownhall/beads#8714): no bd
		// backend serves one, so ID@REV is refused rather than looked up
		// as a literal ID. ID@current and ID@unpinned are the ID.
		unpinned, err := unpinnedBDIDs(args)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		args = unpinned

		if usesProxiedServer() {
			return runShowProxiedServer(cmd, rootCtx, args)
		}

		showThread, _ := cmd.Flags().GetBool("thread")
		shortMode, _ := cmd.Flags().GetBool("short")
		longMode, _ := cmd.Flags().GetBool("long")
		showRefs, _ := cmd.Flags().GetBool("refs")
		showChildren, _ := cmd.Flags().GetBool("children")
		asOfRef, _ := cmd.Flags().GetString("as-of")
		idFlags, _ := cmd.Flags().GetStringArray("id")
		localTime, _ := cmd.Flags().GetBool("local-time")
		watchMode, _ := cmd.Flags().GetBool("watch")
		currentMode, _ := cmd.Flags().GetBool("current")
		includeDepends, _ := cmd.Flags().GetBool("include-dependents")
		includeComments, _ := cmd.Flags().GetBool("include-comments")
		briefDeps, _ := cmd.Flags().GetBool("brief-deps")
		commentsTail, _ := cmd.Flags().GetInt("comments-tail")
		if err := validateCommentsTail(commentsTail); err != nil {
			return err
		}
		headMode, _ := cmd.Flags().GetBool("head")
		if headMode {
			if err := validateShowHead(cmd); err != nil {
				return err
			}
			commentsTail = resolveHeadCommentsTail(cmd, commentsTail)
		}
		ctx := rootCtx

		// Helper to format timestamp based on --local-time flag
		formatTime := func(t time.Time) string {
			if localTime {
				t = t.Local()
			}
			return t.Format("2006-01-02 15:04")
		}

		// Merge --id flag values with positional args
		// This allows IDs that look like flags (e.g., --xyz or gt--abc) to be passed safely
		args = append(args, idFlags...)

		if currentMode {
			if len(args) > 0 {
				return HandleErrorRespectJSON("--current cannot be combined with explicit issue IDs")
			}
			currentID, err := resolveCurrentIssueID(ctx)
			if err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			if currentID == "" {
				return HandleErrorRespectJSON("no current issue found (no in-progress, hooked, or recently touched issues)")
			}
			args = []string{currentID}
		}

		if len(args) == 0 {
			return HandleErrorRespectJSON("at least one issue ID is required (use positional args, --id flag, or --current)")
		}

		if asOfRef != "" {
			return showIssueAsOf(ctx, args, asOfRef, shortMode)
		}

		if watchMode {
			if err := ensureDirectMode("watch mode requires direct database access"); err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			if len(args) != 1 {
				return HandleErrorRespectJSON("watch mode requires exactly one issue ID")
			}
			return watchIssue(ctx, args[0], commentsTail)
		}

		if showThread {
			if len(args) > 0 {
				result, err := resolveAndGetIssueWithRouting(ctx, store, args[0])
				if result != nil {
					defer result.Close()
				}
				if err == nil && result != nil && result.ResolvedID != "" {
					return showMessageThread(ctx, result.ResolvedID, jsonOutput)
				}
			}
		}

		if showRefs {
			return showIssueRefs(ctx, args, jsonOutput)
		}

		if showChildren {
			return showIssueChildren(ctx, args, jsonOutput, shortMode)
		}

		// Direct mode - use routed resolution for cross-repo lookups
		allDetails := []interface{}{}
		foundCount := 0
		for idx, id := range args {
			// Resolve and get issue with routing (e.g., gt-xyz routes to another rig)
			result, routedSearched, err := resolveAndGetIssueWithRoutingSearchScope(ctx, store, id)
			if err != nil {
				if result != nil {
					result.Close()
				}
				if isNotFoundErr(err) {
					fmt.Fprintf(os.Stderr, "Issue %s not found\n", id)
					fmt.Fprintf(os.Stderr, "Hint: %s\n", showNotFoundHintIn(ctx, missHintConfigReader(store), resolveCommandBeadsDir(dbPath), id, routedSearched))
				} else {
					fmt.Fprintf(os.Stderr, "Error fetching %s: %s\n", id, remedy.PrintedMessage(err))
				}
				continue
			}
			if result == nil || result.Issue == nil {
				if result != nil {
					result.Close()
				}
				fmt.Fprintf(os.Stderr, "Issue %s not found\n", id)
				fmt.Fprintf(os.Stderr, "Hint: %s\n", showNotFoundHintIn(ctx, missHintConfigReader(store), resolveCommandBeadsDir(dbPath), id, routedSearched))
				continue
			}
			issue := result.Issue
			issueStore := result.Store // Use the store that contains this issue
			// Note: result.Close() called at end of loop iteration
			foundCount++

			if shortMode {
				fmt.Println(formatShortIssue(issue))
				result.Close()
				continue
			}

			if jsonOutput {
				// Shaping the detail view belongs to the reader role, not the
				// CLI: the count-only default (be-ijck6q), the
				// comments-omitted flag (ga-clgh), and the shallow dependent
				// rows (be-4d36f2) have to read the same from every frontend,
				// and going through the accessor is what makes that true by
				// construction rather than by everyone remembering to call the
				// same helper.
				//
				// The id handed over is the CANONICAL one this command already
				// resolved. Fuzzy and cross-repo resolution stay here on
				// purpose: an affordance that can answer with a different
				// issue than the caller named has no place on a contract an
				// unattended HTTP client also calls.
				rd, rerr := issueStore.IssueReader()
				if rerr != nil {
					result.Close()
					return HandleErrorRespectJSON("%v", rerr)
				}
				// The head view (--head) is a projection of that same answer:
				// it asks the reader for the comment bodies and brief
				// dependencies and cuts the result down (show_head.go), so
				// the request the contract defines is all the reader sees.
				req := showGetRequest(issue.ID, includeDepends, includeComments, briefDeps)
				if headMode {
					req = showHeadGetRequest(issue.ID, includeDepends)
				}
				details, derr := rd.Get(ctx, req)
				if derr != nil {
					result.Close()
					return HandleErrorRespectJSON("%v", derr)
				}
				if headMode {
					allDetails = append(allDetails, newHeadDetails(details, commentsTail))
				} else {
					allDetails = append(allDetails, details)
				}
				result.Close()
				continue
			}
			// Dependencies are read here rather than at the DEPENDS ON
			// section below because the header needs them: the derived GATED
			// marker (wy-j2upyy) is the gate-typed subset of this very set,
			// so hoisting the read decorates the header and the meta block
			// without a second query. Best effort, as it always was: a failed
			// read renders the issue undecorated rather than not at all.
			//
			// Counts first — see readDepCounts for why the order matters. The
			// listing's error is KEPT, not discarded: rendering stays best
			// effort, but a FAILED listing and a SHORT one both leave the
			// slice empty, and only the second is an unresolvable edge.
			depCountsSnapshot := readDepCounts(ctx, issueStore, issue.ID)
			depsWithMeta, depsErr := issueStore.GetDependenciesWithMetadata(ctx, issue.ID)
			gates := types.GatesHolding(issue, depsWithMeta)

			if idx > 0 {
				fmt.Println("\n" + ui.RenderMuted(strings.Repeat("─", 60)))
				fmt.Printf("\n%s\n", formatIssueHeaderWithGates(issue, gates))
			} else {
				fmt.Printf("%s\n", formatIssueHeaderWithGates(issue, gates))
			}

			// Metadata: Owner · Type | Created · Updated
			fmt.Println(formatIssueMetadataWithGates(issue, gates))

			// Content sections — always show DESCRIPTION header so the user
			// can distinguish "empty" from "hidden" (GH#3336). The head view
			// (--head) prints the end of the notes instead, and its trailer
			// names each field it left out, so hidden still reads as hidden.
			if headMode {
				printHeadNotes(issue.Notes)
			} else {
				if issue.Description != "" {
					fmt.Printf("\n%s\n%s\n", ui.RenderBold("DESCRIPTION"), uimd.RenderMarkdown(issue.Description))
				} else {
					fmt.Printf("\n%s\n  %s\n", ui.RenderBold("DESCRIPTION"), ui.RenderMuted("(none)"))
				}
				if issue.Design != "" {
					fmt.Printf("\n%s\n%s\n", ui.RenderBold("DESIGN"), uimd.RenderMarkdown(issue.Design))
				}
				if issue.Notes != "" {
					fmt.Printf("\n%s\n%s\n", ui.RenderBold("NOTES"), uimd.RenderMarkdown(issue.Notes))
				}
				if issue.AcceptanceCriteria != "" {
					fmt.Printf("\n%s\n%s\n", ui.RenderBold("ACCEPTANCE CRITERIA"), uimd.RenderMarkdown(issue.AcceptanceCriteria))
				}
			}

			// Show labels
			labels, _ := issueStore.GetLabels(ctx, issue.ID) // Best effort: show issue even if label fetch fails
			if len(labels) > 0 {
				fmt.Printf("\n%s %s\n", ui.RenderBold("LABELS:"), strings.Join(labels, ", "))
			}

			// Show custom metadata (GH#1406)
			if metaStr := formatIssueCustomMetadata(issue); metaStr != "" {
				fmt.Printf("\n%s\n", metaStr)
			}

			// Collect related issues from both directions for deduplication
			// (relates-to is bidirectional, so we merge and show once)
			relatedSeen := make(map[string]*types.IssueWithDependencyMetadata)

			// Show dependencies - grouped by dependency type for clarity
			// (read above, with the header's gate decoration).
			for _, sec := range groupDepSections(depsWithMeta, true, relatedSeen) {
				printDepSection(sec)
			}

			// Show dependents - grouped by dependency type for clarity
			dependentsWithMeta, dependentsErr := issueStore.GetDependentsWithMetadata(ctx, issue.ID) // Best effort: show issue even if dependents unavailable
			for _, sec := range groupDepSections(dependentsWithMeta, false, relatedSeen) {
				printDepSection(sec)
				if sec.Type == types.DepParentChild && issue.IssueType == types.TypeEpic {
					printEpicChildProgress(sec.Deps)
				}
			}

			// Both listings above drop every edge whose far end has no row in
			// this database, so a cross-repo or `external:` dependency renders
			// as no dependency at all — indistinguishable from having none
			// (be-lpi). --json says so in unresolvable_dependencies; say it
			// here too, or `bd dep add x liveop-y` reports success and then
			// `bd show x` shows nothing.
			warnUnresolvableDepEdges(issue.ID, depCountsSnapshot,
				depListing{rows: len(depsWithMeta), err: depsErr},
				depListing{rows: len(dependentsWithMeta), err: dependentsErr})

			printRelatedSection(relatedSeen)

			// Show comments
			comments, commentsErr := issueStore.GetIssueComments(ctx, issue.ID) // Best effort: show issue even if comments unavailable
			printComments(comments, commentsTail, formatTime, issue.ID)
			if headMode {
				printHeadTrailer(issue, len(comments), commentsTail, commentsErr != nil)
			}

			// Long mode: show all extended fields
			if longMode {
				fmt.Print(formatIssueLongExtras(issue, formatTime))
			}

			fmt.Println()
			result.Close() // Close routed storage after each iteration
		}

		if jsonOutput {
			if len(allDetails) > 0 {
				writeCommentsOmittedHints(allDetails)
				if jerr := outputJSON(allDetails); jerr != nil {
					return jerr
				}
			} else {
				return HandleErrorWithHintRespectJSON("no issues found matching the provided IDs",
					"some IDs may reference deleted/purged records with no trace left in the live database — try 'bd history <id>' to check")
			}
		} else if foundCount > 0 {
			maybeShowTip(store)
		} else {
			if len(args) > 0 {
				SetLastTouchedID(args[0])
			}
			return SilentExit()
		}

		if len(args) > 0 {
			SetLastTouchedID(args[0])
		}
		return nil
	},
}

func init() {
	showCmd.Flags().Bool("thread", false, "Show full conversation thread (for messages)")
	showCmd.Flags().Bool("short", false, "Show compact one-line output per issue")
	showCmd.Flags().Bool("long", false, "Show all available fields (extended metadata, agent identity, gate fields, etc.)")
	showCmd.Flags().Bool("refs", false, "Show issues that reference this issue (reverse lookup)")
	showCmd.Flags().Bool("children", false, "Show only the children of this issue")
	showCmd.Flags().String("as-of", "", "Show issue as it existed at a specific commit hash or branch (requires Dolt; commit hashes must be the full 32-character hash from 'bd history', not a prefix)")
	showCmd.Flags().StringArray("id", nil, "Issue ID (use for IDs that look like flags, e.g., --id=gt--xyz)")
	showCmd.Flags().Bool("local-time", false, "Show timestamps in local time instead of UTC (date-only fields are always local)")
	showCmd.Flags().BoolP("watch", "w", false, "Watch for changes and auto-refresh display")
	showCmd.Flags().Bool("current", false, "Show the currently active issue (in-progress, hooked, or last touched)")
	showCmd.Flags().Bool("include-dependents", false, "Stream full dependent issues in JSON output (--json only; may be slow on hub beads)")
	showCmd.Flags().Bool("include-comments", false, "Stream full comment bodies in JSON output (--json only; may be slow on issues with many comments). "+
		"Without it the comments field is absent entirely, not truncated: an issue with comments carries "+
		"comment_count and comments_omitted=true, so check those before reading an absent comments field as none.")
	showCmd.Flags().Bool("brief-deps", false, "Reduce each dependency to its identity fields in JSON output (--json only; drops description, design, notes and acceptance criteria)")
	showCmd.Flags().Int("comments-tail", 0, "Render only the last N comments in text output, preceded by one elision line naming how many older ones were hidden (text output only, except that with --head it also sets how many comments --json carries; 0 renders every comment unchanged and is the default without --head; N must be >= 0)")
	showCmd.Flags().Bool("head", false, "Show a short view of a long issue: the last 1 KB of the notes in place of the description, design, notes and acceptance criteria, and the last 3 comments (--comments-tail N changes the count), followed by one line naming what was withheld; the header, labels, metadata and dependency lists print as usual, and a comment is never cut. With --json the same subset is one object per issue: description, design and acceptance_criteria are absent, notes is the last 1 KB, comments holds the newest bodies, each dependency is reduced as by --brief-deps, and a withheld object counts what was left out (cannot be combined with --short, --long, --refs, --children, --thread, --as-of, --watch or --include-comments)")
	showCmd.ValidArgsFunction = issueIDCompletion
	rootCmd.AddCommand(showCmd)
}

// showGetRequest carries the show flags onto the read contract. Extracted so
// the hop is reachable from a test: both show routes build this request
// independently, and a dropped field here is invisible to every other test.
func showGetRequest(id string, includeDependents, includeComments, briefDeps bool) issueops.GetRequest {
	return issueops.GetRequest{
		ID:                id,
		IncludeDependents: includeDependents,
		IncludeComments:   includeComments,
		BriefDeps:         briefDeps,
	}
}
