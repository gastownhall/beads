package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// routedListParams is the one list request for req: its filter, its order,
// its page size, and the selector where the service takes one.
func routedListParams(req bdproute.Request) wire.ListParams {
	params := wire.ListParams{Limit: req.Limit}
	// A page after the first carries its cursor and nothing of the query.
	if len(req.Where) > 0 {
		params.Where, _ = json.Marshal(req.Where)
	}
	if len(req.Sort) > 0 {
		params.Sort, _ = json.Marshal(req.Sort)
	}
	if selector := routedListSelector(req); len(selector) > 0 {
		params.Select, _ = json.Marshal(selector)
	}
	params.After = req.After
	params.OldList = req.OldList
	return params
}

// bdpResumable is page with its cursor replaced by the one bd's --cursor
// takes. Since gastownhall/bdp#819 a first answer that has more names a
// channel holding the whole sequence and a cursor just after its items,
// and every later page is a pull of that channel: the next request needs
// the channel and the cursor both, so the cursor bd prints holds both
// (bdproute.EncodeResume). pulled is the channel this page was pulled
// from, or "" for a first answer. A page that names no channel and was
// not pulled is a service's from before #819, whose cursor resumed by
// itself; it is returned as it is. The channel member stays, so the
// service's answer is all still there.
func bdpResumable(page json.RawMessage, pulled string) (json.RawMessage, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(page, &members); err != nil || members == nil {
		return nil, fmt.Errorf("the answer is not a page")
	}
	channel := pulled
	named := false
	if raw, ok := members["channel"]; ok && string(bytes.TrimSpace(raw)) != "null" {
		var ref struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &ref) != nil || ref.ID == "" {
			return nil, fmt.Errorf("the page names a channel that is not a reference: %s", bytes.TrimSpace(raw))
		}
		channel, named = ref.ID, true
	}
	var cursor string
	if raw, ok := members["cursor"]; ok {
		_ = json.Unmarshal(raw, &cursor)
	}
	// A pulled page with no cursor is the end. A first answer that names a
	// channel and no cursor was asked for no items; the channel is read
	// from its start.
	if channel == "" || (cursor == "" && !named) {
		return page, nil
	}
	token, _ := json.Marshal(bdproute.EncodeResume(channel, cursor))
	return bdpSetMembers(page, map[string]json.RawMessage{"cursor": token})
}

