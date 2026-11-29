// SPDX-License-Identifier: MPL-2.0

package telemetry_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"reflect"
	"sync"
	"testing"

	"github.com/platformod/united/internal/telemetry"
)

// undeclaredEventMessage duplicates the unexported constant in logger.go so a
// wording change cannot slip past the test package.
const undeclaredEventMessage = "telemetry event is not declared"

// captureStdout runs fn with os.Stdout replaced by a pipe and returns
// everything fn wrote. Tests using it must not run in parallel.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() = %v", err)
	}

	original := os.Stdout

	os.Stdout = writer

	defer func() { os.Stdout = original }()

	fn()

	if err := writer.Close(); err != nil {
		t.Fatalf("close stdout pipe = %v", err)
	}

	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read stdout pipe = %v", err)
	}

	if err := reader.Close(); err != nil {
		t.Fatalf("close stdout reader = %v", err)
	}

	return string(output)
}

func decodeJSONLines(t *testing.T, output string) []map[string]any {
	t.Helper()

	var records []map[string]any

	for _, line := range splitLines(output) {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("stdout line %q is not a JSON object: %v", line, err)
		}

		records = append(records, record)
	}

	return records
}

func splitLines(output string) []string {
	var lines []string

	start := 0

	for i := range len(output) {
		if output[i] != '\n' {
			continue
		}

		if line := output[start:i]; line != "" {
			lines = append(lines, line)
		}

		start = i + 1
	}

	if line := output[start:]; line != "" {
		lines = append(lines, line)
	}

	return lines
}

func TestLoggerWritesJSONToStdout(t *testing.T) {
	output := captureStdout(t, func() {
		logger := telemetry.NewLogger(slog.LevelDebug, false, nil)

		telemetry.Event(context.Background(), logger, "united.state.read", "success",
			slog.String("united.group.id", "group"),
			slog.String("united.state.name", "app"))
		telemetry.Event(context.Background(), logger, "united.state.read", "not_found")
	})

	records := decodeJSONLines(t, output)
	if len(records) != 2 {
		t.Fatalf("stdout records = %d, want one JSON object per Event", len(records))
	}

	for _, key := range []string{"time", "level", "msg", "otel.event.name", "united.outcome"} {
		if _, ok := records[0][key]; !ok {
			t.Errorf("stdout record is missing %q: %v", key, records[0])
		}
	}

	if got, want := records[0]["msg"], "united.state.read"; got != want {
		t.Errorf("msg = %v, want %v", got, want)
	}

	if got, want := records[0]["level"], "INFO"; got != want {
		t.Errorf("level = %v, want %v", got, want)
	}

	if got, want := records[0]["otel.event.name"], "united.state.read"; got != want {
		t.Errorf("otel.event.name = %v, want %v", got, want)
	}

	if got, want := records[0]["united.outcome"], "success"; got != want {
		t.Errorf("united.outcome = %v, want %v", got, want)
	}

	if got, want := records[0]["united.group.id"], "group"; got != want {
		t.Errorf("united.group.id = %v, want %v", got, want)
	}

	if got, want := records[1]["level"], "DEBUG"; got != want {
		t.Errorf("not_found level = %v, want %v", got, want)
	}
}

func TestLoggerUsesMultiHandlerWhenEnabled(t *testing.T) {
	t.Run("both sinks receive the record", testEnabledWritesBothSinks)
	t.Run("otel handler keeps records below the stdout level", testEnabledKeepsLowLevelForOTel)
	t.Run("nil otel handler falls back to stdout", testEnabledNilOTelHandler)
	t.Run("redaction reaches the otel sink", testEnabledRedactsOTelSink)
}

func testEnabledWritesBothSinks(t *testing.T) {
	recorder := newRecordingHandler()

	output := captureStdout(t, func() {
		logger := telemetry.NewLogger(slog.LevelInfo, true, recorder)
		telemetry.Event(context.Background(), logger, "united.state.read", "success")
	})

	records := recorder.snapshot()
	if len(records) != 1 {
		t.Fatalf("OTel handler saw %d records, want 1", len(records))
	}

	if got, want := records[0].Message, "united.state.read"; got != want {
		t.Errorf("OTel msg = %q, want %q", got, want)
	}

	attrs := attrMap(records[0])
	if got, want := attrs["otel.event.name"], "united.state.read"; got != want {
		t.Errorf("OTel otel.event.name = %v, want %v", got, want)
	}

	if got, want := attrs["united.outcome"], "success"; got != want {
		t.Errorf("OTel united.outcome = %v, want %v", got, want)
	}

	if got := len(decodeJSONLines(t, output)); got != 1 {
		t.Errorf("stdout records = %d, want 1", got)
	}
}

