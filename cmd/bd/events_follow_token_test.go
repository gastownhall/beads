//go:build cgo

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
)

// changeTokenStore is a DoltStorage stand-in for runEventsTail's follower
// that offers both the events-journal accessor and a change token, and counts
// journal reads: each one is an engine open on the embedded store.
type changeTokenStore struct {
	storage.DoltStorage
	mu    sync.Mutex
	token string
	rows  []storage.EventsJournalRow
	reads int
	// served is the highest seq any read has returned.
	served int64
	// afterRead runs under the lock after the read numbered n has taken its
	// rows, to land a write between a read and the follower's next token.
	afterRead func(s *changeTokenStore, n int)
}

func (s *changeTokenStore) ChangeToken(context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.token, nil
}

func (s *changeTokenStore) ReadEventsJournal(_ context.Context, since int64, limit int) ([]storage.EventsJournalRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	var out []storage.EventsJournalRow
	for _, r := range s.rows {
		if limit > 0 && len(out) >= limit {
			break
		}
		if r.Seq > since {
			out = append(out, r)
			s.served = max(s.served, r.Seq)
		}
	}
	if s.afterRead != nil {
		s.afterRead(s, s.reads)
	}
	return out, nil
}

func (s *changeTokenStore) PruneEventsJournal(context.Context, int64, int, int) (int64, error) {
	return 0, errors.New("changeTokenStore does not prune")
}

// appendRow commits one journal row; bumpToken says whether the commit also
// changes the token, as every real commit does.
func (s *changeTokenStore) appendRow(seq int64, bumpToken bool) {
	s.rows = append(s.rows, storage.EventsJournalRow{Seq: seq, Op: "create", IssueID: "bd-" + strconv.FormatInt(seq, 10)})
	if bumpToken {
		s.token = "t" + strconv.FormatInt(seq, 10)
	}
}

func (s *changeTokenStore) write(seq int64, bumpToken bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendRow(seq, bumpToken)
}

func (s *changeTokenStore) counts() (reads int, served int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads, s.served
}

// waitReads waits until the follower has made n journal reads.
func (s *changeTokenStore) waitReads(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if reads, _ := s.counts(); reads >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("follower made fewer than %d journal reads within 20s", n)
			return
		}
		time.Sleep(eventFollowPollInterval)
	}
}

// waitServed waits until a read has returned seq, failing after a deadline
// generous enough for a loaded machine.
func (s *changeTokenStore) waitServed(t *testing.T, seq int64) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, served := s.counts(); served >= seq {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("no read returned seq %d within 20s", seq)
			return
		}
		time.Sleep(eventFollowPollInterval)
	}
}

// runTokenFollower runs `bd events tail --since 0 --follow --json` against
// fake with a short poll interval until during returns, and returns the seqs
// it printed.
func runTokenFollower(t *testing.T, fake *changeTokenStore, maxSkip time.Duration, during func()) []int64 {
	t.Helper()
	return runTokenFollowerLimit(t, fake, maxSkip, 0, during)
}

// runTokenFollowerLimit is runTokenFollower with `--limit`.
func runTokenFollowerLimit(t *testing.T, fake *changeTokenStore, maxSkip time.Duration, limit int, during func()) []int64 {
	t.Helper()
	t.Setenv("BD_EVENTS_JOURNAL", "1")
	oldStore, oldJSON, oldProxied := store, jsonOutput, proxiedServerMode
	oldInterval, oldMaxSkip := eventFollowPollInterval, eventFollowMaxSkip
	t.Cleanup(func() {
		store, jsonOutput, proxiedServerMode = oldStore, oldJSON, oldProxied
		eventFollowPollInterval, eventFollowMaxSkip = oldInterval, oldMaxSkip
	})
	store, jsonOutput, proxiedServerMode = fake, true, false
	eventFollowPollInterval, eventFollowMaxSkip = 10*time.Millisecond, maxSkip

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var runErr error
	out := captureStdout(t, func() error {
		go func() {
			defer cancel()
			during()
		}()
		runErr = runEventsTail(ctx, 0, limit, true)
		return nil
	})
	if runErr != nil {
		t.Fatalf("runEventsTail = %v, want nil after a clean stop\nstdout:\n%s", runErr, out)
	}
	var seqs []int64
	for _, line := range followerStdoutLines(t, out) {
		seq, _ := line["seq"].(float64)
		seqs = append(seqs, int64(seq))
	}
	return seqs
}

