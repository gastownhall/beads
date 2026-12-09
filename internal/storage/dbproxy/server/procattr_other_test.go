//go:build !windows

package server

import "testing"

// TestManagedServerSysProcAttrIsNilOffWindows pins that the Windows console
// fix (gastownhall/beads#6076) leaves the managed dolt sql-server spawn exactly
// as it was elsewhere: before managedServerSysProcAttr existed, that command
// had no SysProcAttr, so it stays in the caller's process group and the
// managed context's kill and cleanup behave as before.
func TestManagedServerSysProcAttrIsNilOffWindows(t *testing.T) {
	if attr := managedServerSysProcAttr(); attr != nil {
		t.Fatalf("managedServerSysProcAttr() = %+v off windows, want nil", attr)
	}
}
