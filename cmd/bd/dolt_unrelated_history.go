package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/versioncontrolops"
	"github.com/steveyegge/beads/internal/ui"
)

// unrelatedListLimit caps each section of a bead listing.
const unrelatedListLimit = 20

// unrelatedHistoryListing is what tip To holds that tip From does not, from a
// tree diff of the two: beads only in To, and beads both hold in different
// states.
type unrelatedHistoryListing struct {
	From, To string
	Only     []*storage.DiffEntry
	Differ   []*storage.DiffEntry
	// Err is set when the listing could not be computed.
	Err error
}

// unrelatedStoreKind is where this clone's database lives, which decides how
// the recipe replaces it with a fresh clone of the remote. bd bootstrap alone
// keeps a database that exists, wherever it is.
type unrelatedStoreKind int

const (
	// unrelatedStoreLocal is a directory under .beads that bd opens itself
	// (embedded storage): moving it aside is enough.
	unrelatedStoreLocal unrelatedStoreKind = iota
	// unrelatedStoreOwnServer is a directory under .beads served by bd's own
	// sql-server for this workspace. The server keeps the database open
	// after the directory moves, and bd bootstrap's clone then fails on it
	// (Error 1007, database exists), so the server is stopped first.
	unrelatedStoreOwnServer
	// unrelatedStoreSharedServer is a database on bd's shared server, which
	// serves every shared-server workspace on this machine, and
	// unrelatedStoreExternalServer one on a server bd does not run. Nothing
	// under .beads holds it: the database is backed up and dropped on the
	// server, and the server restarted, since until then it can fail a clone
	// into the dropped database's name.
	unrelatedStoreSharedServer
	unrelatedStoreExternalServer
)

// unrelatedRecovery is what the guidance needs beside the refusal itself.
type unrelatedRecovery struct {
	// storeDir is the directory to move aside before re-bootstrapping; ""
	// prints a placeholder.
	storeDir string
	// store is where this clone's database lives. On a shared or external
	// server, database is its name and server where it is, "" when unknown.
	store            unrelatedStoreKind
	database, server string
	// remote is the refused remote's name and remoteURL its URL, "" when it
	// cannot be read. syncRemote is the URL bd bootstrap clones
	// (sync.remote), "" when unset.
	remote, remoteURL, syncRemote string
	// local is what this clone holds beyond the remote's tip, for the
	// carry-over recipe; remoteOnly is what the remote's tip holds beyond
	// this clone, which a force push drops. Each is nil when the guidance
	// does not give that recovery, or a tip is unknown.
	local, remoteOnly *unrelatedHistoryListing
	// goos is the platform whose shells the printed commands are quoted
	// for (unrelatedCommandArg): runtime.GOOS, set by
	// gatherUnrelatedRecovery; "" quotes them as on every platform but
	// Windows.
	goos string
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
	renderUnrelatedHistoryGuidance(os.Stderr, uh, gatherUnrelatedRecovery(ctx, st, uh))
	return true
}

// gatherUnrelatedRecovery reads what the guidance for e needs. Best effort,
// and read-only: a read that fails leaves its field empty, and the guidance
// says less.
func gatherUnrelatedRecovery(ctx context.Context, st storage.DoltStorage, e *versioncontrolops.UnrelatedHistoryError) *unrelatedRecovery {
	r := &unrelatedRecovery{
		storeDir:   unrelatedStoreDir(),
		remote:     unrelatedRemoteName(e.Ref),
		syncRemote: resolveSyncRemote(),
		goos:       runtime.GOOS,
	}
	r.store, r.database, r.server = unrelatedStoreLocation(st)
	if st == nil {
		return r
	}
	r.remoteURL = unrelatedRemoteURL(ctx, st, r.remote)
	if unrelatedOffersCarryOver(e) {
		r.local = listUnrelatedBeads(ctx, st, e.RemoteHead, e.LocalHead)
	}
	if unrelatedOffersForcePush(e) {
		r.remoteOnly = listUnrelatedBeads(ctx, st, e.LocalHead, e.RemoteHead)
	}
	return r
}

