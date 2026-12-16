package main

import (
	"strings"
	"testing"
)

func TestCreateAssigneeRefusal(t *testing.T) {
	cases := []struct {
		name     string
		strict   bool
		assignee string
		ack      string
		wantErr  bool
		wantSub  []string
	}{
		{name: "strict off allows ownerless", strict: false, assignee: "", ack: ""},
		{name: "strict on with assignee", strict: true, assignee: "alice"},
		{name: "strict on escape hatch acknowledged", strict: true, ack: unassignedAckValue},
		{
			name:    "strict on missing both names accept and escape hatch",
			strict:  true,
			wantErr: true,
			wantSub: []string{"--assignee", "--unassigned=" + unassignedAckValue},
		},
		{
			name:    "strict on wrong escape hatch value is refused",
			strict:  true,
			ack:     "please",
			wantErr: true,
			wantSub: []string{"--unassigned=" + unassignedAckValue, "not accepted"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := createAssigneeRefusal(tc.strict, tc.assignee, tc.ack)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error %q does not name %q", err.Error(), sub)
				}
			}
		})
	}
}

func TestMissingActorRefusal(t *testing.T) {
	if err := missingActorRefusal(false, ""); err != nil {
		t.Fatalf("strict off must keep the fallback: %v", err)
	}
	if err := missingActorRefusal(true, "alice"); err != nil {
		t.Fatalf("explicit actor must pass: %v", err)
	}
	err := missingActorRefusal(true, "")
	if err == nil {
		t.Fatal("strict on with no explicit actor must refuse")
	}
	for _, sub := range []string{"--actor", "BEADS_ACTOR", "git config user.name"} {
		if !strings.Contains(err.Error(), sub) {
			t.Errorf("refusal %q does not name remedy %q", err.Error(), sub)
		}
	}
}

func TestUnassignedClaimHint(t *testing.T) {
	if hint := unassignedClaimHint("bd-1", "alice"); hint != "" {
		t.Errorf("assigned row must not hint, got %q", hint)
	}
	if hint := unassignedClaimHint("", ""); hint != "" {
		t.Errorf("empty id must not hint, got %q", hint)
	}
	hint := unassignedClaimHint("bd-1", "")
	if !strings.Contains(hint, "bd update bd-1 --claim") {
		t.Errorf("unassigned hint %q does not offer bd update --claim", hint)
	}
}
