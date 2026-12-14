// SPDX-License-Identifier: MPL-2.0

package hooks

import (
	"errors"
	"net/http"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"

	"github.com/platformod/united/internal/state"
	"github.com/platformod/united/internal/store"
)

// adminStateUpdateRequestID names the owner state-administration handler so a
// repeated Register replaces it instead of stacking another handler.
const adminStateUpdateRequestID = "unitedAdminStateUpdateRequest"

// registerStatesAdminHooks binds owner tombstone and restore on the governed
// logical-state update route.
//
// The handler must run before Task 2.7's blanket rejection. PocketBase executes
// equal-priority handlers in binding order (the first bound runs first), so
// binding after registerRecordHooks alone is not enough: the handler carries a
// lower priority number to run ahead of the rejection. Handlers at the same
// priority keep their binding order.
func registerStatesAdminHooks(app core.App, st *store.Store) {
	app.OnRecordUpdateRequest("logical_states").Bind(&hook.Handler[*core.RecordRequestEvent]{
		Id:       adminStateUpdateRequestID,
		Priority: -1,
		Func:     func(e *core.RecordRequestEvent) error { return adminStateUpdateRequest(e, st) },
	})
}

// adminStateUpdateRequest performs owner tombstone and restore.
//
// A submitted status makes this a deliberate terminal replacement of both the
// default update handler and Task 2.7's rejection: neither may save the
// client-supplied record, so this path never calls e.Next().
// TestStateAdminTerminalReplacement asserts the default update did not run and
// the 200 response proves the 2.7 rejection did not run.
//
// A submission without status is not an administration intent. Those requests
// continue down the chain so Task 2.7's guard rejects every other field. Names
// are permanently reserved and a state cannot move between groups (#412), so
// there is no ordinary edit such as a rename to delegate to the default update.
func adminStateUpdateRequest(e *core.RecordRequestEvent, st *store.Store) error {
	if e.Auth == nil {
		return e.UnauthorizedError("Authentication is required.", nil)
	}

	info, err := e.RequestInfo()
	if err != nil {
		return e.BadRequestError("State update could not be read.", nil)
	}

	if _, submitted := info.Body["status"]; !submitted {
		return e.Next()
	}

	if problem := validateAdminStateBody(info.Body); problem != "" {
		return e.BadRequestError(problem, nil)
	}

	if err := applyStateAdminIntent(e, st); err != nil {
		if errors.Is(err, errInvalidStateAdminIntent) {
			return e.BadRequestError("Submit either a tombstone or a restore.", nil)
		}

		return stateAdminError(e, err)
	}

	record, err := e.App.FindRecordById("logical_states", e.Record.Id)
	if err != nil {
		return e.InternalServerError("Updated state could not be loaded.", nil)
	}

	if err := apis.EnrichRecord(e.RequestEvent, record); err != nil {
		return e.InternalServerError("Updated state could not be enriched.", nil)
	}

	return e.JSON(http.StatusOK, record)
}

// errInvalidStateAdminIntent means the submitted status pair is not an
// administration operation.
var errInvalidStateAdminIntent = errors.New("invalid state administration intent")

// applyStateAdminIntent maps one submitted lifecycle change to its store
// operation. Only two pairs are administration intents.
func applyStateAdminIntent(e *core.RecordRequestEvent, st *store.Store) error {
	from := state.Status(e.Record.Original().GetString("status"))
	to := state.Status(e.Record.GetString("status"))
	actor := requestActor(e)
	ctx := e.Request.Context()

	switch {
	case (from == state.StatusActive || from == state.StatusEmpty) && to == state.StatusTombstoned:
		return st.AdminTombstone(ctx, actor, e.Record.Id)
	case from == state.StatusTombstoned && to == state.StatusActive:
		return st.RestoreState(ctx, actor, e.Record.Id)
	default:
		return errInvalidStateAdminIntent
	}
}

// validateAdminStateBody accepts exactly one submitted field, status, and
// returns a static message for every other submission. Lock fields, the pointer,
// and the lifecycle timestamps are never client-writable.
func validateAdminStateBody(body map[string]any) string {
	if len(body) != 1 {
		return "Submit exactly one state change."
	}

	if _, ok := body["status"]; !ok {
		return "Only the state status can change."
	}

	return ""
}

// stateAdminAPIError maps one store sentinel to a static status and message.
type stateAdminAPIError struct {
	err     error
	status  int
	message string
}

// stateAdminAPIErrors is the static mapping from store errors to API errors. No
// message carries a state document, digest, key, or lock ID.
var stateAdminAPIErrors = []stateAdminAPIError{
	{store.ErrForbidden, http.StatusForbidden, "You are not allowed to change this state."},
	{
		store.ErrLockMismatch,
		http.StatusConflict,
		"The state has a live lock. Unlock it before changing its lifecycle.",
	},
	{store.ErrStatePurged, http.StatusConflict, "A purged state cannot be restored."},
	{store.ErrStateNotTombstoned, http.StatusBadRequest, "Only a tombstoned state can be restored."},
	{store.ErrStateNotFound, http.StatusNotFound, "State not found."},
}

// stateAdminError maps a store error to a static API error. Integrity failures
// stay 500 and never include the failing detail.
func stateAdminError(e *core.RecordRequestEvent, err error) error {
	for _, mapped := range stateAdminAPIErrors {
		if errors.Is(err, mapped.err) {
			return e.Error(mapped.status, mapped.message, nil)
		}
	}

	return e.InternalServerError("State administration failed.", nil)
}
