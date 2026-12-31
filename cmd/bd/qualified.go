package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// A qualified operand controls the service. A typed reference only controls
// the scope field in an argument. Never parse arbitrary strings this way.
func splitQualified(s string) (name, local string, err error) {
	if !strings.HasPrefix(s, "//") {
		return "", s, nil
	}
	name, local, ok := strings.Cut(s[2:], "/")
	if !ok || !isRemoteName(name) || local == "" || strings.HasPrefix(local, "/") {
		return "", "", fmt.Errorf("expected //NAME/ID or //NAME/ID@REV")
	}
	id, rev, pinned := strings.Cut(local, "@")
	if pinned && (rev == "" || strings.ContainsAny(rev, "@/")) {
		return "", "", fmt.Errorf("invalid qualified revision")
	}
	parts := strings.Split(id, "/")
	if pinned {
		parts = append(parts, rev)
	}
	for _, part := range parts {
		decoded, err := url.PathUnescape(part)
		if err != nil || decoded == "" || decoded == "." || decoded == ".." ||
			strings.ContainsAny(decoded, `/@\`) || strings.IndexFunc(decoded, unicode.IsControl) >= 0 {
			return "", "", fmt.Errorf("invalid qualified path segment")
		}
	}
	return name, local, nil
}

func typedReference(t json.RawMessage, s string) (wire.Ref, error) {
	name, local, err := splitQualified(s)
	if err != nil {
		return wire.Ref{}, err
	}
	ref, err := wire.ParseRef(local)
	if err != nil {
		return wire.Ref{}, err
	}
	var limits struct {
		LocalOnly bool `json:"localOnly"`
		Pinned    bool `json:"pinned"`
	}
	if err := json.Unmarshal(t, &limits); err != nil {
		return wire.Ref{}, err
	}
	if limits.Pinned && !ref.Pinned() {
		return wire.Ref{}, fmt.Errorf("reference requires a pinned revision")
	}
	if name == "" {
		return ref, nil
	}
	if limits.LocalOnly {
		return wire.Ref{}, fmt.Errorf("reference requires a local id")
	}
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return wire.Ref{}, err
	}
	entry, ok := r.Remotes[name]
	if !ok {
		return wire.Ref{}, fmt.Errorf("unknown remote %q", name)
	}
	target, err := remoteEndpoint(entry)
	if err != nil {
		return wire.Ref{}, err
	}
	ref.Scope = target.BaseURL.String()
	return ref, nil
}

type qualifiedRead struct {
	name string
	ref  wire.Ref
}

var qualifiedReads []qualifiedRead
var qualifiedGet bool

// Inspect the entire operand list before resolving a service or permitting
// a mutation. Only relative operands consult ambient selection.
func planQualified(cmd *cobra.Command, args []string, r *config.PersonalRemotes, path string) (string, error) {
	switch path {
	case "show", "update", "close", "delete", "bdp get", "bdp revisions", "bdp put", "bdp update", "bdp delete":
	default:
		return "", nil
	}
	hasQualified := false
	for _, arg := range args {
		if strings.HasPrefix(arg, "//") {
			hasQualified = true
		}
	}
	if !hasQualified {
		return "", nil
	}
	if path == "delete" && cmd.Flags().Changed("from-file") {
		return "", fmt.Errorf("use positional IDs only with a qualified delete")
	}
	if hasLocalSelector(cmd) || cmd.Flags().Changed("id") {
		return "", fmt.Errorf("qualified operands cannot be combined with a local selector, --scope or literal --id")
	}
	flags := cmd.Root().PersistentFlags()
	explicit, _ := flags.GetString("remote")
	var first string
	var reads []qualifiedRead
	stripped := make([]string, len(args))
	for i, arg := range args {
		name, local, err := splitQualified(arg)
		if err != nil {
			return "", err
		}
		if flags.Changed("remote") {
			if name != "" && name != explicit {
				return "", fmt.Errorf("qualified operand conflicts with --remote")
			}
			name = explicit
		} else if name == "" {
			name, _, err = ambientRemote(r)
			if err != nil {
				return "", err
			}
			if name == "" && path != "show" {
				return "", fmt.Errorf("relative operand has no named destination")
			}
		}
		if name != "" {
			entry, ok := r.Remotes[name]
			if !ok {
				return "", fmt.Errorf("unknown remote %q", name)
			}
			if _, err := remoteEndpoint(entry); err != nil {
				return "", err
			}
		}
		ref, err := wire.ParseRef(local)
		if err != nil {
			return "", err
		}
		if path != "show" && path != "bdp get" && ref.Pinned() {
			return "", fmt.Errorf("a revision selector is unsupported for %s", path)
		}
		if (path == "update" || path == "close" || path == "delete") && wire.IsPathID(ref.ID) {
			return "", fmt.Errorf("use a BDP resource command for a path ID")
		}
		if i == 0 {
			first = name
		} else if first != name && path != "show" {
			return "", fmt.Errorf("a mutation must target a single remote")
		}
		stripped[i] = ref.String()
		reads = append(reads, qualifiedRead{name, ref})
	}
	if path == "show" {
		for _, flag := range []string{"watch", "as-of", "current", "thread", "refs", "children", "short", "long", "include-dependents", "include-comments", "head", "comments-tail", "brief-deps", "local-time"} {
			if cmd.Flags().Changed(flag) {
				return "", fmt.Errorf("--%s is unsupported for qualified reads", flag)
			}
		}
		qualifiedReads = reads
	} else {
		qualifiedGet = path == "bdp get"
		copy(args, stripped)
	}
	return first, nil
}

func runQualifiedShow() error {
	var output []json.RawMessage
	for _, read := range qualifiedReads {
		// Resolve afresh so first-use pins saved for earlier operands survive.
		selectedLogin.Store(nil)
		var target httpclient.Target
		var err error
		if read.name != "" {
			r, e := config.LoadPersonalRemotes()
			if e != nil {
				return HandleErrorRespectJSON("%v", e)
			}
			target, err = resolveNamedRemote(r, read.name)
			if err != nil {
				return err
			}
		} else {
			dir := resolveInitBeadsDir()
			if dir == "" {
				return HandleErrorRespectJSON("a relative operand needs a selected service")
			}
			target, err = httpclient.LoadTarget(dir)
			if err != nil {
				return HandleErrorRespectJSON("a relative operand needs a selected service")
			}
		}
		raw, e := readQualified(target, read.ref)
		if e != nil {
			return HandleErrorRespectJSON("%v", e)
		}
		output = append(output, raw)
	}
	if jsonOutput {
		return outputJSON(output)
	}
	for _, raw := range output {
		if err := printCallJSON(raw); err != nil {
			return err
		}
	}
	return nil
}

func readQualified(t httpclient.Target, ref wire.Ref) (json.RawMessage, error) {
	ctx := getRootContext()
	primitive := wire.IsPathID(ref.ID) || ref.Pinned() || t.V0NotOffered
	if primitive {
		if t.Protocol != "bdp" {
			return nil, fmt.Errorf("path IDs and revisions require BDP")
		}
		t.V0NotOffered = false
	}
	conn, err := httpclient.Dial(t, httpclient.DialOptions{UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix})
	if err != nil {
		return nil, err
	}
	if primitive {
		res, err := conn.GetRef(ctx, ref)
		if err != nil {
			return nil, err
		}
		if res.Representation == nil {
			return nil, fmt.Errorf("no resource at %s (HTTP %d)", ref, res.Status)
		}
		return checkedRemoteReply(res.Representation, ref, true)
	}
	path, err := wire.IssuePath(ref.ID)
	if err != nil {
		return nil, err
	}
	if err = conn.Preflight(ctx, wire.OpGetIssue); err != nil {
		return nil, err
	}
	var out json.RawMessage
	err = conn.Do(ctx, wire.Request{Op: wire.OpGetIssue, Method: http.MethodGet, Path: path, IssueID: ref.ID}, &out)
	if err != nil {
		return nil, err
	}
	return checkedRemoteReply(out, ref, false)
}

// A successful status alone cannot establish which resource was returned.
// Never emit mismatched payloads or retry a pinned request at current.
func checkedRemoteReply(raw json.RawMessage, want wire.Ref, envelope bool) (json.RawMessage, error) {
	var got wire.Ref
	if envelope {
		var rep struct{ ID wire.Ref }
		if json.Unmarshal(raw, &rep) == nil {
			got = rep.ID
		}
	} else {
		var issue struct{ ID string }
		if json.Unmarshal(raw, &issue) == nil {
			got.ID = issue.ID
		}
	}
	if got.ID == "" || got.ID != want.ID || (want.Pinned() && got.Rev != want.Rev) {
		return nil, fmt.Errorf("remote response does not match the requested ID and revision")
	}
	return raw, nil
}
