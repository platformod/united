// SPDX-License-Identifier: MPL-2.0

package offline_test

import (
	"bytes"
	"encoding/base64"
	"log/slog"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/spf13/cobra"
	"go.opentelemetry.io/otel"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/platformod/united/internal/config"
	"github.com/platformod/united/internal/offline"
)

const (
	// testPBEncryptionKey is a 32-character settings key. It is not a secret.
	testPBEncryptionKey = "0123456789abcdef0123456789abcdef"
	// testMasterKeyGeneration matches the generation the migrations seed.
	testMasterKeyGeneration = 1
	// testActor is the audit actor the CLI accepts through --actor.
	testActor = "ops"
	// testActorEnv is the audit actor the CLI accepts through the environment.
	testActorEnv = "ops-from-env"
	// testMasterKeyByteLen is the decoded length of a valid master key.
	testMasterKeyByteLen = 32
)

// TestOfflineDoesNotInitOTel proves an offline command never constructs the
// OpenTelemetry providers, even with an OTLP endpoint configured.
func TestOfflineDoesNotInitOTel(t *testing.T) {
	tracer := otel.GetTracerProvider()
	meter := otel.GetMeterProvider()

	t.Cleanup(func() {
		otel.SetTracerProvider(tracer)
		otel.SetMeterProvider(meter)
	})

	otel.SetTracerProvider(tracenoop.NewTracerProvider())
	otel.SetMeterProvider(metricnoop.NewMeterProvider())

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
	t.Setenv("OTEL_METRICS_EXPORTER", "otlp")

	beforeTracer := otel.GetTracerProvider()
	beforeMeter := otel.GetMeterProvider()

	deps := offline.Deps{App: newTestApp(t), Config: testConfig(t)}

	// Reaching the rekey body proves the shared prologue (migrations and the
	// key gate) completed, so an OTel provider setup would have happened before
	// that point.
	_, errOut, err := runOffline(t, deps,
		"rekey",
		"--old-key", testMasterKey(0),
		"--new-key", testMasterKey(64),
		"--actor", testActor,
	)
	if err != nil {
		t.Fatalf("rekey error = %v, want nil; stderr = %q", err, errOut)
	}

	if got := otel.GetTracerProvider(); got != beforeTracer {
		t.Fatal("the offline command replaced the global tracer provider")
	}

	if got := otel.GetMeterProvider(); got != beforeMeter {
		t.Fatal("the offline command replaced the global meter provider")
	}
}

// TestOfflineWritesStdoutOnly proves the user-facing output is plain text on
// stdout and the structured logger is not used for it.
func TestOfflineWritesStdoutOnly(t *testing.T) {
	var logBuf bytes.Buffer

	deps := offline.Deps{
		App:    newTestApp(t),
		Config: testConfig(t),
		Logger: slog.New(slog.NewJSONHandler(&logBuf, nil)),
	}

	out, errOut, err := runOffline(t, deps, "verify")
	if err != nil {
		t.Fatalf("verify error = %v, want nil", err)
	}

	if errOut != "" {
		t.Fatalf("verify stderr = %q, want empty", errOut)
	}

	if logBuf.Len() != 0 {
		t.Fatalf("structured logger wrote %q, want no records", logBuf.String())
	}

	if !strings.Contains(out, "no state versions to verify") {
		t.Fatalf("verify stdout = %q, want the empty-report line", out)
	}

	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		if line == "" {
			t.Fatalf("verify stdout contains an empty line: %q", out)
		}

		if strings.ContainsAny(line, "{}") {
			t.Fatalf("verify stdout line %q is structured, want plain text", line)
		}
	}
}

// TestOfflineRequiresActor proves an audit-writing command refuses to run
// without --actor or UNITED_ACTOR, and proceeds when either is supplied.
func TestOfflineRequiresActor(t *testing.T) {
	t.Setenv("UNITED_ACTOR", "")

	// Each successful rekey advances the stored generation, so an app cannot be
	// reused across runs with the same configured generation.
	newDeps := func() offline.Deps {
		return offline.Deps{App: newTestApp(t), Config: testConfig(t)}
	}

	args := []string{"rekey", "--old-key", testMasterKey(0), "--new-key", testMasterKey(64)}

	_, errOut, err := runOffline(t, newDeps(), args...)
	if err == nil {
		t.Fatal("rekey without an actor error = nil, want a missing-actor failure")
	}

	for _, want := range []string{"--actor", "UNITED_ACTOR"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("rekey error = %q, want it to mention %q", err, want)
		}

		if !strings.Contains(errOut, want) {
			t.Fatalf("rekey stderr = %q, want it to mention %q", errOut, want)
		}
	}

	_, _, err = runOffline(t, newDeps(), append(args, "--actor", testActor)...)
	if err != nil {
		t.Fatalf("rekey with --actor error = %v, want nil", err)
	}

	t.Setenv("UNITED_ACTOR", testActorEnv)

	_, _, err = runOffline(t, newDeps(), args...)
	if err != nil {
		t.Fatalf("rekey with UNITED_ACTOR error = %v, want nil", err)
	}
}

