package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	bdhttp "github.com/steveyegge/beads/backend/http"
	"github.com/steveyegge/beads/internal/beads"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

const remoteCanceled = "cancelled" //nolint:misspell // exact RemoteError wire code

var personalName = regexp.MustCompile("^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$")

func init() {
	rootCmd.PersistentFlags().StringP("remote", "R", "", "Use a named service for this command")
	rootCmd.AddCommand(newRemoteCommand())
	httpclient.RegisterPersonalBearer(personalBearer)
	httpclient.RegisterExternalBearer(externalBearer)
	cobra.OnFinalize(clearRemoteSelection)
}

func newRemoteCommand() *cobra.Command {
	root := &cobra.Command{
		Use: "remote", GroupID: "setup", Short: "Manage personal HTTP and BDP services", Annotations: map[string]string{skipStoreAnnotation: "1"},
	}
	// Cobra can stop parsing before a trailing --json on an invalid option.
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		if jsonOutput || slices.Contains(os.Args[1:], "--json") {
			if writeErr := outputJSON(map[string]any{"error": remoteProblem("invalid", "invalid option, run %s --help", cmd.CommandPath())}); writeErr != nil {
				return writeErr
			}
			return SilentExit()
		}
		return HandleError("%v", err)
	})
	for _, op := range []struct {
		use, short string
		min, max   int
	}{
		{"add NAME URL", "Register a personal service without contacting it", 2, 2},
		{"list", "List personal services", 0, 0},
		{"show NAME", "Inspect a personal service", 1, 1},
		{"remove NAME", "Forget a personal service", 1, 1},
		{"default [NAME]", "Inspect, select or clear the user fallback", 0, 1},
	} {
		c := &cobra.Command{Use: op.use, Short: op.short, Args: remoteArgs(op.min, op.max), SilenceUsage: true, SilenceErrors: true, RunE: runRemoteManagement}
		switch c.Name() {
		case "add":
			c.Flags().String("protocol", "", "Select auto (default, v0 first), bdp or v0 on first use")
		case "remove":
			c.Flags().Bool("force", false, "Clear all user and directory defaults naming this remote")
		case "default":
			c.Flags().Bool("clear", false, "Clear the selected default")
		}
		root.AddCommand(c)
	}
	addRemoteAuthCommands(root)
	return root
}

// remoteFailure is shared by preflight failures and individual batch results.
type remoteFailure struct {
	Code        string    `json:"code"`
	Message     string    `json:"message"`
	UserDefault *bool     `json:"userDefault,omitempty"`
	Directories *[]string `json:"directories,omitempty"`
}

func (e *remoteFailure) Error() string { return e.Message }

func remoteProblem(code, format string, args ...any) *remoteFailure {
	return &remoteFailure{Code: code, Message: fmt.Sprintf(format, args...)}
}

func classifyRemote(err error) *remoteFailure {
	var failure *remoteFailure
	switch {
	case errors.As(err, &failure):
		return failure
	case errors.Is(err, context.Canceled):
		return remoteProblem(remoteCanceled, "operation canceled")
	case errors.Is(err, config.ErrRemoteConflict), errors.Is(err, wire.ErrProjectMismatch):
		return remoteProblem("conflict", "%v", err)
	default:
		return remoteProblem("unavailable", "%v", err)
	}
}

func remoteExit(err error) error {
	if !jsonOutput {
		return HandleError("%v", err)
	}
	if writeErr := outputJSON(map[string]any{"error": classifyRemote(err)}); writeErr != nil {
		return writeErr
	}
	return SilentExit()
}

// Explain the missing operand in terms of the task, before loading config
// or opening a connection. Do not echo extra arguments that may contain secrets.
func remoteArgs(minimum, maximum int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) >= minimum && len(args) <= maximum {
			return nil
		}
		problem := "takes only one remote name"
		hint := "Run 'bd remote list' to see saved names."
		switch cmd.Name() {
		case "add":
			problem = "requires a name followed by a service URL"
			if len(args) == 1 && isRemoteName(args[0]) {
				problem = "requires a service URL after the remote name"
			}
			hint = "Example: bd remote add work https://example.com/bdp"
		case "list":
			problem = "takes no arguments"
			hint = "Run 'bd remote show NAME' to inspect one remote."
		case "default":
			problem = "takes at most one remote name"
			hint = "Omit NAME to see the default, or use 'bd remote default --clear' to clear it."
		default:
			if len(args) == 0 {
				problem = "requires a remote name"
			} else if cmd.Name() == "show" {
				hint = "To show a resource, use 'bd -R NAME show ID' or 'bd -R NAME bdp get ID'."
			}
		}
		message := fmt.Sprintf("%s %s.", cmd.CommandPath(), problem)
		recovery := fmt.Sprintf("Usage: %s %s\n%s", cmd.Parent().CommandPath(), cmd.Use, hint)
		return remoteExit(remoteProblem("invalid", "%s\n%s", message, recovery))
	}
}

