// SPDX-License-Identifier: MPL-2.0

package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/contrib/exporters/autoexport"
	"go.opentelemetry.io/contrib/propagators/autoprop"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

const (
	// defaultServiceName is the service.name used when configuration does not
	// provide one. OTEL_SERVICE_NAME still overrides it.
	defaultServiceName = "united"

	// instrumentationScope identifies United's own instrumentation in the
	// exporters.
	instrumentationScope = "united"

	// shutdownTimeout bounds the final flush of every signal.
	shutdownTimeout = 5 * time.Second

	// eventNameKey carries a registered event name into the OTel log record.
	// The log processor moves it to the record's EventName field.
	eventNameKey = "otel.event.name"
)

// Shutdown flushes and stops the configured telemetry providers. It is safe to
// call more than once and safe to call when no provider was constructed.
type Shutdown func(context.Context) error

// SetupConfig is United's telemetry configuration. Exporter selection, batch
// settings, sampling, and propagation stay in standard OTEL_* variables.
type SetupConfig struct {
	Enabled     bool
	ServiceName string
	Version     string
	InstanceID  string
	Endpoint    string
}

// Setup initialises OpenTelemetry when enabled. It returns a Shutdown function,
// an otelslog handler for the operational logger's MultiHandler (nil when logs
// are disabled), and an error.
//
// When disabled, Setup does not read exporter configuration, call autoexport,
// install providers or propagators, or start goroutines. The global OTel
// providers stay no-op, the handler is nil, and Shutdown is a no-op.
//
// When enabled, every signal defaults to otlp and may be set to none or console
// with OTEL_{TRACES,METRICS,LOGS}_EXPORTER. OTEL_METRICS_EXPORTER=prometheus is
// rejected because autoexport would open its own listener. Any signal that
// resolves to otlp requires OTEL_EXPORTER_OTLP_ENDPOINT or that signal's
// OTEL_EXPORTER_OTLP_{SIGNAL}_ENDPOINT.
//
// cfg.Endpoint is a fallback for OTEL_EXPORTER_OTLP_ENDPOINT: it is applied
// only when the global endpoint and every per-signal endpoint are unset.
// Standard OTEL_* values always win.
//
// OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES override the resource values
// Setup derives from cfg, matching resource.Default semantics.
func Setup(ctx context.Context, cfg SetupConfig) (Shutdown, slog.Handler, error) {
	if !cfg.Enabled {
		return noopShutdown, nil, nil
	}

	applyEndpointFallback(cfg.Endpoint)

	if err := verifyExporterConfig(); err != nil {
		return nil, nil, err
	}

	providers, err := buildProviders(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}

	if !providers.any() {
		slog.Warn("telemetry is enabled but every signal resolves to none; no providers constructed")

		return noopShutdown, nil, nil
	}

	providers.install()

	return providers.shutdown, providers.handler, nil
}

// noopShutdown is the idempotent shutdown used when no provider is installed.
func noopShutdown(context.Context) error { return nil }

// providerSet holds the providers built for one Setup call. A nil field means
// that signal is disabled.
type providerSet struct {
	tracer  *sdktrace.TracerProvider
	meter   *sdkmetric.MeterProvider
	logger  *sdklog.LoggerProvider
	handler slog.Handler

	once sync.Once
	err  error
}

// any reports whether at least one signal has a provider.
func (p *providerSet) any() bool {
	return p.tracer != nil || p.meter != nil || p.logger != nil
}

// install makes the built providers and the configured propagator global.
func (p *providerSet) install() {
	if p.tracer != nil {
		otel.SetTracerProvider(p.tracer)
	}

	if p.meter != nil {
		otel.SetMeterProvider(p.meter)
	}

	if p.logger != nil {
		otel.SetLoggerProvider(p.logger)
	}

	otel.SetTextMapPropagator(autoprop.NewTextMapPropagator())
}

// shutdown flushes every provider once and returns the joined result. A
// repeated call returns the first result without shutting anything down again.
func (p *providerSet) shutdown(ctx context.Context) error {
	p.once.Do(func() {
		if ctx == nil {
			ctx = context.Background()
		}

		flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()

		var errs []error

		if p.tracer != nil {
			errs = append(errs, p.tracer.Shutdown(flushCtx))
		}

		if p.meter != nil {
			errs = append(errs, p.meter.Shutdown(flushCtx))
		}

		if p.logger != nil {
			errs = append(errs, p.logger.Shutdown(flushCtx))
		}

		p.err = errors.Join(errs...)
	})

	return p.err
}

