// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/pocketbase/pocketbase/core"
)

const (
	// groupStatusSuspended freezes the Terraform data plane while leaving
	// administration available.
	groupStatusSuspended = "suspended"
	// retentionDaysMinimum and retentionDaysMaximum match the schema bounds.
	retentionDaysMinimum = 1
	retentionDaysMaximum = 365
	// leaseOverrideMinimum and leaseOverrideMaximum match the Go duration range
	// accepted for a group's lock lease override.
	leaseOverrideMinimum = 5 * time.Minute
	leaseOverrideMaximum = 24 * time.Hour
)

var (
	// ErrGroupNotFound means the group ID does not exist. The API maps it to 404.
	ErrGroupNotFound = errors.New("group not found")

	// ErrConflict means the requested change is not valid from the group's
	// current state. The API maps it to 409.
	ErrConflict = errors.New("group state conflict")

	// ErrRetirementEligible means the recovery period has elapsed, so only a
	// superuser may cancel. The API maps it to 409.
	ErrRetirementEligible = errors.New("retirement recovery period has elapsed")

	// ErrConfirmationRequired means a destructive request arrived without its
	// explicit confirmation. The API maps it to 400.
	ErrConfirmationRequired = errors.New("destructive action confirmation required")

	// ErrInvalidRetention means retention_days is outside 1-365. The API maps it
	// to 400.
	ErrInvalidRetention = errors.New("invalid retention days")

	// ErrInvalidLeaseOverride means the lease override is neither empty nor a Go
	// duration between 5m and 24h. The API maps it to 400.
	ErrInvalidLeaseOverride = errors.New("invalid lock lease override")

	// ErrInvalidStatusTransition means the submitted status change has no
	// lifecycle meaning. The API maps it to 400.
	ErrInvalidStatusTransition = errors.New("invalid group status transition")
)

// SuspendGroup freezes the group's Terraform data plane. Only a superuser may
// suspend. The transition, its recheck, and its audit event share one
// transaction.
func (s *Store) SuspendGroup(ctx context.Context, actor Actor, groupID string) error {
	if err := s.transitionGroup(
		ctx,
		actor,
		groupID,
		groupStatusActive,
		groupStatusSuspended,
		"group_suspended",
	); err != nil {
		return err
	}

	if s.logger != nil {
		s.logger.DebugContext(ctx, "group suspended", "group_id", groupID, "actor_id", actor.ID)
	}

	return nil
}

// ReactivateGroup restores a suspended group's Terraform data plane. Only a
// superuser may reactivate.
func (s *Store) ReactivateGroup(ctx context.Context, actor Actor, groupID string) error {
	if err := s.transitionGroup(
		ctx,
		actor,
		groupID,
		groupStatusSuspended,
		groupStatusActive,
		"group_reactivated",
	); err != nil {
		return err
	}

	if s.logger != nil {
		s.logger.DebugContext(ctx, "group reactivated", "group_id", groupID, "actor_id", actor.ID)
	}

	return nil
}

// transitionGroup applies one superuser-only status change. It rechecks the
// current status in the transaction so a concurrent change is not overwritten.
func (s *Store) transitionGroup(
	ctx context.Context,
	actor Actor,
	groupID, from, to, eventType string,
) error {
	return s.app.RunInTransaction(func(txApp core.App) error {
		group, err := loadGroupRecord(txApp, groupID)
		if err != nil {
			return err
		}

		if actor.Type != "superuser" {
			return ErrForbidden
		}

		current := group.GetString("status")
		if current != from {
			return fmt.Errorf("store: %s: %w", eventType, ErrConflict)
		}

		group.Set("status", to)
		group.Set("confirm_destructive", false)

		if err := txApp.Save(group); err != nil {
			return fmt.Errorf("store: save group status: %w", err)
		}

		return s.writeAudit(txApp, auditGroupStatusChanged(eventType, actor, groupID, current, to))
	})
}

