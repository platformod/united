// SPDX-License-Identifier: MPL-2.0

package hooks

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/mails"
	"github.com/pocketbase/pocketbase/tools/hook"

	"github.com/platformod/united/internal/store"
)

const (
	// Stable handler IDs replace a previous registration instead of stacking a
	// second handler when OnServe runs more than once.
	createUserRequestID         = "unitedCreateUserRequest"
	updateUserRequestID         = "unitedUpdateUserRequest"
	deleteUserRequestID         = "unitedDeleteUserRequest"
	sendUserVerificationID      = "unitedSendUserVerification"
	disabledPasswordAuthGuardID = "unitedDisabledPasswordAuthGuard"
)

// userUpdateFields is the exact self-update allowlist. Role-bearing
// relations, verified, tokenKey, and emailVisibility are never accepted.
var userUpdateFields = map[string]struct{}{
	"name":     {},
	"email":    {},
	"password": {},
	"disabled": {},
}

// registerUserHooks binds the user account lifecycle hooks.
func registerUserHooks(app core.App, st *store.Store, logger *slog.Logger) {
	app.OnRecordCreateRequest("users").Bind(&hook.Handler[*core.RecordRequestEvent]{
		Id:   createUserRequestID,
		Func: createUserRequest,
	})

	app.OnRecordUpdateRequest("users").Bind(&hook.Handler[*core.RecordRequestEvent]{
		Id:   updateUserRequestID,
		Func: func(e *core.RecordRequestEvent) error { return updateUserRequest(e, st) },
	})

	app.OnRecordDeleteRequest("users").Bind(&hook.Handler[*core.RecordRequestEvent]{
		Id:   deleteUserRequestID,
		Func: func(e *core.RecordRequestEvent) error { return deleteUserRequest(e, st) },
	})

	app.OnRecordAfterCreateSuccess("users").Bind(&hook.Handler[*core.RecordEvent]{
		Id:   sendUserVerificationID,
		Func: func(e *core.RecordEvent) error { return sendUserVerification(e, logger) },
	})

	app.OnRecordAuthWithPasswordRequest("users").Bind(&hook.Handler[*core.RecordAuthWithPasswordRequestEvent]{
		Id:   disabledPasswordAuthGuardID,
		Func: guardDisabledPasswordAuth,
	})
}

// createUserRequest is the guest registration path. It calls e.Next() so the
// framework creates the unverified record. A guest cannot create a disabled
// record, and no group or membership is ever granted here because users have
// no group relation.
func createUserRequest(e *core.RecordRequestEvent) error {
	if !e.HasSuperuserAuth() {
		e.Record.Set("disabled", false)
	}

	return e.Next()
}

// updateUserRequest applies one user profile or disabled change.
//
// It is a deliberate terminal replacement: the default update handler would
// save every submitted field, allow a self update to set verified or a role
// relation, and bypass the store transaction and audit event. It never calls
// e.Next(). TestSelfUpdateFieldAllowlist asserts that the default update did
// not run.
func updateUserRequest(e *core.RecordRequestEvent, st *store.Store) error {
	if e.Auth == nil {
		return e.UnauthorizedError("Authentication is required.", nil)
	}

	if !e.Auth.IsSuperuser() && e.Auth.Id != e.Record.Id {
		return e.ForbiddenError("You may only change your own account.", nil)
	}

	info, err := e.RequestInfo()
	if err != nil {
		return e.BadRequestError("Account update could not be read.", nil)
	}

	for field := range info.Body {
		if _, allowed := userUpdateFields[field]; allowed {
			continue
		}

		// A superuser may verify an account whose email cannot be delivered.
		// The self-update path never accepts it.
		if field == "verified" && e.Auth.IsSuperuser() {
			continue
		}

		return e.BadRequestError("Only the name, email, password, or disabled flag can change.", nil)
	}

	actor := requestActor(e)
	ctx := e.Request.Context()

	if _, present := info.Body["disabled"]; present {
		return applyDisabledChange(e, st, actor, info.Body)
	}

	return applyProfileChange(e, st, actor, info.Body, ctx, e.Auth.IsSuperuser())
}

// applyDisabledChange deactivates or reactivates one account. The disabled flag
// must be submitted alone so the intent is unambiguous.
func applyDisabledChange(
	e *core.RecordRequestEvent,
	st *store.Store,
	actor store.Actor,
	body map[string]any,
) error {
	if len(body) != 1 {
		return e.BadRequestError("The disabled flag cannot change with other fields.", nil)
	}

	disabled, ok := body["disabled"].(bool)
	if !ok {
		return e.BadRequestError("The disabled flag must be a boolean.", nil)
	}

	var err error

	if disabled {
		err = st.DeactivateUser(e.Request.Context(), actor, e.Record.Id)
	} else {
		err = st.ActivateUser(e.Request.Context(), actor, e.Record.Id)
	}

	if err != nil {
		return userLifecycleError(e, err)
	}

	return respondWithUser(e)
}

// profileChange is the parsed optional profile payload.
type profileChange struct {
	name     *string
	email    *string
	password *string
	verified *bool
}

// parseProfileChange reads every optional profile field and returns a static
// problem message when one has the wrong type or none is present.
func parseProfileChange(body map[string]any) (profileChange, string) {
	var (
		change profileChange
		ok     bool
	)

	if change.name, ok = bodyString(body, "name"); !ok {
		return change, "The name must be a string."
	}

	if change.email, ok = bodyString(body, "email"); !ok {
		return change, "The email must be a string."
	}

	if change.password, ok = bodyString(body, "password"); !ok {
		return change, "The password must be a string."
	}

	if change.verified, ok = bodyBool(body, "verified"); !ok {
		return change, "The verified flag must be a boolean."
	}

	if change.name == nil && change.email == nil &&
		change.password == nil && change.verified == nil {
		return change, "Submit at least one account change."
	}

	return change, ""
}