func testEnabledKeepsLowLevelForOTel(t *testing.T) {
	recorder := newRecordingHandler()

	output := captureStdout(t, func() {
		logger := telemetry.NewLogger(slog.LevelWarn, true, recorder)
		telemetry.Event(context.Background(), logger, "united.state.read", "success")
	})

	if len(recorder.snapshot()) != 1 {
		t.Error("OTel handler did not receive the INFO record")
	}

	if records := decodeJSONLines(t, output); len(records) != 0 {
		t.Errorf("stdout wrote %d records below its level, want 0", len(records))
	}
}

func testEnabledNilOTelHandler(t *testing.T) {
	output := captureStdout(t, func() {
		logger := telemetry.NewLogger(slog.LevelInfo, true, nil)
		telemetry.Event(context.Background(), logger, "united.state.read", "success")
	})

	if got := len(decodeJSONLines(t, output)); got != 1 {
		t.Errorf("stdout records = %d, want 1", got)
	}
}

// testEnabledRedactsOTelSink guards the redacting wrapper staying outside the
// MultiHandler. If redaction were applied only to the stdout handler, this
// recording OTel sink would still see password.
func testEnabledRedactsOTelSink(t *testing.T) {
	recorder := newRecordingHandler()

	output := captureStdout(t, func() {
		logger := telemetry.NewLogger(slog.LevelInfo, true, recorder)
		logger.Info("redaction",
			slog.String("password", "hunter2"),
			slog.String("united.request.id", "request"))
	})

	records := recorder.snapshot()
	if len(records) != 1 {
		t.Fatalf("OTel handler saw %d records, want 1", len(records))
	}

	attrs := attrMap(records[0])
	if _, ok := attrs["password"]; ok {
		t.Error("OTel sink kept password")
	}

	if got, want := attrs["united.request.id"], "request"; got != want {
		t.Errorf("OTel united.request.id = %v, want %v", got, want)
	}

	stdout := decodeJSONLines(t, output)
	if len(stdout) != 1 {
		t.Fatalf("stdout records = %d, want 1", len(stdout))
	}

	if _, ok := stdout[0]["password"]; ok {
		t.Error("stdout sink kept password")
	}
}

func TestEventSetsNameAndOutcome(t *testing.T) {
	recorder := newRecordingHandler()

	captureStdout(t, func() {
		logger := telemetry.NewLogger(slog.LevelDebug, true, recorder)

		telemetry.Event(context.Background(), logger, "united.state.read", "success",
			slog.String("united.group.id", "group"))
		telemetry.Event(context.Background(), logger, "united.state.read", "not_found")
		telemetry.Event(context.Background(), logger, "united.state.read", "error")
		telemetry.Event(context.Background(), logger, "united.unknown.event", "success",
			slog.String("united.request.id", "request"))
		telemetry.Event(context.Background(), logger, "united.state.read", "undeclared",
			slog.String("united.request.id", "request"))
	})

	records := recorder.snapshot()
	if len(records) != 5 {
		t.Fatalf("OTel handler saw %d records, want 5", len(records))
	}

	t.Run("success uses the fallback level", func(t *testing.T) {
		assertRecord(t, records[0], "united.state.read", "united.state.read", slog.LevelInfo)
	})

	t.Run("not_found uses the outcome level", func(t *testing.T) {
		assertRecord(t, records[1], "united.state.read", "united.state.read", slog.LevelDebug)
	})

	t.Run("error uses the outcome level", func(t *testing.T) {
		assertRecord(t, records[2], "united.state.read", "united.state.read", slog.LevelError)
	})

	t.Run("unknown event is visible as an internal error", func(t *testing.T) {
		assertInternalError(t, records[3], "united.unknown.event")
	})

	t.Run("undeclared outcome is visible as an internal error", func(t *testing.T) {
		assertInternalError(t, records[4], "united.state.read")
	})
}

func assertRecord(t *testing.T, record slog.Record, name, message string, level slog.Level) {
	t.Helper()

	if record.Level != level {
		t.Errorf("level = %v, want %v", record.Level, level)
	}

	if got, want := record.Message, message; got != want {
		t.Errorf("msg = %q, want %q", got, want)
	}

	attrs := attrMap(record)
	if got, want := attrs["otel.event.name"], name; got != want {
		t.Errorf("otel.event.name = %v, want %v", got, want)
	}

	if _, ok := attrs["united.outcome"]; !ok {
		t.Error("record has no united.outcome attribute")
	}
}

