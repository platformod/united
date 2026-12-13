// SPDX-License-Identifier: MPL-2.0

package state

import "time"

// RetentionEligible reports whether a non-current state version has passed the
// group's retention window and may be cleaned up. It is false without a
// timestamp or a positive window, and a version is eligible only strictly
// after the window ends.
func RetentionEligible(nonCurrentAt *time.Time, now time.Time, days int) bool {
	if nonCurrentAt == nil || days <= 0 {
		return false
	}

	cutoff := now.AddDate(0, 0, -days)

	return nonCurrentAt.Before(cutoff)
}