func remoteEndpoint(r config.NamedRemote) (httpclient.Target, error) {
	u, err := url.Parse(r.URL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(r.URL, "#") || (u.Scheme != "https" && u.Scheme != "http") {
		return httpclient.Target{}, remoteProblem("invalid", "expected an HTTP(S) service URL without user information, query or fragment")
	}
	if _, err := httpclient.LoginScope(u); err != nil {
		return httpclient.Target{}, remoteProblem("invalid", "%v", err)
	}
	// No plaintext grant: BEADS_HTTP_ALLOW_INSECURE is the CLI's only
	// persistent one (#8854), and a named login refuses plaintext anyway.
	if requiresPlaintextConsent(u) {
		return httpclient.Target{}, remoteProblem("untrusted", "use HTTPS outside loopback")
	}
	if pref := r.ProtocolPreference; pref != "" && pref != "auto" && (pref != r.Protocol || (pref != "bdp" && pref != "v0")) {
		return httpclient.Target{}, remoteProblem("invalid", "protocol preference conflicts with registration")
	}
	if r.Verified && r.Protocol == "" {
		return httpclient.Target{}, remoteProblem("invalid", "verified remote has no protocol")
	}
	if r.Protocol != "" {
		if _, err := wire.ParseProtocol(r.Protocol); err != nil {
			return httpclient.Target{}, remoteProblem("invalid", "%v", err)
		}
	}
	// Clean form, as for a sidecar ca_file: the -R path writes it into one.
	if r.CAFile != "" && (!filepath.IsAbs(r.CAFile) || filepath.Clean(r.CAFile) != r.CAFile) {
		return httpclient.Target{}, remoteProblem("invalid", "expected an absolute CA file path in clean form")
	}
	return httpclient.Target{BaseURL: u, Protocol: r.Protocol, ExpectProjectID: r.Project, V0NotOffered: r.Native, CAFile: r.CAFile}, nil
}

func isRemoteName(name string) bool {
	return personalName.MatchString(name) && !slices.Contains([]string{"add", "list", "show", "remove", "default", "help", "login", "logout", "whoami", "status", "providers"}, name)
}

func checkNewRemote(r *config.PersonalRemotes, name string) error {
	if !isRemoteName(name) {
		return remoteProblem("invalid", "invalid or reserved remote name %q (use letters, digits, '-' or '_', starting with a letter or digit)", name)
	}
	if _, exists := r.Remotes[name]; exists {
		return remoteProblem("duplicate", "remote %q already exists, inspect it with bd remote show %s", name, name)
	}
	return nil
}

// Keep the public projection separate from configuration and account handles.
// An old pending registration still has its original constraint. Once
// verified, its wire alone cannot tell us how that wire was chosen.
func publicProtocol(entry config.NamedRemote) (string, string) {
	if entry.Verified {
		return entry.Protocol, entry.ProtocolPreference
	}
	if entry.Protocol != "" {
		return "", entry.Protocol
	}
	return "", "auto"
}

func protocolLabel(protocol, preference string, compact bool) string {
	label := protocol
	if label == "" {
		label = preference
	}
	if label == "bdp" {
		label = "BDP"
	}
	switch {
	case compact || preference == "" || label == "auto":
		return label
	case protocol == "":
		return label + " (forced, unverified)"
	case preference == "auto":
		return label + " (auto-detected)"
	default:
		return label + " (forced)"
	}
}

type remoteView struct {
	remoteDisplay
	LoginState         string `json:"loginState,omitempty"`
	Name               string `json:"name"`
	URI                string `json:"uri"`
	Scope              string `json:"scope,omitempty"`
	Protocol           string `json:"protocol,omitempty"`
	ProtocolPreference string `json:"protocolPreference,omitempty"`
	Project            string `json:"projectId,omitempty"`
	Provider           string `json:"provider,omitempty"`
	Default            bool   `json:"userDefault"`
	DirectoryDefault   bool   `json:"directoryDefault"`
}

type remoteRemoval struct {
	Name        string   `json:"name"`
	UserDefault bool     `json:"userDefault"`
	Directories []string `json:"directories"`
	// LoginRemoved says the removed name's login went with it (retireLogin).
	LoginRemoved bool `json:"loginRemoved"`
	// LoginKeptReason says why a login only the removed name used stayed:
	// its saved bearer could not be removed. bd remote logout URL removes it
	// later.
	LoginKeptReason string `json:"loginKeptReason,omitempty"`
}

func reportDefault(r *config.PersonalRemotes, name string) error {
	if jsonOutput {
		out := map[string]string{}
		if name != "" {
			out["name"] = name
		}
		return outputJSON(out)
	}
	if name == "" {
		return reportNames(r, nil, false)
	}
	return reportNames(r, []string{name}, false)
}

func reportNames(r *config.PersonalRemotes, names []string, list bool) error {
	var directoryName string
	if len(r.Directories) > 0 {
		dir, err := remoteDirectory()
		if err != nil {
			return remoteExit(err)
		}
		directoryName, _, err = directoryBinding(r, dir)
		if err != nil {
			return remoteExit(err)
		}
	}
	rows := make([]remoteView, 0, len(names))
	for _, name := range names {
		entry, ok := r.Remotes[name]
		if !ok {
			return remoteExit(remoteProblem("missing", "unknown remote %q, run bd remote list", name))
		}
		if _, err := remoteEndpoint(entry); err != nil {
			return remoteExit(fmt.Errorf("remote %q: %w", name, err))
		}
		provider := ""
		if entry.Account != "" {
			provider = "bearer"
			if entry.Provider != "" {
				provider = entry.Provider
			}
		}
		protocol, preference := publicProtocol(entry)
		display, state := savedDisplay(entry)
		rows = append(rows, remoteView{remoteDisplay: display, LoginState: state, Name: name, URI: entry.URL, Scope: entry.Scope, Protocol: protocol, ProtocolPreference: preference, Project: entry.Project, Provider: provider, Default: name == r.Default, DirectoryDefault: name == directoryName})
	}
	// The defaults below are the registry's; none selects a remote now.
	if ambientRemotesOff() && slices.ContainsFunc(rows, func(row remoteView) bool { return row.Default || row.DirectoryDefault }) {
		fmt.Fprintln(os.Stderr, ambientRemotesOffNote)
	}
	if jsonOutput {
		if list {
			return outputJSON(rows)
		}
		if len(rows) == 0 {
			return outputJSON(nil)
		}
		return outputJSON(rows[0])
	}
	if quietFlag {
		return nil
	}
	table := newRemoteTable()
	if list && len(rows) > 0 {
		fmt.Fprintln(table, "NAME\tAUTH\tDEFAULT\tPROTOCOL\tENDPOINT")
	}
	for _, row := range rows {
		protocol := protocolLabel(row.Protocol, row.ProtocolPreference, list)
		marker := "-"
		if row.Default && row.DirectoryDefault {
			marker = "user, directory"
		} else if row.Default {
			marker = "user"
		} else if row.DirectoryDefault {
			marker = "directory"
		}
		provider := row.remoteDisplay.Name
		if provider == "" {
			provider = "-"
		}
		if list {
			fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", row.Name, provider, marker, protocol, row.URI)
			continue
		}
		project, configuration, identity := row.Project, row.Provider, "unknown"
		if project == "" {
			project = "-"
		}
		if configuration == "" {
			configuration = "-"
		}
		if row.Subject != "" {
			identity = row.Subject + " (helper-reported)"
		}
		login := "signed out"
		if row.LoginState == "signedIn" {
			login = "signed in"
		} else if row.LoginState == "unavailable" {
			login = "unavailable"
		}
		fmt.Fprintf(table, "Remote:\t%s\nEndpoint:\t%s\nProtocol:\t%s\nDefault:\t%s\nProject:\t%s\nProvider:\t%s\nConfiguration:\t%s\nIdentity:\t%s\nLogin:\t%s\n", row.Name, row.URI, protocol, marker, project, provider, configuration, identity, login)
		if row.Grant != "" {
			fmt.Fprintf(table, "Grant:\t%s\n", row.Grant)
		}
	}
	if err := table.Flush(); err != nil {
		return err
	}
	if !list && len(rows) == 0 {
		fmt.Println("No default remote")
	} else if list && len(rows) == 0 {
		fmt.Println("No saved remotes. Use 'bd remote add NAME URL' to register a service.")
	}
	return nil
}

func runRemoteManagement(cmd *cobra.Command, args []string) error {
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return remoteExit(err)
	}
	var name string
	removed := remoteRemoval{Directories: []string{}}
	if len(args) > 0 {
		name = args[0]
	}
	switch cmd.Name() {
	case "list":
		names := make([]string, 0, len(r.Remotes))
		for k := range r.Remotes {
			names = append(names, k)
		}
		slices.Sort(names)
		return reportNames(r, names, true)
	case "show":
		return reportNames(r, args, false)
	case "add":
		if err := checkNewRemote(r, name); err != nil {
			return remoteExit(err)
		}
		protocol, _ := cmd.Flags().GetString("protocol")
		if protocol == "" && cmd.Flags().Changed("protocol") {
			return remoteExit(remoteProblem("invalid", "expected --protocol auto, bdp or v0"))
		}
		entry := config.NamedRemote{URL: args[1], ProtocolPreference: protocol, Registration: rand.Text()}
		if protocol == "auto" || protocol == "" {
			entry.ProtocolPreference = "auto"
		} else {
			entry.Protocol = protocol
		}
		_, err = remoteEndpoint(entry)
		if err != nil {
			return remoteExit(err)
		}

		r.Remotes[name] = entry

	case "remove":
		entry, ok := r.Remotes[name]
		if !ok {
			return remoteExit(remoteProblem("missing", "unknown remote %q, run bd remote list", name))
		}
		removed.Name, removed.UserDefault = name, r.Default == name
		for path, n := range r.Directories {
			if n == name {
				removed.Directories = append(removed.Directories, path)
			}
		}
		slices.Sort(removed.Directories)
		force, _ := cmd.Flags().GetBool("force")
		if !force && (removed.UserDefault || len(removed.Directories) > 0) {
			failure := remoteProblem("referenced", "remote %q is a default (user=%t, directories=%q). Run 'bd remote remove %s --force' to clear these references.", name, removed.UserDefault, removed.Directories, name)
			failure.UserDefault, failure.Directories = &removed.UserDefault, &removed.Directories
			return remoteExit(failure)
		}
		if removed.UserDefault {
			r.Default = ""
		}
		for _, path := range removed.Directories {
			delete(r.Directories, path)
		}
		delete(r.Remotes, name)
		// Removing a registration never mutates shared credentials, but a
		// login only this name used would otherwise stay at rest with no
		// command left that reaches it. Removing the name is the job, and it
		// always happens: a login that cannot be retired now is kept, and
		// stays reachable through bd remote logout URL.
		var retirement loginRetirement
		err := r.WithRegistryLock(func(saveRegistry func() error) error {
			retirement = retireLogin(r, entry)
			return saveRegistry()
		})
		if err != nil {
			return remoteExit(err)
		}
		removed.LoginRemoved, removed.LoginKeptReason = retirement.removed, retirement.kept
		if retirement.kept != "" {
			how := "bd remote logout with its URL"
			if retirement.logout != "" {
				how = "bd remote logout " + retirement.logout
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Note: the saved login of remote %s was not removed: %s. Remove it with: %s\n", name, retirement.kept, how)
		}
		if jsonOutput {
			return outputJSON(removed)
		}
		switch {
		case removed.LoginRemoved && (removed.UserDefault || len(removed.Directories) > 0):
			fmt.Printf("Removed remote %s and its saved login, and cleared its defaults\n", name)
		case removed.LoginRemoved:
			fmt.Printf("Removed remote %s and its saved login\n", name)
		case removed.UserDefault || len(removed.Directories) > 0:
			fmt.Printf("Removed remote %s and cleared its defaults\n", name)
		default:
			fmt.Println("Removed remote", name)
		}
		return nil
	case "default":
		clear, _ := cmd.Flags().GetBool("clear")
		if clear && len(args) > 0 {
			return remoteExit(remoteProblem("invalid", "choose either 'bd remote default NAME' to set the default or 'bd remote default --clear' to clear it"))
		}
		if !clear && len(args) == 0 {
			return reportDefault(r, r.Default)
		}
		if !clear {
			if _, ok := r.Remotes[name]; !ok {
				return remoteExit(remoteProblem("missing", "unknown remote %q, run bd remote list", name))
			}
		}
		r.Default = name
	}
	if err := r.Save(); err != nil {
		return remoteExit(err)
	}
	if cmd.Name() == "default" {
		return reportDefault(r, name)
	}
	return reportNames(r, []string{name}, false)
}

// retireLogin forgets the login entry, a registration being removed from r,
// was bound to, when no other name and no URL default use it: the rule a
// login applies to the handle it replaces. A helper's or a credentials-file
// section's own session is left to it, as for a replaced login. It reports
// whether a login was removed, and runs under the registry lock.
//
// It never stops the removal. When the login cannot be checked or its saved
// bearer cannot be removed (the keychain holding it does not answer or
// confirm the removal), the login record is kept, and kept says why: the
// login then belongs to no name and is not its URL's default, which is
// exactly what bd remote logout URL also removes.
func retireLogin(r *config.PersonalRemotes, entry config.NamedRemote) loginRetirement {
	if entry.Account == "" {
		return loginRetirement{}
	}
	// The URL to name in a note: the registration's own when it is a valid
	// endpoint, which never carries user information.
	logout := ""
	if _, err := remoteEndpoint(entry); err == nil {
		logout = entry.URL
	}
	file, err := loginFile()
	if err != nil {
		return loginRetirement{kept: fmt.Sprintf("the login book cannot be read (%v)", err), logout: logout}
	}
	book, err := loadLoginBook(file)
	if err != nil {
		return loginRetirement{kept: fmt.Sprintf("the login book cannot be read (%v)", err), logout: logout}
	}
	scope, row := loginRowOf(book, entry)
	if row == nil || row.Default == entry.Account || len(boundNames(r, scope, entry.Account)) > 0 {
		return loginRetirement{}
	}
	if err := row.forget(scope, entry.Account, func() error { return book.save(file) }, nil, nil); err != nil {
		if logout == "" {
			// A login scope is a URL bd remote logout takes, and holds no
			// user information.
			logout = scope
		}
		return loginRetirement{kept: err.Error(), logout: logout}
	}
	return loginRetirement{removed: true}
}

// loginRetirement is what retireLogin did with a removed name's login:
// removed it, or kept it for the reason kept, to be removed later by
// bd remote logout with the URL logout ("" when bd cannot name one).
type loginRetirement struct {
	removed      bool
	kept, logout string
}

// loginRowOf finds the login book row holding entry's account: the row of
// entry's login scope, or, when its URL no longer gives one (a registry
// edited by hand), the one row that holds the account. Handles are random
// per login, so two rows holding one is a book bd did not write; it finds
// none then, and none when no row holds the account.
func loginRowOf(book loginBook, entry config.NamedRemote) (string, *remoteLogins) {
	if target, err := remoteEndpoint(entry); err == nil {
		if scope, err := httpclient.LoginScope(target.BaseURL); err == nil {
			if row := book.Scopes[scope]; row != nil {
				if _, ok := row.Accounts[entry.Account]; ok {
					return scope, row
				}
			}
		}
	}
	found := ""
	for scope, row := range book.Scopes {
		if row == nil {
			continue
		}
		if _, ok := row.Accounts[entry.Account]; ok {
			if found != "" {
				return "", nil
			}
			found = scope
		}
	}
	if found == "" {
		return "", nil
	}
	return found, book.Scopes[found]
}

// Record independent identity evidence only after a successful handshake.
// A previously confirmed scope must remain visible on every later use.
func (probe *remoteProbe) pin(entry *config.NamedRemote) error {
	scope := probe.handshake.BDPScope
	if entry.Scope != "" && entry.Scope != scope {
		return remoteProblem("conflict", "BDP scope changed or is no longer advertised, check the registered destination")
	}
	if scope != "" {
		u, err := url.Parse(scope)
		if err != nil || !u.IsAbs() || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return remoteProblem("untrusted", "invalid BDP scope identity")
		}
	}
	if !entry.Verified {
		_, entry.ProtocolPreference = publicProtocol(*entry)
	}
	entry.Scope = scope
	entry.Project = probe.target.ExpectProjectID
	entry.Protocol = string(probe.report.protocol)
	entry.Native = probe.target.V0NotOffered
	entry.Verified = true
	return nil
}

