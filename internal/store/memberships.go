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
)

const (
	// membershipRoleOwner is the owner role value in group_memberships.role.
	membershipRoleOwner = "owner"
	// membershipRoleMember is the default member role value.
	membershipRoleMember = "member"
	// invitationStatusPending is the only group_invitations.status value.
	invitationStatusPending = "pending"
	// groupStatusPendingRetirement is a group that still runs the final-owner
	// guard while the Terraform data plane is frozen.
	groupStatusPendingRetirement = "pending_retirement"
	// defaultInvitationTTLDays guards against a settings row without a positive
	// TTL. The migration seeds 7 and the schema requires at least 1.
	defaultInvitationTTLDays = 7
)

var (
	// ErrFinalOwner means the change would leave an active or pending-retirement
	// group without a non-disabled owner. The API maps it to 409.
	ErrFinalOwner = errors.New("group would lose its final active owner")

	// ErrInvitationNotFound means the invitation does not exist, was already
	// accepted, or belongs to another user.
	ErrInvitationNotFound = errors.New("invitation not found")

	// ErrInvitationExpired means the invitation passed its expiry.
	ErrInvitationExpired = errors.New("invitation expired")

	// ErrMembershipNotFound means the user has no membership in the group.
	ErrMembershipNotFound = errors.New("membership not found")

	// ErrInvalidRole means a role other than owner or member was requested.
	ErrInvalidRole = errors.New("invalid membership role")

	// ErrUserNotFound means an invitation target user does not exist.
	ErrUserNotFound = errors.New("user not found")

	// ErrUserDisabled means an invitation target user is disabled.
	ErrUserDisabled = errors.New("user is disabled")

	// ErrAlreadyMember means an invitation target already belongs to the group.
	ErrAlreadyMember = errors.New("user is already a member")
)

// Invitation is one pending group invitation.
type Invitation struct {
	ID        string
	GroupID   string
	UserID    string
	Email     string
	InvitedBy string
	Status    string
	ExpiresAt time.Time
}

// Membership is one user's role in a group.
type Membership struct {
	ID      string
	GroupID string
	UserID  string
	Role    string
}

// Invite creates or replaces the pending invitation for userID in groupID.
//
// The actor must be an owner of the group (a superuser is trusted). The target
// user must exist, must not be disabled, and must not already be a member. The
// email, status, inviter, and expiry are always taken from the domain records
// and the configured TTL, so a client cannot forge them. A second invitation
// for the same group and user replaces the pending row because
// group_invitations has a unique index on (group, user).
func (s *Store) Invite(ctx context.Context, actor Actor, groupID, userID string) (Invitation, error) {
	var invitation Invitation

	err := s.app.RunInTransaction(func(txApp core.App) error {
		if err := ensureOwner(txApp, groupID, actor); err != nil {
			return err
		}

		user, err := findInvitableUser(txApp, userID)
		if err != nil {
			return err
		}

		if err := ensureNotMember(txApp, groupID, userID); err != nil {
			return err
		}

		ttlDays, err := invitationTTLDays(txApp)
		if err != nil {
			return err
		}

		record, err := upsertInvitation(
			txApp,
			groupID,
			user,
			actor.ID,
			s.clock.Now().AddDate(0, 0, ttlDays),
		)
		if err != nil {
			return err
		}

		invitation = invitationFromRecord(record)

		return s.writeAudit(txApp, auditEvent{
			Type:        "invitation_created",
			Actor:       actor,
			SubjectType: "user",
			SubjectID:   userID,
			GroupID:     groupID,
			// The target user ID only. The email is never part of the audit
			// trail.
			Details: map[string]any{"user_id": userID},
		})
	})
	if err != nil {
		return Invitation{}, err
	}

	if s.logger != nil {
		s.logger.DebugContext(ctx, "member invited", "group_id", groupID, "user_id", userID)
	}

	return invitation, nil
}

