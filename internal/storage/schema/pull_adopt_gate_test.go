package schema

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/DATA-DOG/go-sqlmock"
)

// pullAdopter is fakeAdopter's adopter as `bd dolt pull`'s own open builds it
// (gastownhall/beads#8974): ExplicitPull set, and a Refresh that issues its
// fetch through db, so the in-order sqlmock pins where in the gate it runs.
// refreshes counts the calls; refreshErr, when set, is returned without
// touching db.
func pullAdopter(fa *fakeAdopter, refreshes *int, refreshErr error) *FastForwardAdopter {
	a := fa.adopter()
	a.ExplicitPull = true
	a.Refresh = func(ctx context.Context, db DBConn, remote string) error {
		*refreshes++
		if refreshErr != nil {
			return refreshErr
		}
		_, err := db.ExecContext(ctx, "CALL DOLT_FETCH(?, ?)", remote, "main")
		return err
	}
	return a
}

// expectRefreshFetch mocks the fetch pullAdopter's Refresh issues.
func expectRefreshFetch(mock sqlmock.Sqlmock, remote string) {
	mock.ExpectExec(regexp.QuoteMeta("CALL DOLT_FETCH(?, ?)")).
		WithArgs(remote, "main").
		WillReturnResult(sqlmock.NewResult(0, 0))
}

// TestExplicitPullAdoptsAMigratedRemote covers gastownhall/beads#8974 at the
// gate. A clone that upgraded bd before pulling could not adopt a remote
// another clone had already migrated: `bd dolt pull`'s own open ran this gate
// against the cached remote-tracking ref, which still showed the remote at the
// clone's schema, and on a shared store the fast-forward the pull asks for was
// suppressed even once that ref was fresh. The pull's adopter now refreshes
// the ref first and, being the explicit pull, may execute the fast-forward on
// a shared store. Every other precondition, and every refusal, is unchanged.
func TestExplicitPullAdoptsAMigratedRemote(t *testing.T) {
	floor := LastNonDeterministicMigration
	latest := LatestVersion()
	local := map[int]string{floor: "h1"}
	migrated := map[int]string{floor: "h1", latest: "h2"}

	gate := func(t *testing.T, mock sqlmock.Sqlmock, db DBConn, adopt *FastForwardAdopter) (error, string) {
		t.Helper()
		var err error
		stderr := captureStderr(t, func() {
			err = CheckSharedStoreMigrateGate(context.Background(), db, "", nil, adopt)
		})
		if merr := mock.ExpectationsWereMet(); merr != nil {
			t.Fatalf("unmet expectations: %v", merr)
		}
		return err, stderr
	}

	t.Run("the pull fetches before routing, then fast-forwards a shared store", func(t *testing.T) {
		resetConsent(t)
		t.Setenv(SmartGateEnv, "1")
		t.Setenv(AllowRemoteMigrateEnv, "0")
		db, mock, _ := sqlmock.New()
		defer db.Close()
		expectSmartFiringGate(mock, floor)
		// In order: the fetch lands after the probes that decide the gate
		// fires and before the first read of the remote's schema.
		expectRefreshFetch(mock, smartGateDefaultRemote)
		expectSmartRemoteRead(mock, local, migrated)
		expectRemoteMaxReread(mock, "", migrated) // attemptFastForward's TOCTOU re-check

		fa := &fakeAdopter{ancestorResult: true, cleanResult: true, withFastForward: true}
		refreshes := 0
		err, stderr := gate(t, mock, db, pullAdopter(fa, &refreshes, nil))
		if err != nil {
			t.Fatalf("the explicit pull must adopt a remote at latest by fast-forward, got %v", err)
		}
		if refreshes != 1 {
			t.Errorf("Refresh calls = %d, want 1", refreshes)
		}
		if fa.ffCalls != 1 {
			t.Errorf("FastForward calls = %d, want 1", fa.ffCalls)
		}
		for _, want := range []string{"fast-forwarded to remote's migrated schema", "co-resident", "#5920"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("stderr missing %q (a shared store's fast-forward must say whom it affects):\n%s", want, stderr)
			}
		}
	})

	t.Run("any other open of a shared store refuses, naming the pull", func(t *testing.T) {
		resetConsent(t)
		t.Setenv(SmartGateEnv, "1")
		t.Setenv(AllowRemoteMigrateEnv, "0")
		db, mock, _ := sqlmock.New()
		defer db.Close()
		expectSmartFiringGate(mock, floor)
		expectSmartRemoteRead(mock, local, migrated)

		fa := &fakeAdopter{ancestorResult: true, cleanResult: true, withFastForward: true}
		err, _ := gate(t, mock, db, fa.adopter())
		var gateErr *RemoteMigrateGateError
		if !errors.As(err, &gateErr) || gateErr.Decision != gateDecisionAdoptFastForward {
			t.Fatalf("want the adopt-ff stop, got %v", err)
		}
		if fa.ffCalls != 0 {
			t.Errorf("FastForward calls = %d, want 0 off the pull (#5920 suppression stands)", fa.ffCalls)
		}
		if !gateErr.PullFastForwards || !gateErr.AdoptsByPull() {
			t.Fatalf("PullFastForwards = %v, AdoptsByPull = %v; the remote is at latest, so the pull adopts it",
				gateErr.PullFastForwards, gateErr.AdoptsByPull())
		}
		msg := gateErr.UserMessage()
		if !strings.Contains(msg, "\n        bd dolt pull\n") {
			t.Errorf("the adopt-ff stop must prescribe the pull:\n%s", msg)
		}
		// bd bootstrap never replaces an existing database; on a shared
		// server it fails with "database exists" (the #8974 report).
		if strings.Contains(msg, "bd bootstrap") {
			t.Errorf("the adopt-ff stop still prescribes bd bootstrap:\n%s", msg)
		}
		if !strings.Contains(msg, "co-resident") {
			t.Errorf("a shared adopt-ff stop must say the adopted schema is every client's:\n%s", msg)
		}
		opts := gateErr.Options()
		if len(opts) != 1 || len(opts[0].Commands) != 1 || opts[0].Commands[0] != "bd dolt pull" {
			t.Errorf("Options() = %+v, want the single adopt-fast-forward option running bd dolt pull", opts)
		}
		if d := gateErr.AgentDirective(); !strings.Contains(d, "`bd dolt pull`") || !strings.Contains(d, "#5920") {
			t.Errorf("AgentDirective must name the pull and the co-resident consequence:\n%s", d)
		}
	})

	t.Run("a remote short of latest is not adopted, and the stop does not name the pull", func(t *testing.T) {
		if floor+1 >= latest {
			t.Skip("floor+1 is not below latest in this build")
		}
		resetConsent(t)
		t.Setenv(SmartGateEnv, "1")
		t.Setenv(AllowRemoteMigrateEnv, "0")
		db, mock, _ := sqlmock.New()
		defer db.Close()
		expectSmartFiringGate(mock, floor)
		expectRefreshFetch(mock, smartGateDefaultRemote)
		partial := map[int]string{floor: "h1", floor + 1: "h2"}
		expectSmartRemoteRead(mock, local, partial)

		fa := &fakeAdopter{ancestorResult: true, cleanResult: true, withFastForward: true}
		refreshes := 0
		err, _ := gate(t, mock, db, pullAdopter(fa, &refreshes, nil))
		var gateErr *RemoteMigrateGateError
		if !errors.As(err, &gateErr) || gateErr.Decision != gateDecisionAdoptFastForward {
			t.Fatalf("want the adopt-ff stop, got %v", err)
		}
		if fa.ffCalls != 0 {
			t.Errorf("FastForward calls = %d, want 0: landing short of latest leaves MigrateUp to migrate the rest in place", fa.ffCalls)
		}
		// Naming the pull here would send the operator in a loop: the pull's
		// own open stops on this same refusal.
		if gateErr.PullFastForwards || gateErr.AdoptsByPull() {
			t.Errorf("PullFastForwards = %v, AdoptsByPull = %v, want both false short of latest",
				gateErr.PullFastForwards, gateErr.AdoptsByPull())
		}
		if msg := gateErr.UserMessage(); strings.Contains(msg, "\n        bd dolt pull\n") || strings.Contains(msg, "bd bootstrap") ||
			!strings.Contains(msg, "\n        "+olderReleasePullCommand+"\n") {
			t.Errorf("the stop must name the older release's pull, not this bd's (which stops on it too) or bd bootstrap:\n%s", msg)
		}
	})

	t.Run("the pull is not consent to migrate in place", func(t *testing.T) {
		resetConsent(t)
		t.Setenv(SmartGateEnv, "1")
		t.Setenv(AllowRemoteMigrateEnv, "0")
		db, mock, _ := sqlmock.New()
		defer db.Close()
		expectSmartFiringGate(mock, floor)
		expectRefreshFetch(mock, smartGateDefaultRemote)
		// The fetched remote is level: no clone has migrated it.
		expectSmartRemoteRead(mock, local, local)

		fa := &fakeAdopter{ancestorResult: true, cleanResult: true, withFastForward: true, withAheadBehind: true}
		refreshes := 0
		err, stderr := gate(t, mock, db, pullAdopter(fa, &refreshes, nil))
		var gateErr *RemoteMigrateGateError
		if !errors.As(err, &gateErr) {
			t.Fatalf("a level remote on a shared store must still refuse the pull's open, got %v", err)
		}
		if gateErr.Decision != "" || gateErr.FallbackReason != fallbackReasonSharedStore {
			t.Errorf("Decision = %q, FallbackReason = %q, want the blunt shared-store stop", gateErr.Decision, gateErr.FallbackReason)
		}
		if fa.ffCalls != 0 {
			t.Errorf("FastForward calls = %d, want 0", fa.ffCalls)
		}
		if strings.Contains(stderr, "auto-applying") {
			t.Errorf("the first-mover auto-migrate fired on the pull's open:\n%s", stderr)
		}
	})

	t.Run("a clone with commits of its own is not fast-forwarded", func(t *testing.T) {
		resetConsent(t)
		t.Setenv(SmartGateEnv, "1")
		t.Setenv(AllowRemoteMigrateEnv, "0")
		db, mock, _ := sqlmock.New()
		defer db.Close()
		expectSmartFiringGate(mock, floor)
		expectRefreshFetch(mock, smartGateDefaultRemote)
		expectSmartRemoteRead(mock, local, migrated)

		fa := &fakeAdopter{ancestorResult: false, cleanResult: true, withFastForward: true}
		refreshes := 0
		err, _ := gate(t, mock, db, pullAdopter(fa, &refreshes, nil))
		var gateErr *RemoteMigrateGateError
		if !errors.As(err, &gateErr) || gateErr.Decision != gateDecisionAdopt {
			t.Fatalf("want the plain adopt stop, got %v", err)
		}
		if fa.ffCalls != 0 {
			t.Errorf("FastForward calls = %d, want 0 for a clone that is not a strict ancestor", fa.ffCalls)
		}
		if gateErr.AdoptsByPull() {
			t.Error("AdoptsByPull = true for a plain adopt; the pull would have to merge")
		}
	})

	t.Run("a fast-forward the merge refuses degrades to the plain adopt", func(t *testing.T) {
		resetConsent(t)
		t.Setenv(SmartGateEnv, "1")
		t.Setenv(AllowRemoteMigrateEnv, "0")
		db, mock, _ := sqlmock.New()
		defer db.Close()
		expectSmartFiringGate(mock, floor)
		expectRefreshFetch(mock, smartGateDefaultRemote)
		expectSmartRemoteRead(mock, local, migrated)
		expectRemoteMaxReread(mock, "", migrated)

		fa := &fakeAdopter{ancestorResult: true, cleanResult: true, withFastForward: true, ffErr: errors.New("cannot fast-forward")}
		refreshes := 0
		err, _ := gate(t, mock, db, pullAdopter(fa, &refreshes, nil))
		var gateErr *RemoteMigrateGateError
		if !errors.As(err, &gateErr) || gateErr.Decision != gateDecisionAdopt {
			t.Fatalf("want the plain adopt stop after a refused merge, got %v", err)
		}
	})

	t.Run("a clone with uncommitted changes is not fast-forwarded", func(t *testing.T) {
		resetConsent(t)
		t.Setenv(SmartGateEnv, "1")
		t.Setenv(AllowRemoteMigrateEnv, "0")
		db, mock, _ := sqlmock.New()
		defer db.Close()
		expectSmartFiringGate(mock, floor)
		expectRefreshFetch(mock, smartGateDefaultRemote)
		expectSmartRemoteRead(mock, local, migrated)

		// A strict ancestor of the remote, but with a dirty working set: the
		// fast-forward would have to carry or discard those changes, so it is
		// not loss-free and the pull's open must not run it.
		fa := &fakeAdopter{ancestorResult: true, cleanResult: false, withFastForward: true}
		refreshes := 0
		err, _ := gate(t, mock, db, pullAdopter(fa, &refreshes, nil))
		var gateErr *RemoteMigrateGateError
		if !errors.As(err, &gateErr) || gateErr.Decision != gateDecisionAdopt {
			t.Fatalf("want the plain adopt stop for a dirty working set, got %v", err)
		}
		if fa.ffCalls != 0 {
			t.Errorf("FastForward calls = %d, want 0 for a dirty working set", fa.ffCalls)
		}
		if fa.cleanCalls == 0 {
			t.Error("WorkingSetClean was never consulted; the dirty state was not what refused")
		}
		if gateErr.AdoptsByPull() {
			t.Error("AdoptsByPull = true for a dirty clone; the pull would not adopt it")
		}
	})

	t.Run("a failed fetch rides on the refusal, not on stderr", func(t *testing.T) {
		resetConsent(t)
		t.Setenv(SmartGateEnv, "1")
		t.Setenv(AllowRemoteMigrateEnv, "0")
		db, mock, _ := sqlmock.New()
		defer db.Close()
		expectSmartFiringGate(mock, floor)
		// No fetch reaches the database; the cached ref is still level.
		expectSmartRemoteRead(mock, local, local)

		fa := &fakeAdopter{ancestorResult: true, cleanResult: true, withFastForward: true, withAheadBehind: true}
		refreshes := 0
		err, stderr := gate(t, mock, db, pullAdopter(fa, &refreshes, errors.New("remote unreachable")))
		var gateErr *RemoteMigrateGateError
		if !errors.As(err, &gateErr) {
			t.Fatalf("want the cached-ref verdict (a refusal), got %v", err)
		}
		// Nothing on stderr: `bd dolt pull --json` prints the refusal as a
		// JSON block on stderr, and a stray line ahead of it would make that
		// stream unparseable.
		if stderr != "" {
			t.Errorf("the gate wrote to stderr on a failed fetch:\n%s", stderr)
		}
		if !strings.Contains(gateErr.RefreshError, "could not fetch origin") || !strings.Contains(gateErr.RefreshError, "remote unreachable") {
			t.Errorf("RefreshError = %q, want the remote and the cause", gateErr.RefreshError)
		}
		msg := gateErr.UserMessage()
		for _, want := range []string{"could not fetch origin", "remote unreachable", "last successful fetch", "cannot adopt until it can"} {
			if !strings.Contains(msg, want) {
				t.Errorf("UserMessage is missing %q:\n%s", want, msg)
			}
		}
	})

	t.Run("an open that does not refresh carries no fetch failure", func(t *testing.T) {
		resetConsent(t)
		t.Setenv(SmartGateEnv, "1")
		t.Setenv(AllowRemoteMigrateEnv, "0")
		db, mock, _ := sqlmock.New()
		defer db.Close()
		expectSmartFiringGate(mock, floor)
		expectSmartRemoteRead(mock, local, local)

		fa := &fakeAdopter{ancestorResult: true, cleanResult: true, withFastForward: true, withAheadBehind: true}
		err, _ := gate(t, mock, db, fa.adopter())
		var gateErr *RemoteMigrateGateError
		if !errors.As(err, &gateErr) {
			t.Fatalf("want a refusal, got %v", err)
		}
		if gateErr.RefreshError != "" || strings.Contains(gateErr.UserMessage(), "could not fetch") {
			t.Errorf("a refusal from an open without Refresh reports a fetch failure: %q", gateErr.RefreshError)
		}
	})
}

