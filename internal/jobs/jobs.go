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
			retention: NewGuard(context.Background(), logger, retentionCleanupID),
			orphan:    NewGuard(context.Background(), logger, orphanReconciliationID),
			integrity: NewGuard(context.Background(), logger, integrityScanID),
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

	scheduleIntegrityScan(g.integrity.Context(), deps)
}

// Shutdown stops every scheduled job guard. No new run starts and an in-flight
// run observes cancellation. A later Register rebuilds fresh guards; production
// registers once per process.
func Shutdown() {
	guardsMu.Lock()
	g := active
	active = nil
	guardsMu.Unlock()

	resetIntegrityCursor()

	if g == nil {
		return
	}

	g.retention.Shutdown()
	g.orphan.Shutdown()
	g.integrity.Shutdown()
}
