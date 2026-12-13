// SPDX-License-Identifier: MPL-2.0

package store

import "time"

// RetirementEligibleAt exposes the retirement cutoff helper to package tests.
func RetirementEligibleAt(requestedAt time.Time, retentionDays int, now time.Time) bool {
	return retirementEligible(&requestedAt, retentionDays, now)
}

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

// TestLockCredential takes the credential's mutation guard and returns the
// release function. It exists only so a test can prove a concurrent mutation
// returns ErrCredentialBusy instead of waiting.
func (s *Store) TestLockCredential(credentialID string) func() {
	guard := s.credentialGuards.guard(credentialID)
	guard.Lock()

	return guard.Unlock
}
