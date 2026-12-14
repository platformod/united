// SPDX-License-Identifier: MPL-2.0

//nolint:testpackage // In-package tests exercise the unexported key gate.
package wire

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"

	"github.com/platformod/united/internal/config"
	"github.com/platformod/united/internal/crypto"
	"github.com/platformod/united/internal/jobs"
	"github.com/platformod/united/internal/store"
)

// TestBootAfterRekey proves the gate follows a global rekey: the database
// advances to the next generation and re-wraps its group keys under the new
// master key, so only the new key at the new generation starts.
func TestBootAfterRekey(t *testing.T) {
	ctx := context.Background()

	oldCfg := serveConfig(t, 1, 0x11)
	first := newRegisteredApp(t, oldCfg)

	runScenario(t, first, http.MethodGet, "/api/health", http.StatusOK, `"code":200`)

	st := store.New(first, oldCfg, nil, nil)

	if _, _, err := st.CreateGroup(ctx, store.Actor{Type: "system", ID: "test"}, "rekeyed"); err != nil {
		t.Fatalf("CreateGroup() error = %v", err)
	}

	newCfg := serveConfig(t, 2, 0x22)

	groups, from, to, err := st.RekeyAll(
		ctx,
		store.Actor{Type: "offline_operator", ID: "test"},
		oldCfg.MasterKey,
		newCfg.MasterKey,
	)
	if err != nil {
		t.Fatalf("RekeyAll() error = %v", err)
	}

	if groups != 1 || from != 1 || to != 2 {
		t.Fatalf("RekeyAll() = (groups %d, from %d, to %d), want (1, 1, 2)", groups, from, to)
	}

	assertGroupKeyRewrapped(t, first, oldCfg, newCfg)

	second := bootstrapSecond(t, first.DataDir())

	if err := keyGate(second, newCfg); err != nil {
		t.Fatalf("keyGate() after rekey error = %v, want nil", err)
	}

	// The old key at the recorded generation must fail the sentinel check.
	assertGateRefuses(t, second, serveConfig(t, 2, 0x11), errSentinelMismatch)

	// The new key at the previous generation must fail the generation check.
	assertGateRefuses(t, second, serveConfig(t, 1, 0x22), errGenerationMismatch)
}

// assertGroupKeyRewrapped checks that only the new master key unwraps the
// group's data key after a rekey.
func assertGroupKeyRewrapped(t *testing.T, app core.App, oldCfg, newCfg *config.Config) {
	t.Helper()

	group, err := app.FindFirstRecordByFilter("groups", "")
	if err != nil {
		t.Fatalf("find rekeyed group: %v", err)
	}

	wrapped := group.GetString("wrapped_key")
	if wrapped == "" {
		t.Fatal("rekeyed group has no wrapped key")
	}

	if _, err := crypto.UnwrapGroupKey(wrapped, newCfg.MasterKey); err != nil {
		t.Fatalf("new master key does not unwrap the group key: %v", err)
	}

	if _, err := crypto.UnwrapGroupKey(wrapped, oldCfg.MasterKey); err == nil {
		t.Fatal("old master key still unwraps the rekeyed group key")
	}
}

// assertGateRefuses requires the gate to refuse with the wanted sentinel error.
func assertGateRefuses(t *testing.T, app core.App, cfg *config.Config, want error) {
	t.Helper()

	if err := keyGate(app, cfg); !errors.Is(err, want) {
		t.Fatalf("keyGate() error = %v, want %v", err, want)
	}
}

// TestTerminateRunsWithJobsRegistered proves the terminate chain completes when
// scheduled jobs are registered: the job shutdown handler never replaces the
// framework action, and the telemetry flush still runs. The jobs handler is
// bound before the flush handler, so a failing job shutdown would surface here
// as a terminate error or a skipped flush.
func TestTerminateRunsWithJobsRegistered(t *testing.T) {
	cfg := serveConfig(t, 1, 0x11)

	app, err := pbtests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatalf("NewTestApp() error = %v", err)
	}

	t.Cleanup(app.Cleanup)
	// Runs first (LIFO): a terminate error would otherwise leave the bootstrap
	// state set for the next test.
	t.Cleanup(func() { _ = app.ResetBootstrapState() })

	flushes := 0

	if err := Register(app, Deps{
		Config: cfg,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Shutdown: func(context.Context) error {
			flushes++

			return nil
		},
	}); err != nil {
		t.Fatalf("Register() error = %v", err)
	}

	jobs.Register(app, jobs.Deps{App: app, Logger: slog.Default(), Config: cfg})

	event := new(core.TerminateEvent)
	event.App = app

	if err := app.OnTerminate().Trigger(event); err != nil {
		t.Fatalf("OnTerminate() error = %v, want nil", err)
	}

	if flushes != 1 {
		t.Fatalf("telemetry flush count = %d, want 1", flushes)
	}

	// A second trigger must stay safe: jobs.Shutdown is idempotent.
	second := new(core.TerminateEvent)
	second.App = app

	if err := app.OnTerminate().Trigger(second); err != nil {
		t.Fatalf("second OnTerminate() error = %v, want nil", err)
	}

	if flushes != 2 {
		t.Fatalf("telemetry flush count = %d, want 2", flushes)
	}
}