// AcceptInvitation creates the member membership for the invitation's target
// user, deletes the invitation, and audits the acceptance in one transaction.
//
// Only the invitation's target user may accept it. A missing invitation, a
// foreign invitation, and a second acceptance are all ErrInvitationNotFound so
// callers cannot probe for other users' invitations.
func (s *Store) AcceptInvitation(
	ctx context.Context,
	actor Actor,
	invitationID string,
) (Membership, error) {
	var membership Membership

	err := s.app.RunInTransaction(func(txApp core.App) error {
		invitation, err := loadInvitation(txApp, invitationID)
		if err != nil {
			return err
		}

		target := invitation.GetString("user")
		if actor.Type != "user" || actor.ID == "" || target != actor.ID {
			return ErrInvitationNotFound
		}

		if !s.clock.Now().Before(invitation.GetDateTime("expires_at").Time()) {
			return ErrInvitationExpired
		}

		groupID := invitation.GetString("group")

		record, err := ensureMemberMembership(txApp, groupID, target)
		if err != nil {
			return err
		}

		if err := txApp.Delete(invitation); err != nil {
			return fmt.Errorf("store: delete accepted invitation: %w", err)
		}

		membership = membershipFromRecord(record)

		return s.writeAudit(txApp, auditEvent{
			Type:        "invitation_accepted",
			Actor:       actor,
			SubjectType: "user",
			SubjectID:   target,
			GroupID:     groupID,
		})
	})
	if err != nil {
		return Membership{}, err
	}

	if s.logger != nil {
		s.logger.DebugContext(ctx, "invitation accepted", "membership_id", membership.ID)
	}

	return membership, nil
}

// RevokeInvitation deletes a pending invitation. The actor may be an owner of
// the group or the invited user, who is declining the invitation; a superuser
// is trusted. The audit event records the invited user as the subject and never
// the email.
func (s *Store) RevokeInvitation(ctx context.Context, actor Actor, invitationID string) error {
	var groupID, target string

	err := s.app.RunInTransaction(func(txApp core.App) error {
		invitation, err := loadInvitation(txApp, invitationID)
		if err != nil {
			return err
		}

		groupID = invitation.GetString("group")
		target = invitation.GetString("user")

		// The invited user may always decline. Everyone else must be an owner.
		if actor.Type != "user" || actor.ID == "" || actor.ID != target {
			if err := ensureOwner(txApp, groupID, actor); err != nil {
				return err
			}
		}

		if err := txApp.Delete(invitation); err != nil {
			return fmt.Errorf("store: delete invitation: %w", err)
		}

		return s.writeAudit(txApp, auditEvent{
			Type:        "invitation_revoked",
			Actor:       actor,
			SubjectType: "user",
			SubjectID:   target,
			GroupID:     groupID,
		})
	})
	if err != nil {
		return err
	}

	// Log only after the transaction commits so a rolled-back change is never
	// reported as successful.
	if s.logger != nil {
		s.logger.DebugContext(ctx, "invitation revoked", "group_id", groupID, "user_id", target)
	}

	return nil
}

// SetMemberRole changes one membership's role. The actor must be a group owner.
// Demoting an owner runs the final-owner guard in the same transaction.
func (s *Store) SetMemberRole(ctx context.Context, actor Actor, membershipID, role string) error {
	if err := validateRole(role); err != nil {
		return err
	}

	if err := s.app.RunInTransaction(func(txApp core.App) error {
		return s.setMemberRole(txApp, actor, membershipID, role)
	}); err != nil {
		return err
	}

	// Log only after the transaction commits so a rolled-back change is never
	// reported as successful.
	if s.logger != nil {
		s.logger.DebugContext(ctx, "membership role changed", "membership_id", membershipID)
	}

	return nil
}

