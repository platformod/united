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

// SetCleanupBeforeGroupForTest installs a hook that runs after group candidate
// selection and before the per-item transaction. It exists so a test can change
// a group's retirement state before the recheck. A nil hook clears it.
func SetCleanupBeforeGroupForTest(hook func()) func() {
	previous := cleanupBeforeGroup
	cleanupBeforeGroup = hook

	return func() {
		cleanupBeforeGroup = previous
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

// SetOrphanLimitsForTest shrinks the orphan age guard, the brake bounds, and the
// version page size for one test. It returns a restore function.
func SetOrphanLimitsForTest(minAge time.Duration, brakeMin, brakePercent, pageSize int) func() {
	previousAge := orphanMinAge
	previousMin := orphanBrakeMin
	previousPercent := orphanBrakePercent
	previousPage := orphanPageSize

	orphanMinAge = minAge
	orphanBrakeMin = brakeMin
	orphanBrakePercent = brakePercent
	orphanPageSize = pageSize

	return func() {
		orphanMinAge = previousAge
		orphanBrakeMin = previousMin
		orphanBrakePercent = previousPercent
		orphanPageSize = previousPage
	}
}

// SetOrphanBeforeDeleteForTest installs a hook that runs after a key is chosen
// as a candidate and before it is deleted. A nil hook clears it.
func SetOrphanBeforeDeleteForTest(hook func(key string)) func() {
	previous := orphanBeforeDelete
	orphanBeforeDelete = hook

	return func() {
		orphanBeforeDelete = previous
	}
}

// SetOrphanAfterCommittedSetForTest installs a hook that runs after the
// committed-key set is built and before candidates are selected. A nil hook
// clears it.
func SetOrphanAfterCommittedSetForTest(hook func()) func() {
	previous := orphanAfterCommittedSet
	orphanAfterCommittedSet = hook

	return func() {
		orphanAfterCommittedSet = previous
	}
}

// SetIntegrityLimitsForTest shrinks the integrity-scan batch and wall-clock
// budget for one test. It returns a restore function.
func SetIntegrityLimitsForTest(batch int, budget time.Duration) func() {
	previousBatch := integrityBatch
	previousBudget := integrityBudget

	integrityBatch = batch
	integrityBudget = budget

	return func() {
		integrityBatch = previousBatch
		integrityBudget = previousBudget
	}
}

// SetIntegrityInitialDelayForTest changes the delay before the one-shot scan
// scheduled by Register. A zero delay runs immediately; a negative delay
// disables the one-shot run. It returns a restore function.
func SetIntegrityInitialDelayForTest(delay time.Duration) func() {
	previous := integrityInitialDelay
	integrityInitialDelay = delay

	return func() {
		integrityInitialDelay = previous
	}
}

// ResetIntegrityCursorForTest resets the process-wide rotation cursor.
func ResetIntegrityCursorForTest() {
	resetIntegrityCursor()
}
