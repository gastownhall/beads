package wire

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
)

// The BDP bridge's request encoder (v0 bridge piece C2): a v0 Request becomes
// the body of a BDP `call` on `v0/<Request.Op>`. The rule is mechanical and
// reads the embedded spec (bdp_spec.go) for everything it needs:
//
//   - each path parameter, recovered by matching Request.Path against the
//     operation's template, is a string argument, percent-decoded once;
//   - each query parameter is an argument by name: an array of strings when
//     the spec types the parameter as an array, otherwise the one string;
//   - each top-level member of Request.Body's JSON object is an argument by
//     name, with its JSON value verbatim.
//
// Arguments come in that order: path parameters in template order, query
// parameters by name, then body members in the order the body spells them.

// CallArgument is one {name, value} member of a BDP call's arguments.
type CallArgument struct {
	Name  string `json:"name"`
	Value any    `json:"value"`
}

// CallRequest is the body of a BDP `call` (core.lumen#Request), as far as this
// client fills it in.
type CallRequest struct {
	Arguments      []CallArgument `json:"arguments"`
	IdempotencyKey string         `json:"idempotencyKey"`
}

// PackagesPath is where a scope addresses its package members:
// /sys/packages/<binding>/<name>, so a member operation is called at
// /sys/packages/<binding>/<name>/-/call (stdlib.lumen#reflect;
// gastownhall/bdp#727 records that the spec also spells the short form).
const PackagesPath = "sys/packages/"

// AsbuiltCallPrefix is the binding bd's as-built v0 operations are called
// under.
const AsbuiltCallPrefix = PackagesPath + "asbuilt/"

// StdlibCallPrefix is the binding the BDP standard library is called under.
const StdlibCallPrefix = PackagesPath + "stdlib/"

// CallPath is the BDP operation path a v0 operation is called on.
func CallPath(op string) string { return AsbuiltCallPrefix + op }

// BDPChangesPath is the scope's changefeed channel; over BDP, WatchEvents
// follows it.
const BDPChangesPath = "sys/changes"

// BDPChangesPullPath is where `pull` reads the changefeed's events: the
// channel behind BDP's action fence (core.lumen#pull).
const BDPChangesPullPath = BDPChangesPath + "/-/pull"

// NewIdempotencyKey mints a fresh BDP idempotency key: 128 random bits,
// base64url without padding, inside core.lumen#IdempotencyKey's
// ^[A-Za-z0-9_-]{1,256}$.
func NewIdempotencyKey() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// EncodeCall builds the BDP call body for r under the idempotency key key.
func EncodeCall(r Request, key string) (*CallRequest, error) {
	args, err := CallArguments(r)
	if err != nil {
		return nil, err
	}
	return &CallRequest{Arguments: args, IdempotencyKey: key}, nil
}

// CallArguments is r's call arguments, by the rule above.
func CallArguments(r Request) ([]CallArgument, error) {
	so, err := lookupSpecOp(r.Op)
	if err != nil {
		return nil, err
	}
	if r.Method != so.Method {
		return nil, fmt.Errorf("%s: request method %s, spec method %s", r.Op, r.Method, so.Method)
	}
	args := []CallArgument{}
	seen := map[string]bool{}
	add := func(name string, v any) error {
		if seen[name] {
			return fmt.Errorf("%s: argument %q is given twice (a path, query or body name collides)", r.Op, name)
		}
		seen[name] = true
		args = append(args, CallArgument{Name: name, Value: v})
		return nil
	}

	m := so.pathRe.FindStringSubmatch(r.Path)
	if m == nil {
		return nil, fmt.Errorf("%s: path %q does not match the spec template %s", r.Op, r.Path, so.Template)
	}
	for i, name := range so.PathParams {
		v, err := url.PathUnescape(m[i+1])
		if err != nil {
			return nil, fmt.Errorf("%s: path parameter %s: %w", r.Op, name, err)
		}
		if err := add(name, v); err != nil {
			return nil, err
		}
	}

	names := make([]string, 0, len(r.Query))
	for name := range r.Query {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		vals := r.Query[name]
		array, known := so.Query[name]
		if !known {
			return nil, fmt.Errorf("%s: query parameter %q is not in the spec", r.Op, name)
		}
		var v any
		switch {
		case array:
			v = append([]string{}, vals...)
		case len(vals) == 1:
			v = vals[0]
		default:
			return nil, fmt.Errorf("%s: query parameter %q is not an array in the spec but carries %d values", r.Op, name, len(vals))
		}
		if err := add(name, v); err != nil {
			return nil, err
		}
	}

	if r.Body != nil {
		if !so.HasBody {
			return nil, fmt.Errorf("%s: the request carries a body the spec does not declare", r.Op)
		}
		raw, err := json.Marshal(r.Body)
		if err != nil {
			return nil, fmt.Errorf("%s: encoding request body: %w", r.Op, err)
		}
		members, err := objectMembers(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: request body: %w", r.Op, err)
		}
		for _, mem := range members {
			if err := add(mem.Name, mem.Value); err != nil {
				return nil, err
			}
		}
	}
	return args, nil
}

// objectMembers splits a JSON object into its top-level members, in order,
// each value verbatim. A JSON null body has none.
func objectMembers(raw []byte) ([]CallArgument, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, nil
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("not a JSON object; only an object's members can become call arguments")
	}
	var out []CallArgument
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		name, ok := tok.(string)
		if !ok {
			return nil, fmt.Errorf("object key %v is not a string", tok)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		out = append(out, CallArgument{Name: name, Value: v})
	}
	return out, nil
}
