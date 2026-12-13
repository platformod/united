// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/platformod/united/internal/state"
)

// auditStateRestored records an owner restore of a tombstoned state.
const auditStateRestored = "state_restored"

// AdminTombstone tombstones a state through the owner control plane. The actor
// must be an owner of the group, and a superuser is trusted.
//
// Administration stays available while the group is pending retirement but not
// once the data plane is frozen. A live lease always blocks the change: the
// control plane cannot override Terraform's lock. An already tombstoned or
// purged state is a successful no-op.
func (s *Store) AdminTombstone(ctx context.Context, actor Actor, stateID string) error {
	if err := s.app.RunInTransaction(func(txApp core.App) error {
		return s.adminTombstone(txApp, actor, stateID)
	}); err != nil {
		return err
	}

	// Log only after the transaction commits so a rolled-back change is never
	// reported as successful.
	if s.logger != nil {
		s.logger.DebugContext(ctx, "state tombstoned through the control plane", "actor_id", actor.ID)
	}

	return nil
}

// adminTombstone performs the owner tombstone inside one transaction.
func (s *Store) adminTombstone(app core.App, actor Actor, stateID string) error {
	stateRecord, err := loadAdminState(app, stateID)
	if err != nil {
		return err
	}

	groupID := stateRecord.GetString("group")

	if err := ensureAdminOwner(app, groupID, actor); err != nil {
		return err
	}

	if err := requireStateAdminGroup(app, groupID, true); err != nil {
		return err
	}

	now := s.clock.Now()

	switch state.Status(stateRecord.GetString("status")) {
	case state.StatusTombstoned, state.StatusPurged:
		// A repeat request must not move tombstoned_at or write another event.
		return nil
	case state.StatusEmpty, state.StatusActive:
	default:
		return fmt.Errorf("%w: state has an unknown status", ErrStateIntegrity)
	}

	if leaseLive(stateRecord, now) {
		// The control plane cannot override a live Terraform lock.
		return ErrLockMismatch
	}

	return s.applyTombstone(app, groupID, stateRecord, stateRecord.GetString("name"), now, actor)
}

// RestoreState restores a tombstoned state through the owner control plane. It
// makes the retained former current version current again without creating a
// version or changing its bytes. An empty tombstone returns to empty.
//
// The stored current_version pointer is the only restoration target. A missing
// pointer version fails closed with ErrStateIntegrity and never selects an older
// version. The actor must be an owner, the group must be active, and a superuser
// is trusted.
func (s *Store) RestoreState(ctx context.Context, actor Actor, stateID string) error {
	if err := s.app.RunInTransaction(func(txApp core.App) error {
		return s.restoreState(txApp, actor, stateID)
	}); err != nil {
		return err
	}

	// Log only after the transaction commits so a rolled-back change is never
	// reported as successful.
	if s.logger != nil {
		s.logger.DebugContext(ctx, "state restored", "actor_id", actor.ID)
	}

	return nil
}

// restoreState performs the owner restore inside one transaction. The retained
// version is decrypted and verified before any metadata is written.
func (s *Store) restoreState(app core.App, actor Actor, stateID string) error {
	stateRecord, err := loadAdminState(app, stateID)
	if err != nil {
		return err
	}

	groupID := stateRecord.GetString("group")

	if err := ensureAdminOwner(app, groupID, actor); err != nil {
		return err
	}

	if err := requireStateAdminGroup(app, groupID, false); err != nil {
		return err
	}

	switch state.Status(stateRecord.GetString("status")) {
	case state.StatusPurged:
		return fmt.Errorf("store: restore state: %w", ErrStatePurged)
	case state.StatusTombstoned:
	default:
		return fmt.Errorf("store: restore state: %w", ErrStateNotTombstoned)
	}

	if stateRecord.GetString("current_version") == "" {
		return s.restoreEmptyTombstone(app, actor, stateRecord)
	}

	return s.restoreVersionedTombstone(app, actor, stateRecord)
}

// restoreEmptyTombstone restores a tombstone that never held a version back to
// empty. A missing pointer beside surviving history is corruption, not an empty
// state, so it fails closed instead.
func (s *Store) restoreEmptyTombstone(
	app core.App,
	actor Actor,
	stateRecord *core.Record,
) error {
	survives, err := stateVersionExists(app, stateRecord.Id)
	if err != nil {
		return err
	}

	if survives {
		return fmt.Errorf("%w: retained version pointer is missing", ErrStateIntegrity)
	}

	stateRecord.Set("status", string(state.StatusEmpty))
	stateRecord.Set("tombstoned_at", "")

	if err := app.Save(stateRecord); err != nil {
		return fmt.Errorf("store: save restored empty state: %w", err)
	}

	return s.writeRestoreAudit(app, actor, stateRecord)
}