// RequestRetirement starts the retirement recovery period. An owner may request
// it for an active group; only a superuser may request it for a suspended
// group. The request records the status to restore, the request time, and the
// retention policy in force, then clears confirm_destructive.
//
// A repeated request while already pending is a conflict: it never resets the
// request time and never writes another audit event.
func (s *Store) RequestRetirement(
	ctx context.Context,
	actor Actor,
	groupID string,
	confirm bool,
) error {
	var from string

	err := s.app.RunInTransaction(func(txApp core.App) error {
		group, err := loadGroupRecord(txApp, groupID)
		if err != nil {
			return err
		}

		from = group.GetString("status")

		if err := authorizeRetirementRequest(txApp, actor, groupID, from); err != nil {
			return err
		}

		if !confirm {
			return fmt.Errorf("store: request retirement: %w", ErrConfirmationRequired)
		}

		retention := group.GetInt("retention_days")
		if retention < retentionDaysMinimum {
			retention = defaultRetentionDays
		}

		group.Set("retirement_from_status", from)
		group.Set("status", groupStatusPendingRetirement)
		group.Set("retirement_requested_at", s.clock.Now())
		group.Set("confirm_destructive", false)

		if err := txApp.Save(group); err != nil {
			return fmt.Errorf("store: save retirement request: %w", err)
		}

		return s.writeAudit(txApp, auditGroupRetirementRequested(actor, groupID, from, retention))
	})
	if err != nil {
		return err
	}

	if s.logger != nil {
		s.logger.DebugContext(ctx, "group retirement requested", "group_id", groupID, "actor_id", actor.ID)
	}

	return nil
}

// authorizeRetirementRequest applies the status-specific actor rule. An owner
// may request retirement for an active group, only a superuser may request it
// for a suspended group, and any repeat while pending is a conflict.
func authorizeRetirementRequest(app core.App, actor Actor, groupID, status string) error {
	switch status {
	case groupStatusActive:
		return ensureOwner(app, groupID, actor)
	case groupStatusSuspended:
		if actor.Type != "superuser" {
			return ErrForbidden
		}

		return nil
	case groupStatusPendingRetirement:
		if err := ensureOwner(app, groupID, actor); err != nil {
			return err
		}

		return fmt.Errorf("store: request retirement: %w", ErrConflict)
	default:
		return fmt.Errorf("store: request retirement: %w", ErrConflict)
	}
}

// CancelRetirement restores the status recorded when retirement was requested.
// An owner may cancel only while the recovery period is still open; once it is
// eligible, only a superuser may cancel. Cancellation clears the request so a
// later request starts a new period.
func (s *Store) CancelRetirement(ctx context.Context, actor Actor, groupID string) error {
	err := s.app.RunInTransaction(func(txApp core.App) error {
		group, err := loadGroupRecord(txApp, groupID)
		if err != nil {
			return err
		}

		if group.GetString("status") != groupStatusPendingRetirement {
			return fmt.Errorf("store: cancel retirement: %w", ErrConflict)
		}

		requestedAt := group.GetDateTime("retirement_requested_at").Time()
		retention := group.GetInt("retention_days")

		if actor.Type != "superuser" {
			if err := ensureOwner(txApp, groupID, actor); err != nil {
				return err
			}

			if retirementEligible(&requestedAt, retention, s.clock.Now()) {
				return ErrRetirementEligible
			}
		}

		fromStatus := retirementRestoreStatus(group)

		group.Set("status", fromStatus)
		group.Set("retirement_requested_at", nil)
		group.Set("retirement_from_status", "")
		group.Set("confirm_destructive", false)

		if err := txApp.Save(group); err != nil {
			return fmt.Errorf("store: save retirement cancellation: %w", err)
		}

		return s.writeAudit(
			txApp,
			auditGroupRetirementCancelled(actor, groupID, fromStatus),
		)
	})
	if err != nil {
		return err
	}

	if s.logger != nil {
		s.logger.DebugContext(ctx, "group retirement cancelled", "group_id", groupID, "actor_id", actor.ID)
	}

	return nil
}

// retirementRestoreStatus returns the status recorded at request time. A
// missing or unexpected value falls back to active so the group never stays
// frozen by a malformed row.
func retirementRestoreStatus(group *core.Record) string {
	status := group.GetString("retirement_from_status")
	if status == groupStatusActive || status == groupStatusSuspended {
		return status
	}

	return groupStatusActive
}

