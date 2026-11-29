// SPDX-License-Identifier: MPL-2.0

//nolint:testpackage // In-package tests exercise the unexported key gate.
package wire

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"testing"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"

	"github.com/platformod/united/internal/apperr"
	"github.com/platformod/united/internal/config"
	"github.com/platformod/united/internal/crypto"
)

const testPBEncryption = "0123456789abcdef0123456789abcdef"

// testMasterKey returns the base64 value of a deterministic 32-byte key.
func testMasterKey(fill byte) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{fill}, 32))
}

// serveConfig loads a serve-mode configuration with deterministic secrets.
func serveConfig(t *testing.T, generation int, fill byte) *config.Config {
	t.Helper()

	t.Setenv("UNITED_MASTER_KEY", testMasterKey(fill))
	t.Setenv("UNITED_MASTER_KEY_GENERATION", strconv.Itoa(generation))
	t.Setenv("UNITED_PB_ENCRYPTION", testPBEncryption)

	cfg, err := config.Load(context.Background(), config.ModeServe)
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}

	return cfg
}

// newRegisteredApp creates a migrated test app and registers the composition root.
func newRegisteredApp(t *testing.T, cfg *config.Config) *pbtests.TestApp {
	t.Helper()

	app, err := pbtests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatalf("NewTestApp() error = %v", err)
	}

	t.Cleanup(app.Cleanup)

	if err := Register(app, Deps{
		Config: cfg,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Shutdown: func(context.Context) error {
			return nil
		},
	}); err != nil {
		t.Fatalf("Register() error = %v", err)
	}

	return app
}

// runScenario executes one API scenario against a shared app.
func runScenario(
	t *testing.T,
	app *pbtests.TestApp,
	method, url string,
	status int,
	content ...string,
) {
	t.Helper()

	scenario := pbtests.ApiScenario{
		Method:                method,
		URL:                   url,
		ExpectedStatus:        status,
		ExpectedContent:       content,
		TestAppFactory:        func(testing.TB) *pbtests.TestApp { return app },
		DisableTestAppCleanup: true,
	}
	scenario.Test(t)
}

// systemSettings loads the single system_settings record.
func systemSettings(t *testing.T, app core.App) *core.Record {
	t.Helper()

	record, err := app.FindFirstRecordByFilter("system_settings", "")
	if err != nil {
		t.Fatalf("find system_settings record: %v", err)
	}

	return record
}

func TestBootServesAPIHealth(t *testing.T) {
	cfg := serveConfig(t, 1, 0x11)
	app := newRegisteredApp(t, cfg)

	runScenario(t, app, http.MethodGet, "/api/health", http.StatusOK, `"code":200`)
}

func TestBootReturns404ForStateBeforeSlice2(t *testing.T) {
	cfg := serveConfig(t, 1, 0x11)
	app := newRegisteredApp(t, cfg)

	runScenario(t, app, http.MethodGet, "/state/group/name", http.StatusNotFound, `"status":404`)
}

func TestBootRunsMigrations(t *testing.T) {
	cfg := serveConfig(t, 1, 0x11)
	app := newRegisteredApp(t, cfg)

	runScenario(t, app, http.MethodGet, "/api/health", http.StatusOK, `"code":200`)

	for _, name := range []string{
		"groups",
		"group_memberships",
		"group_invitations",
		"terraform_credentials",
		"logical_states",
		"state_versions",
		"audit_events",
		"system_settings",
		"retired_groups",
	} {
		if _, err := app.FindCollectionByNameOrId(name); err != nil {
			t.Errorf("collection %q is missing: %v", name, err)
		}
	}
}

func TestBootWritesConfiguredGeneration(t *testing.T) {
	cfg := serveConfig(t, 2, 0x11)
	app := newRegisteredApp(t, cfg)

	runScenario(t, app, http.MethodGet, "/api/health", http.StatusOK, `"code":200`)

	settings := systemSettings(t, app)
	if got := settings.GetInt("master_key_generation"); got != 2 {
		t.Fatalf("master_key_generation = %d, want 2", got)
	}

	sentinel := settings.GetString("key_sentinel")
	if sentinel == "" {
		t.Fatal("key_sentinel is empty after first boot")
	}

	if err := crypto.CheckSentinel(cfg.MasterKey, sentinel); err != nil {
		t.Fatalf("stored sentinel does not verify: %v", err)
	}
}

func TestBootRefusesKeyMismatch(t *testing.T) {
	firstCfg := serveConfig(t, 1, 0x11)
	first := newRegisteredApp(t, firstCfg)

	runScenario(t, first, http.MethodGet, "/api/health", http.StatusOK, `"code":200`)

	secondCfg := serveConfig(t, 1, 0x22)
	second := bootstrapSecond(t, first.DataDir())

	err := keyGate(second, secondCfg)
	if !errors.Is(err, errSentinelMismatch) {
		t.Fatalf("keyGate() error = %v, want %v", err, errSentinelMismatch)
	}

	if class := apperr.ClassOf(err); class != apperr.ClassCrypto {
		t.Fatalf("keyGate() error class = %q, want %q", class, apperr.ClassCrypto)
	}
}

func TestBootRefusesCorruptSentinel(t *testing.T) {
	cfg := serveConfig(t, 1, 0x11)
	first := newRegisteredApp(t, cfg)

	runScenario(t, first, http.MethodGet, "/api/health", http.StatusOK, `"code":200`)

	settings := systemSettings(t, first)
	settings.Set("key_sentinel", "corrupt-sentinel")

	if err := first.Save(settings); err != nil {
		t.Fatalf("save corrupt sentinel: %v", err)
	}

	second := bootstrapSecond(t, first.DataDir())

	err := keyGate(second, cfg)
	if !errors.Is(err, errSentinelMismatch) {
		t.Fatalf("keyGate() error = %v, want %v", err, errSentinelMismatch)
	}

	if class := apperr.ClassOf(err); class != apperr.ClassCrypto {
		t.Fatalf("keyGate() error class = %q, want %q", class, apperr.ClassCrypto)
	}
}

