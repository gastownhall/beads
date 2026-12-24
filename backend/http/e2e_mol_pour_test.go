//go:build cgo

package bdhttp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/types"
)

const pourE2EFormula = `formula = "e2e-pour"
version = 1
type = "workflow"

[vars.component]
required = true

[vars.owner]
default = "sam"

[[steps]]
id = "build"
title = "Build {{component}}"
description = "Build {{component}} from a clean checkout."
priority = 0
labels = ["ci", "part:{{component}}"]
assignee = "{{owner}}"
metadata = { part = "{{component}}" }

[[steps]]
id = "sign"
title = "Sign off {{component}}"
needs = ["build"]
[steps.gate]
type = "human"
await_id = "sign-{{component}}"
timeout = "24h"

[[steps]]
id = "fanout"
title = "Fan out"

[[steps]]
id = "join"
title = "Join"
needs = ["fanout"]
waits_for = "all-children"
`

// TestE2E_MoleculePourOverHTTP drives `bd mol pour` through the real bd
// binary and HTTP client against an in-process bd serve, and reads what it
// wrote from the server's store (GH#8916). A proxy between them stands in for
// an older server, a failing network and a concurrent writer.
func TestE2E_MoleculePourOverHTTP(t *testing.T) {
	skipUnlessEmbeddedDolt(t)
	bin := buildBD(t)
	addr, server := startE2EServerWithStore(t, e2eProjectID, e2eDatabase)
	proxy, proxyAddr := startPourProxy(t, addr)
	workspace := t.TempDir()
	ctx := context.Background()

	bd := func(args ...string) bdResult {
		t.Helper()
		return runBD(t, bin, workspace, nil, append([]string{"--actor", "alice"}, args...)...)
	}
	if r := bd(e2eConnect(proxyAddr, "--expect-project-id", e2eProjectID, "--json")...); r.code != 0 {
		t.Fatalf("bd connect: exit %d: %s%s", r.code, r.stdout, r.stderr)
	}
	formula := func(name, content string) {
		t.Helper()
		dir := filepath.Join(workspace, ".beads", "formulas")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".formula.toml"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	formula("e2e-pour", pourE2EFormula)

	// pour runs a pour that must succeed, in one batch-apply request.
	pour := func(t *testing.T, args ...string) pourOutput {
		t.Helper()
		proxy.reset()
		r := bd(append([]string{"mol", "pour", "--json"}, args...)...)
		if r.code != 0 {
			t.Fatalf("bd mol pour %v: exit %d: %s%s", args, r.code, r.stdout, r.stderr)
		}
		if n := proxy.applies(); n != 1 {
			t.Fatalf("bd mol pour %v sent %d batch-apply requests, want 1", args, n)
		}
		var out pourOutput
		if err := json.Unmarshal([]byte(strings.TrimSpace(r.stdout)), &out); err != nil {
			t.Fatalf("parse pour output: %v\n%s", err, r.stdout)
		}
		return out
	}
	// writesNothing runs a pour that must leave the server's store as it was:
	// no commit, no working-set change, no config or wisp row.
	writesNothing := func(t *testing.T, wantExit int, args ...string) bdResult {
		t.Helper()
		before := pourStoreState(t, server)
		ids := pourIssueIDs(t, server)
		proxy.reset()
		r := bd(append([]string{"mol", "pour", "--json"}, args...)...)
		if r.code != wantExit {
			t.Fatalf("bd mol pour %v: exit %d, want %d: %s%s", args, r.code, wantExit, r.stdout, r.stderr)
		}
		if d := frontDoorStoreDiff(before, pourStoreState(t, server)); d != "" {
			t.Errorf("bd mol pour %v wrote the server's store: %s", args, d)
		}
		if after := pourIssueIDs(t, server); !slices.Equal(ids, after) {
			t.Errorf("bd mol pour %v changed the issues from %v to %v", args, ids, after)
		}
		return r
	}
	// says checks a failed pour's output, and whether it calls the outcome
	// unknown.
	says := func(t *testing.T, r bdResult, want string, unknown bool) {
		t.Helper()
		out := r.stdout + r.stderr
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q: %s", want, out)
		}
		if got := strings.Contains(out, "outcome is unknown"); got != unknown {
			t.Errorf("says outcome unknown = %v, want %v: %s", got, unknown, out)
		}
	}
	// servedMolID is the served molecule id shape.
	servedMolID := regexp.MustCompile(`^e2e-mol-[0-9a-z]{8}$`)

	t.Run("formula graph and state", func(t *testing.T) {
		before := pourIssueIDs(t, server)
		out := pour(t, "e2e-pour", "--var", "component=api", "--assignee", "lead")
		poured := newIDs(before, pourIssueIDs(t, server))
		mapped := make([]string, 0, len(out.IDMapping))
		for _, id := range out.IDMapping {
			mapped = append(mapped, id)
		}
		slices.Sort(mapped)
		if !slices.Equal(mapped, poured) {
			t.Fatalf("id_mapping names %v, the server gained %v", mapped, poured)
		}
		if out.Created != len(poured) || out.Phase != "liquid" || out.NewEpicID != out.IDMapping["e2e-pour"] {
			t.Errorf("output = %+v", out)
		}
		for old, id := range out.IDMapping {
			if !servedMolID.MatchString(id) {
				t.Errorf("%s minted %q, want %s", old, id, servedMolID)
			}
			issue, err := server.GetIssue(ctx, id)
			if err != nil {
				t.Fatalf("server GetIssue(%s): %v", id, err)
			}
			if issue.Status != types.StatusOpen || issue.Ephemeral || issue.CreatedBy != "alice" || issue.CreatedAt.IsZero() {
				t.Errorf("%s: status %q ephemeral %v created_by %q created_at %v", id, issue.Status, issue.Ephemeral, issue.CreatedBy, issue.CreatedAt)
			}
		}

		gotIssues, gotEdges := pourGraph(t, server, poured)
		wantIssues := []string{
			`"Build api" task p0 assignee="sam" labels=[ci part:api] metadata={"part":"api"} description="Build api from a clean checkout."`,
			`"Fan out" task p2 assignee="" labels=[] metadata={} description=""`,
			`"Gate: human sign-api" gate p2 assignee="" labels=[] metadata={} description="Async gate for step sign" gate=human/sign-api/24h0m0s`,
			`"Join" task p2 assignee="" labels=[gate:all-children] metadata={} description=""`,
			`"Sign off api" task p2 assignee="" labels=[] metadata={} description=""`,
			`"e2e-pour" molecule p2 assignee="lead" labels=[] metadata={} description=""`,
		}
		if !slices.Equal(gotIssues, wantIssues) {
			t.Errorf("poured issues:\n%s\nwant:\n%s", strings.Join(gotIssues, "\n"), strings.Join(wantIssues, "\n"))
		}
		wantEdges := []string{
			`"Build api" parent-child "e2e-pour" {}`,
			`"Fan out" parent-child "e2e-pour" {}`,
			`"Gate: human sign-api" parent-child "e2e-pour" {}`,
			`"Join" parent-child "e2e-pour" {}`,
			`"Join" waits-for "Fan out" {"also_blocks":true,"gate":"all-children"}`,
			`"Sign off api" blocks "Build api" {}`,
			`"Sign off api" blocks "Gate: human sign-api" {}`,
			`"Sign off api" parent-child "e2e-pour" {}`,
		}
		if !slices.Equal(gotEdges, wantEdges) {
			t.Errorf("poured edges:\n%s\nwant:\n%s", strings.Join(gotEdges, "\n"), strings.Join(wantEdges, "\n"))
		}
	})

	// The served graph is the one a local pour of the same formula builds.
	t.Run("parity with a local pour", func(t *testing.T) {
		local := t.TempDir()
		localBD := func(args ...string) string {
			t.Helper()
			r := runBD(t, bin, local, nil, append([]string{"--actor", "alice"}, args...)...)
			if r.code != 0 {
				t.Fatalf("local bd %v: exit %d: %s%s", args, r.code, r.stdout, r.stderr)
			}
			return r.stdout
		}
		localBD("init", "--prefix", "e2e", "--skip-hooks", "--skip-agents", "--quiet")
		dir := filepath.Join(local, ".beads", "formulas")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "e2e-pour.formula.toml"), []byte(pourE2EFormula), 0o644); err != nil {
			t.Fatal(err)
		}
		args := []string{"mol", "pour", "e2e-pour", "--var", "component=api", "--assignee", "lead", "--json"}
		var localOut pourOutput
		if err := json.Unmarshal([]byte(strings.TrimSpace(localBD(args...))), &localOut); err != nil {
			t.Fatal(err)
		}
		served := pour(t, args[2:len(args)-1]...)
		want := exportedMolecule(t, localBD("export"), localOut)
		got := exportedMolecule(t, bd("export").stdout, served)
		if len(want) != 6 || !strings.Contains(strings.Join(want, "\n"), "parent-child") || !slices.Equal(got, want) {
			t.Errorf("served pour:\n%s\nlocal pour:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	})

	// A persisted proto is loaded over the wire, and --attach joins the same
	// request, whatever its bond type.
	for _, proto := range []struct{ id, title string }{
		{"e2e-proto", "Proto"}, {"e2e-extra", "Extra"}, {"e2e-more", "More"},
	} {
		plantProto(t, server, proto.id, proto.title)
	}
	for bondType, edge := range map[string]types.DependencyType{
		types.BondTypeSequential:  types.DepBlocks,
		types.BondTypeParallel:    types.DepParentChild,
		types.BondTypeConditional: types.DepConditionalBlocks,
	} {
		t.Run("persisted proto with "+bondType+" attachments", func(t *testing.T) {
			before := pourIssueIDs(t, server)
			out := pour(t, "e2e-proto", "--var", "component=api",
				"--attach", "e2e-extra", "--attach", "e2e-more", "--attach-type", bondType)
			poured := newIDs(before, pourIssueIDs(t, server))
			if out.Created != 2 || out.Attached != 4 || len(poured) != 6 {
				t.Fatalf("created %d, attached %d, server gained %v; want 2, 4 and six", out.Created, out.Attached, poured)
			}
			if !servedMolID.MatchString(out.NewEpicID) || out.NewEpicID != out.IDMapping["e2e-proto"] {
				t.Errorf("new_epic_id = %q, mapping %v", out.NewEpicID, out.IDMapping)
			}
			for _, id := range poured {
				molecule := id == out.IDMapping["e2e-proto"] || id == out.IDMapping["e2e-proto.1"]
				if servedMolID.MatchString(id) != molecule {
					t.Errorf("%s: only the molecule's own ids carry the mol infix", id)
				}
			}
			_, gotEdges := pourGraph(t, server, poured)
			wantEdges := []string{
				`"Extra api" ` + string(edge) + ` "Proto api" {}`,
				`"Extra step api" parent-child "Extra api" {}`,
				`"More api" ` + string(edge) + ` "Proto api" {}`,
				`"More step api" parent-child "More api" {}`,
				`"Proto step api" parent-child "Proto api" {}`,
			}
			if !slices.Equal(gotEdges, wantEdges) {
				t.Errorf("poured edges:\n%s\nwant:\n%s", strings.Join(gotEdges, "\n"), strings.Join(wantEdges, "\n"))
			}
		})
	}

	t.Run("dry run and input errors write nothing", func(t *testing.T) {
		writesNothing(t, 0, "e2e-pour", "--var", "component=api", "--dry-run")
		says(t, writesNothing(t, 1, "e2e-pour"), "missing required variables: component", false)
		says(t, writesNothing(t, 1, "e2e-pour", "--var", "component=api", "--var", "typo=1"), "unknown variables: typo", false)
		says(t, writesNothing(t, 1, "e2e-pour", "--var", "component=api", "--attach", "e2e-absent"), "resolving attachment ID e2e-absent", false)
		if n := proxy.applies(); n != 0 {
			t.Errorf("sent %d batch-apply requests, want none", n)
		}
	})

	t.Run("counter ids refuse the pour and its preview", func(t *testing.T) {
		if err := server.SetConfig(ctx, "issue_id_mode", "counter"); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := server.SetConfig(ctx, "issue_id_mode", "hash"); err != nil {
				t.Fatal(err)
			}
		}()
		for _, extra := range [][]string{nil, {"--dry-run"}} {
			args := append([]string{"e2e-pour", "--var", "component=api"}, extra...)
			says(t, writesNothing(t, 1, args...), "issue_id_mode=counter", false)
			if n := proxy.applies(); n != 0 {
				t.Errorf("sent %d batch-apply requests, want none", n)
			}
		}
	})

	t.Run("a failed preflight read is not an unknown outcome", func(t *testing.T) {
		proxy.set(func(f *pourFaults) { f.failSettings = true })
		defer proxy.set(func(f *pourFaults) { f.failSettings = false })
		says(t, writesNothing(t, 1, "e2e-pour", "--var", "component=api"), "reading issue_id_mode", false)
		if n := proxy.applies(); n != 0 {
			t.Errorf("sent %d batch-apply requests, want none", n)
		}
	})

	t.Run("a server without gate support", func(t *testing.T) {
		proxy.set(func(f *pourFaults) { f.withoutCapability = "issues.create.gates" })
		defer proxy.set(func(f *pourFaults) { f.withoutCapability = "" })
		says(t, writesNothing(t, 1, "e2e-pour", "--var", "component=api"), `"issues.create.gates"`, false)
		if n := proxy.applies(); n != 0 {
			t.Errorf("sent %d batch-apply requests, want none", n)
		}
	})

	// 40 chained steps are 41 creates and 79 edges: past the 100 items of a
	// server without issues.batchApplyLarge, and within the 1000 of one with.
	formula("e2e-chain", chainFormula("e2e-chain", 40))
	t.Run("a server limited to 100 items", func(t *testing.T) {
		proxy.set(func(f *pourFaults) { f.withoutCapability = "issues.batchApplyLarge" })
		defer proxy.set(func(f *pourFaults) { f.withoutCapability = "" })
		says(t, writesNothing(t, 1, "e2e-chain"), `"issues.batchApplyLarge"`, false)
		if n := proxy.applies(); n != 0 {
			t.Errorf("sent %d batch-apply requests, want none", n)
		}
	})
	t.Run("more than 100 items", func(t *testing.T) {
		before := pourIssueIDs(t, server)
		out := pour(t, "e2e-chain")
		poured := newIDs(before, pourIssueIDs(t, server))
		_, gotEdges := pourGraph(t, server, poured)
		if out.Created != 41 || len(poured) != 41 || len(gotEdges) != 79 {
			t.Errorf("created %d, server gained %d issues and %d edges; want 41, 41 and 79", out.Created, len(poured), len(gotEdges))
		}
	})
	formula("e2e-huge", chainFormula("e2e-huge", 400))
	t.Run("more than 1000 items", func(t *testing.T) {
		says(t, writesNothing(t, 1, "e2e-huge"), "the limit is 1000 per request", false)
		if n := proxy.applies(); n != 0 {
			t.Errorf("sent %d batch-apply requests, want none", n)
		}
	})

	// Another writer takes one of the named ids between the naming and the
	// apply: the whole request is refused.
	t.Run("a taken id refuses the whole pour", func(t *testing.T) {
		var taken string
		proxy.set(func(f *pourFaults) {
			f.beforeApply = func(body []byte) {
				ids := namedIDs(t, body)
				if len(ids) < 2 {
					t.Errorf("request names ids %v, want the molecule's", ids)
					return
				}
				// Not the first item, so the refusal comes after creates the
				// server has already run.
				taken = ids[len(ids)-1]
				other := &types.Issue{ID: taken, Title: "someone else's", IssueType: types.TypeTask, Status: types.StatusOpen}
				if err := server.CreateIssue(ctx, other, "bob"); err != nil {
					t.Errorf("plant %s: %v", taken, err)
				}
			}
		})
		defer proxy.set(func(f *pourFaults) { f.beforeApply = nil })
		before := pourIssueIDs(t, server)
		proxy.reset()
		r := bd("mol", "pour", "e2e-pour", "--var", "component=api", "--json")
		if r.code != 1 {
			t.Fatalf("exit %d, want 1: %s%s", r.code, r.stdout, r.stderr)
		}
		says(t, r, "already_exists", false)
		says(t, r, "nothing was written", false)
		if gained := newIDs(before, pourIssueIDs(t, server)); !slices.Equal(gained, []string{taken}) {
			t.Errorf("server gained %v, want only the planted %s", gained, taken)
		}
		other, err := server.GetIssue(ctx, taken)
		if err != nil || other.Title != "someone else's" {
			t.Errorf("planted issue = %+v, %v; want it untouched", other, err)
		}
	})

	// A failure after the request left proves nothing either way.
	t.Run("a request that never arrived", func(t *testing.T) {
		proxy.set(func(f *pourFaults) { f.apply = applyNotForwarded })
		defer proxy.set(func(f *pourFaults) { f.apply = applyForwarded })
		says(t, writesNothing(t, 1, "e2e-pour", "--var", "component=api"), "outcome is unknown", true)
	})
	t.Run("a lost answer after the commit", func(t *testing.T) {
		proxy.set(func(f *pourFaults) { f.apply = applyAnswerLost })
		defer proxy.set(func(f *pourFaults) { f.apply = applyForwarded })
		before := pourIssueIDs(t, server)
		proxy.reset()
		r := bd("mol", "pour", "e2e-pour", "--var", "component=api", "--json")
		if r.code != 1 {
			t.Fatalf("exit %d, want 1: %s%s", r.code, r.stdout, r.stderr)
		}
		says(t, r, "outcome is unknown", true)
		if n := proxy.applies(); n != 1 {
			t.Errorf("sent %d batch-apply requests, want 1: a pour must not be retried", n)
		}
		poured := newIDs(before, pourIssueIDs(t, server))
		if _, gotEdges := pourGraph(t, server, poured); len(poured) != 6 || len(gotEdges) != 8 {
			t.Errorf("server gained %d issues and %d edges, want the whole molecule: 6 and 8", len(poured), len(gotEdges))
		}
	})
}

type pourOutput struct {
	NewEpicID string            `json:"new_epic_id"`
	IDMapping map[string]string `json:"id_mapping"`
	Created   int               `json:"created"`
	Attached  int               `json:"attached"`
	Phase     string            `json:"phase"`
}

// exportedMolecule renders a pour's `bd export` rows, one line an issue, with
// ids replaced by titles and without what says who ran it and when: ids,
// timestamps and created_by (a local pour leaves it empty).
func exportedMolecule(t *testing.T, export string, out pourOutput) []string {
	t.Helper()
	poured := map[string]bool{}
	for _, id := range out.IDMapping {
		poured[id] = true
	}
	titles := map[string]string{}
	var rows []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(export), "\n") {
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("export line %q: %v", line, err)
		}
		if id, _ := row["id"].(string); poured[id] {
			titles[id], _ = row["title"].(string)
			rows = append(rows, row)
		}
	}
	var lines []string
	for _, row := range rows {
		for _, volatile := range []string{"id", "created_at", "updated_at", "created_by"} {
			delete(row, volatile)
		}
		deps, _ := row["dependencies"].([]any)
		var edges []string
		for _, d := range deps {
			dep, _ := d.(map[string]any)
			source, _ := dep["issue_id"].(string)
			target, _ := dep["depends_on_id"].(string)
			edges = append(edges, fmt.Sprintf("%q %v %q %v", titles[source], dep["type"], titles[target], dep["metadata"]))
		}
		slices.Sort(edges)
		row["dependencies"] = edges
		line, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(line))
	}
	slices.Sort(lines)
	return lines
}

