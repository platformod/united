// SPDX-License-Identifier: MPL-2.0

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/platformod/united/internal/store"
)

const (
	invitationTTLDays = 7
	inviteeEmail      = "invitee@example.test"
	secondOwnerEmail  = "second-owner@example.test"
	outsiderEmail     = "outsider@example.test"
)

// clockNow returns the instant newFixture pins the store clock to.
func clockNow(*fixture) time.Time {
	return time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)
}

// ownerActor returns the fixture owner's audit actor.
func ownerActor(f *fixture) store.Actor {
	return store.Actor{Type: "user", ID: f.ownerID, RequestID: fixtureRequestID}
}

// userActor returns a user's audit actor.
func userActor(userID string) store.Actor {
	return store.Actor{Type: "user", ID: userID, RequestID: fixtureRequestID}
}

// invite seeds one invitation through the real store.
func invite(t *testing.T, f *fixture, groupID, userID string) store.Invitation {
	t.Helper()

	invitation, err := f.store.Invite(context.Background(), ownerActor(f), groupID, userID)
	if err != nil {
		t.Fatalf("Invite() error = %v", err)
	}

	return invitation
}

// accept accepts one invitation through the real store.
func accept(t *testing.T, f *fixture, invitationID, userID string) store.Membership {
	t.Helper()

	membership, err := f.store.AcceptInvitation(
		context.Background(),
		userActor(userID),
		invitationID,
	)
	if err != nil {
		t.Fatalf("AcceptInvitation() error = %v", err)
	}

	return membership
}

// addMember invites and accepts one user into the fixture group.
func addMember(t *testing.T, f *fixture, userID string) store.Membership {
	t.Helper()

	return accept(t, f, invite(t, f, f.group.ID, userID).ID, userID)
}

// addOwner seeds one owner membership directly.
func addOwner(t *testing.T, f *fixture, userID string) *core.Record {
	t.Helper()

	collection, err := f.app.FindCollectionByNameOrId("group_memberships")
	if err != nil {
		t.Fatalf("find group_memberships collection: %v", err)
	}

	record := core.NewRecord(collection)
	record.Set("group", f.group.ID)
	record.Set("user", userID)
	record.Set("role", "owner")

	if err := f.app.Save(record); err != nil {
		t.Fatalf("save owner membership: %v", err)
	}

	return record
}

// membershipRecord finds one membership or returns nil when it is absent.
func membershipRecord(t *testing.T, f *fixture, groupID, userID string) *core.Record {
	t.Helper()

	record, err := f.app.FindFirstRecordByFilter(
		"group_memberships",
		"group = {:group} && user = {:user}",
		dbx.Params{"group": groupID, "user": userID},
	)
	if err != nil {
		return nil
	}

	return record
}

// membershipCount returns the number of memberships for one group and user.
func membershipCount(t *testing.T, f *fixture, groupID, userID string) int {
	t.Helper()

	records, err := f.app.FindRecordsByFilter(
		"group_memberships",
		"group = {:group} && user = {:user}",
		"",
		0,
		0,
		dbx.Params{"group": groupID, "user": userID},
	)
	if err != nil {
		t.Fatalf("find memberships: %v", err)
	}

	return len(records)
}

// invitationRecord finds one invitation or returns nil when it is absent.
func invitationRecord(t *testing.T, f *fixture, invitationID string) *core.Record {
	t.Helper()

	record, err := f.app.FindRecordById("group_invitations", invitationID)
	if err != nil {
		return nil
	}

	return record
}

// setGroupStatus sets the fixture group's status directly.
func setGroupStatus(t *testing.T, f *fixture, status string) {
	t.Helper()

	record, err := f.app.FindRecordById("groups", f.group.ID)
	if err != nil {
		t.Fatalf("find group: %v", err)
	}

	record.Set("status", status)

	if err := f.app.Save(record); err != nil {
		t.Fatalf("save group status %q: %v", status, err)
	}
}

// setUserDisabled flips one user's disabled flag directly.
func setUserDisabled(t *testing.T, f *fixture, userID string, disabled bool) {
	t.Helper()

	record, err := f.app.FindRecordById("users", userID)
	if err != nil {
		t.Fatalf("find user: %v", err)
	}

	record.Set("disabled", disabled)

	if err := f.app.Save(record); err != nil {
		t.Fatalf("save user disabled=%t: %v", disabled, err)
	}
}

