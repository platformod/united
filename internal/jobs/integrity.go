// SPDX-License-Identifier: MPL-2.0

package jobs

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/platformod/united/internal/store"
	"github.com/platformod/united/internal/telemetry"
)

// Integrity-scan operational events from the telemetry registry.
const (
	integrityRunEvent     = "united.integrity_scan.run"
	integrityFailureEvent = "united.integrity_scan.failure"
)

// Integrity run outcomes declared by the registry.
const (
	integrityOutcomeSuccess = "success"
	integrityOutcomePartial = "partial"
	integrityOutcomeFailed  = "failed"
)

// Integrity failure classes declared as outcomes by the registry.
const (
	integrityClassMissing = "missing"
	integrityClassDecrypt = "decrypt"
	integrityClassLength  = "length"
	integrityClassDigest  = "digest"
)

// integrityAgeInstrumentName is the registry metric recording the age of the
// last fully successful scan.
const integrityAgeInstrumentName = "united.integrity_scan.last_success_age"

var (
	// integrityBatch bounds how many current versions one run checks.
	integrityBatch = 100
	// integrityBudget bounds one run's wall-clock time.
	integrityBudget = 60 * time.Second
	// integrityInitialDelay delays the one-shot run Register schedules after
	// serve. A negative value disables the one-shot run in tests.
	integrityInitialDelay = 30 * time.Second
)

// integrityRotation is the process-wide in-memory cursor that resumes a
// truncated scan at the oldest unchecked state. A restart resets it.
var integrityRotation struct {
	mu     sync.Mutex
	offset int
}

// integrityResult carries one run's counters into its summary event.
type integrityResult struct {
	checked   int
	failed    int
	remaining int
	budgetHit bool
	fatal     bool
}

// outcome classifies the run from its counters and stop reason.
func (r integrityResult) outcome() string {
	switch {
	case r.fatal:
		return integrityOutcomeFailed
	case r.failed > 0 || r.budgetHit || r.remaining > 0:
		return integrityOutcomePartial
	default:
		return integrityOutcomeSuccess
	}
}

// RunIntegrityScan runs one current-version integrity scan. It reads and
// decrypts each active state's current version, checks its recorded length and
// SHA-256, and never writes a row or a file. The shared guard makes the run
// single-flight.
func RunIntegrityScan(ctx context.Context, deps Deps) {
	guard := guardsFor(deps).integrity

	release, ok := guard.Try()
	if !ok {
		return
	}

	defer release()

	if ctx == nil {
		ctx = guard.Context()
	}

	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}

	start := time.Now()
	result := scanIntegrity(ctx, deps, logger, start)

	telemetry.Event(ctx, logger, integrityRunEvent, result.outcome(),
		slog.Int("united.count.checked", result.checked),
		slog.Int("united.count.failed", result.failed),
		slog.Int("united.count.remaining", result.remaining),
		slog.Int64("united.duration_ms", time.Since(start).Milliseconds()),
	)

	recordIntegritySuccessAge(ctx, result.outcome() == integrityOutcomeSuccess)
}

// scanIntegrity pages candidates from the rotation cursor and verifies them.
func scanIntegrity(
	ctx context.Context,
	deps Deps,
	logger *slog.Logger,
	start time.Time,
) integrityResult {
	result := integrityResult{}

	if deps.App == nil {
		result.fatal = true

		return result
	}

	st := store.New(deps.App, deps.Config, logger, deps.Clock)

	total, err := st.CountIntegrityCandidates(ctx)
	if err != nil {
		result.fatal = true

		return result
	}

	if total == 0 {
		resetIntegrityCursor()

		return result
	}

	offset := integrityCursor()
	if offset < 0 || offset >= total {
		offset = 0
	}

	candidates, budgetHit, err := loadIntegrityCandidates(ctx, st, offset, start)
	if err != nil {
		result.fatal = true

		setIntegrityCursor(offset)

		return result
	}

	result.budgetHit = budgetHit
	result, next := verifyIntegrityCandidates(ctx, st, logger, start, candidates, result, offset, total)

	setIntegrityCursor(next)

	switch {
	case result.checked == 0:
		// No state was checked, so the whole remaining rotation is still due.
		result.remaining = total - offset
	case next != 0:
		result.remaining = total - next
	}

	return result
}

// loadIntegrityCandidates fetches one batch from offset unless the budget is
// already exhausted, in which case it reports a budget hit.
func loadIntegrityCandidates(
	ctx context.Context,
	st *store.Store,
	offset int,
	start time.Time,
) ([]store.IntegrityCandidate, bool, error) {
	if time.Since(start) >= integrityBudget || ctx.Err() != nil {
		return nil, true, nil
	}

	candidates, err := integrityCandidatePage(ctx, st, offset)
	if err != nil {
		return nil, false, err
	}

	return candidates, false, nil
}

