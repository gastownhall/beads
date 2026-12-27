//go:build !windows

package proxy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSpawnStopsOnConfinementRefusal: a child whose database server refused
// to start because bd cannot confine its SQL file access exits with
// ConfinementRefusedExitCode. It is not spawned again, and the start returns
// ErrConfinementRefused pointing at the server log at once, rather than a
// generic exit after respawning it until the open deadline.
func TestSpawnStopsOnConfinementRefusal(t *testing.T) {
	for _, port := range []int{0, 3307} {
		root := t.TempDir()
		spawns := filepath.Join(root, "spawns")
		childPath := filepath.Join(root, "refusing-child.sh")
		require.NoError(t, os.WriteFile(childPath, []byte("#!/bin/sh\necho spawn >> '"+spawns+"'\nexit 78\n"), 0o700)) //nolint:gosec // G306: the child must be executable
		previous := ResolveExecutable
		ResolveExecutable = func() (string, error) { return childPath, nil }
		t.Cleanup(func() { ResolveExecutable = previous })
		opts := externalOpenOpts(root)
		opts.Port = port

		began := time.Now()
		_, err := GetCreateDatabaseProxyServerEndpoint(root, opts)
		took := time.Since(began)

		require.ErrorIs(t, err, ErrConfinementRefused)
		assert.Equal(t, ErrConfinementRefused.Error()+" (see "+opts.LogFilePath+")", err.Error())
		assert.Less(t, took, openDeadline/3, "the refusal must not wait out the open deadline")
		body, readErr := os.ReadFile(spawns) //nolint:gosec // G304: the test's own file
		require.NoError(t, readErr)
		assert.Equal(t, 1, strings.Count(string(body), "spawn"), "the refusing child must be spawned once")
	}
}
