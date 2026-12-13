// SPDX-License-Identifier: MPL-2.0

package telemetry_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/platformod/united/internal/telemetry"
	"go.opentelemetry.io/contrib/exporters/autoexport"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log/noop"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// otelEnvKeys are every OpenTelemetry variable that changes Setup's behavior.
// Tests set all of them, usually to empty, so ambient values cannot leak in.
var otelEnvKeys = []string{
	"OTEL_TRACES_EXPORTER",
	"OTEL_METRICS_EXPORTER",
	"OTEL_LOGS_EXPORTER",
	"OTEL_EXPORTER_OTLP_ENDPOINT",
	"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
	"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
	"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
	"OTEL_EXPORTER_OTLP_PROTOCOL",
	"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
	"OTEL_EXPORTER_OTLP_METRICS_PROTOCOL",
	"OTEL_EXPORTER_OTLP_LOGS_PROTOCOL",
	"OTEL_SERVICE_NAME",
	"OTEL_RESOURCE_ATTRIBUTES",
	"OTEL_PROPAGATORS",
	"OTEL_TRACES_SAMPLER",
	"OTEL_TRACES_SAMPLER_ARG",
}

// clearOTelEnv empties every OTEL_* variable the setup reads.
func clearOTelEnv(t *testing.T) {
	t.Helper()

	for _, key := range otelEnvKeys {
		t.Setenv(key, "")
	}
}

// restoreGlobals puts the process-wide OTel providers and propagator back
// after a test that installs its own.
func restoreGlobals(t *testing.T) {
	t.Helper()

	tracer := otel.GetTracerProvider()
	meter := otel.GetMeterProvider()
	logger := otel.GetLoggerProvider()
	propagator := otel.GetTextMapPropagator()

	t.Cleanup(func() {
		otel.SetTracerProvider(tracer)
		otel.SetMeterProvider(meter)
		otel.SetLoggerProvider(logger)
		otel.SetTextMapPropagator(propagator)
	})
}

// installNoopGlobals makes the global providers no-op so a test can assert
// that Setup leaves them alone.
func installNoopGlobals(t *testing.T) {
	t.Helper()

	otel.SetTracerProvider(tracenoop.NewTracerProvider())
	otel.SetMeterProvider(metricnoop.NewMeterProvider())
	otel.SetLoggerProvider(noop.NewLoggerProvider())
}

// memoryLogExporter records exported log records for assertions.
type memoryLogExporter struct {
	mu      sync.Mutex
	records []sdklog.Record
}

func (e *memoryLogExporter) Export(_ context.Context, records []sdklog.Record) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	for _, record := range records {
		e.records = append(e.records, record.Clone())
	}

	return nil
}

func (e *memoryLogExporter) Shutdown(context.Context) error   { return nil }
func (e *memoryLogExporter) ForceFlush(context.Context) error { return nil }

func (e *memoryLogExporter) exported() []sdklog.Record {
	e.mu.Lock()
	defer e.mu.Unlock()

	return append([]sdklog.Record(nil), e.records...)
}

// registerMemoryLogExporter registers a fresh in-memory exporter under name and
// configures the log signal to use it.
func registerMemoryLogExporter(t *testing.T, name string) *memoryLogExporter {
	t.Helper()

	exporter := &memoryLogExporter{}

	autoexport.RegisterLogExporter(name, func(context.Context) (sdklog.Exporter, error) {
		return exporter, nil
	})

	t.Setenv("OTEL_LOGS_EXPORTER", name)

	return exporter
}

func TestSetupDisabledIsNoOp(t *testing.T) {
	clearOTelEnv(t)
	restoreGlobals(t)
	installNoopGlobals(t)

	called := false

	autoexport.RegisterSpanExporter("disabled-probe", func(context.Context) (sdktrace.SpanExporter, error) {
		called = true

		return nil, nil
	})

	t.Setenv("OTEL_TRACES_EXPORTER", "disabled-probe")
	t.Setenv("OTEL_METRICS_EXPORTER", "disabled-probe")
	t.Setenv("OTEL_LOGS_EXPORTER", "disabled-probe")

	shutdown, handler, err := telemetry.Setup(t.Context(), telemetry.SetupConfig{})
	if err != nil {
		t.Fatalf("Setup() error = %v, want nil", err)
	}

	if shutdown == nil {
		t.Fatal("Setup() Shutdown = nil, want non-nil")
	}

	if handler != nil {
		t.Errorf("Setup() handler = %v, want nil", handler)
	}

	if called {
		t.Error("Setup() built an exporter while disabled")
	}

	if got, want := otel.GetTracerProvider(), tracenoop.NewTracerProvider(); got != want {
		t.Errorf("global tracer provider = %T, want no-op", got)
	}

	if got, want := otel.GetMeterProvider(), metricnoop.NewMeterProvider(); got != want {
		t.Errorf("global meter provider = %T, want no-op", got)
	}

	if got, want := otel.GetLoggerProvider(), noop.NewLoggerProvider(); got != want {
		t.Errorf("global logger provider = %T, want no-op", got)
	}

	for range 2 {
		if err := shutdown(t.Context()); err != nil {
			t.Errorf("Shutdown() error = %v, want nil", err)
		}
	}
}

