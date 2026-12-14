// SPDX-License-Identifier: MPL-2.0

package hooks_test

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	pbtests "github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/types"

	"github.com/platformod/united/internal/hooks"
	"github.com/platformod/united/internal/store"
	"github.com/platformod/united/tests/integration"
)

// logMirrorBaseAttrs is the exact forwarded attribute set without request_id.
var logMirrorBaseAttrs = []string{
	"pb.type",
	"pb.method",
	"pb.path",
	"pb.status",
	"pb.exec_time_ms",
	"pb.auth",
	"pb.user_ip",
	"pb.remote_ip",
	"pb.error",
}

// captureLogs is a slog.Handler that records every operational log line.
type captureLogs struct {
	mu      sync.Mutex
	entries []captureEntry
}

// captureEntry is one captured log line with its resolved attributes.
type captureEntry struct {
	level   slog.Level
	message string
	attrs   map[string]any
}

// Enabled accepts every level.
func (c *captureLogs) Enabled(context.Context, slog.Level) bool {
	return true
}

// Handle stores one record.
func (c *captureLogs) Handle(_ context.Context, record slog.Record) error {
	attrs := make(map[string]any, record.NumAttrs())
	record.Attrs(func(attr slog.Attr) bool {
		attrs[attr.Key] = attr.Value.Any()

		return true
	})

	c.mu.Lock()
	defer c.mu.Unlock()

	c.entries = append(c.entries, captureEntry{
		level:   record.Level,
		message: record.Message,
		attrs:   attrs,
	})

	return nil
}

// WithAttrs keeps the same capture sink.
func (c *captureLogs) WithAttrs([]slog.Attr) slog.Handler {
	return c
}

// WithGroup keeps the same capture sink.
func (c *captureLogs) WithGroup(string) slog.Handler {
	return c
}

// snapshot returns a copy of the captured entries.
func (c *captureLogs) snapshot() []captureEntry {
	c.mu.Lock()
	defer c.mu.Unlock()

	return slices.Clone(c.entries)
}

// TestLogMirrorSafeSubset proves a request log produces exactly the allowed
// attributes and no others, and that a non-request log is not mirrored.
func TestLogMirrorSafeSubset(t *testing.T) {
	app, capture := newLogMirrorApp(t)

	saveLogRow(t, app, requestLogData(), "GET /api/collections/groups/records")

	entries := capture.snapshot()
	if len(entries) != 1 {
		t.Fatalf("mirrored log lines = %d, want 1", len(entries))
	}

	attrs := entries[0].attrs

	assertAttrKeys(t, attrs, append(slices.Clone(logMirrorBaseAttrs), "request_id"))

	assertAttr(t, attrs, "pb.type", "request")
	assertAttr(t, attrs, "pb.method", "GET")
	assertAttr(t, attrs, "pb.path", "/api/collections/groups/records")
	assertAttr(t, attrs, "pb.status", int64(200))
	assertAttr(t, attrs, "pb.exec_time_ms", 12.5)
	assertAttr(t, attrs, "pb.auth", "users")
	assertAttr(t, attrs, "pb.user_ip", "203.0.113.7")
	assertAttr(t, attrs, "pb.remote_ip", "198.51.100.9")
	assertAttr(t, attrs, "pb.error", "")
	assertAttr(t, attrs, "request_id", "req-123")

	if _, ok := attrs["pb.truncated"]; ok {
		t.Error("pb.truncated is set on a non-truncated record")
	}

	saveLogRow(t, app, map[string]any{
		"type":    "error",
		"message": "database failure",
		"error":   "boom",
	}, "database failure")

	if got := len(capture.snapshot()); got != 1 {
		t.Errorf("mirrored log lines after a non-request record = %d, want 1", got)
	}
}

// TestLogMirrorStripsQuery proves ?ID=... and ?filter=... never reach the
// mirrored path or any other forwarded attribute.
func TestLogMirrorStripsQuery(t *testing.T) {
	app, capture := newLogMirrorApp(t)

	data := requestLogData()
	data["url"] = "/api/collections/groups/records?ID=secret-lock&filter=created%3E%272026%27"

	saveLogRow(t, app, data, "GET /api/collections/groups/records?ID=secret-lock")

	entries := capture.snapshot()
	if len(entries) != 1 {
		t.Fatalf("mirrored log lines = %d, want 1", len(entries))
	}

	assertAttr(t, entries[0].attrs, "pb.path", "/api/collections/groups/records")

	for key, value := range entries[0].attrs {
		text, ok := value.(string)
		if !ok {
			continue
		}

		for _, forbidden := range []string{"ID=", "filter=", "secret-lock", "created"} {
			if strings.Contains(text, forbidden) {
				t.Errorf("mirrored attribute %s = %q contains %q", key, text, forbidden)
			}
		}
	}
}

// TestLogMirrorDropsDetails proves details, every other meta key, referer,
// userAgent, and query strings are absent while request_id survives.
func TestLogMirrorDropsDetails(t *testing.T) {
	app, capture := newLogMirrorApp(t)

	saveLogRow(t, app, requestLogData(), "GET /api/collections/groups/records?ID=secret-lock")

	entries := capture.snapshot()
	if len(entries) != 1 {
		t.Fatalf("mirrored log lines = %d, want 1", len(entries))
	}

	attrs := entries[0].attrs

	assertAttrKeys(t, attrs, append(slices.Clone(logMirrorBaseAttrs), "request_id"))

	for _, forbidden := range []string{"details", "meta", "referer", "userAgent", "authId"} {
		if _, ok := attrs[forbidden]; ok {
			t.Errorf("mirrored attributes contain %q", forbidden)
		}
	}

	for key, value := range attrs {
		text, ok := value.(string)
		if !ok {
			continue
		}

		for _, forbidden := range []string{"secret details", "evil.example", "terraform/1.17", "secret-meta", "ID="} {
			if strings.Contains(text, forbidden) {
				t.Errorf("mirrored attribute %s = %q contains %q", key, text, forbidden)
			}
		}
	}
}

