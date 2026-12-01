//go:build linux

package doltserver

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// A narrow COLUMNS must not cut the ps command column: a live dolt
// sql-server whose row names "dolt" and "sql-server" past column 120 must
// still be listed (bd-uj7k1u, GH#8663).
func TestReadDoltProcessPIDsIgnoresNarrowColumnsRepro(t *testing.T) {
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not found")
	}
	child := exec.Command(sleepPath)
	child.Path = sleepPath
	child.Args = []string{"/" + strings.Repeat("p", 130) + "/dolt sql-server", "300"}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})

	t.Setenv("COLUMNS", "40")
	pids, err := readDoltProcessPIDs()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pids, child.Process.Pid) {
		out, _ := exec.Command("ps", "-axo", "pid=,state=,command=").Output()
		var row string
		for _, l := range strings.Split(string(out), "\n") {
			if strings.Contains(l, "pppp") {
				row = l
			}
		}
		t.Errorf("readDoltProcessPIDs() = %v under COLUMNS=40, missing live dolt sql-server pid %d; ps row: %q", pids, child.Process.Pid, row)
	}
}
