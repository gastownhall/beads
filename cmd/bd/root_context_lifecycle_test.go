package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/telemetry"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	oteltrace "go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// snapshotRootContext saves and restores BOTH representations of the root
// context. setRootContext writes the raw globals and cmdCtx, so restoring
// only the globals would leak half the state into the next test — the exact
// failure mode these tests exist to prevent.
func snapshotRootContext(t *testing.T) {
	t.Helper()
	oldCtx, oldCancel := rootCtx, rootCancel
	oldReadonly := readonlyMode
	oldUseGlobals := testModeUseGlobals
	var oldCmdCtx context.Context
	var oldCmdCancel context.CancelFunc
	if cmdCtx != nil {
		oldCmdCtx, oldCmdCancel = cmdCtx.RootCtx, cmdCtx.RootCancel
	}
	t.Cleanup(func() {
		rootCtx, rootCancel = oldCtx, oldCancel
		readonlyMode = oldReadonly
		testModeUseGlobals = oldUseGlobals
		if cmdCtx != nil {
			cmdCtx.RootCtx, cmdCtx.RootCancel = oldCmdCtx, oldCmdCancel
		}
	})
}

// PersistentPostRunE cancels the signal context on the way out. It must also
// drop the globals: a cancelled context left in rootCtx is invisible to the
// next Execute() in the same process and makes every context-aware command
// refuse work that nobody cancelled.
//
// Regression: #5093 threaded rootCtx into acquireMigrateGates, which turned
// this latent leak into eleven hard failures in cmd/bd — every earlier test
// that ran a full command path left migrate's workspace-gate acquisition
// failing with "context canceled" at 0.00s.
func TestPersistentPostRunE_ClearsCancelledRootContext(t *testing.T) {
	// strictReadonly short-circuits the post-run maintenance block, so these
	// exercise the context lifecycle without needing a live store.
	run := func(t *testing.T, useGlobals bool) {
		t.Helper()
		snapshotRootContext(t)
		testModeUseGlobals = useGlobals
		readonlyMode = true

		ctx, cancel := context.WithCancel(context.Background())
		setRootContext(ctx, cancel)

		if err := rootCmd.PersistentPostRunE(&cobra.Command{Use: "list"}, nil); err != nil {
			t.Fatalf("PersistentPostRunE: %v", err)
		}

		if err := ctx.Err(); !errors.Is(err, context.Canceled) {
			t.Errorf("post-run must cancel the context it was handed, got %v", err)
		}
		if rootCtx != nil {
			t.Errorf("rootCtx must be cleared after post-run, got %v (err=%v)", rootCtx, rootCtx.Err())
		}
		if rootCancel != nil {
			t.Error("rootCancel must be cleared after post-run")
		}
		if cmdCtx != nil && cmdCtx.RootCtx != nil {
			t.Errorf("cmdCtx.RootCtx must be cleared after post-run, got %v", cmdCtx.RootCtx)
		}
		if err := getRootContext().Err(); err != nil {
			t.Errorf("getRootContext() must hand back a live context after post-run, got %v", err)
		}
	}

	// The package TestMain pins testModeUseGlobals, so the cmdCtx branch of
	// getRootContext() is only reached if this test unpins it. Production
	// runs that branch, so it is the one that must not regress.
	t.Run("legacy globals", func(t *testing.T) { run(t, true) })
	// Whether an earlier test in the same process ran a command (and so left
	// cmdCtx initialized) depends on rules_go's shard assignment, so a skip
	// here would come and go with unrelated test additions. Initialize the
	// command context ourselves instead, and drop it again afterwards.
	t.Run("command context", func(t *testing.T) {
		if cmdCtx == nil {
			initCommandContext()
			t.Cleanup(resetCommandContext)
		}
		run(t, false)
	})
}

// The clear is deferred, not inline, so the maintenance block's error
// returns cannot strand a cancelled context in the globals either.
func TestPersistentPostRunE_ClearsOnErrorPath(t *testing.T) {
	snapshotRootContext(t)
	testModeUseGlobals = true
	readonlyMode = false // let the maintenance block run

	oldBackup, oldExport := runPostRunAutoBackup, runPostRunAutoExport
	t.Cleanup(func() { runPostRunAutoBackup, runPostRunAutoExport = oldBackup, oldExport })
	runPostRunAutoBackup = func(context.Context) {}
	runPostRunAutoExport = func(context.Context, bool) error { return errors.New("boom") }

	ctx, cancel := context.WithCancel(context.Background())
	setRootContext(ctx, cancel)

	// "create" is not read-only, so post-run reaches the auto-export hook.
	if err := rootCmd.PersistentPostRunE(&cobra.Command{Use: "create"}, nil); err == nil {
		t.Fatal("expected the stubbed auto-export failure to surface")
	}

	if err := ctx.Err(); !errors.Is(err, context.Canceled) {
		t.Errorf("post-run must cancel the context even on the error path, got %v", err)
	}
	if rootCtx != nil || rootCancel != nil {
		t.Errorf("post-run must clear the globals on the error path, got ctx=%v cancel!=nil=%v", rootCtx, rootCancel != nil)
	}
}

