package main

import (
	"context"
	"errors"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/issueops"
)

// serveNoImporterSource is a role source whose backend has no import role:
// its Importer() answers the typed unsupported refusal, as a backend's
// generated stub does.
type serveNoImporterSource struct{ *serveRolesStore }

func (serveNoImporterSource) Importer() (issueops.Importer, error) {
	return nil, &storage.ErrUnsupported{Op: "Importer", Backend: "http"}
}

// TestServeIssueRolesBindsAnImporterTheBackendCannotServe: a backend that has
// no import role must not stop bd serve from starting — every other operation
// it serves is unaffected — so the role binds to a refusal that answers each
// import with the backend's own typed unsupported error, while any other
// accessor failure still refuses startup.
func TestServeIssueRolesBindsAnImporterTheBackendCannotServe(t *testing.T) {
	roles, err := serveIssueRoles(serveNoImporterSource{&serveRolesStore{}}, false)
	if err != nil {
		t.Fatalf("serveIssueRoles over a backend with no import role: %v", err)
	}
	if roles.importer == nil {
		t.Fatal("no importer bound; httpapi.Listen requires one")
	}
	if !roles.importUnavailable {
		t.Fatal("importUnavailable is false; the handshake would advertise issues.import for a role that only refuses")
	}
	_, err = roles.importer.ImportBatch(context.Background(), issueops.ImportBatchRequest{Actor: "a"})
	var unsupported *storage.ErrUnsupported
	if !errors.As(err, &unsupported) || unsupported.Op != "Importer" {
		t.Fatalf("ImportBatch = %v (%T), want the backend's unsupported error", err, err)
	}
}
