package main

import "github.com/steveyegge/beads/internal/initprocs"

// releaseServerProcs hands GOMAXPROCS back to the runtime default (or to an
// explicit GOMAXPROCS) for a server that runs until it is stopped. main keeps
// every command on the CLI bound (initprocs.Bound); the two servers bd has,
// bd serve (runServe) and the database proxy child a bd process spawns
// (db-proxy-child), call this first thing in their run path.
//
// The bound is the default because it fails safe. A server that forgets this
// call runs on a few Ps, which is slow; a short command without the bound
// starts a thread per CPU it is given, and a few hundred of them at once
// exhaust a host's thread limit. The polling modes that also run until
// interrupted (list --watch, show --watch, events tail --follow, pull) keep
// the bound: they wait on a timer or a stream, not on the CPU. A new server
// must still not miss the call by accident: TestServerCommandsReleaseTheCLIBound
// fails on a file in this package that names a Serve or ListenAndServe method
// but does not make the call.
//
// It is a variable so a test can see the call: the server tests count it.
var releaseServerProcs = initprocs.Done
