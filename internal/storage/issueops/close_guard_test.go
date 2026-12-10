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
// fence (separator-insensitive; unassigned is anyone's, and so is a bead whose
// assignee is only a name label rather than a live in_progress/hooked claim).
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
		{"pin outranks a name-only assignee", &types.Issue{Pinned: true, Status: types.StatusOpen, Assignee: "bob"}, "alice", false, publicops.ErrPinned},
		// The assignee fence guards a live claim only (bd-pi6c7d): in_progress
		// or hooked, issueops.CurrentIssueStatuses.
		{"held", &types.Issue{Status: types.StatusInProgress, Assignee: "bob"}, "alice", false, publicops.ErrNotOwner},
		{"forced held", &types.Issue{Status: types.StatusInProgress, Assignee: "bob"}, "alice", true, nil},
		{"hooked", &types.Issue{Status: types.StatusHooked, Assignee: "bob"}, "alice", false, publicops.ErrNotOwner},
		{"forced hooked", &types.Issue{Status: types.StatusHooked, Assignee: "bob"}, "alice", true, nil},
		{"own", &types.Issue{Status: types.StatusInProgress, Assignee: "alice"}, "alice", false, nil},
		{"own respelled", &types.Issue{Status: types.StatusInProgress, Assignee: "gastown.closer"}, "gastown_closer", false, nil},
		{"unassigned", &types.Issue{}, "alice", false, nil},
		// Any other status makes the assignee a label: it was set by name
		// (`bd create -a`, `bd assign`) and never claimed, so anyone closes it.
		// Behind a gateway that stamps the caller's subject as the actor no
		// subject ever equals a plain name, so refusing here meant nobody could
		// close the bead (OPS-1413).
		{"named open", &types.Issue{Status: types.StatusOpen, Assignee: "bob"}, "alice", false, nil},
		{"named blocked", &types.Issue{Status: types.StatusBlocked, Assignee: "bob"}, "alice", false, nil},
		{"named deferred", &types.Issue{Status: types.StatusDeferred, Assignee: "bob"}, "alice", false, nil},
		{"named no status", &types.Issue{Assignee: "bob"}, "alice", false, nil},
		{"named custom", &types.Issue{Status: types.Status("review"), Assignee: "bob"}, "alice", false, nil},
		// bd-740y4x: the slash and exact double-hyphen spellings of one
		// rig-qualified owner match in both directions (ga-2vy9p2).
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
