package schema

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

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
		if strings.Contains(gateErr.UserMessage(), "bd dolt pull") {
			t.Errorf("the stop names the pull, which stops on it too:\n%s", gateErr.UserMessage())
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
				if !strings.Contains(msg, "\n        bd bootstrap\n") || strings.Contains(msg, "\n        bd dolt pull\n") {
					t.Errorf("with the smart gate opted out the pull cannot adopt; the stop keeps the re-clone:\n%s", msg)
				}
				if len(adoptCmds) != 1 || adoptCmds[0] != "bd bootstrap" {
					t.Errorf("adopt option commands = %v, want [bd bootstrap]", adoptCmds)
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
			if msg := e.UserMessage(); strings.Contains(msg, "dolt.local-only") {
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