// auditRecords returns every audit event ordered by creation.
func auditRecords(t *testing.T, f *fixture) []*core.Record {
	t.Helper()

	records, err := f.app.FindRecordsByFilter("audit_events", "", "created", 0, 0)
	if err != nil {
		t.Fatalf("find audit events: %v", err)
	}

	return records
}

// auditByType indexes the audit records by event type.
func auditByType(t *testing.T, f *fixture) map[string][]*core.Record {
	t.Helper()

	events := map[string][]*core.Record{}

	for _, record := range auditRecords(t, f) {
		events[record.GetString("event_type")] = append(
			events[record.GetString("event_type")],
			record,
		)
	}

	return events
}

// TestInviteExistingUser proves only an owner can invite an existing, enabled
// user, and that the store owns the pending, inviter, email, and expiry values.
//
//nolint:cyclop,funlen // The rejection subtests read as one owner/target matrix.
func TestInviteExistingUser(t *testing.T) {
	f := newFixture(t)

	invitee := createUser(t, f.app, inviteeEmail)

	invitation := invite(t, f, f.group.ID, invitee.Id)

	if got := invitation.Email; got != inviteeEmail {
		t.Errorf("invitation email = %q, want %q", got, inviteeEmail)
	}

	if invitation.InvitedBy != f.ownerID {
		t.Errorf("invitation invited_by = %q, want %q", invitation.InvitedBy, f.ownerID)
	}

	if invitation.Status != "pending" {
		t.Errorf("invitation status = %q, want %q", invitation.Status, "pending")
	}

	wantExpiry := clockNow(f).AddDate(0, 0, invitationTTLDays)
	if !invitation.ExpiresAt.Equal(wantExpiry) {
		t.Errorf("invitation expires_at = %v, want %v", invitation.ExpiresAt, wantExpiry)
	}

	record := invitationRecord(t, f, invitation.ID)
	if record == nil {
		t.Fatal("invitation row is missing")
	}

	if got := record.GetString("user"); got != invitee.Id {
		t.Errorf("invitation user = %q, want %q", got, invitee.Id)
	}

	t.Run("only owners invite", func(t *testing.T) {
		outsider := createUser(t, f.app, outsiderEmail)

		_, err := f.store.Invite(context.Background(), userActor(outsider.Id), f.group.ID, invitee.Id)
		if !errors.Is(err, store.ErrForbidden) {
			t.Fatalf("Invite() error = %v, want %v", err, store.ErrForbidden)
		}
	})

	t.Run("target must exist", func(t *testing.T) {
		_, err := f.store.Invite(context.Background(), ownerActor(f), f.group.ID, "missing-user")
		if !errors.Is(err, store.ErrUserNotFound) {
			t.Fatalf("Invite() error = %v, want %v", err, store.ErrUserNotFound)
		}
	})

	t.Run("disabled target is rejected", func(t *testing.T) {
		disabled := createUser(t, f.app, "disabled@example.test")
		setUserDisabled(t, f, disabled.Id, true)

		_, err := f.store.Invite(context.Background(), ownerActor(f), f.group.ID, disabled.Id)
		if !errors.Is(err, store.ErrUserDisabled) {
			t.Fatalf("Invite() error = %v, want %v", err, store.ErrUserDisabled)
		}
	})

	t.Run("existing member is rejected", func(t *testing.T) {
		member := createUser(t, f.app, "existing-member@example.test")
		addMember(t, f, member.Id)

		_, err := f.store.Invite(context.Background(), ownerActor(f), f.group.ID, member.Id)
		if !errors.Is(err, store.ErrAlreadyMember) {
			t.Fatalf("Invite() error = %v, want %v", err, store.ErrAlreadyMember)
		}
	})
}

