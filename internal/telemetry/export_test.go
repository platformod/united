// SPDX-License-Identifier: MPL-2.0

package telemetry

// ResetForTest exposes reset to the external telemetry_test package. This file
// is compiled only for tests, so the production API never sees it.
func ResetForTest() {
	reset()
}
