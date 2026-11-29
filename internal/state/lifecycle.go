// SPDX-License-Identifier: MPL-2.0

package state

// Status is a logical state's lifecycle position.
type Status string

const (
	// StatusEmpty is a reserved state with no published version.
	StatusEmpty Status = "empty"
	// StatusActive is a state that serves its current version.
	StatusActive Status = "active"
	// StatusTombstoned is a deleted state that keeps its versions for retention.
	StatusTombstoned Status = "tombstoned"
	// StatusPurged is a state whose versions have been removed permanently.
	StatusPurged Status = "purged"
)

// CanTransition reports whether a logical state may move from one status to
// another. Same-status saves are allowed for empty, active, and tombstoned
// states so governed updates can be stored without a lifecycle change; purged
// states never change.
func CanTransition(from, to Status) bool {
	if to == StatusPurged {
		return from == StatusTombstoned
	}

	switch from {
	case StatusEmpty, StatusActive:
		return to == from || to == StatusActive || to == StatusTombstoned
	case StatusTombstoned:
		return to == StatusTombstoned || to == StatusActive || to == StatusEmpty
	default:
		return false
	}
}