// applyProfileChange applies the optional name, email, password, and
// superuser-only verified fields.
func applyProfileChange(
	e *core.RecordRequestEvent,
	st *store.Store,
	actor store.Actor,
	body map[string]any,
	ctx context.Context,
	allowVerified bool,
) error {
	change, problem := parseProfileChange(body)
	if problem != "" {
		return e.BadRequestError(problem, nil)
	}

	if change.verified != nil && !allowVerified {
		return e.ForbiddenError("You may not verify your own account.", nil)
	}

	if change.name != nil || change.email != nil || change.password != nil {
		if err := st.UpdateUserProfile(ctx, actor, e.Record.Id, change.name, change.email, change.password); err != nil {
			return userProfileError(e, err)
		}
	}

	if change.verified != nil {
		if err := st.SetUserVerified(ctx, actor, e.Record.Id, *change.verified); err != nil {
			return userLifecycleError(e, err)
		}
	}

	return respondWithUser(e)
}

// deleteUserRequest deletes a user account.
//
// It is a deliberate terminal replacement: the default delete handler would
// remove the record without the final-owner guard or audit event, so this
// handler never calls e.Next(). TestFinalOwnerCannotDelete asserts that a
// rejected delete keeps the account.
func deleteUserRequest(e *core.RecordRequestEvent, st *store.Store) error {
	if e.Auth == nil {
		return e.UnauthorizedError("Authentication is required.", nil)
	}

	if !e.Auth.IsSuperuser() && e.Auth.Id != e.Record.Id {
		return e.ForbiddenError("You may only delete your own account.", nil)
	}

	if err := st.DeleteUser(e.Request.Context(), requestActor(e), e.Record.Id); err != nil {
		return userLifecycleError(e, err)
	}

	return e.NoContent(http.StatusNoContent)
}

// sendUserVerification emails the verification link for a newly registered,
// unverified user. It is best-effort: a send failure is logged and never fails
// the registration. The sender resolves from app.Settings().Meta at send time.
func sendUserVerification(e *core.RecordEvent, logger *slog.Logger) error {
	if !e.Record.Verified() {
		if err := mails.SendRecordVerification(e.App, e.Record); err != nil && logger != nil {
			logger.Warn("verification email could not be sent", "user_id", e.Record.Id, "error", err)
		}
	}

	return e.Next()
}

// guardDisabledPasswordAuth rejects a disabled user's password login with 401,
// the one authentication-failure status in the Terraform contract, but only
// when the supplied password is correct. A wrong password falls through to the
// generic default response, so a prober cannot tell a disabled account from an
// unknown one. The extra bcrypt check is deliberate.
func guardDisabledPasswordAuth(e *core.RecordAuthWithPasswordRequestEvent) error {
	if e.Record != nil && e.Record.GetBool("disabled") && e.Record.ValidatePassword(e.Password) {
		return e.UnauthorizedError("Authentication is required.", nil)
	}

	return e.Next()
}

// bodyString reads an optional string field. It returns ok=false when the
// field is present with a non-string value.
func bodyString(body map[string]any, field string) (*string, bool) {
	raw, present := body[field]
	if !present {
		return nil, true
	}

	value, ok := raw.(string)
	if !ok {
		return nil, false
	}

	return &value, true
}

// bodyBool reads an optional boolean field. It returns ok=false when the field
// is present with a non-boolean value.
func bodyBool(body map[string]any, field string) (*bool, bool) {
	raw, present := body[field]
	if !present {
		return nil, true
	}

	value, ok := raw.(bool)
	if !ok {
		return nil, false
	}

	return &value, true
}

// respondWithUser loads, enriches, and returns the current user record.
func respondWithUser(e *core.RecordRequestEvent) error {
	record, err := e.App.FindRecordById("users", e.Record.Id)
	if err != nil {
		return e.InternalServerError("Updated account could not be loaded.", nil)
	}

	if err := apis.EnrichRecord(e.RequestEvent, record); err != nil {
		return e.InternalServerError("Updated account could not be enriched.", nil)
	}

	return e.JSON(http.StatusOK, record)
}

// userAPIError maps one store sentinel to a static status and message.
type userAPIError struct {
	err     error
	status  int
	message string
}

// userAPIErrors is the static mapping shared by the lifecycle paths. No
// message includes an email address, a user identifier, a password, or a
// token.
var userAPIErrors = []userAPIError{
	{store.ErrFinalOwner, http.StatusConflict, "The group must keep at least one active owner."},
	{store.ErrForbidden, http.StatusForbidden, "You are not allowed to change this account."},
	{store.ErrUserNotFound, http.StatusNotFound, "User not found."},
	{store.ErrConflict, http.StatusConflict, "Ownership can be recovered only while the group is suspended."},
}

// userLifecycleError maps a lifecycle store error, falling back to 500 because
// an unmatched lifecycle failure is never the client's fault.
func userLifecycleError(e *core.RecordRequestEvent, err error) error {
	for _, mapped := range userAPIErrors {
		if errors.Is(err, mapped.err) {
			return e.Error(mapped.status, mapped.message, nil)
		}
	}

	return e.InternalServerError("Account operation failed.", nil)
}

// userProfileError maps a profile store error. An unmatched save failure is a
// validation error from the collection, so it maps to 400.
func userProfileError(e *core.RecordRequestEvent, err error) error {
	for _, mapped := range userAPIErrors {
		if errors.Is(err, mapped.err) {
			return e.Error(mapped.status, mapped.message, nil)
		}
	}

	return e.BadRequestError("The account change is invalid.", nil)
}
