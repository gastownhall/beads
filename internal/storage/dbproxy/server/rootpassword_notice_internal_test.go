package server

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/steveyegge/beads/internal/managedroot"
)

// passwordlessNoticeShown runs WarnRootPasswordless as a fresh bd process
// would (nothing remembered in this one) and reports whether it printed.
func passwordlessNoticeShown(t *testing.T, root string) bool {
	t.Helper()
	passwordlessNoticed.Delete(root)
	var out bytes.Buffer
	WarnRootPasswordless(&out, root)
	return out.Len() > 0
}

func noticeHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

// TestPasswordlessNoticeRecordIsBound: the record that keeps the
// passwordless-root notice from repeating counts only when bd wrote it for
// this very root under this user's binding key. A record a checkout, a copy
// or another HOME's bd put there does not suppress the notice; the notice is
// shown and the record rewritten bound, so the next process is quiet.
func TestPasswordlessNoticeRecordIsBound(t *testing.T) {
	t.Run("a planted record", func(t *testing.T) {
		noticeHome(t)
		root := t.TempDir()
		record := filepath.Join(root, passwordlessNoticeRecord)
		// What a 1.4.1 bd wrote, or anything committed in its place.
		require.NoError(t, managedroot.WritePrivateFile(record, []byte("bd has said that this proxied-server root has no root password\n")))
		assert.True(t, passwordlessNoticeShown(t, root), "a planted record must not suppress the notice")
		assert.True(t, passwordlessNoticeRecorded(root), "the record is rewritten bound")
		assert.False(t, passwordlessNoticeShown(t, root), "a bound record suppresses the notice")
	})
	t.Run("a record copied from another root", func(t *testing.T) {
		noticeHome(t)
		a, b := t.TempDir(), t.TempDir()
		require.True(t, passwordlessNoticeShown(t, a))
		require.True(t, passwordlessNoticeRecorded(a))
		body, err := os.ReadFile(filepath.Join(a, passwordlessNoticeRecord))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(b, passwordlessNoticeRecord), body, 0o600))
		assert.False(t, passwordlessNoticeRecorded(b), "a copy is not bound to its new root")
		assert.True(t, passwordlessNoticeShown(t, b), "a copied record must not suppress the notice")
		assert.False(t, passwordlessNoticeShown(t, b))
	})
	t.Run("a record copied in place", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("no file identity to bind on Windows")
		}
		noticeHome(t)
		root := t.TempDir()
		require.True(t, passwordlessNoticeShown(t, root))
		record := filepath.Join(root, passwordlessNoticeRecord)
		body, err := os.ReadFile(record)
		require.NoError(t, err)
		// Written beside it first, so the copy cannot reuse the record's inode.
		require.NoError(t, os.WriteFile(record+".copy", body, 0o600))
		require.NoError(t, os.Rename(record+".copy", record))
		assert.True(t, passwordlessNoticeShown(t, root), "a re-created record is not the one bd bound")
	})
	t.Run("a record bound under another HOME's key", func(t *testing.T) {
		noticeHome(t)
		root := t.TempDir()
		require.True(t, passwordlessNoticeShown(t, root))
		noticeHome(t)
		assert.True(t, passwordlessNoticeShown(t, root), "another user configuration's record does not count here")
	})
	t.Run("a bound record", func(t *testing.T) {
		noticeHome(t)
		root := t.TempDir()
		require.True(t, passwordlessNoticeShown(t, root))
		require.True(t, passwordlessNoticeRecorded(root))
		assert.False(t, passwordlessNoticeShown(t, root))
		assert.False(t, passwordlessNoticeShown(t, root))
	})
	t.Run("no writer prints and records nothing, and leaves a planted record as it is", func(t *testing.T) {
		noticeHome(t)
		root := t.TempDir()
		WarnRootPasswordless(nil, root)
		assert.NoFileExists(t, filepath.Join(root, passwordlessNoticeRecord))
		record := filepath.Join(root, passwordlessNoticeRecord)
		planted := []byte("planted\n")
		require.NoError(t, os.WriteFile(record, planted, 0o600))
		passwordlessNoticed.Delete(root)
		WarnRootPasswordless(nil, root)
		got, err := os.ReadFile(record)
		require.NoError(t, err)
		assert.Equal(t, planted, got)
		assert.True(t, passwordlessNoticeShown(t, root), "a later run that shows advisories still says it")
	})
	t.Run("a record bound for another purpose", func(t *testing.T) {
		noticeHome(t)
		root := t.TempDir()
		record := filepath.Join(root, passwordlessNoticeRecord)
		require.NoError(t, managedroot.WritePrivateFileFunc(record, func(file os.FileInfo) []byte {
			mac, err := managedroot.BindingMAC(managedroot.PurposeSharedRoot, root, file)
			require.NoError(t, err)
			return []byte(passwordlessNoticeHeader + mac + "\n")
		}))
		assert.True(t, passwordlessNoticeShown(t, root), "a shared-root MAC is not a notice record's")
	})
}

// noticeKeyUnavailable makes this HOME's binding key unobtainable: bd's
// private directory under ~/.beads is a file.
func noticeKeyUnavailable(t *testing.T) {
	t.Helper()
	beads := filepath.Join(os.Getenv("HOME"), ".beads")
	require.NoError(t, os.MkdirAll(beads, 0o700))
	require.NoError(t, os.RemoveAll(filepath.Join(beads, "private")))
	require.NoError(t, os.WriteFile(filepath.Join(beads, "private"), []byte("not a directory\n"), 0o600))
	_, err := managedroot.BindingMAC(managedroot.PurposePasswordlessNotice, t.TempDir(), nil)
	require.Error(t, err, "the binding key is still available")
}

// TestPasswordlessNoticeWithoutTheKey: without the binding key the notice
// is given every time and nothing is written: no record is created and a
// bound record already there is left as it is.
func TestPasswordlessNoticeWithoutTheKey(t *testing.T) {
	t.Run("no record is created", func(t *testing.T) {
		noticeHome(t)
		noticeKeyUnavailable(t)
		root := t.TempDir()
		assert.True(t, passwordlessNoticeShown(t, root))
		assert.NoFileExists(t, filepath.Join(root, passwordlessNoticeRecord))
		assert.True(t, passwordlessNoticeShown(t, root), "given again")
	})
	t.Run("a bound record is left as it is", func(t *testing.T) {
		noticeHome(t)
		root := t.TempDir()
		require.True(t, passwordlessNoticeShown(t, root))
		record := filepath.Join(root, passwordlessNoticeRecord)
		before, err := os.ReadFile(record)
		require.NoError(t, err)
		noticeKeyUnavailable(t)
		assert.True(t, passwordlessNoticeShown(t, root), "with no key to check it, the record does not count")
		after, err := os.ReadFile(record)
		require.NoError(t, err)
		assert.Equal(t, before, after)
	})
}
