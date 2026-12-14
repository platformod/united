// SPDX-License-Identifier: MPL-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
)

// DeactivateUser disables a user and revokes every session by rotating the
// auth token key. The user may deactivate themselves; a superuser may
// deactivate anyone. Memberships and pending invitations are preserved.
//
// The change and its audit event share one transaction, and the final-owner
// guard runs in that same transaction so a concurrent owner change cannot
// leave an active group without an owner.
func (s *Store) DeactivateUser(ctx context.Context, actor Actor, userID string) error {
	if err := authorizeUserActor(actor, userID); err != nil {
		return err
	}

	if err := s.app.RunInTransaction(func(txApp core.App) error {
		user, err := loadUser(txApp, userID)
		if err != nil {
			return err
		}

		if user.GetBool("disabled") {
			return nil
		}

		if err := userFinalOwnerGuard(txApp, userID); err != nil {
			return err
		}

		user.Set("disabled", true)
		user.RefreshTokenKey()

		if err := txApp.Save(user); err != nil {
			return fmt.Errorf("store: deactivate user: %w", err)
		}

		return s.writeAudit(txApp, auditUserEvent("user_deactivated", actor, userID))
	}); err != nil {
		return err
	}

	if s.logger != nil {
		s.logger.DebugContext(ctx, "user deactivated", "user_id", userID, "actor_id", actor.ID)
	}

	return nil
}

// ActivateUser clears a user's disabled flag. Only a superuser may reactivate;
// the user's memberships are untouched.
func (s *Store) ActivateUser(ctx context.Context, actor Actor, userID string) error {
	if actor.Type != "superuser" {
		return fmt.Errorf("store: activate user: %w", ErrForbidden)
	}

	if err := s.app.RunInTransaction(func(txApp core.App) error {
		user, err := loadUser(txApp, userID)
		if err != nil {
			return err
		}

		if !user.GetBool("disabled") {
			return nil
		}

		user.Set("disabled", false)

		if err := txApp.Save(user); err != nil {
			return fmt.Errorf("store: activate user: %w", err)
		}

		return s.writeAudit(txApp, auditUserEvent("user_reactivated", actor, userID))
	}); err != nil {
		return err
	}

	if s.logger != nil {
		s.logger.DebugContext(ctx, "user reactivated", "user_id", userID, "actor_id", actor.ID)
	}

	return nil
}

// DeleteUser deletes a user, its memberships, and its pending invitations. The
// user may delete themselves; a superuser may delete anyone. The final-owner
// guard rejects deleting the last active owner of an active or
// pending-retirement group.
func (s *Store) DeleteUser(ctx context.Context, actor Actor, userID string) error {
	if err := authorizeUserActor(actor, userID); err != nil {
		return err
	}

	if err := s.app.RunInTransaction(func(txApp core.App) error {
		user, err := loadUser(txApp, userID)
		if err != nil {
			return err
		}

		if err := userFinalOwnerGuard(txApp, userID); err != nil {
			return err
		}

		if err := txApp.Delete(user); err != nil {
			return fmt.Errorf("store: delete user: %w", err)
		}

		return s.writeAudit(txApp, auditUserEvent("user_deleted", actor, userID))
	}); err != nil {
		return err
	}

	if s.logger != nil {
		s.logger.DebugContext(ctx, "user deleted", "user_id", userID, "actor_id", actor.ID)
	}

	return nil
}

// UpdateUserProfile changes the supplied profile fields. Only a self update or
// a superuser update is allowed. A password is applied through SetPassword and
// is never stored, logged, or audited in plaintext; a password change writes
// one user_password_changed event in the same transaction.
func (s *Store) UpdateUserProfile(
	ctx context.Context,
	actor Actor,
	userID string,
	name, email, password *string,
) error {
	if err := authorizeUserActor(actor, userID); err != nil {
		return err
	}

	if err := s.app.RunInTransaction(func(txApp core.App) error {
		user, err := loadUser(txApp, userID)
		if err != nil {
			return err
		}

		if name != nil {
			user.Set("name", *name)
		}

		if email != nil {
			user.SetEmail(*email)
		}

		if password != nil {
			user.SetPassword(*password)
		}

		if err := txApp.Save(user); err != nil {
			return fmt.Errorf("store: update user profile: %w", err)
		}

		if password == nil {
			return nil
		}

		return s.writeAudit(txApp, auditUserEvent("user_password_changed", actor, userID))
	}); err != nil {
		return err
	}

	if s.logger != nil {
		s.logger.DebugContext(ctx, "user profile updated", "user_id", userID, "actor_id", actor.ID)
	}

	return nil
}