func wantSeqs(t *testing.T, got []int64, n int64) {
	t.Helper()
	if int64(len(got)) != n {
		t.Fatalf("follower printed seqs %v, want 1..%d in order", got, n)
	}
	for i, seq := range got {
		if seq != int64(i+1) {
			t.Fatalf("follower printed seqs %v, want 1..%d in order", got, n)
		}
	}
}

// TestEventsTailFollowDrainsPastLimitWhileTokenUnchanged: with `--limit 2`,
// a follower five rows behind on a store whose token never moves still prints
// all five promptly. A read that filled the limit may have left rows behind,
// and no token change will announce rows that were already there.
func TestEventsTailFollowDrainsPastLimitWhileTokenUnchanged(t *testing.T) {
	fake := &changeTokenStore{token: "t0"}
	for seq := int64(1); seq <= 5; seq++ {
		fake.appendRow(seq, false)
	}
	got := runTokenFollowerLimit(t, fake, time.Hour, 2, func() { time.Sleep(30 * eventFollowPollInterval) })
	wantSeqs(t, got, 5)
}

// TestEventsTailFollowIdleReadsOnlyAtStartup: with a store whose change token
// does not move, the follower makes its catch-up read and no other, however
// many ticks pass.
func TestEventsTailFollowIdleReadsOnlyAtStartup(t *testing.T) {
	fake := &changeTokenStore{token: "t0"}
	runTokenFollower(t, fake, time.Hour, func() { time.Sleep(30 * eventFollowPollInterval) })
	if reads, _ := fake.counts(); reads != 1 {
		t.Fatalf("idle follower made %d journal reads over 30 ticks, want 1 (the catch-up read)", reads)
	}
}

// TestEventsTailFollowReadsEveryTickWithoutToken: a store that offers no
// token (server mode, or a store without the capability) is read on every
// tick, as before the token existed.
func TestEventsTailFollowReadsEveryTickWithoutToken(t *testing.T) {
	fake := &changeTokenStore{}
	runTokenFollower(t, fake, time.Hour, func() {
		deadline := time.Now().Add(20 * time.Second)
		for reads, _ := fake.counts(); reads < 5 && time.Now().Before(deadline); reads, _ = fake.counts() {
			time.Sleep(eventFollowPollInterval)
		}
	})
	if reads, _ := fake.counts(); reads < 5 {
		t.Fatalf("follower without a token made %d journal reads, want one per tick", reads)
	}
}

// TestEventsTailFollowPrintsEveryRecordInOrder: records committed while the
// follower runs are all printed, in order, and the follower reads only when
// the token moved.
func TestEventsTailFollowPrintsEveryRecordInOrder(t *testing.T) {
	fake := &changeTokenStore{token: "t0"}
	got := runTokenFollower(t, fake, time.Hour, func() {
		fake.waitReads(t, 1)
		for seq := int64(1); seq <= 5; seq++ {
			fake.write(seq, true)
			fake.waitServed(t, seq)
			time.Sleep(3 * eventFollowPollInterval)
		}
	})
	wantSeqs(t, got, 5)
	if reads, _ := fake.counts(); reads != 6 {
		t.Errorf("follower made %d journal reads for 5 commits, want 6 (the catch-up read and one per commit)", reads)
	}
}