// unrelatedOffersCarryOver reports whether the guidance for e re-creates
// this clone from the remote: it holds the old history (a stale clone of a
// squashed remote, a clone on the old side of a merge the remote carries, or
// a clone about to push such a merge), or bd cannot tell which side is
// newer. A clone about to push such a merge is re-created only from a remote
// whose tip the push's fetch read: one whose fetch failed may already hold
// the merge, and the push then goes through once it can be fetched; one with
// no such branch has no history to re-create the clone from.
func unrelatedOffersCarryOver(e *versioncontrolops.UnrelatedHistoryError) bool {
	if e.Merge != nil && e.Op == "push" {
		return e.RemoteHead != ""
	}
	return !e.LocalNewer()
}

// unrelatedOffersForcePush reports whether the guidance for e publishes this
// clone's history with a force push: it holds the newer history (the
// squasher, or a clone on the squashed side of a merge the remote carries),
// or bd cannot tell which side is newer. Never for a clone about to push a
// merge, nor for one on the old side of it: their force push would publish
// the old history again.
func unrelatedOffersForcePush(e *versioncontrolops.UnrelatedHistoryError) bool {
	if e.Merge != nil && e.Op == "push" {
		return false
	}
	return !e.RemoteNewer()
}

// listUnrelatedBeads diffs tip from against tip to: what to holds that from
// does not. A tree diff, so it works across unrelated histories. Nil when a
// tip is unknown (a push whose fetch did not refresh the tracking ref).
func listUnrelatedBeads(ctx context.Context, st storage.DoltStorage, from, to string) *unrelatedHistoryListing {
	if from == "" || to == "" {
		return nil
	}
	l := &unrelatedHistoryListing{From: from, To: to}
	entries, err := st.Diff(ctx, from, to)
	if err != nil {
		l.Err = err
		return l
	}
	for _, d := range entries {
		switch d.DiffType {
		case "added":
			l.Only = append(l.Only, d)
		case "modified":
			l.Differ = append(l.Differ, d)
		}
	}
	return l
}

// unrelatedRemoteURL is remote's URL as this clone records it, "" when it
// cannot be read.
func unrelatedRemoteURL(ctx context.Context, st storage.DoltStorage, remote string) string {
	remotes, err := st.ListRemotes(ctx)
	if err != nil {
		return ""
	}
	for _, r := range remotes {
		if r.Name == remote {
			return r.URL
		}
	}
	return ""
}

// unrelatedStoreLocation says where this workspace's database lives
// (unrelatedStoreKind), and for a server bd does not run for this workspace
// alone, the database's name and the server's address. It reads the endpoint
// the store dials (doltserver.ResolveEndpoint) and changes nothing.
func unrelatedStoreLocation(st storage.DoltStorage) (kind unrelatedStoreKind, database, server string) {
	if st != nil && isEmbeddedStore(st) || st == nil && isEmbeddedMode() {
		return unrelatedStoreLocal, "", ""
	}
	beadsDir := beads.FindBeadsDir()
	ep := doltserver.ResolveEndpoint(beadsDir, unrelatedWorkspaceConfig(beadsDir))
	return unrelatedServerKind(ep), ep.Database, ep.Location()
}

// unrelatedServerKind is the kind of server at ep: bd's own server for this
// workspace, bd's shared server, or one bd does not run (another host, a
// gateway or unix socket, or an externally managed mode).
func unrelatedServerKind(ep doltserver.Endpoint) unrelatedStoreKind {
	switch {
	case !ep.ServedByBD():
		return unrelatedStoreExternalServer
	case ep.SharedServer || ep.PortSharedServer:
		return unrelatedStoreSharedServer
	}
	return unrelatedStoreOwnServer
}