func TestBootReverifiesWithSameKeyAndGeneration(t *testing.T) {
	cfg := serveConfig(t, 1, 0x11)
	first := newRegisteredApp(t, cfg)

	runScenario(t, first, http.MethodGet, "/api/health", http.StatusOK, `"code":200`)

	second := bootstrapSecond(t, first.DataDir())

	if err := keyGate(second, cfg); err != nil {
		t.Fatalf("keyGate() error = %v, want nil", err)
	}
}

func TestBootRefusesGenerationMismatch(t *testing.T) {
	firstCfg := serveConfig(t, 1, 0x11)
	first := newRegisteredApp(t, firstCfg)

	runScenario(t, first, http.MethodGet, "/api/health", http.StatusOK, `"code":200`)

	secondCfg := serveConfig(t, 2, 0x11)
	second := bootstrapSecond(t, first.DataDir())

	err := keyGate(second, secondCfg)
	if !errors.Is(err, errGenerationMismatch) {
		t.Fatalf("keyGate() error = %v, want %v", err, errGenerationMismatch)
	}

	if class := apperr.ClassOf(err); class != apperr.ClassCrypto {
		t.Fatalf("keyGate() error class = %q, want %q", class, apperr.ClassCrypto)
	}
}

func TestBootRefusesMissingSentinelWithWrappedKeys(t *testing.T) {
	cfg := serveConfig(t, 1, 0x11)
	first := newRegisteredApp(t, cfg)

	runScenario(t, first, http.MethodGet, "/api/health", http.StatusOK, `"code":200`)

	settings := systemSettings(t, first)
	settings.Set("key_sentinel", "")

	if err := first.Save(settings); err != nil {
		t.Fatalf("clear sentinel: %v", err)
	}

	collection, err := first.FindCollectionByNameOrId("groups")
	if err != nil {
		t.Fatalf("find groups collection: %v", err)
	}

	group := core.NewRecord(collection)
	group.Set("name", "existing")
	group.Set("wrapped_key", "wrapped-group-key")

	if err := first.Save(group); err != nil {
		t.Fatalf("save group with wrapped key: %v", err)
	}

	second := bootstrapSecond(t, first.DataDir())

	err = keyGate(second, cfg)
	if !errors.Is(err, errSentinelMissing) {
		t.Fatalf("keyGate() error = %v, want %v", err, errSentinelMissing)
	}

	if class := apperr.ClassOf(err); class != apperr.ClassCrypto {
		t.Fatalf("keyGate() error class = %q, want %q", class, apperr.ClassCrypto)
	}
}

func TestTerminateFlushesWhenChainFails(t *testing.T) {
	app, err := pbtests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatalf("NewTestApp() error = %v", err)
	}

	t.Cleanup(app.Cleanup)
	// Runs first (LIFO): the failing terminate handler would otherwise skip
	// TestApp.Cleanup's own ResetBootstrapState callback.
	t.Cleanup(func() { _ = app.ResetBootstrapState() })

	chainErr := errors.New("terminate chain failed")
	shutdownCalled := false

	err = Register(app, Deps{
		Config: &config.Config{},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Shutdown: func(context.Context) error {
			shutdownCalled = true

			return nil
		},
	})
	if err != nil {
		t.Fatalf("Register() error = %v", err)
	}

	app.OnTerminate().BindFunc(func(*core.TerminateEvent) error {
		return chainErr
	})

	event := new(core.TerminateEvent)
	event.App = app

	err = app.OnTerminate().Trigger(event)
	if !errors.Is(err, chainErr) {
		t.Fatalf("OnTerminate error = %v, want %v", err, chainErr)
	}

	if !shutdownCalled {
		t.Fatal("Shutdown was not called after a terminate chain error")
	}
}

func TestServeCommandSetsEncryptionEnv(t *testing.T) {
	app := pocketbase.NewWithConfig(pocketbase.Config{
		DefaultDataDir:       t.TempDir(),
		DefaultEncryptionEnv: "UNITED_PB_ENCRYPTION",
	})

	if err := app.Bootstrap(); err != nil {
		t.Fatalf("Bootstrap() error = %v", err)
	}

	t.Cleanup(func() { _ = app.ResetBootstrapState() })

	if got := app.EncryptionEnv(); got != "UNITED_PB_ENCRYPTION" {
		t.Fatalf("EncryptionEnv() = %q, want %q", got, "UNITED_PB_ENCRYPTION")
	}

	flag := app.RootCmd.PersistentFlags().Lookup("encryptionEnv")
	if flag == nil {
		t.Fatal("root --encryptionEnv flag is not registered")
	}

	if flag.DefValue != "UNITED_PB_ENCRYPTION" {
		t.Fatalf("--encryptionEnv default = %q, want %q", flag.DefValue, "UNITED_PB_ENCRYPTION")
	}
}

// bootstrapSecond opens an additional app on an existing data directory.
func bootstrapSecond(t *testing.T, dataDir string) *pocketbase.PocketBase {
	t.Helper()

	app := pocketbase.NewWithConfig(pocketbase.Config{
		DefaultDataDir:       dataDir,
		DefaultEncryptionEnv: "UNITED_PB_ENCRYPTION",
	})

	if err := app.Bootstrap(); err != nil {
		t.Fatalf("second Bootstrap() error = %v", err)
	}

	t.Cleanup(func() { _ = app.ResetBootstrapState() })

	return app
}