// TestInviteReplacesPending proves reissuing an invitation for the same group
// and user updates the pending row instead of adding another.
func TestInviteReplacesPending(t *testing.T) {
	f := newFixture(t)

	invitee := createUser(t, f.app, inviteeEmail)
	first := invite(t, f, f.group.ID, invitee.Id)

	invitee.SetEmail("renamed@example.test")

	if err := f.app.Save(invitee); err != nil {
		t.Fatalf("rename invitee: %v", err)
	}

	second := invite(t, f, f.group.ID, invitee.Id)

	if second.ID != first.ID {
		t.Errorf("reissued invitation ID = %q, want the replaced %q", second.ID, first.ID)
	}

	if got := second.Email; got != "renamed@example.test" {
		t.Errorf("reissued invitation email = %q, want the updated address", got)
	}

	records, err := f.app.FindRecordsByFilter(
		"group_invitations",
		"group = {:group} && user = {:user}",
		"",
		0,
		0,
		dbx.Params{"group": f.group.ID, "user": invitee.Id},
	)
	if err != nil {
		t.Fatalf("find invitations: %v", err)
	}

	if len(records) != 1 {
		t.Fatalf("pending invitations = %d, want exactly 1", len(records))
	}
}

// TestInvitationExpires proves an expired invitation cannot be accepted and the
// acceptance creates no membership.
func TestInvitationExpires(t *testing.T) {
	f := newFixture(t)

	invitee := createUser(t, f.app, inviteeEmail)
	invitation := invite(t, f, f.group.ID, invitee.Id)

	record := invitationRecord(t, f, invitation.ID)
	record.Set("expires_at", clockNow(f).Add(-time.Minute))

	if err := f.app.Save(record); err != nil {
		t.Fatalf("expire invitation: %v", err)
	}

	_, err := f.store.AcceptInvitation(context.Background(), userActor(invitee.Id), invitation.ID)
	if !errors.Is(err, store.ErrInvitationExpired) {
		t.Fatalf("AcceptInvitation() error = %v, want %v", err, store.ErrInvitationExpired)
	}

	if got := membershipCount(t, f, f.group.ID, invitee.Id); got != 0 {
		t.Errorf("memberships after expired acceptance = %d, want 0", got)
	}
}

// TestAcceptCreatesMember proves acceptance creates a member membership, deletes
// the invitation, and audits the acceptance, and that another user cannot accept
// someone else's invitation.
func TestAcceptCreatesMember(t *testing.T) {
	f := newFixture(t)

	invitee := createUser(t, f.app, inviteeEmail)
	outsider := createUser(t, f.app, outsiderEmail)
	invitation := invite(t, f, f.group.ID, invitee.Id)

	if _, err := f.store.AcceptInvitation(
		context.Background(),
		userActor(outsider.Id),
		invitation.ID,
	); !errors.Is(err, store.ErrInvitationNotFound) {
		t.Fatalf("AcceptInvitation(other user) error = %v, want %v", err, store.ErrInvitationNotFound)
	}

	membership := accept(t, f, invitation.ID, invitee.Id)

	if membership.Role != "member" {
		t.Errorf("membership role = %q, want %q", membership.Role, "member")
	}

	if membership.UserID != invitee.Id {
		t.Errorf("membership user = %q, want %q", membership.UserID, invitee.Id)
	}

	if membership.GroupID != f.group.ID {
		t.Errorf("membership group = %q, want %q", membership.GroupID, f.group.ID)
	}

	if got := membershipCount(t, f, f.group.ID, invitee.Id); got != 1 {
		t.Errorf("memberships = %d, want 1", got)
	}

	if invitationRecord(t, f, invitation.ID) != nil {
		t.Error("accepted invitation still exists")
	}

	events := auditByType(t, f)["invitation_accepted"]
	if len(events) != 1 {
		t.Fatalf("invitation_accepted events = %d, want 1", len(events))
	}

	if got := events[0].GetString("actor_id"); got != invitee.Id {
		t.Errorf("invitation_accepted actor = %q, want %q", got, invitee.Id)
	}

	if got := events[0].GetString("subject_id"); got != invitee.Id {
		t.Errorf("invitation_accepted subject = %q, want %q", got, invitee.Id)
	}
}