// setMemberRole applies one role change inside the transaction opened by
// SetMemberRole.
func (s *Store) setMemberRole(
	txApp core.App,
	actor Actor,
	membershipID, role string,
) error {
	record, err := loadMembership(txApp, membershipID)
	if err != nil {
		return err
	}

	groupID := record.GetString("group")

	if err := ensureOwner(txApp, groupID, actor); err != nil {
		return err
	}

	from := record.GetString("role")
	if from == role {
		return nil
	}

	if from == membershipRoleOwner && role == membershipRoleMember {
		if err := finalOwnerGuard(txApp, groupID, record.Id); err != nil {
			return err
		}
	}

	record.Set("role", role)

	if err := txApp.Save(record); err != nil {
		return fmt.Errorf("store: save membership role: %w", err)
	}

	return s.writeAudit(txApp, auditEvent{
		Type:        "membership_role_changed",
		Actor:       actor,
		SubjectType: "membership",
		SubjectID:   record.Id,
		GroupID:     groupID,
		Details:     map[string]any{"from": from, "to": role},
	})
}

// validateRole rejects a role the schema does not allow.
func validateRole(role string) error {
	if role != membershipRoleOwner && role != membershipRoleMember {
		return fmt.Errorf("store: set member role: %w", ErrInvalidRole)
	}

	return nil
}

// RemoveMember deletes another user's membership. The actor must be a group
// owner; a user removing themselves calls LeaveGroup so the audit trail keeps
// the two actions distinct. Removing an owner runs the final-owner guard.
func (s *Store) RemoveMember(ctx context.Context, actor Actor, membershipID string) error {
	var groupID string

	err := s.app.RunInTransaction(func(txApp core.App) error {
		record, err := loadMembership(txApp, membershipID)
		if err != nil {
			return err
		}

		groupID = record.GetString("group")

		if err := ensureOwner(txApp, groupID, actor); err != nil {
			return err
		}

		target := record.GetString("user")
		if actor.Type == "user" && target == actor.ID {
			return fmt.Errorf("store: remove member: %w", ErrForbidden)
		}

		if record.GetString("role") == membershipRoleOwner {
			if err := finalOwnerGuard(txApp, groupID, record.Id); err != nil {
				return err
			}
		}

		if err := txApp.Delete(record); err != nil {
			return fmt.Errorf("store: delete membership: %w", err)
		}

		return s.writeAudit(txApp, auditEvent{
			Type:        "membership_removed",
			Actor:       actor,
			SubjectType: "membership",
			SubjectID:   record.Id,
			GroupID:     groupID,
			Details:     map[string]any{"user_id": target},
		})
	})
	if err != nil {
		return err
	}

	// Log only after the transaction commits so a rolled-back change is never
	// reported as successful.
	if s.logger != nil {
		s.logger.DebugContext(ctx, "member removed", "membership_id", membershipID, "group_id", groupID)
	}

	return nil
}

// LeaveGroup deletes the actor's own membership. Leaving as the final owner of
// an active or pending-retirement group is rejected by the final-owner guard.
func (s *Store) LeaveGroup(ctx context.Context, actor Actor, groupID string) error {
	if actor.Type != "user" || actor.ID == "" {
		return fmt.Errorf("store: leave group: %w", ErrForbidden)
	}

	err := s.app.RunInTransaction(func(txApp core.App) error {
		record, err := txApp.FindFirstRecordByFilter(
			"group_memberships",
			"group = {:group} && user = {:user}",
			dbx.Params{"group": groupID, "user": actor.ID},
		)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrMembershipNotFound
			}

			return fmt.Errorf("store: find membership: %w", err)
		}

		if record.GetString("role") == membershipRoleOwner {
			if err := finalOwnerGuard(txApp, groupID, record.Id); err != nil {
				return err
			}
		}

		if err := txApp.Delete(record); err != nil {
			return fmt.Errorf("store: delete membership: %w", err)
		}

		return s.writeAudit(txApp, auditEvent{
			Type:        "membership_removed",
			Actor:       actor,
			SubjectType: "membership",
			SubjectID:   record.Id,
			GroupID:     groupID,
			// The self marker keeps the leave path distinguishable now that
			// both paths share one event type.
			Details: map[string]any{"self": true},
		})
	})
	if err != nil {
		return err
	}

	// Log only after the transaction commits so a rolled-back change is never
	// reported as successful.
	if s.logger != nil {
		s.logger.DebugContext(ctx, "membership left", "group_id", groupID)
	}

	return nil
}

