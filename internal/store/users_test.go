// SPDX-License-Identifier: MPL-2.0

package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"

	"github.com/platformod/united/internal/store"
)

const (
	deactivateMemberEmail = "deactivate-member@example.test"
	deleteMemberEmail     = "delete-member@example.test"
	lifecycleVictimEmail  = "lifecycle-victim@example.test"
	lifecyclePassword     = "brand-new-password-1234567890"
	secondGroupName       = "second-group"
)

// setGroupStatusByID sets one group's status directly.
func setGroupStatusByID(t *testing.T, f *fixture, groupID, status string) {
	t.Helper()

	record, err := f.app.FindRecordById("groups", groupID)
	if err != nil {
		t.Fatalf("find group %q: %v", groupID, err)
	}

	record.Set("status", status)

	if err := f.app.Save(record); err != nil {
		t.Fatalf("save group status %q: %v", status, err)
	}
}

// createExtraGroup creates one more group owned by the fixture owner.
func createExtraGroup(t *testing.T, f *fixture, name string) store.Group {
	t.Helper()

	group, _, err := f.store.CreateGroup(context.Background(), ownerActor(f), name)
	if err != nil {
		t.Fatalf("CreateGroup(%q) error = %v", name, err)
	}

	return group
}

// findUserRecord loads a user and fails the test on a missing row.
func findUserRecord(t *testing.T, f *fixture, userID string) *core.Record {
	t.Helper()

	record, err := f.app.FindRecordById("users", userID)
	if err != nil {
		t.Fatalf("find user %q: %v", userID, err)
	}

	return record
}

// TestDeactivatePreservesMemberships proves deactivation keeps every membership
// and pending invitation, and rotates the auth token key.
func TestDeactivatePreservesMemberships(t *testing.T) {
	f := newFixture(t)

	member := createUser(t, f.app, deactivateMemberEmail)
	addMember(t, f, member.Id)

	other := createExtraGroup(t, f, secondGroupName)
	invitation := invite(t, f, other.ID, member.Id)

	before := findUserRecord(t, f, member.Id)
	oldTokenKey := before.TokenKey()

	if err := f.store.DeactivateUser(
		context.Background(),
		userActor(member.Id),
		member.Id,
	); err != nil {
		t.Fatalf("DeactivateUser() error = %v", err)
	}

	after := findUserRecord(t, f, member.Id)

	if !after.GetBool("disabled") {
		t.Error("user disabled = false, want true")
	}

	if after.TokenKey() == oldTokenKey {
		t.Error("token key did not rotate on deactivation")
	}

	if got := membershipCount(t, f, f.group.ID, member.Id); got != 1 {
		t.Errorf("memberships = %d, want the preserved 1", got)
	}

	if invitationRecord(t, f, invitation.ID) == nil {
		t.Error("pending invitation was removed on deactivation")
	}
}

// TestDeleteRemovesMembershipsAndInvitations proves deleting a user removes the
// account and cascades every membership and pending invitation.
func TestDeleteRemovesMembershipsAndInvitations(t *testing.T) {
	f := newFixture(t)

	member := createUser(t, f.app, deleteMemberEmail)
	addMember(t, f, member.Id)

	other := createExtraGroup(t, f, secondGroupName)
	invitation := invite(t, f, other.ID, member.Id)

	if err := f.store.DeleteUser(
		context.Background(),
		userActor(member.Id),
		member.Id,
	); err != nil {
		t.Fatalf("DeleteUser() error = %v", err)
	}

	if _, err := f.app.FindRecordById("users", member.Id); err == nil {
		t.Error("user record still exists after delete")
	}

	if got := membershipCount(t, f, f.group.ID, member.Id); got != 0 {
		t.Errorf("memberships = %d, want 0", got)
	}

	if invitationRecord(t, f, invitation.ID) != nil {
		t.Error("invitation still exists after delete")
	}

	if records := auditByType(t, f)["user_deleted"]; len(records) != 1 {
		t.Errorf("user_deleted events = %d, want 1", len(records))
	}
}

