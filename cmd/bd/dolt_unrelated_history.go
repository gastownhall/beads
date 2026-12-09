package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/versioncontrolops"
	"github.com/steveyegge/beads/internal/ui"
)

// unrelatedListLimit caps each section of the local-only bead listing.
const unrelatedListLimit = 20

// unrelatedHistoryListing is what this clone holds that the remote's history
// does not: beads only here, and beads both sides hold in different states.
type unrelatedHistoryListing struct {
	OnlyHere []*storage.DiffEntry
	Differ   []*storage.DiffEntry
	// Err is set when the listing could not be computed.
	Err error
}

// isUnrelatedHistoryErr reports the GH#8733 refusal: a pull or push bd
// stopped because it would join two unrelated histories.
func isUnrelatedHistoryErr(err error) bool {
	return errors.Is(err, versioncontrolops.ErrUnrelatedHistory)
}

// printUnrelatedHistoryGuidance prints the recovery guidance for a GH#8733
// refusal to stderr and reports whether err was one. It is checked before the
// diverged-history and ancestor-PK classifiers, whose advice (force-push,
// plain re-bootstrap) would lose this clone's work or undo a squash.
func printUnrelatedHistoryGuidance(ctx context.Context, st storage.DoltStorage, err error) bool {
	var uh *versioncontrolops.UnrelatedHistoryError
	if !errors.As(err, &uh) {
		return false
	}
	var listing *unrelatedHistoryListing
	if unrelatedLocalIsStale(uh) && st != nil {
		listing = listUnrelatedLocalBeads(ctx, st, uh)
	}
	renderUnrelatedHistoryGuidance(os.Stderr, uh, unrelatedStoreDir(), listing)
	return true
}

// unrelatedLocalIsStale reports whether this clone is the side holding the
// old history: a stale clone of a squashed remote (tip finding, remote
// starts later), or a clone about to push a merge of two histories.
func unrelatedLocalIsStale(e *versioncontrolops.UnrelatedHistoryError) bool {
	if e.Merge != nil {
		return e.Op == "push"
	}
	return e.RemoteNewer()
}

// listUnrelatedLocalBeads diffs the remote's tip against this clone's. A tree
// diff, so it works across unrelated histories. Best effort.
func listUnrelatedLocalBeads(ctx context.Context, st storage.DoltStorage, e *versioncontrolops.UnrelatedHistoryError) *unrelatedHistoryListing {
	l := &unrelatedHistoryListing{}
	entries, err := st.Diff(ctx, e.RemoteHead, e.LocalHead)
	if err != nil {
		l.Err = err
		return l
	}
	for _, d := range entries {
		switch d.DiffType {
		case "added":
			l.OnlyHere = append(l.OnlyHere, d)
		case "modified":
			l.Differ = append(l.Differ, d)
		}
	}
	return l
}

// unrelatedStoreDir is the directory holding this workspace's Dolt data, for
// the "move the store aside" step; "" when it cannot be found.
func unrelatedStoreDir() string {
	beadsDir := beads.FindBeadsDir()
	if beadsDir == "" {
		return ""
	}
	cfg, err := configfile.Load(beadsDir)
	if err != nil || cfg == nil {
		cfg = configfile.DefaultConfig()
	}
	dir := configfile.ExistingDoltDataDir(beadsDir, cfg)
	if dir == "" {
		return ""
	}
	// ExistingDoltDataDir can name the database one level below the data
	// root (<root>/<db>); move the whole root, which bd bootstrap recreates.
	if parent := filepath.Dir(dir); parent != beadsDir && strings.HasPrefix(parent, beadsDir) {
		if base := filepath.Base(parent); base == "embeddeddolt" || base == "dolt" || parent == unrelatedConfiguredRoot(beadsDir, cfg) {
			return parent
		}
	}
	return dir
}

func unrelatedConfiguredRoot(beadsDir string, cfg *configfile.Config) string {
	d := cfg.GetDoltDataDir()
	if d == "" {
		return filepath.Join(beadsDir, "dolt")
	}
	if filepath.IsAbs(d) {
		return d
	}
	return filepath.Join(beadsDir, d)
}

func unrelatedRemoteName(ref string) string {
	if i := strings.Index(ref, "/"); i > 0 {
		return ref[:i]
	}
	return ref
}

