package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"

	"github.com/spf13/cobra"
)

// What each bd command is to a BDP service (gastownhall/bdp#810): one
// table for every command path. A path with no row of its own has the
// class of the longest path above it that has one, so a new subcommand of
// a classified command needs no row, and a new top-level command does:
// TestBDPClassTableCoversCommandTree fails until it has one.

// bdpClass is what a command needs from a BDP service.
type bdpClass string

const (
	// bdpClassRouted is the eight commands sent through the router
	// (gastownhall/bdp#807).
	bdpClassRouted bdpClass = "routed"
	// bdpClassBDP already speaks BDP by name: bd bdp, bd call, bd pull.
	bdpClassBDP bdpClass = "bdp"
	// bdpClassClient touches no store.
	bdpClassClient bdpClass = "client"
	// bdpClassGeneric is built on Core and the standard library: data that
	// is not issue behavior.
	bdpClassGeneric bdpClass = "generic"
	// bdpClassOps administers a store. It waits on the operations package.
	bdpClassOps bdpClass = "ops"
	// bdpClassGap has no BDP form yet.
	bdpClassGap bdpClass = "gap"
	// bdpClassIssue is issue behavior, and bdpClassIntegration a tracker
	// sync client: both are the issue package's.
	bdpClassIssue       bdpClass = "issue"
	bdpClassIntegration bdpClass = "integration"
	// bdpClassBackend works on bd's own local database.
	bdpClassBackend bdpClass = "backend"
)

// bdpClassRow is one command path's class. Why is the sentence bd prints
// when it refuses the command in a workspace connected to a BDP service;
// empty means the class's own sentence.
type bdpClassRow struct {
	Class bdpClass
	Why   string
}

var bdpCommandClasses = map[string]bdpClassRow{}

func bdpClassify(class bdpClass, why string, paths ...string) {
	for _, p := range paths {
		if _, dup := bdpCommandClasses[p]; dup {
			panic("bdp class table: two rows for " + p)
		}
		bdpCommandClasses[p] = bdpClassRow{Class: class, Why: why}
	}
}

func init() {
	bdpClassify(bdpClassRouted, "", "show", "list", "create", "update", "delete", "history", "query", "export")
	bdpClassify(bdpClassBDP, "", "bdp", "call", "pull", "reflect", "stdlib", "asbuilt", "connect")

	bdpClassify(bdpClassGeneric, "",
		"versions", "count", "search", "stale", "duplicates", "find-duplicates", "lint", "import", "batch", "edit",
		"q", "create-form", "priority", "note", "tag", "kv", "comment", "comments", "label",
		"remember", "recall", "memories", "forget", "ping", "status", "info", "where", "context", "events")
	bdpClassify(bdpClassClient, "", "comments list")
	bdpClassify(bdpClassIssue, "", "label propagate")

	bdpClassify(bdpClassOps, "the change feed is the service's to keep, and BDP has no operation that trims it yet (gastownhall/bdp#810, gap 5)",
		"events prune")
	bdpClassify(bdpClassOps, "", "config", "purge", "prune", "gc", "compact", "flatten", "recompute-blocked", "admin")
	bdpClassify(bdpClassBackend, "", "config apply", "config drift", "config validate", "admin reset")

	bdpClassify(bdpClassGap, "no BDP primitive changes the id a resource has", "rename", "rename-prefix")
	bdpClassify(bdpClassGap, "it compares two commits of the whole store, and BDP has a revision for each resource and none for the store; bd history ID and bd events tail are the reads a BDP service has", "diff")
	bdpClassify(bdpClassGap, "it reads an issue back from before the local database compacted it, and compaction is the backend's own", "restore")

	bdpClassify(bdpClassIssue, "",
		"assign", "blocked", "children", "close", "defer", "dep", "duplicate", "epic", "gate", "graph", "heartbeat",
		"link", "merge-slot", "mol", "promote", "provenance", "ready", "reclaim", "reopen", "set-state", "state",
		"statuses", "supersede", "swarm", "todo", "types", "unclaim", "undefer", "cook", "ship", "migrate-issues",
		"migrate-personal", "orphans", "human dismiss", "human list", "human respond", "human stats")
	bdpClassify(bdpClassIntegration, "", "ado", "github", "gitlab", "jira", "linear", "notion")
	bdpClassify(bdpClassBackend, "",
		"backup", "bootstrap", "branch", "conflicts", "db-proxy-child", "doctor", "dolt", "federation", "init",
		"migrate", "repo", "serve", "sql", "sync", "vc")
	bdpClassify(bdpClassClient, "",
		"", "audit", "codex-hook", "completion", "cursor-hook", "formula", "help", "hooks", "human", "init-safety",
		"mail", "metrics", "onboard", "preflight", "prime", "quickstart", "rules", "schema", "send-metrics", "setup",
		"upgrade", "version", "worktree")
}

