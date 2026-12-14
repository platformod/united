// SPDX-License-Identifier: MPL-2.0

package jobs

import (
	"context"
	"log/slog"
	"sync"

	"github.com/pocketbase/pocketbase/core"

	"github.com/platformod/united/internal/config"
	"github.com/platformod/united/internal/state"
)

// Stable cron job IDs and expressions. MustAdd replaces a job with the same ID,
// so registration stays idempotent and the framework's own jobs are untouched.
const (
	retentionCleanupID       = "retention-cleanup"
	retentionCleanupSchedule = "*/15 * * * *"

	orphanReconciliationID       = "orphan-reconciliation"
	orphanReconciliationSchedule = "17 3 * * *"

	integrityScanID       = "integrity-scan"
	integrityScanSchedule = "37 4 * * *"
)

// Deps carries the runtime dependencies the serve command builds for jobs.
type Deps struct {
	App    core.App
	Logger *slog.Logger
	Clock  state.Clock
	Config *config.Config
}

// guards holds one single-flight Guard per scheduled job, so an overlap in one
// job never blocks another.
type guards struct {
	retention *Guard
	orphan    *Guard
	integrity *Guard
}

var (
	guardsMu sync.Mutex
	active   *guards
)

// guardsFor returns the process-wide job guards, creating them on first use so
// a direct Run call works even before Register.
func guardsFor(deps Deps) *guards {
	guardsMu.Lock()
	defer guardsMu.Unlock()

	if active == nil {
		logger := deps.Logger
		if logger == nil {
			logger = slog.Default()
		}

		active = &guards{
			retention: NewGuard(context.Background(), logger),
			orphan:    NewGuard(context.Background(), logger),
			integrity: NewGuard(context.Background(), logger),
		}
	}

	return active
}

// Register adds United's three scheduled jobs. Cron callbacks run outside hook
// and transaction contexts, so they may use the captured app. It never calls
// RemoveAll, which would also remove PocketBase's log-cleanup and auto-backup
// jobs.
func Register(app core.App, deps Deps) {
	if deps.App == nil {
		deps.App = app
	}

	g := guardsFor(deps)

	app.Cron().MustAdd(retentionCleanupID, retentionCleanupSchedule, func() {
		RunRetentionCleanup(g.retention.Context(), deps)
	})

	app.Cron().MustAdd(orphanReconciliationID, orphanReconciliationSchedule, func() {
		RunOrphanReconciliation(g.orphan.Context(), deps, false)
	})

	app.Cron().MustAdd(integrityScanID, integrityScanSchedule, func() {
		RunIntegrityScan(g.integrity.Context(), deps)
	})
}

// Shutdown stops every scheduled job guard. No new run starts and an in-flight
// run observes cancellation. A later Register rebuilds fresh guards; production
// registers once per process.
func Shutdown() {
	guardsMu.Lock()
	g := active
	active = nil
	guardsMu.Unlock()

	if g == nil {
		return
	}

	g.retention.Shutdown()
	g.orphan.Shutdown()
	g.integrity.Shutdown()
}

// RunRetentionCleanup runs one retention cleanup pass. It currently acquires
// the job guard and returns; Task 4.2 replaces the body and keeps the name.
func RunRetentionCleanup(ctx context.Context, deps Deps) {
	guard := guardsFor(deps).retention

	release, ok := guard.Try()
	if !ok {
		return
	}

	defer release()

	logStub(ctx, guard, deps, retentionCleanupID)
}

// RunOrphanReconciliation runs one orphan reconciliation pass. It currently
// acquires the job guard and returns; Task 4.3 replaces the body and keeps the
// name. A dryRun reports candidates without deleting them.
func RunOrphanReconciliation(ctx context.Context, deps Deps, dryRun bool) {
	guard := guardsFor(deps).orphan

	release, ok := guard.Try()
	if !ok {
		return
	}

	defer release()

	logStub(ctx, guard, deps, orphanReconciliationID, slog.Bool("dry_run", dryRun))
}

// RunIntegrityScan runs one state integrity scan. It currently acquires the job
// guard and returns; Task 4.4 replaces the body and keeps the name.
func RunIntegrityScan(ctx context.Context, deps Deps) {
	guard := guardsFor(deps).integrity

	release, ok := guard.Try()
	if !ok {
		return
	}

	defer release()

	logStub(ctx, guard, deps, integrityScanID)
}

// logStub records that a guarded stub ran. It uses the guard context when the
// caller passes none.
func logStub(ctx context.Context, guard *Guard, deps Deps, job string, attrs ...slog.Attr) {
	if ctx == nil {
		ctx = guard.Context()
	}

	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}

	attrs = append([]slog.Attr{slog.String("job", job)}, attrs...)
	logger.LogAttrs(ctx, slog.LevelDebug, "scheduled job stub ran", attrs...)
}