// restoreVersionedTombstone makes the retained former current version current
// again. It never creates a version and never selects an older one.
func (s *Store) restoreVersionedTombstone(
	app core.App,
	actor Actor,
	stateRecord *core.Record,
) error {
	versionRecord, groupRecord, err := s.retainedVersion(app, stateRecord)
	if err != nil {
		return err
	}

	// Decrypt and verify before any write, so a tampered file changes nothing.
	if _, err := s.decryptVersion(app, groupRecord, versionRecord); err != nil {
		return err
	}

	versionRecord.Set("non_current_at", "")

	if err := app.Save(versionRecord); err != nil {
		return fmt.Errorf("store: save restored version: %w", err)
	}

	stateRecord.Set("status", string(state.StatusActive))
	stateRecord.Set("tombstoned_at", "")

	if err := app.Save(stateRecord); err != nil {
		return fmt.Errorf("store: save restored state: %w", err)
	}

	return s.writeRestoreAudit(app, actor, stateRecord)
}

// retainedVersion loads exactly the pointer version and its group. A missing or
// foreign version is integrity corruption, never a reason to pick another one.
func (s *Store) retainedVersion(
	app core.App,
	stateRecord *core.Record,
) (*core.Record, *core.Record, error) {
	pointer := stateRecord.GetString("current_version")

	versionRecord, err := app.FindRecordById("state_versions", pointer)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, fmt.Errorf("%w: retained version record is missing", ErrStateIntegrity)
		}

		return nil, nil, fmt.Errorf("store: find retained version: %w", err)
	}

	if versionRecord.GetString("logical_state") != stateRecord.Id {
		return nil, nil, fmt.Errorf("%w: retained version belongs to another state", ErrStateIntegrity)
	}

	groupRecord, err := app.FindRecordById("groups", stateRecord.GetString("group"))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, fmt.Errorf("%w: state group is missing", ErrStateIntegrity)
		}

		return nil, nil, fmt.Errorf("store: find state group: %w", err)
	}

	return versionRecord, groupRecord, nil
}

// writeRestoreAudit appends the single state_restored event for a restore.
func (s *Store) writeRestoreAudit(app core.App, actor Actor, stateRecord *core.Record) error {
	return s.writeAudit(app, auditEvent{
		Type:        auditStateRestored,
		Actor:       actor,
		SubjectType: "logical_state",
		SubjectID:   stateRecord.Id,
		GroupID:     stateRecord.GetString("group"),
		Details: map[string]any{
			"state_name": stateRecord.GetString("name"),
		},
	})
}

// loadAdminState loads one logical state by ID. The control plane addresses the
// record directly and never resolves a name.
func loadAdminState(app core.App, stateID string) (*core.Record, error) {
	if stateID == "" {
		return nil, ErrStateNotFound
	}

	record, err := app.FindRecordById("logical_states", stateID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrStateNotFound
		}

		return nil, fmt.Errorf("store: find state: %w", err)
	}

	return record, nil
}

// ensureAdminOwner authorizes a control-plane state change. A superuser is
// trusted and skips the membership lookup.
func ensureAdminOwner(app core.App, groupID string, actor Actor) error {
	if actor.Type == "superuser" {
		return nil
	}

	return ensureOwner(app, groupID, actor)
}

// requireStateAdminGroup rechecks the group lifecycle gate inside the
// transaction. Administration stays available while pending retirement is
// allowed; a suspended or else unavailable group is indistinguishable from a
// forbidden one.
func requireStateAdminGroup(app core.App, groupID string, allowPendingRetirement bool) error {
	record, err := app.FindRecordById("groups", groupID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrForbidden
		}

		return fmt.Errorf("store: find group: %w", err)
	}

	switch record.GetString("status") {
	case groupStatusActive:
		return nil
	case groupStatusPendingRetirement:
		if allowPendingRetirement {
			return nil
		}
	}

	return ErrForbidden
}

// leaseLive reports whether a state holds a lease that has not expired.
func leaseLive(stateRecord *core.Record, now time.Time) bool {
	expires := stateRecord.GetDateTime("lock_expires_at")

	return !expires.IsZero() && now.Before(expires.Time())
}

// stateVersionExists reports whether any version row still belongs to the state.
// The filter binds the state ID; it never selects a specific version.
func stateVersionExists(app core.App, stateID string) (bool, error) {
	records, err := app.FindRecordsByFilter(
		"state_versions",
		"logical_state = {:state}",
		"",
		1,
		0,
		dbx.Params{"state": stateID},
	)
	if err != nil {
		return false, fmt.Errorf("store: find state versions: %w", err)
	}

	return len(records) > 0, nil
}