func resolveNamedRemote(r *config.PersonalRemotes, name string) (httpclient.Target, error) {
	entry, ok := r.Remotes[name]
	if !ok {
		return httpclient.Target{}, remoteExit(remoteProblem("missing", "unknown remote %q, run bd remote list", name))
	}
	t, err := remoteEndpoint(entry)
	if err != nil {
		return t, remoteExit(err)
	}
	scope, err := httpclient.LoginScope(t.BaseURL)
	if err != nil {
		return t, err
	}
	selection := &loginSelection{scope: scope, account: entry.Account}
	if entry.Provider != "" {
		file, err := loginFile()
		if err != nil {
			return t, remoteExit(err)
		}
		book, err := loadLoginBook(file)
		if err != nil {
			return t, remoteExit(err)
		}
		a, ok := book.row(scope).Accounts[entry.Account]
		if !ok || a.Provider != entry.Provider || a.Handle == "" || a.Pin == "" {
			return t, remoteExit(remoteProblem("unavailable", "no login for account at this endpoint, run bd remote login again"))
		}
		selection.external = &a
	}
	selectedLogin.Store(selection)
	if entry.Verified && entry.Protocol != "bdp" {
		return t, nil
	}
	probe := remoteProbe{target: t}
	if err := probe.verify(entry.Protocol, entry.Protocol != "", ""); err != nil {
		return t, remoteExit(err)
	}
	t = probe.target
	probed := entry
	if err := probe.pin(&entry); err != nil {
		return t, remoteExit(err)
	}
	if entry == r.Remotes[name] {
		return t, nil
	}
	r.Remotes[name] = entry
	if err := r.Save(); err != nil {
		if !errors.Is(err, config.ErrRemoteConflict) {
			return t, remoteExit(err)
		}
		if err := savePin(name, probed, entry); err != nil {
			return t, remoteExit(err)
		}
	}
	return t, nil
}