// bdpClassOf is the class of a command path (as commandRegistryPath gives
// it: no leading "bd"). ok is false for a path no row covers.
func bdpClassOf(path string) (row bdpClassRow, ok bool) {
	for {
		if row, ok = bdpCommandClasses[path]; ok {
			return row, true
		}
		i := strings.LastIndex(path, " ")
		if i < 0 {
			return bdpClassRow{}, false
		}
		path = path[:i]
	}
}

// bdpAnswersForItself is the store commands that already answer for
// themselves in a workspace whose backend is a service, each measured on
// 2026-12-10: they print a note or work on local files, and exit 0. The
// gate leaves them as they are.
var bdpAnswersForItself = map[string]bool{
	"config show": true, "config validate": true, "config apply": true, "config drift": true,
	"recompute-blocked": true, "dolt status": true, "backup status": true,
	"doctor": true, "init": true, "bootstrap": true, "serve": true, "migrate": true, "db-proxy-child": true,
}

func bdpAnswers(path string) bool {
	for {
		if bdpAnswersForItself[path] {
			return true
		}
		i := strings.LastIndex(path, " ")
		if i < 0 {
			return false
		}
		path = path[:i]
	}
}

// bdpClassGate refuses, before any store is opened, a command that
// administers bd's own store, works on a local database, or has no BDP
// form, when the workspace is connected to a native BDP service. Without
// it each fails somewhere inside, with whatever the first store call it
// makes happens to say. Every other command, and every other workspace,
// passes.
func bdpClassGate(cmd *cobra.Command) error {
	path := commandRegistryPath(cmd)
	row, ok := bdpClassOf(path)
	if !ok || bdpAnswers(path) {
		return nil
	}
	if row.Class == bdpClassRouted || row.Class == bdpClassGeneric {
		return bdpFlagGate(cmd, path)
	}
	why := row.Why
	switch row.Class {
	case bdpClassOps:
		if why == "" {
			why = "it administers bd's own store, and a BDP service has no operation for that yet: the operations package is specified and not built"
		}
	case bdpClassGap:
	case bdpClassBackend:
		if why == "" {
			why = "it works on a local database, and this workspace has none: its issues are the service's"
		}
	default:
		return nil
	}
	target, native := bdpNativeTarget()
	if !native {
		return nil
	}
	fmt.Fprintf(os.Stderr, "Error: bd %s does not run in a workspace connected to the BDP service at %s:\n  %s\n", path, target.String(), why)
	return &exitError{Code: bdpExitNotSupported}
}

// bdpLocalBackendFlags is the global flags that are about a local
// database. A workspace connected to a BDP service has none.
var bdpLocalBackendFlags = []string{"db", "database", "global", "dolt-auto-commit", "sandbox", "ignore-schema-skew"}

// bdpWritingCommands is the commands this design carries that write, by
// path: the ones --actor would name an author for.
var bdpWritingCommands = map[string]bool{
	"create": true, "update": true, "delete": true, "import": true, "batch": true, "edit": true, "q": true,
	"create-form": true, "priority": true, "note": true, "tag": true, "kv set": true, "kv clear": true,
	"comment": true, "comments add": true, "label add": true, "label remove": true, "label rename": true,
	"remember": true, "forget": true,
}

// bdpNativeHere is bdpNativeTarget for a command line that gave --db,
// which moves the workspace bd resolves away from the one the command was
// run in: the directory the command was run in is looked at too.
func bdpNativeHere(dbGiven bool) (target httpclient.Target, ok bool) {
	if target, ok = bdpNativeTarget(); ok || !dbGiven {
		return target, ok
	}
	cwd, err := os.Getwd()
	if err != nil {
		return target, false
	}
	target, err = httpclient.LoadTarget(filepath.Join(cwd, ".beads"))
	if err != nil || target.Protocol != string(wire.ProtocolBDP) || !target.V0NotOffered {
		return target, false
	}
	return target, true
}

// bdpFlagGate refuses, on a command this design sends to a BDP service,
// the global flags that cannot mean there what they mean natively: a flag
// about a local database, and --actor on a command that writes. Only a
// flag given on the command line counts; a default or an environment
// variable does not.
func bdpFlagGate(cmd *cobra.Command, path string) error {
	given := func(name string) bool {
		f := cmd.Flag(name)
		return f != nil && f.Changed
	}
	refuse := func(target httpclient.Target, flag, why string) error {
		fmt.Fprintf(os.Stderr, "Error: bd %s does not take --%s in a workspace connected to the BDP service at %s:\n  %s\n", path, flag, target.String(), why)
		return &exitError{Code: bdpExitNotSupported}
	}
	for _, name := range bdpLocalBackendFlags {
		if !given(name) {
			continue
		}
		if target, native := bdpNativeHere(name == "db"); native {
			return refuse(target, name, "it is about a local database, and this workspace has none: its issues are the service's")
		}
		return nil
	}
	if given("actor") && bdpWritingCommands[path] {
		if target, native := bdpNativeTarget(); native {
			return refuse(target, "actor", "the service decides who the caller is, and BDP has no way for a caller to name another actor yet (gastownhall/bdp#810, gap 6). Leave --actor out")
		}
	}
	return nil
}