// seedInvitation inserts a pending invitation directly, bypassing Invite, so a
// test can reach the acceptance early return for a user who is already a member.
func seedInvitation(t *testing.T, f *fixture, groupID, userID string) *core.Record {
	t.Helper()

	user, err := f.app.FindRecordById("users", userID)
	if err != nil {
		t.Fatalf("find seeded invitation user: %v", err)
	}

	collection, err := f.app.FindCollectionByNameOrId("group_invitations")
	if err != nil {
		t.Fatalf("find group_invitations collection: %v", err)
	}

	record := core.NewRecord(collection)
	record.Set("group", groupID)
	record.Set("user", userID)
	record.Set("email", user.GetString("email"))
	record.Set("invited_by", f.ownerID)
	record.Set("status", "pending")
	record.Set("expires_at", clockNow(f).AddDate(0, 0, invitationTTLDays))

	if err := f.app.Save(record); err != nil {
		t.Fatalf("save seeded invitation: %v", err)
	}

	return record
}

// TestAcceptExistingMemberKeepsMembership proves the acceptance early return
// cannot create a second membership when an invitation was seeded directly.
func TestAcceptExistingMemberKeepsMembership(t *testing.T) {
	f := newFixture(t)

	member := createUser(t, f.app, inviteeEmail)
	addMember(t, f, member.Id)

	invitation := seedInvitation(t, f, f.group.ID, member.Id)

	membership, err := f.store.AcceptInvitation(context.Background(), userActor(member.Id), invitation.Id)
	if err != nil {
		t.Fatalf("AcceptInvitation() error = %v", err)
	}

	if membership.Role != "member" {
		t.Errorf("membership role = %q, want %q", membership.Role, "member")
	}

	if got := membershipCount(t, f, f.group.ID, member.Id); got != 1 {
		t.Errorf("memberships after early return = %d, want 1", got)
	}

	if invitationRecord(t, f, invitation.Id) != nil {
		t.Error("accepted invitation still exists")
	}
}

// TestRevokeInvitation proves an owner or the invited user can revoke an
// invitation, another member cannot, and the revocation is audited.
//
//nolint:cyclop,funlen // The three authorization paths read as one proof.
func TestRevokeInvitation(t *testing.T) {
	t.Run("owner revokes an invitation", func(t *testing.T) {
		f := newFixture(t)

		invitee := createUser(t, f.app, inviteeEmail)
		invitation := invite(t, f, f.group.ID, invitee.Id)

		if err := f.store.RevokeInvitation(
			context.Background(),
			ownerActor(f),
			invitation.ID,
		); err != nil {
			t.Fatalf("RevokeInvitation() error = %v", err)
		}

		if invitationRecord(t, f, invitation.ID) != nil {
			t.Error("revoked invitation still exists")
		}

		events := auditByType(t, f)["invitation_revoked"]
		if len(events) != 1 {
			t.Fatalf("invitation_revoked events = %d, want 1", len(events))
		}

		assertAuditRecord(t, events[0], f.ownerID, "user", invitee.Id, f.group.ID)

		if strings.Contains(events[0].GetString("details"), inviteeEmail) {
			t.Error("invitation_revoked details contain the email address")
		}
	})

	t.Run("invitee self-revokes", func(t *testing.T) {
		f := newFixture(t)

		invitee := createUser(t, f.app, inviteeEmail)
		invitation := invite(t, f, f.group.ID, invitee.Id)

		if err := f.store.RevokeInvitation(
			context.Background(),
			userActor(invitee.Id),
			invitation.ID,
		); err != nil {
			t.Fatalf("RevokeInvitation() error = %v", err)
		}

		if invitationRecord(t, f, invitation.ID) != nil {
			t.Error("self-revoked invitation still exists")
		}

		events := auditByType(t, f)["invitation_revoked"]
		if len(events) != 1 {
			t.Fatalf("invitation_revoked events = %d, want 1", len(events))
		}

		assertAuditRecord(t, events[0], invitee.Id, "user", invitee.Id, f.group.ID)
	})

	t.Run("member cannot revoke another user's invitation", func(t *testing.T) {
		f := newFixture(t)

		member := createUser(t, f.app, inviteeEmail)
		addMember(t, f, member.Id)

		invitee := createUser(t, f.app, outsiderEmail)
		invitation := invite(t, f, f.group.ID, invitee.Id)

		err := f.store.RevokeInvitation(
			context.Background(),
			userActor(member.Id),
			invitation.ID,
		)
		if !errors.Is(err, store.ErrForbidden) {
			t.Fatalf("RevokeInvitation() error = %v, want %v", err, store.ErrForbidden)
		}

		if invitationRecord(t, f, invitation.ID) == nil {
			t.Error("forbidden revocation deleted the invitation")
		}

		if events := auditByType(t, f)["invitation_revoked"]; len(events) != 0 {
			t.Errorf("invitation_revoked events = %d, want 0 after a forbidden attempt", len(events))
		}
	})
}

