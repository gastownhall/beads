package scripts_test

// Policy: a spawn in a package that can run behind a console-less process must
// suppress the console window Windows would otherwise allocate for it.
//
// Background. On Windows a console-subsystem child started by a process that
// has NO console of its own does not inherit one: the system allocates a brand
// new console for it. When Windows Terminal is registered as the default
// terminal application (defterm -- HKCU\Console\%%Startup carries its
// DelegationConsole/DelegationTerminal CLSIDs, {2EACA947-...} and
// {E12CFF52-...}), that console is handed to Windows Terminal, which opens a
// real window that takes focus. For a short-lived child it is worse than
// cosmetic: the child can exit before Windows Terminal finishes attaching, so
// the handoff pipe is already closed and the launch reports
//
//	[error 2147942632 (0x800700E8) when launching `"...\dolt.exe" init']
//
// where 0x800700E8 is HRESULT_FROM_WIN32(ERROR_NO_DATA), "The pipe is being
// closed." (gastownhall/beads#6076, fixed by gastownhall/beads#6077.)
//
// bd reaches that state on its ordinary paths, which is why this is a policy
// and not a one-off fix. bd itself often has no console (an MCP server, an
// agent harness with redirected stdio), and every console child it then
// starts would pop a window; so would anything below a child that was given no
// console. That is why the long-lived children -- bd db-proxy-child and the
// dolt sql-servers -- get CREATE_NO_WINDOW rather than DETACHED_PROCESS: a
// hidden console is inherited by their own children (dolt runs `uname` on
// every start), while no console makes each of them open one. A spawn site is
// therefore not wrong because of WHICH tool it runs -- dolt, git, powershell,
// netstat, or a path held in a variable -- but because of WHERE it runs, so
// unlike the host-tool policy beside this file the scan is deliberately
// name-agnostic: no tool name earns an exemption.
//
// Scope: the non-test .go files of the packages whose short, local,
// captured-output spawns can run from a context with no console --
// internal/doltserver, internal/doltversion, internal/storage/dbproxy (the
// server tree under bd db-proxy-child), internal/storage/doltutil (dolt
// remote -v/add/remove), internal/metrics (the bd send-metrics upload a
// command can start as it exits), and internal/git, internal/beads and
// internal/config (the git rev-parse repository discovery every bd command
// runs at startup to find its .beads directory, repository root, worktree
// layout and config; in-process discovery exists only on Linux, so on Windows
// every command asks git) -- plus two files of cmd/bd: main.go (the git
// config identity lookups) and prime.go (the git probes of bd prime, the
// SessionStart hook command; its git remote probe also decides auto-backup
// for other commands). The long-running or networked data-path spawns (dolt gc
// in cmd/bd/compact.go, push/pull/fetch/fsck in internal/storage/dolt, dolt
// clone, internal/remotecache) are deliberately NOT in scope: hiding their
// console unconditionally would leave an ssh host-key or passphrase prompt
// blocking invisibly and stop a terminal's Ctrl+C reaching dolt gc, so they
// wait for console-aware hiding. Files that cannot build for Windows are out of
// scope, decided by go/build rather than by reading tags here: there is no
// console window to suppress on those platforms, and demanding the Windows
// helper in them would be noise (`//go:build !windows` in doltserver_unix.go,
// the `_darwin.go` sweep and listener files, `//go:build unix` in the dbproxy
// proxy). The rest of cmd/bd (editors, git hooks, the interactive git
// helpers) is not scanned yet; the day a new package or file starts spawning
// from a console-less context, add its prefix to consoleSpawnPackages -- that
// list is the policy's whole statement of scope. The shell-script and Bazel
// layers are not in scope either: this is about Go process creation.
//
// That first rule cannot see which flags a long-lived child gets: it accepts a
// command given any SysProcAttr but nil. A second, separate rule
// (TestWindowsCreationFlagsHideConsole, below) therefore checks the flags
// themselves over every Windows-buildable non-test file in //:repo_go_srcs:
// no DETACHED_PROCESS anywhere, every SysProcAttr composite literal names
// CREATE_NO_WINDOW in its CreationFlags, and every plain `.CreationFlags =`
// assignment names it too (`|=` only adds flags, so it is accepted).
//
// A spawn is accepted when:
//   - it is lexically wrapped in execwin.Hide(...), the shared helper
//     (internal/execwin) that ORs in CREATE_NO_WINDOW on Windows and is a
//     strict no-op elsewhere; or
//   - the command it builds is stored in a variable that is then given a
//     SysProcAttr other than nil (`cmd := exec.Command(...)`, then
//     `cmd.SysProcAttr = procAttrDetached()`), which is how the long-lived
//     children state their flags explicitly (CREATE_NO_WINDOW with
//     CREATE_NEW_PROCESS_GROUP for the proxy child, the managed sql-server and
//     the shared server; each has a Windows test pinning that it is not
//     DETACHED_PROCESS). The pin follows the assignment, not the variable or
//     the function around it: it covers only a command stored earlier in the
//     same function body with no other assignment to the variable in between
//     (one in the opposite arm of an if/else does not count), so a configured
//     server spawn excuses no other spawn beside it, nor another command kept
//     in the same variable before or after it; or
//   - it is in consoleSpawnAllowlist below, each entry naming the reason the
//     two rules above cannot see.
//
// Known limitation, recorded rather than papered over: detection is lexical.
// `cmd := exec.Command(...)` followed later by `execwin.Hide(cmd)` in the same
// function is reported, even though it is safe, because the wrapper is not
// around the call. Prefer the inline form the repository already uses
// (`execwin.Hide(exec.Command("git", "config", "user.name")).Output()`); a hit
// in the splintered form needs an allowlist entry. A file gated on a custom
// build tag other than GOOS/GOARCH is likewise out of scope, since the go/build
// context below does not declare those tags. The pin is lexical too: it does
// not check that the SysProcAttr is assigned before the command starts, and it
// models only if/else arms, so a command built in switch cases, stored in a
// closure, or reassigned around a loop and then configured is reported rather
// than pinned (the rule errs toward reporting). The first rule also trusts the
// value a launch site assigns: it rejects only a literal nil, so a Windows
// helper that returned nil, or flags built where the flag rule does not look,
// would pass it. The flag rule checks the helpers' literals, and
// creationFlagRoots keeps each root file naming CREATE_NO_WINDOW, but neither
// ties a launch site to the helper it calls; the roots' Windows tests
// (TestProcAttrDetachedSuppressesConsole, TestProcAttrDetachedHidesConsole,
// TestManagedServerSysProcAttrHidesConsole) check the helpers' return values
// when they run on Windows.
//
// Mutation check: TestConsoleSpawnPolicyScan's fixtures include a bare
// exec.Command("dolt", "version") with neither wrapper nor SysProcAttr and
// assert the scan reports it; others pin that execwin.Hide(...) and an explicit
// SysProcAttr assignment are both accepted, that a dynamic (non-literal) tool
// name does NOT earn an exemption, that a SysProcAttr assignment in a DIFFERENT
// function does not excuse a hit, that a spawn inside a func literal is not
// excused by the function around it, that a nil SysProcAttr pins nothing, that
// a configured command excuses neither an unwrapped probe, nor a second
// command, nor a same-named variable in another block beside it, that a
// command built in several branches and configured after them is pinned, that
// a command kept in the same variable before or after the configured one, or
// built in the opposite if/else arm, or stored inside a closure, is not, and
// that the allowlist matches by enclosing function plus exact source line.
// TestConsoleSpawnScope pins that a
// `//go:build !windows` file and a `_darwin.go` file are out of scope while
// their Windows-building siblings are in it.
//
// Counts keep the repository-wide scan honest as well as assertions, so it
// cannot be disarmed silently: each in-scope package must contribute
// Windows-buildable files AND
// at least one recognised spawn, and every allowlist entry must still match a
// live hit.