// TestUserLifecycleAudit proves every lifecycle transition writes its catalogued
// event in the operation transaction with the right actor and subject, and no
// event ever carries a password, hash, or token.
func TestUserLifecycleAudit(t *testing.T) {
	f := newFixture(t)

	victim := createUser(t, f.app, lifecycleVictimEmail)
	addMember(t, f, victim.Id)

	superActor := store.Actor{Type: "superuser", ID: "root", RequestID: "req-super"}
	ctx := context.Background()

	if err := f.store.DeactivateUser(ctx, superActor, victim.Id); err != nil {
		t.Fatalf("DeactivateUser() error = %v", err)
	}

	if err := f.store.ActivateUser(ctx, superActor, victim.Id); err != nil {
		t.Fatalf("ActivateUser() error = %v", err)
	}

	password := lifecyclePassword
	if err := f.store.UpdateUserProfile(
		ctx,
		userActor(victim.Id),
		victim.Id,
		nil,
		nil,
		&password,
	); err != nil {
		t.Fatalf("UpdateUserProfile() error = %v", err)
	}

	recovered := createExtraGroup(t, f, secondGroupName)
	setGroupStatusByID(t, f, recovered.ID, "suspended")

	if err := f.store.RecoverOwner(ctx, superActor, recovered.ID, victim.Id); err != nil {
		t.Fatalf("RecoverOwner() error = %v", err)
	}

	if err := f.store.DeleteUser(ctx, superActor, victim.Id); err != nil {
		t.Fatalf("DeleteUser() error = %v", err)
	}

	events := auditByType(t, f)

	assertLifecycleEvent(t, events, "user_deactivated", "superuser", superActor.ID, "user", victim.Id, "")
	assertLifecycleEvent(t, events, "user_reactivated", "superuser", superActor.ID, "user", victim.Id, "")
	assertLifecycleEvent(t, events, "user_password_changed", "user", victim.Id, "user", victim.Id, "")
	assertLifecycleEvent(t, events, "owner_recovered", "superuser", superActor.ID, "group", recovered.ID, recovered.ID)
	assertLifecycleEvent(t, events, "user_deleted", "superuser", superActor.ID, "user", victim.Id, "")

	if records := events["membership_role_changed"]; len(records) != 0 {
		t.Errorf("membership_role_changed events = %d, want 0 for exceptional recovery", len(records))
	}

	for _, record := range auditRecords(t, f) {
		details := record.GetString("details")

		for _, secret := range []string{password, "tokenKey", "$2a$", "$2b$"} {
			if strings.Contains(details, secret) {
				t.Errorf("%s details contain a prohibited value", record.GetString("event_type"))
			}
		}
	}
}

// assertLifecycleEvent proves one lifecycle event exists exactly once with the
// expected actor and subject.
func assertLifecycleEvent(
	t *testing.T,
	events map[string][]*core.Record,
	eventType, actorType, actorID, subjectType, subjectID, groupID string,
) {
	t.Helper()

	records := events[eventType]
	if len(records) != 1 {
		t.Fatalf("%s events = %d, want 1", eventType, len(records))
	}

	record := records[0]

	if got := record.GetString("actor_type"); got != actorType {
		t.Errorf("%s actor_type = %q, want %q", eventType, got, actorType)
	}

	if got := record.GetString("actor_id"); got != actorID {
		t.Errorf("%s actor_id = %q, want %q", eventType, got, actorID)
	}

	if got := record.GetString("subject_type"); got != subjectType {
		t.Errorf("%s subject_type = %q, want %q", eventType, got, subjectType)
	}

	if got := record.GetString("subject_id"); got != subjectID {
		t.Errorf("%s subject_id = %q, want %q", eventType, got, subjectID)
	}

	if got := record.GetString("group_id"); got != groupID {
		t.Errorf("%s group_id = %q, want %q", eventType, got, groupID)
	}
}