// savePin records name's first-use pin after another command changed or
// locked the registry meanwhile, which is common when commands for a new
// registration run in parallel: each probes and pins it. It records the pin
// only on the registration that was probed and never over a different one;
// if the registry stays busy it leaves the pin to a later command, since
// this one verified its target either way.
func savePin(name string, probed, pinned config.NamedRemote) error {
	fresh, err := config.LoadPersonalRemotes()
	if err != nil {
		return err
	}
	switch current, ok := fresh.Remotes[name]; {
	case ok && current == pinned:
		return nil // another command recorded the same pin
	case !ok || current != probed:
		return remoteProblem("conflict", "remote %q changed while it was being checked, retry", name)
	}
	fresh.Remotes[name] = pinned
	if err := fresh.Save(); err != nil && !errors.Is(err, config.ErrRemoteConflict) {
		return err
	}
	return nil
}

var remoteCleanup func()

func clearRemoteSelection() {
	selectedRemoteContext = nil
	qualifiedReads = nil
	qualifiedGet = false
	selectedLogin.Store(nil)
	if remoteCleanup != nil {
		remoteCleanup()
		remoteCleanup = nil
	}
}

// Explicit local selectors take precedence over both BD_REMOTE and the
// personal fallback. Help must use the same rule without probing a service.
func hasLocalSelector(cmd *cobra.Command) bool {
	flags := cmd.Root().PersistentFlags()
	return flags.Changed("db") || flags.Changed("database") || flags.Changed("global") || changeDir != "" || cmd.Flags().Changed("scope")
}

