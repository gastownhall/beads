//go:build cgo

package main

// A bead whose assignee was set by name only — `bd create -a agent-x` on a
// row that was never claimed — is a label, not a live claim, so the be-035
// close fence (bd-pi6c7d) must not refuse another actor's unforced close of
// it. These cases run the real bd binary over a local workspace; the served
// twin behind a subject-stamping gateway is
// TestCloseNameOnlyAssigneeIsALabelServed below.

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// runNameLabelBD runs the bd binary and returns its stdout, stderr and exit
// error, so a case can assert a refusal without stopping the test.
func runNameLabelBD(t *testing.T, binPath, workDir string, args ...string) (string, string, error) {
	t.Helper()
	// 2m, not 30s: a -race bd under a loaded CI host has taken >30s for one
	// command (see runBDStdout).
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(),
		"HOME="+t.TempDir(),
		"XDG_CONFIG_HOME="+t.TempDir(),
		"BEADS_TEST_IGNORE_REPO_CONFIG=1",
		"BEADS_DIR=",
		"BEADS_DB=",
		"LINEAR_API_KEY=",
	)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

// nameLabelCreate creates a bead whose assignee is a plain name (never
// claimed) and returns its id.
func nameLabelCreate(t *testing.T, binPath, workDir, title, assignee string) string {
	t.Helper()
	out, stderr, err := runNameLabelBD(t, binPath, workDir, "create", title, "--type", "task", "--assignee", assignee, "--actor", "alice", "--json")
	if err != nil {
		t.Fatalf("bd create --assignee %s: %v\nstdout:\n%s\nstderr:\n%s", assignee, err, out, stderr)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &created); err != nil || created.ID == "" {
		t.Fatalf("parse create --json: %v\n%s", err, out)
	}
	return created.ID
}

