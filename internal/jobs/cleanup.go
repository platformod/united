// SPDX-License-Identifier: MPL-2.0

package jobs

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/platformod/united/internal/store"
	"github.com/platformod/united/internal/telemetry"
)

// Cleanup operational events from the telemetry registry.
const (
	cleanupRunEvent         = "united.cleanup.run"
	cleanupItemFailureEvent = "united.cleanup.item_failure"
)

// Cleanup phase names carried as united.phase.
const (
	cleanupPhaseGroupPurge       = "group_purge"
	cleanupPhaseVersionRetention = "version_retention"
)

var (
	// groupPurgeBatch bounds how many eligible groups one run purges.
	groupPurgeBatch = 10
	// versionRetentionBatch bounds how many versions one run removes.
	versionRetentionBatch = 1000
	// cleanupBudget bounds each phase's wall-clock run time.
	cleanupBudget = 60 * time.Second

	// cleanupBeforeItem is a test seam. It runs after candidate selection and
	// before the per-item transaction so a test can commit a policy change
	// before the recheck. It is nil in production.
	cleanupBeforeItem func()
)

// RunRetentionCleanup runs one retention cleanup pass: group retirement purge
// first, then version retention. The shared guard admitted this run, so a second
// concurrent tick is refused.
func RunRetentionCleanup(ctx context.Context, deps Deps) {
	guard := guardsFor(deps).retention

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

	if deps.App == nil {
		logger.LogAttrs(ctx, slog.LevelError,
			"retention cleanup skipped: app dependency is missing",
			slog.String("job", retentionCleanupID),
		)

		return
	}

	st := store.New(deps.App, deps.Config, logger, deps.Clock)

	purgeEligibleGroups(ctx, st, logger)

	if ctx.Err() != nil {
		return
	}

	retainVersions(ctx, st, logger)
}

// retainVersions removes eligible non-current versions, oldest first.
func retainVersions(ctx context.Context, st *store.Store, logger *slog.Logger) {
	result := cleanupPhaseResult{phase: cleanupPhaseVersionRetention}
	start := time.Now()

	candidates, err := st.EligibleRetentionVersions(ctx)
	if err != nil {
		result.failed = 1
		emitCleanupSummary(ctx, logger, result, start)

		return
	}

	result.scanned = len(candidates)
	processed := 0

	for _, candidate := range candidates {
		stop, budgetHit := cleanupItemStop(ctx, start, processed, versionRetentionBatch)
		if stop {
			result.budgetHit = budgetHit

			break
		}

		if cleanupBeforeItem != nil {
			cleanupBeforeItem()
		}

		processed++

		removed, err := st.PurgeVersion(ctx, candidate.VersionID)
		switch {
		case err != nil:
			result.failed++
			emitCleanupItemFailure(ctx, logger, result.phase, candidate.GroupID, candidate.VersionID, err)
		case removed:
			result.deleted++
		default:
			result.skipped++
		}
	}

	remaining, err := st.EligibleRetentionVersions(ctx)
	if err != nil {
		result.failed++
	} else {
		result.remaining = len(remaining)
	}

	emitCleanupSummary(ctx, logger, result, start)
}

// cleanupItemStop reports whether a phase must stop before the next item. The
// budgetHit result distinguishes a wall-clock stop from a batch or shutdown
// stop.
func cleanupItemStop(ctx context.Context, start time.Time, processed, batch int) (bool, bool) {
	if processed >= batch || ctx.Err() != nil {
		return true, false
	}

	budgetHit := time.Since(start) >= cleanupBudget

	return budgetHit, budgetHit
}

// cleanupPhaseResult carries one phase's counters into its summary event.
type cleanupPhaseResult struct {
	phase     string
	scanned   int
	deleted   int
	skipped   int
	failed    int
	remaining int
	budgetHit bool
}

// outcome classifies the phase from its counters.
func (r cleanupPhaseResult) outcome() string {
	switch {
	case r.failed > 0 && r.deleted == 0:
		return "failed"
	case r.failed > 0 || r.budgetHit || r.remaining > 0:
		return "partial"
	default:
		return "success"
	}
}

// emitCleanupSummary writes one united.cleanup.run event for a phase.
func emitCleanupSummary(
	ctx context.Context,
	logger *slog.Logger,
	result cleanupPhaseResult,
	start time.Time,
) {
	telemetry.Event(ctx, logger, cleanupRunEvent, result.outcome(),
		slog.String("united.phase", result.phase),
		slog.Int("united.count.scanned", result.scanned),
		slog.Int("united.count.deleted", result.deleted),
		slog.Int("united.count.skipped", result.skipped),
		slog.Int("united.count.failed", result.failed),
		slog.Int("united.count.remaining", result.remaining),
		slog.Int64("united.duration_ms", time.Since(start).Milliseconds()),
		slog.Bool("united.budget_hit", result.budgetHit),
	)
}

// emitCleanupItemFailure writes the per-item failure event. It carries record
// IDs and an error class, never an error message or state content.
func emitCleanupItemFailure(
	ctx context.Context,
	logger *slog.Logger,
	phase, groupID, versionID string,
	err error,
) {
	attrs := []slog.Attr{
		slog.String("united.phase", phase),
		slog.String("error.type", cleanupErrorType(err)),
	}

	if groupID != "" {
		attrs = append(attrs, slog.String("united.group.id", groupID))
	}

	if versionID != "" {
		attrs = append(attrs, slog.String("united.version.id", versionID))
	}

	telemetry.Event(ctx, logger, cleanupItemFailureEvent, "failed", attrs...)
}

// cleanupErrorType classifies an error without exposing its message.
func cleanupErrorType(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "canceled"
	default:
		return "internal"
	}
}
