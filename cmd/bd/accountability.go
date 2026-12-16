package main

import (
	"fmt"
	"runtime"
	"strings"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/remedy"
)

// unassignedAckValue is the exact value required on `bd create --unassigned`
// to deliberately create an ownerless record while strict-identity is on.
// It is a phrase rather than a bare boolean so an ownerless birth has to be
// an acknowledged decision instead of a flag added by habit.
const unassignedAckValue = "i-know-the-fee"

// strictIdentityEnabled reports whether this workspace opted into the
// accountable-writes contract (config.yaml `strict-identity: true`, or
// BD_STRICT_IDENTITY=1). Off by default: ordinary manual use keeps today's
// actor fallback and ownerless creates unchanged.
func strictIdentityEnabled() bool {
	return config.GetBool("strict-identity")
}

// createAssigneeRefusal is the pure rule behind strict-identity's missing
// assignee refusal. It returns a non-nil error naming both --assignee and the
// --unassigned escape hatch whenever strict mode is on, no assignee was
// supplied, and the escape hatch was not given its exact acknowledgement.
func createAssigneeRefusal(strict bool, assignee, ack string) error {
	if !strict || strings.TrimSpace(assignee) != "" {
		return nil
	}
	if ack == unassignedAckValue {
		return nil
	}
	if ack == "" {
		return fmt.Errorf(
			"assignee is required under strict-identity: pass --assignee <name>, or acknowledge an ownerless record with --unassigned=%s (set strict-identity: false in config.yaml to disable)",
			unassignedAckValue)
	}
	return fmt.Errorf(
		"--unassigned=%q is not accepted under strict-identity: pass --unassigned=%s to acknowledge an ownerless record, or pass --assignee <name>",
		ack, unassignedAckValue)
}

// validateCreateAssignee applies createAssigneeRefusal against the live
// workspace config. Callers invoke it before any store write or actor
// resolution, so a refusal leaves no row behind and its message is the one
// the caller sees even when no actor was supplied either.
func validateCreateAssignee(assignee, ack string) error {
	return createAssigneeRefusal(strictIdentityEnabled(), assignee, ack)
}

// missingActorRefusal is the pure rule behind strict-identity's fail-loud
// actor resolution: when strict mode is on and no explicit identity
// (--actor, BEADS_ACTOR, BD_ACTOR, or config.yaml `actor`) was supplied,
// refuse instead of borrowing git config user.name / $USER / "unknown".
func missingActorRefusal(strict bool, explicitActor string) error {
	if !strict || strings.TrimSpace(explicitActor) != "" {
		return nil
	}
	return fmt.Errorf(
		"no explicit actor: pass --actor <name>, set BEADS_ACTOR, or set actor in config.yaml (strict-identity is on; bd refuses to borrow git config user.name / $USER or write \"unknown\")")
}

// unassignedClaimHint returns the claim-path hint printed after a comment
// lands on an unassigned row. Empty when the row already has an assignee (or
// the id is unknown), so assigned rows keep their exact prior output.
func unassignedClaimHint(issueID, assignee string) string {
	if strings.TrimSpace(issueID) == "" || strings.TrimSpace(assignee) != "" {
		return ""
	}
	idArg, idNote := remedy.CommandArg(runtime.GOOS, issueID, "<id>")
	return fmt.Sprintf(
		"Hint: %s has no assignee; claim it with: bd update %s --claim (or bd update %s --assignee <name>)%s",
		remedy.PrintedWord(issueID), idArg, idArg, idNote)
}
