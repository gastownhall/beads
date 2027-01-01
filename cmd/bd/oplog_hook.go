package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/oplog"
	"github.com/steveyegge/beads/internal/storage/sqltap"
)

// commandOp is this invocation's in-flight op-log entry: begun when the
// command sends its first mutating SQL statement with oplog.dir configured,
// and finished by endCommandOplog on every exit path where bd saw the command
// finish (main after ExecuteC, CheckReadonly's os.Exit). The second-signal
// force exit writes no outcome: the command's fate is not known there, and an
// intent with no outcome says so. Nil when the op log is off or the command
// never wrote. Atomic because more than one goroutine may end it.
var commandOp atomic.Pointer[oplog.Op]

// oplogCmd and oplogArgs are stashed at the very top of the root
// PersistentPreRunE, before any of its early returns, so a write made while
// the hook is still opening the store is attributed to the command.
var (
	oplogCmd  *cobra.Command
	oplogArgs []string
)

// oplogExcluded names commands whose writes are not one operation: serve is a
// long-lived process whose single "intent" would span every request it
// handles.
var oplogExcluded = map[string]bool{"serve": true}

// stashCommandOplog records the command, clears any op left from a previous
// command in this process, and arms the SQL tap so the intent is written just
// before the command's first write leaves. Neither the CLI's write gate nor
// the store has one write chokepoint (previews pass the gate, some writes skip
// it, and transactions open at dozens of sites); every SQL statement the
// client sends does pass through a tapped database/sql driver.
//
// Only SQL that this process sends is logged. A workspace on the http backend
// sends none (its writes are requests to a bd serve, which is excluded
// below). What bd hands to the dolt or git binary (push, fetch, clone, gc,
// remote) and what it does to the store's files directly (bd admin reset,
// some bd doctor --fix repairs) is not SQL either.
//
// The tap is armed with a condition, asked at the command's first statement,
// so that with oplog.dir unset no statement is classified.
func stashCommandOplog(cmd *cobra.Command, args []string) {
	commandOp.Store(nil)
	oplogCmd = cmd
	oplogArgs = args
	if cmd == nil || oplogExcluded[cmd.Name()] {
		sqltap.Disarm()
		return
	}
	sqltap.ArmWhen(func() bool { return config.GetString("oplog.dir") != "" }, beginCommandOplog)
}

// oplogDir returns the directory the log is written to, or "" when the op log
// is off. A leading ~/ is the home directory. Any other relative path is
// refused: it would follow the current directory, so one machine's record
// would be split and would land inside the repository.
func oplogDir() (string, error) {
	dir := config.GetString("oplog.dir")
	if dir == "" {
		return "", nil
	}
	if rest, ok := strings.CutPrefix(dir, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("oplog.dir: %w", err)
		}
		dir = filepath.Join(home, rest)
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("oplog.dir is not an absolute path (or ~/...): nothing is logged")
	}
	return dir, nil
}

// beginCommandOplog writes the intent record. It runs at most once per
// command, from inside the SQL tap, and must not itself send SQL. No issue
// IDs are logged: the command's arguments are not a reliable list of what it
// touched, and filtering them for ID-shaped tokens still leaked values. A
// failure to log warns and lets the write proceed: the op log is a detector,
// never a gate.
func beginCommandOplog() {
	if commandOp.Load() != nil || oplogCmd == nil {
		return
	}
	dir, err := oplogDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: op log: %v\n", err)
		return
	}
	if dir == "" {
		return
	}
	flags := map[string]string{}
	oplogCmd.Flags().Visit(func(f *pflag.Flag) { flags[f.Name] = f.Value.String() })
	op, err := oplog.Begin(oplog.Options{Dir: dir, Sync: config.GetBool("oplog.sync")}, oplog.Intent{
		// currentActor, not the raw global: the git fallback is deferred
		// until something asks, and a command that writes before asking
		// would log no actor.
		Actor: currentActor(),
		Verb:  strings.TrimPrefix(oplogCmd.CommandPath(), oplogCmd.Root().Name()+" "),
		Args:  oplogArgs,
		Flags: flags,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: op log: %v\n", err)
		return
	}
	commandOp.Store(op)
}

// endCommandOplog writes the outcome record, once. Safe to call when no
// intent was logged, and from more than one goroutine.
func endCommandOplog(rc int) {
	if err := commandOp.Load().End(rc); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: op log: %v\n", err)
	}
}
