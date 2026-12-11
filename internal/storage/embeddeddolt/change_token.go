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
// chunk journal length. Opening the engine rewrites the manifest with the
// same bytes and appends nothing to the journal, so the token is stable
// across reads; a commit or a working-set write changes one of the two.
func (s *EmbeddedDoltStore) ChangeToken(_ context.Context) (string, error) {
	if s.closed.Load() {
		return "", errClosed
	}
	dir := s.CLIDir()
	if dir == "" {
		return "", nil
	}
	noms := filepath.Join(dir, ".dolt", "noms")
	manifest, err := os.ReadFile(filepath.Join(noms, "manifest"))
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