// SetUserVerified marks a user verified or unverified. Only a superuser may
// call it, which is the operator recovery step when delivery cannot complete
// the normal verification flow. The change and its user_verified_changed audit
// event share one transaction; a same-value request is a no-op.
func (s *Store) SetUserVerified(ctx context.Context, actor Actor, userID string, verified bool) error {
	if actor.Type != "superuser" {
		return fmt.Errorf("store: set user verified: %w", ErrForbidden)
	}

	if err := s.app.RunInTransaction(func(txApp core.App) error {
		user, err := loadUser(txApp, userID)
		if err != nil {
			return err
		}

		if user.Verified() == verified {
			return nil
		}

		from := user.Verified()

		user.SetVerified(verified)

		if err := txApp.Save(user); err != nil {
			return fmt.Errorf("store: set user verified: %w", err)
		}

		return s.writeAudit(txApp, auditUserVerifiedChanged(actor, userID, from, verified))
	}); err != nil {
		return err
	}

	if s.logger != nil {
		s.logger.DebugContext(
			ctx,
			"user verification changed",
			"user_id", userID,
			"verified", verified,
			"actor_id", actor.ID,
		)
	}

	return nil
}

// RecoverOwner restores ownership of a suspended group. Only a superuser may
// call it, the group must be suspended, and the target user must exist. The
// membership is promoted when it exists or created when it does not. This path
// is deliberately not blocked by the final-owner guard: it exists to repair a
// group that lost its last owner.
func (s *Store) RecoverOwner(ctx context.Context, actor Actor, groupID, userID string) error {
	if actor.Type != "superuser" {
		return fmt.Errorf("store: recover owner: %w", ErrForbidden)
	}

	if err := s.app.RunInTransaction(func(txApp core.App) error {
		group, err := loadGroupRecord(txApp, groupID)
		if err != nil {
			return err
		}

		if group.GetString("status") != groupStatusSuspended {
			return fmt.Errorf("store: recover owner: %w", ErrConflict)
		}

		target, err := loadUser(txApp, userID)
		if err != nil {
			return err
		}

		if target.GetBool("disabled") {
			return fmt.Errorf("store: recover owner: %w", ErrUserDisabled)
		}

		if err := restoreOwnerMembership(txApp, groupID, userID); err != nil {
			return err
		}

		return s.writeAudit(txApp, auditOwnerRecovered(actor, groupID, userID))
	}); err != nil {
		return err
	}

	if s.logger != nil {
		s.logger.DebugContext(ctx, "owner recovered", "group_id", groupID, "user_id", userID)
	}

	return nil
}

// restoreOwnerMembership promotes the existing membership or creates one.
func restoreOwnerMembership(app core.App, groupID, userID string) error {
	record, err := app.FindFirstRecordByFilter(
		"group_memberships",
		"group = {:group} && user = {:user}",
		dbx.Params{"group": groupID, "user": userID},
	)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: find recovered membership: %w", err)
	}

	if record == nil {
		collection, err := app.FindCollectionByNameOrId("group_memberships")
		if err != nil {
			return fmt.Errorf("store: find group_memberships collection: %w", err)
		}

		record = core.NewRecord(collection)
		record.Set("group", groupID)
		record.Set("user", userID)
	}

	record.Set("role", membershipRoleOwner)

	if err := app.Save(record); err != nil {
		return fmt.Errorf("store: save recovered membership: %w", err)
	}

	return nil
}

// userFinalOwnerGuard rejects a user deactivation or deletion that would leave
// an active or pending-retirement group without a non-disabled owner. An owner
// membership of the user counts as active only while the user is not disabled.
// A suspended group is exempt because Task 3.9's recovery path repairs it.
func userFinalOwnerGuard(app core.App, userID string) error {
	memberships, err := app.FindRecordsByFilter(
		"group_memberships",
		"user = {:user} && role = 'owner'",
		"",
		0,
		0,
		dbx.Params{"user": userID},
	)
	if err != nil {
		return fmt.Errorf("store: list user owner memberships: %w", err)
	}

	for _, membership := range memberships {
		groupID := membership.GetString("group")

		applies, err := ownerGuardApplies(app, groupID)
		if err != nil {
			return err
		}

		if !applies {
			continue
		}

		others, err := app.FindRecordsByFilter(
			"group_memberships",
			"group = {:group} && role = 'owner' && user != {:user}",
			"",
			0,
			0,
			dbx.Params{"group": groupID, "user": userID},
		)
		if err != nil {
			return fmt.Errorf("store: list other group owners: %w", err)
		}

		hasActiveOwner := false

		for _, other := range others {
			active, err := userActive(app, other.GetString("user"))
			if err != nil {
				return err
			}

			if active {
				hasActiveOwner = true

				break
			}
		}

		if !hasActiveOwner {
			return ErrFinalOwner
		}
	}

	return nil
}

// authorizeUserActor allows a user to act on their own record and a superuser
// to act on any record.
func authorizeUserActor(actor Actor, userID string) error {
	if actor.Type == "superuser" {
		return nil
	}

	if actor.Type == "user" && actor.ID != "" && actor.ID == userID {
		return nil
	}

	return fmt.Errorf("store: user account operation: %w", ErrForbidden)
}

// loadUser loads one user and maps a missing row to ErrUserNotFound.
func loadUser(app core.App, userID string) (*core.Record, error) {
	if userID == "" {
		return nil, ErrUserNotFound
	}

	user, err := app.FindRecordById("users", userID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUserNotFound
		}

		return nil, fmt.Errorf("store: find user: %w", err)
	}

	return user, nil
}