import (
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// consoleSpawnPackages are the path prefixes whose spawns run behind a
// process that may have no console of its own: a package directory (with its
// trailing slash), or a single file where the rest of its package is not yet
// in scope. This list IS the policy's scope: see the package comment.
var consoleSpawnPackages = []string{
	"cmd/bd/main.go",
	"cmd/bd/prime.go",
	"internal/beads/",
	"internal/config/",
	"internal/doltserver/",
	"internal/doltversion/",
	"internal/git/",
	"internal/metrics/",
	"internal/storage/dbproxy/",
	"internal/storage/doltutil/",
}

// windowsBuildContext decides which files could be built for Windows. A file
// this does not match has no console window to suppress.
var windowsBuildContext = build.Context{GOOS: "windows", GOARCH: "amd64"}

// consoleSpawnHit is one exec spawn this scan found.
type consoleSpawnHit struct {
	line     int
	tool     string // the tool-name argument when it is a string literal, else "<dynamic>"
	call     string // "exec.Command" or "exec.CommandContext"
	hidden   bool   // lexically wrapped in execwin.Hide(...)
	pinned   bool   // still in its variable when that variable is given a non-nil SysProcAttr
	funcName string // enclosing top-level func's name, or "" (func literal/none)
	snippet  string // trimmed source text of the hit's line, for allowlist matching
}

// consoleSpawnAllowlistEntry is one justified exception: the enclosing
// function name (empty for a call at package scope or inside a func literal
// this policy cannot name) and the exact trimmed source line, rather than a
// line number, so an entry survives the file shifting lines around it.
type consoleSpawnAllowlistEntry struct {
	fn      string
	snippet string
	why     string
}

// consoleSpawnAllowlist is file (repo-relative, slash-separated) -> the entries
// justifying an unsuppressed spawn there. Every other spawn in scope routes
// through execwin.Hide or sets SysProcAttr; an entry here is a claim that one
// does neither and is nonetheless right as it is.
var consoleSpawnAllowlist = map[string][]consoleSpawnAllowlistEntry{
	"internal/beads/context.go": {
		{
			fn:      "gitCmdWithEnv",
			snippet: `cmd := exec.CommandContext(ctx, "git", gitArgs...)`,
			why: "RepoContext.GitCmd's builder runs whatever git subcommand its caller names, and bd dolt " +
				"remote add/remove commit .beads/config.yaml through it (commitBeadsConfig): a commit can " +
				"need the console for a signing passphrase, which a hidden console would leave blocking " +
				"unseen. Role, the read bd context makes through it, hides the command it gets back " +
				"instead: execwin.Hide(rc.gitCmdWithEnv(...)).",
		},
		{
			fn:      "GitCmdCWD",
			snippet: `cmd := exec.CommandContext(ctx, "git", args...)`,
			why: "the working-repository builder runs whatever git subcommand its caller names, and bd " +
				"init --team switches branches through it (createSyncBranch's git checkout), which runs " +
				"the repository's post-checkout hook and checkout filters, either of which can prompt on " +
				"the console. Its other callers read: bd init --team, bd gate discover, and bd version's " +
				"branch fallback, which a release build never reaches (it stamps main.Branch).",
		},
	},
}

// consoleSpawnInScope reports whether rel (repo-relative, slash-separated) is
// a non-test Go file in one of consoleSpawnPackages. Whether it can build for
// Windows is a second, separate question answered by windowsBuildContext.
func consoleSpawnInScope(rel string) bool {
	if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
		return false
	}
	for _, prefix := range consoleSpawnPackages {
		if strings.HasPrefix(rel, prefix) {
			return true
		}
	}
	return false
}

// funcBody is one function or func-literal body, for naming the function a
// spawn sits in (the allowlist's key).
type funcBody struct {
	start, end token.Pos
	name       string
}

// collectFuncBodies returns every function and func-literal body in file.
// smallestEnclosingBody picks the innermost one, so a spawn inside a closure
// is attributed to the closure (unnamed), not the outer function.
func collectFuncBodies(file *ast.File) []funcBody {
	var bodies []funcBody
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.FuncDecl:
			if node.Body != nil {
				bodies = append(bodies, funcBody{node.Body.Pos(), node.Body.End(), node.Name.Name})
			}
		case *ast.FuncLit:
			if node.Body != nil {
				bodies = append(bodies, funcBody{node.Body.Pos(), node.Body.End(), ""})
			}
		}
		return true
	})
	return bodies
}

// smallestEnclosingBody returns the tightest body containing pos.
func smallestEnclosingBody(bodies []funcBody, pos token.Pos) (funcBody, bool) {
	best := funcBody{}
	found := false
	for _, b := range bodies {
		if pos < b.start || pos >= b.end {
			continue
		}
		if !found || (b.end-b.start) < (best.end-best.start) {
			best, found = b, true
		}
	}
	return best, found
}