func assertInternalError(t *testing.T, record slog.Record, name string) {
	t.Helper()

	if record.Level != slog.LevelError {
		t.Errorf("level = %v, want ERROR", record.Level)
	}

	if got, want := record.Message, undeclaredEventMessage; got != want {
		t.Errorf("internal error msg = %q, want %q", got, want)
	}

	attrs := attrMap(record)
	if got, want := attrs["otel.event.name"], name; got != want {
		t.Errorf("otel.event.name = %v, want %v", got, want)
	}

	if got, want := attrs["error.type"], "internal"; got != want {
		t.Errorf("error.type = %v, want %v", got, want)
	}

	if got, want := attrs["united.request.id"], "request"; got != want {
		t.Errorf("united.request.id = %v, want %v", got, want)
	}
}

func TestRedactionStripsDenylistedKeys(t *testing.T) {
	denied := []string{
		"authorization",
		"password",
		"password:hash",
		"lock.id",
		"lock.payload",
		"who",
		"state.document",
		"state.bytes",
		"state.name",
		"master_key",
		"wrapped_key",
		"ciphertext",
	}

	for _, key := range denied {
		t.Run(key, func(t *testing.T) {
			if !telemetry.Redact(key) {
				t.Errorf("Redact(%q) = false, want true", key)
			}
		})
	}

	t.Run("handle attributes", testRedactionHandleAttributes)
	t.Run("WithAttrs attributes", testRedactionWithAttrs)
	t.Run("group attributes", testRedactionGroupAttributes)
}

func testRedactionHandleAttributes(t *testing.T) {
	output := captureStdout(t, func() {
		logger := telemetry.NewLogger(slog.LevelInfo, false, nil)

		logger.Info("redaction",
			slog.String("authorization", "Bearer secret"),
			slog.String("password", "hunter2"),
			slog.String("united.request.id", "request"))
	})

	record := decodeJSONLines(t, output)[0]

	for _, key := range []string{"authorization", "password"} {
		if _, ok := record[key]; ok {
			t.Errorf("stdout record kept denylisted key %q", key)
		}
	}

	if got, want := record["united.request.id"], "request"; got != want {
		t.Errorf("united.request.id = %v, want %v", got, want)
	}
}

func testRedactionWithAttrs(t *testing.T) {
	output := captureStdout(t, func() {
		logger := telemetry.NewLogger(slog.LevelInfo, false, nil)
		logger.With(
			slog.String("authorization", "Bearer secret"),
			slog.String("password", "hunter2"),
			slog.String("united.request.id", "request"),
		).Info("redaction")
	})

	record := decodeJSONLines(t, output)[0]

	for _, key := range []string{"authorization", "password"} {
		if _, ok := record[key]; ok {
			t.Errorf("WithAttrs record kept denylisted key %q", key)
		}
	}

	if got, want := record["united.request.id"], "request"; got != want {
		t.Errorf("united.request.id = %v, want %v", got, want)
	}
}

func testRedactionGroupAttributes(t *testing.T) {
	output := captureStdout(t, func() {
		logger := telemetry.NewLogger(slog.LevelInfo, false, nil)
		logger.Info("redaction",
			slog.Group("request",
				slog.String("password", "hunter2"),
				slog.String("who", "someone"),
				slog.String("united.request.id", "request"),
			),
			slog.Group("authorization", slog.String("scheme", "Bearer")),
		)
	})

	record := decodeJSONLines(t, output)[0]

	group, ok := record["request"].(map[string]any)
	if !ok {
		t.Fatalf("request group = %v, want a JSON object", record["request"])
	}

	for _, key := range []string{"password", "who"} {
		if _, ok := group[key]; ok {
			t.Errorf("request group kept denylisted key %q", key)
		}
	}

	if got, want := group["united.request.id"], "request"; got != want {
		t.Errorf("request.united.request.id = %v, want %v", got, want)
	}

	if _, ok := record["authorization"]; ok {
		t.Error("record kept denylisted group name authorization")
	}
}

// TestRedactionStripsComposedGroupKeys covers group paths that spell a
// denylisted key. slog.Group renders nested JSON objects, so filtering joins
// the group path and checks it instead of trusting leaf names alone.
func TestRedactionStripsComposedGroupKeys(t *testing.T) {
	t.Run("slog.Group", testRedactionComposedSlogGroup)
	t.Run("WithGroup", testRedactionComposedWithGroup)
	t.Run("denied WithGroup", testRedactionDeniedWithGroup)
}

