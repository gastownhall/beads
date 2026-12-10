package issueops

import (
	"errors"
	"fmt"
	"testing"

	"github.com/steveyegge/beads/internal/types"
	publicops "github.com/steveyegge/beads/issueops"
)

// TestCheckClosable pins the close guards' one decision: template first (no
// bypass), then — unless force — the pin (both spellings) and the assignee
// fence (separator-insensitive; unassigned is anyone's). The fence guards a
// LIVE CLAIM only (bd-pi6c7d): an assignee on an open, blocked, deferred,
// empty-status or custom-status row is a name label, and the rows that want
// the fence's refusal hold the bead in_progress (or hooked). The assignee-
// independent guards keep their outcomes over a live claim too (AC-8): the
// pin refuses first, and force waives pin and claim together.
func TestCheckClosable(t *testing.T) {
	cases := []struct {
		name  string
		issue *types.Issue
		actor string
		force bool
		want  error
	}{
		{"nil", nil, "alice", false, nil},
		{"plain", &types.Issue{Status: types.StatusOpen}, "alice", false, nil},
		{"template", &types.Issue{IsTemplate: true}, "alice", false, publicops.ErrTemplateReadOnly},
		{"forced template", &types.Issue{IsTemplate: true}, "alice", true, publicops.ErrTemplateReadOnly},
		{"template outranks pin", &types.Issue{IsTemplate: true, Pinned: true}, "alice", false, publicops.ErrTemplateReadOnly},
		{"pinned column", &types.Issue{Pinned: true}, "alice", false, publicops.ErrPinned},
		{"pinned status", &types.Issue{Status: types.StatusPinned}, "alice", false, publicops.ErrPinned},
		{"forced pin", &types.Issue{Pinned: true}, "alice", true, nil},
		{"pin outranks holder", &types.Issue{Pinned: true, Status: types.StatusInProgress, Assignee: "bob"}, "alice", false, publicops.ErrPinned},
		// bd-pi6c7d AC-8 controls: the guards that do not depend on the
		// assignee keep their order and outcome over a live claim — the pin by
		// status refuses ahead of the fence, and force waives pin and live
		// claim together. The re-close control (an already-closed row keeps
		// its holder under a foreign actor's re-close) lives where the caller
		// decides not to guard: reclose_by_foreign_actor_is_idempotent in
		// cmd/bd/close_embedded_test.go and the contract re-close rows.
		{"pin by status over a name label", &types.Issue{Status: types.StatusPinned, Assignee: "bob"}, "alice", false, publicops.ErrPinned},
		{"forced pin over a live claim", &types.Issue{Pinned: true, Status: types.StatusInProgress, Assignee: "bob"}, "alice", true, nil},
		{"held", &types.Issue{Status: types.StatusInProgress, Assignee: "bob"}, "alice", false, publicops.ErrNotOwner},
		{"forced held", &types.Issue{Status: types.StatusInProgress, Assignee: "bob"}, "alice", true, nil},
		{"hooked", &types.Issue{Status: types.StatusHooked, Assignee: "bob"}, "alice", false, publicops.ErrNotOwner},
		{"forced hooked", &types.Issue{Status: types.StatusHooked, Assignee: "bob"}, "alice", true, nil},
		{"own", &types.Issue{Status: types.StatusInProgress, Assignee: "alice"}, "alice", false, nil},
		{"unassigned", &types.Issue{}, "alice", false, nil},
		// bd-pi6c7d: an assignee set by name only — `bd create -a agent-x` on a
		// row that was never claimed — is a label, not a live claim, so it does
		// not stop another actor's close on any non-current status.
		{"named open", &types.Issue{Status: types.StatusOpen, Assignee: "bob"}, "alice", false, nil},
		{"named blocked", &types.Issue{Status: types.StatusBlocked, Assignee: "bob"}, "alice", false, nil},
		{"named deferred", &types.Issue{Status: types.StatusDeferred, Assignee: "bob"}, "alice", false, nil},
		{"named no status", &types.Issue{Assignee: "bob"}, "alice", false, nil},
		{"named custom status", &types.Issue{Status: types.Status("waiting-on-review"), Assignee: "bob"}, "alice", false, nil},
		// bd-740y4x: the slash and exact double-hyphen spellings of one
		// rig-qualified owner match in both directions (ga-2vy9p2). Held as a
		// live claim, so the comparison itself is what admits them.
		{"own slash-qualified under double-hyphen", &types.Issue{Status: types.StatusInProgress, Assignee: "gascity/bob"}, "gascity--bob", false, nil},
		{"own double-hyphen under slash-qualified", &types.Issue{Status: types.StatusInProgress, Assignee: "gascity--bob"}, "gascity/bob", false, nil},
		// bd-740y4x controls: that match must not widen into a different agent,
		// a different rig, or the dotted-alias axis (kept distinct by ga-2vy9p2).
		{"held by a different agent in the same rig", &types.Issue{Status: types.StatusInProgress, Assignee: "gascity/bob"}, "gascity/alice", false, publicops.ErrNotOwner},
		{"held by a different agent in the same rig under double-hyphen", &types.Issue{Status: types.StatusInProgress, Assignee: "gascity/bob"}, "gascity--alice", false, publicops.ErrNotOwner},
		{"held by the same agent name in a different rig", &types.Issue{Status: types.StatusInProgress, Assignee: "gascity/bob"}, "python419--bob", false, publicops.ErrNotOwner},
		{"held slash vs dotted-axis double-underscore spelling", &types.Issue{Status: types.StatusInProgress, Assignee: "gascity/bob"}, "gascity__bob", false, publicops.ErrNotOwner},
		{"held slash vs dotted-axis dot spelling", &types.Issue{Status: types.StatusInProgress, Assignee: "gascity/bob"}, "gascity.bob", false, publicops.ErrNotOwner},
		{"held slash vs dotted-axis single-underscore spelling", &types.Issue{Status: types.StatusInProgress, Assignee: "gascity/bob"}, "gascity_bob", false, publicops.ErrNotOwner},
		{"held slash vs dotted-axis hyphen spelling", &types.Issue{Status: types.StatusInProgress, Assignee: "gascity/bob"}, "gascity-bob", false, publicops.ErrNotOwner},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckClosable("bd-1", tc.issue, tc.actor, tc.force)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("CheckClosable = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("CheckClosable = %v, want %v", err, tc.want)
			}
			// An ownership refusal keeps the supplied assignee and actor.
			if tc.want == publicops.ErrNotOwner {
				var held *publicops.CloseNotAssigneeError
				if !errors.As(err, &held) || held.IssueID != "bd-1" || held.Assignee != tc.issue.Assignee || held.Actor != tc.actor {
					t.Fatalf("CheckClosable = %#v, want CloseNotAssigneeError{bd-1, %q, %q}", err, tc.issue.Assignee, tc.actor)
				}
			}
		})
	}
	var held *publicops.CloseNotAssigneeError
	if err := CheckClosable("bd-1", &types.Issue{Status: types.StatusInProgress, Assignee: "bob"}, "alice", false); !errors.As(err, &held) ||
		held.IssueID != "bd-1" || held.Assignee != "bob" || held.Actor != "alice" {
		t.Fatalf("held refusal = %#v", err)
	}
}