// TestOfflineBootstrapsMigrations proves the shared prologue applies the domain
// migrations and records the key sentinel before the command body runs.
func TestOfflineBootstrapsMigrations(t *testing.T) {
	app := newTestApp(t)

	if _, err := app.FindCollectionByNameOrId("system_settings"); err == nil {
		t.Fatal("system_settings exists before the offline command ran")
	}

	out, _, err := runOffline(t, offline.Deps{App: app, Config: testConfig(t)}, "verify")
	if err != nil {
		t.Fatalf("verify error = %v, want nil", err)
	}

	if _, err := app.FindCollectionByNameOrId("system_settings"); err != nil {
		t.Fatalf("system_settings is missing after verify: %v", err)
	}

	settings, err := app.FindFirstRecordByFilter("system_settings", "")
	if err != nil {
		t.Fatalf("load system_settings: %v", err)
	}

	if settings.GetString("key_sentinel") == "" {
		t.Fatal("key_sentinel is empty, want the startup key gate to seed it")
	}

	if got := settings.GetInt("master_key_generation"); got != testMasterKeyGeneration {
		t.Fatalf("master_key_generation = %d, want %d", got, testMasterKeyGeneration)
	}

	if !strings.Contains(out, "no state versions to verify") {
		t.Fatalf("verify stdout = %q, want the body to run after migrations", out)
	}
}

// TestOfflineLoadsServeConfigWhenConfigNil proves the production wiring, where
// Deps.Config is nil, loads the serve configuration from the environment and
// passes the key gate before the body runs.
func TestOfflineLoadsServeConfigWhenConfigNil(t *testing.T) {
	t.Setenv("UNITED_MASTER_KEY", testMasterKey(0))
	t.Setenv("UNITED_PB_ENCRYPTION", testPBEncryptionKey)
	t.Setenv("UNITED_DATA_DIR", t.TempDir())
	t.Setenv("UNITED_ACTOR", "")

	app := newTestApp(t)

	out, errOut, err := runOffline(t, offline.Deps{App: app}, "verify")
	if err != nil {
		t.Fatalf("verify error = %v; stderr = %q", err, errOut)
	}

	if !strings.Contains(out, "no state versions to verify") {
		t.Fatalf("verify stdout = %q, want the body to run after loading config", out)
	}

	settings, err := app.FindFirstRecordByFilter("system_settings", "")
	if err != nil {
		t.Fatalf("load system_settings: %v", err)
	}

	if settings.GetString("key_sentinel") == "" {
		t.Fatal("key_sentinel is empty, want the key gate to seed it from the environment")
	}

	if got := settings.GetInt("master_key_generation"); got != testMasterKeyGeneration {
		t.Fatalf("master_key_generation = %d, want %d", got, testMasterKeyGeneration)
	}
}

// newTestApp returns a bootstrapped (system migrations only) app on a fresh
// data directory. Applying the domain migrations is the command's job.
func newTestApp(t *testing.T) core.App {
	t.Helper()

	t.Setenv("UNITED_PB_ENCRYPTION", testPBEncryptionKey)

	app := core.NewBaseApp(core.BaseAppConfig{
		DataDir:       t.TempDir(),
		EncryptionEnv: "UNITED_PB_ENCRYPTION",
	})

	if err := app.Bootstrap(); err != nil {
		t.Fatalf("Bootstrap() error = %v", err)
	}

	t.Cleanup(func() {
		if err := app.ResetBootstrapState(); err != nil {
			t.Errorf("ResetBootstrapState() error = %v", err)
		}
	})

	return app
}

// testConfig returns a valid configuration so the command never reads the
// environment for secrets.
func testConfig(t *testing.T) *config.Config {
	t.Helper()

	key, err := base64.StdEncoding.DecodeString(testMasterKey(0))
	if err != nil {
		t.Fatalf("decode test master key: %v", err)
	}

	return &config.Config{
		MasterKey:           key,
		MasterKeyGeneration: testMasterKeyGeneration,
		PBEncryptionKey:     testPBEncryptionKey,
		DataDir:             t.TempDir(),
	}
}

// testMasterKey returns a standard-base64 master key whose bytes start at seed.
func testMasterKey(seed byte) string {
	key := make([]byte, testMasterKeyByteLen)
	for i := range key {
		key[i] = seed + byte(i)
	}

	return base64.StdEncoding.EncodeToString(key)
}

// runOffline executes the offline commands on a fresh root and returns the
// captured stdout, stderr, and error.
func runOffline(t *testing.T, deps offline.Deps, args ...string) (string, string, error) {
	t.Helper()

	var out, errOut bytes.Buffer

	root := &cobra.Command{Use: "united", SilenceUsage: true, SilenceErrors: true}
	root.SetOut(&out)
	root.SetErr(&errOut)

	offline.Register(root, deps)
	root.SetArgs(args)

	err := root.Execute()

	return out.String(), errOut.String(), err
}