// chainFormula is a formula of steps each needing the one before it.
func chainFormula(name string, steps int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "formula = %q\nversion = 1\ntype = \"workflow\"\n", name)
	for i := 0; i < steps; i++ {
		fmt.Fprintf(&b, "\n[[steps]]\nid = \"s%d\"\ntitle = \"Step %d\"\n", i, i)
		if i > 0 {
			fmt.Fprintf(&b, "needs = [\"s%d\"]\n", i-1)
		}
	}
	return b.String()
}

// plantProto stores a two-issue proto in the server's store.
func plantProto(t *testing.T, store *embeddeddolt.EmbeddedDoltStore, id, title string) {
	t.Helper()
	ctx := context.Background()
	root := &types.Issue{ID: id, Title: title + " {{component}}", IssueType: types.TypeEpic, Status: types.StatusOpen, Priority: 2, Labels: []string{"template"}}
	step := &types.Issue{ID: id + ".1", Title: title + " step {{component}}", IssueType: types.TypeTask, Status: types.StatusOpen, Priority: 2}
	for _, issue := range []*types.Issue{root, step} {
		if err := store.CreateIssue(ctx, issue, "seed"); err != nil {
			t.Fatalf("plant %s: %v", issue.ID, err)
		}
	}
	if err := store.AddDependency(ctx, &types.Dependency{IssueID: step.ID, DependsOnID: root.ID, Type: types.DepParentChild}, "seed"); err != nil {
		t.Fatalf("plant %s's edge: %v", step.ID, err)
	}
}

