// SPDX-License-Identifier: MPL-2.0

package jobs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	pbtests "github.com/pocketbase/pocketbase/tests"

	"github.com/platformod/united/internal/jobs"
	"github.com/platformod/united/tests/integration"
)

// skippedEvent is the telemetry event the guard emits when it refuses a run.
const skippedEvent = "united.cleanup.skipped"

// testGuardJob is the job ID a guard under test reports as united.phase.
const testGuardJob = "retention-cleanup"

// eventRecord is one JSON log line reduced to the fields these tests assert.
type eventRecord struct {
	Message string `json:"msg"`
	Event   string `json:"otel.event.name"`
	Outcome string `json:"united.outcome"`
	Phase   string `json:"united.phase"`
}

// TestGuardSingleFlight proves the guard admits one holder at a time, admits
// the next holder after release, treats a double release as harmless, and
// picks exactly one winner under contention.
func TestGuardSingleFlight(t *testing.T) {
	guard := jobs.NewGuard(context.Background(), discardLogger(), testGuardJob)

	release, ok := guard.Try()
	if !ok || release == nil {
		t.Fatalf("first Try() = (non-nil=%t, %t), want (true, true)", release != nil, ok)
	}

	if second, ok := guard.Try(); ok || second != nil {
		t.Fatalf("second Try() while held = (non-nil=%t, %t), want (false, false)", second != nil, ok)
	}

	release()
	release() // A double release must not corrupt the guard.

	next, ok := guard.Try()
	if !ok || next == nil {
		t.Fatalf("Try() after release = (non-nil=%t, %t), want (true, true)", next != nil, ok)
	}

	next()

	const contenders = 32

	winners := contentionWinners(guard, contenders)
	if len(winners) != 1 {
		t.Fatalf("concurrent Try() winners = %d, want 1", len(winners))
	}

	winners[0]()

	after, ok := guard.Try()
	if !ok || after == nil {
		t.Fatalf("Try() after winner released = (non-nil=%t, %t), want (true, true)", after != nil, ok)
	}

	after()
}

// TestGuardShutdown proves Shutdown cancels the guard context, lets the
// in-flight holder observe cancellation and release, refuses new callers, and
// tolerates a second Shutdown.
func TestGuardShutdown(t *testing.T) {
	var buf bytes.Buffer

	guard := jobs.NewGuard(context.Background(), jsonLogger(&buf), testGuardJob)

	release, ok := guard.Try()
	if !ok || release == nil {
		t.Fatalf("Try() = (non-nil=%t, %t), want (true, true)", release != nil, ok)
	}

	guard.Shutdown()

	select {
	case <-guard.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("guard context was not cancelled by Shutdown()")
	}

	// The in-flight job keeps its release and can finish cleanly.
	release()
	release()

	if second, ok := guard.Try(); ok || second != nil {
		t.Fatalf("Try() after Shutdown() = (non-nil=%t, %t), want (false, false)", second != nil, ok)
	}

	guard.Shutdown() // A second Shutdown must be safe.

	records := decodeRecords(t, &buf)
	if got := countSkipped(records, "shutdown"); got != 1 {
		t.Fatalf("shutdown skip records = %d, want 1", got)
	}

	if len(records) != 1 {
		t.Fatalf("captured records = %d, want only the shutdown skip", len(records))
	}

	if records[0].Phase != testGuardJob {
		t.Errorf("shutdown skip phase = %q, want %q", records[0].Phase, testGuardJob)
	}
}