func remoteDirectory() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(dir)
}

// directoryBinding is shared by routing, inspection and disconnect. A
// nearer workspace or repository owns its own choices, even if unbound.
func directoryBinding(r *config.PersonalRemotes, dir string) (name, owner string, err error) {
	if len(r.Directories) == 0 {
		return "", "", nil
	}
	for {
		if name, ok := r.Directories[dir]; ok {
			if !isRemoteName(name) {
				return "", "", fmt.Errorf("invalid directory default at %s", dir)
			}
			return name, dir, nil
		}
		stop := false
		for _, marker := range []string{".beads", ".git"} {
			if _, err := os.Lstat(filepath.Join(dir, marker)); err == nil {
				stop = true
				break
			} else if !os.IsNotExist(err) {
				return "", "", err
			}
		}
		parent := filepath.Dir(dir)
		if stop || parent == dir {
			break
		}
		dir = parent
	}
	return "", "", nil
}

// A directory stores only the registration name. URL activation and
// restoration remain owned by connect, including its workspace checks.
func namedConnection(cmd *cobra.Command, args []string, beadsDir string, clear bool) (bool, error) {
	dir, err := remoteDirectory()
	if err != nil {
		return true, err
	}
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return true, err
	}
	current, owner, err := directoryBinding(r, dir)
	if err != nil {
		return true, err
	}
	bound := owner == dir
	if clear {
		if owner != "" && !bound {
			return true, fmt.Errorf("connection to %q is inherited from %q, run 'bd disconnect' in that directory", current, owner)
		}
		if !bound {
			return false, nil
		}
		delete(r.Directories, dir)
		if err := r.Save(); err != nil {
			return true, err
		}
		if jsonOutput {
			return true, outputJSON(map[string]any{"cleared": true, "name": current})
		}
		fmt.Printf("Disconnected %s from this directory.\n", current)
		return true, nil
	}
	if len(args) == 0 {
		if owner == "" {
			return false, nil
		}
		if _, given, err := connectProtocolChoice(cmd); err != nil || given {
			return true, fmt.Errorf("protocol flags require a URL")
		}
		entry, ok := r.Remotes[current]
		if !ok {
			return true, fmt.Errorf("unknown remote %q, run bd remote list", current)
		}
		if _, err := remoteEndpoint(entry); err != nil {
			return true, err
		}
		if ambientRemotesOff() {
			fmt.Fprintln(os.Stderr, ambientRemotesOffNote)
		}
		if jsonOutput {
			return true, outputJSON(map[string]any{"connected": true, "name": current, "directory": owner, "inherited": !bound, "url": entry.URL})
		}
		if !bound {
			fmt.Printf("Inherited from %s\n", owner)
		} else {
			fmt.Printf("Connected in %s\n", owner)
		}
		return true, reportNames(r, []string{current}, false)
	}
	name := args[0]
	if !isRemoteName(name) {
		if bound {
			return true, fmt.Errorf("this directory is connected to %q, run 'bd disconnect' before attaching a URL", current)
		}
		return false, nil
	}
	for _, flag := range []string{"force", "expect-project-id", "ca-file", "allow-plaintext", "protocol", "bdp", "v0"} {
		if cmd.Flags().Changed(flag) {
			return true, fmt.Errorf("--%s applies only to a URL, a named connection uses the registration", flag)
		}
	}
	entry, ok := r.Remotes[name]
	if !ok {
		return true, fmt.Errorf("unknown remote %q, run bd remote list", name)
	}
	if _, err := remoteEndpoint(entry); err != nil {
		return true, err
	}
	if _, err := os.Lstat(httpclient.TargetPath(beadsDir)); err == nil {
		return true, fmt.Errorf("this workspace has a URL connection, run 'bd disconnect' before selecting a name")
	} else if !os.IsNotExist(err) {
		return true, err
	}
	r.Directories[dir] = name
	if err := r.Save(); err != nil {
		return true, err
	}
	return true, reportNames(r, []string{name}, false)
}