// findConsoleSpawns reports every exec.Command / exec.CommandContext call in
// file, marking for each whether it is wrapped in execwin.Hide(...) and
// whether it is pinned: its command is still in the variable it was stored in
// when that variable is given a SysProcAttr other than nil.
//
// The pin follows the assignment (pinReaches), so an explicit SysProcAttr on
// one command excuses no other spawn in the same function, nor another
// command kept in the same variable. The variable is the parser's syntactic
// object for the identifier (deprecated for general use because it cannot
// resolve every name without type information); it is exact for the local
// command variables this keys on, and a command kept where it does not
// resolve (a struct field, a variable declared in another file) is simply not
// pinned, so the rule errs toward reporting.
//
// It reuses literalArg and snippetAt from host_tool_exec_policy_test.go; both
// files belong to the same //scripts:go_sources_test target.
func findConsoleSpawns(fset *token.FileSet, file *ast.File, lines []string) []consoleSpawnHit {
	bodies := collectFuncBodies(file)

	// The exec calls execwin.Hide wraps; every assignment to each variable,
	// with the exec call it stores, if any; the statements that give a
	// variable a SysProcAttr other than nil; and each node's parent, which
	// tells the arms of an if/else apart.
	hiddenCalls := map[token.Pos]bool{}
	defs := map[*ast.Object][]varDef{}
	pins := map[*ast.Object][]ast.Node{}
	parents := map[ast.Node]ast.Node{}
	var stack []ast.Node
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		if len(stack) > 0 {
			parents[n] = stack[len(stack)-1]
		}
		stack = append(stack, n)
		switch node := n.(type) {
		case *ast.CallExpr:
			if arg, ok := execwinHideArg(node); ok {
				hiddenCalls[arg.Pos()] = true
			}
		case *ast.AssignStmt:
			recordVarDefs(node, node.Lhs, node.Rhs, defs)
			recordSysProcAttrPins(node, pins)
		case *ast.ValueSpec:
			names := make([]ast.Expr, len(node.Names))
			for i, name := range node.Names {
				names[i] = name
			}
			recordVarDefs(node, names, node.Values, defs)
		case *ast.RangeStmt:
			recordVarDefs(node, []ast.Expr{node.Key, node.Value}, nil, defs)
		}
		return true
	})
	pinnedCalls := pinnedExecCalls(defs, pins, parents, bodies)

	var hits []consoleSpawnHit
	ast.Inspect(file, func(n ast.Node) bool {
		call, name, toolArg, ok := execSpawnCall(n)
		if !ok {
			return true
		}
		tool := "<dynamic>"
		if len(call.Args) > toolArg {
			if lit, ok := literalArg(call.Args[toolArg]); ok {
				tool = lit
			}
		}
		body, _ := smallestEnclosingBody(bodies, call.Pos())
		line := fset.Position(call.Pos()).Line
		hits = append(hits, consoleSpawnHit{
			line:     line,
			tool:     tool,
			call:     name,
			hidden:   hiddenCalls[call.Pos()],
			pinned:   pinnedCalls[call.Pos()],
			funcName: body.name,
			snippet:  snippetAt(lines, line),
		})
		return true
	})
	return hits
}

// execSpawnCall reports whether n is an exec.Command or exec.CommandContext
// call, returning the call, its name and the index of its tool argument.
func execSpawnCall(n ast.Node) (*ast.CallExpr, string, int, bool) {
	call, ok := n.(*ast.CallExpr)
	if !ok {
		return nil, "", 0, false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return nil, "", 0, false
	}
	if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "exec" {
		return nil, "", 0, false
	}
	switch sel.Sel.Name {
	case "Command":
		return call, "exec.Command", 0, true
	case "CommandContext":
		return call, "exec.CommandContext", 1, true
	}
	return nil, "", 0, false
}

// execwinHideArg returns the argument of an execwin.Hide(...) call.
func execwinHideArg(call *ast.CallExpr) (ast.Expr, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Hide" || len(call.Args) == 0 {
		return nil, false
	}
	if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "execwin" {
		return nil, false
	}
	return call.Args[0], true
}

// varDef is one assignment to a variable: the statement, var spec or range
// clause that makes it, and the exec call it stores (token.NoPos when the
// value is anything else).
type varDef struct {
	stmt ast.Node
	call token.Pos
}

// recordVarDefs notes each variable an assignment, var spec or range clause
// writes, with the exec call written when the value is one.
func recordVarDefs(stmt ast.Node, lhs, rhs []ast.Expr, defs map[*ast.Object][]varDef) {
	for i, target := range lhs {
		id, ok := target.(*ast.Ident)
		if !ok || id.Obj == nil {
			continue
		}
		def := varDef{stmt: stmt, call: token.NoPos}
		if len(rhs) == len(lhs) {
			if call, _, _, ok := execSpawnCall(rhs[i]); ok {
				def.call = call.Pos()
			}
		}
		defs[id.Obj] = append(defs[id.Obj], def)
	}
}

