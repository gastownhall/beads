package main

import (
	"context"
	"errors"
	"net/url"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient"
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

// TestServeIssueRolesBindsTheBackendsImporter: a backend WITH an import role
// is served through it, and the handshake advertises issues.import.
func TestServeIssueRolesBindsTheBackendsImporter(t *testing.T) {
	roles, err := serveIssueRoles(&serveRolesStore{}, false)
	if err != nil {
		t.Fatalf("serveIssueRoles: %v", err)
	}
	if roles.importUnavailable {
		t.Fatal("importUnavailable is true for a backend that has an import role")
	}
	if _, ok := roles.importer.(*serveStubImporter); !ok {
		t.Fatalf("importer = %T, want the backend's own role", roles.importer)
	}
}

// TestServeIssueRolesRefusesToRelayImportsFromAnHTTPWorkspace: bd serve inside
// a `bd connect` workspace has an http store whose Importer() works, but it
// does not relay imports (no 100-row cut, no Idempotency-Key, the relay's own
// credential spent on its caller, upstream refusals flattened to 500). It
// binds the refusal and withholds issues.import instead.
func TestServeIssueRolesRefusesToRelayImportsFromAnHTTPWorkspace(t *testing.T) {
	base, err := url.Parse("https://api.example.test")
	if err != nil {
		t.Fatal(err)
	}
	src := &serveRolesStore{inner: httpclient.New(httpclient.Target{BaseURL: base}, nil, nil)}
	if !serveSourceIsHTTPWorkspace(src) {
		t.Fatal("serveSourceIsHTTPWorkspace does not see the http store under the source")
	}
	roles, err := serveIssueRoles(src, false)
	if err != nil {
		t.Fatalf("serveIssueRoles over an http workspace: %v", err)
	}
	if !roles.importUnavailable {
		t.Fatal("importUnavailable is false: bd serve over an http workspace would advertise issues.import and relay imports")
	}
	_, err = roles.importer.ImportBatch(context.Background(), issueops.ImportBatchRequest{Actor: "a"})
	var unsupported *storage.ErrUnsupported
	if !errors.As(err, &unsupported) || unsupported.Op != "Importer" {
		t.Fatalf("ImportBatch = %v (%T), want the unsupported refusal", err, err)
	}
}
