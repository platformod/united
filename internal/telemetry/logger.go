// SPDX-License-Identifier: MPL-2.0

package telemetry

import (
	"context"
	"log/slog"
	"os"
)

// undeclaredEventMessage is the stable message for a programmer error: an
// event name or outcome that the registry does not declare. It carries no
// caller data, so it is safe to log at ERROR.
const undeclaredEventMessage = "telemetry event is not declared"

// NewLogger builds the operational logger. It always writes JSON to stdout at
// level. When otelEnabled is true and otelHandler is non-nil, records also go
// to the OpenTelemetry handler. Every record passes through the redacting
// handler first, so both sinks see the same redacted attributes.
func NewLogger(level slog.Level, otelEnabled bool, otelHandler slog.Handler) *slog.Logger {
	stdout := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})

	var sink slog.Handler = stdout
	if otelEnabled && otelHandler != nil {
		sink = slog.NewMultiHandler(stdout, otelHandler)
	}

	return slog.New(redactingHandler{inner: sink})
}

// Event emits one registered operational event. It selects the level from the
// event's outcome override, or the event fallback level, and adds
// otel.event.name and united.outcome to the record. The event name is the
// message.
//
// An unregistered event name or undeclared outcome is a programmer error. It
// is emitted at ERROR with error.type=internal rather than dropped, so the
// defect is visible in production.
func Event(ctx context.Context, logger *slog.Logger, name, outcome string, attrs ...slog.Attr) {
	spec, known := LookupEvent(name)

	if !known || CheckOutcome(name, outcome) != nil {
		internal := append([]slog.Attr{slog.String("error.type", "internal")}, attrs...)
		logger.LogAttrs(ctx, slog.LevelError, undeclaredEventMessage, withEnvelope(name, outcome, internal...)...)

		return
	}

	level := spec.Level
	if outcomeLevel, ok := spec.OutcomeLevels[outcome]; ok {
		level = outcomeLevel
	}

	logger.LogAttrs(ctx, level, name, withEnvelope(name, outcome, attrs...)...)
}

// withEnvelope prepends the event name and outcome that every Event record
// carries.
func withEnvelope(name, outcome string, attrs ...slog.Attr) []slog.Attr {
	envelope := []slog.Attr{
		slog.String("otel.event.name", name),
		slog.String("united.outcome", outcome),
	}

	return append(envelope, attrs...)
}
