//go:build unix

package httpclient

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeSecretInfo is an fstat result with a chosen owner and mode.
type fakeSecretInfo struct {
	mode fs.FileMode
	uid  uint32
}

func (f fakeSecretInfo) Name() string       { return "client.secret" }
func (f fakeSecretInfo) Size() int64        { return 1 }
func (f fakeSecretInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeSecretInfo) ModTime() time.Time { return time.Time{} }
func (f fakeSecretInfo) IsDir() bool        { return false }
func (f fakeSecretInfo) Sys() any           { return &syscall.Stat_t{Uid: f.uid} }

func TestClientCredentialsSecretFileOwnerAndMode(t *testing.T) {
	me := uint32(os.Geteuid())
	for _, tc := range []struct {
		name string
		info fakeSecretInfo
		want string
	}{
		{"owner, 0600", fakeSecretInfo{0o600, me}, ""},
		{"owner, 0400", fakeSecretInfo{0o400, me}, ""},
		{"another owner", fakeSecretInfo{0o600, me + 1}, "not owned"},
		{"group readable", fakeSecretInfo{0o640, me}, "group or other"},
		{"other writable", fakeSecretInfo{0o602, me}, "group or other"},
	} {
		err := checkSecretFile("/abs/client.secret", tc.info)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: refused: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}

// A FIFO (or a terminal) named as the secret file is refused at once rather
// than blocking the command on open or read.
func TestClientCredentialsSecretFileFIFOIsRefusedWithoutBlocking(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "secret.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := readSecretFile(fifo)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Errorf("err = %v, want a regular-file refusal", err)
		}
	case <-time.After(5 * time.Second):
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close()
		}
		t.Fatal("reading a FIFO secret file blocked")
	}
}