func testRedactionComposedSlogGroup(t *testing.T) {
	output := captureStdout(t, func() {
		logger := telemetry.NewLogger(slog.LevelInfo, false, nil)
		logger.Info("redaction",
			slog.Group("lock", slog.String("id", "lock-id")),
			slog.Group("state", slog.String("name", "app")),
			slog.Group("request", slog.String("united.state.name", "app")),
		)
	})

	record := decodeJSONLines(t, output)[0]

	assertGroupLacksKey(t, record, "lock", "id")
	assertGroupLacksKey(t, record, "state", "name")

	group, ok := record["request"].(map[string]any)
	if !ok {
		t.Fatalf("request group = %v, want a JSON object", record["request"])
	}

	if got, want := group["united.state.name"], "app"; got != want {
		t.Errorf("request.united.state.name = %v, want %v", got, want)
	}
}

func testRedactionComposedWithGroup(t *testing.T) {
	output := captureStdout(t, func() {
		logger := telemetry.NewLogger(slog.LevelInfo, false, nil)
		logger.WithGroup("lock").Info("redaction",
			slog.String("id", "lock-id"),
			slog.String("united.group.id", "group"))
	})

	record := decodeJSONLines(t, output)[0]

	assertGroupLacksKey(t, record, "lock", "id")

	group, ok := record["lock"].(map[string]any)
	if !ok {
		t.Fatalf("lock group = %v, want a JSON object", record["lock"])
	}

	if got, want := group["united.group.id"], "group"; got != want {
		t.Errorf("lock.united.group.id = %v, want %v", got, want)
	}
}

func testRedactionDeniedWithGroup(t *testing.T) {
	output := captureStdout(t, func() {
		logger := telemetry.NewLogger(slog.LevelInfo, false, nil)
		logger.WithGroup("authorization").Info("redaction",
			slog.String("scheme", "Bearer"),
			slog.String("united.request.id", "request"))
	})

	record := decodeJSONLines(t, output)[0]
	if _, ok := record["authorization"]; ok {
		t.Error("record kept denylisted WithGroup name authorization")
	}
}

func assertGroupLacksKey(t *testing.T, record map[string]any, group, key string) {
	t.Helper()

	nested, ok := record[group].(map[string]any)
	if !ok {
		return
	}

	if _, found := nested[key]; found {
		t.Errorf("%s.%s leaked", group, key)
	}
}

func TestRedactionAllowsApprovedKeys(t *testing.T) {
	approved := []string{
		"united.group.id",
		"united.state.name",
		"united.request.id",
		"united.outcome",
		"error.type",
	}

	for _, key := range approved {
		t.Run(key, func(t *testing.T) {
			if telemetry.Redact(key) {
				t.Errorf("Redact(%q) = true, want false", key)
			}
		})
	}

	t.Run("WithGroup is preserved", func(t *testing.T) {
		output := captureStdout(t, func() {
			logger := telemetry.NewLogger(slog.LevelInfo, false, nil)
			logger.WithGroup("request").Info("redaction",
				slog.String("united.request.id", "request"),
				slog.String("password", "hunter2"))
		})

		record := decodeJSONLines(t, output)[0]

		group, ok := record["request"].(map[string]any)
		if !ok {
			t.Fatalf("request group = %v, want a JSON object", record["request"])
		}

		if got, want := group["united.request.id"], "request"; got != want {
			t.Errorf("request.united.request.id = %v, want %v", got, want)
		}

		if _, ok := group["password"]; ok {
			t.Error("request group kept password")
		}
	})
}

// TestRedactionHandlerIsIdempotent sends the same record through one and then
// two redacting layers and requires identical attributes.
func TestRedactionHandlerIsIdempotent(t *testing.T) {
	recorder := newRecordingHandler()

	captureStdout(t, func() {
		base := telemetry.NewLogger(slog.LevelInfo, true, recorder)

		base.Info("redaction",
			slog.String("united.request.id", "request"),
			slog.String("password", "hunter2"),
			slog.Group("request",
				slog.String("who", "someone"),
				slog.String("united.request.id", "request"),
			))

		double := telemetry.NewLogger(slog.LevelInfo, true, base.Handler())
		double.Info("redaction",
			slog.String("united.request.id", "request"),
			slog.String("password", "hunter2"),
			slog.Group("request",
				slog.String("who", "someone"),
				slog.String("united.request.id", "request"),
			))
	})

	records := recorder.snapshot()
	if len(records) != 2 {
		t.Fatalf("recorder saw %d records, want 2", len(records))
	}

	if !reflect.DeepEqual(recordAttrs(records[0]), recordAttrs(records[1])) {
		t.Errorf("redaction is not idempotent:\nonce  = %v\ntwice = %v",
			recordAttrs(records[0]), recordAttrs(records[1]))
	}
}