// ensureOwner rejects an actor who is not an owner of groupID. The group must
// exist; membership administration stays available while a group is suspended
// (R3), so the group status does not gate these operations. Superusers are
// trusted and bypass the membership lookup.
func ensureOwner(app core.App, groupID string, actor Actor) error {
	if groupID == "" {
		return ErrForbidden
	}

	if _, err := app.FindRecordById("groups", groupID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrForbidden
		}

		return fmt.Errorf("store: find group: %w", err)
	}

	if actor.Type == "superuser" {
		return nil
	}

	if actor.Type != "user" || actor.ID == "" {
		return ErrForbidden
	}

	_, err := app.FindFirstRecordByFilter(
		"group_memberships",
		"group = {:group} && user = {:user} && role = 'owner'",
		dbx.Params{"group": groupID, "user": actor.ID},
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrForbidden
		}

		return fmt.Errorf("store: find owner membership: %w", err)
	}

	return nil
}

// findInvitableUser loads an invitation target and rejects a missing or
// disabled user.
func findInvitableUser(app core.App, userID string) (*core.Record, error) {
	if userID == "" {
		return nil, ErrUserNotFound
	}

	user, err := app.FindRecordById("users", userID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUserNotFound
		}

		return nil, fmt.Errorf("store: find invited user: %w", err)
	}

	if user.GetBool("disabled") {
		return nil, ErrUserDisabled
	}

	return user, nil
}

// ensureNotMember rejects an invitation target who already belongs to the
// group. Accepting such an invitation would change nothing while writing an
// invitation_accepted event.
func ensureNotMember(app core.App, groupID, userID string) error {
	_, err := app.FindFirstRecordByFilter(
		"group_memberships",
		"group = {:group} && user = {:user}",
		dbx.Params{"group": groupID, "user": userID},
	)
	if err == nil {
		return ErrAlreadyMember
	}

	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}

	return fmt.Errorf("store: find existing membership: %w", err)
}

// invitationTTLDays returns the configured invitation TTL in days.
func invitationTTLDays(app core.App) (int, error) {
	settings, err := app.FindFirstRecordByFilter("system_settings", "")
	if err != nil {
		return 0, fmt.Errorf("store: load system settings: %w", err)
	}

	days := settings.GetInt("invitation_ttl_days")
	if days <= 0 {
		return defaultInvitationTTLDays, nil
	}

	return days, nil
}

// upsertInvitation updates the pending invitation for the group and user, or
// creates one when none exists. The unique (group, user) index keeps the row
// single.
func upsertInvitation(
	app core.App,
	groupID string,
	user *core.Record,
	invitedBy string,
	expiresAt time.Time,
) (*core.Record, error) {
	record, err := app.FindFirstRecordByFilter(
		"group_invitations",
		"group = {:group} && user = {:user}",
		dbx.Params{"group": groupID, "user": user.Id},
	)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("store: find pending invitation: %w", err)
	}

	if record == nil {
		collection, err := app.FindCollectionByNameOrId("group_invitations")
		if err != nil {
			return nil, fmt.Errorf("store: find group_invitations collection: %w", err)
		}

		record = core.NewRecord(collection)
		record.Set("group", groupID)
		record.Set("user", user.Id)
	}

	record.Set("email", user.GetString("email"))
	record.Set("invited_by", invitedBy)
	record.Set("status", invitationStatusPending)
	record.Set("expires_at", expiresAt)

	if err := app.Save(record); err != nil {
		return nil, fmt.Errorf("store: save invitation: %w", err)
	}

	return record, nil
}

// ensureMemberMembership returns the user's membership in the group, creating a
// plain member membership when none exists.
func ensureMemberMembership(app core.App, groupID, userID string) (*core.Record, error) {
	record, err := app.FindFirstRecordByFilter(
		"group_memberships",
		"group = {:group} && user = {:user}",
		dbx.Params{"group": groupID, "user": userID},
	)
	if err == nil {
		return record, nil
	}

	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("store: find membership: %w", err)
	}

	collection, err := app.FindCollectionByNameOrId("group_memberships")
	if err != nil {
		return nil, fmt.Errorf("store: find group_memberships collection: %w", err)
	}

	record = core.NewRecord(collection)
	record.Set("group", groupID)
	record.Set("user", userID)
	record.Set("role", membershipRoleMember)

	if err := app.Save(record); err != nil {
		return nil, fmt.Errorf("store: save membership: %w", err)
	}

	return record, nil
}

