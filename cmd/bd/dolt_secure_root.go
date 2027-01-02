package main

// `bd dolt secure-root`: the opt-in that gives an existing proxied-server
// workspace's Dolt root account a password.
//
// bd sets the root password of a proxied server only on a server root it
// creates (server.ManagesRootPassword). An existing workspace keeps the
// passwordless root an older bd created, so every older bd keeps working on
// it, until someone runs this command once every bd that uses the workspace
// is 1.4.1 or later.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/doltserver"
	"github.com/steveyegge/beads/internal/storage/dbproxy/proxy"
	"github.com/steveyegge/beads/internal/storage/dbproxy/server"
	"github.com/steveyegge/beads/internal/storage/dbproxy/util"
	"github.com/steveyegge/beads/internal/ui"
)

// secureRootOlderBdNotice is what the command says about older bd, every
// time it leaves the root secured.
const secureRootOlderBdNotice = "Every bd that uses this workspace must be 1.4.1 or later. " +
	"Older bd (1.4.1-rc.1, 1.4.0, 1.3.x and earlier) fails on it with Error 1045 (Access denied for user 'root'); " +
	"bd 1.3.x first reports \"timeout waiting for proxy\" while a 1.4.x proxy runs. " +
	"Gas City must be 1.5.2 or later."

// secureRootWayBack is the way back to an older bd, printed by the command.
const secureRootWayBack = "To go back to an older bd: stop the server with this bd (bd dolt stop), " +
	"move aside the privileges file the server's config names (<server root>/.doltcfg/privileges.db by default; " +
	"it also holds any other SQL accounts and grants) and delete <server root>/root_password. " +
	"bd 1.4.1 then leaves the root passwordless as well, until this command runs again."

// doltSecureRootResult is the --json payload.
type doltSecureRootResult struct {
	Root            string `json:"root"`
	Secured         bool   `json:"secured"`
	AlreadySecured  bool   `json:"already_secured"`
	CreatedPassword bool   `json:"created_password"`
	SetOnAccount    bool   `json:"set_on_account"`
	PendingStart    bool   `json:"pending_start,omitempty"`
	StoppedServer   bool   `json:"stopped_server"`
	PasswordFile    string `json:"password_file"`
	Notice          string `json:"notice"`
	WayBack         string `json:"way_back"`
}