// recordSysProcAttrPins notes each statement that gives a variable a
// SysProcAttr other than nil: `cmd.SysProcAttr = procAttrDetached()` pins
// cmd, `cmd.SysProcAttr = nil` pins nothing.
func recordSysProcAttrPins(assign *ast.AssignStmt, pins map[*ast.Object][]ast.Node) {
	for i, lhs := range assign.Lhs {
		sel, ok := lhs.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "SysProcAttr" {
			continue
		}
		value := assign.Rhs[0]
		if len(assign.Rhs) == len(assign.Lhs) {
			value = assign.Rhs[i]
		}
		if id, ok := ast.Unparen(value).(*ast.Ident); ok && id.Name == "nil" {
			continue
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Obj != nil {
			pins[id.Obj] = append(pins[id.Obj], assign)
		}
	}
}

// pinnedExecCalls returns the exec calls whose command a non-nil SysProcAttr
// assignment configures: those stored in a variable that a later pin on the
// same variable still finds holding them (pinReaches).
func pinnedExecCalls(defs map[*ast.Object][]varDef, pins map[*ast.Object][]ast.Node,
	parents map[ast.Node]ast.Node, bodies []funcBody) map[token.Pos]bool {
	pinned := map[token.Pos]bool{}
	for obj, objPins := range pins {
		for _, def := range defs[obj] {
			if def.call == token.NoPos {
				continue
			}
			for _, pin := range objPins {
				if pinReaches(def, pin, defs[obj], parents, bodies) {
					pinned[def.call] = true
					break
				}
			}
		}
	}
	return pinned
}

// pinReaches reports whether the command def stores is still in its variable
// when pin configures that variable, judged lexically: def comes first, both
// sit in the same function body (neither in a closure of the other), they are
// not in opposite arms of an if/else, and no other assignment to the variable
// comes between them, unless it sits in the arm opposite one of them, which a
// run that executes both never takes. What this cannot prove (a loop that
// wraps around, a switch, a goto) leaves the command unpinned, so it is
// reported.
func pinReaches(def varDef, pin ast.Node, objDefs []varDef, parents map[ast.Node]ast.Node, bodies []funcBody) bool {
	if def.stmt.Pos() >= pin.Pos() || exclusiveArms(parents, def.stmt, pin) {
		return false
	}
	defBody, _ := smallestEnclosingBody(bodies, def.stmt.Pos())
	pinBody, _ := smallestEnclosingBody(bodies, pin.Pos())
	if defBody != pinBody {
		return false
	}
	for _, other := range objDefs {
		at := other.stmt.Pos()
		if other.stmt == def.stmt || at <= def.stmt.Pos() || at >= pin.Pos() {
			continue
		}
		if !exclusiveArms(parents, other.stmt, def.stmt) && !exclusiveArms(parents, other.stmt, pin) {
			return false // the variable is reassigned before the pin
		}
	}
	return true
}

// exclusiveArms reports whether a and b sit in opposite arms of one if/else
// (an else-if chain nests, so any two of its arms count), so that no single
// run executes both.
func exclusiveArms(parents map[ast.Node]ast.Node, a, b ast.Node) bool {
	towardA := map[ast.Node]ast.Node{} // each ancestor of a -> its child on the way to a
	for child, n := a, parents[a]; n != nil; child, n = n, parents[n] {
		towardA[n] = child
	}
	for child, n := b, parents[b]; n != nil; child, n = n, parents[n] {
		armA, ok := towardA[n]
		if !ok {
			continue
		}
		// n is the lowest node above both a and b.
		ifStmt, isIf := n.(*ast.IfStmt)
		return isIf && armA != child && isIfArm(ifStmt, armA) && isIfArm(ifStmt, child)
	}
	return false
}

// isIfArm reports whether n is the then or the else branch of s.
func isIfArm(s *ast.IfStmt, n ast.Node) bool {
	return n == s.Body || n == s.Else
}

// matchConsoleAllowlist finds the allowlist entry (if any) matching hit by
// enclosing function name and exact source-line snippet, returning its index
// for usage tracking.
func matchConsoleAllowlist(entries []consoleSpawnAllowlistEntry, hit consoleSpawnHit) (int, bool) {
	for i, e := range entries {
		if e.fn == hit.funcName && e.snippet == hit.snippet {
			return i, true
		}
	}
	return 0, false
}

// TestNoUnsuppressedConsoleSpawns is the policy itself: every in-scope spawn
// under a package that can run console-less must suppress the console window.
func TestNoUnsuppressedConsoleSpawns(t *testing.T) {
	root := sourceRepoRoot(t)
	relFiles := repoFiles(t, root, 1000)

	scannedPerPrefix := map[string]int{}
	spawnsPerPrefix := map[string]int{}
	seen := map[string]map[int]bool{} // rel -> allowlist entry index -> matched
	for _, rel := range relFiles {
		if !consoleSpawnInScope(rel) {
			continue
		}
		dir, name := filepath.Split(rel)
		buildsForWindows, err := windowsBuildContext.MatchFile(filepath.Join(root, filepath.FromSlash(dir)), name)
		if err != nil {
			t.Fatalf("evaluate build constraints for %s: %v", rel, err)
		}
		if !buildsForWindows {
			continue // cannot build for Windows: no console window to suppress
		}
		path := filepath.Join(root, filepath.FromSlash(rel))
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, data, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		filePrefix := ""
		for _, prefix := range consoleSpawnPackages {
			if strings.HasPrefix(rel, prefix) {
				scannedPerPrefix[prefix]++
				if filePrefix == "" {
					filePrefix = prefix
				}
			}
		}

		lines := strings.Split(string(data), "\n")
		hits := findConsoleSpawns(fset, f, lines)
		spawnsPerPrefix[filePrefix] += len(hits)
		for _, hit := range hits {
			if hit.hidden || hit.pinned {
				continue
			}
			if idx, ok := matchConsoleAllowlist(consoleSpawnAllowlist[rel], hit); ok {
				if seen[rel] == nil {
					seen[rel] = map[int]bool{}
				}
				seen[rel][idx] = true
				continue
			}
			t.Errorf("%s:%d: unsuppressed %s(%q): on Windows a console-subsystem child of a console-less "+
				"parent gets a brand-new console, which Windows Terminal shows as a window that takes "+
				"focus and which can fail a short-lived child with 0x800700E8 (gastownhall/beads#6076); "+
				"wrap it in execwin.Hide(...), set its SysProcAttr explicitly, or add a justified "+
				"consoleSpawnAllowlist entry", rel, hit.line, hit.call, hit.tool)
		}
	}

	// An empty or mis-filtered walk would pass every scan above. Each package
	// in scope must actually have contributed Windows-buildable files.
	for _, prefix := range consoleSpawnPackages {
		if scannedPerPrefix[prefix] == 0 {
			t.Errorf("no in-scope file was scanned under %s: the scope list or the Windows build "+
				"filter is broken, or the package was renamed", prefix)
		}
		// Scanning files is not the same as recognising spawns: if the AST
		// detection quietly stops matching (an aliased exec import, a helper
		// that hides the call), every file still parses and the policy passes
		// while checking nothing. Every package in scope spawns today, so no
		// hit at all here is a broken scan, not a package that became safe.
		if spawnsPerPrefix[prefix] == 0 {
			t.Errorf("the scan recognised no exec spawn anywhere under %s although it has "+
				"Windows-buildable files: the scan is broken, not the package (this check exists "+
				"so the policy cannot be disarmed silently)", prefix)
		}
	}
	for rel, entries := range consoleSpawnAllowlist {
		for idx, entry := range entries {
			if !seen[rel][idx] {
				t.Errorf("consoleSpawnAllowlist entry %s (func %q, snippet %q) no longer matches an "+
					"unsuppressed spawn; remove it", rel, entry.fn, entry.snippet)
			}
		}
	}
}

// TestConsoleSpawnScope pins the scope decision itself, since a scope that
// silently matches nothing disarms every check above.
func TestConsoleSpawnScope(t *testing.T) {
	root := sourceRepoRoot(t)

	cases := []struct {
		rel  string
		want bool // builds for Windows and is therefore in scope
	}{
		// Windows-building spawn sites: the policy applies.
		{"internal/doltserver/doltserver.go", true},
		{"internal/doltserver/doltserver_windows.go", true},
		{"internal/doltserver/gc_config.go", true},
		{"internal/doltversion/probe.go", true},
		{"internal/storage/dbproxy/server/doltserver.go", true},
		{"internal/storage/dbproxy/proxy/endpoint.go", true},
		{"internal/storage/doltutil/remotes.go", true},
		{"internal/metrics/spawn.go", true},
		{"cmd/bd/main.go", true},
		{"cmd/bd/prime.go", true},
		// Startup repository discovery: on Windows it always asks git.
		{"internal/git/gitdir.go", true},
		{"internal/git/discover_other.go", true},
		{"internal/beads/beads.go", true},
		{"internal/beads/context.go", true},
		{"internal/beads/fingerprint.go", true},
		{"internal/config/config.go", true},
		{"internal/config/yaml_config.go", true},
		// Platform files with no console to suppress.
		{"internal/doltserver/doltserver_unix.go", false},
		{"internal/doltserver/sweep_darwin.go", false},
		{"internal/doltserver/procattr_linux.go", false},
		{"internal/storage/dbproxy/proxy/endpoint_unix.go", false},
		{"internal/git/discover_linux.go", false},
		{"internal/git/gitconfig_linux.go", false},
	}
	for _, tc := range cases {
		if !consoleSpawnInScope(tc.rel) {
			t.Errorf("%s: consoleSpawnInScope = false, want true", tc.rel)
			continue
		}
		dir, name := filepath.Split(tc.rel)
		got, err := windowsBuildContext.MatchFile(filepath.Join(root, filepath.FromSlash(dir)), name)
		if err != nil {
			t.Fatalf("evaluate build constraints for %s: %v", tc.rel, err)
		}
		if got != tc.want {
			t.Errorf("%s: builds for windows = %v, want %v", tc.rel, got, tc.want)
		}
	}

	// Out-of-scope shapes: test files, the cmd/bd files other than main.go and
	// prime.go (a single-file prefix must not leak to its siblings), a package
	// whose name merely starts like an in-scope one, and the deferred data-path
	// spawns (see the package comment).
	for _, rel := range []string{
		"internal/doltserver/doltserver_test.go",
		"cmd/bd/dolt.go",
		"cmd/bd/main_test.go",
		"cmd/bd/prime_test.go",
		"cmd/bd/compact.go",
		"internal/storage/dolt/store.go",
		"internal/storage/dolt/bootstrap.go",
		"internal/remotecache/cache.go",
		"internal/storage/doltfake/x.go",
		"internal/beads/context_test.go",
		"internal/configfile/configfile.go",
		"internal/gitenv/routing.go",
	} {
		if consoleSpawnInScope(rel) {
			t.Errorf("%s: consoleSpawnInScope = true, want false", rel)
		}
	}
}

// TestConsoleSpawnPolicyScan pins the scan's accept/reject decisions on
// in-memory fixtures, so a regression in the analysis is caught without
// touching the real tree.
func TestConsoleSpawnPolicyScan(t *testing.T) {
	parse := func(t *testing.T, src string) (*token.FileSet, *ast.File, []string) {
		t.Helper()
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "fixture.go", src, 0)
		if err != nil {
			t.Fatalf("parse fixture: %v", err)
		}
		return fset, f, strings.Split(src, "\n")
	}
	unsuppressed := func(hits []consoleSpawnHit) []consoleSpawnHit {
		var out []consoleSpawnHit
		for _, h := range hits {
			if !h.hidden && !h.pinned {
				out = append(out, h)
			}
		}
		return out
	}

	cases := []struct {
		name         string
		src          string
		wantUnsupprn int
		wantHidden   int
		wantPinned   int
	}{
		{
			name: "bare spawn with neither wrapper nor SysProcAttr is reported",
			src: "package p\n\nimport \"os/exec\"\n\n" +
				"func probe() {\n\tout, _ := exec.Command(\"dolt\", \"version\").Output()\n\t_ = out\n}\n",
			wantUnsupprn: 1,
		},
		{
			name: "execwin.Hide wrapper is accepted",
			src: "package p\n\nimport (\n\t\"os/exec\"\n\n\t\"github.com/steveyegge/beads/internal/execwin\"\n)\n\n" +
				"func probe() {\n\tout, _ := execwin.Hide(exec.Command(\"dolt\", \"version\")).Output()\n\t_ = out\n}\n",
			wantHidden: 1,
		},
		{
			name: "CommandContext wrapped in Hide is accepted, and the tool name is the one after ctx",
			src: "package p\n\nimport (\n\t\"context\"\n\t\"os/exec\"\n\n\t\"github.com/steveyegge/beads/internal/execwin\"\n)\n\n" +
				"func probe(ctx context.Context, path string) {\n\tcmd := execwin.Hide(exec.CommandContext(ctx, path, \"version\"))\n\t_ = cmd.Run()\n}\n",
			wantHidden: 1,
		},
		{
			name: "explicit SysProcAttr on the spawned command is accepted",
			src: "package p\n\nimport \"os/exec\"\n\n" +
				"func start() {\n\tcmd := exec.Command(\"dolt\", \"sql-server\")\n\tcmd.SysProcAttr = procAttrDetached()\n\t_ = cmd.Start()\n}\n",
			wantPinned: 1,
		},
		{
			name: "a command declared with var and then configured is accepted",
			src: "package p\n\nimport \"os/exec\"\n\n" +
				"func start() {\n\tvar cmd = exec.Command(\"dolt\", \"sql-server\")\n\tcmd.SysProcAttr = procAttrDetached()\n\t_ = cmd.Start()\n}\n",
			wantPinned: 1,
		},
		{
			name: "a command built in several branches and configured after them is accepted",
			src: "package p\n\nimport \"os/exec\"\n\n" +
				"func start(debug bool) {\n\tvar cmd *exec.Cmd\n\tif debug {\n\t\tcmd = exec.Command(\"dolt\", \"sql-server\", \"--debug\")\n" +
				"\t} else {\n\t\tcmd = exec.Command(\"dolt\", \"sql-server\")\n\t}\n\tcmd.SysProcAttr = procAttrDetached()\n\t_ = cmd.Start()\n}\n",
			wantPinned: 2,
		},
		{
			name: "a nil SysProcAttr pins nothing",
			src: "package p\n\nimport \"os/exec\"\n\n" +
				"func start() {\n\tcmd := exec.Command(\"dolt\", \"sql-server\")\n\tcmd.SysProcAttr = nil\n\t_ = cmd.Start()\n}\n",
			wantUnsupprn: 1,
		},
		{
			name: "a configured server spawn does not excuse an unwrapped probe beside it",
			src: "package p\n\nimport \"os/exec\"\n\n" +
				"func start() {\n\tout, _ := exec.Command(\"dolt\", \"version\").Output()\n\t_ = out\n" +
				"\tcmd := exec.Command(\"dolt\", \"sql-server\")\n\tcmd.SysProcAttr = procAttrDetached()\n\t_ = cmd.Start()\n}\n",
			wantUnsupprn: 1,
			wantPinned:   1,
		},
		{
			name: "of two commands only the configured one is pinned",
			src: "package p\n\nimport \"os/exec\"\n\n" +
				"func start() {\n\tserver := exec.Command(\"dolt\", \"sql-server\")\n\tsetup := exec.Command(\"dolt\", \"init\")\n" +
				"\tserver.SysProcAttr = procAttrDetached()\n\t_ = setup.Run()\n\t_ = server.Start()\n}\n",
			wantUnsupprn: 1,
			wantPinned:   1,
		},
		{
			name: "a configured variable does not excuse a same-named one in another block",
			src: "package p\n\nimport \"os/exec\"\n\n" +
				"func start(fresh bool) {\n\tif fresh {\n\t\tcmd := exec.Command(\"dolt\", \"init\")\n\t\t_ = cmd.Run()\n" +
				"\t} else {\n\t\tcmd := exec.Command(\"dolt\", \"sql-server\")\n\t\tcmd.SysProcAttr = procAttrDetached()\n\t\t_ = cmd.Start()\n\t}\n}\n",
			wantUnsupprn: 1,
			wantPinned:   1,
		},
		{
			name: "a command stored in the variable before the configured one is not pinned",
			src: "package p\n\nimport \"os/exec\"\n\n" +
				"func start() {\n\tcmd := exec.Command(\"dolt\", \"version\")\n\t_, _ = cmd.Output()\n" +
				"\tcmd = exec.Command(\"dolt\", \"sql-server\")\n\tcmd.SysProcAttr = procAttrDetached()\n\t_ = cmd.Start()\n}\n",
			wantUnsupprn: 1,
			wantPinned:   1,
		},
		{
			name: "a command stored in the variable after it was configured is not pinned",
			src: "package p\n\nimport \"os/exec\"\n\n" +
				"func start() {\n\tcmd := exec.Command(\"dolt\", \"sql-server\")\n\tcmd.SysProcAttr = procAttrDetached()\n\t_ = cmd.Start()\n" +
				"\tcmd = exec.Command(\"dolt\", \"version\")\n\t_ = cmd.Run()\n}\n",
			wantUnsupprn: 1,
			wantPinned:   1,
		},
		{
			name: "a configure in one if arm does not pin a command built in the other",
			src: "package p\n\nimport \"os/exec\"\n\n" +
				"func start(fresh bool) {\n\tvar cmd *exec.Cmd\n\tif fresh {\n\t\tcmd = exec.Command(\"dolt\", \"init\")\n\t\t_ = cmd.Run()\n" +
				"\t} else {\n\t\tcmd = exec.Command(\"dolt\", \"sql-server\")\n\t\tcmd.SysProcAttr = procAttrDetached()\n\t\t_ = cmd.Start()\n\t}\n}\n",
			wantUnsupprn: 1,
			wantPinned:   1,
		},
		{
			name: "a command stored inside a closure is not pinned by a configure outside it",
			src: "package p\n\nimport \"os/exec\"\n\n" +
				"func start() {\n\tvar cmd *exec.Cmd\n\tprobe := func() {\n\t\tcmd = exec.Command(\"dolt\", \"version\")\n\t\t_ = cmd.Run()\n\t}\n" +
				"\tprobe()\n\tcmd.SysProcAttr = procAttrDetached()\n}\n",
			wantUnsupprn: 1,
		},
		{
			name: "a non-literal tool name earns no exemption",
			src: "package p\n\nimport \"os/exec\"\n\n" +
				"func locate(bin string) {\n\tout, _ := exec.Command(bin, \"version\").Output()\n\t_ = out\n}\n",
			wantUnsupprn: 1,
		},
		{
			name: "SysProcAttr in a DIFFERENT function does not excuse the spawn",
			src: "package p\n\nimport \"os/exec\"\n\n" +
				"func configure(cmd *exec.Cmd) {\n\tcmd.SysProcAttr = procAttrHidden()\n}\n\n" +
				"func probe() {\n\tout, _ := exec.Command(\"dolt\", \"version\").Output()\n\t_ = out\n}\n",
			wantUnsupprn: 1,
			// configure holds no spawn, so no hit is pinned: the file's only
			// spawn is probe's, and it stays unsuppressed even though an
			// assignment exists one function away.
			wantPinned: 0,
		},
		{
			name: "a spawn inside a closure is not excused by the function around it",
			src: "package p\n\nimport \"os/exec\"\n\n" +
				"func outer() {\n\tcmd := exec.Command(\"dolt\", \"sql-server\")\n\tcmd.SysProcAttr = procAttrDetached()\n\tgo func() {\n\t\t_ = exec.Command(\"git\", \"config\", \"user.name\").Run()\n\t}()\n\t_ = cmd.Start()\n}\n",
			wantUnsupprn: 1,
			// outer's own spawn is pinned by the assignment to its variable;
			// the closure's spawn is stored nowhere, so it is the
			// unsuppressed one. Both counts cover every hit in the file.
			wantPinned: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset, f, lines := parse(t, tc.src)
			hits := findConsoleSpawns(fset, f, lines)
			got := map[string]int{"hidden": 0, "pinned": 0, "unsuppressed": 0}
			for _, h := range hits {
				switch {
				case h.hidden:
					got["hidden"]++
				case h.pinned:
					got["pinned"]++
				default:
					got["unsuppressed"]++
				}
			}
			// wantPinned counts hits that the scanner saw as pinned, including
			// any that are pinned but not the subject of the case; the cases
			// above are written so the counts are exact.
			if got["hidden"] != tc.wantHidden || got["pinned"] != tc.wantPinned || got["unsuppressed"] != tc.wantUnsupprn {
				t.Errorf("scan = %v (hidden=%d pinned=%d unsuppressed=%d over %d hit(s)); want hidden=%d pinned=%d unsuppressed=%d",
					got, got["hidden"], got["pinned"], got["unsuppressed"], len(hits), tc.wantHidden, tc.wantPinned, tc.wantUnsupprn)
				for _, h := range hits {
					t.Logf("  hit line %d %s(%q) hidden=%v pinned=%v func=%q", h.line, h.call, h.tool, h.hidden, h.pinned, h.funcName)
				}
			}
			if len(unsuppressed(hits)) != tc.wantUnsupprn {
				t.Errorf("unsuppressed = %d, want %d", len(unsuppressed(hits)), tc.wantUnsupprn)
			}
		})
	}
}