// buildProviders creates the exporters and providers described by the
// environment. Providers are not installed until Setup installs them.
func buildProviders(ctx context.Context, cfg SetupConfig) (*providerSet, error) {
	res, err := buildResource(ctx, cfg)
	if err != nil {
		return nil, err
	}

	spanExporter, err := autoexport.NewSpanExporter(ctx)
	if err != nil {
		return nil, fmt.Errorf("create trace exporter: %w", err)
	}

	metricReader, err := autoexport.NewMetricReader(ctx)
	if err != nil {
		_ = spanExporter.Shutdown(context.Background())

		return nil, fmt.Errorf("create metric reader: %w", err)
	}

	logExporter, err := autoexport.NewLogExporter(ctx)
	if err != nil {
		_ = spanExporter.Shutdown(context.Background())

		return nil, fmt.Errorf("create log exporter: %w", err)
	}

	providers := &providerSet{}

	if !autoexport.IsNoneSpanExporter(spanExporter) {
		providers.tracer = sdktrace.NewTracerProvider(
			sdktrace.WithResource(res),
			sdktrace.WithBatcher(spanExporter),
		)
	}

	if !autoexport.IsNoneMetricReader(metricReader) {
		providers.meter = sdkmetric.NewMeterProvider(
			sdkmetric.WithResource(res),
			sdkmetric.WithReader(metricReader),
		)
	}

	if !autoexport.IsNoneLogExporter(logExporter) {
		providers.logger = sdklog.NewLoggerProvider(
			sdklog.WithResource(res),
			// Redaction runs before batching so denylisted attributes never
			// reach the exporter, regardless of exporter choice.
			sdklog.WithProcessor(logProcessor{}),
			sdklog.WithProcessor(sdklog.NewBatchProcessor(logExporter)),
		)
		providers.handler = otelslog.NewHandler(
			instrumentationScope,
			otelslog.WithLoggerProvider(providers.logger),
			otelslog.WithVersion(resolveVersion(cfg.Version)),
		)
	}

	return providers, nil
}

// exporterSignal maps a signal to the standard exporter and per-signal
// endpoint variables that configure it.
type exporterSignal struct {
	name        string
	exporterEnv string
	endpointEnv string
}

// exporterSignals is the fixed order used for deterministic configuration
// errors.
var exporterSignals = []exporterSignal{
	{name: "traces", exporterEnv: "OTEL_TRACES_EXPORTER", endpointEnv: "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"},
	{name: "metrics", exporterEnv: "OTEL_METRICS_EXPORTER", endpointEnv: "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"},
	{name: "logs", exporterEnv: "OTEL_LOGS_EXPORTER", endpointEnv: "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"},
}

// applyEndpointFallback publishes cfg.Endpoint as the global OTLP endpoint only
// when no standard OTLP endpoint variable is set. Standard OTEL_* values always
// win over United configuration.
func applyEndpointFallback(endpoint string) {
	if strings.TrimSpace(endpoint) == "" {
		return
	}

	if strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")) != "" {
		return
	}

	for _, signal := range exporterSignals {
		if strings.TrimSpace(os.Getenv(signal.endpointEnv)) != "" {
			return
		}
	}

	_ = os.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)
}

// verifyExporterConfig rejects the in-app Prometheus exporter and requires an
// explicit endpoint for every signal that resolves to otlp. It runs before any
// autoexport factory so no exporter can open a listener or dial a default
// endpoint unexpectedly.
func verifyExporterConfig() error {
	for _, signal := range exporterSignals {
		if signal.name == "metrics" && containsExporter(os.Getenv(signal.exporterEnv), "prometheus") {
			return fmt.Errorf(
				"%s=prometheus is not supported: autoexport would open its own "+
					"listener; run an OpenTelemetry Collector with a Prometheus "+
					"exporter instead",
				signal.exporterEnv,
			)
		}
	}

	for _, signal := range exporterSignals {
		if !containsExporter(os.Getenv(signal.exporterEnv), "otlp") {
			continue
		}

		if strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")) != "" {
			continue
		}

		if strings.TrimSpace(os.Getenv(signal.endpointEnv)) != "" {
			continue
		}

		return fmt.Errorf(
			"%s resolves to otlp but neither OTEL_EXPORTER_OTLP_ENDPOINT nor %s is set",
			signal.exporterEnv,
			signal.endpointEnv,
		)
	}

	return nil
}

