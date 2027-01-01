//go:build cgo

package embeddeddolt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"github.com/dolthub/dolt/go/store/chunks"

	"github.com/steveyegge/beads/internal/storage"
)

var _ storage.ChangeTokener = (*EmbeddedDoltStore)(nil)

// ChangeToken fingerprints the active database's noms manifest bytes and
// chunk journal length. Opening the engine for a read rewrites the manifest
// with the same bytes and appends nothing to the journal, so reads leave the
// token as it is, but for the first read after a writer that ended without
// closing its store: that read can move the token.
//
// A write shows in the token at the latest when the engine that made it is
// released, not always when the write returns. On Linux, Dolt grows the
// journal file 4 MiB ahead at an engine's first write, so later writes through
// that engine may change neither file until it closes. A bd command releases
// its engine when it exits cleanly. One that exits with an error may not, and
// its last writes can then stay out of the token until the store is next
// opened. A store that stays open releases its engine once it has been idle
// for defaultEngineIdle, which has no bound while the store stays busy. The
// release after a write moves the token too, so one write can move it twice. A
// caller that must not miss a write for long also reads in full now and then,
// whatever the token says.
//
// On Windows each call holds the manifest open without delete sharing, and
// Dolt cannot rename a new manifest over it meanwhile. Dolt tries again for
// some seconds, so a caller must leave a pause between calls: one that loops
// without a pause makes other processes' writes fail.
func (s *EmbeddedDoltStore) ChangeToken(_ context.Context) (string, error) {
	if s.closed.Load() {
		return "", errClosed
	}
	dir := s.CLIDir()
	if dir == "" {
		return "", nil
	}
	noms := filepath.Join(dir, ".dolt", "noms")
	manifest, err := os.ReadFile(filepath.Join(noms, "manifest")) //nolint:gosec // G304: a fixed name in the store's own database directory
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	journalLen := int64(-1)
	fi, err := os.Stat(filepath.Join(noms, chunks.JournalFileID))
	switch {
	case err == nil:
		journalLen = fi.Size()
	case !errors.Is(err, fs.ErrNotExist):
		return "", err
	}
	h := sha256.New()
	h.Write(manifest)
	h.Write([]byte{0})
	h.Write([]byte(strconv.FormatInt(journalLen, 10)))
	return hex.EncodeToString(h.Sum(nil)), nil
}