// TestConsoleSpawnAllowlistMatching pins that an entry matches by enclosing
// function plus exact source line, and that a stale entry (no longer matching)
// is detectable -- the repo-wide test fails on one.
func TestConsoleSpawnAllowlistMatching(t *testing.T) {
	src := "package p\n\nimport \"os/exec\"\n\n" +
		"func probe() {\n\tout, _ := exec.Command(\"dolt\", \"version\").Output()\n\t_ = out\n}\n"
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "fixture.go", src, 0)
	if err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	hits := findConsoleSpawns(fset, f, strings.Split(src, "\n"))
	if len(hits) != 1 {
		t.Fatalf("got %d hits, want 1", len(hits))
	}
	hit := hits[0]
	if hit.funcName != "probe" {
		t.Errorf("funcName = %q, want %q", hit.funcName, "probe")
	}
	if hit.tool != "dolt" {
		t.Errorf("tool = %q, want %q", hit.tool, "dolt")
	}

	entries := []consoleSpawnAllowlistEntry{
		{fn: "probe", snippet: hit.snippet, why: "fixture"},
	}
	if _, ok := matchConsoleAllowlist(entries, hit); !ok {
		t.Errorf("entry keyed by func %q and snippet %q did not match", hit.funcName, hit.snippet)
	}
	if _, ok := matchConsoleAllowlist(entries, consoleSpawnHit{funcName: "other", snippet: hit.snippet}); ok {
		t.Errorf("entry matched a hit in a different function")
	}
	if _, ok := matchConsoleAllowlist(entries, consoleSpawnHit{funcName: hit.funcName, snippet: "something else"}); ok {
		t.Errorf("entry matched a hit with a different source line")
	}
}