// preRunSkipStore drives the real PersistentPreRunE for a skipsStoreInit
// command in a disposable workspace, on the command-context branch of the
// accessors (the production branch; TestMain pins the legacy globals).
func preRunSkipStore(t *testing.T, cmd *cobra.Command) {
	t.Helper()

	repoDir := t.TempDir()
	beadsDir := filepath.Join(repoDir, ".beads")
	writeTestConfigYAML(t, beadsDir, "")
	writeMetadataConfig(t, beadsDir, configfile.DoltModeServer, "command_span_test")

	t.Chdir(repoDir)
	t.Setenv("BEADS_DIR", beadsDir)
	t.Setenv("BEADS_DOLT_SHARED_SERVER", "")
	t.Setenv("BEADS_DOLT_SERVER_DATABASE", "")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "")
	t.Setenv("BD_DISABLE_METRICS", "1")

	config.ResetForTesting()
	t.Cleanup(config.ResetForTesting)
	savePersistentPreRunState(t)
	snapshotRootContext(t)
	testModeUseGlobals = false

	oldSpan := commandSpan
	t.Cleanup(func() {
		if rootCancel != nil {
			rootCancel()
		}
		if commandSpan != nil {
			commandSpan.End()
		}
		commandSpan = oldSpan
	})

	if err := rootCmd.PersistentPreRunE(cmd, nil); err != nil {
		t.Fatalf("PersistentPreRunE: %v", err)
	}
}

// A skipsStoreInit command returns from PersistentPreRunE before
// syncCommandContext, so the hook itself must publish the command span to
// getRootContext(), or spans started under it lose their parent (#5709).
func TestPersistentPreRunE_PublishesCommandSpanOnSkipStoreCommands(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  *cobra.Command
	}{
		{"version", versionCmd},
		{"migrate from-server-to-proxied-server", migrateToProxiedServerCmd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearTelemetryEnv(t)
			t.Setenv("BD_OTEL_ENABLED", "true")
			// The console selector is what builds a recording tracer. It only
			// writes to stderr; the assertions use an in-memory recorder.
			t.Setenv("OTEL_TRACES_EXPORTER", "console")
			t.Setenv("OTEL_METRICS_EXPORTER", "none")
			t.Cleanup(func() {
				telemetry.Shutdown(context.Background())
				otel.SetTracerProvider(tracenoop.NewTracerProvider())
			})

			preRunSkipStore(t, tc.cmd)

			if commandSpan == nil || !commandSpan.IsRecording() {
				t.Fatal("precondition: the hook must start a recording command span")
			}
			want := commandSpan.SpanContext()

			provider, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider)
			if !ok {
				t.Fatalf("precondition: tracer provider is %T, want the SDK provider", otel.GetTracerProvider())
			}
			recorder := tracetest.NewSpanRecorder()
			provider.RegisterSpanProcessor(recorder)

			_, child := provider.Tracer("test").Start(getRootContext(), "child")
			child.End()

			ended := recorder.Ended()
			if len(ended) != 1 {
				t.Fatalf("recorded %d spans, want the one child", len(ended))
			}
			if got := ended[0].Parent(); got.TraceID() != want.TraceID() || got.SpanID() != want.SpanID() {
				t.Errorf("span started under getRootContext() has parent %s/%s, want the command span %s/%s",
					got.TraceID(), got.SpanID(), want.TraceID(), want.SpanID())
			}

			if cmdCtx.RootCancel == nil {
				t.Fatal("the root cancel func must stay published")
			}
			cmdCtx.RootCancel()
			if err := getRootContext().Err(); !errors.Is(err, context.Canceled) {
				t.Errorf("getRootContext() must follow root cancellation, got %v", err)
			}
		})
	}
}

// With telemetry off the same path still hands back a live, cancellable
// context that records nothing.
func TestPersistentPreRunE_SkipStoreRootContextWithoutTelemetry(t *testing.T) {
	clearTelemetryEnv(t)
	preRunSkipStore(t, versionCmd)

	ctx := getRootContext()
	if oteltrace.SpanFromContext(ctx).IsRecording() {
		t.Error("disabled telemetry must not publish a recording span")
	}
	if err := ctx.Err(); err != nil {
		t.Fatalf("root context must be live after PersistentPreRunE, got %v", err)
	}
	if cmdCtx.RootCancel == nil {
		t.Fatal("the root cancel func must stay published")
	}
	cmdCtx.RootCancel()
	if err := getRootContext().Err(); !errors.Is(err, context.Canceled) {
		t.Errorf("getRootContext() must follow root cancellation, got %v", err)
	}
}

// getRootContext must survive a command that never installed a context at
// all — the state every test in this binary starts from.
func TestGetRootContext_NilIsLive(t *testing.T) {
	snapshotRootContext(t)
	testModeUseGlobals = true
	setRootContext(nil, nil)

	if err := getRootContext().Err(); err != nil {
		t.Errorf("a nil root context must normalize to a live one, got %v", err)
	}
}