// TestCronRegistration proves Register adds exactly United's three jobs with
// their stable expressions, leaves the framework jobs untouched, and does not
// duplicate jobs when called twice.
func TestCronRegistration(t *testing.T) {
	app, deps := integration.NewApp(t)

	restore := jobs.SetIntegrityInitialDelayForTest(-1)
	t.Cleanup(restore)

	before := cronExpressions(t, app)
	if len(before) == 0 {
		t.Fatal("test app has no built-in cron jobs")
	}

	jobs.Register(app, jobs.Deps{
		App:    app,
		Logger: deps.Logger,
		Clock:  deps.Clock,
		Config: deps.Config,
	})

	want := map[string]string{
		"retention-cleanup":     "*/15 * * * *",
		"orphan-reconciliation": "17 3 * * *",
		"integrity-scan":        "37 4 * * *",
	}

	after := cronExpressions(t, app)

	for id, expression := range want {
		got, ok := after[id]
		if !ok {
			t.Errorf("cron job %q is not registered", id)

			continue
		}

		if got != expression {
			t.Errorf("cron job %q expression = %q, want %q", id, got, expression)
		}
	}

	if len(after) != len(before)+len(want) {
		t.Errorf("cron job count = %d, want %d", len(after), len(before)+len(want))
	}

	for id, expression := range before {
		if after[id] != expression {
			t.Errorf("built-in cron job %q changed: got %q, want %q", id, after[id], expression)
		}
	}

	// MustAdd replaces by ID; a second registration must not duplicate jobs or
	// drop the framework's own jobs.
	jobs.Register(app, jobs.Deps{App: app, Logger: deps.Logger})

	if again := cronExpressions(t, app); len(again) != len(after) {
		t.Errorf("cron job count after second Register = %d, want %d", len(again), len(after))
	}
}

// TestOverlapSkips proves two overlapping runs yield one skip record with the
// overlap outcome.
func TestOverlapSkips(t *testing.T) {
	var buf bytes.Buffer

	guard := jobs.NewGuard(context.Background(), jsonLogger(&buf), testGuardJob)

	release, ok := guard.Try()
	if !ok || release == nil {
		t.Fatalf("first Try() = (non-nil=%t, %t), want (true, true)", release != nil, ok)
	}

	if second, ok := guard.Try(); ok || second != nil {
		t.Fatalf("overlapping Try() = (non-nil=%t, %t), want (false, false)", second != nil, ok)
	}

	release()

	records := decodeRecords(t, &buf)
	if got := countSkipped(records, "overlap"); got != 1 {
		t.Fatalf("overlap skip records = %d, want 1", got)
	}

	for _, record := range records {
		if record.Event != skippedEvent {
			t.Errorf("unexpected event %q in captured records", record.Event)
		}

		if record.Phase != testGuardJob {
			t.Errorf("overlap skip phase = %q, want %q", record.Phase, testGuardJob)
		}
	}
}

// contentionWinners releases n goroutines at once and returns the release funcs
// of the Try calls that won.
func contentionWinners(guard *jobs.Guard, n int) []func() {
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		winners []func()
	)

	start := make(chan struct{})

	for range n {
		wg.Add(1)

		go func() {
			defer wg.Done()

			<-start

			winner, ok := guard.Try()
			if !ok {
				return
			}

			mu.Lock()

			winners = append(winners, winner)
			mu.Unlock()
		}()
	}

	close(start)
	wg.Wait()

	return winners
}

// discardLogger returns a logger that drops every record.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// jsonLogger returns a JSON logger that writes to buf.
func jsonLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// decodeRecords parses every JSON log line in buf.
func decodeRecords(t *testing.T, buf *bytes.Buffer) []eventRecord {
	t.Helper()

	var records []eventRecord

	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}

		var record eventRecord
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("decode log line %q: %v", line, err)
		}

		records = append(records, record)
	}

	return records
}

// countSkipped counts skip records with the given outcome.
func countSkipped(records []eventRecord, outcome string) int {
	count := 0

	for _, record := range records {
		if record.Event == skippedEvent && record.Outcome == outcome {
			count++
		}
	}

	return count
}

// cronExpressions maps every registered cron job ID to its expression.
func cronExpressions(t *testing.T, app *pbtests.TestApp) map[string]string {
	t.Helper()

	expressions := make(map[string]string)

	for _, job := range app.Cron().Jobs() {
		expressions[job.Id()] = job.Expression()
	}

	return expressions
}
