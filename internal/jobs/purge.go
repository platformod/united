// SPDX-License-Identifier: MPL-2.0

package jobs

import (
	"context"
	"log/slog"
	"time"

	"github.com/platformod/united/internal/store"
)

// cleanupBeforeGroup is a test seam. It runs after group candidate selection
// and before the per-item transaction so a test can change a group's retirement
// state before the recheck. It is nil in production.
var cleanupBeforeGroup func()

// purgeEligibleGroups removes retirement-eligible groups, oldest request first.
// It runs before version retention so an eligible group's versions are deleted
// by the group cascade rather than one at a time.
func purgeEligibleGroups(ctx context.Context, st *store.Store, logger *slog.Logger) {
	result := cleanupPhaseResult{phase: cleanupPhaseGroupPurge}
	start := time.Now()

	candidates, err := st.EligibleRetirementGroups(ctx)
	if err != nil {
		result.failed = 1
		emitCleanupSummary(ctx, logger, result, start)

		return
	}

	result.scanned = len(candidates)
	processed := 0

	for _, candidate := range candidates {
		stop, budgetHit := cleanupItemStop(ctx, start, processed, groupPurgeBatch)
		if stop {
			result.budgetHit = budgetHit

			break
		}

		if cleanupBeforeGroup != nil {
			cleanupBeforeGroup()
		}

		processed++

		removed, err := st.PurgeGroup(ctx, candidate.GroupID)
		switch {
		case err != nil:
			result.failed++
			emitCleanupItemFailure(ctx, logger, result.phase, candidate.GroupID, "", err)
		case removed:
			result.deleted++
		default:
			result.skipped++
		}
	}

	remaining, err := st.EligibleRetirementGroups(ctx)
	if err != nil {
		result.failed++
	} else {
		result.remaining = len(remaining)
	}

	emitCleanupSummary(ctx, logger, result, start)
}
