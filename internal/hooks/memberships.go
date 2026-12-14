// SPDX-License-Identifier: MPL-2.0

package hooks

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"

	"github.com/platformod/united/internal/store"
)

const (
	// Stable handler IDs replace a previous registration instead of stacking a
	// second handler when OnServe runs more than once.
	createInvitationRequestID = "unitedCreateInvitationRequest"
	acceptInvitationRequestID = "unitedAcceptInvitationRequest"
	deleteInvitationRequestID = "unitedDeleteInvitationRequest"
	createMembershipRequestID = "unitedCreateMembershipRequest"
	updateMembershipRequestID = "unitedUpdateMembershipRequest"
	deleteMembershipRequestID = "unitedDeleteMembershipRequest"

	// ownerRole is the membership role that triggers the exceptional recovery
	// path for a superuser.
	ownerRole = "owner"

	// requestIDHeader carries the caller-supplied request identifier.
	requestIDHeader = "X-Request-ID"
)

// invitationImmutableFields may never change while an invitee accepts an
// invitation. The store owns every one of them.
var invitationImmutableFields = []string{
	"group",
	"user",
	"email",
	"invited_by",
	"status",
	"expires_at",
}

// registerMembershipHooks binds the invitation create/accept and membership
// update/delete API routes to the governed store transactions.
func registerMembershipHooks(app core.App, st *store.Store) {
	app.OnRecordCreateRequest("group_invitations").Bind(&hook.Handler[*core.RecordRequestEvent]{
		Id:   createInvitationRequestID,
		Func: func(e *core.RecordRequestEvent) error { return createInvitationRequest(e, st) },
	})

	app.OnRecordUpdateRequest("group_invitations").Bind(&hook.Handler[*core.RecordRequestEvent]{
		Id:   acceptInvitationRequestID,
		Func: func(e *core.RecordRequestEvent) error { return acceptInvitationRequest(e, st) },
	})

	app.OnRecordDeleteRequest("group_invitations").Bind(&hook.Handler[*core.RecordRequestEvent]{
		Id:   deleteInvitationRequestID,
		Func: func(e *core.RecordRequestEvent) error { return deleteInvitationRequest(e, st) },
	})

	app.OnRecordUpdateRequest("group_memberships").Bind(&hook.Handler[*core.RecordRequestEvent]{
		Id:   updateMembershipRequestID,
		Func: func(e *core.RecordRequestEvent) error { return updateMembershipRequest(e, st) },
	})

	app.OnRecordCreateRequest("group_memberships").Bind(&hook.Handler[*core.RecordRequestEvent]{
		Id:   createMembershipRequestID,
		Func: func(e *core.RecordRequestEvent) error { return createMembershipRequest(e, st) },
	})

	app.OnRecordDeleteRequest("group_memberships").Bind(&hook.Handler[*core.RecordRequestEvent]{
		Id:   deleteMembershipRequestID,
		Func: func(e *core.RecordRequestEvent) error { return deleteMembershipRequest(e, st) },
	})
}

// createInvitationRequest performs the governed invitation create.
//
// It is a deliberate terminal replacement: the default create handler would
// save the client-supplied record, including status, invited_by, and
// expires_at. The store owns those fields, so this handler never calls
// e.Next(). TestInvitationCreateTerminal asserts that the default create did
// not run.
func createInvitationRequest(e *core.RecordRequestEvent, st *store.Store) error {
	if e.Auth == nil {
		return e.UnauthorizedError("Authentication is required.", nil)
	}

	groupID := e.Record.GetString("group")
	if groupID == "" {
		return e.BadRequestError("An invitation needs a group.", nil)
	}

	userID, apiErr := invitationTarget(e)
	if apiErr != nil {
		return apiErr
	}

	invitation, err := st.Invite(e.Request.Context(), requestActor(e), groupID, userID)
	if err != nil {
		return membershipError(e, err)
	}

	record, err := e.App.FindRecordById("group_invitations", invitation.ID)
	if err != nil {
		return e.InternalServerError("Created invitation could not be loaded.", nil)
	}

	if err := apis.EnrichRecord(e.RequestEvent, record); err != nil {
		return e.InternalServerError("Created invitation could not be enriched.", nil)
	}

	return e.JSON(http.StatusOK, record)
}

