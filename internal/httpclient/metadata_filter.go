package httpclient

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strconv"

	"github.com/steveyegge/beads/internal/httpapi/apigen"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/types"
)

// metadataFilter re-applies a request's metadata filters (`metadata_field`,
// `has_metadata_key`) to the rows a server answered with
// (gastownhall/beads#8991).
//
// The client sends both filters, and bd serve applies them. Some servers do not:
// they ignore the two parameters and fail open, answering with rows that do not
// match, or counting and claiming among them. A reader that trusted such an
// answer would show `bd list --metadata-field k=v` rows whose k is something
// else. So every read that carries a metadata filter checks each row it keeps
// against this predicate. Against a server that honors the filter the check
// removes nothing.
//
// THE PREDICATE IS THE SERVER'S, and the invariant is that it admits every row
// a server honoring the filter can return. It mirrors
// sqlbuild.AppendMetadataClauses as Dolt evaluates it:
//
//   - has_metadata_key k is `JSON_EXTRACT(metadata, '$."k"') IS NOT NULL`,
//     which is true for any top-level key that is present, a key holding JSON
//     null included.
//   - metadata_field k=v is `JSON_UNQUOTE(JSON_EXTRACT(metadata, '$."k"')) =
//     'v'`, compared case-sensitively. A string compares unescaped, and true,
//     false and null by their literal. Dolt renders a number in normalized form
//     (1.50 as 1.5, 1e3 as 1000) and an array or object with its own spacing,
//     while this client sees the value as the server re-encoded it, so a number
//     is compared numerically and an array or object as a JSON value. That can
//     admit a row Dolt's exact text comparison would not (v spelled `1.50`),
//     which matters only against a server that ignored the filter; it can never
//     reject one Dolt would admit.
//   - Missing metadata, metadata that is not a JSON object, and a missing key
//     match nothing.
type metadataFilter struct {
	hasKey string
	fields map[string]string
}

// newMetadataFilter returns the filter a request's metadata members ask for, or
// nil when they ask for none. A nil *metadataFilter admits every row.
func newMetadataFilter(hasKey string, fields map[string]string) *metadataFilter {
	if hasKey == "" && len(fields) == 0 {
		return nil
	}
	return &metadataFilter{hasKey: hasKey, fields: fields}
}

// admits reports whether issue matches every metadata filter.
func (f *metadataFilter) admits(issue *types.Issue) bool {
	if f == nil {
		return true
	}
	if issue == nil || len(issue.Metadata) == 0 {
		return false
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(issue.Metadata, &object); err != nil || object == nil {
		return false
	}
	if f.hasKey != "" {
		if _, ok := object[f.hasKey]; !ok {
			return false
		}
	}
	for key, want := range f.fields {
		raw, ok := object[key]
		if !ok || !metadataValueEquals(raw, want) {
			return false
		}
	}
	return true
}

// admitsAllRows reports whether every row matches. It is true for a nil filter
// and for no rows, which is how a request without a metadata filter, or an
// empty answer, never takes the fallback a mismatch does.
func (f *metadataFilter) admitsAllRows(rows []*types.IssueWithCounts) bool {
	if f == nil {
		return true
	}
	for _, row := range rows {
		if !f.admitsRow(row) {
			return false
		}
	}
	return true
}

// admitsRow is admits for a listing row.
func (f *metadataFilter) admitsRow(row *types.IssueWithCounts) bool {
	if f == nil {
		return true
	}
	return row != nil && f.admits(row.Issue)
}

// metadataValueEquals reports whether a stored top-level metadata value matches
// the wanted text of a metadata_field filter. See metadataFilter for the rules.
func metadataValueEquals(raw json.RawMessage, want string) bool {
	value := bytes.TrimSpace(raw)
	if len(value) == 0 {
		return false
	}
	switch value[0] {
	case '"':
		var s string
		if err := json.Unmarshal(value, &s); err != nil {
			return false
		}
		return s == want
	case 't', 'f', 'n':
		return string(value) == want
	case '[', '{':
		var got, wanted any
		if json.Unmarshal(value, &got) != nil || json.Unmarshal([]byte(want), &wanted) != nil {
			return false
		}
		return reflect.DeepEqual(got, wanted)
	default:
		if string(value) == want {
			return true
		}
		got, err := strconv.ParseFloat(string(value), 64)
		if err != nil {
			return false
		}
		wanted, err := strconv.ParseFloat(want, 64)
		return err == nil && got == wanted
	}
}

// defaultReadyLimit is the shared ready-work default a nil ReadyRequest.Limit
// means: the server applies it to a request that names no limit, so a ready read
// this client re-filters and pages itself has to apply it too.
//
// It is redeclared rather than imported for defaultListLimit's reason
// (internal/workapi is denied to this package), and
// TestDefaultReadyLimitMatchesTheSharedDefault pins it against workapi's own.
const defaultReadyLimit = 100

// readyByMetadata is the fallback of a listReadyWork request whose answer
// carried a row its metadata filter does not admit: proof the server ignored
// the filter (gastownhall/beads#8991). A request whose rows all match never
// reaches it, so against bd serve it costs nothing.
//
// The operation has no cursor: one request, and its `limit` and has_more are
// the whole page contract. A server that ignores the metadata filter but
// honors the limit answers with a page of rows that do not match and leaves
// the ones that do beyond it, where no second request can reach them. So this
// request goes out unbounded, bounded instead by the client's unlimited-read
// cap and refused past it, as any unlimited read is (unlimited_read.go), and
// without the brief projection (withoutBrief). The rows are filtered here in
// the order the server sent them, and the caller's limit, 0 for every row,
// cuts the page and decides has_more. total is how many rows matched in all,
// which is the exact size of the filtered set this read crossed.
//
// params is the encoder's output; it is copied, not modified.
func (s *Store) readyByMetadata(ctx context.Context, params url.Values, limit int, brief bool, metadata *metadataFilter) (rows []*types.IssueWithCounts, hasMore bool, total int, err error) {
	page := url.Values{}
	for key, values := range withoutBrief(params) {
		page[key] = values
	}
	readCap, err := boundUnlimitedPage(page, true)
	if err != nil {
		return nil, false, 0, err
	}
	var body apigen.ReadyPage
	if err := s.dispatch(ctx, wire.Request{
		Op:     wire.OpListReadyWork,
		Method: http.MethodGet,
		Path:   wire.PathReady,
		Query:  page,
	}, &body); err != nil {
		return nil, false, 0, err
	}
	if err := checkUnlimitedPage(wire.OpListReadyWork, readCap, len(body.Items), body.HasMore); err != nil {
		return nil, false, 0, err
	}
	kept := []*types.IssueWithCounts{}
	for _, row := range wireRows(body.Items, brief) {
		if metadata.admitsRow(row) {
			kept = append(kept, row)
		}
	}
	total = len(kept)
	if limit > 0 && len(kept) > limit {
		return kept[:limit], true, total, nil
	}
	return kept, false, total, nil
}

// metadataProbeKey is a top-level metadata key no issue carries, for asking a
// server whether it applies a metadata filter at all (refuseIgnoredMetadata).
// It is random per process, so no workspace can hold it by design or by
// accident, and it satisfies storage.ValidateMetadataKey, so a server that
// validates keys accepts it.
var metadataProbeKey = "bd_metadata_filter_probe_" + randomProbeSuffix()

func randomProbeSuffix() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on the platforms bd supports; a fixed
		// suffix still names a key no workspace uses.
		return "fallback"
	}
	return hex.EncodeToString(b[:])
}