func TestRedactionHandlerPreservesOrder(t *testing.T) {
	recorder := newRecordingHandler()

	captureStdout(t, func() {
		logger := telemetry.NewLogger(slog.LevelInfo, true, recorder)
		logger.Info("order",
			slog.String("united.group.id", "group"),
			slog.String("password", "hunter2"),
			slog.String("united.state.name", "app"),
			slog.String("error.type", "internal"))
	})

	records := recorder.snapshot()
	if len(records) != 1 {
		t.Fatalf("recorder saw %d records, want 1", len(records))
	}

	got := attrKeys(recordAttrs(records[0]))
	want := []string{"united.group.id", "united.state.name", "error.type"}

	if !reflect.DeepEqual(got, want) {
		t.Errorf("filtered attribute order = %v, want %v", got, want)
	}
}

func TestLookupEventReturnsCopy(t *testing.T) {
	event, ok := telemetry.LookupEvent("united.state.read")
	if !ok {
		t.Fatal("LookupEvent(united.state.read) = false, want true")
	}

	event.Name = "mutated"
	event.Outcomes[0] = "mutated"
	event.Attributes[0] = "mutated"
	event.OutcomeLevels["success"] = slog.LevelError

	again, ok := telemetry.LookupEvent("united.state.read")
	if !ok {
		t.Fatal("LookupEvent(united.state.read) = false, want true")
	}

	if got, want := again.Name, "united.state.read"; got != want {
		t.Errorf("Name = %q, want %q", got, want)
	}

	if got, want := again.Outcomes[0], "success"; got != want {
		t.Errorf("Outcomes[0] = %q, want %q", got, want)
	}

	if got, want := again.Attributes[0], "united.group.id"; got != want {
		t.Errorf("Attributes[0] = %q, want %q", got, want)
	}

	if got, want := again.OutcomeLevels["success"], slog.LevelInfo; got != want {
		t.Errorf("OutcomeLevels[success] = %v, want %v", got, want)
	}

	if _, ok := telemetry.LookupEvent("united.unknown.event"); ok {
		t.Error("LookupEvent(united.unknown.event) = true, want false")
	}
}

func attrMap(record slog.Record) map[string]any {
	attrs := make(map[string]any, record.NumAttrs())

	record.Attrs(func(attr slog.Attr) bool {
		attrs[attr.Key] = attr.Value.Any()

		return true
	})

	return attrs
}

func recordAttrs(record slog.Record) []slog.Attr {
	attrs := make([]slog.Attr, 0, record.NumAttrs())

	record.Attrs(func(attr slog.Attr) bool {
		attrs = append(attrs, attr)

		return true
	})

	return attrs
}

func attrKeys(attrs []slog.Attr) []string {
	keys := make([]string, len(attrs))
	for i, attr := range attrs {
		keys[i] = attr.Key
	}

	return keys
}

// recordingHandler captures records for assertions. Attributes added through
// WithAttrs are merged in Handle; groups are not modelled because the tests
// that need group semantics inspect JSON output.
type recordingHandler struct {
	mu      *sync.Mutex
	records *[]slog.Record
	attrs   []slog.Attr
}

func newRecordingHandler() *recordingHandler {
	return &recordingHandler{mu: &sync.Mutex{}, records: &[]slog.Record{}}
}

func (h *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordingHandler) Handle(_ context.Context, record slog.Record) error {
	if len(h.attrs) > 0 {
		combined := slog.NewRecord(record.Time, record.Level, record.Message, record.PC)
		combined.AddAttrs(h.attrs...)
		record.Attrs(func(attr slog.Attr) bool {
			combined.AddAttrs(attr)

			return true
		})
		record = combined
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	*h.records = append(*h.records, record.Clone())

	return nil
}

func (h *recordingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &recordingHandler{
		mu:      h.mu,
		records: h.records,
		attrs:   append(append([]slog.Attr(nil), h.attrs...), attrs...),
	}
}

func (h *recordingHandler) WithGroup(string) slog.Handler {
	return h
}

func (h *recordingHandler) snapshot() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()

	return append([]slog.Record(nil), *h.records...)
}