type remoteContext struct {
	Name               string `json:"remote"`
	Source             string `json:"selected_by"`
	URI                string `json:"uri"`
	Protocol           string `json:"protocol,omitempty"`
	ProtocolPreference string `json:"protocol_preference,omitempty"`
	Project            string `json:"project_id,omitempty"`
	Backend            string `json:"backend"`
}

func (info remoteContext) print() error {
	if jsonOutput {
		return outputJSON(info)
	}
	fmt.Printf("Remote: %s\nSelected by: %s\nURL: %s\n", info.Name, info.Source, info.URI)
	if info.Protocol != "" {
		fmt.Printf("Protocol: %s\n", info.Protocol)
	}
	if info.Project != "" {
		fmt.Printf("Project: %s\n", info.Project)
	}
	return nil
}

var selectedRemoteContext *remoteContext

// noPersonalRemotesEnv turns off every implicit use of the personal registry
// and login book: ambient named-remote selection (BD_REMOTE, directory
// connections from bd connect NAME, and the user default, which outside a
// workspace would stand in for one), and the URL default login
// (personalBearer). -R NAME and qualified //NAME/ID operands still select a
// remote. An orchestrator that runs bd for its own workspaces sets it, so a
// user's personal registry and logins cannot redirect its agents' bd. An
// empty value means unset.
const noPersonalRemotesEnv = "BD_NO_PERSONAL_REMOTES"

