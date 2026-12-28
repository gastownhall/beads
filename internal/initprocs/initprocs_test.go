package initprocs

import (
	"os"
	"runtime"
	"testing"
)

// unsetEnv clears name for the rest of the test and puts it back after.
func unsetEnv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
}

// TestBoundKeepsTheCapAndDoneRestoresGOMAXPROCS runs the real hand-offs on
// this process's own count: init capped it, Bound keeps the cap for a CLI
// command, and Done hands back the count the process started with.
func TestBoundKeepsTheCapAndDoneRestoresGOMAXPROCS(t *testing.T) {
	if !held {
		t.Skipf("GOMAXPROCS was already at most %d; init left it alone", initProcs)
	}
	if v, ok := os.LookupEnv("GOMAXPROCS"); ok {
		t.Skipf("GOMAXPROCS=%s is set; Bound defers to it (TestBoundDecision covers that)", v)
	}
	want := restore
	if got := runtime.GOMAXPROCS(0); got != initProcs {
		t.Fatalf("GOMAXPROCS before Bound = %d, want the init cap %d", got, initProcs)
	}
	Bound()
	if got := runtime.GOMAXPROCS(0); got != initProcs {
		t.Fatalf("GOMAXPROCS after Bound = %d, want the CLI bound %d", got, initProcs)
	}
	Bound()
	if got := runtime.GOMAXPROCS(0); got != initProcs {
		t.Fatalf("a second Bound changed GOMAXPROCS to %d", got)
	}
	Done()
	if got := runtime.GOMAXPROCS(0); got != want {
		t.Fatalf("GOMAXPROCS after Done = %d, want %d", got, want)
	}
	Done()
	if got := runtime.GOMAXPROCS(0); got != want {
		t.Fatalf("a second Done changed GOMAXPROCS to %d", got)
	}
}

// fakeRuntime stands in for the two runtime calls: procs is the current
// count, unbounded the runtime default SetDefaultGOMAXPROCS goes back to.
type fakeRuntime struct {
	procs, unbounded int
	sets             []int // non-query GOMAXPROCS calls
	defaults         int   // SetDefaultGOMAXPROCS calls
}

// install swaps the fake in, with init having left the package held at
// procs (restore = what it took over), and puts everything back after.
func (f *fakeRuntime) install(t *testing.T, wasHeld bool, wasRestore int) {
	t.Helper()
	savedHeld, savedRestore, savedProcs, savedDefault := held, restore, setProcs, setDefault
	t.Cleanup(func() { held, restore, setProcs, setDefault = savedHeld, savedRestore, savedProcs, savedDefault })
	held, restore = wasHeld, wasRestore
	setProcs = func(n int) int {
		prev := f.procs
		if n > 0 {
			f.sets = append(f.sets, n)
			f.procs = n
		}
		return prev
	}
	setDefault = func() { f.defaults++; f.procs = f.unbounded }
}

// TestDoneHonorsAnExplicitGOMAXPROCS tells the two hand-backs apart: with
// GOMAXPROCS set, Done restores that exact value; without it, Done hands
// GOMAXPROCS back to the runtime's default, which keeps tracking the CPU limit.
func TestDoneHonorsAnExplicitGOMAXPROCS(t *testing.T) {
	f := &fakeRuntime{procs: initProcs, unbounded: 192}
	f.install(t, true, 7)
	t.Setenv("GOMAXPROCS", "7")
	Done()
	if len(f.sets) != 1 || f.sets[0] != 7 || f.defaults != 0 {
		t.Fatalf("GOMAXPROCS=7: GOMAXPROCS calls %v, default calls %d; want GOMAXPROCS(7) alone", f.sets, f.defaults)
	}

	f = &fakeRuntime{procs: initProcs, unbounded: 192}
	f.install(t, true, 192)
	unsetEnv(t, "GOMAXPROCS")
	Done()
	if len(f.sets) != 0 || f.defaults != 1 {
		t.Fatalf("GOMAXPROCS unset: GOMAXPROCS calls %v, default calls %d; want SetDefaultGOMAXPROCS alone", f.sets, f.defaults)
	}
}