// containsExporter reports whether name appears in the comma-separated
// exporter list. An unset or empty value defaults to otlp.
func containsExporter(value, name string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return strings.EqualFold(name, "otlp")
	}

	for _, candidate := range strings.Split(value, ",") {
		if strings.EqualFold(strings.TrimSpace(candidate), name) {
			return true
		}
	}

	return false
}

// buildResource describes this service. Attributes from OTEL_RESOURCE_ATTRIBUTES
// and OTEL_SERVICE_NAME are applied after the derived values, so the standard
// variables override them.
func buildResource(ctx context.Context, cfg SetupConfig) (*resource.Resource, error) {
	serviceName := strings.TrimSpace(cfg.ServiceName)
	if serviceName == "" {
		serviceName = defaultServiceName
	}

	res, err := resource.New(ctx,
		resource.WithAttributes(
			semconv.ServiceName(serviceName),
			semconv.ServiceVersion(resolveVersion(cfg.Version)),
			semconv.ServiceInstanceID(resolveInstanceID(cfg.InstanceID)),
		),
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
	)
	if err != nil {
		return nil, fmt.Errorf("build telemetry resource: %w", err)
	}

	return res, nil
}

// resolveVersion prefers the configured version and falls back to the version
// linked into the binary.
func resolveVersion(configured string) string {
	if version := strings.TrimSpace(configured); version != "" {
		return version
	}

	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Version == "" {
		return "unknown"
	}

	return info.Main.Version
}

// resolveInstanceID prefers the configured id and otherwise uses host plus PID,
// which is unique per process and does not expose state.
func resolveInstanceID(configured string) string {
	if id := strings.TrimSpace(configured); id != "" {
		return id
	}

	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}

	return fmt.Sprintf("%s-%d", host, os.Getpid())
}

// logProcessor redacts denylisted attributes and moves otel.event.name to the
// record event name. It runs before the batch processor, so every exporter sees
// the same redacted record.
type logProcessor struct{}

// Enabled reports that every record is processed; redaction is unconditional.
func (logProcessor) Enabled(context.Context, sdklog.EnabledParameters) bool { return true }

// OnEmit redacts the record in place.
func (logProcessor) OnEmit(_ context.Context, record *sdklog.Record) error {
	attrs := make([]attribute.KeyValue, 0, record.AttributesLen())

	record.WalkAttributes(func(attr attribute.KeyValue) bool {
		key := string(attr.Key)
		if deniedPath("", key) {
			return true
		}

		if key == eventNameKey {
			record.SetEventName(attr.Value.AsString())

			return true
		}

		attrs = append(attrs, redactAttributeValue("", attr))

		return true
	})

	record.SetAttributes(attrs...)

	return nil
}

// Shutdown is a no-op because the processor owns no resources.
func (logProcessor) Shutdown(context.Context) error { return nil }

// ForceFlush is a no-op because processing happens synchronously in OnEmit.
func (logProcessor) ForceFlush(context.Context) error { return nil }

// redactAttributeValue filters nested maps and slices with the dotted path
// established by prefix. otelslog turns slog groups into map values, so a
// group named lock containing id composes the denylisted key lock.id.
func redactAttributeValue(prefix string, attr attribute.KeyValue) attribute.KeyValue {
	attr.Value = redactAttributeValueAt(joinPath(prefix, string(attr.Key)), attr.Value)

	return attr
}

// redactAttributeValueAt recursively filters a map or slice value at prefix.
func redactAttributeValueAt(prefix string, value attribute.Value) attribute.Value {
	switch value.Type() {
	case attribute.MAP:
		return attribute.MapValue(redactAttributeList(prefix, value.AsMap())...)
	case attribute.SLICE:
		values := value.AsSlice()
		for i := range values {
			values[i] = redactAttributeValueAt(prefix, values[i])
		}

		return attribute.SliceValue(values...)
	default:
		return value
	}
}

// redactAttributeList filters attributes whose group path is prefix.
func redactAttributeList(prefix string, attrs []attribute.KeyValue) []attribute.KeyValue {
	filtered := make([]attribute.KeyValue, 0, len(attrs))

	for _, attr := range attrs {
		if deniedPath(prefix, string(attr.Key)) {
			continue
		}

		filtered = append(filtered, redactAttributeValue(prefix, attr))
	}

	return filtered
}