// TestAcceptSingleUse proves a second acceptance fails and only one membership
// exists.
func TestAcceptSingleUse(t *testing.T) {
	f := newFixture(t)

	invitee := createUser(t, f.app, inviteeEmail)
	invitation := invite(t, f, f.group.ID, invitee.Id)

	accept(t, f, invitation.ID, invitee.Id)

	_, err := f.store.AcceptInvitation(context.Background(), userActor(invitee.Id), invitation.ID)
	if !errors.Is(err, store.ErrInvitationNotFound) {
		t.Fatalf("second AcceptInvitation() error = %v, want %v", err, store.ErrInvitationNotFound)
	}

	if got := membershipCount(t, f, f.group.ID, invitee.Id); got != 1 {
		t.Errorf("memberships after two accepts = %d, want 1", got)
	}
}

// TestFinalOwnerGuard proves an active or pending-retirement group keeps at
// least one non-disabled owner, a suspended group may lose its last owner, and
// a disabled co-owner does not count.
//
//nolint:cyclop,gocognit,funlen // The guard matrix reads as one table of proofs.
func TestFinalOwnerGuard(t *testing.T) {
	t.Run("sole owner cannot leave", func(t *testing.T) {
		f := newFixture(t)

		err := f.store.LeaveGroup(context.Background(), ownerActor(f), f.group.ID)
		if !errors.Is(err, store.ErrFinalOwner) {
			t.Fatalf("LeaveGroup() error = %v, want %v", err, store.ErrFinalOwner)
		}

		if got := membershipCount(t, f, f.group.ID, f.ownerID); got != 1 {
			t.Errorf("owner memberships = %d, want the unchanged 1", got)
		}
	})

	t.Run("sole active owner cannot be removed by a disabled co-owner", func(t *testing.T) {
		f := newFixture(t)

		// RemoveMember requires an owner actor. With only one active owner, the
		// only other owner who could attempt the removal is disabled, and R3
		// says a disabled co-owner does not count. The store call bypasses the
		// HTTP auth rule that would reject a disabled user.
		coOwner := createUser(t, f.app, secondOwnerEmail)
		addOwner(t, f, coOwner.Id)
		setUserDisabled(t, f, coOwner.Id, true)

		ownerMembership := membershipRecord(t, f, f.group.ID, f.ownerID)
		if ownerMembership == nil {
			t.Fatal("owner membership is missing")
		}

		err := f.store.RemoveMember(context.Background(), userActor(coOwner.Id), ownerMembership.Id)
		if !errors.Is(err, store.ErrFinalOwner) {
			t.Fatalf("RemoveMember() error = %v, want %v", err, store.ErrFinalOwner)
		}
	})

	t.Run("sole owner cannot be demoted", func(t *testing.T) {
		f := newFixture(t)

		ownerMembership := membershipRecord(t, f, f.group.ID, f.ownerID)
		if ownerMembership == nil {
			t.Fatal("owner membership is missing")
		}

		err := f.store.SetMemberRole(
			context.Background(),
			ownerActor(f),
			ownerMembership.Id,
			"member",
		)
		if !errors.Is(err, store.ErrFinalOwner) {
			t.Fatalf("SetMemberRole() error = %v, want %v", err, store.ErrFinalOwner)
		}

		if got := membershipRecord(t, f, f.group.ID, f.ownerID).GetString("role"); got != "owner" {
			t.Errorf("role = %q, want the unchanged %q", got, "owner")
		}
	})

	t.Run("pending retirement still guards the last owner", func(t *testing.T) {
		f := newFixture(t)

		setGroupStatus(t, f, "pending_retirement")

		err := f.store.LeaveGroup(context.Background(), ownerActor(f), f.group.ID)
		if !errors.Is(err, store.ErrFinalOwner) {
			t.Fatalf("LeaveGroup() error = %v, want %v", err, store.ErrFinalOwner)
		}
	})

	t.Run("another active owner allows removal", func(t *testing.T) {
		f := newFixture(t)

		coOwner := createUser(t, f.app, secondOwnerEmail)
		addOwner(t, f, coOwner.Id)

		ownerMembership := membershipRecord(t, f, f.group.ID, f.ownerID)
		if ownerMembership == nil {
			t.Fatal("owner membership is missing")
		}

		if err := f.store.RemoveMember(
			context.Background(),
			userActor(coOwner.Id),
			ownerMembership.Id,
		); err != nil {
			t.Fatalf("RemoveMember() error = %v", err)
		}

		if got := membershipCount(t, f, f.group.ID, f.ownerID); got != 0 {
			t.Errorf("removed owner memberships = %d, want 0", got)
		}
	})

	t.Run("another active owner allows demotion", func(t *testing.T) {
		f := newFixture(t)

		coOwner := createUser(t, f.app, secondOwnerEmail)
		addOwner(t, f, coOwner.Id)

		ownerMembership := membershipRecord(t, f, f.group.ID, f.ownerID)
		if ownerMembership == nil {
			t.Fatal("owner membership is missing")
		}

		if err := f.store.SetMemberRole(
			context.Background(),
			userActor(coOwner.Id),
			ownerMembership.Id,
			"member",
		); err != nil {
			t.Fatalf("SetMemberRole() error = %v", err)
		}
	})

	t.Run("suspended group may lose its last owner", func(t *testing.T) {
		f := newFixture(t)

		setGroupStatus(t, f, "suspended")

		if err := f.store.LeaveGroup(context.Background(), ownerActor(f), f.group.ID); err != nil {
			t.Fatalf("LeaveGroup() error = %v, want it allowed while suspended", err)
		}

		if got := membershipCount(t, f, f.group.ID, f.ownerID); got != 0 {
			t.Errorf("owner memberships = %d, want 0", got)
		}
	})

	t.Run("disabled co-owner does not count", func(t *testing.T) {
		f := newFixture(t)

		coOwner := createUser(t, f.app, secondOwnerEmail)
		addOwner(t, f, coOwner.Id)
		setUserDisabled(t, f, coOwner.Id, true)

		ownerMembership := membershipRecord(t, f, f.group.ID, f.ownerID)
		if ownerMembership == nil {
			t.Fatal("owner membership is missing")
		}

		err := f.store.SetMemberRole(
			context.Background(),
			ownerActor(f),
			ownerMembership.Id,
			"member",
		)
		if !errors.Is(err, store.ErrFinalOwner) {
			t.Fatalf("SetMemberRole() error = %v, want %v", err, store.ErrFinalOwner)
		}
	})
}

