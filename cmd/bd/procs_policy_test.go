package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/initprocs"
)

// serverFiles are the files holding bd's servers that run until stopped: the
// only non-test files in this package that may hand back the CLI GOMAXPROCS
// bound, and the ones that must.
var serverFiles = []string{"db_proxy_child.go", "serve.go"}

// serverStartCalls are the method names that start serving.
var serverStartCalls = []string{"Serve", "ServeTLS", "ListenAndServe", "ListenAndServeTLS"}

// initprocsImport is the package that holds the CLI GOMAXPROCS bound.
const initprocsImport = "github.com/steveyegge/beads/internal/initprocs"

// TestServerCommandsReleaseTheCLIBound pins, from source, which code runs on
// the CLI GOMAXPROCS bound and which escapes it:
//
//   - main keeps the bound (initprocs.Bound), and never hands it back: only
//     main.go and procs_policy.go may import internal/initprocs (found by
//     import path, whatever local name it is given), and main.go may use
//     only Bound;
//   - every non-test file that names a Serve or ListenAndServe method, called
//     or not (a method value such as g.Go(srv.ListenAndServe) serves too),
//     calls releaseServerProcs, so a new server cannot silently run on the
//     bound forever;
//   - nothing else calls releaseServerProcs, so a short command cannot leave
//     the bound by accident;
//   - no file calls runtime.GOMAXPROCS with a non-zero argument or
//     runtime.SetDefaultGOMAXPROCS (found through the runtime import's local
//     name), which would change the bound behind the policy's back;
//   - both of serverFiles are found serving, so the scan cannot pass by
//     matching nothing.
//
// What it does not cover: the check is per file and reads only this package
// (cmd/bd). A file that serves and releases is accepted even if the release
// is in a different function from the server, and a server started from
// another package (a helper in internal/ that calls Serve) is not seen.
// Release detection counts only direct calls of releaseServerProcs, so a
// release made through a function value is not seen (a server that does that
// fails the check; a short command that does it escapes it).
// TestServeGetsTheRuntimeDefault and TestDBProxyChildGetsTheRuntimeDefault
// cover the two servers' real run paths.
func TestServerCommandsReleaseTheCLIBound(t *testing.T) {
	dir := packageDir(t)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	fset := token.NewFileSet()
	var serving, releasing []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		local := importNames(t, name, file)
		ipName, importsIP := local[initprocsImport]
		if importsIP && name != "main.go" && name != "procs_policy.go" {
			t.Errorf("%s imports internal/initprocs; only main.go (Bound) and procs_policy.go "+
				"(releaseServerProcs) may. A server calls releaseServerProcs, so this test can see it", name)
		}
		rtName, importsRT := local["runtime"]
		var serves, releases bool
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.SelectorExpr:
				if slices.Contains(serverStartCalls, x.Sel.Name) {
					serves = true
				}
				id, ok := x.X.(*ast.Ident)
				if !ok {
					return true
				}
				if importsIP && name == "main.go" && id.Name == ipName && x.Sel.Name != "Bound" {
					t.Errorf("%s: main.go uses initprocs.%s; it may use only Bound, keeping every command on "+
						"the CLI GOMAXPROCS bound", fset.Position(x.Pos()), x.Sel.Name)
				}
				if importsRT && id.Name == rtName && x.Sel.Name == "SetDefaultGOMAXPROCS" {
					t.Errorf("%s: runtime.SetDefaultGOMAXPROCS leaves the CLI bound; a server calls "+
						"releaseServerProcs instead", fset.Position(x.Pos()))
				}
			case *ast.CallExpr:
				switch fn := x.Fun.(type) {
				case *ast.Ident:
					if fn.Name == "releaseServerProcs" {
						releases = true
					}
				case *ast.SelectorExpr:
					id, ok := fn.X.(*ast.Ident)
					if !ok || !importsRT || id.Name != rtName || fn.Sel.Name != "GOMAXPROCS" || len(x.Args) != 1 {
						return true
					}
					if lit, ok := x.Args[0].(*ast.BasicLit); !ok || lit.Value != "0" {
						t.Errorf("%s: runtime.GOMAXPROCS with a non-zero argument changes the CLI bound; a "+
							"server calls releaseServerProcs instead", fset.Position(x.Pos()))
					}
				}
			}
			return true
		})
		if name == "main.go" {
			checkMainKeepsTheBound(t, fset, file, ipName)
		}
		if serves {
			serving = append(serving, name)
			if !releases {
				t.Errorf("%s starts a server but never calls releaseServerProcs. A server that runs until it is "+
					"stopped calls it first thing in its run path; otherwise it runs on the CLI GOMAXPROCS bound", name)
			}
		}
		if releases {
			releasing = append(releasing, name)
		}
	}
	slices.Sort(serving)
	slices.Sort(releasing)
	if !slices.Equal(serving, serverFiles) {
		t.Errorf("files that name a serve method = %v, want %v; update serverFiles", serving, serverFiles)
	}
	if !slices.Equal(releasing, serverFiles) {
		t.Errorf("files that call releaseServerProcs = %v, want only the servers %v: a short command must keep "+
			"the CLI GOMAXPROCS bound", releasing, serverFiles)
	}
}