func pourStoreState(t *testing.T, store *embeddeddolt.EmbeddedDoltStore) frontDoorStoreState {
	t.Helper()
	state, err := frontDoorStoreStateOf(store)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// pourIssueIDs is every issue id in the server's store, sorted.
func pourIssueIDs(t *testing.T, store *embeddeddolt.EmbeddedDoltStore) []string {
	t.Helper()
	issues, err := store.SearchIssues(context.Background(), "", types.IssueFilter{})
	if err != nil {
		t.Fatalf("list the server's issues: %v", err)
	}
	ids := make([]string, 0, len(issues))
	for _, issue := range issues {
		ids = append(ids, issue.ID)
	}
	slices.Sort(ids)
	return ids
}

// newIDs is after without before.
func newIDs(before, after []string) []string {
	var out []string
	for _, id := range after {
		if !slices.Contains(before, id) {
			out = append(out, id)
		}
	}
	return out
}

// pourGraph renders the named issues and their outgoing edges by title, so a
// graph compares without its ids.
func pourGraph(t *testing.T, store *embeddeddolt.EmbeddedDoltStore, ids []string) (issues, edges []string) {
	t.Helper()
	ctx := context.Background()
	byID := map[string]*types.Issue{}
	for _, id := range ids {
		issue, err := store.GetIssue(ctx, id)
		if err != nil {
			t.Fatalf("server GetIssue(%s): %v", id, err)
		}
		byID[id] = issue
	}
	compact := func(raw []byte) string {
		var v any
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &v); err != nil {
				t.Fatalf("metadata %q: %v", raw, err)
			}
		}
		if v == nil {
			return "{}"
		}
		out, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	for id, issue := range byID {
		labels, err := store.GetLabels(ctx, id)
		if err != nil {
			t.Fatalf("server GetLabels(%s): %v", id, err)
		}
		slices.Sort(labels)
		line := strconv.Quote(issue.Title) + fmt.Sprintf(" %s p%d assignee=%q labels=%v metadata=%s description=%q",
			issue.IssueType, issue.Priority, issue.Assignee, labels, compact(issue.Metadata), issue.Description)
		if issue.AwaitType != "" {
			line += fmt.Sprintf(" gate=%s/%s/%s", issue.AwaitType, issue.AwaitID, issue.Timeout)
		}
		issues = append(issues, line)

		deps, err := store.GetDependencyRecords(ctx, id)
		if err != nil {
			t.Fatalf("server GetDependencyRecords(%s): %v", id, err)
		}
		for _, dep := range deps {
			target := dep.DependsOnID
			if other, ok := byID[target]; ok {
				target = other.Title
			}
			edges = append(edges, fmt.Sprintf("%q %s %q %s", issue.Title, dep.Type, target, compact([]byte(dep.Metadata))))
		}
	}
	slices.Sort(issues)
	slices.Sort(edges)
	return issues, edges
}

