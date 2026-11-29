// SPDX-License-Identifier: MPL-2.0

package state

import "time"

// Clock supplies the current time. Production code uses the system clock;
// tests pass a fixed clock so time-dependent rules stay deterministic.
type Clock interface {
	Now() time.Time
}