func TestSetupRequiresEndpointWhenEnabled(t *testing.T) {
	tests := []struct {
		name      string
		env       map[string]string
		wantInErr []string
	}{
		{
			name:      "unset exporters default to otlp",
			env:       map[string]string{},
			wantInErr: []string{"OTEL_TRACES_EXPORTER", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"},
		},
		{
			name: "explicit otlp exporters",
			env: map[string]string{
				"OTEL_TRACES_EXPORTER":  "otlp",
				"OTEL_METRICS_EXPORTER": "otlp",
				"OTEL_LOGS_EXPORTER":    "otlp",
			},
			wantInErr: []string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"},
		},
		{
			name: "one signal missing its per-signal endpoint",
			env: map[string]string{
				"OTEL_TRACES_EXPORTER":                "none",
				"OTEL_METRICS_EXPORTER":               "none",
				"OTEL_LOGS_EXPORTER":                  "otlp",
				"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT":  "http://127.0.0.1:4318",
				"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": "http://127.0.0.1:4318",
			},
			wantInErr: []string{"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assertSetupRejectsMissingEndpoint(t, test.env, test.wantInErr)
		})
	}
}

// assertSetupRejectsMissingEndpoint runs Setup with env applied and asserts the
// endpoint configuration error names the expected variables.
func assertSetupRejectsMissingEndpoint(t *testing.T, env map[string]string, wantInErr []string) {
	t.Helper()

	clearOTelEnv(t)
	restoreGlobals(t)

	for key, value := range env {
		t.Setenv(key, value)
	}

	shutdown, handler, err := telemetry.Setup(t.Context(), telemetry.SetupConfig{Enabled: true})
	if err == nil {
		if shutdown != nil {
			_ = shutdown(t.Context())
		}

		t.Fatal("Setup() error = nil, want endpoint configuration error")
	}

	if shutdown != nil {
		t.Errorf("Setup() Shutdown = %v, want nil on error", shutdown)
	}

	if handler != nil {
		t.Errorf("Setup() handler = %v, want nil on error", handler)
	}

	for _, want := range wantInErr {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Setup() error = %q, want it to name %q", err, want)
		}
	}
}

func TestSetupRejectsPrometheusExporter(t *testing.T) {
	clearOTelEnv(t)
	restoreGlobals(t)

	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	t.Setenv("OTEL_METRICS_EXPORTER", "prometheus")
	t.Setenv("OTEL_LOGS_EXPORTER", "none")

	shutdown, handler, err := telemetry.Setup(t.Context(), telemetry.SetupConfig{Enabled: true})
	if err == nil {
		if shutdown != nil {
			_ = shutdown(t.Context())
		}

		t.Fatal("Setup() error = nil, want prometheus rejection")
	}

	if shutdown != nil || handler != nil {
		t.Errorf("Setup() = (%v, %v), want (nil, nil) on error", shutdown, handler)
	}

	for _, want := range []string{"OTEL_METRICS_EXPORTER", "prometheus"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Setup() error = %q, want it to name %q", err, want)
		}
	}
}

func TestSetupBuildsProviders(t *testing.T) {
	clearOTelEnv(t)
	restoreGlobals(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
	t.Setenv("OTEL_METRICS_EXPORTER", "otlp")
	t.Setenv("OTEL_LOGS_EXPORTER", "otlp")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)

	shutdown, handler, err := telemetry.Setup(t.Context(), telemetry.SetupConfig{
		Enabled:     true,
		ServiceName: "united-test",
		Version:     "v9.9.9",
		InstanceID:  "instance-1",
	})
	if err != nil {
		t.Fatalf("Setup() error = %v, want nil", err)
	}

	if shutdown == nil {
		t.Fatal("Setup() Shutdown = nil, want non-nil")
	}

	if handler == nil {
		t.Fatal("Setup() handler = nil, want otelslog handler")
	}

	if _, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); !ok {
		t.Errorf("global tracer provider = %T, want *sdktrace.TracerProvider", otel.GetTracerProvider())
	}

	if _, ok := otel.GetMeterProvider().(*sdkmetric.MeterProvider); !ok {
		t.Errorf("global meter provider = %T, want *sdkmetric.MeterProvider", otel.GetMeterProvider())
	}

	if _, ok := otel.GetLoggerProvider().(*sdklog.LoggerProvider); !ok {
		t.Errorf("global logger provider = %T, want *sdklog.LoggerProvider", otel.GetLoggerProvider())
	}

	for i := range 2 {
		if err := shutdown(t.Context()); err != nil {
			t.Errorf("Shutdown() call %d error = %v, want nil", i+1, err)
		}
	}
}

