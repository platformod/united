// SPDX-License-Identifier: MPL-2.0

package store

import (
	"time"

	"github.com/pocketbase/pocketbase/core"
)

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

// AuditEventTypesForTest returns every event type the catalog accepts.
func AuditEventTypesForTest() []string {
	types := make([]string, 0, len(auditCatalog))
	for eventType := range auditCatalog {
		types = append(types, eventType)
	}

	return types
}

// AuditSchemaVersionForTest returns the audit payload schema version.
func AuditSchemaVersionForTest() int {
	return auditSchemaVersion
}

// ValidateAuditDetailsForTest reports whether details match the catalogued shape
// for eventType.
func ValidateAuditDetailsForTest(eventType string, details map[string]any) error {
	_, err := validateAuditEvent(eventType, details)

	return err
}

// WriteAuditForTest appends one catalogued event through the real writer with a
// fixed actor and subject.
func WriteAuditForTest(app core.App, eventType string, details map[string]any) error {
	return writeAudit(app, auditEvent{
		Type:        eventType,
		Actor:       Actor{Type: "user", ID: "test-actor", RequestID: "req-test"},
		SubjectType: "test",
		SubjectID:   "test-subject",
		Details:     details,
	})
}
