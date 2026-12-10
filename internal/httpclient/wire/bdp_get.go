package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Path ids (gastownhall/beads#8715). A BDP resource is named by an id that
// is a slash-delimited path (core.lumen#PathString), such as
// `issues/team-a/bd-42`. bd IDs never contain `/`, so a selector that does is
// a path id: it is used exactly as given, never resolved as a bd ID, and
// read with BDP `get` on GET {base}/{id}.

// IsPathID reports whether selector is a path id rather than a bd ID.
func IsPathID(selector string) bool { return strings.Contains(selector, "/") }

// ParsePathID checks a path id and returns it unchanged. A leading or
// trailing `/`, an empty segment, a `.` or `..` segment, a bare `-` segment
// (BDP's action fence) and a malformed percent-escape are selector errors,
// never repaired.
func ParsePathID(id string) (string, error) {
	if strings.HasPrefix(id, "/") || strings.HasSuffix(id, "/") {
		return "", fmt.Errorf("path id %q has a leading or trailing \"/\"", id)
	}
	if strings.ContainsAny(id, "?#") {
		return "", fmt.Errorf("path id %q has a query or fragment; a path id is segments only", id)
	}
	for _, seg := range strings.Split(id, "/") {
		switch seg {
		case "":
			return "", fmt.Errorf("path id %q has an empty segment", id)
		case ".", "..":
			return "", fmt.Errorf("path id %q has a %q segment", id, seg)
		case "-":
			return "", fmt.Errorf("path id %q has a bare \"-\" segment, which BDP reserves as its action fence", id)
		}
		if err := checkEscapes(seg); err != nil {
			return "", fmt.Errorf("path id %q: %w", id, err)
		}
	}
	return id, nil
}

// checkEscapes refuses a path segment holding a "%" that does not start a
// percent-escape. A path id and an operation path are sent as written, and
// core.lumen#PathString has a literal "%" spelled %25, so 50%-done is a
// typo for 50%25-done, not a name: sent as given it would not even reach the
// resource (url.URL.JoinPath drops a path that does not unescape and leaves
// the scope's base, see Client.resolve).
func checkEscapes(seg string) error {
	if _, err := url.PathUnescape(seg); err != nil {
		return fmt.Errorf("segment %q has a %q that does not start a percent-escape (write a literal %% as %%25)", seg, "%")
	}
	return nil
}

// idPath is the URL path that names the resource id: the id, checked as
// ParsePathID checks it, with each literal "%" spelled "%25". An id is a
// string, not an encoded path, so its "%" is a percent sign: without this
// the id a%2Fb would be read by the service as a/b, another resource.
//
// ParsePathID still refuses a "%" that does not start an escape. That rule
// was written when an id was sent as written; with this spelling such an id
// would reach its resource, so the two are not reconciled yet: an id holding
// a stray "%" cannot be addressed, and the refusal's advice (write %25)
// names another id. Operation paths are sent as written and the rule is
// right for them.
func idPath(id string) (string, error) {
	path, err := ParsePathID(id)
	if err != nil {
		return "", err
	}
	return strings.ReplaceAll(path, "%", "%25"), nil
}

// GetResult is the service's answer to a BDP `get`: the representation on a
// 2xx, otherwise the Problem it answered with.
type GetResult struct {
	Status         int
	Representation json.RawMessage
	Problem        json.RawMessage
}

// ErrGetNotJSON reports a 2xx `get` answer that is not a JSON object.
var ErrGetNotJSON = errors.New("the BDP service answered get with something that is not a representation")

// Get reads the resource at path id id with BDP `get`: GET {base}/{id}. Any
// answer the service gives is a GetResult; an error is returned only when no
// answer could be read. It is meaningful only for a ProtocolBDP client.
func (c *Client) Get(ctx context.Context, id string) (*GetResult, error) {
	res, err := c.get(ctx, Ref{ID: id}, nil)
	return res, c.relabel(err)
}

// ErrGetNotPinned reports a 2xx answer to a pinned `get` whose
// representation does not carry the pinned revision as its resolved one
// (`id.rev`): the service answered some other revision, or would not say
// which, so the answer is not the one asked for.
var ErrGetNotPinned = errors.New("the BDP service did not answer the pinned revision")

// GetRef reads ref with BDP `get`: GET {base}/{id}, adding ?revision=REV
// when ref is pinned (core.lumen#get). A pinned read is checked: its
// representation must name the pinned revision, or the answer is
// ErrGetNotPinned rather than a representation of another revision.
func (c *Client) GetRef(ctx context.Context, ref Ref) (*GetResult, error) {
	res, err := c.get(ctx, ref, nil)
	return res, c.relabel(err)
}

// GetSelect is GetRef with a selector (core.lumen#selector), sent as the
// `select` query parameter, its JSON verbatim, when it is not empty.
func (c *Client) GetSelect(ctx context.Context, ref Ref, sel json.RawMessage) (*GetResult, error) {
	res, err := c.get(ctx, ref, sel)
	return res, c.relabel(err)
}

func (c *Client) get(ctx context.Context, ref Ref, sel json.RawMessage) (*GetResult, error) {
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("get %s: the client speaks %s, not %s", ref, c.Protocol(), ProtocolBDP)
	}
	id, err := idPath(ref.ID)
	if err != nil {
		return nil, err
	}
	var query url.Values
	if ref.Pinned() {
		query = url.Values{"revision": {ref.Rev}}
	}
	if len(sel) > 0 {
		if query == nil {
			query = url.Values{}
		}
		query.Set("select", string(sel))
	}
	var r Request
	r.Op = "get"
	r.Method = http.MethodGet
	r.Path = id
	r.Query = query
	r.Idempotent = true
	u, err := c.resolve(id, query)
	if err != nil {
		return nil, fmt.Errorf("get %s: %w", ref, err)
	}
	res, err := c.roundTrip(ctx, r, u, nil)
	if err != nil {
		return nil, err
	}
	if res.status == http.StatusUnauthorized && c.creds != nil {
		retry, err := c.creds.Refresh(ctx)
		if err != nil {
			return nil, fmt.Errorf("get %s: refreshing the credential for the %s at %s: %w", ref, bdpServer, c.base.Redacted(), err)
		}
		if retry {
			if res, err = c.roundTrip(ctx, r, u, nil); err != nil {
				return nil, err
			}
		}
	}
	out := &GetResult{Status: res.status}
	body := bytes.TrimSpace(res.body)
	if res.status >= 200 && res.status < 300 {
		if !bytes.HasPrefix(body, []byte("{")) || !json.Valid(body) {
			return nil, fmt.Errorf("get %s: %w (status %d)", ref, ErrGetNotJSON, res.status)
		}
		if ref.Pinned() {
			var rep struct {
				ID struct {
					Rev string `json:"rev"`
				} `json:"id"`
			}
			_ = json.Unmarshal(body, &rep)
			switch rep.ID.Rev {
			case ref.Rev:
			case "":
				return nil, fmt.Errorf("get %s: %w: its answer names no revision", ref, ErrGetNotPinned)
			default:
				return nil, fmt.Errorf("get %s: %w: it answered revision %q", ref, ErrGetNotPinned, rep.ID.Rev)
			}
		}
		out.Representation = json.RawMessage(body)
		return out, nil
	}
	if json.Valid(body) && len(body) > 0 {
		out.Problem = json.RawMessage(body)
	} else {
		quoted, _ := json.Marshal(string(body))
		out.Problem = json.RawMessage(`{"status":` + fmt.Sprint(res.status) + `,"detail":` + string(quoted) + `}`)
	}
	return out, nil
}
