// SPDX-License-Identifier: MPL-2.0

package httpapi

import (
	"errors"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/router"

	"github.com/platformod/united/internal/store"
)

// registerDownloadRoutes binds the owner-only raw-state download route. The
// users auth middleware runs before the handler so every request reaches it with
// an authenticated users record.
func registerDownloadRoutes(group *router.RouterGroup[*core.RequestEvent], deps Deps) {
	group.Bind(apis.RequireAuth("users"))
	group.GET("/{group}/{name}/{version}", downloadVersionHandler(deps))
}

// downloadVersionHandler serves the exact bytes of one retained state version to
// a group owner. It authorizes before reading so a non-owner never learns whether
// the state or version exists.
func downloadVersionHandler(deps Deps) func(e *core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		if e.Auth == nil {
			return apis.NewUnauthorizedError("", nil)
		}

		groupID := e.Request.PathValue("group")
		name := e.Request.PathValue("name")
		versionID := e.Request.PathValue("version")

		if err := deps.Access.AuthorizeOwner(e.Request.Context(), groupID, e.Auth.Id); err != nil {
			if errors.Is(err, store.ErrForbidden) {
				return apis.NewForbiddenError("", nil)
			}

			return apis.NewInternalServerError("", err)
		}

		body, _, err := deps.States.ReadVersion(e.Request.Context(), groupID, name, versionID)
		if err != nil {
			return mapStateError(err)
		}

		e.Response.Header().Set("Content-Type", "application/json")

		if _, err := e.Response.Write(body); err != nil {
			return apis.NewInternalServerError("", err)
		}

		return nil
	}
}