// importNames maps each import path of file to the name it is used by there.
func importNames(t *testing.T, name string, file *ast.File) map[string]string {
	t.Helper()
	local := map[string]string{}
	for _, imp := range file.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			t.Fatalf("%s: import %s: %v", name, imp.Path.Value, err)
		}
		n := path.Base(p)
		if imp.Name != nil {
			n = imp.Name.Name
		}
		local[p] = n
	}
	return local
}

// checkMainKeepsTheBound: main's first statement is initprocs.Bound(), with
// ipName the name main.go imports internal/initprocs by.
func checkMainKeepsTheBound(t *testing.T, fset *token.FileSet, file *ast.File, ipName string) {
	t.Helper()
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "main" || fn.Recv != nil {
			continue
		}
		if len(fn.Body.List) > 0 && ipName != "" {
			if stmt, ok := fn.Body.List[0].(*ast.ExprStmt); ok {
				if call, ok := stmt.X.(*ast.CallExpr); ok {
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
						if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == ipName && sel.Sel.Name == "Bound" {
							return
						}
					}
				}
			}
		}
		t.Errorf("%s: main must start with initprocs.Bound(), keeping every command on the CLI GOMAXPROCS bound "+
			"unless it is a server", fset.Position(fn.Pos()))
		return
	}
	t.Error("main.go: no func main")
}

// boundForTest puts this process on the CLI bound, as main does, and hands it
// back after the test. TestMain handed the init cap back, so it starts
// unbounded. It returns the unbounded count.
func boundForTest(t *testing.T) int {
	t.Helper()
	if _, ok := os.LookupEnv("GOMAXPROCS"); ok {
		t.Skip("GOMAXPROCS is set; it wins over the bound")
	}
	unbounded := runtime.GOMAXPROCS(0)
	t.Cleanup(initprocs.Done)
	initprocs.Bound()
	if got, want := runtime.GOMAXPROCS(0), min(unbounded, 4); got != want {
		t.Fatalf("after initprocs.Bound: GOMAXPROCS %d, want the CLI bound %d", got, want)
	}
	return unbounded
}

// recordRelease counts releaseServerProcs calls for the rest of the test,
// still making each one. Comparing GOMAXPROCS alone cannot tell a release from
// none on a host of four CPUs or fewer, where the bound and the runtime
// default are the same; the count can.
func recordRelease(t *testing.T) *int {
	t.Helper()
	saved := releaseServerProcs
	t.Cleanup(func() { releaseServerProcs = saved })
	calls := new(int)
	releaseServerProcs = func() { *calls++; saved() }
	return calls
}

// TestServeGetsTheRuntimeDefault runs bd serve's real run path, as far as a
// refusal that needs no workspace, from the CLI bound main leaves it on.
func TestServeGetsTheRuntimeDefault(t *testing.T) {
	calls := recordRelease(t)
	unbounded := boundForTest(t)
	if _, err := runServeUnderReadonly(t, t.TempDir()); err == nil {
		t.Fatal("bd --readonly serve did not refuse")
	}
	if *calls != 1 {
		t.Fatalf("runServe called releaseServerProcs %d times, want 1", *calls)
	}
	if got := runtime.GOMAXPROCS(0); got != unbounded {
		t.Fatalf("bd serve: GOMAXPROCS %d, want the runtime default %d", got, unbounded)
	}
}

// TestDBProxyChildGetsTheRuntimeDefault runs the proxy child's real RunE, as
// far as its backend check, from the CLI bound main leaves it on.
func TestDBProxyChildGetsTheRuntimeDefault(t *testing.T) {
	calls := recordRelease(t)
	unbounded := boundForTest(t)
	saved := dbProxyChildBackend
	t.Cleanup(func() { dbProxyChildBackend = saved })
	dbProxyChildBackend = ""
	if err := dbProxyChildCmd.RunE(dbProxyChildCmd, nil); err == nil {
		t.Fatal("db-proxy-child ran with no backend")
	}
	if *calls != 1 {
		t.Fatalf("db-proxy-child RunE called releaseServerProcs %d times, want 1", *calls)
	}
	if got := runtime.GOMAXPROCS(0); got != unbounded {
		t.Fatalf("db-proxy-child: GOMAXPROCS %d, want the runtime default %d", got, unbounded)
	}
}
