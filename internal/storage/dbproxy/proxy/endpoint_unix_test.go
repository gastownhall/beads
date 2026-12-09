//go:build unix

package proxy

import (
	"reflect"
	"syscall"
	"testing"
)

// TestProcAttrDetachedIsSetsidOnUnix pins that the Windows console fix
// (gastownhall/beads#6076) leaves bd db-proxy-child's Unix spawn attributes
// unchanged: a new session (Setsid) and nothing else.
func TestProcAttrDetachedIsSetsidOnUnix(t *testing.T) {
	got := procAttrDetached()
	want := &syscall.SysProcAttr{Setsid: true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("procAttrDetached() = %+v, want %+v", got, want)
	}
}