// creationFlagRoots are the files holding the Windows creation flags of the
// long-lived spawn roots: bd db-proxy-child, the server-mode dolt sql-server
// and the dbproxy managed dolt sql-server. Every descendant inherits the
// console these choose, so each must contribute at least one accepted
// CreationFlags site; a root that stops naming its flags (or is renamed) must
// fail here rather than drop out of the flag rule silently.
var creationFlagRoots = []string{
	"internal/doltserver/doltserver_windows.go",
	"internal/storage/dbproxy/proxy/endpoint_windows.go",
	"internal/storage/dbproxy/server/procattr_windows.go",
}

// creationFlagCandidate reports whether rel (repo-relative, slash-separated)
// is a non-test Go file, the files the flag rule reads. Whether it builds for
// Windows is decided separately by windowsBuildContext.
func creationFlagCandidate(rel string) bool {
	return strings.HasSuffix(rel, ".go") && !strings.HasSuffix(rel, "_test.go")
}

// creationFlagFinding is one site the flag rule judged.
type creationFlagFinding struct {
	line     int
	accepted bool
	what     string // why it was rejected, or what was accepted
}

// namesCreateNoWindow reports whether expr mentions CREATE_NO_WINDOW by name,
// as `windows.CREATE_NO_WINDOW`, `syscall.CREATE_NO_WINDOW` or a bare
// identifier. A numeric literal does not count: the name is what a reviewer and
// this rule can check.
func namesCreateNoWindow(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			if node.Sel.Name == "CREATE_NO_WINDOW" {
				found = true
			}
		case *ast.Ident:
			if node.Name == "CREATE_NO_WINDOW" {
				found = true
			}
		}
		return !found
	})
	return found
}

