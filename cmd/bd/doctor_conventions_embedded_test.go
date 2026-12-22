//go:build cgo

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

type conventionsJSONPayload struct {
	Path      string        `json:"path"`
	Checks    []doctorCheck `json:"checks"`
	OverallOK bool          `json:"overall_ok"`
}

func findConventionsCheck(t *testing.T, payload conventionsJSONPayload, name string) doctorCheck {
	t.Helper()
	for _, c := range payload.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("check %q missing from conventions JSON: %+v", name, payload)
	return doctorCheck{}
}

func TestEmbeddedConventionsShadowBlocked(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "csb")
	bdCommand(t, bd, dir, "config", "set", "status.custom", "triage:active,review:wip")

	runConventionsJSON := func() conventionsJSONPayload {
		t.Helper()
		stdout, stderr, err := runBDSplit(t, bd, dir, "doctor", "--check=conventions", "--json")
		if err != nil {
			t.Fatalf("bd doctor --check=conventions --json failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
		var payload conventionsJSONPayload
		if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
			t.Fatalf("invalid JSON output: %v\nstdout:\n%s", err, stdout)
		}
		return payload
	}

	// (a) 0 shadow-blocked -> statusOK (even when a standalone issue has a direct blocker).
	blocker1 := bdCreateSilent(t, bd, dir, "Upstream blocker", "--type", "task")
	standalone := bdCreateSilent(t, bd, dir, "Directly blocked task", "--type", "task")
	bdCommand(t, bd, dir, "dep", "add", standalone, blocker1)

	cleanPayload := runConventionsJSON()
	cleanCheck := findConventionsCheck(t, cleanPayload, "conventions.shadow_blocked")
	if cleanCheck.Status != statusOK {
		t.Fatalf("clean check status = %q, want %q: %+v", cleanCheck.Status, statusOK, cleanCheck)
	}

	// (b) & (c) Blocked epic with 3 open children + 1 open grandchild + 1 child in an active-category
	// custom status (= 5 ready-eligible descendants), plus in_progress (GH#5832), wip-category custom status, gate, future-deferred, and directly-blocked children (none of which
	// default `bd ready` lists when the parent epic is unblocked).
	epicA := bdCreateSilent(t, bd, dir, "Blocked epic A", "--type", "epic")
	bdCommand(t, bd, dir, "dep", "add", epicA, blocker1)

	c1 := bdCreateSilent(t, bd, dir, "Open child 1", "--type", "task", "--parent", epicA)
	c2 := bdCreateSilent(t, bd, dir, "Open child 2", "--type", "task", "--parent", epicA)
	c3 := bdCreateSilent(t, bd, dir, "Open child 3", "--type", "task", "--parent", epicA)
	gc1 := bdCreateSilent(t, bd, dir, "Open grandchild 1.1", "--type", "task", "--parent", c1)

	inProgressChild := bdCreateSilent(t, bd, dir, "Claimed child", "--type", "task", "--parent", epicA)
	bdCommand(t, bd, dir, "update", inProgressChild, "--status", "in_progress")
	triageChild := bdCreateSilent(t, bd, dir, "Active custom status child", "--type", "task", "--parent", epicA)
	bdCommand(t, bd, dir, "update", triageChild, "--status", "triage")
	reviewChild := bdCreateSilent(t, bd, dir, "WIP custom status child", "--type", "task", "--parent", epicA)
	bdCommand(t, bd, dir, "update", reviewChild, "--status", "review")
	gateChild := bdCreateSilent(t, bd, dir, "Gate child", "--type", "gate", "--parent", epicA)
	futureChild := bdCreateSilent(t, bd, dir, "Future-deferred child", "--type", "task", "--defer", "+24h", "--parent", epicA)

	blocker2 := bdCreateSilent(t, bd, dir, "Child-specific blocker", "--type", "task")
	c4Direct := bdCreateSilent(t, bd, dir, "Directly blocked child 4", "--type", "task", "--parent", epicA)
	bdCommand(t, bd, dir, "dep", "add", c4Direct, blocker2)

	warnPayload := runConventionsJSON()
	if warnPayload.OverallOK {
		t.Errorf("overall_ok = true, want false when conventions.shadow_blocked warns")
	}
	warnCheck := findConventionsCheck(t, warnPayload, "conventions.shadow_blocked")
	if warnCheck.Status != statusWarning {
		t.Fatalf("status = %q, want %q: %+v", warnCheck.Status, statusWarning, warnCheck)
	}
	wantSingleMsg := fmt.Sprintf("1 blocked parent(s) hide 5 descendant(s) from bd ready (%s: 5)", epicA)
	if warnCheck.Message != wantSingleMsg {
		t.Errorf("message = %q, want %q", warnCheck.Message, wantSingleMsg)
	}
	wantSingleFix := fmt.Sprintf("bd blocked --parent %s", epicA)
	if warnCheck.Fix != wantSingleFix {
		t.Errorf("fix = %q, want %q", warnCheck.Fix, wantSingleFix)
	}
	if warnCheck.Detail == "" {
		t.Error("detail is empty on warning")
	}

	humanOut, err := runBDCombined(t, bd, dir, "doctor", "--check=conventions")
	if err != nil {
		t.Fatalf("bd doctor --check=conventions failed: %v\n%s", err, humanOut)
	}
	if !strings.Contains(humanOut, "conventions.shadow_blocked") || !strings.Contains(humanOut, wantSingleMsg) {
		t.Errorf("human output missing shadow_blocked summary:\n%s", humanOut)
	}

	// (d) Deterministic ordering across multiple blocked parents (count desc, tie-break by ID asc).
	epicB := bdCreateSilent(t, bd, dir, "Blocked epic B (tie count 5)", "--type", "epic")
	bdCommand(t, bd, dir, "dep", "add", epicB, blocker1)
	for i := 0; i < 5; i++ {
		_ = bdCreateSilent(t, bd, dir, fmt.Sprintf("Epic B child %d", i+1), "--type", "task", "--parent", epicB)
	}

	epicC := bdCreateSilent(t, bd, dir, "Blocked epic C (count 6)", "--type", "epic")
	bdCommand(t, bd, dir, "dep", "add", epicC, blocker1)
	for i := 0; i < 6; i++ {
		_ = bdCreateSilent(t, bd, dir, fmt.Sprintf("Epic C child %d", i+1), "--type", "task", "--parent", epicC)
	}

	firstTie, secondTie := epicA, epicB
	if firstTie > secondTie {
		firstTie, secondTie = secondTie, firstTie
	}
	multiPayload := runConventionsJSON()
	multiCheck := findConventionsCheck(t, multiPayload, "conventions.shadow_blocked")
	wantMultiMsg := fmt.Sprintf("3 blocked parent(s) hide 16 descendant(s) from bd ready (%s: 6, %s: 5, %s: 5)", epicC, firstTie, secondTie)
	if multiCheck.Message != wantMultiMsg {
		t.Errorf("multi-parent message = %q, want %q", multiCheck.Message, wantMultiMsg)
	}
	if wantFix := fmt.Sprintf("bd blocked --parent %s", epicC); multiCheck.Fix != wantFix {
		t.Errorf("multi-parent fix = %q, want %q", multiCheck.Fix, wantFix)
	}

	// Unblocking the parent epics restores conventions.shadow_blocked to statusOK,
	// and bd ready --parent epicA returns the exact 5 descendants counted as hidden.
	bdCommand(t, bd, dir, "close", blocker1)
	resolvedPayload := runConventionsJSON()
	resolvedCheck := findConventionsCheck(t, resolvedPayload, "conventions.shadow_blocked")
	if resolvedCheck.Status != statusOK {
		t.Errorf("status after unblocking parents = %q, want %q: %+v", resolvedCheck.Status, statusOK, resolvedCheck)
	}

	readyStdout, readyStderr, err := runBDSplit(t, bd, dir, "ready", "--parent", epicA, "--json")
	if err != nil {
		t.Fatalf("bd ready --parent %s --json failed: %v\nstdout:\n%s\nstderr:\n%s", epicA, err, readyStdout, readyStderr)
	}
	var readyIssues []types.Issue
	if err := json.Unmarshal([]byte(readyStdout), &readyIssues); err != nil {
		t.Fatalf("unmarshal bd ready JSON: %v\nstdout:\n%s", err, readyStdout)
	}
	var readyIDs []string
	for _, iss := range readyIssues {
		readyIDs = append(readyIDs, iss.ID)
	}
	for _, wantID := range []string{c1, c2, c3, gc1, triageChild} {
		if !slices.Contains(readyIDs, wantID) {
			t.Errorf("bd ready after parent unblock missing %s; got %v", wantID, readyIDs)
		}
	}
	for _, dropID := range []string{inProgressChild, reviewChild, gateChild, futureChild, c4Direct} {
		if slices.Contains(readyIDs, dropID) {
			t.Errorf("bd ready after parent unblock unexpectedly listed %s; got %v", dropID, readyIDs)
		}
	}
}
