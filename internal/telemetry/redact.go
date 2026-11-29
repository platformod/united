// SPDX-License-Identifier: MPL-2.0

package telemetry

import (
	"context"
	"log/slog"
)

// deniedKeys are attribute keys that must never reach a log sink. Matching is
// exact, so united.state.name survives while the bare state.name does not.
// state.name is included for consistency with the metric attribute denylist:
// a state name is a group-scoped identifier, not a safe log field.
var deniedKeys = map[string]struct{}{
	"authorization":  {},
	"password":       {},
	"password:hash":  {},
	"lock.id":        {},
	"lock.payload":   {},
	"who":            {},
	"state.document": {},
	"state.bytes":    {},
	"state.name":     {},
	"master_key":     {},
	"wrapped_key":    {},
	"ciphertext":     {},
}

// Redact reports whether key must be stripped from log records.
func Redact(key string) bool {
	_, denied := deniedKeys[key]

	return denied
}

// redactingHandler drops denylisted attributes before passing a record to the
// wrapped handler. It filters attributes added with WithAttrs and attributes
// attached to each record, so every sink behind a MultiHandler sees the same
// redacted record.
type redactingHandler struct {
	inner slog.Handler
}

// Enabled reports whether the wrapped handler handles level.
func (h redactingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

// Handle copies record without denylisted attributes and forwards it.
func (h redactingHandler) Handle(ctx context.Context, record slog.Record) error {
	filtered := slog.NewRecord(record.Time, record.Level, record.Message, record.PC)

	record.Attrs(func(attr slog.Attr) bool {
		if !Redact(attr.Key) {
			filtered.AddAttrs(filterAttr(attr))
		}

		return true
	})

	return h.inner.Handle(ctx, filtered)
}

// WithAttrs filters attributes before the wrapped handler stores them.
func (h redactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return redactingHandler{inner: h.inner.WithAttrs(filterAttrs(attrs))}
}

// WithGroup forwards the group unchanged so the wrapped handler keeps its own
// group semantics.
func (h redactingHandler) WithGroup(name string) slog.Handler {
	return redactingHandler{inner: h.inner.WithGroup(name)}
}

// filterAttrs returns a copy of attrs without denylisted keys. Groups are
// copied and filtered recursively. The input slice is not mutated.
func filterAttrs(attrs []slog.Attr) []slog.Attr {
	filtered := make([]slog.Attr, 0, len(attrs))

	for _, attr := range attrs {
		if !Redact(attr.Key) {
			filtered = append(filtered, filterAttr(attr))
		}
	}

	return filtered
}

// filterAttr returns attr unchanged unless it is a group, in which case the
// group's attributes are filtered recursively.
func filterAttr(attr slog.Attr) slog.Attr {
	if attr.Value.Kind() == slog.KindGroup {
		attr.Value = slog.GroupValue(filterAttrs(attr.Value.Group())...)
	}

	return attr
}