// ambientRemotesOff reports whether noPersonalRemotesEnv is 1, true or yes
// (any case) in the caller's own environment; a project .beads/.env cannot
// set it (creds.AllowedProjectEnvKey).
func ambientRemotesOff() bool {
	switch strings.ToLower(strings.TrimSpace(config.PrivateGetenv(noPersonalRemotesEnv))) {
	case "1", "true", "yes":
		return true
	}
	return false
}

// ambientOffHint is what a refusal to guess a remote adds while
// ambientRemotesOff: the reason none was found.
func ambientOffHint() string {
	if !ambientRemotesOff() {
		return ""
	}
	return " (" + noPersonalRemotesEnv + " is set: bd selects none from BD_REMOTE, a directory connection or the user default)"
}

// ambientRemotesOffNote is what commands that report a default or current
// remote add while ambientRemotesOff.
const ambientRemotesOffNote = "Note: " + noPersonalRemotesEnv + " is set, so bd selects no remote from BD_REMOTE, a directory connection or the user default; select one with -R NAME"

// ambientRemote returns an empty name for ordinary workspace discovery.
// Never inherit a parent directory choice across a nested workspace or repository.
//
// A workspace the environment names (BEADS_DIR, BEADS_DB, BD_DB) wins over
// BD_REMOTE: an orchestrator that runs bd for one workspace (setting
// BEADS_DIR for every bd it starts) passes the rest of its user's
// environment through, and an exported BD_REMOTE must never send that
// workspace's reads and writes to another service. -R still wins over both.
//
// BD_NO_PERSONAL_REMOTES turns ambient selection off altogether
// (ambientRemotesOff): none of BD_REMOTE, a directory connection or the
// user default selects a remote then.
func ambientRemote(r *config.PersonalRemotes) (string, string, error) {
	if os.Getenv("BEADS_DIR") != "" || os.Getenv("BEADS_DB") != "" || os.Getenv("BD_DB") != "" || ambientRemotesOff() {
		return "", "", nil
	}
	if name := config.PrivateGetenv("BD_REMOTE"); name != "" {
		if _, ok := r.Remotes[name]; !ok {
			return "", "", fmt.Errorf("BD_REMOTE selects unknown remote %q, run bd remote list or unset BD_REMOTE", name)
		}
		return name, "BD_REMOTE", nil
	}
	if len(r.Directories) > 0 {
		dir, err := remoteDirectory()
		if err != nil {
			return "", "", err
		}
		name, owner, err := directoryBinding(r, dir)
		if err != nil {
			return "", "", err
		}
		if name != "" {
			return name, "directory " + owner, nil
		}
	}
	if beads.FindBeadsDir() != "" {
		return "", "", nil
	}
	return r.Default, "user default", nil
}

