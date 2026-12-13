// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/pocketbase/pocketbase/core"

	"github.com/platformod/united/internal/state"
)

// AcquireLock decides a Terraform LOCK request against the named state. A new
// name is reserved as an empty logical state in the same transaction, and the
// group status and state status are rechecked so a lifecycle change between
// authentication and the lock is observed.
//
// The stored payload is req.Raw, the exact request bytes, so a contended repeat
// can echo them unchanged. A live lease held by the same ID is idempotent and
// changes neither the payload nor the expiry.
func (s *Store) AcquireLock(
	ctx context.Context,
	groupID, name string,
	req state.LockRequest,
	actor Actor,
) (state.LockOutcome, *state.Lease, error) {
	normalized, err := state.NormalizeName(name)
	if err != nil {
		return state.LockInvalid, nil, fmt.Errorf("store: acquire lock: %w", err)
	}

	var (
		outcome state.LockOutcome
		lease   *state.Lease
	)

	err = s.app.RunInTransaction(func(txApp core.App) error {
		var txErr error

		outcome, lease, txErr = s.acquireLock(txApp, groupID, normalized, req, actor)

		return txErr
	})
	if err != nil {
		return state.LockInvalid, nil, err
	}

	if s.logger != nil && outcome == state.LockAcquired {
		s.logger.DebugContext(ctx, "state lock acquired", "group_id", groupID, "actor_id", actor.ID)
	}

	return outcome, lease, nil
}

// acquireLock performs the lock decision inside one transaction. A tombstoned
// or purged state is reported as LockGone without changing the record.
func (s *Store) acquireLock(
	app core.App,
	groupID, name string,
	req state.LockRequest,
	actor Actor,
) (state.LockOutcome, *state.Lease, error) {
	groupRecord, err := activeGroupForWrite(app, groupID)
	if err != nil {
		return state.LockInvalid, nil, err
	}

	stateRecord, created, err := stateForWrite(app, groupID, name)
	if errors.Is(err, ErrStateTombstoned) || errors.Is(err, ErrStatePurged) {
		return state.LockGone, nil, nil
	}

	if err != nil {
		return state.LockInvalid, nil, err
	}

	decided, outcome := state.Acquire(
		leaseFromRecord(stateRecord),
		req,
		s.clock.Now(),
		effectiveLeaseDuration(groupRecord, s.cfg.LockLeaseDuration),
	)

	lease, err := storeLease(app, stateRecord, decided, outcome)
	if err != nil {
		return state.LockInvalid, nil, err
	}

	if created {
		if err := s.writeAudit(app, auditEvent{
			Type:        auditLogicalStateCreated,
			Actor:       actor,
			SubjectType: "logical_state",
			SubjectID:   stateRecord.Id,
			GroupID:     groupID,
			Details: map[string]any{
				"state_name": name,
			},
		}); err != nil {
			return state.LockInvalid, nil, err
		}
	}

	return outcome, lease, nil
}

// storeLease persists an acquired lease and returns the lease a response needs.
// Idempotent and contended requests keep the stored lease untouched.
func storeLease(
	app core.App,
	stateRecord *core.Record,
	decided state.Lease,
	outcome state.LockOutcome,
) (*state.Lease, error) {
	if outcome != state.LockAcquired {
		return leaseFromRecord(stateRecord), nil
	}

	stateRecord.Set("lock_id", decided.ID)
	stateRecord.Set("lock_payload", decided.Payload)
	stateRecord.Set("lock_acquired_at", decided.AcquiredAt)
	stateRecord.Set("lock_expires_at", decided.ExpiresAt)

	if err := app.Save(stateRecord); err != nil {
		return nil, fmt.Errorf("store: save state lock: %w", err)
	}

	return &decided, nil
}

// ReleaseLock releases the named state's lease when id owns it. A missing state
// or an absent or expired lease is a successful no-op. A live lease owned by a
// different ID is a mismatch that changes nothing.
func (s *Store) ReleaseLock(
	ctx context.Context,
	groupID, name, id string,
	actor Actor,
) (state.LockOutcome, error) {
	normalized, err := state.NormalizeName(name)
	if err != nil {
		return state.LockInvalid, fmt.Errorf("store: release lock: %w", err)
	}

	var outcome state.LockOutcome

	err = s.app.RunInTransaction(func(txApp core.App) error {
		if _, err := activeGroupForWrite(txApp, groupID); err != nil {
			return err
		}

		stateRecord, err := findState(txApp, groupID, normalized)
		if err != nil {
			if errors.Is(err, ErrStateNotFound) {
				outcome = state.LockNotFound

				return nil
			}

			return err
		}

		outcome = state.Release(leaseFromRecord(stateRecord), id, s.clock.Now())
		if outcome != state.LockReleased {
			return nil
		}

		stateRecord.Set("lock_id", "")
		stateRecord.Set("lock_payload", "")
		stateRecord.Set("lock_acquired_at", "")
		stateRecord.Set("lock_expires_at", "")

		if err := txApp.Save(stateRecord); err != nil {
			return fmt.Errorf("store: save released state lock: %w", err)
		}

		return nil
	})
	if err != nil {
		return state.LockInvalid, err
	}

	return outcome, nil
}

// leaseFromRecord returns the stored lease, or nil when the state holds no
// identifiable lock. An expired lease is returned because state.Acquire and
// state.Release decide liveness against the caller's clock.
func leaseFromRecord(record *core.Record) *state.Lease {
	id := record.GetString("lock_id")
	expires := record.GetDateTime("lock_expires_at")

	if id == "" || expires.IsZero() {
		return nil
	}

	return &state.Lease{
		ID:         id,
		Payload:    record.GetString("lock_payload"),
		AcquiredAt: record.GetDateTime("lock_acquired_at").Time(),
		ExpiresAt:  expires.Time(),
	}
}

// effectiveLeaseDuration is the group's lease override when it parses, and the
// configured default otherwise.
func effectiveLeaseDuration(groupRecord *core.Record, fallback time.Duration) time.Duration {
	if raw := groupRecord.GetString("lock_lease_duration"); raw != "" {
		if parsed, err := time.ParseDuration(raw); err == nil {
			return parsed
		}
	}

	return fallback
}