// acceptInvitationRequest lets the invitation's target user accept it.
//
// It is a deliberate terminal replacement: the default
// update handler would save the client-supplied invitation fields, so this
// handler never calls e.Next(). TestInvitationAcceptTerminal asserts that the
// default update did not run.
func acceptInvitationRequest(e *core.RecordRequestEvent, st *store.Store) error {
	if e.Auth == nil {
		return e.UnauthorizedError("Authentication is required.", nil)
	}

	original := e.Record.Original()

	for _, field := range invitationImmutableFields {
		if e.Record.GetString(field) != original.GetString(field) {
			return e.BadRequestError("Invitation fields cannot change while accepting it.", nil)
		}
	}

	membership, err := st.AcceptInvitation(
		e.Request.Context(),
		requestActor(e),
		e.Record.Id,
	)
	if err != nil {
		return membershipError(e, err)
	}

	record, err := e.App.FindRecordById("group_memberships", membership.ID)
	if err != nil {
		return e.InternalServerError("Created membership could not be loaded.", nil)
	}

	if err := apis.EnrichRecord(e.RequestEvent, record); err != nil {
		return e.InternalServerError("Created membership could not be enriched.", nil)
	}

	return e.JSON(http.StatusOK, record)
}

// deleteInvitationRequest revokes an invitation on behalf of an owner or the
// invited user.
//
// It is a deliberate terminal replacement: the default delete handler would
// delete the record without the store's ownership check or audit event, so
// this handler never calls e.Next(). TestInvitationRevokeTerminal asserts that
// the default delete did not run.
func deleteInvitationRequest(e *core.RecordRequestEvent, st *store.Store) error {
	if e.Auth == nil {
		return e.UnauthorizedError("Authentication is required.", nil)
	}

	if err := st.RevokeInvitation(
		e.Request.Context(),
		requestActor(e),
		e.Record.Id,
	); err != nil {
		return membershipError(e, err)
	}

	return e.NoContent(http.StatusNoContent)
}

// updateMembershipRequest changes only a membership role.
//
// It is a deliberate terminal replacement: the default update handler would
// save the client-supplied membership fields, so this handler never calls
// e.Next(). TestMembershipUpdateTerminal asserts that the default update did
// not run.
func updateMembershipRequest(e *core.RecordRequestEvent, st *store.Store) error {
	if e.Auth == nil {
		return e.UnauthorizedError("Authentication is required.", nil)
	}

	original := e.Record.Original()

	if e.Record.GetString("user") != original.GetString("user") ||
		e.Record.GetString("group") != original.GetString("group") {
		return e.BadRequestError("Membership user and group cannot change.", nil)
	}

	actor := requestActor(e)
	ctx := e.Request.Context()
	role := e.Record.GetString("role")

	// A superuser granting owner is the exceptional recovery path, which is
	// allowed only while the group is suspended. A non-superuser owner still
	// uses the normal governed role change.
	var err error

	if e.Auth.IsSuperuser() && role == ownerRole {
		err = st.RecoverOwner(ctx, actor, e.Record.GetString("group"), e.Record.GetString("user"))
	} else {
		err = st.SetMemberRole(ctx, actor, e.Record.Id, role)
	}

	if err != nil {
		return membershipError(e, err)
	}

	record, err := e.App.FindRecordById("group_memberships", e.Record.Id)
	if err != nil {
		return e.InternalServerError("Updated membership could not be loaded.", nil)
	}

	if err := apis.EnrichRecord(e.RequestEvent, record); err != nil {
		return e.InternalServerError("Updated membership could not be enriched.", nil)
	}

	return e.JSON(http.StatusOK, record)
}

// createMembershipRequest handles only the superuser owner-recovery create.
//
// It is a deliberate terminal replacement: every other create is rejected
// because memberships are created only by accepting an invitation. The default
// create would save the client-supplied membership without an invitation check
// or an audit event, so this handler never calls e.Next().
// TestSuperuserMemberCreateRejected asserts that no default create runs for a
// superuser member create.
func createMembershipRequest(e *core.RecordRequestEvent, st *store.Store) error {
	if e.Auth == nil {
		return e.UnauthorizedError("Authentication is required.", nil)
	}

	if !e.Auth.IsSuperuser() || e.Record.GetString("role") != ownerRole {
		return e.BadRequestError("Memberships are created by accepting an invitation.", nil)
	}

	groupID := e.Record.GetString("group")
	userID := e.Record.GetString("user")

	if err := st.RecoverOwner(e.Request.Context(), requestActor(e), groupID, userID); err != nil {
		return membershipError(e, err)
	}

	record, err := e.App.FindFirstRecordByFilter(
		"group_memberships",
		"group = {:group} && user = {:user}",
		dbx.Params{"group": groupID, "user": userID},
	)
	if err != nil {
		return e.InternalServerError("Created membership could not be loaded.", nil)
	}

	if err := apis.EnrichRecord(e.RequestEvent, record); err != nil {
		return e.InternalServerError("Created membership could not be enriched.", nil)
	}

	return e.JSON(http.StatusOK, record)
}

