package schema

import (
	"context"
	"errors"
	"regexp"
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
