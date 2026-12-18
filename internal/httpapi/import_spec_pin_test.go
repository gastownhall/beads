package httpapi

import (
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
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

// TestImportRequestMembersMatchTheHandler pins every level of importIssues'
// body to the member lists the handler refuses unknown names against: the
// request, the row, the row's interchange record, and the record's three
// nested record arrays. The record's list is COMPUTED from types.Issue by the
// handler, so this is also what holds the document's ImportIssue property list
// to what the handler admits — the bijection test holds it to the struct.
//
// Ported from bd-enterprise (internal/httpapi/spec_parity_test.go@b5794e35),
// contributed by gascity under the MIT license.
func TestImportRequestMembersMatchTheHandler(t *testing.T) {
	doc := loadSpec(t)
	schemas := mapAt(t, mapAt(t, doc, "components"), "schemas")

	for _, tc := range []struct {
		schema   string
		accepted []string
		goType   reflect.Type
	}{
		{"ImportIssuesRequest", importRequestMembers, reflect.TypeOf(apigen.ImportIssuesRequest{})},
		{"ImportRow", importRowMembers, reflect.TypeOf(apigen.ImportRow{})},
		{"ImportIssue", importIssueMembers, reflect.TypeOf(apigen.ImportIssue{})},
		{"Dependency", importDependencyMembers, reflect.TypeOf(apigen.Dependency{})},
		{"Comment", importCommentMembers, reflect.TypeOf(apigen.Comment{})},
		{"BondRef", importBondRefMembers, reflect.TypeOf(apigen.BondRef{})},
	} {
		t.Run(tc.schema, func(t *testing.T) {
			accepted := map[string]bool{}
			for _, name := range tc.accepted {
				accepted[name] = true
			}
			goFields := jsonTagNames(t, tc.goType)
			if extra := diff(goFields, accepted); len(extra) > 0 {
				t.Errorf("generated %s declares members the import handler refuses as unknown: %v", tc.schema, extra)
			}
			if missing := diff(accepted, goFields); len(missing) > 0 {
				t.Errorf("the import handler accepts members %s does not declare: %v", tc.schema, missing)
			}
			specProps := schemaProperties(t, doc, mapAt(t, schemas, tc.schema))
			if extra := diff(specProps, accepted); len(extra) > 0 {
				t.Errorf("the %s schema documents members the import handler refuses: %v", tc.schema, extra)
			}
			if missing := diff(accepted, specProps); len(missing) > 0 {
				t.Errorf("the import handler accepts members the %s schema does not document: %v", tc.schema, missing)
			}
		})
	}
}