// TestLogMirrorDoesNotRecurse proves mirroring one _logs row adds exactly one
// stored _logs row: the mirror writes only to the operational logger.
func TestLogMirrorDoesNotRecurse(t *testing.T) {
	app, capture := newLogMirrorApp(t)

	before := countLogRows(t, app)

	saveLogRow(t, app, requestLogData(), "GET /api/collections/groups/records")

	if got := len(capture.snapshot()); got != 1 {
		t.Fatalf("mirrored log lines = %d, want 1", got)
	}

	if after := countLogRows(t, app); after != before+1 {
		t.Errorf("stored _logs rows = %d, want %d", after, before+1)
	}
}

// TestLogMirrorHandlesTruncatedData proves __pb_truncated__ yields the flag
// without forwarding the full data payload.
func TestLogMirrorHandlesTruncatedData(t *testing.T) {
	app, capture := newLogMirrorApp(t)

	data := requestLogData()
	data["__pb_truncated__"] = true
	data["payload"] = strings.Repeat("secret-state-bytes", 100)

	saveLogRow(t, app, data, "PATCH /api/collections/logical_states/records/abc")

	entries := capture.snapshot()
	if len(entries) != 1 {
		t.Fatalf("mirrored log lines = %d, want 1", len(entries))
	}

	attrs := entries[0].attrs

	assertAttr(t, attrs, "pb.truncated", true)
	assertAttrKeys(t, attrs, append(slices.Clone(logMirrorBaseAttrs), "pb.truncated", "request_id"))

	for key, value := range attrs {
		text, ok := value.(string)
		if !ok {
			continue
		}

		if strings.Contains(text, "secret-state-bytes") {
			t.Errorf("mirrored attribute %s carries the truncated payload", key)
		}
	}

	if _, ok := attrs["payload"]; ok {
		t.Error("mirrored attributes carry the raw data payload")
	}

	if _, ok := attrs["data"]; ok {
		t.Error("mirrored attributes carry the raw data payload")
	}
}

// newLogMirrorApp builds a migrated app with United's hooks bound to a capture
// logger.
func newLogMirrorApp(t *testing.T) (*pbtests.TestApp, *captureLogs) {
	t.Helper()

	app, deps := integration.NewApp(t)

	capture := &captureLogs{}
	logger := slog.New(capture)

	st := store.New(app, deps.Config, deps.Logger, nil)
	hooks.Register(app, st, logger)

	return app, capture
}

// requestLogData is one fully populated PocketBase request log payload.
func requestLogData() map[string]any {
	return map[string]any{
		"type":      "request",
		"execTime":  12.5,
		"method":    "GET",
		"url":       "/api/collections/groups/records?ID=secret-lock&filter=created%3E%272026%27",
		"status":    200,
		"referer":   "https://evil.example/?token=secret",
		"userAgent": "terraform/1.17",
		"auth":      "users",
		"authId":    "user-secret-id",
		"userIP":    "203.0.113.7",
		"remoteIP":  "198.51.100.9",
		"error":     "",
		"details":   map[string]any{"message": "secret details"},
		"meta": map[string]any{
			"request_id": "req-123",
			"actor":      "secret-meta",
		},
	}
}

// saveLogRow inserts one _logs row through the auxiliary database, which runs
// the model create hook chain.
func saveLogRow(t *testing.T, app core.App, data map[string]any, message string) {
	t.Helper()

	record := &core.Log{
		Message: message,
		Level:   int(slog.LevelInfo),
		Data:    types.JSONMap[any](data),
	}

	record.MarkAsNew()
	record.Id = core.GenerateDefaultRandomId()

	record.Created = types.NowDateTime()

	if err := app.AuxSave(record); err != nil {
		t.Fatalf("save _logs row: %v", err)
	}
}

// countLogRows returns the stored _logs row count.
func countLogRows(t *testing.T, app core.App) int {
	t.Helper()

	var count int
	if err := app.AuxDB().NewQuery("SELECT COUNT(*) FROM _logs").Row(&count); err != nil {
		t.Fatalf("count _logs rows: %v", err)
	}

	return count
}

// assertAttrKeys fails unless attrs carries exactly the want keys.
func assertAttrKeys(t *testing.T, attrs map[string]any, want []string) {
	t.Helper()

	got := make([]string, 0, len(attrs))
	for key := range attrs {
		got = append(got, key)
	}

	slices.Sort(got)
	slices.Sort(want)

	if !slices.Equal(got, want) {
		t.Errorf("mirrored attribute keys = %v, want %v", got, want)
	}
}

// assertAttr fails unless attrs[key] equals want.
func assertAttr(t *testing.T, attrs map[string]any, key string, want any) {
	t.Helper()

	if got, ok := attrs[key]; !ok || got != want {
		t.Errorf("mirrored attribute %s = %#v, want %#v", key, got, want)
	}
}