func unrelatedShort(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

func unrelatedDate(t time.Time) string {
	if t.IsZero() {
		return "an unknown date"
	}
	return t.UTC().Format("2006-01-02 15:04 UTC")
}

func unrelatedCommitLine(c *versioncontrolops.CommitInfo) string {
	if c == nil {
		return "(unknown)"
	}
	return fmt.Sprintf("%s  %s  %s", unrelatedShort(c.Hash), unrelatedDate(c.Date), unrelatedFirstLine(c.Message))
}

func unrelatedFirstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// renderUnrelatedHistoryGuidance writes the guidance for e. storeDir is the
// directory to move aside before re-bootstrapping ("" prints a placeholder);
// listing is nil when this clone is not the stale side.
func renderUnrelatedHistoryGuidance(w io.Writer, e *versioncontrolops.UnrelatedHistoryError, storeDir string, listing *unrelatedHistoryListing) {
	remote := unrelatedRemoteName(e.Ref)
	fmt.Fprintln(w)
	if e.Merge != nil {
		renderUnrelatedMerge(w, e, remote, storeDir, listing)
		return
	}
	verb := "merge"
	fmt.Fprintf(w, "%s Refusing to %s %s: its history is unrelated to this clone's.\n", ui.RenderFailIcon(), verb, e.Ref)
	fmt.Fprintf(w, "  This clone's history starts at:  %s\n", unrelatedCommitLine(e.LocalStart))
	fmt.Fprintf(w, "  %s's history starts at:  %s\n", e.Ref, unrelatedCommitLine(e.RemoteStart))
	fmt.Fprintln(w, "  Nothing was merged; this clone's history is unchanged.")
	fmt.Fprintln(w)
	switch {
	case e.RemoteNewer():
		fmt.Fprintf(w, "The remote was squashed or re-created on %s, after this clone was made.\n", unrelatedDate(e.RemoteStart.Date))
		fmt.Fprintln(w, "This clone still holds the old history; syncing would push it back to the remote.")
		fmt.Fprintln(w)
		renderUnrelatedCarryOver(w, storeDir)
		renderUnrelatedListing(w, e, listing)
	case e.LocalStart != nil && e.RemoteStart != nil:
		fmt.Fprintf(w, "This clone's history was rewritten or re-created on %s, after the remote's.\n", unrelatedDate(e.LocalStart.Date))
		renderUnrelatedLocalNewer(w, remote, storeDir)
	default:
		fmt.Fprintln(w, "One side's history was squashed (bd flatten / bd compact) or re-created.")
		fmt.Fprintln(w, "If the remote's is the new history, re-bootstrap this clone:")
		fmt.Fprintln(w)
		renderUnrelatedCarryOver(w, storeDir)
		fmt.Fprintln(w, "If this clone's is the new history:")
		renderUnrelatedLocalNewer(w, remote, storeDir)
	}
}

// renderUnrelatedLocalNewer is the guidance for the clone holding the newer
// history (the squasher, pulling before it published the squash).
func renderUnrelatedLocalNewer(w io.Writer, remote, storeDir string) {
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  If you squashed it on purpose (bd flatten / bd compact), publish the squash:")
	fmt.Fprintf(w, "    bd dolt push --force                     # replace the remote's history with this clone's\n")
	fmt.Fprintf(w, "    bd dolt remote reset-data %s --yes   # optional: also reclaim the remote's space\n", remote)
	fmt.Fprintln(w, "  Then every other clone must re-bootstrap (bd bootstrap).")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  If this store was created by mistake (an accidental bd init), re-bootstrap instead:")
	fmt.Fprintf(w, "    mv %s %s.unrelated\n", unrelatedStoreDirOrPlaceholder(storeDir), unrelatedStoreDirOrPlaceholder(storeDir))
	fmt.Fprintln(w, "    bd bootstrap")
	fmt.Fprintln(w, "  Do not use 'bd dolt push --force' for that case: it would overwrite the remote.")
}

func unrelatedStoreDirOrPlaceholder(storeDir string) string {
	if storeDir == "" {
		return "<the .beads Dolt data directory>"
	}
	return storeDir
}

// renderUnrelatedCarryOver prints the export → bootstrap → import recipe.
func renderUnrelatedCarryOver(w io.Writer, storeDir string) {
	dir := unrelatedStoreDirOrPlaceholder(storeDir)
	fmt.Fprintln(w, "Re-bootstrap this clone from the remote, carrying its beads over:")
	fmt.Fprintln(w, "  1. bd export --all -o stale-clone.jsonl     # save every bead this clone holds")
	fmt.Fprintf(w, "  2. mv %s %s.stale   # move the old store aside\n", dir, dir)
	fmt.Fprintln(w, "  3. bd bootstrap                              # re-clone the remote's history")
	fmt.Fprintln(w, "  4. bd import stale-clone.jsonl               # bring this clone's beads back")
	fmt.Fprintln(w, "  bd import keeps the remote's copy of a bead edited on both sides since the")
	fmt.Fprintln(w, "  squash. Beads deleted on the remote since this clone last synced come back")
	fmt.Fprintln(w, "  with the import; close or delete them again.")
	fmt.Fprintln(w)
}

func renderUnrelatedListing(w io.Writer, e *versioncontrolops.UnrelatedHistoryError, l *unrelatedHistoryListing) {
	if l == nil {
		return
	}
	if l.Err != nil {
		fmt.Fprintf(w, "Could not list this clone's local-only beads: %v\n", l.Err)
		return
	}
	section := func(title string, entries []*storage.DiffEntry) {
		fmt.Fprintf(w, "%s (%d):\n", title, len(entries))
		for i, d := range entries {
			if i == unrelatedListLimit {
				fmt.Fprintf(w, "  … %d more\n", len(entries)-unrelatedListLimit)
				break
			}
			title := ""
			if d.NewValue != nil {
				title = d.NewValue.Title
			}
			fmt.Fprintf(w, "  %s  %s\n", d.IssueID, title)
		}
	}
	section("Only in this clone", l.OnlyHere)
	section("Differ from "+e.Ref, l.Differ)
	if len(l.OnlyHere) > unrelatedListLimit || len(l.Differ) > unrelatedListLimit {
		fmt.Fprintf(w, "  … full list: bd diff %s %s\n", e.RemoteHead, e.LocalHead)
	}
}

func renderUnrelatedMerge(w io.Writer, e *versioncontrolops.UnrelatedHistoryError, remote, storeDir string, listing *unrelatedHistoryListing) {
	m := e.Merge
	who := m.Author
	if who == "" {
		who = "an unknown author"
	}
	if e.Op == "push" {
		fmt.Fprintf(w, "%s Refusing to push to %s: this clone's history holds commit %s,\n", ui.RenderFailIcon(), e.Ref, unrelatedShort(m.Hash))
		fmt.Fprintf(w, "  made by %s on %s, which merged two unrelated histories\n", who, unrelatedDate(m.Date))
		fmt.Fprintln(w, "  (an old history and the squashed one that replaced it). Nothing was pushed.")
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Pushing it would bring the squashed history back for every clone.")
		renderUnrelatedCarryOver(w, storeDir)
		renderUnrelatedListing(w, e, listing)
		return
	}
	fmt.Fprintf(w, "%s Refusing to merge %s: it carries commit %s,\n", ui.RenderFailIcon(), e.Ref, unrelatedShort(m.Hash))
	fmt.Fprintf(w, "  made by %s on %s, which merged two unrelated histories\n", who, unrelatedDate(m.Date))
	fmt.Fprintln(w, "  (an old history and the squashed one that replaced it). Nothing was merged;")
	fmt.Fprintln(w, "  this clone's history is unchanged.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Another clone pushed the old history back onto the remote. To keep the squash:")
	fmt.Fprintln(w, "  bd dolt push --force                     # put this clone's history back on the remote")
	fmt.Fprintf(w, "  bd dolt remote reset-data %s --yes   # reclaim the remote's space\n", remote)
	fmt.Fprintf(w, "  then re-bootstrap the clone that made commit %s (bd bootstrap).\n", unrelatedShort(m.Hash))
}

// printSquashedHistoryCloneNotice tells the operator who just replaced a
// remote's history (bd dolt remote reset-data, or bd flatten on a store with
// a remote) what happens to the other clones (GH#8733).
func printSquashedHistoryCloneNotice(w io.Writer) {
	fmt.Fprintln(w, "  Other clones must re-bootstrap (bd bootstrap) before they sync again.")
	fmt.Fprintln(w, "  bd refuses to pull into or push from a clone still holding the old history.")
	fmt.Fprintln(w, "  Clones running an older bd are not protected: their next sync merges the")
	fmt.Fprintln(w, "  old history back and pushes it. Upgrade or re-bootstrap them first.")
}