func selectPersonalRemote(cmd *cobra.Command, args []string) error {
	flags := cmd.Root().PersistentFlags()
	explicit := flags.Changed("remote")
	path := commandRegistryPath(cmd)
	switch path {
	case "list", "show", "ready", "create", "update", "close", "delete", "context", "bdp get", "bdp list", "asbuilt", "stdlib", "call", "bdp call", "bdp create", "bdp put", "bdp update", "bdp delete", "bdp revisions":
	default:
		if explicit {
			return HandleErrorRespectJSON("-R does not apply to bd %s", path)
		}
		return nil
	}
	if hasLocalSelector(cmd) {
		switch path {
		case "show", "update", "close", "delete", "bdp get", "bdp revisions", "bdp put", "bdp update", "bdp delete":
			for _, arg := range args {
				if strings.HasPrefix(arg, "//") {
					return HandleErrorRespectJSON("qualified operands conflict with local selectors and --scope")
				}
			}
		}
		return nil
	}
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	name, _ := flags.GetString("remote")
	source := "--remote"
	qualified, err := planQualified(cmd, args, r, path)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	if qualifiedReads != nil {
		return nil
	}
	if qualified != "" {
		name = qualified
		source = "qualified operand"
	} else if !explicit {
		name, source, err = ambientRemote(r)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if name == "" {
			return nil
		}
	}
	if path == "context" {
		entry, ok := r.Remotes[name]
		if !ok {
			return HandleErrorRespectJSON("unknown remote %q, run bd remote list", name)
		}
		if _, err := remoteEndpoint(entry); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		protocol, preference := publicProtocol(entry)
		selectedRemoteContext = &remoteContext{Name: name, Source: source, URI: entry.URL, Protocol: protocol, ProtocolPreference: preference, Project: entry.Project, Backend: httpclient.Backend}
		return nil
	}
	var restore []func()
	var temp string
	remoteCleanup = func() {
		for _, f := range restore {
			f()
		}
		if temp != "" {
			_ = os.RemoveAll(temp)
		}
	}
	env := map[string]string{"BEADS_DB": "", "BD_DB": ""}
	temp, err = os.MkdirTemp("", "bd-remote-")
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	workspace := filepath.Join(temp, ".beads")
	if err := os.Mkdir(workspace, 0700); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	t, resolveErr := resolveNamedRemote(r, name)
	if resolveErr != nil {
		return resolveErr
	}
	if err = bdhttp.Attach(workspace, t); err != nil {
		return err
	}
	env["BEADS_DIR"] = workspace
	for key, value := range env {
		prev, present := os.LookupEnv(key)
		restore = append(restore, func() {
			if present {
				_ = os.Setenv(key, prev)
			} else {
				_ = os.Unsetenv(key)
			}
		})
		if value != "" {
			err = os.Setenv(key, value)
		} else {
			err = os.Unsetenv(key)
		}
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
	}
	return nil
}