// retirementEligible reports whether now has reached the retirement cutoff:
// the latest request time plus the current retention policy in whole days. The
// instant strictly before the cutoff is ineligible.
func retirementEligible(requestedAt *time.Time, retentionDays int, now time.Time) bool {
	if requestedAt == nil || requestedAt.IsZero() {
		return false
	}

	if retentionDays < retentionDaysMinimum {
		retentionDays = defaultRetentionDays
	}

	return !now.Before(requestedAt.AddDate(0, 0, retentionDays))
}

// SetRetentionDays changes the group's retirement recovery period. An owner may
// change it while the group is active or pending retirement; a suspended group
// is superuser-only (#416). A superuser is trusted at any status. The change and
// its audit event share one transaction, and a same-value request is a no-op.
func (s *Store) SetRetentionDays(ctx context.Context, actor Actor, groupID string, days int) error {
	if days < retentionDaysMinimum || days > retentionDaysMaximum {
		return fmt.Errorf("store: set retention: %w", ErrInvalidRetention)
	}

	err := s.app.RunInTransaction(func(txApp core.App) error {
		group, err := loadGroupRecord(txApp, groupID)
		if err != nil {
			return err
		}

		if err := authorizeAdministration(txApp, actor, groupID, group.GetString("status")); err != nil {
			return err
		}

		from := group.GetInt("retention_days")
		if from == days {
			return nil
		}

		group.Set("retention_days", days)

		if err := txApp.Save(group); err != nil {
			return fmt.Errorf("store: save retention days: %w", err)
		}

		return s.writeAudit(txApp, auditGroupRetentionChanged(actor, groupID, from, days))
	})
	if err != nil {
		return err
	}

	if s.logger != nil {
		s.logger.DebugContext(ctx, "group retention changed", "group_id", groupID, "actor_id", actor.ID)
	}

	return nil
}

// SetLeaseOverride changes the group's lock lease override. An empty value
// clears the override so the configured default applies; otherwise the value
// must be a Go duration between 5m and 24h. An owner may change it while the
// group is active or pending retirement; a suspended group is superuser-only
// (#416). Existing leases keep their expiry.
func (s *Store) SetLeaseOverride(ctx context.Context, actor Actor, groupID, duration string) error {
	if err := validateLeaseOverride(duration); err != nil {
		return err
	}

	err := s.app.RunInTransaction(func(txApp core.App) error {
		group, err := loadGroupRecord(txApp, groupID)
		if err != nil {
			return err
		}

		if err := authorizeAdministration(txApp, actor, groupID, group.GetString("status")); err != nil {
			return err
		}

		from := group.GetString("lock_lease_duration")
		if from == duration {
			return nil
		}

		group.Set("lock_lease_duration", duration)

		if err := txApp.Save(group); err != nil {
			return fmt.Errorf("store: save lease override: %w", err)
		}

		return s.writeAudit(txApp, auditGroupLeaseOverrideChanged(actor, groupID, from, duration))
	})
	if err != nil {
		return err
	}

	if s.logger != nil {
		s.logger.DebugContext(ctx, "group lease override changed", "group_id", groupID, "actor_id", actor.ID)
	}

	return nil
}

// authorizeAdministration applies the retention and lease actor rule. A
// superuser is trusted at any group status. Otherwise the actor must be an owner
// and the group must be active or pending retirement; a suspended group accepts
// only a superuser (#416).
func authorizeAdministration(app core.App, actor Actor, groupID, status string) error {
	if actor.Type == "superuser" {
		return nil
	}

	if status == groupStatusSuspended {
		return ErrForbidden
	}

	return ensureOwner(app, groupID, actor)
}

// validateLeaseOverride accepts empty or a duration in the 5m-24h range.
func validateLeaseOverride(duration string) error {
	if duration == "" {
		return nil
	}

	parsed, err := time.ParseDuration(duration)
	if err != nil || parsed < leaseOverrideMinimum || parsed > leaseOverrideMaximum {
		return fmt.Errorf("store: set lease override: %w", ErrInvalidLeaseOverride)
	}

	return nil
}

// loadGroupRecord loads one group and maps a missing row to ErrGroupNotFound.
func loadGroupRecord(app core.App, groupID string) (*core.Record, error) {
	if groupID == "" {
		return nil, ErrGroupNotFound
	}

	record, err := app.FindRecordById("groups", groupID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrGroupNotFound
		}

		return nil, fmt.Errorf("store: find group: %w", err)
	}

	return record, nil
}
