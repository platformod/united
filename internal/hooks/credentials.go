// SPDX-License-Identifier: MPL-2.0

package hooks

import (
	"errors"
	"net/http"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"

	"github.com/platformod/united/internal/store"
)

// updateCredentialRequestID names the governed credential update handler so a
// repeated Register replaces it instead of stacking another handler.
const updateCredentialRequestID = "unitedUpdateCredentialRequest"

// credentialAction is the single action one credential update requested.
type credentialAction struct {
	// rotate requests a new secret.
	rotate bool
	// hasEnabled reports that an enabled value differs from the stored value.
	hasEnabled bool
	// enabled is the requested state when hasEnabled is true.
	enabled bool
}

// registerCredentialHooks binds the credential rotation and enable/disable
// route.
func registerCredentialHooks(app core.App, st *store.Store) {
	app.OnRecordUpdateRequest("terraform_credentials").Bind(&hook.Handler[*core.RecordRequestEvent]{
		Id:   updateCredentialRequestID,
		Func: func(e *core.RecordRequestEvent) error { return updateCredentialRequest(e, st) },
	})
}

// updateCredentialRequest performs the governed credential update: rotate,
// disable, or enable. It returns the enriched credential with the new secret in
// the response header on rotation.
//
// It is a deliberate terminal replacement: it never calls e.Next(), because the
// default update handler would save the client-supplied record, including a
// direct password write, and bypass the store's transaction and guard. The test
// TestCredentialRotateTerminal asserts that the default update did not run.
func updateCredentialRequest(e *core.RecordRequestEvent, st *store.Store) error {
	if e.Auth == nil {
		return e.UnauthorizedError("Authentication is required.", nil)
	}

	action, apiErr := credentialActionFromRequest(e)
	if apiErr != nil {
		return apiErr
	}

	var (
		secret string
		err    error
	)

	if action.rotate {
		secret, err = st.RotateCredential(e.Request.Context(), requestActor(e), e.Record.Id)
	} else {
		err = st.SetCredentialEnabled(e.Request.Context(), requestActor(e), e.Record.Id, action.enabled)
	}

	if err != nil {
		return credentialError(e, err)
	}

	record, err := e.App.FindRecordById("terraform_credentials", e.Record.Id)
	if err != nil {
		return e.InternalServerError("Updated credential could not be loaded.", nil)
	}

	if err := apis.EnrichRecord(e.RequestEvent, record); err != nil {
		return e.InternalServerError("Updated credential could not be enriched.", nil)
	}

	// The new secret appears only here, exactly once, and never in the body.
	if action.rotate {
		e.Response.Header().Set(credentialHeader, secret)
	}

	return e.JSON(http.StatusOK, record)
}

// credentialActionFromRequest reads exactly one accepted intent from the
// submitted data.
//
// Presence comes from the request body, not from the merged record, so an
// absent enabled field is never mistaken for false. Every other submitted field
// is rejected, which makes a direct password, username, or group write a 400.
func credentialActionFromRequest(e *core.RecordRequestEvent) (credentialAction, error) {
	info, err := e.RequestInfo()
	if err != nil {
		return credentialAction{}, e.BadRequestError("Credential update fields could not be read.", nil)
	}

	for field := range info.Body {
		if field != "rotate_credential" && field != "enabled" {
			return credentialAction{}, e.BadRequestError(
				"Credentials can only be rotated, enabled, or disabled through the API.",
				nil,
			)
		}
	}

	var action credentialAction

	if _, submitted := info.Body["rotate_credential"]; submitted && e.Record.GetBool("rotate_credential") {
		action.rotate = true
	}

	if _, submitted := info.Body["enabled"]; submitted {
		enabled := e.Record.GetBool("enabled")

		if enabled != e.Record.Original().GetBool("enabled") {
			action.hasEnabled = true
			action.enabled = enabled
		}
	}

	// Exactly one intent is required. Zero intents would be a silent no-op and
	// two intents would be ambiguous.
	if action.rotate == action.hasEnabled {
		return credentialAction{}, e.BadRequestError(
			"Submit exactly one credential action: rotate_credential or enabled.",
			nil,
		)
	}

	return action, nil
}

// credentialAPIError is one store sentinel mapped to a static status and
// message.
type credentialAPIError struct {
	err     error
	status  int
	message string
}

// credentialAPIErrors is the static mapping from store errors to API errors. No
// message includes a credential ID, a username, a password, or a secret.
var credentialAPIErrors = []credentialAPIError{
	{store.ErrCredentialBusy, http.StatusConflict, "The credential is being changed by another request."},
	{store.ErrForbidden, http.StatusForbidden, "You are not allowed to manage this group's credentials."},
	{store.ErrCredentialNotFound, http.StatusNotFound, "Credential not found."},
	{store.ErrInvalidCredential, http.StatusBadRequest, "Credential update is not valid."},
}

// credentialError maps a store error to a static API error.
func credentialError(e *core.RecordRequestEvent, err error) error {
	for _, mapped := range credentialAPIErrors {
		if errors.Is(err, mapped.err) {
			return e.Error(mapped.status, mapped.message, nil)
		}
	}

	return e.InternalServerError("Credential operation failed.", nil)
}