// unrelatedWorkspaceConfig is beadsDir's metadata.json, the default config
// when it is missing or does not load. It reads it with LoadForDiscovery,
// which never migrates it: nothing on a refusal path may change the
// workspace.
func unrelatedWorkspaceConfig(beadsDir string) *configfile.Config {
	if beadsDir != "" {
		if cfg, err := configfile.LoadForDiscovery(beadsDir); err == nil && cfg != nil {
			return cfg
		}
	}
	return configfile.DefaultConfig()
}

// unrelatedStoreDir is the directory holding this workspace's Dolt data, for
// the "move the store aside" step; "" when it cannot be found.
func unrelatedStoreDir() string {
	beadsDir := beads.FindBeadsDir()
	if beadsDir == "" {
		return ""
	}
	cfg := unrelatedWorkspaceConfig(beadsDir)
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

// renderUnrelatedHistoryGuidance writes the guidance for e.
func renderUnrelatedHistoryGuidance(w io.Writer, e *versioncontrolops.UnrelatedHistoryError, r *unrelatedRecovery) {
	fmt.Fprintln(w)
	if e.Merge != nil {
		renderUnrelatedMerge(w, e, r)
		return
	}
	fmt.Fprintf(w, "%s Refusing to merge %s: its history is unrelated to this clone's.\n", ui.RenderFailIcon(), e.Ref)
	fmt.Fprintf(w, "  This clone's history starts at:  %s\n", unrelatedCommitLine(e.LocalStart))
	fmt.Fprintf(w, "  %s's history starts at:  %s\n", e.Ref, unrelatedCommitLine(e.RemoteStart))
	fmt.Fprintln(w, "  Nothing was merged; this clone's history is unchanged.")
	fmt.Fprintln(w)
	switch {
	case e.RemoteNewer():
		fmt.Fprintf(w, "The remote was squashed or re-created on %s, after this clone was made.\n", unrelatedDate(e.RemoteStart.Date))
		fmt.Fprintln(w, "This clone still holds the old history; syncing would push it back to the remote.")
		fmt.Fprintln(w)
		renderUnrelatedCarryOver(w, e, r)
	case e.LocalNewer():
		fmt.Fprintf(w, "This clone's history was rewritten or re-created on %s, after the remote's.\n", unrelatedDate(e.LocalStart.Date))
		renderUnrelatedLocalNewer(w, e, r)
	default:
		fmt.Fprintln(w, "One side's history was squashed (bd flatten / bd compact) or re-created.")
		fmt.Fprintln(w, "If the remote's is the new history, re-bootstrap this clone:")
		fmt.Fprintln(w)
		renderUnrelatedCarryOver(w, e, r)
		fmt.Fprintln(w, "If this clone's is the new history:")
		renderUnrelatedLocalNewer(w, e, r)
	}
}

// renderUnrelatedLocalNewer is the guidance for the clone holding the newer
// history: the squasher, pulling before it published the squash, or a store
// created by mistake.
func renderUnrelatedLocalNewer(w io.Writer, e *versioncontrolops.UnrelatedHistoryError, r *unrelatedRecovery) {
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  If you squashed it on purpose (bd flatten / bd compact), publish the squash.")
	renderUnrelatedPublishSquash(w, e, r)
	fmt.Fprintln(w)
	fmt.Fprintln(w, "  If this store was created by mistake (an accidental bd init), re-bootstrap instead:")
	renderUnrelatedServerNote(w, "    ", r)
	var steps []string
	if step := unrelatedBootstrapSourceStep(r); step != "" {
		steps = append(steps, step)
	}
	renderUnrelatedSteps(w, "    ", false, append(steps, unrelatedReplaceStoreSteps(r, ".unrelated")...))
	fmt.Fprintln(w, "  Do not use 'bd dolt push --force' for that case: it would overwrite the remote.")
}

// renderUnrelatedPublishSquash prints how to keep this clone's history with
// a force push: what the push drops from the remote, carried over first, then
// the push, and reset-data last, since it rebuilds the remote from this
// clone's HEAD and makes the drop permanent.
func renderUnrelatedPublishSquash(w io.Writer, e *versioncontrolops.UnrelatedHistoryError, r *unrelatedRecovery) {
	renderUnrelatedForcePushDrops(w, e, r.remoteOnly)
	fmt.Fprintln(w, "  To keep this clone's history, from this clone only:")
	fmt.Fprintln(w, "    1. Carry over first what you need of that: re-create it here, or check that")
	fmt.Fprintln(w, "       the clones that wrote it still hold it (they carry it over when they")
	fmt.Fprintln(w, "       are re-created; bd prints them the steps).")
	fmt.Fprintf(w, "    2. bd dolt push --force %s   # replace %s's history with this clone's\n", r.remote, r.remote)
	if e.Merge != nil {
		fmt.Fprintf(w, "    3. Re-create every other clone, the one that made commit %s first:\n", unrelatedShort(e.Merge.Hash))
	} else {
		fmt.Fprintln(w, "    3. Re-create every other clone:")
	}
	fmt.Fprintln(w, "       bd export --all there, replace its database with a fresh clone of the")
	fmt.Fprintln(w, "       remote, then bd import the export; the refusal bd prints there gives the")
	fmt.Fprintln(w, "       steps for its storage. bd bootstrap alone keeps an existing store.")
	fmt.Fprintf(w, "    4. Last, once nothing is missing: bd dolt remote reset-data %s --yes\n", r.remote)
	fmt.Fprintf(w, "       It reclaims %s's space by rebuilding it from this clone's HEAD, so pull\n", r.remote)
	fmt.Fprintln(w, "       first if another clone pushed since step 2. What step 2 dropped is then")
	fmt.Fprintln(w, "       gone for good.")
}

// renderUnrelatedForcePushDrops says what a force push of this clone would
// drop from the remote: the beads the remote's tip holds beyond this clone's.
func renderUnrelatedForcePushDrops(w io.Writer, e *versioncontrolops.UnrelatedHistoryError, l *unrelatedHistoryListing) {
	switch {
	case l == nil:
		fmt.Fprintf(w, "  A force push drops whatever %s holds beyond this clone.\n", e.Ref)
	case l.Err != nil:
		fmt.Fprintf(w, "  A force push drops whatever %s holds beyond this clone (bd could not list it: %v).\n", e.Ref, l.Err)
	case len(l.Only) == 0 && len(l.Differ) == 0:
		fmt.Fprintf(w, "  %s holds no bead this clone lacks or holds differently.\n", e.Ref)
	default:
		fmt.Fprintf(w, "  A force push drops what %s holds beyond this clone:\n", e.Ref)
		renderUnrelatedListing(w, "    ", l, "Only in "+e.Ref, "Differ from this clone")
	}
}

// unrelatedBootstrapSourceStep is the step that points bd bootstrap at
// r.remote, or "" when sync.remote already names its URL. bd bootstrap takes
// no remote: it clones sync.remote (git origin's Dolt data when unset), so a
// refusal from any other remote would otherwise re-create this clone from a
// different history than the one that refused it. A URL that carries
// credentials is not printed; any other is spelled for a shell
// (unrelatedCommandArg).
func unrelatedBootstrapSourceStep(r *unrelatedRecovery) string {
	url, placeholder := r.remoteURL, "<"+r.remote+"'s URL>"
	if url != "" && url == r.syncRemote {
		return ""
	}
	if redactRemoteURL(url) != url {
		url = ""
	}
	arg, note := unrelatedCommandArg(r.goos, url, placeholder)
	return fmt.Sprintf("bd config set sync.remote %s   # bd bootstrap clones sync.remote", arg) + note
}

// renderUnrelatedCarryOver prints the recipe that re-creates this clone from
// the refused remote, carrying its beads over: export, replace the database
// with a fresh clone of the remote (unrelatedReplaceStoreSteps), import; then
// what this clone holds that the remote lacks. When the remote itself carries
// the merge, a clone re-created from it now would hold the old history
// again, so the recipe first waits for the squash to be published again, and
// the export comes after the wait, so beads written meanwhile come along.
func renderUnrelatedCarryOver(w io.Writer, e *versioncontrolops.UnrelatedHistoryError, r *unrelatedRecovery) {
	var steps []string
	remoteCarriesMerge := e.Merge != nil && e.Op == "pull"
	if remoteCarriesMerge {
		steps = append(steps, fmt.Sprintf("Wait until %s holds the squashed history again: bd dolt pull then\nno longer names commit %s.", r.remote, unrelatedShort(e.Merge.Hash)))
	}
	steps = append(steps, "bd export --all -o stale-clone.jsonl   # save every bead this clone holds")
	if step := unrelatedBootstrapSourceStep(r); step != "" {
		steps = append(steps, step)
	}
	steps = append(steps, unrelatedReplaceStoreSteps(r, ".stale")...)
	steps = append(steps,
		"bd import --dry-run --json stale-clone.jsonl   # what the import would replace",
		"bd import stale-clone.jsonl   # bring this clone's beads back",
	)
	if remoteCarriesMerge {
		fmt.Fprintf(w, "Re-create this clone from %s once the squash is back, carrying its beads over:\n", r.remote)
	} else {
		fmt.Fprintf(w, "Re-bootstrap this clone from %s, carrying its beads over:\n", r.remote)
	}
	renderUnrelatedServerNote(w, "  ", r)
	renderUnrelatedSteps(w, "  ", true, steps)
	fmt.Fprintf(w, "  bd import replaces a bead %s also holds with this clone's copy, as a whole,\n", r.remote)
	fmt.Fprintf(w, "  only when this clone's copy was updated later: then %s's edits to it are\n", r.remote)
	fmt.Fprintln(w, "  lost, and otherwise this clone's are. The dry run lists the beads it would")
	fmt.Fprintf(w, "  replace under \"updated_issues\"; to keep %s's copy of one, delete its line\n", r.remote)
	fmt.Fprintf(w, "  from stale-clone.jsonl before the import. Beads deleted on %s since this\n", r.remote)
	fmt.Fprintln(w, "  clone last synced come back with the import; close or delete them again.")
	fmt.Fprintln(w)
	renderUnrelatedListing(w, "", r.local, "Only in this clone", "Differ from "+e.Ref)
}

// unrelatedReplaceStoreSteps are the steps that replace this clone's
// database with a fresh clone of the remote, by where it lives
// (unrelatedStoreKind); suffix names the old store moved aside. Why the
// server steps: bd bootstrap's clone fails with Error 1007 on a database a
// running server still holds (bd's own server after the move, any server
// before the drop), and a server that dropped a database can fail a clone of
// a git remote into the same name until it restarts. bd's shared server is
// restarted with bd dolt stop and then bd dolt start: shared-server mode is
// externally managed (doltserver.ServerModeExternal), so no bd command starts
// that server on its own, unlike bd's own server, which bd bootstrap starts
// unless auto-start is off.
func unrelatedReplaceStoreSteps(r *unrelatedRecovery, suffix string) []string {
	if r.store == unrelatedStoreSharedServer || r.store == unrelatedStoreExternalServer {
		db := unrelatedDatabaseOrPlaceholder(r.database)
		steps := []string{
			"bd backup init <path>   # a backup destination, unless one is set up",
			"bd backup sync   # keep a full copy of the old database",
			fmt.Sprintf("bd sql 'DROP DATABASE `%s`'   # this clone's database only", db),
		}
		if r.store == unrelatedStoreSharedServer {
			steps = append(steps,
				"bd dolt stop   # restart bd's shared server: this interrupts every workspace on it",
				"bd dolt start   # bd's shared server does not start again on its own",
			)
		} else {
			steps = append(steps, fmt.Sprintf("Restart the Dolt server at %s (bd does not run it): until it\nrestarts, a clone into the dropped database's name can fail.", unrelatedServerOrPlaceholder(r.server)))
		}
		return append(steps, fmt.Sprintf("bd bootstrap   # clone %s's history into a new %s", r.remote, db))
	}
	var steps []string
	if r.store == unrelatedStoreOwnServer {
		steps = append(steps, "bd dolt stop   # bd's server for this clone holds the store open")
	}
	return append(steps,
		unrelatedMoveAsideStep(r, suffix),
		fmt.Sprintf("bd bootstrap   # re-clone %s's history", r.remote),
	)
}

// unrelatedMoveAsideStep is the step that moves this clone's store aside, to
// its name with suffix appended, its directory spelled for a shell
// (unrelatedCommandArg).
func unrelatedMoveAsideStep(r *unrelatedRecovery, suffix string) string {
	const placeholder = "<the .beads Dolt data directory>"
	from, note := unrelatedCommandArg(r.goos, r.storeDir, placeholder)
	to := placeholder + suffix
	if from != placeholder {
		to, _ = unrelatedCommandArg(r.goos, r.storeDir+suffix, placeholder+suffix)
	}
	return fmt.Sprintf("mv %s %s   # move the old store aside", from, to) + note
}

// unrelatedCommandArg is value as one argument of a command the guidance
// prints for a shell on goos (remedy.CommandArg): as it is when it is a
// plain word, quoted when it needs quoting, and placeholder when no quoting
// passes it on unchanged there, with note, a line to print after the
// command's, naming value escaped. An empty value is placeholder alone.
func unrelatedCommandArg(goos, value, placeholder string) (arg, note string) {
	if value == "" {
		return placeholder, ""
	}
	arg, note = remedy.CommandArg(goos, value, placeholder)
	if note != "" {
		note = "\n" + strings.TrimSpace(note)
	}
	return arg, note
}

// renderUnrelatedServerNote says, for a database on a shared or external
// server, why the recipe replaces it there rather than under .beads.
func renderUnrelatedServerNote(w io.Writer, indent string, r *unrelatedRecovery) {
	if r.store != unrelatedStoreSharedServer && r.store != unrelatedStoreExternalServer {
		return
	}
	fmt.Fprintf(w, "%sThis clone's database, %s, is on the Dolt server at %s,\n", indent,
		unrelatedDatabaseOrPlaceholder(r.database), unrelatedServerOrPlaceholder(r.server))
	fmt.Fprintf(w, "%snot under .beads, so it is replaced there; the server's other databases\n", indent)
	fmt.Fprintf(w, "%sare left alone. Every clone that uses it shares it: replace it once,\n", indent)
	fmt.Fprintf(w, "%swhile none of them writes.\n", indent)
}

// renderUnrelatedSteps prints steps under indent, numbered when numbered is
// set, with each step's continuation lines aligned under its first.
func renderUnrelatedSteps(w io.Writer, indent string, numbered bool, steps []string) {
	for i, step := range steps {
		label := ""
		if numbered {
			label = fmt.Sprintf("%d. ", i+1)
		}
		cont := "\n" + indent + strings.Repeat(" ", len(label))
		fmt.Fprintf(w, "%s%s%s\n", indent, label, strings.ReplaceAll(step, "\n", cont))
	}
}

// unrelatedDatabaseOrPlaceholder is name for a bd sql step, or a placeholder
// when it is unknown or would not survive the step's quoting.
func unrelatedDatabaseOrPlaceholder(name string) string {
	if name == "" || strings.ContainsAny(name, "`'\\\n") {
		return "<this clone's database>"
	}
	return name
}

func unrelatedServerOrPlaceholder(server string) string {
	if server == "" {
		return "<its address>"
	}
	return server
}

// renderUnrelatedListing prints l's two sections under the given titles, each
// capped at unrelatedListLimit entries, with a bd diff pointer for the rest.
func renderUnrelatedListing(w io.Writer, indent string, l *unrelatedHistoryListing, onlyTitle, differTitle string) {
	if l == nil {
		return
	}
	if l.Err != nil {
		fmt.Fprintf(w, "%sCould not list the beads (%s): %v\n", indent, onlyTitle, l.Err)
		return
	}
	renderUnrelatedSection(w, indent, onlyTitle, l.Only)
	renderUnrelatedSection(w, indent, differTitle, l.Differ)
	if len(l.Only) > unrelatedListLimit || len(l.Differ) > unrelatedListLimit {
		fmt.Fprintf(w, "%s  … full list: bd diff %s %s\n", indent, l.From, l.To)
	}
}

func renderUnrelatedSection(w io.Writer, indent, title string, entries []*storage.DiffEntry) {
	fmt.Fprintf(w, "%s%s (%d):\n", indent, title, len(entries))
	for i, d := range entries {
		if i == unrelatedListLimit {
			fmt.Fprintf(w, "%s  … %d more\n", indent, len(entries)-unrelatedListLimit)
			break
		}
		fmt.Fprintf(w, "%s  %s  %s\n", indent, d.IssueID, unrelatedEntryTitle(d))
	}
}

func unrelatedEntryTitle(d *storage.DiffEntry) string {
	switch {
	case d.NewValue != nil:
		return d.NewValue.Title
	case d.OldValue != nil:
		return d.OldValue.Title
	}
	return ""
}

func renderUnrelatedMerge(w io.Writer, e *versioncontrolops.UnrelatedHistoryError, r *unrelatedRecovery) {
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
		renderUnrelatedPushTarget(w, e, r)
		if unrelatedOffersCarryOver(e) {
			renderUnrelatedCarryOver(w, e, r)
		}
		return
	}
	fmt.Fprintf(w, "%s Refusing to merge %s: it carries commit %s,\n", ui.RenderFailIcon(), e.Ref, unrelatedShort(m.Hash))
	fmt.Fprintf(w, "  made by %s on %s, which merged two unrelated histories\n", who, unrelatedDate(m.Date))
	fmt.Fprintln(w, "  (an old history and the squashed one that replaced it). Nothing was merged;")
	fmt.Fprintln(w, "  this clone's history is unchanged.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Another clone pushed the old history back onto the remote.")
	// A clone on either history reaches this refusal: the squasher through
	// the merge's squashed parent, a stale clone through its old one. Only
	// the first may publish its history again.
	switch {
	case e.LocalNewer():
		fmt.Fprintf(w, "This clone holds the squashed history (it starts at %s),\n", unrelatedCommitLine(e.LocalStart))
		fmt.Fprintln(w, "so it can publish the squash again.")
		renderUnrelatedPublishSquash(w, e, r)
	case e.RemoteNewer():
		fmt.Fprintf(w, "This clone holds the old history, which the squash of %s replaced.\n", unrelatedDate(e.RemoteStart.Date))
		fmt.Fprintln(w)
		renderUnrelatedOldSideOfMerge(w, e, r)
	default:
		fmt.Fprintln(w, "bd could not tell which of the two histories this clone holds.")
		fmt.Fprintln(w)
		fmt.Fprintln(w, "If it holds only the squashed history (it ran the squash, or was re-created")
		fmt.Fprintln(w, "from it), publish the squash again from it.")
		renderUnrelatedPublishSquash(w, e, r)
		fmt.Fprintln(w)
		fmt.Fprintln(w, "If it holds the old history:")
		renderUnrelatedOldSideOfMerge(w, e, r)
	}
}