// TestExplicitPullRefreshesOnlyWhenTheGateFires pins the cost side of the
// refresh: `bd dolt pull` fetches anyway, so its open fetches only when the
// gate would otherwise fire and the smart router is about to read the ref.
// Nothing pending, no remote, forced consent and an opted-out smart gate each
// decide without that read, so they must not fetch.
func TestExplicitPullRefreshesOnlyWhenTheGateFires(t *testing.T) {
	latest := LatestVersion()

	t.Run("nothing pending", func(t *testing.T) {
		resetConsent(t)
		t.Setenv(SmartGateEnv, "1")
		db, mock, _ := sqlmock.New()
		defer db.Close()
		expectGateCurrentVersion(mock, latest)
		expectGateCurrentVersion(mock, latest)
		refreshes := 0
		if err := CheckSharedStoreMigrateGate(context.Background(), db, "", nil, pullAdopter(&fakeAdopter{}, &refreshes, nil)); err != nil {
			t.Fatalf("nothing pending must pass, got %v", err)
		}
		if refreshes != 0 {
			t.Errorf("Refresh calls = %d, want 0", refreshes)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("no remote", func(t *testing.T) {
		resetConsent(t)
		t.Setenv(SmartGateEnv, "1")
		t.Setenv(AllowRemoteMigrateEnv, "0")
		db, mock, _ := sqlmock.New()
		defer db.Close()
		expectSharedGateProbe(mock, 1, 0)
		refreshes := 0
		err := CheckSharedStoreMigrateGate(context.Background(), db, "", nil, pullAdopter(&fakeAdopter{}, &refreshes, nil))
		var gateErr *RemoteMigrateGateError
		if !errors.As(err, &gateErr) || gateErr.Decision != gateDecisionSharedNoRemote {
			t.Fatalf("want the shared-no-remote stop, got %v", err)
		}
		if refreshes != 0 {
			t.Errorf("Refresh calls = %d, want 0", refreshes)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("forced consent", func(t *testing.T) {
		resetConsent(t)
		t.Setenv(SmartGateEnv, "1")
		t.Setenv(AllowRemoteMigrateEnv, "0")
		db, mock, _ := sqlmock.New()
		defer db.Close()
		expectSharedGateProbe(mock, 1, 1)
		SetForceAllowRemoteMigrate(true)
		refreshes := 0
		var err error
		_ = captureStderr(t, func() {
			err = CheckSharedStoreMigrateGate(context.Background(), db, "", nil, pullAdopter(&fakeAdopter{}, &refreshes, nil))
		})
		if err != nil {
			t.Fatalf("--force must still unlock, got %v", err)
		}
		if refreshes != 0 {
			t.Errorf("Refresh calls = %d, want 0", refreshes)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("smart gate opted out", func(t *testing.T) {
		resetConsent(t)
		t.Setenv(SmartGateEnv, "0")
		t.Setenv(AllowRemoteMigrateEnv, "0")
		db, mock, _ := sqlmock.New()
		defer db.Close()
		expectSharedGateProbe(mock, 1, 1)
		refreshes := 0
		err := CheckSharedStoreMigrateGate(context.Background(), db, "", nil, pullAdopter(&fakeAdopter{}, &refreshes, nil))
		var gateErr *RemoteMigrateGateError
		if !errors.As(err, &gateErr) || gateErr.FallbackReason != fallbackReasonOptedOut {
			t.Fatalf("want the opted-out blunt stop, got %v", err)
		}
		if refreshes != 0 {
			t.Errorf("Refresh calls = %d, want 0", refreshes)
		}
		// With the router off the pull cannot adopt, so the stop must not
		// send the operator to it.
		if gateErr.AdoptsByPull() {
			t.Error("AdoptsByPull = true with the smart gate opted out")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
}

// TestAdoptsByPull pins which refusals may name `bd dolt pull` as the adopt
// route (gastownhall/beads#8974), and that each surface follows it: the blunt
// stop's adopt bullet and option, and the adopt-ff stop's command.
func TestAdoptsByPull(t *testing.T) {
	for _, tc := range []struct {
		name string
		e    RemoteMigrateGateError
		want bool
	}{
		{name: "blunt, shared store", e: RemoteMigrateGateError{Shared: true, FallbackReason: fallbackReasonSharedStore}, want: true},
		{name: "blunt, unreadable remote state", e: RemoteMigrateGateError{FallbackReason: fallbackReasonUnreadableState}, want: true},
		{name: "blunt, below the convergence floor", e: RemoteMigrateGateError{FallbackReason: fallbackReasonBelowFloor}, want: true},
		{name: "blunt, unparseable BD_SMART_GATE", e: RemoteMigrateGateError{FallbackReason: fallbackReasonUnparseableEnv}, want: true},
		{name: "blunt, smart gate opted out", e: RemoteMigrateGateError{FallbackReason: fallbackReasonOptedOut}, want: false},
		{name: "blunt, proxied", e: RemoteMigrateGateError{Shared: true, Proxied: true, FallbackReason: fallbackReasonSharedStore}, want: false},
		{name: "data-behind", e: RemoteMigrateGateError{FallbackReason: fallbackReasonDataBehind}, want: false},
		{name: "adopt-ff at latest", e: RemoteMigrateGateError{Shared: true, Decision: gateDecisionAdoptFastForward, PullFastForwards: true}, want: true},
		{name: "adopt-ff off latest", e: RemoteMigrateGateError{Shared: true, Decision: gateDecisionAdoptFastForward}, want: false},
		{name: "adopt-ff at latest, proxied", e: RemoteMigrateGateError{Shared: true, Proxied: true, Decision: gateDecisionAdoptFastForward, PullFastForwards: true}, want: false},
		// A managed-local workspace runs the pull, but its pull does not take a
		// schema migration from the remote.
		{name: "blunt, managed-local proxied", e: RemoteMigrateGateError{Shared: true, Proxied: true, PullRunsHere: true, FallbackReason: fallbackReasonSharedStore}, want: false},
		{name: "adopt-ff at latest, managed-local proxied", e: RemoteMigrateGateError{Shared: true, Proxied: true, PullRunsHere: true, Decision: gateDecisionAdoptFastForward, PullFastForwards: true}, want: false},
		{name: "plain adopt", e: RemoteMigrateGateError{Shared: true, Decision: gateDecisionAdopt}, want: false},
		{name: "fork-skew", e: RemoteMigrateGateError{Decision: gateDecisionForkSkew, SkewVersions: []int{70}}, want: false},
		{name: "shared-no-remote", e: RemoteMigrateGateError{Shared: true, Decision: gateDecisionSharedNoRemote}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.e
			e.CurrentVersion, e.LatestVersion, e.Pending = 66, 67, 1
			if got := e.AdoptsByPull(); got != tc.want {
				t.Fatalf("AdoptsByPull() = %v, want %v", got, tc.want)
			}
			if e.Decision != "" || e.IsDataBehind() {
				return
			}
			// The blunt stop: its adopt bullet and option follow the
			// predicate, and the proxied body keeps its own wording.
			msg := e.UserMessage()
			var adoptCmds []string
			for _, o := range e.Options() {
				if strings.HasPrefix(o.ID, "adopt") {
					adoptCmds = o.Commands
				}
			}
			switch {
			case tc.want:
				if !strings.Contains(msg, "\n        bd dolt pull\n") || strings.Contains(msg, "bd bootstrap") {
					t.Errorf("the blunt stop must adopt by pulling, not re-cloning:\n%s", msg)
				}
				if len(adoptCmds) != 1 || adoptCmds[0] != "bd dolt pull" {
					t.Errorf("adopt option commands = %v, want [bd dolt pull]", adoptCmds)
				}
			case e.Proxied:
				if strings.Contains(msg, "\n        bd dolt pull\n") || len(adoptCmds) != 0 {
					t.Errorf("a proxied workspace refuses the pull; it must not be prescribed here (commands %v):\n%s", adoptCmds, msg)
				}
			default:
				// With the smart gate opted out this bd's pull cannot adopt,
				// and bd bootstrap never replaces an existing database, so the
				// stop names the older release's pull. That pull's binary is
				// not one this bd can name, so its option carries no command.
				if !strings.Contains(msg, "\n        "+olderReleasePullCommand+"\n") || strings.Contains(msg, "bd bootstrap") || strings.Contains(msg, "\n        bd dolt pull\n") {
					t.Errorf("with the smart gate opted out the stop must name the older release's pull:\n%s", msg)
				}
				if adoptCmds == nil || len(adoptCmds) != 0 {
					t.Errorf("adopt option commands = %#v, want an empty list", adoptCmds)
				}
			}
		})
	}
}

// TestAnnotateConsentRefusal covers the refusal a gate that passed leaves to
// MigrateUp (gastownhall/beads#8974). On an unshared store whose cached ref
// still looks level, a pull whose fetch failed passes the gate's first-mover
// arm, and MigrateUp's migration-consent check refuses instead. That refusal
// is all the operator sees, so the adopter's fetch failure goes on it: without
// it, nothing says why the pull did not adopt.
func TestAnnotateConsentRefusal(t *testing.T) {
	floor := LastNonDeterministicMigration
	local := map[int]string{floor: "h1"}
	consentRefusal := func() (*MigrateConsentError, error) {
		e := &MigrateConsentError{CurrentVersion: floor, LatestVersion: floor + 1, Pending: 1}
		return e, fmt.Errorf("embeddeddolt: migrate: %w", e)
	}

	t.Run("a failed fetch on a gate that passes reaches the consent refusal", func(t *testing.T) {
		resetConsent(t)
		t.Setenv(SmartGateEnv, "1")
		t.Setenv(AllowRemoteMigrateEnv, "0")
		db, mock, _ := sqlmock.New()
		defer db.Close()
		expectSmartFiringGate(mock, floor)
		// No fetch reaches the database; the cached ref is still level.
		expectSmartRemoteRead(mock, local, local)

		fa := &fakeAdopter{ancestorResult: true, cleanResult: true, withFastForward: true, withAheadBehind: true}
		refreshes := 0
		adopt := pullAdopter(fa, &refreshes, errors.New("remote unreachable"))
		var err error
		stderr := captureStderr(t, func() {
			err = CheckRemoteMigrateGateWithAdopt(context.Background(), db, adopt)
		})
		if err != nil {
			t.Fatalf("an unshared clone level with its cached ref passes the gate as a first-mover, got %v", err)
		}
		if merr := mock.ExpectationsWereMet(); merr != nil {
			t.Fatalf("unmet expectations: %v", merr)
		}
		if refreshes != 1 || !strings.Contains(stderr, "auto-applying") {
			t.Fatalf("fixture: Refresh calls = %d, want 1, and the first-mover arm; stderr:\n%s", refreshes, stderr)
		}

		consentErr, wrapped := consentRefusal()
		adopt.AnnotateConsentRefusal(wrapped)
		if want := "could not fetch origin: remote unreachable"; consentErr.RefreshError != want {
			t.Fatalf("RefreshError = %q, want %q", consentErr.RefreshError, want)
		}
		msg := consentErr.UserMessage()
		for _, want := range []string{
			"Note: this pull could not fetch origin: remote unreachable",
			"another clone has already migrated and pushed",
			"run `bd dolt pull` again",
		} {
			if !strings.Contains(msg, want) {
				t.Errorf("UserMessage is missing %q:\n%s", want, msg)
			}
		}
	})

	t.Run("a later fetch that succeeds clears the failure", func(t *testing.T) {
		calls := 0
		adopt := &FastForwardAdopter{Refresh: func(context.Context, DBConn, string) error {
			calls++
			if calls == 1 {
				return errors.New("remote unreachable")
			}
			return nil
		}}
		if got := refreshCachedRemoteRef(context.Background(), nil, "", adopt); got == "" {
			t.Fatal("fixture: the first Refresh did not fail")
		}
		if got := refreshCachedRemoteRef(context.Background(), nil, "", adopt); got != "" {
			t.Fatalf("refreshCachedRemoteRef = %q after a fetch that succeeded, want \"\"", got)
		}
		consentErr, wrapped := consentRefusal()
		adopt.AnnotateConsentRefusal(wrapped)
		if consentErr.RefreshError != "" {
			t.Errorf("RefreshError = %q after a fetch that succeeded", consentErr.RefreshError)
		}
	})

	t.Run("no fetch failure, or no consent refusal, changes nothing", func(t *testing.T) {
		failed := &FastForwardAdopter{Refresh: func(context.Context, DBConn, string) error {
			return errors.New("remote unreachable")
		}}
		_ = refreshCachedRemoteRef(context.Background(), nil, "", failed)
		// Neither panics nor touches an error that is not a consent refusal.
		failed.AnnotateConsentRefusal(nil)
		failed.AnnotateConsentRefusal(errors.New("embeddeddolt: migrate: something else"))

		for name, adopt := range map[string]*FastForwardAdopter{
			"nil adopter":                nil,
			"an adopter without Refresh": {},
		} {
			consentErr, wrapped := consentRefusal()
			adopt.AnnotateConsentRefusal(wrapped)
			if consentErr.RefreshError != "" || strings.Contains(consentErr.UserMessage(), "could not fetch") {
				t.Errorf("%s: the consent refusal reports a fetch failure: %q", name, consentErr.RefreshError)
			}
		}
	})
}

// skippedPeerFetch is how a refusal records a fetch the pull's open skipped
// because origin is a federation peer with stored credentials
// (ErrRefreshSkippedForPeer).
const skippedPeerFetch = "did not fetch origin: origin is a federation peer with stored credentials, which bd cannot use before the database is open"

// TestRefreshSkippedForAFederationPeer covers how the pull's open records a
// fetch its Refresh skipped because the remote is a federation peer with stored
// credentials (ErrRefreshSkippedForPeer, embedded mode's pull): as skipped, with
// the peer's name, so a refusal can name the fetch that works instead of asking
// for this one to be fixed. Only the sentinel is a skip. Any other error is a
// failed fetch, recorded as before whatever its text says, and so is every
// error of server mode's Refresh, which fetches with the stored pair and never
// returns the sentinel.
func TestRefreshSkippedForAFederationPeer(t *testing.T) {
	consentRefusal := func() (*MigrateConsentError, error) {
		e := &MigrateConsentError{CurrentVersion: 65, LatestVersion: 69, Pending: 4}
		return e, fmt.Errorf("embeddeddolt: migrate: %w", e)
	}
	for _, tc := range []struct {
		name        string
		remote      string
		err         error
		wantFailure string
		wantPeer    string
	}{
		{"the sentinel", "", ErrRefreshSkippedForPeer, skippedPeerFetch, "origin"},
		{"the sentinel, wrapped", "", fmt.Errorf("refresh: %w", ErrRefreshSkippedForPeer), skippedPeerFetch, "origin"},
		{"the sentinel, for another remote", "upstream", ErrRefreshSkippedForPeer,
			"did not fetch upstream: upstream is a federation peer with stored credentials, which bd cannot use before the database is open", "upstream"},
		{"a failed fetch", "", errors.New("remote unreachable"), "could not fetch origin: remote unreachable", ""},
		{"an error that only reads like the skip", "", errors.New("origin is a federation peer with stored credentials, which this fetch cannot use"),
			"could not fetch origin: origin is a federation peer with stored credentials, which this fetch cannot use", ""},
		{"a fetch that succeeded", "", nil, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adopt := &FastForwardAdopter{Refresh: func(context.Context, DBConn, string) error { return tc.err }}
			if got := refreshCachedRemoteRef(context.Background(), nil, tc.remote, adopt); got != tc.wantFailure {
				t.Errorf("refreshCachedRemoteRef = %q, want %q", got, tc.wantFailure)
			}
			if got := adopt.skippedPeer(); got != tc.wantPeer {
				t.Errorf("skippedPeer = %q, want %q", got, tc.wantPeer)
			}
			consentErr, wrapped := consentRefusal()
			adopt.AnnotateConsentRefusal(wrapped)
			if consentErr.RefreshError != tc.wantFailure || consentErr.RefreshSkippedPeer != tc.wantPeer {
				t.Errorf("consent refusal RefreshError = %q, RefreshSkippedPeer = %q; want %q, %q",
					consentErr.RefreshError, consentErr.RefreshSkippedPeer, tc.wantFailure, tc.wantPeer)
			}
		})
	}

	t.Run("each refresh replaces what the last one recorded", func(t *testing.T) {
		results := []error{ErrRefreshSkippedForPeer, errors.New("remote unreachable"), ErrRefreshSkippedForPeer, nil}
		adopt := &FastForwardAdopter{Refresh: func(context.Context, DBConn, string) error {
			err := results[0]
			results = results[1:]
			return err
		}}
		for _, want := range []struct{ failure, peer string }{
			{skippedPeerFetch, "origin"},
			{"could not fetch origin: remote unreachable", ""},
			{skippedPeerFetch, "origin"},
			{"", ""},
		} {
			if got := refreshCachedRemoteRef(context.Background(), nil, "", adopt); got != want.failure || adopt.skippedPeer() != want.peer {
				t.Errorf("refreshCachedRemoteRef = %q with skippedPeer %q, want %q with %q", got, adopt.skippedPeer(), want.failure, want.peer)
			}
		}
	})

	t.Run("a nil adopter skipped nothing", func(t *testing.T) {
		var adopt *FastForwardAdopter
		if got := adopt.skippedPeer(); got != "" {
			t.Errorf("skippedPeer = %q on a nil adopter", got)
		}
	})
}

// TestMigrateConsentRefreshNotes pins the consent refusal's note on the pull's
// own fetch. A failed fetch keeps its note, byte for byte. A fetch skipped for
// a federation peer gets its own note: fixing the fetch and pulling again
// cannot help, since every pull's open skips it, so the note names the fetch
// that works, with the release the database was last used with, and the pull
// to run after it.
func TestMigrateConsentRefreshNotes(t *testing.T) {
	base := MigrateConsentError{CurrentVersion: 65, LatestVersion: 69, Pending: 4}
	plain := base.UserMessage()

	failed := base
	failed.RefreshError = "could not fetch origin: remote unreachable"
	if got, want := failed.UserMessage(), plain+"\n"+
		"Note: this pull could not fetch origin: remote unreachable,\n"+
		"so it could not check whether another clone has already migrated and pushed.\n"+
		"If one has, fix the fetch and run `bd dolt pull` again to adopt that\n"+
		"migration instead of consenting here.\n"; got != want {
		t.Errorf("failed fetch: UserMessage =\n%s\nwant\n%s", got, want)
	}

	skipped := base
	skipped.RefreshError = skippedPeerFetch
	skipped.RefreshSkippedPeer = "origin"
	got := skipped.UserMessage()
	if want := plain + "\n" +
		"Note: this pull did not fetch origin: origin is a federation peer with stored\n" +
		"credentials, which bd cannot use before the database is open. It decided from\n" +
		"the last fetch, so it could not check whether another clone has already\n" +
		"migrated and pushed, and running `bd dolt pull` again will not fetch either.\n" +
		"If one may have, do not consent here: fetch origin with the bd release this\n" +
		"database was last used with (with bd 1.3 or later,\n" +
		"`bd federation status --peer origin` fetches it with the stored credentials),\n" +
		"then run `bd dolt pull` again with this release.\n"; got != want {
		t.Errorf("skipped fetch: UserMessage =\n%s\nwant\n%s", got, want)
	}
	// The note opens with what RefreshError (and so --json) reports.
	if words := strings.Join(strings.Fields(got), " "); !strings.Contains(words, "Note: this pull "+skippedPeerFetch+". ") {
		t.Errorf("the skipped-fetch note does not open with RefreshError %q:\n%s", skippedPeerFetch, got)
	}
	if strings.Contains(got, "fix the fetch") {
		t.Errorf("the skipped-fetch note asks for the skipped fetch to be fixed:\n%s", got)
	}
}

// TestRemoteMigrateGateRefreshNotes pins the same two notes on the gate's own
// refusals, in both places the blunt stop that adopts by pulling carries one:
// its adopt bullet and its closing note. A failed fetch keeps both texts byte
// for byte; a fetch skipped for a federation peer names the fetch that works.
func TestRemoteMigrateGateRefreshNotes(t *testing.T) {
	const (
		failedBullet = "" +
			"      This pull could not fetch the remote just now (see the note below),\n" +
			"      and it cannot adopt until it can.\n"
		failedNote = "\n" +
			"  Note: this command could not fetch origin: remote unreachable, so this stop reflects\n" +
			"  the last successful fetch. Adopting a migration another clone pushed\n" +
			"  needs that fetch to work: fix the remote's reachability or credentials,\n" +
			"  then run `bd dolt pull` again.\n"
		skippedBullet = "" +
			"      This pull did not fetch the remote (see the note below), and running\n" +
			"      it again will not fetch either.\n"
		skippedNote = "\n" +
			"  Note: this command did not fetch origin: origin is a federation peer with\n" +
			"  stored credentials, which bd cannot use before the database is open, so\n" +
			"  this stop reflects the last fetch, and running `bd dolt pull` again will\n" +
			"  not fetch either. To adopt a migration another clone pushed, fetch origin\n" +
			"  with the bd release this database was last used with (with bd 1.3 or\n" +
			"  later, `bd federation status --peer origin` fetches it with the stored\n" +
			"  credentials), then run `bd dolt pull` again with this release.\n"
	)
	base := RemoteMigrateGateError{CurrentVersion: 66, LatestVersion: 67, Pending: 1, FallbackReason: fallbackReasonUnreadableState}
	if !base.AdoptsByPull() {
		t.Fatal("fixture: the blunt stop for an unreadable remote state does not adopt by pulling")
	}
	plainNotes := base.Notes()

	failed := base
	failed.RefreshError = "could not fetch origin: remote unreachable"
	if got := failed.Notes(); got != plainNotes+failedNote {
		t.Errorf("failed fetch: Notes =\n%s\nwant\n%s", got, plainNotes+failedNote)
	}
	if msg := failed.UserMessage(); !strings.Contains(msg, failedBullet) || strings.Contains(msg, skippedBullet) {
		t.Errorf("failed fetch: the adopt bullet is not the failed-fetch one:\n%s", msg)
	}

	skipped := base
	skipped.RefreshError = skippedPeerFetch
	skipped.RefreshSkippedPeer = "origin"
	if got := skipped.Notes(); got != plainNotes+skippedNote {
		t.Errorf("skipped fetch: Notes =\n%s\nwant\n%s", got, plainNotes+skippedNote)
	}
	msg := skipped.UserMessage()
	if !strings.Contains(msg, skippedBullet) {
		t.Errorf("skipped fetch: the adopt bullet is not the skipped-fetch one:\n%s", msg)
	}
	for _, unwanted := range []string{"reachability or credentials", "cannot adopt until it can"} {
		if strings.Contains(msg, unwanted) {
			t.Errorf("skipped fetch: the stop still asks for the skipped fetch to be fixed (%q):\n%s", unwanted, msg)
		}
	}
}

// TestGateRefusalsCarryASkippedPeerFetch drives the gate, as embedded mode's
// pull opens it (unshared), to each refusal it can build after the pull's
// Refresh ran, with a Refresh that skips the fetch for a federation peer: each
// refusal says the fetch was skipped, and for which peer. The same refusals
// after a failed fetch carry the failure, as before, and no skip.
func TestGateRefusalsCarryASkippedPeerFetch(t *testing.T) {
	floor := LastNonDeterministicMigration
	latest := LatestVersion()
	local := map[int]string{floor: "h1"}
	migrated := map[int]string{floor: "h1", latest: "h2"}
	for _, tc := range []struct {
		name     string
		remote   map[int]string
		fa       fakeAdopter
		reread   bool // the fast-forward's TOCTOU re-read of the remote
		decision string
	}{
		{name: "adopt, the clone has commits of its own", remote: migrated,
			fa: fakeAdopter{ancestorResult: false, cleanResult: true, withFastForward: true}, decision: gateDecisionAdopt},
		{name: "adopt, the fast-forward was refused", remote: migrated, reread: true,
			fa: fakeAdopter{ancestorResult: true, cleanResult: true, withFastForward: true, ffErr: errors.New("cannot fast-forward")}, decision: gateDecisionAdopt},
		{name: "adopt-ff, no fast-forward wired", remote: migrated,
			fa: fakeAdopter{ancestorResult: true, cleanResult: true}, decision: gateDecisionAdoptFastForward},
		{name: "fork skew", remote: map[int]string{floor: "h-other", latest: "h2"},
			fa: fakeAdopter{ancestorResult: true, cleanResult: true, withFastForward: true}, decision: gateDecisionForkSkew},
		{name: "blunt, no remote schema to read", remote: map[int]string{},
			fa: fakeAdopter{ancestorResult: true, cleanResult: true, withFastForward: true}, decision: ""},
	} {
		for _, refresh := range []struct {
			name        string
			err         error
			wantFailure string
			wantPeer    string
		}{
			{"skipped for a peer", ErrRefreshSkippedForPeer, skippedPeerFetch, "origin"},
			{"failed", errors.New("remote unreachable"), "could not fetch origin: remote unreachable", ""},
		} {
			t.Run(tc.name+"/"+refresh.name, func(t *testing.T) {
				resetConsent(t)
				t.Setenv(SmartGateEnv, "1")
				t.Setenv(AllowRemoteMigrateEnv, "0")
				db, mock, _ := sqlmock.New()
				defer db.Close()
				expectSmartFiringGate(mock, floor)
				// The Refresh returns without touching the database.
				expectSmartRemoteRead(mock, local, tc.remote)
				if tc.reread {
					expectRemoteMaxReread(mock, "", tc.remote)
				}
				fa := tc.fa
				refreshes := 0
				var err error
				_ = captureStderr(t, func() {
					err = CheckRemoteMigrateGateWithAdopt(context.Background(), db, pullAdopter(&fa, &refreshes, refresh.err))
				})
				if merr := mock.ExpectationsWereMet(); merr != nil {
					t.Fatalf("unmet expectations: %v", merr)
				}
				var gateErr *RemoteMigrateGateError
				if !errors.As(err, &gateErr) || gateErr.Decision != tc.decision {
					t.Fatalf("want the %q stop, got %v", tc.decision, err)
				}
				if refreshes != 1 {
					t.Errorf("Refresh calls = %d, want 1", refreshes)
				}
				if gateErr.RefreshError != refresh.wantFailure || gateErr.RefreshSkippedPeer != refresh.wantPeer {
					t.Errorf("RefreshError = %q, RefreshSkippedPeer = %q; want %q, %q",
						gateErr.RefreshError, gateErr.RefreshSkippedPeer, refresh.wantFailure, refresh.wantPeer)
				}
				msg := gateErr.UserMessage()
				if hasSkipNote := strings.Contains(msg, "`bd federation status --peer origin`"); hasSkipNote != (refresh.wantPeer != "") {
					t.Errorf("the refusal names the peer's fetch = %v, want %v:\n%s", hasSkipNote, refresh.wantPeer != "", msg)
				}
			})
		}
	}
}

// TestSkippedPeerFetchReachesTheConsentRefusal is TestAnnotateConsentRefusal's
// path for a fetch skipped for a federation peer: embedded mode's pull, on a
// clone whose cached ref still looks level, passes the gate as a first-mover,
// and MigrateUp's consent check refuses. That refusal is all the operator sees,
// so it is the one that must say the fetch was skipped and which fetch works.
func TestSkippedPeerFetchReachesTheConsentRefusal(t *testing.T) {
	floor := LastNonDeterministicMigration
	local := map[int]string{floor: "h1"}
	resetConsent(t)
	t.Setenv(SmartGateEnv, "1")
	t.Setenv(AllowRemoteMigrateEnv, "0")
	db, mock, _ := sqlmock.New()
	defer db.Close()
	expectSmartFiringGate(mock, floor)
	expectSmartRemoteRead(mock, local, local)

	fa := &fakeAdopter{ancestorResult: true, cleanResult: true, withFastForward: true, withAheadBehind: true}
	refreshes := 0
	adopt := pullAdopter(fa, &refreshes, ErrRefreshSkippedForPeer)
	var err error
	stderr := captureStderr(t, func() {
		err = CheckRemoteMigrateGateWithAdopt(context.Background(), db, adopt)
	})
	if err != nil {
		t.Fatalf("an unshared clone level with its cached ref passes the gate as a first-mover, got %v", err)
	}
	if merr := mock.ExpectationsWereMet(); merr != nil {
		t.Fatalf("unmet expectations: %v", merr)
	}
	if refreshes != 1 || !strings.Contains(stderr, "auto-applying") {
		t.Fatalf("fixture: Refresh calls = %d, want 1, and the first-mover arm; stderr:\n%s", refreshes, stderr)
	}

	consentErr := &MigrateConsentError{CurrentVersion: floor, LatestVersion: floor + 1, Pending: 1}
	adopt.AnnotateConsentRefusal(fmt.Errorf("embeddeddolt: migrate: %w", consentErr))
	if consentErr.RefreshError != skippedPeerFetch || consentErr.RefreshSkippedPeer != "origin" {
		t.Fatalf("RefreshError = %q, RefreshSkippedPeer = %q; want %q, %q",
			consentErr.RefreshError, consentErr.RefreshSkippedPeer, skippedPeerFetch, "origin")
	}
	msg := consentErr.UserMessage()
	for _, want := range []string{
		"Note: this pull did not fetch origin: origin is a federation peer with stored\n",
		"running `bd dolt pull` again will not fetch either.\n",
		"(with bd 1.3 or later,\n`bd federation status --peer origin` fetches it with the stored credentials),\n",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("UserMessage is missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "fix the fetch") {
		t.Errorf("the refusal asks for the skipped fetch to be fixed:\n%s", msg)
	}
}

// TestAdoptByPullUnderLocalOnly covers the adopt route under dolt.local-only
// (gastownhall/beads#8974): a plain `bd dolt pull` fetches nothing there, so a
// refusal that adopts by pulling has to name the pull that syncs anyway
// (LocalOnlyPullCommand), on every surface. Naming the plain pull sends the
// operator to a command whose open stops on the same refusal, and turning the
// setting off first cannot run here: `bd config unset` opens the store this
// refusal blocks.
func TestAdoptByPullUnderLocalOnly(t *testing.T) {
	floor := LastNonDeterministicMigration
	local := map[int]string{floor: "h1"}
	migrated := map[int]string{floor: "h1", LatestVersion(): "h2"}
	localOnlyPull := []string{LocalOnlyPullCommand}

	// Both stops that adopt by pulling, as the gate builds them on a shared
	// store: adopt-ff from a migrated remote, the blunt shared-store stop
	// from a level one.
	for _, stop := range []struct {
		name     string
		remote   map[int]string
		decision string
	}{
		{name: "adopt-ff", remote: migrated, decision: gateDecisionAdoptFastForward},
		{name: "blunt", remote: local, decision: ""},
	} {
		for _, disabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("the gate stamps remote sync disabled=%v on the %s stop", disabled, stop.name), func(t *testing.T) {
				resetConsent(t)
				SetRemoteSyncDisabled(disabled)
				t.Setenv(SmartGateEnv, "1")
				t.Setenv(AllowRemoteMigrateEnv, "0")
				db, mock, _ := sqlmock.New()
				defer db.Close()
				expectSmartFiringGate(mock, floor)
				expectSmartRemoteRead(mock, local, stop.remote)

				fa := &fakeAdopter{ancestorResult: true, cleanResult: true, withFastForward: true, withAheadBehind: true}
				err := CheckSharedStoreMigrateGate(context.Background(), db, "", nil, fa.adopter())
				var gateErr *RemoteMigrateGateError
				if !errors.As(err, &gateErr) || gateErr.Decision != stop.decision || !gateErr.AdoptsByPull() {
					t.Fatalf("want the %s stop, adopting by pulling, got %v", stop.name, err)
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatalf("unmet expectations: %v", err)
				}
				if gateErr.RemoteSyncDisabled != disabled {
					t.Fatalf("RemoteSyncDisabled = %v, want %v", gateErr.RemoteSyncDisabled, disabled)
				}
				wantCmds := []string{"bd dolt pull"}
				if disabled {
					wantCmds = localOnlyPull
				}
				var adoptCmds []string
				for _, o := range gateErr.Options() {
					if strings.HasPrefix(o.ID, "adopt") {
						adoptCmds = o.Commands
					}
				}
				if !slices.Equal(adoptCmds, wantCmds) {
					t.Errorf("adopt option commands = %v, want %v", adoptCmds, wantCmds)
				}
			})
		}
	}

	for _, tc := range []struct {
		name string
		e    RemoteMigrateGateError
	}{
		{name: "blunt, shared store", e: RemoteMigrateGateError{Shared: true, FallbackReason: fallbackReasonSharedStore}},
		{name: "blunt, unreadable remote state", e: RemoteMigrateGateError{FallbackReason: fallbackReasonUnreadableState}},
		{name: "adopt-ff at latest", e: RemoteMigrateGateError{Shared: true, Decision: gateDecisionAdoptFastForward, PullFastForwards: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.e
			e.CurrentVersion, e.LatestVersion, e.Pending = 66, 67, 1
			adoptCommands := func() []string {
				for _, o := range e.Options() {
					if strings.HasPrefix(o.ID, "adopt") {
						return o.Commands
					}
				}
				return nil
			}

			// Remote sync on: the pull alone, and no word of the setting.
			if msg := e.UserMessage(); strings.Contains(msg, "dolt.local-only") || !strings.Contains(msg, "\n        bd dolt pull\n") {
				t.Errorf("with remote sync on the stop must name the pull alone:\n%s", msg)
			}
			if got := adoptCommands(); !slices.Equal(got, []string{"bd dolt pull"}) {
				t.Errorf("adopt option commands = %v with remote sync on, want [bd dolt pull]", got)
			}

			e.RemoteSyncDisabled = true
			if !e.AdoptsByPull() {
				t.Fatal("AdoptsByPull = false under dolt.local-only; the route is still the pull, once remote sync is on")
			}
			msg := e.UserMessage()
			if want := "\n        " + LocalOnlyPullCommand + "\n"; !strings.Contains(msg, want) {
				t.Errorf("the stop must name the pull that syncs under dolt.local-only (want %q):\n%s", want, msg)
			}
			if strings.Contains(msg, "bd config") {
				t.Errorf("the stop prescribes a bd config command, which opens the store this refusal blocks:\n%s", msg)
			}
			if !strings.Contains(msg, "Remote sync is off for") || !strings.Contains(msg, "dolt.local-only=true") {
				t.Errorf("the stop must say why the pull alone does not adopt:\n%s", msg)
			}
			if got := adoptCommands(); !slices.Equal(got, localOnlyPull) {
				t.Errorf("adopt option commands = %v, want %v", got, localOnlyPull)
			}
			for _, o := range e.Options() {
				if strings.HasPrefix(o.ID, "adopt") && !strings.Contains(o.Risk, "leaving the setting as it is") {
					t.Errorf("adopt option risk must say the pull overrides dolt.local-only once: %q", o.Risk)
				}
			}
			if e.Decision == gateDecisionAdoptFastForward {
				if d := e.AgentDirective(); !strings.Contains(d, LocalOnlyPullCommand) {
					t.Errorf("AgentDirective must name the pull that syncs under dolt.local-only:\n%s", d)
				}
			}
		})
	}

	t.Run("a stop that does not adopt by pulling is unchanged", func(t *testing.T) {
		for name, e := range map[string]RemoteMigrateGateError{
			"opted out":           {FallbackReason: fallbackReasonOptedOut},
			"adopt-ff off latest": {Shared: true, Decision: gateDecisionAdoptFastForward},
			"plain adopt":         {Shared: true, Decision: gateDecisionAdopt},
		} {
			e.CurrentVersion, e.LatestVersion, e.Pending = 66, 67, 1
			e.RemoteSyncDisabled = true
			// The plain adopt stop's text, and the opted-out stop's, adopt by
			// pulling with the older release, which reads dolt.local-only
			// too, so they name the override (TestPlainAdoptStopBody,
			// TestOptedOutBluntStopBody). Their options are pinned here.
			namesOlderReleasePull := e.Decision == gateDecisionAdopt || e.FallbackReason == fallbackReasonOptedOut ||
				(e.Decision == gateDecisionAdoptFastForward && !e.AdoptsByPull())
			if msg := e.UserMessage(); !namesOlderReleasePull && strings.Contains(msg, "dolt.local-only") {
				t.Errorf("%s: names turning remote sync back on, though it does not adopt by pulling:\n%s", name, msg)
			}
			for _, o := range e.Options() {
				if slices.Contains(o.Commands, LocalOnlyPullCommand) {
					t.Errorf("%s: option %s runs %q", name, o.ID, LocalOnlyPullCommand)
				}
			}
		}
	})
}

// plainAdoptHeader is the plain adopt stop's summary line, pinned byte for
// byte: TestPlainAdoptStopBody changes the guidance under it, and the line
// that names the stop must stay as it is.
const plainAdoptHeader = "refusing to migrate a remote-backed database (v66 -> v74): the remote is already migrated — adopt it instead of migrating here (#4259)\n"

// plainAdoptBodyUnshared is the plain adopt stop's body in embedded mode and
// on a server bd runs for this one workspace, pinned byte for byte.
const plainAdoptBodyUnshared = "\n" +
	"  The remote has already been migrated by another clone. Do NOT migrate here —\n" +
	"  adopt the remote's migrated database instead. This clone may have unpushed\n" +
	"  commits or uncommitted changes — this bd could not confirm a fast-forward to\n" +
	"  the remote — so its `bd dolt pull` stops on this same refusal. Pull with the\n" +
	"  bd release you upgraded from, after saving a copy with it if you want one\n" +
	"  (`<older bd> export --all -o backup.jsonl`):\n" +
	"        <older bd> dolt pull\n" +
	"  That pull merges the migrated database with this clone's own work and\n" +
	"  migrates nothing itself. If it reports conflicts, resolve them with that\n" +
	"  release: `--strategy ours|theirs` on the pull (embedded storage) or\n" +
	"  `bd conflicts resolve` (a server store). Then use this bd, or the release\n" +
	"  that migrated the remote if this one refuses the database: the older\n" +
	"  release refuses it once it holds the newer schema.\n" +
	"  Without the older release, follow\n" +
	"  https://beads.gascity.com/recovery/upgrade#another-clone-already-migrated\n"

// plainAdoptBodyShared is the body on a shared server (or one bd does not
// run): the unshared body plus the co-resident consequence.
const plainAdoptBodyShared = "\n" +
	"  The remote has already been migrated by another clone. Do NOT migrate here —\n" +
	"  adopt the remote's migrated database instead. This clone may have unpushed\n" +
	"  commits or uncommitted changes — this bd could not confirm a fast-forward to\n" +
	"  the remote — so its `bd dolt pull` stops on this same refusal. Pull with the\n" +
	"  bd release you upgraded from, after saving a copy with it if you want one\n" +
	"  (`<older bd> export --all -o backup.jsonl`):\n" +
	"        <older bd> dolt pull\n" +
	"  That pull merges the migrated database with this clone's own work and\n" +
	"  migrates nothing itself. If it reports conflicts, resolve them with that\n" +
	"  release: `--strategy ours|theirs` on the pull (embedded storage) or\n" +
	"  `bd conflicts resolve` (a server store). Then use this bd, or the release\n" +
	"  that migrated the remote if this one refuses the database: the older\n" +
	"  release refuses it once it holds the newer schema.\n" +
	"  This database is served to co-resident bd clients, so the merged schema is\n" +
	"  theirs too: any still on an older bd will refuse it until upgraded (#5920).\n" +
	"  Without the older release, follow\n" +
	"  https://beads.gascity.com/recovery/upgrade#another-clone-already-migrated\n"

// plainAdoptBodyLocalOnly is the unshared body under dolt.local-only, where
// the older release's plain pull fetches nothing.
const plainAdoptBodyLocalOnly = "\n" +
	"  The remote has already been migrated by another clone. Do NOT migrate here —\n" +
	"  adopt the remote's migrated database instead. This clone may have unpushed\n" +
	"  commits or uncommitted changes — this bd could not confirm a fast-forward to\n" +
	"  the remote — so its `bd dolt pull` stops on this same refusal. Pull with the\n" +
	"  bd release you upgraded from, after saving a copy with it if you want one\n" +
	"  (`<older bd> export --all -o backup.jsonl`). Remote sync is off for this\n" +
	"  project (dolt.local-only=true), so a plain pull fetches nothing; this one\n" +
	"  syncs for that run only and leaves the setting as it is:\n" +
	"        BD_DOLT_LOCAL_ONLY=false <older bd> dolt pull\n" +
	"  That pull merges the migrated database with this clone's own work and\n" +
	"  migrates nothing itself. If it reports conflicts, resolve them with that\n" +
	"  release: `--strategy ours|theirs` on the pull (embedded storage) or\n" +
	"  `bd conflicts resolve` (a server store). Then use this bd, or the release\n" +
	"  that migrated the remote if this one refuses the database: the older\n" +
	"  release refuses it once it holds the newer schema.\n" +
	"  Without the older release, follow\n" +
	"  https://beads.gascity.com/recovery/upgrade#another-clone-already-migrated\n"

// plainAdoptBodyProxied is the body in proxied-server mode, whose front door
// refuses `bd dolt pull` on every release.
const plainAdoptBodyProxied = "\n" +
	"  The remote has already been migrated by another clone. Do NOT migrate here —\n" +
	"  adopt the remote's migrated database instead, by pulling it with the bd\n" +
	"  release you upgraded from, after saving a copy with it if you want one\n" +
	"  (`<older bd> export --all -o backup.jsonl`). The pull cannot be run from\n" +
	"  here: this workspace is in proxied-server mode, which refuses `bd dolt pull`\n" +
	"  at the front door (proxy.dolt_pull.unsupported). Run it where the database\n" +
	"  lives: on the server host, from a workspace with direct access to that\n" +
	"  database:\n" +
	"        <older bd> dolt pull\n" +
	"  That pull merges the migrated database with this clone's own work and\n" +
	"  migrates nothing itself. If it reports conflicts, resolve them with that\n" +
	"  release: `--strategy ours|theirs` on the pull (embedded storage) or\n" +
	"  `bd conflicts resolve` (a server store). Then use this bd, or the release\n" +
	"  that migrated the remote if this one refuses the database: the older\n" +
	"  release refuses it once it holds the newer schema.\n" +
	"  This database is served to co-resident bd clients, so the merged schema is\n" +
	"  theirs too: any still on an older bd will refuse it until upgraded (#5920).\n" +
	"  Without the older release, follow\n" +
	"  https://beads.gascity.com/recovery/upgrade#another-clone-already-migrated\n"

// managedLocalAdoptBlockText is the manual adopt route a managed-local
// proxied-server workspace's adopt stops print: its pull runs, but does not
// take a schema migration from the remote (#6656), so the route is Dolt's own
// pull with the proxy stopped, the 1.4.0-rc.4 known issue's route.
const managedLocalAdoptBlockText = "" +
	"  This proxied-server workspace's `bd dolt pull` does not take a schema\n" +
	"  migration from the remote: it would change the schema underneath the\n" +
	"  library clients connected to this proxy (#6656). `bd bootstrap` never\n" +
	"  replaces an existing database. If this clone has nothing unpushed, adopt\n" +
	"  the remote by hand:\n" +
	"    1. Stop every client of this workspace: anything that runs bd here,\n" +
	"       and the library clients connected to this proxy.\n" +
	"    2. Run `bd dolt stop`.\n" +
	"    3. In the database's directory under the root `bd dolt status` prints\n" +
	"       (by default `.beads/dolt/<database>`), run:\n" +
	"        dolt pull origin main\n" +
	"    4. Run a bd command: it restarts the proxy.\n" +
	"  If this clone has unpushed work, follow\n" +
	"  https://beads.gascity.com/recovery/upgrade#another-clone-already-migrated\n"

// plainAdoptBodyManagedLocal is the body on a managed-local proxied-server
// workspace.
const plainAdoptBodyManagedLocal = "\n" +
	"  The remote has already been migrated by another clone. Do NOT migrate here —\n" +
	"  adopt the remote's migrated database instead.\n" +
	managedLocalAdoptBlockText +
	"  This database is served to co-resident bd clients, so the adopted schema is\n" +
	"  theirs too: any still on an older bd will refuse it until upgraded (#5920).\n"

// assertBootstrapOnlyInline fails when msg names `bd bootstrap` anywhere but
// inside the managed-local sentence that says it never replaces an existing
// database: Gas City reads a line that is only `bd bootstrap` as advice to
// re-clone.
func assertBootstrapOnlyInline(t *testing.T, msg string) {
	t.Helper()
	for _, line := range strings.Split(msg, "\n") {
		if strings.Trim(strings.TrimSpace(line), `",`) == "bd bootstrap" {
			t.Errorf("a line of its own names bd bootstrap:\n%s", msg)
		}
	}
	if n, m := strings.Count(msg, "bd bootstrap"), strings.Count(msg, "`bd bootstrap` never"); n != m {
		t.Errorf("bd bootstrap is named %d times, %d of them in the never-replaces sentence:\n%s", n, m, msg)
	}
}

// TestPlainAdoptStopBody pins the plain adopt stop in every mode that prints
// it. Its remedy used to be `bd bootstrap`, which never replaces an existing
// database (gastownhall/beads#8974), and "push first", which cannot work once
// the remote holds the migration: this bd's push stops on this refusal and the
// older release's is rejected as a non-fast-forward. It now names the pull
// with the release this clone used before, which merges the migrated database
// with the clone's own work. The summary line is unchanged.
func TestPlainAdoptStopBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		e    RemoteMigrateGateError
		want string
	}{
		{name: "embedded, or a server bd runs for this workspace", e: RemoteMigrateGateError{}, want: plainAdoptBodyUnshared},
		{name: "shared server", e: RemoteMigrateGateError{Shared: true}, want: plainAdoptBodyShared},
		{name: "proxied-server", e: RemoteMigrateGateError{Shared: true, Proxied: true}, want: plainAdoptBodyProxied},
		{name: "dolt.local-only", e: RemoteMigrateGateError{RemoteSyncDisabled: true}, want: plainAdoptBodyLocalOnly},
		{
			name: "dolt.local-only, shared server",
			e:    RemoteMigrateGateError{Shared: true, RemoteSyncDisabled: true},
			want: strings.Replace(plainAdoptBodyLocalOnly,
				"  Without the older release",
				"  This database is served to co-resident bd clients, so the merged schema is\n"+
					"  theirs too: any still on an older bd will refuse it until upgraded (#5920).\n"+
					"  Without the older release", 1),
		},
		{
			// The pull runs on the server host, not under this workspace's
			// settings, so the proxied body names no override.
			name: "dolt.local-only, proxied-server",
			e:    RemoteMigrateGateError{Shared: true, Proxied: true, RemoteSyncDisabled: true},
			want: plainAdoptBodyProxied,
		},
		{name: "managed-local proxied-server", e: RemoteMigrateGateError{Shared: true, Proxied: true, PullRunsHere: true}, want: plainAdoptBodyManagedLocal},
		{name: "dolt.local-only, managed-local proxied-server", e: RemoteMigrateGateError{Shared: true, Proxied: true, PullRunsHere: true, RemoteSyncDisabled: true}, want: plainAdoptBodyManagedLocal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.e
			e.CurrentVersion, e.LatestVersion, e.Pending = 66, 74, 8
			e.Decision = gateDecisionAdopt
			msg := e.UserMessage()
			if got := e.Error() + "\n"; got != plainAdoptHeader {
				t.Errorf("summary line changed:\n got: %q\nwant: %q", got, plainAdoptHeader)
			}
			for _, phrase := range []string{"refusing to migrate a remote-backed database", "the remote is already migrated"} {
				if !strings.Contains(e.Error(), phrase) {
					t.Errorf("summary line lost %q: %s", phrase, e.Error())
				}
			}
			if want := plainAdoptHeader + tc.want; msg != want {
				t.Errorf("UserMessage changed.\n got:\n%s\nwant:\n%s", msg, want)
			}
			// None of these adopts an existing clone in this state.
			dead := []string{"bd bootstrap", "Push first", "bd dolt push", "re-clon", "\n        bd dolt pull\n"}
			if e.PullRunsHere {
				// The managed-local block says bootstrap does not adopt.
				dead = dead[1:]
				assertBootstrapOnlyInline(t, msg)
				for _, refused := range []string{"proxy.dolt_pull.unsupported", "server host", "direct access", "<older bd>"} {
					if strings.Contains(msg, refused) {
						t.Errorf("the managed-local stop names %q:\n%s", refused, msg)
					}
				}
			}
			for _, d := range dead {
				if strings.Contains(msg, d) {
					t.Errorf("the stop still names %q:\n%s", d, msg)
				}
			}
			// The copy step names the older release, which reads its own
			// schema: this bd's export refuses one that lacks columns its
			// reads select. And no release is named by number.
			for _, unwanted := range []string{"`bd export", "1.4.x", "nothing to migrate"} {
				if strings.Contains(msg, unwanted) {
					t.Errorf("the stop names %q:\n%s", unwanted, msg)
				}
			}
			for _, line := range strings.Split(msg[len(plainAdoptHeader):], "\n") {
				if n := utf8.RuneCountInString(line); n > 80 {
					t.Errorf("line is %d columns wide, want at most 80: %q", n, line)
				}
			}
		})
	}

	// Notes still follow the body: a failed fetch on the pull's own open is
	// what says the stop may predate the remote's latest state.
	t.Run("notes follow the body", func(t *testing.T) {
		e := RemoteMigrateGateError{CurrentVersion: 66, LatestVersion: 74, Pending: 8, Decision: gateDecisionAdopt,
			RefreshError: "could not fetch origin"}
		if got, want := e.UserMessage(), plainAdoptHeader+plainAdoptBodyUnshared+e.Notes(); got != want || e.Notes() == "" {
			t.Errorf("UserMessage = %q, want the body followed by the refresh note %q", got, e.Notes())
		}
	})
}

// optedOutBluntBody is the blunt stop's body with the smart gate opted out
// (BD_SMART_GATE=0), pinned byte for byte. This bd's pull cannot adopt there,
// and the re-clone it used to name, `bd bootstrap`, never replaces an
// existing database, so its adopt bullet names the older release's pull.
const optedOutBluntBody = "\n" +
	"  This database syncs with a remote. Applying schema migrations on more than\n" +
	"  one clone independently forks the schema so `bd dolt pull` can no longer\n" +
	"  merge — the break is silent and unrecoverable.\n" +
	"\n" +
	"  Choose one:\n" +
	"    • You are the designated migrator (only ONE machine should be): migrate,\n" +
	"      then publish the migrated database to the remote:\n" +
	"        bd migrate schema --force\n" +
	"        (or BD_ALLOW_REMOTE_MIGRATE=1 bd migrate schema in scripted/CI use)\n" +
	"        bd dolt push\n" +
	"    • Another machine has already migrated and pushed: adopt its database\n" +
	"      instead of migrating here. With the smart gate off this bd's pull\n" +
	"      cannot adopt it, so pull with the bd release you upgraded from, after\n" +
	"      saving a copy with it if you want one\n" +
	"      (`<older bd> export --all -o backup.jsonl`):\n" +
	"        <older bd> dolt pull\n" +
	"      That pull brings this clone the migrated database, merging any work of\n" +
	"      its own, and migrates nothing itself.\n" +
	"\n" +
	"  Several machines on one remote? Only ONE migrates. Get every other clone\n" +
	"  fully in sync on its current binary, then after the migrator pushes run\n" +
	"  `bd dolt pull` on each before upgrading it — its upgrade then has nothing\n" +
	"  to migrate and needs no re-clone.\n"

// TestOptedOutBluntStopBody pins the blunt stop with the smart gate opted
// out, whose adopt bullet named `bd bootstrap` for a clone that has a
// database. Its summary line is unchanged.
func TestOptedOutBluntStopBody(t *testing.T) {
	const header = "refusing to auto-apply 8 pending schema migrations to a remote-backed database (v66 -> v74): migrating clones independently forks the schema (#4259)\n"
	localOnly := strings.Replace(optedOutBluntBody,
		"      (`<older bd> export --all -o backup.jsonl`):\n"+
			"        <older bd> dolt pull\n",
		"      (`<older bd> export --all -o backup.jsonl`). Remote sync is off for\n"+
			"      this project (dolt.local-only=true), so a plain pull fetches nothing;\n"+
			"      this one syncs for that run only and leaves the setting as it is:\n"+
			"        BD_DOLT_LOCAL_ONLY=false <older bd> dolt pull\n", 1)
	for _, tc := range []struct {
		name string
		e    RemoteMigrateGateError
		body string
	}{
		{name: "smart gate opted out", e: RemoteMigrateGateError{FallbackReason: fallbackReasonOptedOut}, body: optedOutBluntBody},
		{name: "smart gate opted out, dolt.local-only", e: RemoteMigrateGateError{FallbackReason: fallbackReasonOptedOut, RemoteSyncDisabled: true}, body: localOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.e
			e.CurrentVersion, e.LatestVersion, e.Pending = 66, 74, 8
			if got := e.Error() + "\n"; got != header {
				t.Errorf("summary line changed:\n got: %q\nwant: %q", got, header)
			}
			msg := e.UserMessage()
			if want := header + tc.body + e.Notes(); msg != want {
				t.Errorf("UserMessage changed.\n got:\n%s\nwant:\n%s", msg, want)
			}
			for _, dead := range []string{"bd bootstrap", "Push first", "re-clone from the remote", "`bd export", "1.4.x", "nothing to migrate"} {
				if strings.Contains(msg, dead) {
					t.Errorf("the stop still names %q:\n%s", dead, msg)
				}
			}
			for _, line := range strings.Split(tc.body, "\n") {
				if n := utf8.RuneCountInString(line); n > 80 {
					t.Errorf("line is %d columns wide, want at most 80: %q", n, line)
				}
			}
		})
	}
}

// TestNoOptionSendsAnExistingCloneToBootstrap covers the --json options and
// agent directives of the stops whose adopt option ran `bd bootstrap` for a
// clone that has a database: the plain adopt stop, the adopt-fast-forward
// stop where this bd's pull does not adopt, and the blunt stop with the
// smart gate opted out. Bootstrap never replaces an existing database, and
// the pull that adopts is the older release's, so those options carry no
// command, and the route is in their risk and in the directive. Only values
// change: every option keeps its id, and commands stays a list. The fork-skew
// option is the one that still names bootstrap; its route is the fork
// recovery's, which is pinned elsewhere.
func TestNoOptionSendsAnExistingCloneToBootstrap(t *testing.T) {
	for _, tc := range []struct {
		name string
		e    RemoteMigrateGateError
		// ids are the option ids, unchanged by this fix.
		ids []string
		// noCommand is the option that carries no command, and route what
		// its risk and the directive must say.
		noCommand string
		route     []string
		// directive is what the agent directive must say; empty means the
		// older release's route.
		directive string
	}{
		{name: "plain adopt", e: RemoteMigrateGateError{Decision: gateDecisionAdopt},
			ids: []string{"adopt"}, noCommand: "adopt", route: []string{"the bd release this clone was upgraded from", "`<older bd> dolt pull`"}},
		{name: "plain adopt, shared server", e: RemoteMigrateGateError{Decision: gateDecisionAdopt, Shared: true},
			ids: []string{"adopt"}, noCommand: "adopt", route: []string{"the bd release this clone was upgraded from", "co-resident"}},
		{name: "plain adopt, dolt.local-only", e: RemoteMigrateGateError{Decision: gateDecisionAdopt, RemoteSyncDisabled: true},
			ids: []string{"adopt"}, noCommand: "adopt", route: []string{"`" + localOnlyPullOverride + " <older bd> dolt pull`"}},
		{name: "plain adopt, proxied-server", e: RemoteMigrateGateError{Decision: gateDecisionAdopt, Shared: true, Proxied: true},
			ids: []string{"adopt"}, noCommand: "adopt", route: []string{"server host", "proxy.dolt_pull.unsupported", "the bd release this clone was upgraded from"}},
		{name: "adopt-ff off this bd's schema", e: RemoteMigrateGateError{Decision: gateDecisionAdoptFastForward},
			ids: []string{"adopt-fast-forward"}, noCommand: "adopt-fast-forward", route: []string{"the bd release this clone was upgraded from", "fast-forwards it"}},
		{name: "adopt-ff off this bd's schema, shared server", e: RemoteMigrateGateError{Decision: gateDecisionAdoptFastForward, Shared: true},
			ids: []string{"adopt-fast-forward"}, noCommand: "adopt-fast-forward", route: []string{"the bd release this clone was upgraded from"}},
		{name: "adopt-ff, proxied-server", e: RemoteMigrateGateError{Decision: gateDecisionAdoptFastForward, Shared: true, Proxied: true, PullFastForwards: true},
			ids: []string{"adopt-fast-forward"}, noCommand: "adopt-fast-forward", route: []string{"server host"}},
		{name: "blunt, smart gate opted out", e: RemoteMigrateGateError{FallbackReason: fallbackReasonOptedOut},
			ids: []string{"migrate", "adopt"}, noCommand: "adopt", route: []string{SmartGateEnv + "=0", "the bd release this clone was upgraded from"}},
		// A managed-local proxied workspace runs the pull, but no release's
		// pull adopts there: the route is the manual one.
		{name: "plain adopt, managed-local proxied-server", e: RemoteMigrateGateError{Decision: gateDecisionAdopt, Shared: true, Proxied: true, PullRunsHere: true},
			ids: []string{"adopt"}, noCommand: "adopt", route: []string{ManagedLocalNoAdoptReason, ManagedLocalAdoptRoute, "co-resident"}, directive: ManagedLocalAdoptRoute},
		{name: "adopt-ff, managed-local proxied-server", e: RemoteMigrateGateError{Decision: gateDecisionAdoptFastForward, Shared: true, Proxied: true, PullRunsHere: true, PullFastForwards: true},
			ids: []string{"adopt-fast-forward"}, noCommand: "adopt-fast-forward", route: []string{ManagedLocalNoAdoptReason, ManagedLocalAdoptRoute}, directive: ManagedLocalAdoptRoute},
		{name: "blunt, managed-local proxied-server", e: RemoteMigrateGateError{Shared: true, Proxied: true, PullRunsHere: true, FallbackReason: fallbackReasonSharedStore},
			ids: []string{"migrate", "adopt"}, noCommand: "adopt", route: []string{ManagedLocalNoAdoptReason, ManagedLocalAdoptRoute}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.e
			e.CurrentVersion, e.LatestVersion, e.Pending = 66, 74, 8
			var ids []string
			for _, o := range e.Options() {
				ids = append(ids, o.ID)
				if o.Commands == nil {
					t.Errorf("option %s: commands is nil, which encodes as null; it must stay a list", o.ID)
				}
				for _, c := range o.Commands {
					if strings.Contains(c, "bd bootstrap") || strings.Contains(c, "<") {
						t.Errorf("option %s runs %q: an existing clone is never adopted by bd bootstrap, and a command must be runnable", o.ID, c)
					}
				}
				if o.ID != tc.noCommand {
					continue
				}
				if len(o.Commands) != 0 {
					t.Errorf("option %s commands = %q, want none: no command this bd runs adopts this clone", o.ID, o.Commands)
				}
				for _, want := range tc.route {
					if !strings.Contains(o.Risk, want) {
						t.Errorf("option %s risk is missing %q: %s", o.ID, want, o.Risk)
					}
				}
			}
			if !slices.Equal(ids, tc.ids) {
				t.Errorf("option ids = %q, want %q", ids, tc.ids)
			}
			d := e.AgentDirective()
			for _, unwanted := range []string{"auto-run bd bootstrap", "auto-running bd bootstrap", "re-clones and replaces"} {
				if strings.Contains(d, unwanted) {
					t.Errorf("AgentDirective still names %q:\n%s", unwanted, d)
				}
			}
			directive := tc.directive
			if directive == "" {
				directive = "the bd release this clone was upgraded from"
			}
			if e.Decision != "" && !strings.Contains(d, directive) {
				t.Errorf("AgentDirective does not name the route %q:\n%s", directive, d)
			}
			if e.PullRunsHere {
				for _, surface := range []string{d, fmt.Sprint(e.Options())} {
					for _, refused := range []string{"proxy.dolt_pull.unsupported", "proxy.dolt_push.unsupported", "server host", "direct access", "<older bd>"} {
						if strings.Contains(surface, refused) {
							t.Errorf("managed-local surface names %q:\n%s", refused, surface)
						}
					}
				}
			}
		})
	}

	// The fork-skew option and the proxied blunt adopt option are not part of
	// this change; their values are pinned as they were.
	fork := (&RemoteMigrateGateError{Decision: gateDecisionForkSkew, SkewVersions: []int{70}}).Options()
	if len(fork) != 1 || fork[0].ID != "reconcile-fork" || !slices.Equal(fork[0].Commands, []string{"bd export --all -o backup.jsonl", "bd bootstrap"}) {
		t.Errorf("fork-skew options changed: %+v", fork)
	}
	proxied := (&RemoteMigrateGateError{Shared: true, Proxied: true, FallbackReason: fallbackReasonSharedStore}).Options()
	if len(proxied) != 2 || proxied[1].ID != "adopt-on-server-host" ||
		proxied[1].Risk != "re-clones and replaces the local database; push or export unpushed work first or it is lost; on this shared server it also promotes the schema for every co-resident client, and clients still on an older bd will refuse the database until upgraded" {
		t.Errorf("proxied blunt options changed: %+v", proxied)
	}
	// On a managed-local workspace the designated migrator pushes from here.
	managed := (&RemoteMigrateGateError{Shared: true, Proxied: true, PullRunsHere: true, FallbackReason: fallbackReasonSharedStore}).Options()
	if len(managed) != 2 || !slices.Equal(managed[0].Commands, []string{SharedConsentCommandForced, "bd dolt push"}) ||
		!strings.Contains(managed[0].When, "library client") || managed[1].ID != "adopt" {
		t.Errorf("managed-local blunt options = %+v", managed)
	}
}

// dataBehindPlainSHA256 is the SHA-256 of the data-behind stop's whole payload
// without dolt.local-only (dataBehindPayload), per storage mode and shape,
// taken from the code before the stop learned that setting. Before then the
// local-only payloads hashed the same as these.
var dataBehindPlainSHA256 = map[string]string{
	"unshared/fast-forward": "7dab21736463857fecc3b0ab745c707de1182d94c961b223487429f7b8fb0cd3",
	"unshared/diverged":     "20410d19eeeb5ae4e620b43816227d45ebb137d8f1648e4ba52c64a2bd611b4a",
	"shared/fast-forward":   "135f2aef7c34a2a72cba48d4b88a2de59a93364ccd3ba9191582f11dfb8700b4",
	"shared/diverged":       "ffc3e1841bf966b2267c6b983f638f765b08dbd772b81a5982613332eaec4c39",
	"proxied/fast-forward":  "65a2c2555630e210bd94711ffbb87ac76a7651f086b782f618b976aefd108585",
	"proxied/diverged":      "7a25c85855e9474a349139bf61b0dc5e13b8be732a011c098df0ddcdd643bf44",
}

// dataBehindPayload is everything the data-behind stop says: its text block,
// its agent directive and its options, NUL-separated.
func dataBehindPayload(t *testing.T, e RemoteMigrateGateError) string {
	t.Helper()
	opts, err := json.Marshal(e.Options())
	if err != nil {
		t.Fatal(err)
	}
	return e.UserMessage() + "\x00" + e.AgentDirective() + "\x00" + string(opts)
}

// TestDataBehindStopUnderLocalOnly covers the data-behind stop under
// dolt.local-only (gastownhall/beads#8995) in every storage mode it reaches:
// embedded and a server bd runs for this workspace (unshared), a shared
// server, and proxied-server mode, where the pull runs on the server host. A
// plain pull prints "Nothing to pull." under that setting, so the stop's
// remedy was a loop. It now names the pull that syncs anyway in its text
// block, its note, its directive and its option, and differs from the plain
// stop by exactly that. The plain stop is unchanged.
func TestDataBehindStopUnderLocalOnly(t *testing.T) {
	for _, mode := range []struct {
		name, key       string
		shared, proxied bool
	}{
		{name: "embedded", key: "unshared"},
		{name: "server bd runs for this workspace", key: "unshared"},
		{name: "shared server", key: "shared", shared: true},
		{name: "proxied-server", key: "proxied", shared: true, proxied: true},
	} {
		for _, diverged := range []bool{false, true} {
			shape := "fast-forward"
			if diverged {
				shape = "diverged"
			}
			t.Run(mode.name+"/"+shape, func(t *testing.T) {
				plain := RemoteMigrateGateError{CurrentVersion: 66, LatestVersion: 74, Pending: 8,
					FallbackReason: fallbackReasonDataBehind, DataDiverged: diverged, Shared: mode.shared, Proxied: mode.proxied}
				lo := plain
				lo.RemoteSyncDisabled = true

				if got, want := fmt.Sprintf("%x", sha256.Sum256([]byte(dataBehindPayload(t, plain)))), dataBehindPlainSHA256[mode.key+"/"+shape]; got != want {
					t.Errorf("the plain stop changed (payload sha256 %s, want %s):\n%s", got, want, dataBehindPayload(t, plain))
				}
				if plain.DataBehindPull() != DataBehindRemedyCommand || lo.DataBehindPull() != LocalOnlyPullCommand {
					t.Errorf("DataBehindPull = %q / %q, want %q / %q", plain.DataBehindPull(), lo.DataBehindPull(), DataBehindRemedyCommand, LocalOnlyPullCommand)
				}

				msg := lo.UserMessage()
				for _, want := range []string{
					"\n        " + LocalOnlyPullCommand + "\n",
					"Remote sync is off for this project\n  (dolt.local-only=true), so a plain pull fetches nothing",
					"Run `" + LocalOnlyPullCommand + "`",
				} {
					if !strings.Contains(msg, want) {
						t.Errorf("the local-only stop is missing %q:\n%s", want, msg)
					}
				}
				if strings.Contains(msg, "\n        "+DataBehindRemedyCommand+"\n") {
					t.Errorf("the local-only stop still prescribes the plain pull, which fetches nothing:\n%s", msg)
				}
				if d := lo.AgentDirective(); !strings.Contains(d, "The remedy is `"+LocalOnlyPullCommand+"`") || !strings.Contains(d, "dolt.local-only=true") {
					t.Errorf("the local-only directive does not name the pull that syncs:\n%s", d)
				}
				opts, plainOpts := lo.Options(), plain.Options()
				if len(opts) != len(plainOpts) {
					t.Fatalf("options = %+v, want the %d options of the plain stop", opts, len(plainOpts))
				}
				for i := range opts {
					if opts[i].ID != plainOpts[i].ID || opts[i].When != plainOpts[i].When {
						t.Errorf("option %d changed id or precondition: %+v, want %+v", i, opts[i], plainOpts[i])
					}
					if i > 0 && (opts[i].Risk != plainOpts[i].Risk || !slices.Equal(opts[i].Commands, plainOpts[i].Commands)) {
						t.Errorf("option %s changed: %+v, want %+v", opts[i].ID, opts[i], plainOpts[i])
					}
				}
				if !slices.Equal(opts[0].Commands, []string{LocalOnlyPullCommand}) || !strings.Contains(opts[0].Risk, "dolt.local-only") {
					t.Errorf("the pull option = %+v, want it to run %q and say why", opts[0], LocalOnlyPullCommand)
				}
				// Every pull the local-only stop names carries the override,
				// the strategy pull a diverged clone resolves conflicts with
				// included.
				if diverged {
					if !strings.Contains(msg, "the same pull with `--strategy ours|theirs`") {
						t.Errorf("the local-only diverged stop does not name the strategy pull as that same pull:\n%s", msg)
					}
					if !strings.Contains(opts[0].Risk, LocalOnlyPullCommand+" --strategy ours|theirs") {
						t.Errorf("the local-only diverged risk does not carry the override on the strategy pull: %s", opts[0].Risk)
					}
				}
				for _, plainStrategy := range []string{"`bd dolt pull --strategy", "(bd dolt pull --strategy"} {
					if strings.Contains(msg, plainStrategy) || strings.Contains(opts[0].Risk, plainStrategy) {
						t.Errorf("the local-only stop names the plain %q, which fetches nothing:\n%s\n%s", plainStrategy, msg, opts[0].Risk)
					}
				}

				// It differs from the plain stop by exactly the pull it names.
				back := strings.NewReplacer(
					"  Pull first — that is the whole remedy. Remote sync is off for this project\n"+
						"  (dolt.local-only=true), so a plain pull fetches nothing; this one syncs for\n"+
						"  that run only and leaves the setting as it is:\n",
					"  Pull first — that is the whole remedy:\n",
					"  finish before retrying (the same pull with `--strategy ours|theirs` decides\n"+
						"  them in bulk on embedded storage; `bd conflicts resolve` on a server store).\n",
					"  finish before retrying (`bd dolt pull --strategy ours|theirs` decides them\n"+
						"  in bulk on embedded storage; `bd conflicts resolve` on a server store).\n",
					LocalOnlyPullCommand, DataBehindRemedyCommand,
				).Replace(msg)
				if back != plain.UserMessage() {
					t.Errorf("the local-only stop differs from the plain one by more than its pull:\n got:\n%s\nwant:\n%s", back, plain.UserMessage())
				}
				// Every line this text adds fits in 80 columns.
				plainLines := map[string]bool{}
				for _, line := range strings.Split(plain.UserMessage(), "\n") {
					plainLines[line] = true
				}
				for _, line := range strings.Split(msg, "\n") {
					if plainLines[line] || strings.HasPrefix(line, "  Smart gate") {
						continue
					}
					if n := utf8.RuneCountInString(line); n > 80 {
						t.Errorf("line is %d columns wide, want at most 80: %q", n, line)
					}
				}
			})
		}
	}
}

// olderReleaseFastForwardBodyUnshared is the adopt-fast-forward stop's body
// where this bd's pull does not adopt (the remote is not at this bd's
// schema), pinned byte for byte. It used to name `bd bootstrap`.
const olderReleaseFastForwardBodyUnshared = "\n" +
	"  The remote has already been migrated by another clone, and this clone's local\n" +
	"  history is a strict ancestor of the remote's with a clean working set — nothing\n" +
	"  local would be lost by adopting it. The remote is not at this bd's schema, so\n" +
	"  this bd's `bd dolt pull` stops on this same refusal rather than fast-forward.\n" +
	"  Pull with the bd release you upgraded from:\n" +
	"        <older bd> dolt pull\n" +
	"  That pull fast-forwards this clone to the remote's migrated database and\n" +
	"  migrates nothing itself. Then use this bd, or the release\n" +
	"  that migrated the remote if this one refuses the database: the older\n" +
	"  release refuses it once it holds the newer schema.\n" +
	"  Without the older release, follow\n" +
	"  https://beads.gascity.com/recovery/upgrade#another-clone-already-migrated\n"

// TestOlderReleaseFastForwardStopBody pins the adopt-fast-forward stop where
// this bd's pull does not adopt, in every mode: the remote is not at this
// bd's schema, or the workspace is proxied-server. It names the older
// release's pull, as its --json option and directive do, never bd bootstrap.
func TestOlderReleaseFastForwardStopBody(t *testing.T) {
	const header = "refusing to migrate a remote-backed database (v66 -> v74): the remote is already migrated and this clone can fast-forward to it losslessly — adopt instead of migrating here (#4259)\n"
	shared := strings.Replace(olderReleaseFastForwardBodyUnshared, "  Without the older release",
		"  This database is served to co-resident bd clients, so the adopted schema is\n"+
			"  theirs too: any still on an older bd will refuse it until upgraded (#5920).\n"+
			"  Without the older release", 1)
	localOnly := strings.Replace(olderReleaseFastForwardBodyUnshared,
		"  Pull with the bd release you upgraded from:\n"+
			"        <older bd> dolt pull\n",
		"  Pull with the bd release you upgraded from. Remote sync is off for this\n"+
			"  project (dolt.local-only=true), so a plain pull fetches nothing; this one\n"+
			"  syncs for that run only and leaves the setting as it is:\n"+
			"        BD_DOLT_LOCAL_ONLY=false <older bd> dolt pull\n", 1)
	proxied := strings.Replace(shared,
		"  local would be lost by adopting it. The remote is not at this bd's schema, so\n"+
			"  this bd's `bd dolt pull` stops on this same refusal rather than fast-forward.\n"+
			"  Pull with the bd release you upgraded from:\n",
		"  local would be lost by adopting it. The pull that adopts it cannot be run from\n"+
			"  here: this workspace is in proxied-server mode, which refuses `bd dolt pull`\n"+
			"  at the front door (proxy.dolt_pull.unsupported). Run it where the database\n"+
			"  lives, on the server host, from a workspace with direct access to that\n"+
			"  database, with the bd release you upgraded from:\n", 1)
	// A managed-local workspace runs the pull, but no release's pull adopts
	// there, so the body gives the manual route.
	managedLocal := "\n" +
		"  The remote has already been migrated by another clone, and this clone's local\n" +
		"  history is a strict ancestor of the remote's with a clean working set — nothing\n" +
		"  local would be lost by adopting it. Do NOT migrate here.\n" +
		managedLocalAdoptBlockText +
		"  This database is served to co-resident bd clients, so the adopted schema is\n" +
		"  theirs too: any still on an older bd will refuse it until upgraded (#5920).\n"
	for _, tc := range []struct {
		name string
		e    RemoteMigrateGateError
		body string
	}{
		{name: "embedded, or a server bd runs for this workspace", e: RemoteMigrateGateError{}, body: olderReleaseFastForwardBodyUnshared},
		{name: "shared server", e: RemoteMigrateGateError{Shared: true}, body: shared},
		{name: "dolt.local-only", e: RemoteMigrateGateError{RemoteSyncDisabled: true}, body: localOnly},
		{name: "proxied-server", e: RemoteMigrateGateError{Shared: true, Proxied: true}, body: proxied},
		{name: "proxied-server, remote at latest", e: RemoteMigrateGateError{Shared: true, Proxied: true, PullFastForwards: true}, body: proxied},
		{name: "managed-local proxied-server", e: RemoteMigrateGateError{Shared: true, Proxied: true, PullRunsHere: true}, body: managedLocal},
		{name: "managed-local proxied-server, remote at latest", e: RemoteMigrateGateError{Shared: true, Proxied: true, PullRunsHere: true, PullFastForwards: true}, body: managedLocal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := tc.e
			e.CurrentVersion, e.LatestVersion, e.Pending = 66, 74, 8
			e.Decision = gateDecisionAdoptFastForward
			if e.AdoptsByPull() {
				t.Fatal("fixture adopts by pulling; this test is for the stops whose pull does not")
			}
			if got := e.Error() + "\n"; got != header {
				t.Errorf("summary line changed:\n got: %q\nwant: %q", got, header)
			}
			msg := e.UserMessage()
			if want := header + tc.body + e.Notes(); msg != want {
				t.Errorf("UserMessage changed.\n got:\n%s\nwant:\n%s", msg, want)
			}
			dead := []string{"bd bootstrap", "re-clone", "\n        bd dolt pull\n", "1.4.x"}
			if e.PullRunsHere {
				dead = append(dead[1:], "proxy.dolt_pull.unsupported", "server host", "<older bd>")
				assertBootstrapOnlyInline(t, msg)
			}
			for _, d := range dead {
				if strings.Contains(msg, d) {
					t.Errorf("the stop still names %q:\n%s", d, msg)
				}
			}
			// Every line this body adds fits in 80 columns; the opening it
			// shares with the pull-adopting body predates it.
			shared := RemoteMigrateGateError{Decision: gateDecisionAdoptFastForward, PullFastForwards: true}
			existing := map[string]bool{}
			for _, line := range strings.Split(shared.UserMessage(), "\n") {
				existing[line] = true
			}
			for _, line := range strings.Split(tc.body, "\n") {
				if existing[line] {
					continue
				}
				if n := utf8.RuneCountInString(line); n > 80 {
					t.Errorf("line is %d columns wide, want at most 80: %q", n, line)
				}
			}
		})
	}
}
