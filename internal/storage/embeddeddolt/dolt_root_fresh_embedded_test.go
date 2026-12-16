//go:build cgo

package embeddeddolt

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// GH#8819: a fresh store under an unusable Dolt root must not reach the
// engine's repository creation.

// TestEmbeddedFreshOpenUnusableDoltRootDoesNotPanic: creating a store under an
// unusable root used to reach Dolt's InitRepo with a nil config and panic. It
// must return the refusal and create no database directory.
func TestEmbeddedFreshOpenUnusableDoltRootDoesNotPanic(t *testing.T) {
	requireEmbeddedDoltRootTest(t)
	ctx := context.Background()
	base := t.TempDir()
	home := filepath.Join(writeBlocker(t, base), "home")
	setDoltRootEnv(t, home, "")
	beadsDir := filepath.Join(base, ".beads")

	store, err := Open(ctx, beadsDir, "fresh", "main")
	if err == nil {
		_ = store.Close()
		t.Fatal("Open on a fresh store under an unusable HOME: nil error, want a refusal")
	}
	var rootErr *DoltRootError
	if !errors.As(err, &rootErr) || rootErr.Source != DoltRootSourceHome || rootErr.Path != home {
		t.Fatalf("Open error = %v, want *DoltRootError for HOME=%s", err, home)
	}
	entries, readErr := os.ReadDir(filepath.Join(beadsDir, "embeddeddolt"))
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		t.Fatal(readErr)
	}
	for _, e := range entries {
		if e.IsDir() {
			t.Errorf("refused open left a database directory behind: %s", e.Name())
		}
	}
}