// namedIDs is the ids a batch-apply request names for its creates.
func namedIDs(t *testing.T, body []byte) []string {
	t.Helper()
	var request struct {
		Items []struct {
			Create *struct {
				ID string `json:"id"`
			} `json:"create"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		t.Errorf("batch-apply body: %v", err)
	}
	var ids []string
	for _, item := range request.Items {
		if item.Create != nil && item.Create.ID != "" {
			ids = append(ids, item.Create.ID)
		}
	}
	return ids
}

type applyFault int

const (
	applyForwarded    applyFault = iota
	applyNotForwarded            // a gateway answers without reaching the server
	applyAnswerLost              // the server answers, and the client never hears
)

type pourFaults struct {
	withoutCapability string // dropped from the handshake, as an older server
	failSettings      bool
	apply             applyFault
	beforeApply       func(body []byte)
}

type pourProxy struct {
	mu      sync.Mutex
	faults  pourFaults
	applied int
}

func (p *pourProxy) set(change func(*pourFaults)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change(&p.faults)
}

func (p *pourProxy) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.applied = 0
}

// applies counts the batch-apply requests since reset.
func (p *pourProxy) applies() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.applied
}

// startPourProxy is startMaskingProxy, which edits the handshake, behind a
// proxy that injects the other faults. It reads requests as the v0 requests
// they carry, so the faults hold over BDP too.
func startPourProxy(t *testing.T, addr string) (*pourProxy, string) {
	t.Helper()
	p := &pourProxy{}
	masked, _ := startMaskingProxy(t, addr, func(body map[string]any) {
		p.mu.Lock()
		drop := p.faults.withoutCapability
		p.mu.Unlock()
		if drop == "" {
			return
		}
		capabilities, _ := body["capabilities"].([]any)
		if !slices.Contains(capabilities, any(drop)) {
			t.Errorf("the server does not advertise %q to drop", drop)
		}
		body["capabilities"] = slices.DeleteFunc(capabilities, func(c any) bool { return c == drop })
	})
	forward := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: masked})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The handshake is rewritten above, so it must come back unencoded.
		r.Header.Del("Accept-Encoding")
		v0 := e2eV0Request(r)
		isApply := v0 != nil && v0.Method == http.MethodPost && v0.URL.Path == "/v0/beads/issues:batchApply"
		p.mu.Lock()
		faults := p.faults
		if isApply {
			p.applied++
		}
		p.mu.Unlock()
		if faults.failSettings && v0 != nil && strings.HasPrefix(v0.URL.Path, "/v0/beads/config/") {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		if !isApply {
			forward.ServeHTTP(w, r)
			return
		}
		if faults.beforeApply != nil {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read the batch-apply body: %v", err)
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			if m := e2eBDPCallPath.FindStringSubmatch(r.URL.Path); m != nil {
				if _, _, body, err = httpapi.BDPCallTarget(m[1], body); err != nil {
					t.Errorf("read the batch-apply call: %v", err)
				}
			}
			faults.beforeApply(body)
		}
		switch faults.apply {
		case applyNotForwarded:
			http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
		case applyAnswerLost:
			answer := httptest.NewRecorder()
			forward.ServeHTTP(answer, r)
			if answer.Code != http.StatusOK {
				t.Errorf("the server answered %d: %s", answer.Code, answer.Body)
			}
			panic(http.ErrAbortHandler)
		default:
			forward.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return p, strings.TrimPrefix(srv.URL, "http://")
}