// TestRecoverOwnerRejectsDisabledTarget proves recovery cannot land on a
// disabled user, who could not authenticate as the group owner.
func TestRecoverOwnerRejectsDisabledTarget(t *testing.T) {
	f := newFixture(t)

	victim := createUser(t, f.app, lifecycleVictimEmail)
	setUserDisabled(t, f, victim.Id, true)

	group := createExtraGroup(t, f, secondGroupName)
	setGroupStatusByID(t, f, group.ID, "suspended")

	err := f.store.RecoverOwner(
		context.Background(),
		store.Actor{Type: "superuser", ID: "root", RequestID: "req-super"},
		group.ID,
		victim.Id,
	)
	if !errors.Is(err, store.ErrUserDisabled) {
		t.Fatalf("RecoverOwner(disabled) error = %v, want %v", err, store.ErrUserDisabled)
	}

	if _, err := f.app.FindFirstRecordByFilter(
		"group_memberships",
		"group = {:group} && user = {:user}",
		dbx.Params{"group": group.ID, "user": victim.Id},
	); err == nil {
		t.Fatal("a rejected recovery created a membership")
	}
}

// TestReactivationAndRecoveryRejectWrongActors proves the store's actor rules
// for reactivation and exceptional recovery.
func TestReactivationAndRecoveryRejectWrongActors(t *testing.T) {
	f := newFixture(t)

	victim := createUser(t, f.app, lifecycleVictimEmail)

	superActor := store.Actor{Type: "superuser", ID: "root", RequestID: "req-super"}
	ctx := context.Background()

	if err := f.store.DeactivateUser(ctx, superActor, victim.Id); err != nil {
		t.Fatalf("DeactivateUser() error = %v", err)
	}

	if err := f.store.ActivateUser(ctx, userActor(victim.Id), victim.Id); !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("ActivateUser(self) error = %v, want %v", err, store.ErrForbidden)
	}

	group, _, err := f.store.CreateGroup(ctx, superActor, "recovery-denied")
	if err != nil {
		t.Fatalf("CreateGroup() error = %v", err)
	}

	if err := f.store.RecoverOwner(ctx, userActor(victim.Id), group.ID, victim.Id); !errors.Is(err, store.ErrForbidden) {
		t.Fatalf("RecoverOwner(user) error = %v, want %v", err, store.ErrForbidden)
	}

	setGroupStatusByID(t, f, group.ID, "suspended")

	if _, err := f.app.FindFirstRecordByFilter(
		"group_memberships",
		"group = {:group} && user = {:user}",
		dbx.Params{"group": group.ID, "user": victim.Id},
	); err == nil {
		t.Fatal("a rejected recovery created a membership")
	}
}

// TestSetUserVerifiedAudited proves the superuser verification flip writes
// exactly one catalogued event with the actor and user subject and no secret,
// and that a repeated no-op writes no second event.
//
//nolint:cyclop // The envelope, detail, and no-op checks read as one audit proof.
func TestSetUserVerifiedAudited(t *testing.T) {
	f := newFixture(t)

	target := createUser(t, f.app, "verified-target@example.test")
	superActor := store.Actor{Type: "superuser", ID: "root", RequestID: "req-super"}
	ctx := context.Background()

	if err := f.store.SetUserVerified(ctx, superActor, target.Id, false); err != nil {
		t.Fatalf("SetUserVerified(false) error = %v", err)
	}

	events := auditByType(t, f)["user_verified_changed"]
	if len(events) != 1 {
		t.Fatalf("user_verified_changed events = %d, want 1", len(events))
	}

	event := events[0]

	for field, want := range map[string]string{
		"actor_type":   "superuser",
		"actor_id":     superActor.ID,
		"subject_type": "user",
		"subject_id":   target.Id,
	} {
		if got := event.GetString(field); got != want {
			t.Errorf("user_verified_changed %s = %q, want %q", field, got, want)
		}
	}

	details := event.GetString("details")

	for _, want := range []string{`"from":true`, `"to":false`} {
		if !strings.Contains(details, want) {
			t.Errorf("user_verified_changed details = %q, want %s", details, want)
		}
	}

	for _, secret := range []string{"tokenKey", "$2a$", "$2b$", "password", "secret"} {
		if strings.Contains(details, secret) {
			t.Errorf("user_verified_changed details contain a prohibited value")
		}
	}

	if err := f.store.SetUserVerified(ctx, superActor, target.Id, false); err != nil {
		t.Fatalf("SetUserVerified(false) no-op error = %v", err)
	}

	if got := len(auditByType(t, f)["user_verified_changed"]); got != 1 {
		t.Errorf("user_verified_changed events after a no-op = %d, want 1", got)
	}
}