// integrityCandidatePage returns one batch starting at offset, wrapping to the
// start of the rotation when the tail is shorter than a batch.
func integrityCandidatePage(
	ctx context.Context,
	st *store.Store,
	offset int,
) ([]store.IntegrityCandidate, error) {
	page, err := st.IntegrityCandidates(ctx, offset, integrityBatch)
	if err != nil {
		return nil, err
	}

	if len(page) >= integrityBatch || offset == 0 {
		return page, nil
	}

	wrapped, err := st.IntegrityCandidates(ctx, 0, integrityBatch-len(page))
	if err != nil {
		return nil, err
	}

	return append(page, wrapped...), nil
}

// verifyIntegrityCandidates decrypts and verifies each candidate until the
// batch or the wall-clock budget stops the run. It returns the next rotation
// offset, which wraps to zero when the run reaches the end of the set.
func verifyIntegrityCandidates(
	ctx context.Context,
	st *store.Store,
	logger *slog.Logger,
	start time.Time,
	candidates []store.IntegrityCandidate,
	result integrityResult,
	offset, total int,
) (integrityResult, int) {
	position := offset

	for _, candidate := range candidates {
		if result.checked >= integrityBatch {
			break
		}

		if ctx.Err() != nil || time.Since(start) >= integrityBudget {
			result.budgetHit = true

			break
		}

		result.checked++
		position++

		if position >= total {
			position = 0
		}

		if _, _, err := st.ReadState(ctx, candidate.GroupID, candidate.Name); err != nil {
			result.failed++

			emitIntegrityFailure(ctx, logger, candidate, err)
		}
	}

	return result, position
}

// emitIntegrityFailure writes one failure event with the class and record IDs.
// It never carries state bytes, ciphertext, keys, or digests.
func emitIntegrityFailure(
	ctx context.Context,
	logger *slog.Logger,
	candidate store.IntegrityCandidate,
	err error,
) {
	telemetry.Event(ctx, logger, integrityFailureEvent, integrityFailureClass(err),
		slog.String("united.version.id", candidate.VersionID),
		slog.String("united.state.id", candidate.StateID),
		slog.String("united.group.id", candidate.GroupID),
	)
}

// integrityFailureClass maps a store integrity error to the registry outcome.
// An unclassified integrity failure means a missing record or group, so it is
// reported as missing.
func integrityFailureClass(err error) string {
	switch {
	case errors.Is(err, store.ErrStateIntegrityLength):
		return integrityClassLength
	case errors.Is(err, store.ErrStateIntegrityDigest):
		return integrityClassDigest
	case errors.Is(err, store.ErrStateIntegrityDecrypt),
		errors.Is(err, store.ErrStateIntegrityGroupKey):
		return integrityClassDecrypt
	default:
		return integrityClassMissing
	}
}

// integrityCursor returns the current rotation offset.
func integrityCursor() int {
	integrityRotation.mu.Lock()
	defer integrityRotation.mu.Unlock()

	return integrityRotation.offset
}

// setIntegrityCursor stores the next rotation offset.
func setIntegrityCursor(offset int) {
	integrityRotation.mu.Lock()
	defer integrityRotation.mu.Unlock()

	integrityRotation.offset = offset
}

// resetIntegrityCursor restarts the rotation at the oldest state.
func resetIntegrityCursor() {
	setIntegrityCursor(0)
}

// scheduleIntegrityScan runs one scan shortly after serve. It observes the
// guard context so shutdown stops the pending run.
func scheduleIntegrityScan(ctx context.Context, deps Deps) {
	if integrityInitialDelay < 0 {
		return
	}

	delay := integrityInitialDelay

	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()

		select {
		case <-ctx.Done():
		case <-timer.C:
			RunIntegrityScan(ctx, deps)
		}
	}()
}

var (
	// integrityAgeMu guards the last fully successful scan time.
	integrityAgeMu sync.Mutex
	// integrityLastSuccess is the start-relative instant of the last fully
	// successful scan. The zero value means no scan has succeeded yet.
	integrityLastSuccess time.Time

	integrityGaugeOnce sync.Once
	integrityGauge     metric.Int64Gauge
	integrityGaugeErr  error
)

// recordIntegritySuccessAge records the age of the last fully successful scan.
// A run that is not fully successful leaves the timestamp unchanged so the age
// keeps growing.
func recordIntegritySuccessAge(ctx context.Context, success bool) {
	now := time.Now()

	integrityAgeMu.Lock()
	if success {
		integrityLastSuccess = now
	}

	last := integrityLastSuccess
	integrityAgeMu.Unlock()

	if last.IsZero() {
		return
	}

	gauge := integrityAgeInstrument()
	if gauge == nil {
		return
	}

	gauge.Record(ctx, int64(now.Sub(last).Seconds()))
}

// integrityAgeInstrument returns the last-success age gauge, or nil when the
// instrument cannot be built. The OTel meter is a no-op when telemetry is
// disabled.
func integrityAgeInstrument() metric.Int64Gauge {
	integrityGaugeOnce.Do(func() {
		integrityGauge, integrityGaugeErr = otel.Meter("united/jobs").Int64Gauge(
			integrityAgeInstrumentName,
			metric.WithUnit("s"),
			metric.WithDescription("Age of the last successful state integrity scan."),
		)
	})

	if integrityGaugeErr != nil {
		return nil
	}

	return integrityGauge
}