var doltSecureRootCmd = &cobra.Command{
	Use:           "secure-root",
	SilenceUsage:  true,
	SilenceErrors: true,
	Short:         "Give an existing proxied-server workspace's Dolt root account a password",
	Long: `Give the Dolt root account of an existing proxied-server workspace a password.

bd sets a root password on the Dolt server of a proxied-server workspace it
creates. A workspace an older bd created keeps its passwordless root account,
so older bd keeps working on it: any local user who can reach the server's
loopback port can connect to it as root. This command opts such a workspace
in. It stops the workspace's server if it is running, creates a random
password in root_password in the server root (mode 0600), and sets it on the
root account in the server's privileges file, with the server stopped. The
next bd command starts the server again. Running it again changes nothing.

Run it only once every bd that uses the workspace, and Gas City if it runs
it, is 1.4.1 or later (Gas City 1.5.2 or later): older bd cannot open the
workspace after that. The way back is printed when it finishes.

It applies to proxied-server workspaces whose server bd runs, with a server
root of their own. It refuses embedded, server and shared-server mode, a
proxied workspace with an external Dolt server, and a proxied workspace whose
root is the shared server's data directory.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		beadsDir := selectedDoltBeadsDir()
		if beadsDir == "" {
			return HandleErrorWithHint(activeWorkspaceNotFoundError(), diagHint())
		}
		if _, err := loadDoltBackendConfig(beadsDir); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if !usesProxiedServer() {
			if !usesSQLServer() {
				return HandleErrorRespectJSON("'bd dolt secure-root' applies to proxied-server workspaces only; this workspace uses embedded mode, which has no Dolt server")
			}
			return HandleErrorRespectJSON("'bd dolt secure-root' applies to proxied-server workspaces only; server and shared-server mode do not use a root password in this release")
		}
		info, err := configfile.LoadProxiedServerClientInfo(beadsDir)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if info != nil && info.External != nil {
			return HandleErrorRespectJSON("'bd dolt secure-root' applies only to a Dolt server bd runs; this proxied-server workspace uses an external Dolt server, whose accounts its operator manages")
		}
		rootDir, err := resolveProxiedServerRootPath(beadsDir)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if shared, serr := doltserver.SharedDoltPath(); (serr == nil && rootDir == shared) || !server.SecuresRootPassword(rootDir) {
			return HandleErrorRespectJSON("'bd dolt secure-root' does not apply to a proxied-server workspace whose root is the shared server's data directory (%s): shared-server mode serves the same data without a password in this release", rootDir)
		}
		configPath, isCustom, err := resolveProxiedServerConfigPath(beadsDir)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if !isCustom {
			if _, statErr := os.Stat(configPath); statErr != nil {
				configPath = ""
			}
		}

		gates, err := acquireExclusiveWorkspaceGates(getRootContext(), beadsDir, "bd dolt secure-root")
		if err != nil {
			return HandleErrorRespectJSON("cannot secure the root account while other bd activity holds this workspace: %v; wait for running bd commands to finish, then retry", err)
		}
		defer func() { _ = gates.Release() }()

		// A root that already has bd's password needs nothing, not even a
		// stop of its running server.
		if server.RootAlreadySecured(rootDir, configPath) {
			out := doltSecureRootResult{
				Root:           rootDir,
				Secured:        true,
				AlreadySecured: true,
				PasswordFile:   server.RootPasswordPath(rootDir),
				Notice:         secureRootOlderBdNotice,
				WayBack:        secureRootWayBack,
			}
			if jsonOutput {
				return outputJSON(out)
			}
			renderDoltSecureRoot(out)
			return nil
		}

		stopped := false
		if running, _ := proxy.IsRunning(rootDir); running {
			if err := proxy.Shutdown(rootDir); err != nil {
				return HandleErrorRespectJSON("could not stop the workspace's Dolt server: %v; stop it with 'bd dolt stop' (or 'bd dolt stop --force'), then run this again", err)
			}
			stopped = true
		}
		proxyLock, err := util.TryLock(filepath.Join(rootDir, proxy.LockFileName))
		if err != nil {
			return HandleErrorRespectJSON("the workspace's proxy is still running (%v); stop it with 'bd dolt stop', then run this again", err)
		}
		defer proxyLock.Unlock()
		childLock, err := util.TryLock(filepath.Join(rootDir, server.LockFileName))
		if err != nil {
			return HandleErrorRespectJSON("the workspace's Dolt server is still running (%v); stop it with 'bd dolt stop', then run this again", err)
		}
		defer childLock.Unlock()

		ctx, cancel := context.WithTimeout(getRootContext(), 2*time.Minute)
		defer cancel()
		res, err := server.SecureRoot(ctx, rootDir, configPath)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if !res.AlreadySecured {
			commandDidWrite.Store(true)
		}
		out := doltSecureRootResult{
			Root:            rootDir,
			Secured:         true,
			AlreadySecured:  res.AlreadySecured,
			CreatedPassword: res.CreatedPassword,
			SetOnAccount:    res.SetOnAccount,
			PendingStart:    res.PendingStart,
			StoppedServer:   stopped,
			PasswordFile:    server.RootPasswordPath(rootDir),
			Notice:          secureRootOlderBdNotice,
			WayBack:         secureRootWayBack,
		}
		if jsonOutput {
			return outputJSON(out)
		}
		renderDoltSecureRoot(out)
		return nil
	},
}

func renderDoltSecureRoot(r doltSecureRootResult) {
	switch {
	case r.AlreadySecured:
		fmt.Printf("%s\n", ui.RenderPass("✓ The Dolt root account of this workspace already has bd's root password; nothing changed"))
	case r.PendingStart:
		fmt.Printf("%s\n", ui.RenderPass("✓ Created the root password; the next server start gives the root account this password"))
	default:
		fmt.Printf("%s\n", ui.RenderPass("✓ Set a root password on this workspace's Dolt root account"))
	}
	fmt.Printf("  Server root:   %s\n", r.Root)
	fmt.Printf("  Password file: %s\n", r.PasswordFile)
	if r.StoppedServer {
		fmt.Println("  Stopped the running server; the next bd command starts it again.")
	}
	fmt.Println()
	fmt.Println(ui.RenderWarn(r.Notice))
	fmt.Println(r.WayBack)
}

func init() {
	doltCmd.AddCommand(doltSecureRootCmd)
}