// renderUnrelatedOldSideOfMerge is the guidance for a clone on the old
// history that meets the remote's merge of it and the squash: any push from
// it, forced or not, publishes the old history again. The squash is
// published again from a clone that holds only it, and this clone is
// re-created from the remote after that, carrying its beads over.
func renderUnrelatedOldSideOfMerge(w io.Writer, e *versioncontrolops.UnrelatedHistoryError, r *unrelatedRecovery) {
	fmt.Fprintln(w, "  Do not push from this clone, not even with --force: either puts the old")
	fmt.Fprintln(w, "  history back on the remote. Have the squash published again from a clone")
	fmt.Fprintln(w, "  that holds only the squashed history (the clone that ran the squash, or one")
	fmt.Fprintln(w, "  re-created from it); bd dolt pull there prints the steps.")
	if e.RemoteStart != nil {
		fmt.Fprintf(w, "  The squashed history starts at:  %s\n", unrelatedCommitLine(e.RemoteStart))
	}
	fmt.Fprintln(w)
	renderUnrelatedCarryOver(w, e, r)
}

// renderUnrelatedPushTarget says why the push was refused. Without a
// tracking ref the push's fetch refreshed, bd could not see what the remote
// holds, so it checked this clone's whole history. When the fetch found no
// such branch, the remote may be a new, empty one, which a force push may
// fill; when it failed for any other reason (e.FetchErr), the remote may hold
// anything, the merge included, so the guidance names the failure and offers
// no force push, which would overwrite what other clones pushed. Neither
// gives the steps that re-create this clone (unrelatedOffersCarryOver): a
// remote with no such branch has no history to re-create it from, and one
// that could not be fetched may already hold the merge, so the push may go
// through once it can be; a refusal then gives them.
func renderUnrelatedPushTarget(w io.Writer, e *versioncontrolops.UnrelatedHistoryError, r *unrelatedRecovery) {
	switch {
	case e.RemoteHead != "":
		fmt.Fprintln(w, "Pushing it would bring the old history back for every clone.")
	case e.FetchErr != nil:
		fmt.Fprintf(w, "bd could not fetch %s to see what the remote holds, so it checked every\n", e.Ref)
		fmt.Fprintln(w, "merge in this clone's history. The fetch failed:")
		fmt.Fprintf(w, "  %v\n", e.FetchErr)
		fmt.Fprintf(w, "Push again once %s can be fetched: if it already holds this merge, the push\n", r.remote)
		fmt.Fprintln(w, "goes through; if not, bd refuses it again and then gives the steps to take.")
		fmt.Fprintln(w, "Until then, keep this clone's database as it is. Do not force-push: that")
		fmt.Fprintln(w, "overwrites what other clones pushed, and if the remote holds the squashed")
		fmt.Fprintln(w, "history, this merge brings the old one back.")
	default:
		fmt.Fprintf(w, "%s has no %s branch yet (a new remote has none), so bd checked every\n", r.remote, unrelatedBranchName(e.Ref))
		fmt.Fprintln(w, "merge in this clone's history.")
		fmt.Fprintf(w, "If %s is a new, empty remote, nothing there can come back: publish this\n", r.remote)
		fmt.Fprintf(w, "clone's history with 'bd dolt push --force %s'.\n", r.remote)
	}
}

// unrelatedBranchName is the branch part of a tracking ref ("main" of
// "origin/main").
func unrelatedBranchName(ref string) string {
	if i := strings.Index(ref, "/"); i >= 0 {
		return ref[i+1:]
	}
	return ref
}

// printSquashedHistoryCloneNotice tells the operator who just replaced a
// remote's history (bd dolt remote reset-data, or bd flatten on a store with
// a remote) what happens to the other clones (GH#8733).
func printSquashedHistoryCloneNotice(w io.Writer) {
	fmt.Fprintln(w, "  Other clones must be re-created before they sync again: on each, bd export")
	fmt.Fprintln(w, "  --all, replace its database with a fresh clone of the remote, then bd import")
	fmt.Fprintln(w, "  the export; the refusal bd prints there gives the steps for its storage.")
	fmt.Fprintln(w, "  bd bootstrap alone keeps an existing store.")
	fmt.Fprintln(w, "  bd refuses to pull the squashed history into a clone still holding the old")
	fmt.Fprintln(w, "  one, and refuses a plain push of a merge of the two from it.")
	fmt.Fprintln(w, "  Clones running an older bd are not protected: their next sync merges the")
	fmt.Fprintln(w, "  old history back and pushes it. Upgrade or re-create them first.")
}