// isSysProcAttrType reports whether t names a SysProcAttr type
// (`syscall.SysProcAttr`, or a bare `SysProcAttr`).
func isSysProcAttrType(t ast.Expr) bool {
	switch typ := t.(type) {
	case *ast.SelectorExpr:
		return typ.Sel.Name == "SysProcAttr"
	case *ast.Ident:
		return typ.Name == "SysProcAttr"
	}
	return false
}

// findCreationFlagSites applies the flag rule to one file. It reports:
//   - every DETACHED_PROCESS selector, rejected: a console-less child makes
//     each console program below it allocate a visible console;
//   - every SysProcAttr composite literal, accepted only when it has a keyed
//     CreationFlags element that names CREATE_NO_WINDOW;
//   - every `.CreationFlags` assignment: `=` is accepted only when the right
//     side names CREATE_NO_WINDOW, `|=` is accepted (it only adds flags), any
//     other operator is rejected.
func findCreationFlagSites(fset *token.FileSet, file *ast.File) []creationFlagFinding {
	var out []creationFlagFinding
	add := func(pos token.Pos, accepted bool, what string) {
		out = append(out, creationFlagFinding{line: fset.Position(pos).Line, accepted: accepted, what: what})
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			if node.Sel.Name == "DETACHED_PROCESS" {
				add(node.Pos(), false, "DETACHED_PROCESS leaves the child with no console, so every console program it starts opens a visible one")
			}
		case *ast.CompositeLit:
			if node.Type == nil || !isSysProcAttrType(node.Type) {
				return true
			}
			var flags ast.Expr
			for _, elt := range node.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "CreationFlags" {
					flags = kv.Value
				}
			}
			switch {
			case flags == nil:
				add(node.Pos(), false, "SysProcAttr literal sets no CreationFlags, so the child allocates a visible console when its parent has none")
			case !namesCreateNoWindow(flags):
				add(node.Pos(), false, "SysProcAttr literal's CreationFlags do not name CREATE_NO_WINDOW")
			default:
				add(node.Pos(), true, "SysProcAttr literal names CREATE_NO_WINDOW")
			}
		case *ast.AssignStmt:
			for i, lhs := range node.Lhs {
				sel, ok := lhs.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "CreationFlags" {
					continue
				}
				switch node.Tok {
				case token.OR_ASSIGN:
					add(node.Pos(), true, "CreationFlags |= only adds flags")
				case token.ASSIGN:
					rhs := node.Rhs[0]
					if len(node.Rhs) == len(node.Lhs) {
						rhs = node.Rhs[i]
					}
					if namesCreateNoWindow(rhs) {
						add(node.Pos(), true, "CreationFlags = names CREATE_NO_WINDOW")
					} else {
						add(node.Pos(), false, "CreationFlags = does not name CREATE_NO_WINDOW")
					}
				default:
					add(node.Pos(), false, "CreationFlags "+node.Tok.String()+" can drop CREATE_NO_WINDOW")
				}
			}
		}
		return true
	})
	return out
}

