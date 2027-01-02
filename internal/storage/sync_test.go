package storage

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func TestSyncResultJSONCarriesErrorMessages(t *testing.T) {
	base := SyncResult{Peer: "town-beta", Fetched: true, Conflicts: []Conflict{{Field: "issues", Count: 2}}}
	failed := base
	failed.Error, failed.PushError = errors.New("merge failed"), errors.New("push refused")
	for _, tc := range []struct {
		name             string
		result           SyncResult
		wantErr, wantPsh any
	}{
		{"no error", base, nil, nil},
		{"errors", failed, "merge failed", "push refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.result)
			if err != nil {
				t.Fatal(err)
			}
			// The command prints pointers.
			if fromPointer, err := json.Marshal(&tc.result); err != nil || string(fromPointer) != string(data) {
				t.Errorf("a pointer encodes as %s (%v), a value as %s", fromPointer, err, data)
			}
			var got map[string]any
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if got["Error"] != tc.wantErr || got["PushError"] != tc.wantPsh {
				t.Errorf("Error = %v, PushError = %v, want %v and %v", got["Error"], got["PushError"], tc.wantErr, tc.wantPsh)
			}
			if got["Peer"] != "town-beta" || got["Fetched"] != true || len(got["Conflicts"].([]any)) != 1 {
				t.Errorf("other fields changed: %s", data)
			}
			if fields := reflect.TypeFor[SyncResult]().NumField(); len(got) != fields {
				t.Errorf("JSON has %d keys, want the struct's %d: %s", len(got), fields, data)
			}
		})
	}
}