// MetadataFilterIgnoredError reports a server that answered a count without
// applying the request's metadata filter (gastownhall/beads#8991).
//
// A count cannot be re-filtered the way a listing can: it is a number, and a
// number counted over rows that do not match looks the same as the right one.
// So before trusting a count narrowed by metadata, the client asks the server
// the same count with that filter replaced by one no row can match
// (refuseIgnoredMetadata). A server that applies the filter answers 0; any other
// answer proves it ignored the filter, and the count is refused with this error
// rather than answered. It unwraps to *ErrHTTPUnsupported, so a caller that
// checks errors.As(err, *storage.ErrUnsupported) treats it as any other
// operation the server cannot serve.
type MetadataFilterIgnoredError struct {
	// Op is the role method that was refused, such as "Counter.Count".
	Op string
	// Parameter is the filter the server ignored: "metadata_field" or
	// "has_metadata_key".
	Parameter string
	// ServerURL is the server that ignored it.
	ServerURL string

	unsupported error
}

func (e *MetadataFilterIgnoredError) Error() string {
	return fmt.Sprintf("%s: the server at %s ignores %s, so it would count rows that do not match; "+
		"list the matching rows instead (the listing re-applies the filter)", e.Op, e.ServerURL, e.Parameter)
}

func (e *MetadataFilterIgnoredError) Unwrap() error { return e.unsupported }

// refuseIgnoredMetadata asks the server whether it applies each metadata
// filter params carries, before a count narrowed by it is trusted.
//
// For each filter kind the request uses, it sends the same count with every
// metadata member replaced by that kind alone, naming metadataProbeKey, which no
// row carries. Every other member stays, so the probe is the caller's own
// question with the metadata part made impossible. A server that applies the
// filter answers 0. A server that ignores it answers the count of the rest of
// the predicate: when that is 0, the caller's count is 0 whichever way the
// server treats the filter, so it is trusted; any other answer is refused.
// The two kinds are probed separately because a server could apply one and
// ignore the other.
//
// count dispatches one scalar count of the given parameters. Probes are made
// only when hasKey or fields is set, so a count without a metadata filter costs
// nothing extra.
func (s *Store) refuseIgnoredMetadata(op string, params url.Values, hasKey string, fields map[string]string, count func(url.Values) (int64, error)) error {
	probe := func(parameter string) error {
		q := url.Values{}
		for key, values := range params {
			switch key {
			case "metadata_field", "has_metadata_key", "group_by":
			default:
				q[key] = values
			}
		}
		if parameter == "metadata_field" {
			q.Set("metadata_field", metadataProbeKey+"=probe")
		} else {
			q.Set("has_metadata_key", metadataProbeKey)
		}
		total, err := count(q)
		if err != nil {
			return err
		}
		if total == 0 {
			return nil
		}
		ignored := &MetadataFilterIgnoredError{Op: op, Parameter: parameter, unsupported: s.unsupported(op)}
		if s != nil {
			ignored.ServerURL = s.target.String()
		}
		return ignored
	}
	if len(fields) > 0 {
		if err := probe("metadata_field"); err != nil {
			return err
		}
	}
	if hasKey != "" {
		if err := probe("has_metadata_key"); err != nil {
			return err
		}
	}
	return nil
}
