package storage

import (
	"context"
	"encoding/json"
	"time"
)

// SyncResult contains the outcome of a Sync operation.
type SyncResult struct {
	Peer              string
	StartTime         time.Time
	EndTime           time.Time
	Fetched           bool
	Merged            bool
	Pushed            bool
	PulledCommits     int
	PushedCommits     int
	Conflicts         []Conflict
	ConflictsResolved bool
	Error             error
	PushError         error // Non-fatal push error
}

// MarshalJSON writes Error and PushError as their messages, or null.
// encoding/json would write a set error as {}.
func (r SyncResult) MarshalJSON() ([]byte, error) {
	message := func(err error) *string {
		if err == nil {
			return nil
		}
		text := err.Error()
		return &text
	}
	type fields SyncResult
	return json.Marshal(struct {
		fields
		Error     *string
		PushError *string
	}{fields(r), message(r.Error), message(r.PushError)})
}

// SyncStore provides sync operations with peers.
type SyncStore interface {
	Sync(ctx context.Context, peer string, strategy string) (*SyncResult, error)
	SyncStatus(ctx context.Context, peer string) (*SyncStatus, error)
}
