package managedroot

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestOfflineSecureNeededTracksThePrivilegesFile pins the fingerprint-marker
// logic that replaced the mtime heuristic: the offline step is needed when no
// marker exists, and not needed once the marker records the current
// privileges file, but needed again after any rewrite (a GRANT, a
// move-aside-and-recreate, or a restore) even when the new file is OLDER than
// the marker — the case the mtime-only test missed.
func TestOfflineSecureNeededTracksThePrivilegesFile(t *testing.T) {
	dir := t.TempDir()
	priv := filepath.Join(dir, "privileges.db")
	marker := SecuredMarkerPath(dir)
	require.NoError(t, os.WriteFile(priv, []byte("v1"), 0o600))

	assert.True(t, OfflineSecureNeeded(priv, marker), "no marker yet")
	require.NoError(t, WriteSecuredMarker(priv, marker))
	if info, err := os.Lstat(marker); assert.NoError(t, err) {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	assert.False(t, OfflineSecureNeeded(priv, marker), "marker matches the current file")

	// A rewrite in place (a GRANT) changes size; back-date it so an
	// mtime-only check would wrongly skip the offline step.
	require.NoError(t, os.WriteFile(priv, []byte("v2-grant-added"), 0o600))
	old := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(priv, old, old))
	assert.True(t, OfflineSecureNeeded(priv, marker), "a rewrite must need the offline step even when older than the marker")

	require.NoError(t, WriteSecuredMarker(priv, marker))
	assert.False(t, OfflineSecureNeeded(priv, marker))

	// Move-aside-and-recreate (a downgrade): a new inode, and its content may
	// match an earlier one by chance. On POSIX the inode differs; the
	// fingerprint still changes via size/mtime even where it does not.
	require.NoError(t, os.Remove(priv))
	require.NoError(t, os.WriteFile(priv, []byte("v3-recreated-by-old-bd"), 0o600))
	assert.True(t, OfflineSecureNeeded(priv, marker), "a recreated privileges file must need the offline step")

	// A missing privileges file needs no offline step.
	require.NoError(t, os.Remove(priv))
	assert.False(t, OfflineSecureNeeded(priv, marker))
	require.NoError(t, WriteSecuredMarker(priv, marker), "a missing privileges file is not an error")

	require.NoError(t, RemoveSecuredMarker(marker))
	require.NoError(t, RemoveSecuredMarker(marker), "removing a missing marker is a no-op")
}

// TestPendingAuditRoundTrip pins the once-to-the-user audit surfacing.
func TestPendingAuditRoundTrip(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, WritePendingAudit(dir, ""), "an empty warning writes nothing")
	_, err := os.Stat(PendingAuditPath(dir))
	assert.True(t, os.IsNotExist(err), "no file for an empty warning")

	require.NoError(t, WritePendingAudit(dir, "Warning: evil@localhost"))
	if info, err := os.Lstat(PendingAuditPath(dir)); assert.NoError(t, err) {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	var buf captureBuf
	FlushPendingAudit(dir, &buf)
	assert.Contains(t, buf.String(), "evil@localhost")
	_, err = os.Stat(PendingAuditPath(dir))
	assert.True(t, os.IsNotExist(err), "flush removes the file")

	var again captureBuf
	FlushPendingAudit(dir, &again)
	assert.Empty(t, again.String(), "a second flush prints nothing")
}

type captureBuf struct{ b []byte }

func (c *captureBuf) Write(p []byte) (int, error) { c.b = append(c.b, p...); return len(p), nil }
func (c *captureBuf) String() string              { return string(c.b) }

// TestPendingAuditNeverFollowsASymlink: a symlink planted at the pending
// audit path is neither read (its target would be printed) nor written
// through (its target would be replaced); the write replaces the link with a
// private file of its own.
func TestPendingAuditNeverFollowsASymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	dir := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	require.NoError(t, os.WriteFile(victim, []byte("TOPSECRET\n"), 0o600))
	require.NoError(t, os.Symlink(victim, PendingAuditPath(dir)))

	var out bytes.Buffer
	FlushPendingAudit(dir, &out)
	assert.Empty(t, out.String(), "a planted link must not be read")
	_, err := os.Lstat(PendingAuditPath(dir))
	assert.True(t, os.IsNotExist(err), "and is removed")

	require.NoError(t, os.Symlink(victim, PendingAuditPath(dir)))
	require.NoError(t, WritePendingAudit(dir, "Warning: x"))
	got, err := os.ReadFile(victim)
	require.NoError(t, err)
	assert.Equal(t, "TOPSECRET\n", string(got), "the link's target is untouched")
	info, err := os.Lstat(PendingAuditPath(dir))
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular(), "the write replaced the link with a file")
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

// TestPendingAuditStaysWithoutAnAdvisoryWriter: an open with no advisory
// writer (--json, --quiet, a probe) leaves the audit for the next one.
func TestPendingAuditStaysWithoutAnAdvisoryWriter(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, WritePendingAudit(dir, "Warning: x"))
	FlushPendingAudit(dir, nil)
	require.FileExists(t, PendingAuditPath(dir))
	var out bytes.Buffer
	FlushPendingAudit(dir, &out)
	assert.Equal(t, "Warning: x\n", out.String())
	assert.NoFileExists(t, PendingAuditPath(dir))
}

// TestSafeAccountPartKeepsShellAndTerminalCharactersOut: account names are
// chosen by whoever created the account; only a safe set reaches the warning.
func TestSafeAccountPartKeepsShellAndTerminalCharactersOut(t *testing.T) {
	assert.Equal(t, "x?echo?INJECTED??", safeAccountPart("x;echo INJECTED;#"))
	assert.Equal(t, "a?b?c?d", safeAccountPart("a|b&c$d"))
	assert.Equal(t, "evil?", safeAccountPart("evil\x1b"))
	assert.Equal(t, "%", safeAccountPart("%"))
	assert.Equal(t, "::1", safeAccountPart("::1"))
}