// TestBoundDecision covers what Bound leaves GOMAXPROCS at, and that a later
// Done (a server, or a test binary) still hands back the unbounded count. A
// GOMAXPROCS value the runtime ignores ("", "abc", "0", "-3") leaves the
// runtime default in place, so the CLI bound applies as if it were unset; one
// the runtime honours ("+8", "008") wins.
func TestBoundDecision(t *testing.T) {
	const unset = "<unset>"
	cases := []struct {
		name       string
		gomaxprocs string // GOMAXPROCS env, or unset
		held       bool   // init capped the count
		start      int    // GOMAXPROCS when Bound runs
		unbounded  int    // the count without this package: the runtime default, or the honoured GOMAXPROCS
		want       int    // GOMAXPROCS after Bound
		wantHeld   bool   // Done still has a count to hand back
		afterDone  int    // GOMAXPROCS after a later Done
	}{
		{name: "large host keeps the cap", gomaxprocs: unset, held: true, start: 4, unbounded: 192, want: 4, wantHeld: true, afterDone: 192},
		{name: "explicit GOMAXPROCS wins", gomaxprocs: "16", held: true, start: 4, unbounded: 16, want: 16, afterDone: 16},
		{name: "explicit small GOMAXPROCS init left alone", gomaxprocs: "2", held: false, start: 2, unbounded: 2, want: 2, afterDone: 2},
		{name: "explicit GOMAXPROCS of the cap", gomaxprocs: "4", held: false, start: 4, unbounded: 4, want: 4, afterDone: 4},
		{name: "explicit GOMAXPROCS with a plus sign wins", gomaxprocs: "+8", held: true, start: 4, unbounded: 8, want: 8, afterDone: 8},
		{name: "explicit GOMAXPROCS with leading zeros wins", gomaxprocs: "008", held: true, start: 4, unbounded: 8, want: 8, afterDone: 8},
		{name: "empty GOMAXPROCS keeps the cap", gomaxprocs: "", held: true, start: 4, unbounded: 192, want: 4, wantHeld: true, afterDone: 192},
		{name: "non-numeric GOMAXPROCS keeps the cap", gomaxprocs: "abc", held: true, start: 4, unbounded: 192, want: 4, wantHeld: true, afterDone: 192},
		{name: "zero GOMAXPROCS keeps the cap", gomaxprocs: "0", held: true, start: 4, unbounded: 192, want: 4, wantHeld: true, afterDone: 192},
		{name: "negative GOMAXPROCS keeps the cap", gomaxprocs: "-3", held: true, start: 4, unbounded: 192, want: 4, wantHeld: true, afterDone: 192},
		{name: "small host is left alone", gomaxprocs: unset, held: false, start: 2, unbounded: 2, want: 2, afterDone: 2},
		{name: "host of exactly the cap is left alone", gomaxprocs: unset, held: false, start: 4, unbounded: 4, want: 4, afterDone: 4},
		{name: "handed back before, capped again", gomaxprocs: unset, held: false, start: 192, unbounded: 192, want: 4, wantHeld: true, afterDone: 192},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.gomaxprocs == unset {
				unsetEnv(t, "GOMAXPROCS")
			} else {
				t.Setenv("GOMAXPROCS", tc.gomaxprocs)
			}
			// SetDefaultGOMAXPROCS goes back to the unbounded count; init
			// recorded it as restore when it capped the count.
			f := &fakeRuntime{procs: tc.start, unbounded: tc.unbounded}
			wasRestore := 0
			if tc.held {
				wasRestore = tc.unbounded
			}
			f.install(t, tc.held, wasRestore)

			Bound()
			if f.procs != tc.want || held != tc.wantHeld {
				t.Fatalf("after Bound: GOMAXPROCS %d held %v; want %d held %v (calls %v, defaults %d)",
					f.procs, held, tc.want, tc.wantHeld, f.sets, f.defaults)
			}
			Bound()
			if f.procs != tc.want || held != tc.wantHeld {
				t.Fatalf("a second Bound moved GOMAXPROCS to %d (held %v)", f.procs, held)
			}
			Done()
			if f.procs != tc.afterDone || held {
				t.Fatalf("after Done: GOMAXPROCS %d held %v; want %d held false", f.procs, held, tc.afterDone)
			}
		})
	}
}