// finalOwnerGuard rejects a change that would leave groupID without a
// non-disabled owner while the group is active or pending retirement.
//
// R3: group_memberships has no status column, so an active owner is an owner
// membership whose user is not disabled. A suspended group may lose its last
// owner because Task 3.9 recovers it. excludeMembershipID is the membership the
// pending change removes or demotes; every other owner is checked. The filter
// binds the group ID and every owner user is loaded with its disabled flag.
func finalOwnerGuard(app core.App, groupID, excludeMembershipID string) error {
	applies, err := ownerGuardApplies(app, groupID)
	if err != nil {
		return err
	}

	if !applies {
		return nil
	}

	owners, err := app.FindRecordsByFilter(
		"group_memberships",
		"group = {:group} && role = 'owner'",
		"",
		0,
		0,
		dbx.Params{"group": groupID},
	)
	if err != nil {
		return fmt.Errorf("store: list group owners: %w", err)
	}

	for _, owner := range owners {
		if owner.Id == excludeMembershipID {
			continue
		}

		active, err := userActive(app, owner.GetString("user"))
		if err != nil {
			return err
		}

		if active {
			return nil
		}
	}

	return ErrFinalOwner
}

// ownerGuardApplies reports whether groupID still enforces the final-owner
// guard. A suspended group may lose its last owner because Task 3.9 recovers it.
func ownerGuardApplies(app core.App, groupID string) (bool, error) {
	group, err := app.FindRecordById("groups", groupID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrForbidden
		}

		return false, fmt.Errorf("store: find group for owner guard: %w", err)
	}

	switch group.GetString("status") {
	case groupStatusActive, groupStatusPendingRetirement:
		return true, nil
	default:
		return false, nil
	}
}

// userActive reports whether the owner's user still counts. A missing user does
// not count.
func userActive(app core.App, userID string) (bool, error) {
	user, err := app.FindRecordById("users", userID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}

		return false, fmt.Errorf("store: find group owner: %w", err)
	}

	return !user.GetBool("disabled"), nil
}

// loadInvitation loads one invitation, mapping a missing row to
// ErrInvitationNotFound.
func loadInvitation(app core.App, invitationID string) (*core.Record, error) {
	if invitationID == "" {
		return nil, ErrInvitationNotFound
	}

	record, err := app.FindRecordById("group_invitations", invitationID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrInvitationNotFound
		}

		return nil, fmt.Errorf("store: find invitation: %w", err)
	}

	return record, nil
}

// loadMembership loads one membership, mapping a missing row to
// ErrMembershipNotFound.
func loadMembership(app core.App, membershipID string) (*core.Record, error) {
	if membershipID == "" {
		return nil, ErrMembershipNotFound
	}

	record, err := app.FindRecordById("group_memberships", membershipID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrMembershipNotFound
		}

		return nil, fmt.Errorf("store: find membership: %w", err)
	}

	return record, nil
}

// invitationFromRecord maps an invitation record to its domain value.
func invitationFromRecord(record *core.Record) Invitation {
	return Invitation{
		ID:        record.Id,
		GroupID:   record.GetString("group"),
		UserID:    record.GetString("user"),
		Email:     record.GetString("email"),
		InvitedBy: record.GetString("invited_by"),
		Status:    record.GetString("status"),
		ExpiresAt: record.GetDateTime("expires_at").Time(),
	}
}

// membershipFromRecord maps a membership record to its domain value.
func membershipFromRecord(record *core.Record) Membership {
	return Membership{
		ID:      record.Id,
		GroupID: record.GetString("group"),
		UserID:  record.GetString("user"),
		Role:    record.GetString("role"),
	}
}
