// SPDX-License-Identifier: MPL-2.0

package jobs

import "time"

// SetCleanupLimitsForTest shrinks the cleanup batch sizes and wall-clock budget
// for one test. It returns a restore function.
func SetCleanupLimitsForTest(groups, versions int, budget time.Duration) func() {
	previousGroups := groupPurgeBatch
	previousVersions := versionRetentionBatch
	previousBudget := cleanupBudget

	groupPurgeBatch = groups
	versionRetentionBatch = versions
	cleanupBudget = budget

	return func() {
		groupPurgeBatch = previousGroups
		versionRetentionBatch = previousVersions
		cleanupBudget = previousBudget
	}
}

// SetCleanupBeforeItemForTest installs a hook that runs after candidate
// selection and before the per-item transaction. It exists so a test can commit
// a policy change before the recheck. A nil hook clears it.
func SetCleanupBeforeItemForTest(hook func()) func() {
	previous := cleanupBeforeItem
	cleanupBeforeItem = hook

	return func() {
		cleanupBeforeItem = previous
	}
}