// deleteMembershipRequest removes another user's membership or lets the actor
// leave the group.
//
// It is a deliberate terminal replacement: the default delete handler would
// delete the record again and bypass the store's final-owner guard, so this
// handler never calls e.Next(). TestMembershipRemove asserts that the default
// delete did not run.
func deleteMembershipRequest(e *core.RecordRequestEvent, st *store.Store) error {
	if e.Auth == nil {
		return e.UnauthorizedError("Authentication is required.", nil)
	}

	var err error

	if !e.Auth.IsSuperuser() && e.Record.GetString("user") == e.Auth.Id {
		err = st.LeaveGroup(e.Request.Context(), requestActor(e), e.Record.GetString("group"))
	} else {
		err = st.RemoveMember(e.Request.Context(), requestActor(e), e.Record.Id)
	}

	if err != nil {
		return membershipError(e, err)
	}

	return e.NoContent(http.StatusNoContent)
}

// invitationTarget reads the submitted invitation target. A user relation ID
// wins; otherwise an email is resolved to an existing user.
func invitationTarget(e *core.RecordRequestEvent) (string, error) {
	if userID := e.Record.GetString("user"); userID != "" {
		return userID, nil
	}

	email := strings.TrimSpace(e.Record.GetString("email"))
	if email == "" {
		return "", e.BadRequestError("An invitation needs a user or an email address.", nil)
	}

	user, err := e.App.FindFirstRecordByFilter(
		"users",
		"email = {:email}",
		dbx.Params{"email": email},
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", e.NotFoundError("No user matches that email address.", nil)
		}

		return "", e.InternalServerError("Invitation target could not be resolved.", nil)
	}

	return user.Id, nil
}

// requestActor builds the audit actor for one authenticated request.
func requestActor(e *core.RecordRequestEvent) store.Actor {
	actorType := "user"
	if e.Auth.IsSuperuser() {
		actorType = "superuser"
	}

	return store.Actor{
		Type:      actorType,
		ID:        e.Auth.Id,
		RequestID: e.Request.Header.Get(requestIDHeader),
	}
}

// membershipAPIError maps one store sentinel to a static status and message.
type membershipAPIError struct {
	err     error
	status  int
	message string
}

// membershipAPIErrors is the static mapping from store errors to API errors.
// No message includes an email address, a user identifier, a token, or a
// secret.
var membershipAPIErrors = []membershipAPIError{
	{store.ErrFinalOwner, http.StatusConflict, "The group must keep at least one active owner."},
	{store.ErrForbidden, http.StatusForbidden, "You are not allowed to manage this group's memberships."},
	{store.ErrGroupNotFound, http.StatusNotFound, "Group not found."},
	{store.ErrConflict, http.StatusConflict, "Ownership can be recovered only while the group is suspended."},
	{store.ErrInvitationNotFound, http.StatusNotFound, "Invitation not found."},
	{store.ErrInvitationExpired, http.StatusGone, "Invitation has expired."},
	{store.ErrMembershipNotFound, http.StatusNotFound, "Membership not found."},
	{store.ErrUserNotFound, http.StatusNotFound, "Invitation target not found."},
	{store.ErrUserDisabled, http.StatusBadRequest, "The invited user is disabled."},
	{store.ErrAlreadyMember, http.StatusConflict, "User is already a member of this group."},
	{store.ErrInvalidRole, http.StatusBadRequest, "Membership role must be owner or member."},
}

// membershipError maps a store error to a static API error.
func membershipError(e *core.RecordRequestEvent, err error) error {
	for _, mapped := range membershipAPIErrors {
		if errors.Is(err, mapped.err) {
			return e.Error(mapped.status, mapped.message, nil)
		}
	}

	return e.InternalServerError("Membership operation failed.", nil)
}