// TestLeaveGroup proves a member can leave, the membership is deleted, and a
// non-member is rejected.
func TestLeaveGroup(t *testing.T) {
	f := newFixture(t)

	member := createUser(t, f.app, inviteeEmail)
	addMember(t, f, member.Id)

	if err := f.store.LeaveGroup(context.Background(), userActor(member.Id), f.group.ID); err != nil {
		t.Fatalf("LeaveGroup() error = %v", err)
	}

	if got := membershipCount(t, f, f.group.ID, member.Id); got != 0 {
		t.Errorf("memberships after leave = %d, want 0", got)
	}

	outsider := createUser(t, f.app, outsiderEmail)

	err := f.store.LeaveGroup(context.Background(), userActor(outsider.Id), f.group.ID)
	if !errors.Is(err, store.ErrMembershipNotFound) {
		t.Fatalf("LeaveGroup(outsider) error = %v, want %v", err, store.ErrMembershipNotFound)
	}
}

// TestPromoteDemote proves a member can be promoted, an owner demoted while
// another active owner remains, the final owner cannot be demoted, and an
// unknown role is rejected.
func TestPromoteDemote(t *testing.T) {
	f := newFixture(t)

	member := createUser(t, f.app, inviteeEmail)
	membership := addMember(t, f, member.Id)

	if err := f.store.SetMemberRole(
		context.Background(),
		ownerActor(f),
		membership.ID,
		"owner",
	); err != nil {
		t.Fatalf("SetMemberRole(owner) error = %v", err)
	}

	if got := membershipRecord(t, f, f.group.ID, member.Id).GetString("role"); got != "owner" {
		t.Errorf("promoted role = %q, want %q", got, "owner")
	}

	if err := f.store.SetMemberRole(
		context.Background(),
		ownerActor(f),
		membership.ID,
		"member",
	); err != nil {
		t.Fatalf("SetMemberRole(member) error = %v", err)
	}

	if got := membershipRecord(t, f, f.group.ID, member.Id).GetString("role"); got != "member" {
		t.Errorf("demoted role = %q, want %q", got, "member")
	}

	ownerMembership := membershipRecord(t, f, f.group.ID, f.ownerID)
	if ownerMembership == nil {
		t.Fatal("owner membership is missing")
	}

	err := f.store.SetMemberRole(context.Background(), ownerActor(f), ownerMembership.Id, "member")
	if !errors.Is(err, store.ErrFinalOwner) {
		t.Fatalf("SetMemberRole(final owner) error = %v, want %v", err, store.ErrFinalOwner)
	}

	err = f.store.SetMemberRole(context.Background(), ownerActor(f), membership.ID, "admin")
	if !errors.Is(err, store.ErrInvalidRole) {
		t.Fatalf("SetMemberRole(admin) error = %v, want %v", err, store.ErrInvalidRole)
	}
}

