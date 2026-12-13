// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"

	"github.com/pocketbase/pocketbase/core"
)

var (
	// ErrCredentialBusy means another mutation already holds the credential's
	// guard. The API maps it to 409 and the call never waits for the guard.
	ErrCredentialBusy = errors.New("credential is being changed")

	// ErrCredentialNotFound means the credential ID does not exist. The API maps
	// it to 404.
	ErrCredentialNotFound = errors.New("credential not found")
)

// credentialGuardSet holds one non-blocking guard per credential ID. Entries
// are created on first use and retained; the set is bounded by the number of
// credential rows, so it needs no eviction.
type credentialGuardSet struct {
	mu   sync.Mutex
	byID map[string]*sync.Mutex
}

// guard returns the mutex for credentialID, creating it on first use.
func (g *credentialGuardSet) guard(credentialID string) *sync.Mutex {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.byID == nil {
		g.byID = make(map[string]*sync.Mutex)
	}

	guard, ok := g.byID[credentialID]
	if !ok {
		guard = &sync.Mutex{}
		g.byID[credentialID] = guard
	}

	return guard
}

// tryAcquire takes credentialID's guard without waiting. It returns the release
// function and true on success, or nil and false when another mutation holds
// the guard.
func (g *credentialGuardSet) tryAcquire(credentialID string) (func(), bool) {
	guard := g.guard(credentialID)
	if !guard.TryLock() {
		return nil, false
	}

	return guard.Unlock, true
}

// RotateCredential replaces a credential's secret and returns the new one-time
// plaintext. The old secret stops authenticating when the transaction commits.
//
// The actor must be an owner of the credential's group; a superuser is trusted.
// A concurrent mutation of the same credential returns ErrCredentialBusy
// immediately instead of waiting. The new secret is returned only to the
// caller and is never written to the audit trail or a log.
func (s *Store) RotateCredential(
	ctx context.Context,
	actor Actor,
	credentialID string,
) (string, error) {
	release, ok := s.credentialGuards.tryAcquire(credentialID)
	if !ok {
		return "", ErrCredentialBusy
	}

	defer release()

	var secret string

	err := s.app.RunInTransaction(func(txApp core.App) error {
		var err error

		secret, err = s.rotateCredential(txApp, actor, credentialID)

		return err
	})
	if err != nil {
		return "", err
	}

	// Log only after the transaction commits, and never include the secret.
	if s.logger != nil {
		s.logger.DebugContext(ctx, "credential rotated", "credential_id", credentialID)
	}

	return secret, nil
}

// rotateCredential applies one rotation inside the transaction opened by
// RotateCredential and returns the new plaintext secret.
func (s *Store) rotateCredential(
	txApp core.App,
	actor Actor,
	credentialID string,
) (string, error) {
	record, err := loadCredential(txApp, credentialID)
	if err != nil {
		return "", err
	}

	groupID := record.GetString("group")

	if err := ensureOwner(txApp, groupID, actor); err != nil {
		return "", err
	}

	secret, err := randomToken(credentialSecretBytes)
	if err != nil {
		return "", err
	}

	now := s.clock.Now()
	wasEnabled := record.GetBool("enabled")

	// SetPassword hashes the new secret and leaves only the hash and the
	// plaintext held by this transaction. The plaintext never reaches SQL.
	record.SetPassword(secret)
	record.Set("rotated_at", now)
	record.Set("enabled", true)

	if !wasEnabled {
		record.Set("enabled_at", now)
	}

	record.Set("rotate_credential", false)

	if err := txApp.Save(record); err != nil {
		return "", fmt.Errorf("store: save rotated credential: %w", err)
	}

	if err := s.writeAudit(txApp, auditEvent{
		Type:        "credential_rotated",
		Actor:       actor,
		SubjectType: "credential",
		SubjectID:   record.Id,
		GroupID:     groupID,
	}); err != nil {
		return "", err
	}

	return secret, nil
}

// SetCredentialEnabled disables or enables a credential. The stored password
// bytes are preserved, so re-enabling restores the same password. The actor
// must be an owner of the credential's group; a superuser is trusted.
//
// A request that would not change the flag is a no-op: it returns nil and
// writes no audit event. A concurrent mutation of the same credential returns
// ErrCredentialBusy immediately.
func (s *Store) SetCredentialEnabled(
	ctx context.Context,
	actor Actor,
	credentialID string,
	enabled bool,
) error {
	release, ok := s.credentialGuards.tryAcquire(credentialID)
	if !ok {
		return ErrCredentialBusy
	}

	defer release()

	err := s.app.RunInTransaction(func(txApp core.App) error {
		return s.setCredentialEnabled(txApp, actor, credentialID, enabled)
	})
	if err != nil {
		return err
	}

	if s.logger != nil {
		s.logger.DebugContext(ctx, "credential enabled state changed", "credential_id", credentialID)
	}

	return nil
}

// setCredentialEnabled applies one enable or disable inside the transaction
// opened by SetCredentialEnabled.
func (s *Store) setCredentialEnabled(
	txApp core.App,
	actor Actor,
	credentialID string,
	enabled bool,
) error {
	record, err := loadCredential(txApp, credentialID)
	if err != nil {
		return err
	}

	groupID := record.GetString("group")

	if err := ensureOwner(txApp, groupID, actor); err != nil {
		return err
	}

	if record.GetBool("enabled") == enabled {
		return nil
	}

	now := s.clock.Now()

	// The password field is untouched, so its stored hash is preserved.
	record.Set("enabled", enabled)

	if enabled {
		record.Set("enabled_at", now)
	} else {
		record.Set("disabled_at", now)
	}

	record.Set("rotate_credential", false)

	if err := txApp.Save(record); err != nil {
		return fmt.Errorf("store: save credential enabled state: %w", err)
	}

	eventType := "credential_disabled"
	if enabled {
		eventType = "credential_enabled"
	}

	return s.writeAudit(txApp, auditEvent{
		Type:        eventType,
		Actor:       actor,
		SubjectType: "credential",
		SubjectID:   record.Id,
		GroupID:     groupID,
	})
}

// loadCredential loads one credential, mapping a missing row to
// ErrCredentialNotFound.
func loadCredential(app core.App, credentialID string) (*core.Record, error) {
	if credentialID == "" {
		return nil, ErrCredentialNotFound
	}

	record, err := app.FindRecordById("terraform_credentials", credentialID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrCredentialNotFound
		}

		return nil, fmt.Errorf("store: find credential: %w", err)
	}

	return record, nil
}