func TestSetupReturnsOTelHandler(t *testing.T) {
	clearOTelEnv(t)
	restoreGlobals(t)

	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	t.Setenv("OTEL_METRICS_EXPORTER", "none")

	exporter := registerMemoryLogExporter(t, "handler-memory")

	t.Setenv("OTEL_SERVICE_NAME", "overridden-service")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment=test")

	shutdown, handler, err := telemetry.Setup(t.Context(), telemetry.SetupConfig{Enabled: true})
	if err != nil {
		t.Fatalf("Setup() error = %v, want nil", err)
	}

	if handler == nil {
		t.Fatal("Setup() handler = nil, want otelslog handler")
	}

	record := slog.NewRecord(time.Now(), slog.LevelInfo, "united.startup.ready", 0)
	if err := handler.Handle(t.Context(), record); err != nil {
		t.Fatalf("handler.Handle() error = %v, want nil", err)
	}

	if err := shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown() error = %v, want nil", err)
	}

	records := exporter.exported()
	if len(records) != 1 {
		t.Fatalf("exported %d records, want 1", len(records))
	}

	if got, want := records[0].Body().AsString(), "united.startup.ready"; got != want {
		t.Errorf("exported body = %q, want %q", got, want)
	}

	res := records[0].Resource().Set()

	if got, want := resourceValue(res, "service.name"), "overridden-service"; got != want {
		t.Errorf("resource service.name = %q, want %q", got, want)
	}

	if got, want := resourceValue(res, "deployment.environment"), "test"; got != want {
		t.Errorf("resource deployment.environment = %q, want %q", got, want)
	}
}

// resourceValue reads a string resource attribute, returning empty when absent.
func resourceValue(set *attribute.Set, key attribute.Key) string {
	value, ok := set.Value(key)
	if !ok {
		return ""
	}

	return value.AsString()
}

func TestSetupRedactsExportedLogs(t *testing.T) {
	clearOTelEnv(t)
	restoreGlobals(t)

	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	t.Setenv("OTEL_METRICS_EXPORTER", "none")

	exporter := registerMemoryLogExporter(t, "redaction-memory")

	shutdown, handler, err := telemetry.Setup(t.Context(), telemetry.SetupConfig{Enabled: true})
	if err != nil {
		t.Fatalf("Setup() error = %v, want nil", err)
	}

	record := slog.NewRecord(time.Now(), slog.LevelInfo, "united.auth.terraform", 0)
	record.AddAttrs(
		slog.String("otel.event.name", "united.auth.terraform"),
		slog.String("united.outcome", "success"),
		slog.String("username", "operator"),
		slog.String("password", "hunter2"),
		slog.Group("lock",
			slog.String("id", "lock-123"),
			slog.String("payload", `{"id":"lock-123"}`),
		),
		slog.Group("state", slog.String("document", "sensitive-state")),
	)

	if err := handler.Handle(t.Context(), record); err != nil {
		t.Fatalf("handler.Handle() error = %v, want nil", err)
	}

	if err := shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown() error = %v, want nil", err)
	}

	records := exporter.exported()
	if len(records) != 1 {
		t.Fatalf("exported %d records, want 1", len(records))
	}

	assertRedactedExportedLog(t, records[0])
}

// assertRedactedExportedLog checks that denylisted attributes and their values
// did not reach the exporter, while safe attributes survived.
func assertRedactedExportedLog(t *testing.T, exported sdklog.Record) {
	t.Helper()

	if got, want := exported.EventName(), "united.auth.terraform"; got != want {
		t.Errorf("exported event name = %q, want %q", got, want)
	}

	var top []attribute.KeyValue

	exported.WalkAttributes(func(kv attribute.KeyValue) bool {
		top = append(top, kv)

		return true
	})

	got := map[string]string{}
	flattenAttributeValues("", top, got)

	for _, denied := range []string{"otel.event.name", "password", "lock.id", "lock.payload", "state.document"} {
		if _, found := got[denied]; found {
			t.Errorf("exported attributes contain denied key %q: %v", denied, got)
		}
	}

	for key, value := range got {
		for _, secret := range []string{"hunter2", "lock-123", "sensitive-state"} {
			if strings.Contains(value, secret) {
				t.Errorf("exported attribute %q = %q contains secret %q", key, value, secret)
			}
		}
	}

	if got["username"] != "operator" {
		t.Errorf("exported username = %q, want operator", got["username"])
	}
}