// TestMemberManagementRequiresOwner proves a plain member cannot change a role
// or remove another member.
func TestMemberManagementRequiresOwner(t *testing.T) {
	f := newFixture(t)

	member := createUser(t, f.app, inviteeEmail)
	addMember(t, f, member.Id)

	other := createUser(t, f.app, outsiderEmail)
	otherMembership := addMember(t, f, other.Id)

	if err := f.store.SetMemberRole(
		context.Background(),
		userActor(member.Id),
		otherMembership.ID,
		"owner",
	); !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("SetMemberRole() error = %v, want %v", err, store.ErrForbidden)
	}

	if err := f.store.RemoveMember(
		context.Background(),
		userActor(member.Id),
		otherMembership.ID,
	); !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("RemoveMember() error = %v, want %v", err, store.ErrForbidden)
	}

	if got := membershipCount(t, f, f.group.ID, member.Id); got != 1 {
		t.Errorf("member memberships = %d, want 1", got)
	}

	if got := membershipRecord(t, f, f.group.ID, other.Id); got == nil {
		t.Error("the other member's membership was removed")
	}
}

// TestMembershipAudit proves every transition writes the exact event type, actor,
// subject, and group, and that no audit detail leaks an email address.
//
//nolint:cyclop,funlen // The lifecycle assertions read as one audit proof.
func TestMembershipAudit(t *testing.T) {
	f := newFixture(t)

	invitee := createUser(t, f.app, inviteeEmail)
	invitation := invite(t, f, f.group.ID, invitee.Id)
	invitationEvents := auditByType(t, f)
	assertAuditEvent(t, invitationEvents, "invitation_created", f.ownerID, "user", invitee.Id, f.group.ID)

	membership := accept(t, f, invitation.ID, invitee.Id)

	acceptedEvents := auditByType(t, f)["invitation_accepted"]
	if len(acceptedEvents) != 1 {
		t.Fatalf("invitation_accepted events = %d, want 1", len(acceptedEvents))
	}

	assertAuditRecord(t, acceptedEvents[0], invitee.Id, "user", invitee.Id, f.group.ID)

	if err := f.store.SetMemberRole(
		context.Background(),
		ownerActor(f),
		membership.ID,
		"owner",
	); err != nil {
		t.Fatalf("SetMemberRole() error = %v", err)
	}

	roleEvents := auditByType(t, f)["membership_role_changed"]
	if len(roleEvents) != 1 {
		t.Fatalf("membership_role_changed events = %d, want 1", len(roleEvents))
	}

	assertAuditRecord(t, roleEvents[0], f.ownerID, "membership", membership.ID, f.group.ID)
	assertMembershipAuditDetails(t, roleEvents[0], map[string]string{"from": "member", "to": "owner"})

	if err := f.store.RemoveMember(context.Background(), ownerActor(f), membership.ID); err != nil {
		t.Fatalf("RemoveMember() error = %v", err)
	}

	removedEvents := auditByType(t, f)["membership_removed"]
	if len(removedEvents) != 1 {
		t.Fatalf("membership_removed events = %d, want 1", len(removedEvents))
	}

	assertAuditRecord(t, removedEvents[0], f.ownerID, "membership", membership.ID, f.group.ID)

	leaver := createUser(t, f.app, "leaver@example.test")
	leaverMembership := addMember(t, f, leaver.Id)

	if err := f.store.LeaveGroup(context.Background(), userActor(leaver.Id), f.group.ID); err != nil {
		t.Fatalf("LeaveGroup() error = %v", err)
	}

	removedAfterLeave := auditByType(t, f)["membership_removed"]
	if len(removedAfterLeave) != 2 {
		t.Fatalf("membership_removed events = %d, want 2 (removal and self-leave)", len(removedAfterLeave))
	}

	leftEvent := auditForActor(t, removedAfterLeave, leaver.Id)

	assertAuditRecord(t, leftEvent, leaver.Id, "membership", leaverMembership.ID, f.group.ID)
	assertSelfLeaveDetails(t, leftEvent)

	for _, record := range auditRecords(t, f) {
		details := record.GetString("details")
		for _, email := range []string{inviteeEmail, "leaver@example.test", fixtureOwnerEmail} {
			if strings.Contains(details, email) {
				t.Fatalf("audit %q details contain the email %q", record.GetString("event_type"), email)
			}
		}
	}
}

