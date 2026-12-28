// Package initprocs runs bd on a few Ps rather than every CPU the host has:
// package initialization always, and a short-lived CLI command for its whole
// run.
//
// bd links several thousand packages whose init functions allocate about
// 20 MB before main runs, enough for a handful of garbage collections. Each
// collection starts a mark worker and stops the world across every P, which
// on a large host (192 CPUs on the machine this was measured on) costs more
// than the collection itself: about 20 ms of a 110 ms `bd version`.
//
// The same holds after init. A CLI command that opens an embedded Dolt store
// collects garbage and runs parallel work on every P it has, and each running
// P needs an OS thread: with every CPU of that host, one `bd list` peaks at
// about 60 threads, against about 10 on four Ps, in the same wall time. A host
// running hundreds of bd processes at once multiplies that into tens of
// thousands of threads, enough to exhaust a cgroup's task limit and fail
// thread creation in unrelated processes. So main calls Bound, which keeps
// the cap, and only a server that runs until it is stopped calls Done.
//
// The package imports only runtime and syscall so that it initializes ahead
// of the heavy packages.
package initprocs

import (
	"runtime"
	"syscall"
)

// initProcs is the GOMAXPROCS package initialization runs on, and the bound
// Bound keeps for a CLI command.
const initProcs = 4

var (
	// held reports that GOMAXPROCS is below what the process would have
	// without this package, so Done has something to hand back.
	held bool
	// restore is the GOMAXPROCS the process started with, which Done hands
	// back when the GOMAXPROCS environment variable set it.
	restore int
)

// setProcs and setDefault are runtime.GOMAXPROCS and
// runtime.SetDefaultGOMAXPROCS, swappable so a test can tell which one Done
// and Bound used.
var (
	setProcs   = runtime.GOMAXPROCS
	setDefault = runtime.SetDefaultGOMAXPROCS
)

func init() {
	if runtime.GOMAXPROCS(0) > initProcs {
		restore = runtime.GOMAXPROCS(initProcs)
		held = true
	}
}

// Done returns GOMAXPROCS to what the process would have had without this
// package: the value the GOMAXPROCS environment variable asked for when the
// runtime honoured it, else the runtime's own default, which keeps tracking
// the CPU limit. A long-running server calls it; so does a test binary, which
// never runs main.
func Done() {
	if !held {
		return
	}
	held = false
	if explicitGOMAXPROCS() {
		setProcs(restore)
		return
	}
	setDefault()
}

// Bound keeps GOMAXPROCS at initProcs for the rest of the process. It hands
// GOMAXPROCS back as Done does instead when the GOMAXPROCS environment
// variable set the count (the explicit value wins; a value the runtime
// ignored does not), and leaves it alone when the process would have no more
// than initProcs anyway. A later Done still hands it back.
func Bound() {
	if explicitGOMAXPROCS() {
		Done()
		return
	}
	current := setProcs(0)
	unbounded := current
	if held {
		unbounded = restore
	}
	if unbounded <= initProcs {
		return
	}
	if !held {
		restore = current
		held = true
	}
	if current != initProcs {
		setProcs(initProcs)
	}
}

// explicitGOMAXPROCS reports whether the GOMAXPROCS environment variable set
// the count. The runtime honours it only when strconv.ParseInt(v, 10, 32)
// succeeds with a positive result: an optional leading '+', then decimal
// digits ("+8" and "008" both count). An empty, non-numeric, zero, negative
// or out-of-range value is ignored by the runtime, so it is ignored here too
// and the CLI bound still applies. It parses by hand to keep this package's
// imports to runtime and syscall.
func explicitGOMAXPROCS() bool {
	v, _ := syscall.Getenv("GOMAXPROCS")
	if len(v) > 0 && v[0] == '+' {
		v = v[1:]
	}
	if v == "" {
		return false
	}
	var n int64
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + int64(c-'0')
		if n > 1<<31-1 {
			return false
		}
	}
	return n > 0
}
