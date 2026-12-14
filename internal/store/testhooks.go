// SPDX-License-Identifier: MPL-2.0

package store

// TestFailNextAudit makes the next audit write fail. It is a test-only seam:
// no production path calls it. It lives outside export_test.go so other
// packages' tests, such as the offline rekey rollback test, can inject one
// audit failure and prove the surrounding transaction rolls back.
func (s *Store) TestFailNextAudit() {
	s.failNextAudit = true
}