// flattenAttributeValues records leaf attributes by dotted path so a test can
// assert on nested group values.
func flattenAttributeValues(prefix string, attrs []attribute.KeyValue, out map[string]string) {
	for _, attr := range attrs {
		key := string(attr.Key)
		if prefix != "" {
			key = prefix + "." + key
		}

		switch attr.Value.Type() {
		case attribute.MAP:
			flattenAttributeValues(key, attr.Value.AsMap(), out)
		case attribute.SLICE:
			for i, value := range attr.Value.AsSlice() {
				if value.Type() == attribute.MAP {
					flattenAttributeValues(fmt.Sprintf("%s[%d]", key, i), value.AsMap(), out)
				}
			}
		default:
			out[key] = attr.Value.Emit()
		}
	}
}

func TestSetupAllNoneSkipsProviders(t *testing.T) {
	clearOTelEnv(t)
	restoreGlobals(t)

	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	t.Setenv("OTEL_METRICS_EXPORTER", "none")
	t.Setenv("OTEL_LOGS_EXPORTER", "none")

	shutdown, handler, err := telemetry.Setup(t.Context(), telemetry.SetupConfig{Enabled: true})
	if err != nil {
		t.Fatalf("Setup() error = %v, want nil", err)
	}

	if shutdown == nil {
		t.Fatal("Setup() Shutdown = nil, want non-nil")
	}

	if handler != nil {
		t.Errorf("Setup() handler = %v, want nil when logs export none", handler)
	}

	if _, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); ok {
		t.Error("global tracer provider was installed despite every signal being none")
	}

	if _, ok := otel.GetMeterProvider().(*sdkmetric.MeterProvider); ok {
		t.Error("global meter provider was installed despite every signal being none")
	}

	if _, ok := otel.GetLoggerProvider().(*sdklog.LoggerProvider); ok {
		t.Error("global logger provider was installed despite every signal being none")
	}

	if err := shutdown(t.Context()); err != nil {
		t.Errorf("Shutdown() error = %v, want nil", err)
	}
}

func TestSetupUsesConfigEndpoint(t *testing.T) {
	t.Run("config endpoint fills the OTLP default", func(t *testing.T) {
		clearOTelEnv(t)
		restoreGlobals(t)

		t.Setenv("OTEL_TRACES_EXPORTER", "none")
		t.Setenv("OTEL_METRICS_EXPORTER", "none")

		registerMemoryLogExporter(t, "config-endpoint-memory")

		shutdown, _, err := telemetry.Setup(t.Context(), telemetry.SetupConfig{
			Enabled:  true,
			Endpoint: "http://collector.example:4318",
		})
		if err != nil {
			t.Fatalf("Setup() error = %v, want nil", err)
		}

		if got, want := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"), "http://collector.example:4318"; got != want {
			t.Errorf("OTEL_EXPORTER_OTLP_ENDPOINT = %q, want %q", got, want)
		}

		if err := shutdown(t.Context()); err != nil {
			t.Errorf("Shutdown() error = %v, want nil", err)
		}
	})

	t.Run("standard OTEL endpoint wins", func(t *testing.T) {
		clearOTelEnv(t)
		restoreGlobals(t)

		t.Setenv("OTEL_TRACES_EXPORTER", "none")
		t.Setenv("OTEL_METRICS_EXPORTER", "none")
		t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://standard.example:4318")

		registerMemoryLogExporter(t, "standard-endpoint-memory")

		shutdown, _, err := telemetry.Setup(t.Context(), telemetry.SetupConfig{
			Enabled:  true,
			Endpoint: "http://config.example:4318",
		})
		if err != nil {
			t.Fatalf("Setup() error = %v, want nil", err)
		}

		if got, want := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"), "http://standard.example:4318"; got != want {
			t.Errorf("OTEL_EXPORTER_OTLP_ENDPOINT = %q, want %q", got, want)
		}

		if err := shutdown(t.Context()); err != nil {
			t.Errorf("Shutdown() error = %v, want nil", err)
		}
	})
}