// TestCheckClosableNameOnlyAssigneeIsALabel: a bead whose assignee was set by
// name only (status open/blocked/deferred, never claimed) is not a live claim,
// so another actor closes it without --force; a live claim (in_progress,
// hooked) still refuses (bd-pi6c7d).
func TestCheckClosableNameOnlyAssigneeIsALabel(t *testing.T) {
	for _, st := range []types.Status{types.StatusOpen, types.StatusBlocked, types.StatusDeferred} {
		if err := CheckClosable("bd-1", &types.Issue{Status: st, Assignee: "agent-x"}, "bob", false); err != nil {
			t.Errorf("status %s, name-only assignee agent-x, actor bob: CheckClosable = %v, want nil", st, err)
		}
	}
	for _, st := range []types.Status{types.StatusInProgress, types.StatusHooked} {
		if err := CheckClosable("bd-1", &types.Issue{Status: st, Assignee: "agent-x"}, "bob", false); !errors.Is(err, publicops.ErrNotOwner) {
			t.Errorf("status %s (live claim): CheckClosable = %v, want ErrNotOwner", st, err)
		}
	}
}

// TestRefusedMoleculeAutoCloseReportsTheRefusalsOwnSentence pins
// RefusedMoleculeAutoClose: whatever the layers between a root's refused close
// and the auto-close wrapped around it (the unit of work's use case and
// repository), Refusal is the sentence the refusing guard or policy wrote.
func TestRefusedMoleculeAutoCloseReportsTheRefusalsOwnSentence(t *testing.T) {
	for _, refusal := range []error{
		publicops.NewCloseBlockedError("bd-1", []string{"bd-2"}),
		&publicops.CloseOpenChildrenError{IssueID: "bd-1", OpenChildren: 2},
		&publicops.TemplateReadOnlyError{IssueID: "bd-1"},
		&publicops.PinnedError{IssueID: "bd-1"},
		&publicops.CloseNotAssigneeError{IssueID: "bd-1", Assignee: "bob", Actor: "alice"},
	} {
		wrapped := fmt.Errorf("close bd-1: %w", fmt.Errorf("db: IssueSQLRepository.CloseChecked bd-1: %w", refusal))
		for _, err := range []error{refusal, wrapped} {
			if got := RefusedMoleculeAutoClose(err).Refusal; got != refusal.Error() {
				t.Errorf("RefusedMoleculeAutoClose(%q).Refusal = %q, want %q", err, got, refusal.Error())
			}
		}
	}
}
