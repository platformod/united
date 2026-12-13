// SPDX-License-Identifier: MPL-2.0

package store

// TestFailNextAudit makes the next audit write fail. It is available only to
// package tests and exists so rollback tests can inject one audit failure.
func (s *Store) TestFailNextAudit() {
	s.failNextAudit = true
}

// TestAfterVersionSave sets a hook that runs after the version record is saved
// and before the publication transaction commits. A nil hook clears it.
func (s *Store) TestAfterVersionSave(hook func()) {
	s.testAfterVersionSave = hook
}