// TestWindowsCreationFlagsHideConsole is the flag rule: no Windows-buildable
// non-test Go file may start a child with DETACHED_PROCESS, or with creation
// flags that do not include CREATE_NO_WINDOW (gastownhall/beads#6076).
func TestWindowsCreationFlagsHideConsole(t *testing.T) {
	root := sourceRepoRoot(t)
	relFiles := repoFiles(t, root, 1000)

	scanned := 0
	acceptedPerFile := map[string]int{}
	for _, rel := range relFiles {
		if !creationFlagCandidate(rel) {
			continue
		}
		dir, name := filepath.Split(rel)
		buildsForWindows, err := windowsBuildContext.MatchFile(filepath.Join(root, filepath.FromSlash(dir)), name)
		if err != nil {
			t.Fatalf("evaluate build constraints for %s: %v", rel, err)
		}
		if !buildsForWindows {
			continue
		}
		path := filepath.Join(root, filepath.FromSlash(rel))
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, data, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		scanned++
		for _, site := range findCreationFlagSites(fset, f) {
			if site.accepted {
				acceptedPerFile[rel]++
				continue
			}
			t.Errorf("%s:%d: %s; on Windows give the child CREATE_NO_WINDOW (with "+
				"CREATE_NEW_PROCESS_GROUP for a long-lived child) so it and its descendants share a "+
				"hidden console (gastownhall/beads#6076)", rel, site.line, site.what)
		}
	}

	// An empty or mis-filtered walk would pass the loop above.
	if scanned < 500 {
		t.Errorf("scanned only %d Windows-buildable non-test Go files; the listing or the build filter is broken", scanned)
	}
	for _, rel := range creationFlagRoots {
		if acceptedPerFile[rel] == 0 {
			t.Errorf("%s: no accepted CreationFlags site naming CREATE_NO_WINDOW; this spawn root's "+
				"flags decide the console of every descendant, so the rule must see them (renamed or "+
				"moved? update creationFlagRoots)", rel)
		}
	}
}

// TestWindowsCreationFlagsPolicyScan pins the flag rule's accept/reject
// decisions on in-memory fixtures, and that the scope filter keeps non-Windows
// files and Windows test files out.
func TestWindowsCreationFlagsPolicyScan(t *testing.T) {
	const header = "package p\n\nimport (\n\t\"syscall\"\n\n\t\"golang.org/x/sys/windows\"\n)\n\nvar _ = windows.CREATE_NO_WINDOW\n\n"
	cases := []struct {
		name         string
		body         string
		wantAccepted int
		wantRejected int
	}{
		{
			name:         "windows.DETACHED_PROCESS is rejected even next to CREATE_NO_WINDOW",
			body:         "func a() *syscall.SysProcAttr {\n\treturn &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NO_WINDOW}\n}\n",
			wantAccepted: 1, // the literal names CREATE_NO_WINDOW; the selector is the rejection
			wantRejected: 1,
		},
		{
			name:         "syscall.DETACHED_PROCESS is rejected",
			body:         "var flags = syscall.DETACHED_PROCESS\n",
			wantRejected: 1,
		},
		{
			name:         "CREATE_NEW_PROCESS_GROUP alone is rejected",
			body:         "func a() *syscall.SysProcAttr {\n\treturn &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}\n}\n",
			wantRejected: 1,
		},
		{
			name:         "a numeric CREATE_NO_WINDOW value is rejected",
			body:         "func a() *syscall.SysProcAttr {\n\treturn &syscall.SysProcAttr{CreationFlags: 0x08000000}\n}\n",
			wantRejected: 1,
		},
		{
			name:         "HideWindow without CreationFlags is rejected",
			body:         "func a() *syscall.SysProcAttr {\n\treturn &syscall.SysProcAttr{HideWindow: true}\n}\n",
			wantRejected: 1,
		},
		{
			name:         "an empty SysProcAttr literal is rejected",
			body:         "func a() *syscall.SysProcAttr {\n\treturn &syscall.SysProcAttr{}\n}\n",
			wantRejected: 1,
		},
		{
			name:         "CREATE_NO_WINDOW | CREATE_NEW_PROCESS_GROUP is accepted",
			body:         "func a() *syscall.SysProcAttr {\n\treturn &syscall.SysProcAttr{\n\t\tCreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP,\n\t}\n}\n",
			wantAccepted: 1,
		},
		{
			name:         "a CreationFlags = assignment without CREATE_NO_WINDOW is rejected",
			body:         "func a(attr *syscall.SysProcAttr) {\n\tattr.CreationFlags = syscall.CREATE_NEW_PROCESS_GROUP\n}\n",
			wantRejected: 1,
		},
		{
			name:         "a CreationFlags = assignment naming CREATE_NO_WINDOW is accepted",
			body:         "func a(attr *syscall.SysProcAttr) {\n\tattr.CreationFlags = windows.CREATE_NO_WINDOW\n}\n",
			wantAccepted: 1,
		},
		{
			name:         "a CreationFlags |= assignment is accepted",
			body:         "func a(attr *syscall.SysProcAttr) {\n\tattr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP\n}\n",
			wantAccepted: 1,
		},
		{
			name:         "a CreationFlags &^= assignment is rejected",
			body:         "func a(attr *syscall.SysProcAttr) {\n\tattr.CreationFlags &^= windows.CREATE_NO_WINDOW\n}\n",
			wantRejected: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := header + tc.body
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "fixture.go", src, 0)
			if err != nil {
				t.Fatalf("parse fixture: %v", err)
			}
			accepted, rejected := 0, 0
			sites := findCreationFlagSites(fset, f)
			for _, s := range sites {
				if s.accepted {
					accepted++
				} else {
					rejected++
				}
			}
			if accepted != tc.wantAccepted || rejected != tc.wantRejected {
				t.Errorf("accepted=%d rejected=%d, want accepted=%d rejected=%d", accepted, rejected, tc.wantAccepted, tc.wantRejected)
				for _, s := range sites {
					t.Logf("  line %d accepted=%v: %s", s.line, s.accepted, s.what)
				}
			}
		})
	}

	// Scope: the rule scans only files that build for Windows, and only
	// non-test files. A `!windows` file and a `_windows_test.go` file are out.
	dir := t.TempDir()
	files := map[string]string{
		"unix_only.go":          "//go:build !windows\n\npackage p\n",
		"spawn_windows.go":      "package p\n",
		"plain.go":              "package p\n",
		"darwin_only_darwin.go": "package p\n",
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]bool{
		"unix_only.go":          false,
		"darwin_only_darwin.go": false,
		"spawn_windows.go":      true,
		"plain.go":              true,
	} {
		got, err := windowsBuildContext.MatchFile(dir, name)
		if err != nil {
			t.Fatalf("MatchFile %s: %v", name, err)
		}
		if got != want {
			t.Errorf("%s: builds for windows = %v, want %v", name, got, want)
		}
	}
	// Test files are out before build tags are read, including Windows-only
	// ones: their flag assertions are evidence, not spawns.
	for rel, want := range map[string]bool{
		"internal/storage/dbproxy/proxy/endpoint_windows.go":      true,
		"internal/storage/dbproxy/proxy/endpoint_windows_test.go": false,
		"internal/doltserver/procattr_windows_test.go":            false,
		"internal/doltserver/README.md":                           false,
	} {
		if got := creationFlagCandidate(rel); got != want {
			t.Errorf("creationFlagCandidate(%q) = %v, want %v", rel, got, want)
		}
	}
}
