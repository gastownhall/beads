//go:build cgo

package embeddeddolt

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/dolthub/dolt/go/store/chunks"
)

func TestChangeTokenEmptyWithoutDatabaseFiles(t *testing.T) {
	t.Parallel()
	store := &EmbeddedDoltStore{dataDir: t.TempDir(), database: "missing"}
	tok, err := store.ChangeToken(t.Context())
	if err != nil {
		t.Fatalf("ChangeToken: %v", err)
	}
	if tok != "" {
		t.Fatalf("ChangeToken = %q, want empty when the database has no manifest", tok)
	}
}

func TestChangeTokenRefusesClosedStore(t *testing.T) {
	t.Parallel()
	store := &EmbeddedDoltStore{dataDir: t.TempDir(), database: "db"}
	store.closed.Store(true)
	if _, err := store.ChangeToken(t.Context()); !errors.Is(err, errClosed) {
		t.Fatalf("ChangeToken on a closed store = %v, want errClosed", err)
	}
}

// TestChangeTokenFollowsManifestBytesAndJournalLength pins what the token is
// made of on files alone: a manifest rewritten with the same bytes (what an
// engine open does) keeps it, while new manifest bytes or a longer chunk
// journal change it.
func TestChangeTokenFollowsManifestBytesAndJournalLength(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	noms := filepath.Join(root, "db", ".dolt", "noms")
	if err := os.MkdirAll(noms, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		tmp := filepath.Join(noms, name+".tmp")
		if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(noms, name)); err != nil {
			t.Fatal(err)
		}
	}
	store := &EmbeddedDoltStore{dataDir: root, database: "db"}
	token := func() string {
		t.Helper()
		tok, err := store.ChangeToken(t.Context())
		if err != nil {
			t.Fatalf("ChangeToken: %v", err)
		}
		if tok == "" {
			t.Fatal("ChangeToken is empty with a manifest present")
		}
		return tok
	}

	write("manifest", "5:root-a")
	write(chunks.JournalFileID, "0123")
	base := token()

	write("manifest", "5:root-a")
	if got := token(); got != base {
		t.Fatal("token changed when the manifest was rewritten with the same bytes")
	}
	write("manifest", "5:root-b")
	newManifest := token()
	if newManifest == base {
		t.Fatal("token unchanged when the manifest bytes changed")
	}
	write(chunks.JournalFileID, "012345")
	if got := token(); got == newManifest {
		t.Fatal("token unchanged when the chunk journal grew")
	}
}