// TestEventsTailFollowReadsWhenTokenUnchangedPastMaxSkip: a commit the token
// misses is still printed, by the full read that runs once eventFollowMaxSkip
// has passed since the last one.
func TestEventsTailFollowReadsWhenTokenUnchangedPastMaxSkip(t *testing.T) {
	fake := &changeTokenStore{token: "t0"}
	got := runTokenFollower(t, fake, 5*eventFollowPollInterval, func() {
		fake.waitReads(t, 1)
		fake.write(1, false)
		fake.waitServed(t, 1)
	})
	wantSeqs(t, got, 1)
}

// TestEventsTailFollowCommitDuringReadIsNotMissed: a commit that lands after
// a read took its rows changes the token the follower compares against, so
// the next tick reads it. A token taken after the read would already include
// that commit, and the follower would skip it until eventFollowMaxSkip.
func TestEventsTailFollowCommitDuringReadIsNotMissed(t *testing.T) {
	for _, tc := range []struct {
		name string
		read int
	}{
		{"during the catch-up read", 1},
		{"during a poll read", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &changeTokenStore{token: "t0"}
			fake.afterRead = func(s *changeTokenStore, n int) {
				if n == tc.read {
					s.appendRow(int64(n), true)
				}
			}
			got := runTokenFollower(t, fake, time.Hour, func() {
				if tc.read == 2 {
					fake.waitReads(t, 1)
					fake.write(1, true)
				}
				fake.waitServed(t, int64(tc.read))
			})
			wantSeqs(t, got, int64(tc.read))
		})
	}
}

func TestFollowChangeTokenEmptyInProxiedServerMode(t *testing.T) {
	oldStore, oldProxied := store, proxiedServerMode
	t.Cleanup(func() { store, proxiedServerMode = oldStore, oldProxied })
	store = &changeTokenStore{token: "t0"}

	proxiedServerMode = false
	if got := followChangeToken(context.Background()); got != "t0" {
		t.Fatalf("followChangeToken = %q, want the store's token", got)
	}
	proxiedServerMode = true
	if got := followChangeToken(context.Background()); got != "" {
		t.Fatalf("followChangeToken in proxied-server mode = %q, want empty (read every tick)", got)
	}
}

// TestEmbeddedEventsTailFollowPrintsRecordsCreatedWhileRunning drives the
// change token end to end: a follower on an embedded workspace prints every
// issue another bd process creates while it runs, in order, so the token
// moves on a commit made by another process.
func TestEmbeddedEventsTailFollowPrintsRecordsCreatedWhileRunning(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}

	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "fol", "--skip-hooks", "--skip-agents")
	env := append(bdEnv(dir), "BD_EVENTS_JOURNAL=1")
	create := func(title string) {
		t.Helper()
		cmd := exec.Command(bd, "create", title)
		cmd.Dir = dir
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("create %s: %v\n%s", title, err, out)
		}
	}
	create("before")

	follow := exec.Command(bd, "events", "tail", "--since", "0", "--follow", "--json")
	follow.Dir = dir
	follow.Env = env
	var stdout, stderr syncBuffer
	follow.Stdout = &stdout
	follow.Stderr = &stderr
	if err := follow.Start(); err != nil {
		t.Fatalf("start follower: %v", err)
	}
	t.Cleanup(func() {
		_ = follow.Process.Kill()
		_ = follow.Wait()
	})
	titles := func() []string {
		var out []string
		for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
			var rec struct {
				Issue struct {
					Title string `json:"title"`
				} `json:"issue"`
			}
			if line != "" && json.Unmarshal([]byte(line), &rec) == nil {
				out = append(out, rec.Issue.Title)
			}
		}
		return out
	}
	waitTitles := func(n int) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for len(titles()) < n {
			if time.Now().After(deadline) {
				t.Fatalf("follower printed %v within 30s, want %d records\nstderr:\n%s", titles(), n, stderr.String())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	waitTitles(1)

	want := []string{"before", "one", "two", "three"}
	for i, title := range want[1:] {
		create(title)
		waitTitles(i + 2)
	}
	if got := titles(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("follower printed %v, want %v", got, want)
	}
}