// bdpSetMembers is the JSON object obj with the members in set given
// those values, and every other member as obj has it, in obj's order. A
// member of set that obj lacks is added at the end; one whose value is nil
// is left out. So what bd changes in a service's answer is only what it
// names: every printing mode keeps the rest as the service sent it.
func bdpSetMembers(obj json.RawMessage, set map[string]json.RawMessage) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(obj))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, fmt.Errorf("the answer is not a JSON object")
	}
	var out bytes.Buffer
	out.WriteByte('{')
	write := func(key string, raw json.RawMessage) {
		if out.Len() > 1 {
			out.WriteByte(',')
		}
		name, _ := json.Marshal(key)
		out.Write(name)
		out.WriteByte(':')
		out.Write(bytes.TrimSpace(raw))
	}
	done := map[string]bool{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, err
		}
		done[key] = true
		if v, ok := set[key]; ok {
			if v != nil {
				write(key, v)
			}
			continue
		}
		write(key, raw)
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		if !done[k] && set[k] != nil {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		write(k, set[k])
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

// routedListSelector is the selector a list sends: what to leave out of
// each resource, unless bd does that itself, and what to expand.
func routedListSelector(req bdproute.Request) map[string][]string {
	selector := map[string][]string{}
	if len(req.Omit) > 0 && !req.OmitHere {
		selector["omit"] = req.Omit
	}
	if len(req.Expand) > 0 {
		selector["expand"] = req.Expand
	}
	return selector
}

// routedPrintPage prints a page of resources, after leaving out of each
// what the service could not.
func routedPrintPage(mode string, req bdproute.Request, page json.RawMessage) error {
	if req.OmitHere {
		var err error
		if page, err = routedOmit(page, req.Omit); err != nil {
			return bdpLocalError("reading the answer: %v", err)
		}
	}
	if err := bdpPrint(os.Stdout, mode, page, true); err != nil {
		return bdpLocalError("printing the answer: %v", err)
	}
	return nil
}

// routedListCarrierKey is the setting that picks how bd list is sent to a
// BDP service: "primitive", the default, is Core's list. "operation" is a
// trial of the standard library's experimental list operation
// (gastownhall/bdp#804). Either is one request. It is read as
// BD_BDP_LIST_CARRIER too.
const routedListCarrierKey = "bdp.list-carrier"

// routedListOp is the operation's path: where every operation of the
// standard library is called, reflect included.
const routedListOp = wire.StdlibCallPrefix + bdproute.ListOperation

func routedListAsOperation() bool {
	return strings.TrimSpace(config.GetString(routedListCarrierKey)) == "operation"
}

// routedSendListOperation sends a list as the trial's one call. The filter,
// the order, the selector and the page size are its arguments. The reply
// holds the first resources (`initial`) and, only when more remain, a
// reference to a channel that carries the rest.
//
// What prints is a page, as the primitive's answer is: `items` is the
// reply's `initial`, and `channel` is there when the service named one.
func routedSendListOperation(ctx context.Context, conn *httpclient.Conn, mode, serverURL string, req bdproute.Request) error {
	var args []wire.CallArgument
	if len(req.Where) > 0 {
		args = append(args, wire.CallArgument{Name: "where", Value: req.Where})
	}
	if len(req.Sort) > 0 {
		args = append(args, wire.CallArgument{Name: "sort", Value: req.Sort})
	}
	if selector := routedListSelector(req); len(selector) > 0 {
		args = append(args, wire.CallArgument{Name: "select", Value: selector})
	}
	// A limit of 0 would ask for no rows here, so it is sent only when set.
	if req.Limit > 0 {
		args = append(args, wire.CallArgument{Name: "limit", Value: req.Limit})
	}
	called, err := conn.Call(ctx, routedListOp, args)
	if err != nil {
		return bdpLocalError("%v", err)
	}
	if called.Problem != nil {
		return bdpReportProblem(os.Stdout, mode, routedListOp, serverURL, called.Status, called.Problem)
	}
	var outcome struct {
		Value struct {
			Initial json.RawMessage `json:"initial"`
			Channel json.RawMessage `json:"channel"`
		} `json:"value"`
	}
	var initial []byte
	if called.Kind == "success" && json.Unmarshal(called.Outcome, &outcome) == nil {
		initial = bytes.TrimSpace(outcome.Value.Initial)
	}
	if !bytes.HasPrefix(initial, []byte("[")) {
		return bdpLocalError("%s at %s did not answer with its first resources: %s", routedListOp, serverURL, bytes.TrimSpace(called.Outcome))
	}
	var channel struct {
		ID string `json:"id"`
	}
	more := len(outcome.Value.Channel) > 0 && string(bytes.TrimSpace(outcome.Value.Channel)) != "null"
	if more && (json.Unmarshal(outcome.Value.Channel, &channel) != nil || channel.ID == "") {
		return bdpLocalError("%s at %s named a channel that is not a reference: %s", routedListOp, serverURL, outcome.Value.Channel)
	}
	page := append([]byte(`{"items":`), initial...)
	if more {
		page = append(append(page, `,"channel":`...), bytes.TrimSpace(outcome.Value.Channel)...)
	}
	page = append(page, '}')
	if err := routedPrintPage(mode, req, page); err != nil {
		return err
	}
	if more {
		fmt.Fprintf(os.Stderr, "More remain on channel %s, which the service may retire.\n", channel.ID)
	}
	return nil
}

// routedOmit returns page with the members the pointers name left out of
// each of its items. It is what a selector's omit does, done by bd on the
// answer of a service that takes no selector on list. A pointer names a
// member of one resource (/body/notes); nothing else in the page changes,
// and the members that stay keep their order.
func routedOmit(page json.RawMessage, pointers []string) (json.RawMessage, error) {
	drop := map[string]bool{}
	for _, p := range pointers {
		drop["/items/*"+p] = true
	}
	dec := json.NewDecoder(bytes.NewReader(page))
	dec.UseNumber()
	var out bytes.Buffer
	if err := routedCopyValue(dec, &out, "", drop); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("the answer is more than one JSON value")
	}
	return out.Bytes(), nil
}

// routedCopyValue copies the next value of dec to out, leaving out each
// object member whose path is in drop. A path is a JSON Pointer in which
// every array index is written "*".
func routedCopyValue(dec *json.Decoder, out *bytes.Buffer, path string, drop map[string]bool) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return routedWriteScalar(out, tok)
	}
	out.WriteString(delim.String())
	first := true
	for dec.More() {
		at := path + "/*"
		if delim == '{' {
			key, err := dec.Token()
			if err != nil {
				return err
			}
			name, _ := key.(string)
			at = path + "/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(name)
			if drop[at] {
				var skipped json.RawMessage
				if err := dec.Decode(&skipped); err != nil {
					return err
				}
				continue
			}
			if !first {
				out.WriteByte(',')
			}
			if err := routedWriteScalar(out, name); err != nil {
				return err
			}
			out.WriteByte(':')
		} else if !first {
			out.WriteByte(',')
		}
		first = false
		if err := routedCopyValue(dec, out, at, drop); err != nil {
			return err
		}
	}
	end, err := dec.Token()
	if err != nil {
		return err
	}
	out.WriteString(end.(json.Delim).String())
	return nil
}

// routedWriteScalar writes one scalar as JSON, a string as the service
// spelled its characters (no HTML escaping).
func routedWriteScalar(out *bytes.Buffer, v any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	out.Write(bytes.TrimRight(buf.Bytes(), "\n"))
	return nil
}