// nameLabelRow reads one bead's status and assignee through `bd show --json`.
func nameLabelRow(t *testing.T, binPath, workDir, id string) (status, assignee string) {
	t.Helper()
	out, stderr, err := runNameLabelBD(t, binPath, workDir, "show", id, "--json")
	if err != nil {
		t.Fatalf("bd show %s: %v\nstdout:\n%s\nstderr:\n%s", id, err, out, stderr)
	}
	var rows []struct {
		Status   string `json:"status"`
		Assignee string `json:"assignee"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("parse show %s --json: %v\n%s", id, err, out)
	}
	return rows[0].Status, rows[0].Assignee
}

// TestCloseNameOnlyAssigneeIsALabelEmbedded pins the fence on the direct
// route: bob closes alice's name-only bead unforced, alice's claimed bead
// refuses bob (and --force closes it), and a batch closes the name-only bead
// while leaving the claim in_progress.
func TestCloseNameOnlyAssigneeIsALabelEmbedded(t *testing.T) {
	bin := buildBDUnderTest(t)
	workDir := t.TempDir()
	initBeadsWorkspace(t, bin, workDir)

	// The name-only bead: alice labelled it agent-x; it is still open.
	named := nameLabelCreate(t, bin, workDir, "Name label close", "agent-x")
	if status, assignee := nameLabelRow(t, bin, workDir, named); status != "open" || assignee != "agent-x" {
		t.Fatalf("seed %s = %s/%q, want open/agent-x", named, status, assignee)
	}

	// Bob closes it unforced.
	if _, stderr, err := runNameLabelBD(t, bin, workDir, "close", named, "--actor", "bob", "--reason", "label"); err != nil {
		t.Fatalf("bob's unforced close of the name-only bead failed: %v\nstderr:\n%s", err, stderr)
	}
	if status, assignee := nameLabelRow(t, bin, workDir, named); status != "closed" {
		t.Errorf("name-only bead %s status = %s, want closed", named, status)
	} else if assignee != "agent-x" {
		t.Errorf("closed bead %s assignee = %q, want the label to survive the close", named, assignee)
	}

	// The claimed bead: alice took it, so it is in_progress under alice.
	claimedOut, stderr, err := runNameLabelBD(t, bin, workDir, "create", "Claimed close", "--type", "task", "--actor", "alice", "--json")
	if err != nil {
		t.Fatalf("bd create: %v\nstdout:\n%s\nstderr:\n%s", err, claimedOut, stderr)
	}
	var claimedCreated struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(claimedOut)), &claimedCreated); err != nil || claimedCreated.ID == "" {
		t.Fatalf("parse create --json: %v\n%s", err, claimedOut)
	}
	held := claimedCreated.ID
	if _, stderr, err := runNameLabelBD(t, bin, workDir, "update", held, "--claim", "--actor", "alice"); err != nil {
		t.Fatalf("alice's claim of %s failed: %v\nstderr:\n%s", held, err, stderr)
	}
	if status, assignee := nameLabelRow(t, bin, workDir, held); status != "in_progress" || assignee != "alice" {
		t.Fatalf("claimed %s = %s/%q, want in_progress/alice", held, status, assignee)
	}

	// Bob's unforced close refuses with the fence's own sentence, and the
	// claim is untouched.
	_, stderr, err = runNameLabelBD(t, bin, workDir, "close", held, "--actor", "bob")
	if err == nil {
		t.Fatalf("bob's unforced close of alice's claim succeeded; want the fence's refusal")
	}
	if want := `cannot close ` + held + `: assignee is "alice", actor is "bob"; reclaim or use --force to override`; !strings.Contains(stderr, want) {
		t.Errorf("refusal stderr = %q, want it to carry %q", stderr, want)
	}
	if status, _ := nameLabelRow(t, bin, workDir, held); status != "in_progress" {
		t.Errorf("refused bead %s status = %s, want in_progress", held, status)
	}

	// --force closes the claim.
	if _, stderr, err := runNameLabelBD(t, bin, workDir, "close", held, "--force", "--actor", "bob"); err != nil {
		t.Fatalf("forced close of the claim failed: %v\nstderr:\n%s", err, stderr)
	}
	if status, _ := nameLabelRow(t, bin, workDir, held); status != "closed" {
		t.Errorf("forced bead %s status = %s, want closed", held, status)
	}

	// A batch with one of each: the name-only bead closes, the claim refuses,
	// and the command exits 1.
	named2 := nameLabelCreate(t, bin, workDir, "Name label batch", "agent-x")
	held2Out, stderr, err := runNameLabelBD(t, bin, workDir, "create", "Claimed batch", "--type", "task", "--actor", "alice", "--json")
	if err != nil {
		t.Fatalf("bd create: %v\nstdout:\n%s\nstderr:\n%s", err, held2Out, stderr)
	}
	var held2Created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(held2Out)), &held2Created); err != nil || held2Created.ID == "" {
		t.Fatalf("parse create --json: %v\n%s", err, held2Out)
	}
	held2 := held2Created.ID
	if _, stderr, err := runNameLabelBD(t, bin, workDir, "update", held2, "--claim", "--actor", "alice"); err != nil {
		t.Fatalf("alice's claim of %s failed: %v\nstderr:\n%s", held2, err, stderr)
	}

	_, stderr, err = runNameLabelBD(t, bin, workDir, "close", named2, held2, "--actor", "bob")
	if err == nil {
		t.Fatalf("batch close over a name-only bead and a claim exited 0; want 1")
	}
	if !strings.Contains(stderr, `assignee is "alice"`) {
		t.Errorf("batch stderr = %q, want the per-id refusal naming alice", stderr)
	}
	if status, _ := nameLabelRow(t, bin, workDir, named2); status != "closed" {
		t.Errorf("batch name-only bead %s status = %s, want closed", named2, status)
	}
	if status, _ := nameLabelRow(t, bin, workDir, held2); status != "in_progress" {
		t.Errorf("batch claim %s status = %s, want in_progress", held2, status)
	}
}

// TestCloseNameOnlyAssigneeIsALabelServed is the served twin of the embedded
// case above (bd-pi6c7d): behind a gateway that stamps each request's actor
// with the caller's verified subject — which matches no local actor and no
// plain name — an open bead with a name-only assignee is closable by anyone
// (the write reaches the server, single and batch, also by its creator),
// while a bead another workspace claimed (in_progress under a subject) still
// refuses.
func TestCloseNameOnlyAssigneeIsALabelServed(t *testing.T) {
	bd := buildEmbeddedBD(t)
	upstream := holderGuardServe(t)

	const (
		aliceSubject = "sp_alice-0001"
		bobSubject   = "sp_bob-0002"
	)
	// Neither local actor is the subject the gateway stamps: the documented
	// `bd connect` setup leaves BEADS_ACTOR unset, so bd's own actor is git's
	// user or "unknown" (see TestHTTPWorkspaceHolderChecksAreTheServers).
	alice := newHolderGuardClient(t, bd, upstream, "alice", aliceSubject, "local-alice")
	bob := newHolderGuardClient(t, bd, upstream, "bob", bobSubject, "local-bob")

	// nameLabel creates an open bead whose assignee is the plain name agent-x:
	// the gateway stamps the actor and author members, and the assignee
	// member survives the stamp.
	nameLabel := func(c *holderGuardClient, title string) string {
		t.Helper()
		out := c.mustRun(t, bd, "create", title, "--type", "task", "--assignee", "agent-x", "--json")
		var created struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &created); err != nil || created.ID == "" {
			t.Fatalf("[%s] parse create: %v\n%s", c.name, err, out)
		}
		if status, assignee := c.row(t, bd, created.ID); status != "open" || assignee != "agent-x" {
			t.Fatalf("[%s] seeded %s = %s/%q, want open/agent-x", c.name, created.ID, status, assignee)
		}
		return created.ID
	}

	// Another workspace closes the name-only bead unforced, and the write
	// reaches the server rather than dying in the CLI's own pre-read.
	named := nameLabel(alice, "Name label close, served")
	mark := bob.gateway.mark()
	_, stderr, err := bob.run(t, bd, "close", named, "--reason", "label")
	if err != nil {
		t.Fatalf("[bob] unforced close of the name-only bead %s failed: %v\nstderr:\n%s", named, err, stderr)
	}
	if !bob.gateway.sawWrite(mark, ":close") && !bob.gateway.sawWrite(mark, ":batchClose") {
		t.Errorf("the close of %s never reached the server: the CLI refused it on its own", named)
	}
	if status, assignee := alice.row(t, bd, named); status != "closed" || assignee != "agent-x" {
		t.Errorf("name-only bead %s = %s/%q, want closed/agent-x (the label survives)", named, status, assignee)
	}

	// The creator closes its own name-only bead: its stamped subject is not
	// the label either, and that must not matter.
	own := nameLabel(alice, "Name label self close, served")
	if _, stderr, err := alice.run(t, bd, "close", own, "--reason", "mine now"); err != nil {
		t.Fatalf("[alice] close of its own name-only bead %s failed: %v\nstderr:\n%s", own, err, stderr)
	}
	if status, _ := alice.row(t, bd, own); status != "closed" {
		t.Errorf("self-closed name-only bead %s = %s, want closed", own, status)
	}

	// A bead alice claimed (in_progress under its stamped subject) still
	// refuses bob, on the server's own comparison.
	held := alice.create(t, bd, "Claimed close, served")
	alice.mustRun(t, bd, "update", held, "--claim", "--json")
	if status, assignee := alice.row(t, bd, held); status != "in_progress" || assignee != aliceSubject {
		t.Fatalf("claimed %s = %s/%q, want in_progress/%q (the gateway stamps the claim)", held, status, assignee, aliceSubject)
	}

	mark = bob.gateway.mark()
	_, stderr, err = bob.run(t, bd, "close", held, "--reason", "not mine")
	if err == nil {
		t.Fatalf("[bob] unforced close of alice's claim %s succeeded; want the fence's refusal", held)
	}
	if !bob.gateway.sawWrite(mark, ":batchClose") && !bob.gateway.sawWrite(mark, ":close") {
		t.Errorf("the refused close of %s never reached the server: the CLI refused it on its own", held)
	}
	if !strings.Contains(stderr, `assignee is "`+aliceSubject+`"`) {
		t.Errorf("the refusal does not name the holder %q:\n%s", aliceSubject, stderr)
	}
	if status, _ := alice.row(t, bd, held); status != "in_progress" {
		t.Errorf("refused bead %s = %s, want in_progress", held, status)
	}

	// A batch with one of each: the name-only bead closes on the server, the
	// claim refuses, and the command exits 1.
	named2 := nameLabel(alice, "Name label batch, served")
	held2 := alice.create(t, bd, "Claimed batch, served")
	alice.mustRun(t, bd, "update", held2, "--claim", "--json")

	_, stderr, err = bob.run(t, bd, "close", named2, held2, "--reason", "mixed")
	if err == nil {
		t.Fatalf("[bob] batch close over a name-only bead and a claim exited 0; want 1")
	}
	if !strings.Contains(stderr, `assignee is "`+aliceSubject+`"`) {
		t.Errorf("batch stderr does not name the holder %q:\n%s", aliceSubject, stderr)
	}
	if status, _ := bob.row(t, bd, named2); status != "closed" {
		t.Errorf("batch name-only bead %s = %s, want closed", named2, status)
	}
	if status, _ := bob.row(t, bd, held2); status != "in_progress" {
		t.Errorf("batch claim %s = %s, want in_progress", held2, status)
	}
}
