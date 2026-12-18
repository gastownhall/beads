package httpapi

import (
	"os"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpapi/spec"
)

// TestImportSpecIsBdEnterprisesVerbatim pins importIssues to the definition
// bd-enterprise b5794e35 publishes, byte for byte: the operation and its
// schemas (ImportIssuesRequest, ImportRow, ImportIssue, ImportIssuesResponse,
// ImportSkippedDependency). Cloud already serves that contract, so an OSS
// client that speaks it works there the day it ships, and a hosted gateway
// answers 400 for a member this copy adds or renames. The testdata files are
// extracted from bd-enterprise's openapi.v0.yaml at b5794e35; the pin retires
// when bd-enterprise deletes its own copy and takes this one.
func TestImportSpecIsBdEnterprisesVerbatim(t *testing.T) {
	raw := string(spec.OpenAPIV0())
	for _, test := range []struct {
		name, golden, start, end string
	}{
		{"operation", "testdata/bde_b5794e35_import_operation.yaml", "  /v0/beads/issues:import:\n", "  /v0/beads/issues:batchClose:\n"},
		{"schemas", "testdata/bde_b5794e35_import_schemas.yaml", "    ImportIssuesRequest:\n", "    AddDependenciesRequest:\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			want, err := os.ReadFile(test.golden)
			if err != nil {
				t.Fatalf("read %s: %v", test.golden, err)
			}
			got, ok := specBlock(raw, test.start, test.end)
			if !ok {
				t.Fatalf("the spec has no block from %q to %q", test.start, test.end)
			}
			if got != string(want) {
				t.Errorf("the OSS %s block drifted from bd-enterprise b5794e35's (%s); copy it verbatim.\n--- got ---\n%s", test.name, test.golden, got)
			}
		})
	}
}

// specBlock returns raw from the line start up to (not including) the line
// end, which must follow it.
func specBlock(raw, start, end string) (string, bool) {
	from := strings.Index(raw, start)
	if from < 0 {
		return "", false
	}
	to := strings.Index(raw[from:], end)
	if to < 0 {
		return "", false
	}
	return raw[from : from+to], true
}