// assertAuditEvent asserts one event type exists exactly once with the exact
// actor and subject.
func assertAuditEvent(
	t *testing.T,
	events map[string][]*core.Record,
	eventType, actorID, subjectType, subjectID, groupID string,
) {
	t.Helper()

	records := events[eventType]
	if len(records) != 1 {
		t.Fatalf("%s events = %d, want 1", eventType, len(records))
	}

	assertAuditRecord(t, records[0], actorID, subjectType, subjectID, groupID)
}

// assertAuditRecord checks the common audit fields.
func assertAuditRecord(t *testing.T, record *core.Record, actorID, subjectType, subjectID, groupID string) {
	t.Helper()

	fields := []struct {
		name string
		got  string
		want string
	}{
		{"actor_type", record.GetString("actor_type"), "user"},
		{"actor_id", record.GetString("actor_id"), actorID},
		{"subject_type", record.GetString("subject_type"), subjectType},
		{"subject_id", record.GetString("subject_id"), subjectID},
		{"group_id", record.GetString("group_id"), groupID},
	}

	for _, field := range fields {
		if field.got != field.want {
			t.Errorf("audit %s = %q, want %q", field.name, field.got, field.want)
		}
	}
}

// assertMembershipAuditDetails checks the expected detail keys and values.
func assertMembershipAuditDetails(t *testing.T, record *core.Record, want map[string]string) {
	t.Helper()

	var details map[string]any
	if err := json.Unmarshal([]byte(record.GetString("details")), &details); err != nil {
		t.Fatalf("decode audit details: %v", err)
	}

	for key, value := range want {
		if got, ok := details[key].(string); !ok || got != value {
			t.Errorf("audit details %s = %v, want %q", key, details[key], value)
		}
	}
}

// auditForActor returns the first audit record written by actorID.
func auditForActor(t *testing.T, records []*core.Record, actorID string) *core.Record {
	t.Helper()

	for _, record := range records {
		if record.GetString("actor_id") == actorID {
			return record
		}
	}

	t.Fatalf("no audit event written by actor %q", actorID)

	return nil
}

// assertSelfLeaveDetails proves the self-leave marker distinguishes a leave
// from an owner removal now that both share the membership_removed event type.
func assertSelfLeaveDetails(t *testing.T, record *core.Record) {
	t.Helper()

	var details map[string]any
	if err := json.Unmarshal([]byte(record.GetString("details")), &details); err != nil {
		t.Fatalf("decode audit details: %v", err)
	}

	if self, ok := details["self"].(bool); !ok || !self {
		t.Errorf("audit details self = %v, want true", details["self"])
	}
}
