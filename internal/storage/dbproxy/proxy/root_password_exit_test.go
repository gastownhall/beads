//go:build unix

package proxy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRootPasswordChildExitEndsTheOpen pins the client half of the proxy
// child's root-password failure: a child that exits with RootPasswordExitCode
// (its backend's root password could not be applied) ends the open at once,
// with the reason the child printed to the server log, instead of the client
// respawning it until the open deadline and printing a generic timeout.
// Before the dedicated exit code, every such child was respawned until the
// 15s deadline and the reason stayed in the log.
func TestRootPasswordChildExitEndsTheOpen(t *testing.T) {
	root := t.TempDir()
	spawns := filepath.Join(root, "spawns")
	reason := "the server refuses root both with the password stored in root_password and with an empty one"
	childPath := filepath.Join(root, "root-password-child.sh")
	script := fmt.Sprintf("#!/bin/sh\necho spawned >> %q\necho 'some earlier server output'\necho '%s%s'\nexit %d\n",
		spawns, RootPasswordFailurePrefix, reason, RootPasswordExitCode)
	require.NoError(t, os.WriteFile(childPath, []byte(script), 0o700))
	previous := ResolveExecutable
	ResolveExecutable = func() (string, error) { return childPath, nil }
	t.Cleanup(func() { ResolveExecutable = previous })

	start := time.Now()
	_, err := GetCreateDatabaseProxyServerEndpoint(root, externalOpenOpts(root))
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrRootPassword), "want ErrRootPassword, got %v", err)
	assert.Contains(t, err.Error(), reason, "the error must carry the reason the child logged")
	assert.Less(t, elapsed, openDeadline/2, "the open must end at once, not at its deadline")
	data, rerr := os.ReadFile(spawns)
	require.NoError(t, rerr)
	assert.Equal(t, 1, strings.Count(string(data), "spawned"), "the child must not be respawned")
}

// TestRootPasswordFailureReasonReadsTheLastLine pins how the client finds the
// child's reason: the last line in the server log starting
// RootPasswordFailurePrefix, after any other output.
func TestRootPasswordFailureReasonReadsTheLastLine(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "server.log")
	body := "dolt starting\n" + RootPasswordFailurePrefix + "an older reason\n" +
		"more dolt output\n" + RootPasswordFailurePrefix + "the current reason\r\n" + "trailing line\n"
	require.NoError(t, os.WriteFile(logPath, []byte(body), 0o600))
	assert.Equal(t, "the current reason", rootPasswordFailureReason(logPath))

	empty := filepath.Join(t.TempDir(), "server.log")
	require.NoError(t, os.WriteFile(empty, []byte("nothing relevant\n"), 0o600))
	assert.Equal(t, "", rootPasswordFailureReason(empty))
	assert.Equal(t, "", rootPasswordFailureReason(filepath.Join(t.TempDir(), "missing.log")))
}

// TestPreferInformativeSpawnErr pins that an open the deadline ends reports
// an earlier spawn's own failure rather than only "timeout waiting for proxy
// to become ready", and that any other final error stands.
func TestPreferInformativeSpawnErr(t *testing.T) {
	informative := errors.New("proxy child exited before publishing its OS-assigned port (see server.log): exit status 1")
	deadline := fmt.Errorf("%w on its OS-assigned port", errSpawnDeadline)

	got := preferInformativeSpawnErr(deadline, informative)
	assert.True(t, errors.Is(got, informative), "the earlier failure must lead: %v", got)
	assert.Contains(t, got.Error(), "timeout waiting for proxy to become ready", "the deadline stays in the message")

	assert.Equal(t, deadline, preferInformativeSpawnErr(deadline, nil), "with nothing earlier, the deadline error stands")
	other := errors.New("discover spawned proxy: boom")
	assert.Equal(t, other, preferInformativeSpawnErr(other, informative), "a final error that is not the deadline stands")
}
