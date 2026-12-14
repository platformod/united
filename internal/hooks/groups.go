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

const (
	// createGroupRequestID names the governed group create handler so a
	// repeated Register replaces it instead of stacking another handler.
	createGroupRequestID = "unitedCreateGroupRequest"

	// credentialHeader carries the one-time Terraform credential secret. The
	// deployment's CORS configuration must expose this header to the browser;
	// that configuration lives outside this package. The header is the only
	// place the secret appears: it is never persisted, never in the schema,
	// and never in list or view responses.
	credentialHeader = "X-United-Credential" //nolint:gosec // A header name, not a credential.
)

// registerGroupHooks binds the governed group create route.
func registerGroupHooks(app core.App, st *store.Store) {
	app.OnRecordCreateRequest("groups").Bind(&hook.Handler[*core.RecordRequestEvent]{
		Id:   createGroupRequestID,
		Func: func(e *core.RecordRequestEvent) error { return createGroupRequest(e, st) },
	})
}

// createGroupRequest performs the governed group create and returns the group
// with the one-time credential in the response header.
//
// It is a deliberate terminal replacement: it never calls e.Next(), because
// the default create handler would save the client-supplied record a second
// time and bypass the store's transaction. The test
// TestCreateGroupHookSkipsDefaultCreate asserts that the default create does
// not run.
func createGroupRequest(e *core.RecordRequestEvent, st *store.Store) error {
	if e.Auth == nil {
		return e.UnauthorizedError("Authentication is required.", nil)
	}

	// Read only the submitted name. Client-supplied status, retention,
	// wrapped_key, and every other protected field are ignored; the store
	// applies the governed defaults.
	name := e.Record.GetString("name")

	// A superuser is not a users record, so the store records it as the audit
	// actor but creates no owner membership.
	actorType := "user"
	if e.Auth.IsSuperuser() {
		actorType = "superuser"
	}

	group, secret, err := st.CreateGroup(e.Request.Context(), store.Actor{
		Type:      actorType,
		ID:        e.Auth.Id,
		RequestID: e.Request.Header.Get("X-Request-ID"),
	}, name)
	if err != nil {
		return groupCreateError(e, err)
	}

	record, err := e.App.FindRecordById("groups", group.ID)
	if err != nil {
		return e.InternalServerError("Created group could not be loaded.", nil)
	}

	if err := apis.EnrichRecord(e.RequestEvent, record); err != nil {
		return e.InternalServerError("Created group could not be enriched.", nil)
	}

	e.Response.Header().Set(credentialHeader, secret)

	return e.JSON(http.StatusOK, record)
}

// groupCreateError maps a store error to a static API error. The messages
// never include a key, a secret, or a submitted value.
func groupCreateError(e *core.RecordRequestEvent, err error) error {
	switch {
	case errors.Is(err, store.ErrInvalidGroupName):
		return e.BadRequestError(
			"Group name must be 1 to 100 lowercase letters, digits, dots, underscores, or hyphens.",
			nil,
		)
	case errors.Is(err, store.ErrGroupNameTaken):
		return e.Error(http.StatusConflict, "A group with that name already exists.", nil)
	default:
		return e.InternalServerError("Group creation failed.", nil)
	}
}
