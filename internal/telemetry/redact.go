// SPDX-License-Identifier: MPL-2.0

package telemetry

import (
	"context"
	"log/slog"
)

// deniedKeys are attribute keys that must never reach a log sink. Matching is
// exact, but group paths are composed before matching: a leaf named id inside a
// lock group is the key lock.id. Thus united.state.name survives while the bare
// state.name and the group path state.name do not.
//
// state.name is included for consistency with the metric attribute denylist: a
// state name is a group-scoped identifier, not a safe log field.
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
//
// prefix is the dotted group path established by WithGroup. drop is set once
// that path, or a group name on it, is denied, so every attribute nested below
// the denied group is discarded.
type redactingHandler struct {
	inner  slog.Handler
	prefix string
	drop   bool
}

// Enabled reports whether the wrapped handler handles level.
func (h redactingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

// Handle copies record without denylisted attributes and forwards it.
func (h redactingHandler) Handle(ctx context.Context, record slog.Record) error {
	filtered := slog.NewRecord(record.Time, record.Level, record.Message, record.PC)

	if !h.drop {
		record.Attrs(func(attr slog.Attr) bool {
			if !deniedPath(h.prefix, attr.Key) {
				filtered.AddAttrs(filterAttr(h.prefix, attr))
			}

			return true
		})
	}

	return h.inner.Handle(ctx, filtered)
}

// WithAttrs filters attributes before the wrapped handler stores them.
func (h redactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if h.drop {
		return h
	}

	return redactingHandler{
		inner:  h.inner.WithAttrs(filterAttrs(h.prefix, attrs)),
		prefix: h.prefix,
	}
}

// WithGroup forwards the group unchanged so the wrapped handler keeps its own
// group semantics, but tracks its path so nested attributes are matched against
// composed denylisted keys.
func (h redactingHandler) WithGroup(name string) slog.Handler {
	path := joinPath(h.prefix, name)

	return redactingHandler{
		inner:  h.inner.WithGroup(name),
		prefix: path,
		drop:   h.drop || Redact(name) || Redact(path),
	}
}

// filterAttrs returns a copy of attrs without denylisted keys. Groups are
// copied and filtered recursively with their path. The input slice is not
// mutated.
func filterAttrs(prefix string, attrs []slog.Attr) []slog.Attr {
	filtered := make([]slog.Attr, 0, len(attrs))

	for _, attr := range attrs {
		if !deniedPath(prefix, attr.Key) {
			filtered = append(filtered, filterAttr(prefix, attr))
		}
	}

	return filtered
}

// filterAttr returns attr unchanged unless it is a group, in which case the
// group's attributes are filtered recursively with the group path.
func filterAttr(prefix string, attr slog.Attr) slog.Attr {
	if attr.Value.Kind() == slog.KindGroup {
		attr.Value = slog.GroupValue(filterAttrs(joinPath(prefix, attr.Key), attr.Value.Group())...)
	}

	return attr
}

// deniedPath reports whether key, or the group path formed with prefix, is
// denylisted. Exact leaf matching still applies so password is denied at every
// depth, while prefix composition catches composed keys such as lock.id.
func deniedPath(prefix, key string) bool {
	if Redact(key) {
		return true
	}

	return prefix != "" && Redact(joinPath(prefix, key))
}

// joinPath appends key to a dotted group path.
func joinPath(prefix, key string) string {
	if prefix == "" {
		return key
	}

	return prefix + "." + key
}
